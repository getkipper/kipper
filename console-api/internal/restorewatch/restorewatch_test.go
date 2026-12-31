package restorewatch

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/getkipper/kipper/controller/pkg/backupscope"
)

var now = time.Date(2026, 12, 30, 20, 15, 0, 0, time.UTC)

func restore(phase string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "velero.io/v1", "kind": "Restore",
		"metadata": map[string]interface{}{"name": "restore-1", "namespace": "velero", "uid": "restore-uid"},
		"status":   map[string]interface{}{"phase": phase},
	}}
}

func volumeRestore(phase string, age time.Duration) *unstructured.Unstructured {
	v := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "velero.io/v1", "kind": "PodVolumeRestore",
		"metadata": map[string]interface{}{
			"name": "restore-1-zot", "namespace": "velero", "uid": "volume-uid",
			"labels": map[string]interface{}{"velero.io/restore-uid": "restore-uid"},
		},
		"spec": map[string]interface{}{
			"volume": "data",
			"pod":    map[string]interface{}{"namespace": "kipper-system", "name": "registry-abc", "uid": "pod-uid"},
		},
		"status": map[string]interface{}{"phase": phase},
	}}
	v.SetCreationTimestamp(metav1.NewTime(now.Add(-age)))
	return v
}

func pod(uid string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "registry-abc", Namespace: "kipper-system", UID: types.UID(uid)}}
}

func TestCancelAbandoned(t *testing.T) {
	for name, tc := range map[string]struct {
		restore *unstructured.Unstructured
		volume  *unstructured.Unstructured
		pod     *corev1.Pod
		want    bool
	}{
		"pod removed":             {restore("InProgress"), volumeRestore("", 5*time.Minute), nil, true},
		"pod replaced by another": {restore("InProgress"), volumeRestore("New", 5*time.Minute), pod("other"), true},
		"pod still there":         {restore("InProgress"), volumeRestore("", 5*time.Minute), pod("pod-uid"), false},
		"just created":            {restore("InProgress"), volumeRestore("", 20*time.Second), nil, false},
		"volume restore started":  {restore("InProgress"), volumeRestore("InProgress", 5*time.Minute), nil, false},
		"volume restore ended":    {restore("InProgress"), volumeRestore("Completed", 5*time.Minute), nil, false},
		"restore ended":           {restore("Completed"), volumeRestore("", 5*time.Minute), nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
				restoreGVR: "RestoreList", volumeGVR: "PodVolumeRestoreList",
			}, tc.restore, tc.volume)
			client := fake.NewSimpleClientset()
			if tc.pod != nil {
				client = fake.NewSimpleClientset(tc.pod)
			}

			require.NoError(t, CancelAbandoned(context.Background(), client, dyn, now))

			got, err := dyn.Resource(volumeGVR).Namespace("velero").Get(context.Background(), "restore-1-zot", metav1.GetOptions{})
			require.NoError(t, err)
			canceled, _, _ := unstructured.NestedBool(got.Object, "spec", "cancel")
			assert.Equal(t, tc.want, canceled)
			assert.Equal(t, tc.want, got.GetAnnotations()[backupscope.PodReplacedAnnotation] == "true")
		})
	}
}
