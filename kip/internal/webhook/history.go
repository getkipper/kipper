package webhook

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"

	"github.com/getkipper/kipper/controller/pkg/deployhistory"
	"github.com/getkipper/kipper/kip/internal/deployer"
)

// GetHistory reads releases from the App, newest first. Missing or malformed
// history yields a nil slice. An error means the App could not be read.
func GetHistory(ctx context.Context, dyn dynamic.Interface, namespace, appName string) ([]deployhistory.Entry, error) {
	app, err := dyn.Resource(deployer.AppGVR).Namespace(namespace).Get(ctx, appName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("getting app: %w", err)
	}
	return deployhistory.Load(app.GetAnnotations()), nil
}

// Rollback sets the App's desired image, updates its release history, and
// returns the selected entry. A zero targetRevision selects the previous
// release. Rollback returns an error if the revision is unavailable or the
// App cannot be read or updated. The reconciler uses the App's image for
// the Deployment and would overwrite a direct change to the Deployment.
func Rollback(ctx context.Context, dyn dynamic.Interface, namespace, appName string, targetRevision int) (*deployhistory.Entry, error) {
	var target deployhistory.Entry
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		app, err := dyn.Resource(deployer.AppGVR).Namespace(namespace).Get(ctx, appName, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("getting app: %w", err)
		}

		history := deployhistory.Load(app.GetAnnotations())
		if targetRevision != 0 {
			// An older revision may have expired. Falling back to the previous
			// release would deploy an image the user never requested.
			t := findRevision(history, targetRevision)
			if t == nil {
				return fmt.Errorf("revision %d not found in deploy history", targetRevision)
			}
			target = *t
		} else {
			if len(history) < 2 {
				return fmt.Errorf("no previous version to roll back to")
			}
			target = history[1]
		}

		running, _, _ := unstructured.NestedString(app.Object, "spec", "image")
		if err := unstructured.SetNestedField(app.Object, target.Image, "spec", "image"); err != nil {
			return fmt.Errorf("setting image: %w", err)
		}

		annotations, _ := deployhistory.Record(app.GetAnnotations(), running,
			deployhistory.Entry{Image: target.Image, Commit: target.Commit, Trigger: "rollback"})
		app.SetAnnotations(annotations)

		_, err = dyn.Resource(deployer.AppGVR).Namespace(namespace).Update(ctx, app, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		return nil, err
	}
	return &target, nil
}

func findRevision(history []deployhistory.Entry, revision int) *deployhistory.Entry {
	for i := range history {
		if history[i].Revision == revision {
			return &history[i]
		}
	}
	return nil
}
