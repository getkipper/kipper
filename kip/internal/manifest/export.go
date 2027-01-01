package manifest

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/getkipper/kipper/controller/pkg/provenance"

	"gopkg.in/yaml.v3"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	kipperlabels "github.com/getkipper/kipper/controller/pkg/labels"
	"github.com/getkipper/kipper/controller/pkg/secretname"
)

// Export reads Kipper-managed resources from namespace and produces a Manifest
// for project and environment. projectCR is the Project resource name, including
// the cluster's organization prefix when configured. Readable project metadata
// is included, and metadata lookup failures are ignored.
//
// Secret values are omitted. Notes identify omitted secret keys, unreadable
// secrets, held resource values and link targets that could not be identified.
// Resource listing and link namespace lookup failures return a nil manifest and an error.
func Export(ctx context.Context, dynClient dynamic.Interface, project, projectCR, environment, namespace string) (*Manifest, error) {
	m := &Manifest{
		Project:     project,
		Environment: environment,
	}

	// Try to read project metadata
	projectObj, projErr := dynClient.Resource(ProjectGVR).Get(ctx, projectCR, metav1.GetOptions{})
	if projErr == nil {
		spec, _ := projectObj.Object["spec"].(map[string]interface{})
		if dn, ok := spec["displayName"].(string); ok {
			m.DisplayName = dn
		}
		if envs := extractSlice(spec, "environments"); len(envs) > 0 {
			for _, e := range envs {
				if em, ok := e.(map[string]interface{}); ok {
					if name, ok := em["name"].(string); ok {
						m.Environments = append(m.Environments, name)
					}
				}
			}
		}
	}

	if err := exportApps(ctx, dynClient, namespace, m); err != nil {
		return nil, err
	}
	if err := exportServices(ctx, dynClient, namespace, m); err != nil {
		return nil, err
	}
	if err := exportVolumes(ctx, dynClient, namespace, m); err != nil {
		return nil, err
	}
	if err := exportJobs(ctx, dynClient, namespace, m); err != nil {
		return nil, err
	}
	if err := exportFunctions(ctx, dynClient, namespace, m); err != nil {
		return nil, err
	}

	return m, nil
}

// Marshal converts a Manifest to YAML bytes.
func Marshal(m *Manifest) ([]byte, error) {
	return yaml.Marshal(m)
}

func exportApps(ctx context.Context, dynClient dynamic.Interface, namespace string, m *Manifest) error {
	list, err := dynClient.Resource(AppGVR).Namespace(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app.kubernetes.io/managed-by=kipper",
	})
	if err != nil {
		return fmt.Errorf("listing apps: %w", err)
	}

	if len(list.Items) > 0 {
		m.Apps = make(map[string]AppSpec, len(list.Items))
	}

	owners := &namespaceOwnerCache{ctx: ctx, dyn: dynClient, seen: map[string]namespaceOwner{}}
	for _, item := range list.Items {
		name := item.GetName()
		spec := item.Object["spec"].(map[string]interface{})

		app := AppSpec{}
		app.Git = exportAppGit(spec, name)
		// A git app's built image is build output, not manifest state. Emit it
		// git-only so the manifest passes apply's image/git mutual-exclusion
		// check and export→apply round-trips without resetting the built image.
		if app.Git == nil {
			if v, ok := spec["image"].(string); ok {
				app.Image = v
			}
		}
		if v, ok := spec["port"].(int64); ok {
			app.Port = int32(v) //nolint:gosec // port values are bounded by K8s validation
		}
		if v, ok := spec["replicas"].(int64); ok && v > 1 {
			app.Replicas = int32Ptr(v)
		}
		if env := extractStringMap(spec, "env"); len(env) > 0 {
			app.Env = env
		}
		if refs := extractStringSlice(spec, "secretRefs"); len(refs) > 0 {
			app.SecretRefs = refs
		}
		app.Route = exportRoute(spec)
		app.Resources = exportAppResources(spec, item.GetManagedFields(), name, m)
		app.ServiceBindings = exportBindings(spec)
		links, err := exportLinks(extractSlice(spec, "links"), namespace, m.Environment, owners.lookup, name, m)
		if err != nil {
			return err
		}
		app.Links = links
		app.Volumes = exportVolumeMounts(spec)
		app.Autoscale = exportAutoscale(spec)
		app.Health = exportHealth(spec)
		if path, ok := extractMap(spec, "liveness")["path"].(string); ok {
			app.Liveness = &LivenessSpec{Path: path}
		}
		app.Stopped = exportStopped(spec)
		noteSecrets(ctx, dynClient, namespace, secretname.KindApp, name, m)

		m.Apps[name] = app
	}

	return nil
}

