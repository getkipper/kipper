package deployer

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func noAuthDeployer(t *testing.T, paths ...interface{}) (*Deployer, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	d, dynClient := testDeployer()
	route := map[string]interface{}{"host": "api.example.com", "basicAuth": true, "publicPaths": []interface{}{"/health"}}
	if len(paths) > 0 {
		route["noAuthPaths"] = paths
	}
	seedApp(t, dynClient, map[string]interface{}{"image": "web:1", "port": int64(8080), "route": route})
	return d, dynClient
}

func storedRoute(t *testing.T, dynClient *dynamicfake.FakeDynamicClient) map[string]interface{} {
	t.Helper()
	app, err := dynClient.Resource(AppGVR).Namespace("default").Get(context.Background(), "api", metav1.GetOptions{})
	require.NoError(t, err)
	route, _, _ := unstructured.NestedMap(app.Object, "spec", "route")
	return route
}

func TestAddNoAuthPathsKeepsTheOthers(t *testing.T) {
	d, dynClient := noAuthDeployer(t, "/old")

	app, err := d.AddNoAuthPaths(context.Background(), "default", "api", []string{"/billing/webhook/", "/old"})

	require.NoError(t, err)
	written, _, _ := unstructured.NestedStringSlice(app.Object, "spec", "route", "noAuthPaths")
	assert.Equal(t, []string{"/old", "/billing/webhook"}, written)
	route := storedRoute(t, dynClient)
	assert.Equal(t, []interface{}{"/old", "/billing/webhook"}, route["noAuthPaths"])
	assert.Equal(t, true, route["basicAuth"])
	assert.Equal(t, []interface{}{"/health"}, route["publicPaths"])
}

func TestAddNoAuthPathsRefusesWhatCannotBeOpened(t *testing.T) {
	d, dynClient := noAuthDeployer(t, "/old")
	_, err := d.AddNoAuthPaths(context.Background(), "default", "api", []string{"/a/../b"})
	assert.ErrorContains(t, err, "/a/../b")

	many := make([]interface{}, 20)
	for i := range many {
		many[i] = "/hook-" + string(rune('a'+i))
	}
	full, _ := noAuthDeployer(t, many...)
	_, err = full.AddNoAuthPaths(context.Background(), "default", "api", []string{"/one-more"})
	assert.ErrorContains(t, err, "at most 20")
	assert.Equal(t, []interface{}{"/old"}, storedRoute(t, dynClient)["noAuthPaths"])

	bare, bareClient := testDeployer()
	seedApp(t, bareClient, map[string]interface{}{"image": "web:1", "port": int64(8080)})
	_, err = bare.AddNoAuthPaths(context.Background(), "default", "api", []string{"/hook"})
	assert.ErrorContains(t, err, "no route")
}

func TestAddNoAuthPathsReportsAClusterThatDropsTheField(t *testing.T) {
	d, dynClient := noAuthDeployer(t)
	dynClient.PrependReactor("update", "apps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		obj := action.(k8stesting.UpdateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
		unstructured.RemoveNestedField(obj.Object, "spec", "route", "noAuthPaths")
		return true, obj, nil
	})

	_, err := d.AddNoAuthPaths(context.Background(), "default", "api", []string{"/hook"})

	assert.ErrorContains(t, err, "kip upgrade")
}

func TestRemoveNoAuthPaths(t *testing.T) {
	d, dynClient := noAuthDeployer(t, "/one", "/two", "/three")
	ctx := context.Background()

	_, err := d.RemoveNoAuthPaths(ctx, "default", "api", []string{"/two/"})
	require.NoError(t, err)
	assert.Equal(t, []interface{}{"/one", "/three"}, storedRoute(t, dynClient)["noAuthPaths"])

	_, err = d.RemoveNoAuthPaths(ctx, "default", "api", []string{"/one", "/typo"})
	assert.ErrorContains(t, err, "/typo")
	assert.Equal(t, []interface{}{"/one", "/three"}, storedRoute(t, dynClient)["noAuthPaths"], "a wrong path changes nothing")

	_, err = d.RemoveNoAuthPaths(ctx, "default", "api", nil)
	require.NoError(t, err)
	assert.NotContains(t, storedRoute(t, dynClient), "noAuthPaths")
}

// Removal must accept legacy paths that current validation would reject.
func TestRemoveNoAuthPathsTakesAnInvalidStoredEntry(t *testing.T) {
	d, dynClient := noAuthDeployer(t, "/a b", "/hook")

	_, err := d.RemoveNoAuthPaths(context.Background(), "default", "api", []string{"/a b"})

	require.NoError(t, err)
	assert.Equal(t, []interface{}{"/hook"}, storedRoute(t, dynClient)["noAuthPaths"])
}

func TestAddNoAuthPathsLeavesAnAppCreatedAgainAlone(t *testing.T) {
	d, dynClient := noAuthDeployer(t)
	apps := dynClient.Resource(AppGVR).Namespace("default")
	first, err := apps.Get(context.Background(), "api", metav1.GetOptions{})
	require.NoError(t, err)
	first.SetUID("uid-1")
	_, err = apps.Update(context.Background(), first, metav1.UpdateOptions{})
	require.NoError(t, err)
	second := first.DeepCopy()
	second.SetUID("uid-2")
	replaced := false
	dynClient.PrependReactor("update", "apps", func(k8stesting.Action) (bool, runtime.Object, error) {
		if replaced {
			return false, nil, nil
		}
		replaced = true
		require.NoError(t, dynClient.Tracker().Update(AppGVR, second, "default"))
		return true, nil, apierrors.NewConflict(AppGVR.GroupResource(), "api", errors.New("changed"))
	})

	_, err = d.AddNoAuthPaths(context.Background(), "default", "api", []string{"/hook"})

	assert.ErrorContains(t, err, "created again")
	assert.NotContains(t, storedRoute(t, dynClient), "noAuthPaths")
}
