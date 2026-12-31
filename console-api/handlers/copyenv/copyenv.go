// Package copyenv copies every Kipper-owned spec from one project
// environment (a Kubernetes namespace) into another. It is the engine
// behind "create environment with copy_from=<source>" and the future
// copy-environment wizard.
//
// Phase 1 behaviour: deep-copy App, Service, Volume, Function, Job CRs
// and user-owned Secrets. Service credentials regenerate (the service
// reconciler does that when it sees a fresh Service CR). PVC data does
// not follow — Volumes start empty in the target. Routes are intentionally
// dropped from copied apps to avoid Ingress / cert-manager conflicts with
// the source environment.
//
// Phase 2 will plug in per-resource overrides (route hostnames, env-var
// edits, secret rotation). Phase 3 will add data migration for databases
// and PVCs. The Plan/Execute split here exists to make those additions
// non-breaking — new operation kinds slot in without touching the planner
// shape.
package copyenv

import (
	"context"
	goerrors "errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
	"github.com/getkipper/kipper/console-api/domain"
	"github.com/getkipper/kipper/console-api/internal/resourcebounds"
	"github.com/getkipper/kipper/console-api/internal/workloadname"
	"github.com/getkipper/kipper/controller/pkg/applink"
	"github.com/getkipper/kipper/controller/pkg/appowner"
	"github.com/getkipper/kipper/controller/pkg/basicauth"
	"github.com/getkipper/kipper/controller/pkg/deployhistory"
	"github.com/getkipper/kipper/controller/pkg/labels"
	"github.com/getkipper/kipper/controller/pkg/platform"
	"github.com/getkipper/kipper/controller/pkg/workload"
)

// Options controls what gets copied. Phase 1 honours Source/Target plus
// the route-related fields. Phase 2 adds Overrides, which the wizard fills
// in from user input collected before submit.
type Options struct {
	// Source is the namespace to read from (e.g. "myapp-test").
	Source string
	// Target is the namespace to write into (e.g. "myapp-prod").
	Target string
	// TargetEnv is the environment name (e.g. "prod"). Used to build
	// per-env hostnames. Defaults to a derived value if empty (everything
	// after the project prefix in Target).
	TargetEnv string
	// ClusterDomain is the operator's CLUSTER_DOMAIN — example.com,
	// example.kipper.run, etc. Required when AssignDefaultRoutes is true.
	ClusterDomain string
	// AssignDefaultRoutes controls whether copied apps get a fresh
	// per-env hostname automatically. When true, each app that had a
	// route in the source env gets a route in the target env pointing
	// to <app>-<env>.<clusterDomain>. When false, copied apps have no
	// route until the user sets one. Per-app overrides in AppOverrides
	// take precedence over this default behaviour.
	AssignDefaultRoutes bool
	// AppOverrides applies per-app changes from the wizard. The map is
	// keyed by source-app name. Empty / nil means "no overrides; copy
	// verbatim (with the auto-route from AssignDefaultRoutes)".
	AppOverrides map[string]AppOverride
}

// AppOverride captures the wizard's per-app edits. Pointer fields
// distinguish "not set, leave source as-is" from a deliberate value:
//   - Route nil      → no override (auto-host or source route, per
//     AssignDefaultRoutes)
//   - Route non-nil  → use these exact route values
//   - Env nil        → no override (copy source env verbatim)
//   - Env non-nil    → replace env map wholesale with the wizard's value
//   - Replicas nil   → no override
//   - Resources nil  → no override
type AppOverride struct {
	Route     *RouteOverride         `json:"route,omitempty"`
	Env       map[string]string      `json:"env,omitempty"`
	Replicas  *int32                 `json:"replicas,omitempty"`
	Resources *kipperv1.AppResources `json:"resources,omitempty"`
}

// RouteOverride is the wizard's preferred hostname / path for an app. An
// empty Host means "drop the route entirely" (the wizard's "skip" option).
type RouteOverride struct {
	Host string `json:"host"`
	Path string `json:"path,omitempty"`
}