// exportRoute mirrors the controller's AppRoute type. Every optional
// field on AppRoute must be readable here, otherwise a CR-to-manifest
// round-trip will silently drop it. The acme-tools migration found this
// the hard way for cspAllowlist; the regression test in
// manifest_test.go now covers every field.
func exportRoute(spec map[string]interface{}) *RouteSpec {
	route := extractMap(spec, "route")
	if route == nil {
		return nil
	}
	r := &RouteSpec{}
	if v, ok := route["host"].(string); ok {
		r.Host = v
	}
	if rf := extractStringSlice(route, "redirectFrom"); len(rf) > 0 {
		r.RedirectFrom = rf
	}
	if v, ok := route["path"].(string); ok {
		r.Path = v
	}
	if v, ok := route["group"].(string); ok {
		r.Group = v
	}
	if v, ok := route["noSecurityHeaders"].(bool); ok {
		r.NoSecurityHeaders = v
	}
	if v, ok := route["noInstanceHeader"].(bool); ok {
		r.NoInstanceHeader = v
	}
	if v, ok := route["rateLimit"].(int64); ok {
		r.RateLimit = int(v)
	}
	if csp := extractStringSlice(route, "cspAllowlist"); len(csp) > 0 {
		r.CSPAllowlist = csp
	}
	if redirects := extractSlice(route, "redirects"); len(redirects) > 0 {
		for _, rd := range redirects {
			if rm, ok := rd.(map[string]interface{}); ok {
				rule := RedirectSpec{}
				if v, ok := rm["source"].(string); ok {
					rule.Source = v
				}
				if v, ok := rm["target"].(string); ok {
					rule.Target = v
				}
				if v, ok := rm["permanent"].(bool); ok {
					rule.Permanent = v
				}
				r.Redirects = append(r.Redirects, rule)
			}
		}
	}
	if v, ok := route["basicAuth"].(bool); ok {
		r.BasicAuth = v
	}
	if v, ok := route["requireApiKey"].(bool); ok {
		r.RequireAPIKey = v
	}
	if paths := extractStringSlice(route, "internalPaths"); len(paths) > 0 {
		r.InternalPaths = paths
	}
	if paths := extractStringSlice(route, "publicPaths"); len(paths) > 0 {
		r.PublicPaths = paths
	}
	if paths := extractStringSlice(route, "noAuthPaths"); len(paths) > 0 {
		r.NoAuthPaths = paths
	}
	if closed, ok := route["closed"].(bool); ok && closed {
		r.Closed = true
	}
	return r
}

func exportResources(spec map[string]interface{}) *ResourceSpec {
	res := extractMap(spec, "resources")
	if res == nil {
		return nil
	}
	r := &ResourceSpec{}
	if v, ok := res["profile"].(string); ok {
		r.Profile = v
	}
	if v, ok := res["cpuRequest"].(string); ok {
		r.CPURequest = v
	}
	if v, ok := res["cpuLimit"].(string); ok {
		r.CPULimit = v
	}
	if v, ok := res["memoryRequest"].(string); ok {
		r.MemoryRequest = v
	}
	if v, ok := res["memoryLimit"].(string); ok {
		r.MemoryLimit = v
	}
	// Every field on AppResources / FunctionResources is optional, so an
	// otherwise-empty block still represents valid intent ("override
	// nothing"). Emit even if all fields are zero so round-trips don't
	// drop the resources stanza entirely.
	return r
}

