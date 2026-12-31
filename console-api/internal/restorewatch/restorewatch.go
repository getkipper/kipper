// Package restorewatch requests cancellation of pending Velero volume restores
// that have lost their target pods.
package restorewatch

import (
	"context"
	"fmt"
	"log"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/getkipper/kipper/controller/pkg/backupscope"
)

const (
	veleroNamespace = "velero"

	// startGrace gives the node agent time to pick up a restore and the API
	// time to report a newly created pod.
	startGrace = time.Minute
)

var (
	restoreGVR = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "restores"}
	volumeGVR  = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "podvolumerestores"}
)

// Run checks for abandoned volume restores immediately and every interval
// until ctx is canceled. It logs errors and retries on the next tick.
// A nonpositive interval causes a panic.
func Run(ctx context.Context, client kubernetes.Interface, dyn dynamic.Interface, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := CancelAbandoned(ctx, client, dyn, time.Now()); err != nil && ctx.Err() == nil {
			log.Printf("restore watch could not finish checking volume restores: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// CancelAbandoned requests cancellation of pending volume restores at least
// one minute old as of now if their parent restore is in progress and their
// target pod is missing or has a different UID. For example, an app controller
// can remove a redundant restored pod. Waiting for that pod can delay later
// restores and exhaust the CLI's four-hour wait limit.
//
// Each request sets backupscope.PodReplacedAnnotation. A missing Velero
// Restore API is a no-op. The first API error stops the scan, except when
// a volume restore changes or disappears before the patch succeeds.
func CancelAbandoned(ctx context.Context, client kubernetes.Interface, dyn dynamic.Interface, now time.Time) error {
	restores, err := dyn.Resource(restoreGVR).Namespace(veleroNamespace).List(ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("listing restores: %w", err)
	}
	running := map[string]bool{}
	for _, r := range restores.Items {
		if phase, _, _ := unstructured.NestedString(r.Object, "status", "phase"); phase == "InProgress" {
			running[string(r.GetUID())] = true
		}
	}
	if len(running) == 0 {
		return nil
	}

	volumes, err := dyn.Resource(volumeGVR).Namespace(veleroNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("listing volume restores: %w", err)
	}
	for i := range volumes.Items {
		v := &volumes.Items[i]
		if !running[v.GetLabels()["velero.io/restore-uid"]] || !waitingToStart(v) || now.Sub(v.GetCreationTimestamp().Time) < startGrace {
			continue
		}
		gone, err := podGone(ctx, client, v)
		if err != nil {
			return err
		}
		if !gone {
			continue
		}
		// A version conflict defers the decision to the next scan so a restore
		// that just started can continue.
		patch := fmt.Appendf(nil, `{"metadata":{"uid":%q,"resourceVersion":%q,"annotations":{%q:"true"}},"spec":{"cancel":true}}`,
			v.GetUID(), v.GetResourceVersion(), backupscope.PodReplacedAnnotation)
		_, err = dyn.Resource(volumeGVR).Namespace(veleroNamespace).Patch(ctx, v.GetName(), types.MergePatchType, patch, metav1.PatchOptions{})
		if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("canceling volume restore %s: %w", v.GetName(), err)
		}
		log.Printf("restore watch requested cancellation of volume restore %s because its original pod is gone", v.GetName())
	}
	return nil
}

func waitingToStart(v *unstructured.Unstructured) bool {
	phase, _, _ := unstructured.NestedString(v.Object, "status", "phase")
	canceled, _, _ := unstructured.NestedBool(v.Object, "spec", "cancel")
	return (phase == "" || phase == "New") && !canceled
}

// podGone reports whether the target pod disappeared or changed UID.
// An incomplete pod reference returns false to avoid canceling a valid restore.
func podGone(ctx context.Context, client kubernetes.Interface, v *unstructured.Unstructured) (bool, error) {
	namespace, _, _ := unstructured.NestedString(v.Object, "spec", "pod", "namespace")
	name, _, _ := unstructured.NestedString(v.Object, "spec", "pod", "name")
	uid, _, _ := unstructured.NestedString(v.Object, "spec", "pod", "uid")
	if namespace == "" || name == "" || uid == "" {
		return false, nil
	}
	pod, err := client.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading pod %s/%s: %w", namespace, name, err)
	}
	return string(pod.UID) != uid, nil
}