// Summary tells the caller (and the user) what happened.
type Summary struct {
	Apps      int      `json:"apps"`
	Services  int      `json:"services"`
	Volumes   int      `json:"volumes"`
	Functions int      `json:"functions"`
	Jobs      int      `json:"jobs"`
	Secrets   int      `json:"secrets"`
	Warnings  []string `json:"warnings,omitempty"`
}

// Copier orchestrates the copy. CR-typed clients handle the Kipper CRs;
// the typed kubernetes client handles raw Secrets.
type Copier struct {
	CRClient crclient.Client
	Client   kubernetes.Interface
}

// Run lists every supported resource in opts.Source and creates a
// deep-copied equivalent in opts.Target. Errors short-circuit the rest of
// the run — the caller is responsible for cleanup if a partial copy is
// unacceptable. For Phase 1 we accept partial state: each resource kind
// is independent, and re-running the copy is safe for kinds that AlreadyExist
// (we treat that as "fine, leave it alone").
func (c *Copier) Run(ctx context.Context, opts Options) (Summary, error) {
	var s Summary
	if opts.Source == "" || opts.Target == "" {
		return s, fmt.Errorf("source and target namespaces are required")
	}
	if opts.Source == opts.Target {
		return s, fmt.Errorf("source and target must differ")
	}
	if err := c.refuseCopiesNotOffered(ctx, opts.Source); err != nil {
		return s, err
	}

	copiedApps, appWarnings, err := c.copyApps(ctx, opts)
	if err != nil {
		return s, fmt.Errorf("copying apps: %w", err)
	}
	s.Apps = len(copiedApps)
	s.Warnings = append(s.Warnings, appWarnings...)

	services, err := c.copyServices(ctx, opts)
	if err != nil {
		return s, fmt.Errorf("copying services: %w", err)
	}
	s.Services = services

	volumes, err := c.copyVolumes(ctx, opts)
	if err != nil {
		return s, fmt.Errorf("copying volumes: %w", err)
	}
	s.Volumes = volumes

	functions, functionWarnings, err := c.copyFunctions(ctx, opts)
	if err != nil {
		return s, fmt.Errorf("copying functions: %w", err)
	}
	s.Functions = functions
	s.Warnings = append(s.Warnings, functionWarnings...)

	jobs, jobWarnings, err := c.copyJobs(ctx, opts)
	if err != nil {
		return s, fmt.Errorf("copying jobs: %w", err)
	}
	s.Jobs = jobs
	s.Warnings = append(s.Warnings, jobWarnings...)

	secrets, warnings, err := c.copySecrets(ctx, opts, copiedApps)
	if err != nil {
		return s, fmt.Errorf("copying secrets: %w", err)
	}
	s.Secrets = secrets
	s.Warnings = append(s.Warnings, warnings...)

	if s.Apps > 0 && opts.AssignDefaultRoutes && opts.ClusterDomain != "" {
		s.Warnings = append(s.Warnings, fmt.Sprintf(
			"Apps with a route in %s were given fresh hostnames under *.%s. Open them in a browser to confirm. Use the route panel to switch to a custom domain when you're ready.",
			opts.Source, opts.ClusterDomain,
		))
	} else if s.Apps > 0 {
		s.Warnings = append(s.Warnings,
			"Routes were not copied. Set the public hostname for each app in the new environment via the route panel.",
		)
	}
	return s, nil
}