// exportAppResources includes user and held values and omits automatic ones.
// Held values get a note because applying the export claims them as the user's.
func exportAppResources(spec map[string]interface{}, owners []metav1.ManagedFieldsEntry, appName string, m *Manifest) *ResourceSpec {
	r := exportResources(spec)
	if r == nil {
		return nil
	}
	for _, q := range []struct {
		field string
		value *string
	}{
		{"cpuRequest", &r.CPURequest},
		{"cpuLimit", &r.CPULimit},
		{"memoryRequest", &r.MemoryRequest},
		{"memoryLimit", &r.MemoryLimit},
	} {
		switch provenance.ClassifyApp(*q.value, owners, q.field) {
		case provenance.Automatic:
			*q.value = ""
		case provenance.Held:
			m.Notes = append(m.Notes, fmt.Sprintf("app %q: %s %s was set by nobody Kipper can name; applying this file makes it yours", appName, q.field, *q.value))
		}
	}
	return r
}

func exportBindings(spec map[string]interface{}) []BindingSpec {
	bindings := extractSlice(spec, "serviceBindings")
	if len(bindings) == 0 {
		return nil
	}
	out := make([]BindingSpec, 0, len(bindings))
	for _, b := range bindings {
		bm, ok := b.(map[string]interface{})
		if !ok {
			continue
		}
		binding := BindingSpec{}
		if v, ok := bm["name"].(string); ok {
			binding.Name = v
		}
		if v, ok := bm["prefix"].(string); ok {
			binding.Prefix = v
		}
		// per-binding database name. acme-tools migration found this
		// silently dropped on 3 blog-test apps; the apps then fell
		// back to the postgres service's default `app` database and could
		// not see their tables.
		if v, ok := bm["database"].(string); ok {
			binding.Database = v
		}
		out = append(out, binding)
	}
	return out
}

func exportVolumeMounts(spec map[string]interface{}) []VolumeMountSpec {
	vols := extractSlice(spec, "volumes")
	if len(vols) == 0 {
		return nil
	}
	out := make([]VolumeMountSpec, 0, len(vols))
	for _, v := range vols {
		vm, ok := v.(map[string]interface{})
		if !ok {
			continue
		}
		mount := VolumeMountSpec{}
		if s, ok := vm["name"].(string); ok {
			mount.Name = s
		}
		if s, ok := vm["mountPath"].(string); ok {
			mount.MountPath = s
		}
		out = append(out, mount)
	}
	return out
}

func exportAutoscale(spec map[string]interface{}) *AutoscaleSpec {
	as := extractMap(spec, "autoscale")
	if as == nil {
		return nil
	}
	// Preserve disabled policies too: their replica bounds still apply.
	// Stored zeros represent omitted fields, so leave them out of the manifest.
	a := &AutoscaleSpec{}
	if v, ok := as["enabled"].(bool); ok {
		a.Enabled = v
	}
	if v, ok := as["minReplicas"].(int64); ok && v != 0 {
		a.MinReplicas = int32Ptr(v)
	}
	if v, ok := as["maxReplicas"].(int64); ok && v != 0 {
		a.MaxReplicas = int32Ptr(v)
	}
	if v, ok := as["cpuTarget"].(int64); ok && v != 0 {
		a.CPUTarget = int32Ptr(v)
	}
	if v, ok := as["memoryTarget"].(int64); ok && v != 0 {
		a.MemoryTarget = int32Ptr(v)
	}
	return a
}

