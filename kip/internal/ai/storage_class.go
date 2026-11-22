package ai

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/getkipper/kipper/controller/pkg/platform"
)

var platformConfigGVR = schema.GroupVersionResource{Group: "kipper.run", Version: "v1alpha1", Resource: "platformconfigs"}

// These user-data claim names match the installed releases and pinned charts.
// The Ollama model cache uses the cluster's default class.
const (
	mongoDBClaim     = "librechat-mongodb"
	meilisearchClaim = "librechat-meilisearch"
	qdrantClaim      = "qdrant-storage-qdrant-0"
	anythingLLMClaim = "anythingllm-storage-claim"
)

// dataClaimClass returns longhorn-single for an existing claim only if it already
// uses that class. Other existing classes return an empty string to omit the
// chart setting, since a claim's storage class is immutable.
// New claims use longhorn-single when PlatformConfig records Longhorn storage
// and that class exists. Volume encryption encrypts new volumes on this class
// when enabled. Otherwise, including a missing PlatformConfig, chart defaults
// apply. API read failures other than missing resources return an error.
func (i *Installer) dataClaimClass(ctx context.Context, claim string) (string, error) {
	pvc, err := i.Clientset.CoreV1().PersistentVolumeClaims(Namespace).Get(ctx, claim, metav1.GetOptions{})
	switch {
	case err == nil:
		return longhornOrDefault(pvc.Spec.StorageClassName), nil
	case !apierrors.IsNotFound(err):
		return "", fmt.Errorf("reading the storage class of %s/%s: %w", Namespace, claim, err)
	}
	return i.newClaimClass(ctx)
}

// qdrantClaimClass uses the existing StatefulSet's immutable claim template
// instead of the PVC's defaulted class. It returns longhorn-single only if the
// template names that class, or an empty string to omit the chart setting.
// Without a StatefulSet, it uses dataClaimClass to account for claims retained
// after uninstall. API read failures other than missing resources return an error.
func (i *Installer) qdrantClaimClass(ctx context.Context) (string, error) {
	sts, err := i.Clientset.AppsV1().StatefulSets(Namespace).Get(ctx, QdrantServiceName, metav1.GetOptions{})
	switch {
	case err == nil:
		if len(sts.Spec.VolumeClaimTemplates) == 0 {
			return "", nil
		}
		return longhornOrDefault(sts.Spec.VolumeClaimTemplates[0].Spec.StorageClassName), nil
	case !apierrors.IsNotFound(err):
		return "", fmt.Errorf("reading StatefulSet %s/%s: %w", Namespace, QdrantServiceName, err)
	}
	return i.dataClaimClass(ctx, qdrantClaim)
}

func longhornOrDefault(class *string) string {
	if class != nil && *class == platform.LonghornSingleClass {
		return platform.LonghornSingleClass
	}
	return ""
}

// newClaimClass returns longhorn-single when PlatformConfig records Longhorn
// storage and the class exists. Otherwise it returns an empty string.
// API read failures other than missing resources return an error.
func (i *Installer) newClaimClass(ctx context.Context) (string, error) {
	pc, err := i.Dynamic.Resource(platformConfigGVR).Get(ctx, "platform", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading the cluster's storage mode: %w", err)
	}
	recorded, _, _ := unstructured.NestedString(pc.Object, "spec", "storage")
	if platform.StorageMode(recorded) != platform.StorageLonghorn {
		return "", nil
	}
	_, err = i.Clientset.StorageV1().StorageClasses().Get(ctx, platform.LonghornSingleClass, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading storage class %s: %w", platform.LonghornSingleClass, err)
	}
	return platform.LonghornSingleClass, nil
}

// dataClaimClasses returns dataClaimClass results in input order.
// The first error stops lookup and returns a nil slice.
func (i *Installer) dataClaimClasses(ctx context.Context, claims ...string) ([]string, error) {
	classes := make([]string, len(claims))
	for n, claim := range claims {
		class, err := i.dataClaimClass(ctx, claim)
		if err != nil {
			return nil, err
		}
		classes[n] = class
	}
	return classes, nil
}

// valuesLine returns a newline, indent spaces and "key: value" for a non-empty
// value, and nothing for an empty one, so a chart keeps its own default.
func valuesLine(indent int, key, value string) string {
	if value == "" {
		return ""
	}
	return fmt.Sprintf("\n%*s%s: %s", indent, "", key, value)
}
