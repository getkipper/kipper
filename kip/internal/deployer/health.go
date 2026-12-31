package deployer

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"

	"github.com/getkipper/kipper/controller/pkg/healthcheck"
)

// HealthEdit merges supplied settings into an App's readiness and liveness checks.
// Setting Path alone selects HTTP readiness. Changing types clears unsupported
// settings, and auto restores automatic readiness. A nil LivenessPath preserves
// the liveness check. An empty string removes it.
type HealthEdit struct {
	Type                  string
	Path                  *string
	Port                  *int32
	StartupTimeoutSeconds *int32
	TimeoutSeconds        *int32
	LivenessPath          *string
}

// Any reports whether the edit includes any settings.
func (e HealthEdit) Any() bool {
	return e.LivenessPath != nil || e.ChangesReadiness()
}

// ChangesReadiness reports whether the edit sets any readiness option,
// including the startup timeout.
func (e HealthEdit) ChangesReadiness() bool {
	return e.Type != "" || e.Path != nil || e.Port != nil || e.StartupTimeoutSeconds != nil || e.TimeoutSeconds != nil
}

// UpdateHealth merges the supplied settings into the declared checks.
// Changes to a rendered probe trigger a rollout. The update can succeed
// but still return an error if the cluster discards a declared check.
func (d *Deployer) UpdateHealth(ctx context.Context, namespace, name string, edit HealthEdit) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		app, err := d.Dynamic.Resource(AppGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if errors.IsNotFound(err) {
				return fmt.Errorf("app %q not found", name)
			}
			return fmt.Errorf("getting app: %w", err)
		}
		spec, _, _ := unstructured.NestedMap(app.Object, "spec")
		if err := applyHealthEdit(spec, edit); err != nil {
			return err
		}
		app.Object["spec"] = spec
		written, err := d.Dynamic.Resource(AppGVR).Namespace(namespace).Update(ctx, app, metav1.UpdateOptions{})
		if err != nil {
			return fmt.Errorf("updating app: %w", err)
		}
		return RequireHealthStored(written, spec)
	})
}

// DroppedStartupTimeout returns the previous timeout in seconds if switching
// to automatic readiness would shorten startup time for a liveness check.
// Call it before saving the edit. It returns zero if the app cannot be read
// or the edit would not shorten startup time.
func (d *Deployer) DroppedStartupTimeout(ctx context.Context, namespace, name string, edit HealthEdit) int32 {
	if edit.Type != healthcheck.Auto {
		return 0
	}
	app, err := d.Dynamic.Resource(AppGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return 0
	}
	spec, _, _ := unstructured.NestedMap(app.Object, "spec")
	_, live := spec["liveness"]
	if edit.LivenessPath != nil {
		live = *edit.LivenessPath != ""
	}
	timeout := healthFromSpec(spec).StartupTimeoutSeconds
	if !live || timeout == nil || *timeout <= healthcheck.DefaultStartupTimeoutSeconds {
		return 0
	}
	return *timeout
}

// RequireHealthStored returns an error if the saved App lacks a health or
// liveness check present in the submitted spec. Older CRDs can silently drop
// these fields. A nil write result skips verification.
func RequireHealthStored(written *unstructured.Unstructured, sent map[string]interface{}) error {
	if written == nil {
		return nil
	}
	for _, check := range []string{"health", "liveness"} {
		if _, declared := sent[check]; !declared {
			continue
		}
		if _, found, _ := unstructured.NestedMap(written.Object, "spec", check); !found {
			return fmt.Errorf("the cluster discarded the %s check because its App schema predates %s checks. Run kip upgrade, then try again", check, check)
		}
	}
	return nil
}

// applyHealthEdit merges settings, removes fields unsupported by the
// selected type, and validates the result.
func applyHealthEdit(spec map[string]interface{}, edit HealthEdit) error {
	if edit.LivenessPath != nil {
		if err := applyLivenessPath(spec, *edit.LivenessPath); err != nil {
			return err
		}
	}
	if !edit.ChangesReadiness() {
		return nil
	}
	if edit.Type == healthcheck.Auto {
		delete(spec, "health")
		return nil
	}
	check := healthFromSpec(spec)
	if edit.Type != "" {
		check.Type = edit.Type
	}
	if edit.Path != nil {
		check.Path = *edit.Path
		if edit.Type == "" {
			check.Type = "http"
		}
	}
	for _, f := range []struct {
		from *int32
		to   **int32
	}{{edit.Port, &check.Port}, {edit.StartupTimeoutSeconds, &check.StartupTimeoutSeconds}, {edit.TimeoutSeconds, &check.TimeoutSeconds}} {
		if f.from != nil {
			v := *f.from
			*f.to = &v
		}
	}
	if check.Type == "" {
		return fmt.Errorf("choose a check with --health tcp or --health http --health-path <path>")
	}
	check.Normalize()
	port, _, _ := unstructured.NestedInt64(spec, "port")
	if err := check.Validate(int32(port)); err != nil { //nolint:gosec // the CRD bounds spec.port to a valid port
		return err
	}
	spec["health"] = healthToSpec(check)
	return nil
}

func applyLivenessPath(spec map[string]interface{}, path string) error {
	if path == "" {
		delete(spec, "liveness")
		return nil
	}
	if err := healthcheck.ValidateLivenessPath(path); err != nil {
		return err
	}
	spec["liveness"] = map[string]interface{}{"path": path}
	return nil
}

func healthFromSpec(spec map[string]interface{}) healthcheck.Check {
	h, _, _ := unstructured.NestedMap(spec, "health")
	num := func(key string) *int32 {
		v, found, _ := unstructured.NestedInt64(h, key)
		if !found {
			return nil
		}
		n := int32(v) //nolint:gosec // the CRD bounds every health number well inside int32
		return &n
	}
	typ, _, _ := unstructured.NestedString(h, "type")
	path, _, _ := unstructured.NestedString(h, "path")
	return healthcheck.Check{
		Type: typ, Path: path, Port: num("port"),
		StartupTimeoutSeconds: num("startupTimeoutSeconds"), TimeoutSeconds: num("timeoutSeconds"),
	}
}

func healthToSpec(c healthcheck.Check) map[string]interface{} {
	out := map[string]interface{}{"type": c.Type}
	if c.Path != "" {
		out["path"] = c.Path
	}
	for key, v := range map[string]*int32{"port": c.Port, "startupTimeoutSeconds": c.StartupTimeoutSeconds, "timeoutSeconds": c.TimeoutSeconds} {
		if v != nil {
			out[key] = int64(*v)
		}
	}
	return out
}
