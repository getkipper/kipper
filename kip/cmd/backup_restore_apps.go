package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/getkipper/kipper/controller/pkg/backupscope"
	"github.com/getkipper/kipper/controller/pkg/registrycred"
	"github.com/getkipper/kipper/kip/internal/deployer"
	"github.com/getkipper/kipper/kip/internal/velerolabel"
)

const platformNamespace = "kipper-system"

// imagePullWait limits how long kip polls for image pull results.
const imagePullWait = 90 * time.Second

// replacedVolume identifies a volume skipped because its restore pod disappeared.
type replacedVolume struct {
	Namespace, Pod, Volume string
}

// builtApp describes a restored app that references the cluster registry.
// A Git source allows a rebuild. Other images may have been promoted from
// another environment or pushed directly.
type builtApp struct {
	Namespace, Name, Image string
	Git                    bool
}

// errAppChanged prevents a rebuild from overriding an image change, a stop
// request or a pending or active build.
var errAppChanged = errors.New("the app changed since the restore")

// reportReplacedVolumes lists skipped volumes and reports whether they all
// belong to kipper-system and account for the full error count. A new cluster
// already runs its own platform pods and keeps their data.
func reportReplacedVolumes(ctx context.Context, s restoreSteps, restoreErrors int64, out io.Writer) bool {
	if s.replaced == nil {
		return false
	}
	replaced, err := s.replaced(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(out, "  ⚠  Could not check for skipped volumes: %v\n", err)
		return false
	}
	platformOnly := len(replaced) > 0
	for _, v := range replaced {
		if v.Namespace == platformNamespace {
			_, _ = fmt.Fprintf(out, "  ·  Kept this cluster's own data for volume %s of %s/%s\n", v.Volume, v.Namespace, v.Pod)
			continue
		}
		platformOnly = false
		_, _ = fmt.Fprintf(out, "  ⚠  Skipped volume %s of %s/%s because its restore pod disappeared. This can happen when the app is already running. Use --namespace-mapping to restore a copy and recover the files.\n", v.Volume, v.Namespace, v.Pod)
	}
	return platformOnly && restoreErrors == int64(len(replaced))
}

// rebuildMissingImages requests builds for missing Git app images that may
// exist only in the old cluster's registry. It prints instructions for
// unverified images. After an incomplete restore, it leaves rebuilds to the
// operator so a new version won't start with missing data.
//
// It returns an error if the image check fails. Otherwise, it reports failed
// build requests and missing images for apps without a Git source in one error.
func rebuildMissingImages(ctx context.Context, s restoreSteps, scope []string, out io.Writer, org string, complete bool) error {
	if s.missingImages == nil {
		return nil
	}
	apps, unknown, err := s.missingImages(ctx, scope)
	if err != nil {
		return fmt.Errorf("checking restored app images: %w", err)
	}
	for _, a := range unknown {
		_, _ = fmt.Fprintf(out, "  ·  kip could not verify the image for %s in %s. The app is stopped or its pods haven't confirmed whether the image is available. If the image is missing: %s\n", a.Name, a.Namespace, replaceImageHint(a, org))
	}
	var failed []string
	for _, a := range apps {
		if !a.Git {
			failed = append(failed, a.Namespace+"/"+a.Name)
			_, _ = fmt.Fprintf(out, "  ⚠  %s in %s requires an image missing from this cluster: %s\n     To replace it: %s\n", a.Name, a.Namespace, a.Image, replaceImageHint(a, org))
			continue
		}
		if !complete {
			_, _ = fmt.Fprintf(out, "  ⚠  The image for %s in %s is missing from this cluster. Check the restored data before rebuilding the app: %s\n", a.Name, a.Namespace, replaceImageHint(a, org))
			continue
		}
		err := s.rebuild(ctx, a)
		if errors.Is(err, errAppChanged) {
			_, _ = fmt.Fprintf(out, "  ·  Skipped the rebuild for %s in %s because the image changed, the app stopped or a build is already pending or running\n", a.Name, a.Namespace)
			continue
		}
		if err != nil {
			failed = append(failed, a.Namespace+"/"+a.Name)
			_, _ = fmt.Fprintf(out, "  ⚠  Could not rebuild %s: %v\n     To rebuild it: %s\n", a.Name, err, replaceImageHint(a, org))
			continue
		}
		_, _ = fmt.Fprintf(out, "  ✔  Rebuilding %s in %s from the current state of its branch because the image is missing from this cluster\n", a.Name, a.Namespace)
	}
	if len(failed) > 0 {
		return fmt.Errorf("these apps need their images on this cluster before they can start: %s", strings.Join(failed, ", "))
	}
	return nil
}