// copyApps lists App CRs in the source namespace and creates fresh copies
// in the target namespace. Identity/status fields are cleared so the API
// server accepts the create. The source route is replaced with a fresh
// per-env hostname (see newAppForTarget) to avoid the Ingress/cert
// conflict that a literal copy would cause. It returns the source and target
// UIDs of each app it created, by name.
func (c *Copier) copyApps(ctx context.Context, opts Options) (map[string]copiedApp, []string, error) {
	var src kipperv1.AppList
	if err := c.CRClient.List(ctx, &src, crclient.InNamespace(opts.Source)); err != nil {
		return nil, nil, err
	}

	copiedApps := map[string]copiedApp{}
	var warnings []string
	for i := range src.Items {
		copied, dropped := newAppForTarget(&src.Items[i], opts)
		// Skipped rather than fatal, because a copy is best-effort by contract
		// and aborting here would leave the later steps (secrets among them)
		// undone over one name.
		release, err := workloadname.Reserve(ctx, c.CRClient, copied.Namespace, copied.Name, "app")
		if err != nil {
			// A name another kind holds is this copy's to skip. Anything else is
			// the cluster failing to answer, which the run reports rather than
			// turning into a workload quietly missing from the new environment.
			if !nameTaken(err) {
				return copiedApps, warnings, fmt.Errorf("reserving %s/%s: %w", copied.Namespace, copied.Name, err)
			}
			warnings = append(warnings, err.Error())
			continue
		}
		// Create copied values as held until their ownership is claimed below.
		// Explicit wizard overrides count as user values immediately.
		user, overridden := userValuesForTarget(&src.Items[i], opts)
		creator := resourcebounds.HeldManager
		if overridden {
			creator = resourcebounds.CopyManager
		}
		if err := crclient.WithFieldOwner(c.CRClient, creator).Create(ctx, copied); err != nil {
			// AlreadyExists means the target already has this workload, so the
			// reservation just made is its own first claim and stands.
			if !errors.IsAlreadyExists(err) {
				release()
			}
			if errors.IsAlreadyExists(err) {
				continue
			}
			return copiedApps, warnings, fmt.Errorf("creating app %s/%s: %w", copied.Namespace, copied.Name, err)
		}
		// A dependency the copy could not bring along is the operator's to
		// re-establish, and saying nothing leaves them to discover it as a
		// connection that stopped working.
		if len(dropped) > 0 {
			warnings = append(warnings, fmt.Sprintf(
				"%s no longer links to %s: a link outside this project's environment is not copied; re-link it if the new environment needs it",
				copied.Name, strings.Join(dropped, ", ")))
		}
		if copied.Spec.Stopped != nil {
			warnings = append(warnings, fmt.Sprintf(
				"%s is stopped in %s and arrives stopped; start it in the new environment when it should run", copied.Name, opts.Source))
		}
		if err := resourcebounds.ClaimQuantities(ctx, c.CRClient, &kipperv1.App{}, copied.Namespace, copied.Name,
			resourcebounds.CopyManager, copied.ResourceVersion, user); err != nil {
			warnings = append(warnings, fmt.Sprintf("%s: its CPU and memory values are held until you confirm them in the new environment: %v", copied.Name, err))
		}
		copiedApps[src.Items[i].Name] = copiedApp{source: src.Items[i].UID, target: copied.UID}
	}
	return copiedApps, warnings, nil
}

// copiedApp holds the identities of one app the copy created.
type copiedApp struct {
	source, target types.UID
}

// userValuesForTarget returns values to claim on the target. An explicit
// resource override already belongs to the user and needs no separate claim.
func userValuesForTarget(src *kipperv1.App, opts Options) (map[string]string, bool) {
	if override, ok := opts.AppOverrides[src.Name]; ok && override.Resources != nil {
		return nil, true
	}
	_, user := resourcebounds.CarriedQuantities(src)
	return user, false
}