// exportStopped exports the reason and migration flag. The actor and timestamp
// stay in the cluster; apply preserves them for an existing stop.
func exportStopped(spec map[string]interface{}) *StoppedSpec {
	st := extractMap(spec, "stopped")
	if st == nil {
		return nil
	}
	out := &StoppedSpec{}
	out.Reason, _ = st["reason"].(string)
	out.ForMigration, _ = st["forMigration"].(bool)
	return out
}

// exportHealth exports declared checks only; automatic checks have no block.
func exportHealth(spec map[string]interface{}) *HealthSpec {
	h := extractMap(spec, "health")
	if h == nil {
		return nil
	}
	out := &HealthSpec{}
	out.Type, _ = h["type"].(string)
	out.Path, _ = h["path"].(string)
	if v, ok := h["port"].(int64); ok {
		out.Port = int32(v) //nolint:gosec // the CRD bounds it to a port
	}
	if v, ok := h["startupTimeoutSeconds"].(int64); ok {
		out.StartupTimeoutSeconds = int32(v) //nolint:gosec // the CRD bounds it to an hour
	}
	if v, ok := h["timeoutSeconds"].(int64); ok {
		out.TimeoutSeconds = int32(v) //nolint:gosec // the CRD bounds it to a minute
	}
	return out
}

// appName decides which credential names are the app's own. Those are machine
// managed — one object per token-and-host pair, replaced on every rotation and
// collected by the controller — so pinning one in a manifest names a deleted
// object as soon as the token is rotated. A shared credential is the operator's
// choice and stays.
func exportAppGit(spec map[string]interface{}, appName string) *GitSpec {
	git := extractMap(spec, "git")
	if git == nil {
		return nil
	}
	g := &GitSpec{}
	if v, ok := git["url"].(string); ok {
		g.URL = v
	}
	if v, ok := git["branch"].(string); ok {
		g.Branch = v
	}
	if v, ok := git["credentialsSecret"].(string); ok && !secretname.IsGitCredentialOf(appName, v) {
		g.CredentialsSecret = v
	}
	if v, ok := git["dockerfilePath"].(string); ok {
		g.DockerfilePath = v
	}
	if v, ok := git["context"].(string); ok {
		g.Context = v
	}
	if args := extractStringMap(git, "buildArgs"); len(args) > 0 {
		g.BuildArgs = args
	}
	if br, ok := git["buildResources"].(map[string]interface{}); ok {
		res := &BuildResources{}
		if v, ok := br["memory"].(string); ok {
			res.Memory = v
		}
		if v, ok := br["cpu"].(string); ok {
			res.CPU = v
		}
		if res.Memory != "" || res.CPU != "" {
			g.BuildResources = res
		}
	}
	return g
}

func exportServices(ctx context.Context, dynClient dynamic.Interface, namespace string, m *Manifest) error {
	list, err := dynClient.Resource(ServiceGVR).Namespace(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app.kubernetes.io/managed-by=kipper",
	})
	if err != nil {
		return fmt.Errorf("listing services: %w", err)
	}

	if len(list.Items) > 0 {
		m.Services = make(map[string]SvcSpec, len(list.Items))
	}

	for _, item := range list.Items {
		spec := item.Object["spec"].(map[string]interface{})
		svc := SvcSpec{}
		if v, ok := spec["type"].(string); ok {
			svc.Type = v
		}
		if v, ok := spec["version"].(string); ok {
			svc.Version = v
		}
		if v, ok := spec["storage"].(string); ok {
			svc.Storage = v
		}
		if v, ok := spec["tls"].(string); ok {
			svc.TLS = v
		}
		if v, ok := spec["consistentBackups"].(bool); ok {
			svc.ConsistentBackups = v
		}
		svc.Copies = copiesOf(spec)
		// Export every tuned request/limit value as-is — collapsing the
		// pairs would lose burstable shapes and let a later apply revert
		// the tuning.
		if resources, ok := spec["resources"].(map[string]interface{}); ok {
			rs := &ResourceSpec{}
			if v, ok := resources["cpuRequest"].(string); ok {
				rs.CPURequest = v
			}
			if v, ok := resources["cpuLimit"].(string); ok {
				rs.CPULimit = v
			}
			if v, ok := resources["memoryRequest"].(string); ok {
				rs.MemoryRequest = v
			}
			if v, ok := resources["memoryLimit"].(string); ok {
				rs.MemoryLimit = v
			}
			if *rs != (ResourceSpec{}) {
				svc.Resources = rs
			}
		}
		m.Services[item.GetName()] = svc
	}

	return nil
}

