package cmd

import (
	"context"
	"io"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/getkipper/kipper/kip/internal/deployer"
)

func basicAuthApp(uid string, basicAuth bool) *unstructured.Unstructured {
	route := map[string]interface{}{"host": "docs.example.com"}
	if basicAuth {
		route["basicAuth"] = true
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "kipper.run/v1alpha1",
		"kind":       "App",
		"metadata":   map[string]interface{}{"name": "docs", "namespace": "shop", "uid": uid},
		"spec":       map[string]interface{}{"image": "web:1", "port": int64(8080), "route": route},
	}}
}

// useBasicAuthDeployer points the basic-auth commands at fake clients holding
// one app, docs, with the given UID.
func useBasicAuthDeployer(t *testing.T, uid string, basicAuth bool) *deployer.Deployer {
	t.Helper()
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "kipper.run", Version: "v1alpha1", Kind: "App"}, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "kipper.run", Version: "v1alpha1", Kind: "AppList"}, &unstructured.UnstructuredList{})
	d := &deployer.Deployer{Client: fake.NewClientset(), Dynamic: dynamicfake.NewSimpleDynamicClient(scheme, basicAuthApp(uid, basicAuth))}
	newBasicAuthDeployer = func(*cobra.Command, string) (string, *deployer.Deployer, error) { return "shop", d, nil }
	t.Cleanup(func() { newBasicAuthDeployer = basicAuthDeployer })
	return d
}

// replaceDocsApp deletes docs and creates it again with a new UID, as another
// operator could while a command waits at a prompt.
func replaceDocsApp(t *testing.T, d *deployer.Deployer, basicAuth bool) {
	t.Helper()
	apps := d.Dynamic.Resource(deployer.AppGVR).Namespace("shop")
	require.NoError(t, apps.Delete(context.Background(), "docs", metav1.DeleteOptions{}))
	_, err := apps.Create(context.Background(), basicAuthApp("uid-2", basicAuth), metav1.CreateOptions{})
	require.NoError(t, err)
}

func TestBasicAuthAddRefusesAnAppCreatedAgainDuringThePasswordPrompt(t *testing.T) {
	d := useBasicAuthDeployer(t, "uid-1", false)
	promptBasicAuthPassword = func(string) (string, error) {
		replaceDocsApp(t, d, false)
		return "pass-one", nil
	}
	t.Cleanup(func() { promptBasicAuthPassword = promptHidden })

	err := runAppRouteBasicAuthAdd(appRouteBasicAuthAddCmd, []string{"docs", "ana"})

	require.ErrorContains(t, err, "created again")
	_, err = d.Client.CoreV1().Secrets("shop").Get(context.Background(), "docs-basic-auth", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "nothing is written for the app created again")
}

func TestBasicAuthRemoveAllRefusesAnAppCreatedAgainDuringTheConfirmation(t *testing.T) {
	d := useBasicAuthDeployer(t, "uid-1", true)
	ctx := context.Background()
	confirmTurningBasicAuthOff = func(io.Reader, bool, bool) error {
		replaceDocsApp(t, d, true)
		_, err := d.Client.CoreV1().Secrets("shop").Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "docs-basic-auth", Namespace: "shop"},
			Data:       map[string][]byte{"users": []byte("ben:hash-b\n")},
		}, metav1.CreateOptions{})
		require.NoError(t, err)
		return nil
	}
	t.Cleanup(func() { confirmTurningBasicAuthOff = confirmBasicAuthOff })
	cmd := &cobra.Command{}
	cmd.Flags().Bool("all", true, "")
	cmd.Flags().Bool("yes", false, "")

	err := runAppRouteBasicAuthRemove(cmd, []string{"docs"})

	require.ErrorContains(t, err, "created again")
	app, err := d.Dynamic.Resource(deployer.AppGVR).Namespace("shop").Get(ctx, "docs", metav1.GetOptions{})
	require.NoError(t, err)
	on, _, _ := unstructured.NestedBool(app.Object, "spec", "route", "basicAuth")
	assert.True(t, on, "the app created again stays locked")
	_, err = d.Client.CoreV1().Secrets("shop").Get(ctx, "docs-basic-auth", metav1.GetOptions{})
	assert.NoError(t, err, "its users are kept")
}
