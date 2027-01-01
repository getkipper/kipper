package manifest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// `kip function create` writes functions without labels.
func TestExportIncludesFunctionsWithoutLabels(t *testing.T) {
	fn := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "kipper.run/v1alpha1",
		"kind":       "Function",
		"metadata":   map[string]interface{}{"name": "worker", "namespace": "shop-test"},
		"spec":       map[string]interface{}{"runtime": "node", "port": int64(8080)},
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{FunctionGVR: "FunctionList"}, fn)
	m := &Manifest{}

	require.NoError(t, exportFunctions(context.Background(), dyn, "shop-test", m))

	require.Contains(t, m.Functions, "worker")
	assert.Equal(t, "node", m.Functions["worker"].Runtime)
}

func TestExportNamesAFunctionWithoutASpec(t *testing.T) {
	fn := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "kipper.run/v1alpha1",
		"kind":       "Function",
		"metadata":   map[string]interface{}{"name": "empty", "namespace": "shop-test"},
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{FunctionGVR: "FunctionList"}, fn)

	err := exportFunctions(context.Background(), dyn, "shop-test", &Manifest{})

	assert.EqualError(t, err, `function "empty" has no spec`)
}