func exportVolumes(ctx context.Context, dynClient dynamic.Interface, namespace string, m *Manifest) error {
	list, err := dynClient.Resource(VolumeGVR).Namespace(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app.kubernetes.io/managed-by=kipper",
	})
	if err != nil {
		return fmt.Errorf("listing volumes: %w", err)
	}

	if len(list.Items) > 0 {
		m.Volumes = make(map[string]VolSpec, len(list.Items))
	}

	for _, item := range list.Items {
		spec := item.Object["spec"].(map[string]interface{})
		vol := VolSpec{}
		if v, ok := spec["size"].(string); ok {
			vol.Size = v
		}
		vol.Copies = copiesOf(spec)
		if mounts := extractSlice(spec, "mounts"); len(mounts) > 0 {
			for _, mt := range mounts {
				if mm, ok := mt.(map[string]interface{}); ok {
					vol.Mounts = append(vol.Mounts, MountSpec{
						App:       mm["app"].(string),
						MountPath: mm["mountPath"].(string),
					})
				}
			}
		}
		m.Volumes[item.GetName()] = vol
	}

	return nil
}

func exportJobs(ctx context.Context, dynClient dynamic.Interface, namespace string, m *Manifest) error {
	list, err := dynClient.Resource(JobGVR).Namespace(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app.kubernetes.io/managed-by=kipper",
	})
	if err != nil {
		return fmt.Errorf("listing jobs: %w", err)
	}

	if len(list.Items) > 0 {
		m.Jobs = make(map[string]JobSpec, len(list.Items))
	}

	for _, item := range list.Items {
		m.Jobs[item.GetName()] = exportJob(item.Object["spec"].(map[string]interface{}))
	}

	return nil
}

var secretsGVR = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