func newAppForTarget(src *kipperv1.App, opts Options) (*kipperv1.App, []string) {
	annotations, _ := deployhistory.Record(cleanedPromotionAnnotations(src.Annotations), "",
		deployhistory.Entry{Image: src.Spec.Image, Trigger: deployhistory.TriggerManual})
	out := &kipperv1.App{
		ObjectMeta: metav1.ObjectMeta{
			Name:        src.Name,
			Namespace:   opts.Target,
			Labels:      copyMap(src.Labels),
			Annotations: annotations,
		},
		Spec: *src.Spec.DeepCopy(),
	}
	// Carry user and held values; let the target choose automatic values.
	out.Spec.Resources, _ = resourcebounds.CarriedQuantities(src)

	override, hasOverride := opts.AppOverrides[src.Name]

	// Env: wizard sends the full map (not a partial diff) so it overrides
	// wholesale when present.
	if hasOverride && override.Env != nil {
		out.Spec.Env = copyMap(override.Env)
	}

	// Links follow the same rule routes do: a dependency that names the source
	// environment must not silently reach back into it from the copy. One inside
	// the project moves to the target environment, which is the same app one
	// environment along. One naming another project is dropped with its URL —
	// the equivalent over there may not exist, may not have consented, and
	// guessing which environment was meant is not something a copy should do.
	// Left as they were, a fresh prod environment would depend on a test-side
	// backend and look entirely healthy doing it.
	//
	droppedLinks := rewriteLinksForTarget(out, opts)

	// Replicas / Resources: pointer-set means "use this", nil means
	// "leave source value alone".
	if hasOverride && override.Replicas != nil {
		r := *override.Replicas
		out.Spec.Replicas = &r
	}
	if hasOverride && override.Resources != nil {
		out.Spec.Resources = *override.Resources
	}

	// Routes — three cases in priority order:
	//   1. Wizard route override → use those exact values
	//   2. AssignDefaultRoutes + source had a route → fresh auto-host
	//   3. Otherwise → no route
	switch {
	case hasOverride && override.Route != nil:
		if override.Route.Host == "" {
			out.Spec.Route = nil
		} else {
			route := &kipperv1.AppRoute{}
			if src.Spec.Route != nil {
				route = src.Spec.Route.DeepCopy()
			}
			route.Host = override.Route.Host
			route.Path = override.Route.Path
			if route.Path == "" {
				route.Path = "/"
			}
			out.Spec.Route = route
		}
	case src.Spec.Route != nil && opts.AssignDefaultRoutes && opts.ClusterDomain != "":
		newHost := defaultHostFor(src.Name, opts.TargetEnv, opts.ClusterDomain)
		if newHost == "" {
			out.Spec.Route = nil
		} else {
			route := src.Spec.Route.DeepCopy()
			route.Host = newHost
			if route.Path == "" {
				route.Path = "/"
			}
			out.Spec.Route = route
		}
	default:
		out.Spec.Route = nil
	}

	return out, droppedLinks
}

// defaultHostFor builds the per-env hostname for a freshly-copied app.
// It reuses the SubdomainFor convention so kipper.run-style joins (with a
// hyphen) and custom-domain joins (with a dot) come out consistent with
// the rest of the system.
func defaultHostFor(appName, envName, clusterDomain string) string {
	if clusterDomain == "" {
		return ""
	}
	prefix := appName
	if envName != "" && envName != "default" {
		prefix = appName + "-" + envName
	}
	return domain.SubdomainFor(prefix, strings.TrimPrefix(clusterDomain, "."))
}

// refuseCopiesNotOffered refuses, before anything is copied, a source whose
// services or volumes have two copies while the cluster offers one. The copy
// keeps each object's copies, and console-api is not bound by the admission
// policy that enforces the offer, so the offer is checked here.
func (c *Copier) refuseCopiesNotOffered(ctx context.Context, source string) error {
	var pc kipperv1.PlatformConfig
	if err := c.CRClient.Get(ctx, crclient.ObjectKey{Name: "platform"}, &pc); err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("reading the copies offer: %w", err)
	}
	if platform.OfferedCopies(pc.Spec.MaxCopies) >= platform.MaxCopies {
		return nil
	}
	var services kipperv1.ServiceList
	if err := c.CRClient.List(ctx, &services, crclient.InNamespace(source)); err != nil {
		return err
	}
	var volumes kipperv1.VolumeList
	if err := c.CRClient.List(ctx, &volumes, crclient.InNamespace(source)); err != nil {
		return err
	}
	var two []string
	for i := range services.Items {
		if platform.WantsTwoCopies(services.Items[i].Spec.Copies) {
			two = append(two, "service "+services.Items[i].Name)
		}
	}
	for i := range volumes.Items {
		if platform.WantsTwoCopies(volumes.Items[i].Spec.Copies) {
			two = append(two, "volume "+volumes.Items[i].Name)
		}
	}
	if len(two) == 0 {
		return nil
	}
	verb := "have"
	if len(two) == 1 {
		verb = "has"
	}
	return fmt.Errorf("%s %s two copies, and this cluster offers one, so nothing was copied. An admin can offer two with 'kip cluster storage --max-copies 2'",
		strings.Join(two, ", "), verb)
}

