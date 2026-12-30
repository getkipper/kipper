package cmd

import (
	"context"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/getkipper/kipper/controller/pkg/consistentdump"
	"github.com/getkipper/kipper/kip/internal/manifest"
)

// consistentBackupsOnCreate enables dumps for Postgres and MySQL unless explicitly
// disabled. Other service types reject an explicit true value and accept false.
func consistentBackupsOnCreate(serviceType string, set, value bool) (bool, error) {
	if !consistentdump.Supported(serviceType) {
		if set && value {
			return false, fmt.Errorf("--consistent-backups is supported for postgres and mysql services only")
		}
		return false, nil
	}
	return !set || value, nil
}

// setConsistentBackups patches spec.consistentBackups for Postgres or MySQL
// and reports whether the setting changed.
func setConsistentBackups(ctx context.Context, dyn dynamic.Interface, namespace, name string, on bool) (bool, error) {
	svc, err := dyn.Resource(manifest.ServiceGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("reading service %s: %w", name, err)
	}
	if t, _, _ := unstructured.NestedString(svc.Object, "spec", "type"); !consistentdump.Supported(t) {
		return false, fmt.Errorf("--consistent-backups is supported for postgres and mysql services only. %s is %s", name, t)
	}
	current, _, _ := unstructured.NestedBool(svc.Object, "spec", "consistentBackups")
	if current == on {
		return false, nil
	}
	patch := []byte(fmt.Sprintf(`{"spec":{"consistentBackups":%t}}`, on))
	if _, err := dyn.Resource(manifest.ServiceGVR).Namespace(namespace).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return false, fmt.Errorf("setting consistent backups on %s: %w", name, err)
	}
	return true, nil
}

// confirmDumpHook waits for the dump hook to reach the service's pod template.
// Older versions of console-api can save the setting without adding a hook
// for this service type.
func confirmDumpHook(parent context.Context, client kubernetes.Interface, namespace, name string, within time.Duration) error {
	ctx, cancel := context.WithTimeout(parent, within)
	defer cancel()
	var lastErr error
	for {
		sts, err := client.AppsV1().StatefulSets(namespace).Get(ctx, name, metav1.GetOptions{})
		if err == nil && sts.Spec.Template.Annotations[consistentdump.HookAnnotation] != "" {
			return nil
		}
		if err == nil || ctx.Err() == nil {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("kip saved the setting but could not read the StatefulSet for %s to confirm the dump hook: %w", name, lastErr)
			}
			return fmt.Errorf("kip saved the setting, but backups do not yet include a dump of %s. Run kip service info to check for a storage move, a change in the number of copies, or a missing TLS certificate. Any of these can delay setup. If none is pending, try again in a few minutes. If you see this message again, console-api probably predates dump support for this service type. Run kip upgrade", name)
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}