// noteSecrets records sorted user secret keys omitted from the manifest, excluding
// rollback values. Missing or empty Secrets need no note. Other read failures
// produce a note because the omitted keys cannot be listed.
func noteSecrets(ctx context.Context, dynClient dynamic.Interface, namespace string, kind secretname.Kind, name string, m *Manifest) {
	secret, err := dynClient.Resource(secretsGVR).Namespace(namespace).Get(ctx, secretname.Secrets(kind, name), metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		return
	}
	if err != nil {
		m.Notes = append(m.Notes, fmt.Sprintf("%s %q: kip could not read its secrets, so the list of omitted secret keys may be incomplete: %v", kind, name, err))
		return
	}
	data, _ := secret.Object["data"].(map[string]interface{})
	var keys []string
	for k := range data {
		// This suffix stores the previous value for secret rollback.
		if !strings.HasSuffix(k, ".__previous") {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return
	}
	sort.Strings(keys)
	noun, pronoun := "secrets", "them"
	if len(keys) == 1 {
		noun, pronoun = "secret", "it"
	}
	m.Notes = append(m.Notes, fmt.Sprintf("%s %q: the export omits the values of %s %s. Set %s again with kip %s secret set.",
		kind, name, noun, strings.Join(keys, ", "), pronoun, kind))
}

func exportFunctions(ctx context.Context, dynClient dynamic.Interface, namespace string, m *Manifest) error {
	list, err := dynClient.Resource(FunctionGVR).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("listing functions: %w", err)
	}

	if len(list.Items) > 0 {
		m.Functions = make(map[string]FuncSpec, len(list.Items))
	}

	for _, item := range list.Items {
		spec, ok := item.Object["spec"].(map[string]interface{})
		if !ok {
			return fmt.Errorf("function %q has no spec", item.GetName())
		}
		fn := FuncSpec{}
		if v, ok := spec["image"].(string); ok {
			fn.Image = v
		}
		if v, ok := spec["port"].(int64); ok {
			fn.Port = int32(v) //nolint:gosec // port values are bounded by K8s validation
		}
		if v, ok := spec["runtime"].(string); ok {
			fn.Runtime = v
		}
		if env := extractStringMap(spec, "env"); len(env) > 0 {
			fn.Env = env
		}
		// acme-tools migration found `Function.spec.source` (the actual
		// function code) silently dropped on export — the restored
		// Function would have run an empty body if it had ever fired.
		if src := extractMap(spec, "source"); src != nil {
			fn.Source = &FuncSourceSpec{}
			if v, ok := src["code"].(string); ok {
				fn.Source.Code = v
			}
			if v, ok := src["handler"].(string); ok {
				fn.Source.Handler = v
			}
			if deps := extractStringMap(src, "dependencies"); len(deps) > 0 {
				fn.Source.Dependencies = deps
			}
		}
		fn.Resources = exportResources(spec)
		fn.ServiceBindings = exportBindings(spec)
		noteSecrets(ctx, dynClient, namespace, secretname.KindFunction, item.GetName(), m)
		fn.Volumes = exportVolumeMounts(spec)
		if triggers := extractSlice(spec, "triggers"); len(triggers) > 0 {
			for _, tr := range triggers {
				tm, ok := tr.(map[string]interface{})
				if !ok {
					continue
				}
				trigger := TriggerSpec{}
				if v, ok := tm["type"].(string); ok {
					trigger.Type = v
				}
				if v, ok := tm["schedule"].(string); ok {
					trigger.Schedule = v
				}
				if cfg := extractStringMap(tm, "config"); len(cfg) > 0 {
					trigger.Config = cfg
				}
				fn.Triggers = append(fn.Triggers, trigger)
			}
		}
		if v, ok := spec["noSecurityHeaders"].(bool); ok {
			fn.NoSecurityHeaders = v
		}
		if csp := extractStringSlice(spec, "cspAllowlist"); len(csp) > 0 {
			fn.CSPAllowlist = csp
		}
		m.Functions[item.GetName()] = fn
	}

	return nil
}

func extractMap(obj map[string]interface{}, key string) map[string]interface{} {
	v, ok := obj[key]
	if !ok {
		return nil
	}
	m, ok := v.(map[string]interface{})
	if !ok {
		return nil
	}
	return m
}

func extractStringMap(obj map[string]interface{}, key string) map[string]string {
	m := extractMap(obj, key)
	if m == nil {
		return nil
	}
	result := make(map[string]string, len(m))
	for k, v := range m {
		if s, ok := v.(string); ok {
			result[k] = s
		}
	}
	return result
}

func extractSlice(obj map[string]interface{}, key string) []interface{} {
	v, ok := obj[key]
	if !ok {
		return nil
	}
	s, ok := v.([]interface{})
	if !ok {
		return nil
	}
	return s
}