// copyServices deep-copies Service CRs. Status is dropped so the new
// service reconciles from a clean slate; credentials regenerate on first
// reconcile of the new resource.
func (c *Copier) copyServices(ctx context.Context, opts Options) (int, error) {
	var src kipperv1.ServiceList
	if err := c.CRClient.List(ctx, &src, crclient.InNamespace(opts.Source)); err != nil {
		return 0, err
	}

	count := 0
	for i := range src.Items {
		out := &kipperv1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:        src.Items[i].Name,
				Namespace:   opts.Target,
				Labels:      copyMap(src.Items[i].Labels),
				Annotations: copyMap(src.Items[i].Annotations),
			},
			Spec: *src.Items[i].Spec.DeepCopy(),
		}
		if err := c.CRClient.Create(ctx, out); err != nil {
			if errors.IsAlreadyExists(err) {
				continue
			}
			return count, fmt.Errorf("creating service %s/%s: %w", out.Namespace, out.Name, err)
		}
		count++
	}
	return count, nil
}

// copyVolumes deep-copies Volume CRs. The volume reconciler creates a
// fresh, empty PVC in the target namespace; PVC data does not follow
// (data migration is Phase 3).
func (c *Copier) copyVolumes(ctx context.Context, opts Options) (int, error) {
	var src kipperv1.VolumeList
	if err := c.CRClient.List(ctx, &src, crclient.InNamespace(opts.Source)); err != nil {
		return 0, err
	}

	count := 0
	for i := range src.Items {
		out := &kipperv1.Volume{
			ObjectMeta: metav1.ObjectMeta{
				Name:        src.Items[i].Name,
				Namespace:   opts.Target,
				Labels:      copyMap(src.Items[i].Labels),
				Annotations: copyMap(src.Items[i].Annotations),
			},
			Spec: *src.Items[i].Spec.DeepCopy(),
		}
		if err := c.CRClient.Create(ctx, out); err != nil {
			if errors.IsAlreadyExists(err) {
				continue
			}
			return count, fmt.Errorf("creating volume %s/%s: %w", out.Namespace, out.Name, err)
		}
		count++
	}
	return count, nil
}

func (c *Copier) copyFunctions(ctx context.Context, opts Options) (int, []string, error) {
	var src kipperv1.FunctionList
	if err := c.CRClient.List(ctx, &src, crclient.InNamespace(opts.Source)); err != nil {
		return 0, nil, err
	}

	count := 0
	var warnings []string
	for i := range src.Items {
		out := &kipperv1.Function{
			ObjectMeta: metav1.ObjectMeta{
				Name:        src.Items[i].Name,
				Namespace:   opts.Target,
				Labels:      copyMap(src.Items[i].Labels),
				Annotations: copyMap(src.Items[i].Annotations),
			},
			Spec: *src.Items[i].Spec.DeepCopy(),
		}
		release, reserveErr := workloadname.Reserve(ctx, c.CRClient, out.Namespace, out.Name, "function")
		if reserveErr != nil {
			// See copyApps: a taken name is a skip with a warning, an unanswered
			// cluster is an error.
			if !nameTaken(reserveErr) {
				return count, warnings, fmt.Errorf("reserving %s/%s: %w", out.Namespace, out.Name, reserveErr)
			}
			warnings = append(warnings, reserveErr.Error())
			continue
		}
		if err := c.CRClient.Create(ctx, out); err != nil {
			// See copyApps: AlreadyExists leaves the reservation standing.
			if !errors.IsAlreadyExists(err) {
				release()
			}
			if errors.IsAlreadyExists(err) {
				continue
			}
			return count, warnings, fmt.Errorf("creating function %s/%s: %w", out.Namespace, out.Name, err)
		}
		count++
	}
	return count, warnings, nil
}