func readReplacedVolumes(ctx context.Context, dyn dynamic.Interface, restoreName string) ([]replacedVolume, error) {
	restore, err := dyn.Resource(restoreGVR).Namespace("velero").Get(ctx, restoreName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	list, err := dyn.Resource(podVolumeRestoreGVR).Namespace("velero").List(ctx, metav1.ListOptions{
		LabelSelector: "velero.io/restore-uid=" + string(restore.GetUID()),
	})
	if err != nil {
		return nil, err
	}
	var replaced []replacedVolume
	for _, v := range list.Items {
		phase, _, _ := unstructured.NestedString(v.Object, "status", "phase")
		if v.GetAnnotations()[backupscope.PodReplacedAnnotation] == "" || phase != "Canceled" {
			continue
		}
		var r replacedVolume
		r.Namespace, _, _ = unstructured.NestedString(v.Object, "spec", "pod", "namespace")
		r.Pod, _, _ = unstructured.NestedString(v.Object, "spec", "pod", "name")
		r.Volume, _, _ = unstructured.NestedString(v.Object, "spec", "volume")
		replaced = append(replaced, r)
	}
	return replaced, nil
}

// readMissingImages checks restored apps that reference the cluster registry.
// An empty scope includes all namespaces. It separates confirmed missing
// images from unknown results for stopped apps and inconclusive pulls after
// imagePullWait. Apps with an image ID need no further action.
func readMissingImages(ctx context.Context, clientset kubernetes.Interface, dyn dynamic.Interface, restoreName string, scope []string) (missing, unknown []builtApp, err error) {
	list, err := dyn.Resource(deployer.AppGVR).List(ctx, metav1.ListOptions{
		LabelSelector: "velero.io/restore-name=" + velerolabel.ValidName(restoreName),
	})
	if apierrors.IsNotFound(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var open []builtApp
	for i := range list.Items {
		a := &list.Items[i]
		image, _, _ := unstructured.NestedString(a.Object, "spec", "image")
		if !registrycred.IsClusterRegistryImage(image) || (len(scope) > 0 && !slices.Contains(scope, a.GetNamespace())) {
			continue
		}
		git, _, _ := unstructured.NestedMap(a.Object, "spec", "git")
		app := builtApp{Namespace: a.GetNamespace(), Name: a.GetName(), Image: image, Git: len(git) > 0}
		if _, stopped, _ := unstructured.NestedMap(a.Object, "spec", "stopped"); stopped {
			unknown = append(unknown, app)
			continue
		}
		open = append(open, app)
	}

	deadline := time.Now().Add(imagePullWait)
	for len(open) > 0 {
		var undecided []builtApp
		for _, a := range open {
			pods, err := clientset.CoreV1().Pods(a.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + a.Name})
			if err != nil {
				return missing, unknown, err
			}
			switch {
			case imageMissing(pods.Items, a):
				missing = append(missing, a)
			case !imagePresent(pods.Items, a):
				undecided = append(undecided, a)
			}
		}
		open = undecided
		if len(open) == 0 || time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return missing, unknown, errors.Join(errWaitStopped, ctx.Err())
		case <-time.After(5 * time.Second):
		}
	}
	return missing, append(unknown, open...), nil
}

// replaceImageHint returns a rebuild command or an alternative when the CLI
// cannot rebuild the app directly.
func replaceImageHint(app builtApp, org string) string {
	if !app.Git {
		return "rebuild the source app and run kip app promote again, or push the image to this cluster's registry"
	}
	if org != "" && !strings.HasPrefix(app.Namespace, org+"-") {
		return fmt.Sprintf("namespace %s is outside organization %s, so kip app rebuild cannot reach it. Rebuild the app in the console", app.Namespace, org)
	}
	return fmt.Sprintf("kip app rebuild %s --project %s%s", app.Name, app.Namespace, clusterFlag())
}

// requireUnchanged returns errAppChanged if the app is stopped, specifies
// a different image or has a pending or active build.
func requireUnchanged(ctx context.Context, dyn dynamic.Interface, app builtApp) error {
	live, err := dyn.Resource(deployer.AppGVR).Namespace(app.Namespace).Get(ctx, app.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	image, _, _ := unstructured.NestedString(live.Object, "spec", "image")
	_, stopped, _ := unstructured.NestedMap(live.Object, "spec", "stopped")
	build, _, _ := unstructured.NestedString(live.Object, "status", "build", "phase")
	if stopped || image != app.Image || build == "Pending" || build == "Building" {
		return errAppChanged
	}
	return nil
}

// imageMissing requires a pull error containing "not found" so a login or
// connectivity failure alone won't trigger a rebuild.
func imageMissing(pods []corev1.Pod, app builtApp) bool {
	return anyAppContainer(pods, app, func(c corev1.ContainerStatus) bool {
		w := c.State.Waiting
		return w != nil && (w.Reason == "ImagePullBackOff" || w.Reason == "ErrImagePull") && strings.Contains(w.Message, "not found")
	})
}

func imagePresent(pods []corev1.Pod, app builtApp) bool {
	return anyAppContainer(pods, app, func(c corev1.ContainerStatus) bool { return c.ImageID != "" })
}

// anyAppContainer matches only the named app container in pods configured
// with the restored image, excluding sidecars and other image revisions.
func anyAppContainer(pods []corev1.Pod, app builtApp, matches func(corev1.ContainerStatus) bool) bool {
	return slices.ContainsFunc(pods, func(p corev1.Pod) bool {
		current := slices.ContainsFunc(p.Spec.Containers, func(c corev1.Container) bool {
			return c.Name == app.Name && c.Image == app.Image
		})
		return current && slices.ContainsFunc(p.Status.ContainerStatuses, func(c corev1.ContainerStatus) bool {
			return c.Name == app.Name && matches(c)
		})
	})
}