// extractStringSlice reads a []string from an unstructured spec slot.
// Skips non-string entries silently — the CR's validation already
// rejects mixed types, so any non-string here is an apiserver bug we
// can't recover from.
func extractStringSlice(obj map[string]interface{}, key string) []string {
	raw := extractSlice(obj, key)
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func int32Ptr(v int64) *int32 {
	n := int32(v) //nolint:gosec // replica counts and targets are bounded by K8s validation
	return &n
}

// exportLinks translates namespaces into portable project and environment names.
// Matching environments are omitted so links follow the destination environment
// on apply. Unidentifiable targets produce notes; lookup errors stop the export.
func exportLinks(live []interface{}, namespace, environment string, owner func(string) (string, string, bool, error), appName string, m *Manifest) ([]LinkSpec, error) {
	var out []LinkSpec
	for _, entry := range live {
		link, ok := entry.(map[string]interface{})
		if !ok {
			continue
		}
		app, _ := link["app"].(string)
		ns, _ := link["namespace"].(string)
		if ns == "" || ns == namespace {
			out = append(out, LinkSpec{App: app})
			continue
		}
		project, env, known, err := owner(ns)
		if err != nil {
			return nil, fmt.Errorf("app %q: reading namespace %s to export its link to %s: %w", appName, ns, app, err)
		}
		if known && env == "" && ns == project {
			env = "default"
		}
		if !known || env == "" {
			m.Notes = append(m.Notes, fmt.Sprintf("app %q: omitted link to %s in namespace %s: Kipper project or environment could not be determined; applying with --force removes this link", appName, app, ns))
			continue
		}
		spec := LinkSpec{App: app, Project: project}
		if withoutDefault(env) != withoutDefault(environment) {
			spec.Environment = env
		}
		out = append(out, spec)
	}
	return out, nil
}

// withoutDefault treats the default environment and no environment as the same.
func withoutDefault(environment string) string {
	if environment == "default" {
		return ""
	}
	return environment
}

type namespaceOwner struct {
	project, environment string
	known                bool
}

// namespaceOwnerCache reads the project and environment labels of link target
// namespaces once per export.
type namespaceOwnerCache struct {
	ctx  context.Context
	dyn  dynamic.Interface
	seen map[string]namespaceOwner
}

var namespaceGVR = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}

// lookup reports a namespace's project and environment labels. A namespace
// that does not exist is unknown; any other read failure is returned.
func (c *namespaceOwnerCache) lookup(ns string) (string, string, bool, error) {
	if o, ok := c.seen[ns]; ok {
		return o.project, o.environment, o.known, nil
	}
	var o namespaceOwner
	obj, err := c.dyn.Resource(namespaceGVR).Get(c.ctx, ns, metav1.GetOptions{})
	switch {
	case k8serrors.IsNotFound(err):
	case err != nil:
		return "", "", false, err
	default:
		labels := obj.GetLabels()
		o = namespaceOwner{project: labels[kipperlabels.Project], environment: labels[kipperlabels.Environment]}
		o.known = o.project != ""
	}
	c.seen[ns] = o
	return o.project, o.environment, o.known, nil
}

// jobDefaultBackoffLimit is the Job CRD default for spec.backoffLimit.
const jobDefaultBackoffLimit = 3

func exportJob(spec map[string]interface{}) JobSpec {
	job := JobSpec{}
	if v, ok := spec["image"].(string); ok {
		job.Image = v
	}
	if v, ok := spec["schedule"].(string); ok {
		job.Schedule = v
	}
	if cmd := extractStringSlice(spec, "command"); len(cmd) > 0 {
		job.Command = cmd
	}
	if env := extractStringMap(spec, "env"); len(env) > 0 {
		job.Env = env
	}
	if r := extractStringMap(spec, "resources"); len(r) > 0 {
		job.Resources = &JobResourceSpec{CPURequest: r["cpuRequest"], CPULimit: r["cpuLimit"], MemoryRequest: r["memoryRequest"], MemoryLimit: r["memoryLimit"]}
	}
	if refs := extractStringSlice(spec, "secretRefs"); len(refs) > 0 {
		job.SecretRefs = refs
	}
	if v, ok := spec["backoffLimit"].(int64); ok && v != jobDefaultBackoffLimit {
		job.BackoffLimit = int32Ptr(v)
	}
	return job
}

// copiesOf reads spec.copies, or nil when it is unset.
func copiesOf(spec map[string]interface{}) *int32 {
	v, found, _ := unstructured.NestedInt64(spec, "copies")
	if !found {
		return nil
	}
	n := int32(v) //nolint:gosec // G115: the CRD bounds copies to 1 or 2.
	return &n
}