func (c *Copier) copyJobs(ctx context.Context, opts Options) (int, []string, error) {
	var src kipperv1.JobList
	if err := c.CRClient.List(ctx, &src, crclient.InNamespace(opts.Source)); err != nil {
		return 0, nil, err
	}

	count := 0
	var warnings []string
	for i := range src.Items {
		out := &kipperv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:        src.Items[i].Name,
				Namespace:   opts.Target,
				Labels:      copyMap(src.Items[i].Labels),
				Annotations: copyMap(src.Items[i].Annotations),
			},
			Spec: *src.Items[i].Spec.DeepCopy(),
		}
		release, reserveErr := workloadname.Reserve(ctx, c.CRClient, out.Namespace, out.Name, "job")
		if reserveErr != nil {
			// See copyApps: a taken name is a skip with a warning, an unanswered
			// cluster is an error.
			if !nameTaken(reserveErr) {
				return count, warnings, fmt.Errorf("reserving %s/%s: %w", out.Namespace, out.Name, reserveErr)
			}
			warnings = append(warnings, reserveErr.Error())
			continue
		}
		if err := c.CRClient.Create(ctx, out); err != nil {
			// See copyApps: AlreadyExists leaves the reservation standing.
			if !errors.IsAlreadyExists(err) {
				release()
			}
			if errors.IsAlreadyExists(err) {
				continue
			}
			return count, warnings, fmt.Errorf("creating job %s/%s: %w", out.Namespace, out.Name, err)
		}
		count++
	}
	return count, warnings, nil
}

// copySecrets copies eligible Kipper-managed Secrets, preserving their data.
// Service credentials and TLS Secrets are regenerated by their controllers.
// App bindings are regenerated against the new service, and workload
// reconcilers stage system-managed registry pull Secrets on demand. These
// Secrets are skipped, along with controller-owned Secrets recreated from
// their specs. Basic-auth users of an App in copiedApps are an exception
// because the App spec contains no basic-auth credentials. Each copied users
// Secret belongs to the target App so it is garbage-collected with that App.
func (c *Copier) copySecrets(ctx context.Context, opts Options, copiedApps map[string]copiedApp) (int, []string, error) {
	list, err := c.Client.CoreV1().Secrets(opts.Source).List(ctx, metav1.ListOptions{
		LabelSelector: "app.kubernetes.io/managed-by=kipper",
	})
	if err != nil {
		return 0, nil, err
	}

	sources := make(map[string]types.UID, len(copiedApps))
	for name, app := range copiedApps {
		sources[name] = app.source
	}

	var warnings []string
	count := 0
	for i := range list.Items {
		s := &list.Items[i]
		if SkipsSecret(s, sources) {
			continue
		}
		out := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:        s.Name,
				Namespace:   opts.Target,
				Labels:      copyMap(s.Labels),
				Annotations: copyMap(s.Annotations),
			},
			Type: s.Type,
			Data: copyByteMap(s.Data),
		}
		// Pin ownership to the target App's UID so a replacement App cannot
		// use these users.
		if name, isUsers := basicauth.AppName(s.Name); isUsers {
			app, copied := copiedApps[name]
			if !copied || app.target == "" {
				continue
			}
			out.OwnerReferences = []metav1.OwnerReference{appowner.Reference(kipperv1.GroupVersion.String(), name, app.target)}
		}
		if _, err := c.Client.CoreV1().Secrets(opts.Target).Create(ctx, out, metav1.CreateOptions{}); err != nil {
			if errors.IsAlreadyExists(err) {
				continue
			}
			warnings = append(warnings, fmt.Sprintf("could not copy secret %s: %v", s.Name, err))
			continue
		}
		count++
	}
	return count, warnings, nil
}

