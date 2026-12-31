package webhook

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/getkipper/kipper/controller/pkg/deployhistory"
	"github.com/getkipper/kipper/kip/internal/deployer"
)

// fakeAppClient sets spec.image on the App named "api" in the fake client.
func fakeAppClient(t *testing.T, image string) *dynamicfake.FakeDynamicClient {
	t.Helper()
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "kipper.run", Version: "v1alpha1", Kind: "App"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "kipper.run", Version: "v1alpha1", Kind: "AppList"}, &unstructured.UnstructuredList{})
	app := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "kipper.run/v1alpha1",
		"kind":       "App",
		"metadata":   map[string]interface{}{"name": "api", "namespace": "default"},
		"spec":       map[string]interface{}{"image": image},
	}}
	return dynamicfake.NewSimpleDynamicClient(scheme, app)
}

func appImage(t *testing.T, dyn *dynamicfake.FakeDynamicClient, name string) string {
	t.Helper()
	app, err := dyn.Resource(deployer.AppGVR).Namespace("default").Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	image, _, _ := unstructured.NestedString(app.Object, "spec", "image")
	return image
}

// seedReleases accepts images oldest first and stores them newest first.
func seedReleases(t *testing.T, dyn *dynamicfake.FakeDynamicClient, images ...string) {
	t.Helper()
	apps := dyn.Resource(deployer.AppGVR).Namespace("default")
	app, err := apps.Get(context.Background(), "api", metav1.GetOptions{})
	require.NoError(t, err)
	var annotations map[string]string
	running := ""
	for _, image := range images {
		annotations, _ = deployhistory.Record(annotations, running, deployhistory.Entry{Image: image, Trigger: "webhook"})
		running = image
	}
	app.SetAnnotations(annotations)
	_, err = apps.Update(context.Background(), app, metav1.UpdateOptions{})
	require.NoError(t, err)
}

// The build controller and CLI share one annotation so history includes both sources.
func TestHistoryListsBuildsAndManualReleases(t *testing.T) {
	dyn := fakeAppClient(t, "zot/api:built-1")
	ctx := context.Background()
	apps := dyn.Resource(deployer.AppGVR).Namespace("default")
	app, err := apps.Get(ctx, "api", metav1.GetOptions{})
	require.NoError(t, err)
	app.SetAnnotations(map[string]string{deployhistory.Annotation: `[{"revision":1,"image":"zot/api:built-1","trigger":"build","timestamp":"2026-07-10T10:00:00Z"}]`})
	_, err = apps.Update(ctx, app, metav1.UpdateOptions{})
	require.NoError(t, err)

	require.NoError(t, (&deployer.Deployer{Dynamic: dyn}).UpdateImage(ctx, "default", "api", "api:v2"))

	history, err := GetHistory(ctx, dyn, "default", "api")
	require.NoError(t, err)
	require.Len(t, history, 2)
	assert.Equal(t, "manual", history[0].Trigger)
	assert.Equal(t, 2, history[0].Revision)
	assert.Equal(t, "build", history[1].Trigger)
}

func TestGetHistoryEmptyWhenNoAnnotation(t *testing.T) {
	dyn := fakeAppClient(t, "api:v1")
	ctx := context.Background()

	history, err := GetHistory(ctx, dyn, "default", "api")
	require.NoError(t, err)
	assert.Empty(t, history)
}

func TestRollbackSetsAppImageNotDeployment(t *testing.T) {
	dyn := fakeAppClient(t, "api:v2")
	ctx := context.Background()

	seedReleases(t, dyn, "api:v1", "api:v2")

	target, err := Rollback(ctx, dyn, "default", "api", 0)
	require.NoError(t, err)
	assert.Equal(t, "api:v1", target.Image)

	// The reconciler would undo a direct change to the Deployment.
	assert.Equal(t, "api:v1", appImage(t, dyn, "api"), "rollback must set spec.image on the App CR")

	history, _ := GetHistory(ctx, dyn, "default", "api")
	assert.Equal(t, "rollback", history[0].Trigger)
	assert.Equal(t, 3, history[0].Revision)
}

func TestRollbackToSpecificRevision(t *testing.T) {
	dyn := fakeAppClient(t, "api:v3")
	ctx := context.Background()

	seedReleases(t, dyn, "api:v1", "api:v2", "api:v3")

	target, err := Rollback(ctx, dyn, "default", "api", 1)
	require.NoError(t, err)
	assert.Equal(t, "api:v1", target.Image)
	assert.Equal(t, "api:v1", appImage(t, dyn, "api"))
}

func TestRollbackErrorsWhenExplicitRevisionMissing(t *testing.T) {
	dyn := fakeAppClient(t, "api:v2")
	ctx := context.Background()

	seedReleases(t, dyn, "api:v1", "api:v2")

	// Falling back to the previous release for missing revision 9 would change the image.
	_, err := Rollback(ctx, dyn, "default", "api", 9)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "9")
	assert.Equal(t, "api:v2", appImage(t, dyn, "api"), "a failed rollback must not change the running image")
}

func TestRollbackErrorsWhenNoPreviousVersion(t *testing.T) {
	dyn := fakeAppClient(t, "api:v1")
	ctx := context.Background()

	seedReleases(t, dyn, "api:v1")

	_, err := Rollback(ctx, dyn, "default", "api", 0)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no previous version")
}