// AppUIDs maps each app's name to its UID, as SkipsSecret expects.
func AppUIDs(apps []kipperv1.App) map[string]types.UID {
	uids := make(map[string]types.UID, len(apps))
	for i := range apps {
		uids[apps[i].Name] = apps[i].UID
	}
	return uids
}

// SkipsSecret reports whether copying should omit a non-nil Secret.
// Callers must select Kipper-managed Secrets. Service, TLS, binding, and
// registry Secrets are omitted. Controller-owned Secrets are also omitted,
// except basic-auth users owned by the eligible kipper.run App.
//
// appUIDs maps eligible source app names to their UIDs. Basic-auth users must
// be named for an app in that map, even if unowned. Users awaiting deletion
// or owned by a kipper.run App with a different UID are omitted to keep users
// of a previous or replacement App out of the target copy.
func SkipsSecret(s *corev1.Secret, appUIDs map[string]types.UID) bool {
	// Routes select users Secrets by name, so even unowned Secrets could
	// grant access to a target App with the same name.
	if app, isUsers := basicauth.AppName(s.Name); isUsers {
		uid, eligible := appUIDs[app]
		// Match the route's ownership check to keep another App's users out.
		if !eligible || s.DeletionTimestamp != nil || appowner.OwnedByAnotherApp(s.OwnerReferences, uid) {
			return true
		}
	}
	if _, ok := s.Labels["kipper.run/service-type"]; ok {
		return true
	}
	if _, ok := s.Labels[labels.TLSFor]; ok {
		return true
	}
	if s.Labels[labels.Binding] == "true" {
		return true
	}
	if s.Labels["kipper.run/registry"] == "true" {
		return true
	}
	for _, ref := range s.OwnerReferences {
		// People supply basic-auth users, so the App controller cannot recreate
		// them from the spec. Eligible users must be copied to the target App.
		if ref.Kind == "App" && strings.HasPrefix(ref.APIVersion, "kipper.run/") && s.Name == basicauth.SecretName(ref.Name) {
			continue
		}
		if ref.Controller != nil && *ref.Controller {
			return true
		}
	}
	return false
}

// cleanedPromotionAnnotations omits source history and promotion metadata.
// A new environment starts its own history. Inheriting promoted-from=test,
// for example, would incorrectly show a promotion to production.
func cleanedPromotionAnnotations(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	skip := map[string]struct{}{
		"kipper.run/promoted-from":  {},
		"kipper.run/promoted-at":    {},
		"kipper.run/promoted-image": {},
		deployhistory.Annotation:    {},
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		if _, drop := skip[k]; drop {
			continue
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func copyMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func copyByteMap(in map[string][]byte) map[string][]byte {
	if in == nil {
		return nil
	}
	out := make(map[string][]byte, len(in))
	for k, v := range in {
		cp := make([]byte, len(v))
		copy(cp, v)
		out[k] = cp
	}
	return out
}

// rewriteLinksForTarget retargets links within the source environment to the
// copy's destination. It drops cross-project and cross-environment links, along
// with any legacy stored URL, so the copy requires explicit consent to those
// dependencies.
func rewriteLinksForTarget(app *kipperv1.App, opts Options) []string {
	if len(app.Spec.Links) == 0 {
		return nil
	}
	var dropped []string
	kept := make([]kipperv1.AppLink, 0, len(app.Spec.Links))
	for _, link := range app.Spec.Links {
		if link.Namespace == opts.Source {
			link.Namespace = opts.Target
			kept = append(kept, link)
			continue
		}
		dropped = append(dropped, fmt.Sprintf("%s/%s", link.Namespace, link.App))
		delete(app.Spec.Env, applink.EnvKey(link.App))
	}
	if len(kept) == 0 {
		app.Spec.Links = nil
	} else {
		app.Spec.Links = kept
	}
	return dropped
}

// nameTaken reports whether err is another kind holding the name, rather than
// the cluster failing to say who does.
func nameTaken(err error) bool {
	var taken workload.NameTakenError
	return goerrors.As(err, &taken)
}
