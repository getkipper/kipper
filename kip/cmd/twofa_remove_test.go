package cmd

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/getkipper/kipper/controller/pkg/signinfactor"
	"github.com/getkipper/kipper/controller/pkg/twofa"
	"github.com/getkipper/kipper/controller/pkg/uisessions"
	"github.com/getkipper/kipper/kip/internal/installer"
)

func TestRemovingADeviceEndsTheSessionsOfItsAccount(t *testing.T) {
	ctx := context.Background()
	tokens := schema.GroupVersionResource{Group: "dex.coreos.com", Version: "v1", Resource: "refreshtokens"}
	dexWith := func() *dynamicfake.FakeDynamicClient {
		token := func(name, userID string) *unstructured.Unstructured {
			return &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "dex.coreos.com/v1", "kind": "RefreshToken", "metadata": map[string]any{"name": name, "namespace": "dex"},
				"connectorID": "local", "claims": map[string]any{"userID": userID},
			}}
		}
		kinds := map[schema.GroupVersionResource]string{tokens: "RefreshTokenList"}
		for resource, kind := range map[string]string{"authrequests": "AuthRequestList", "authcodes": "AuthCodeList", "offlinesessionses": "OfflineSessionsList"} {
			kinds[tokens.GroupVersion().WithResource(resource)] = kind
		}
		dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kinds)
		for _, obj := range []*unstructured.Unstructured{token("dev", "u1"), token("admin", "")} {
			_, err := dyn.Resource(tokens).Namespace("dex").Create(ctx, obj, metav1.CreateOptions{})
			require.NoError(t, err)
		}
		return dyn
	}
	left := func(dyn *dynamicfake.FakeDynamicClient) int {
		list, err := dyn.Resource(tokens).Namespace("dex").List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		return len(list.Items)
	}
	device := factorSecret("a", "dev@example.com", "u1", "active")

	cs, _ := signInCluster(t, installer.DexImage(), nil, device)
	dyn := dexWith()
	require.NoError(t, removeDevice(ctx, &bytes.Buffer{}, cs, dyn, "dev@example.com"))
	assert.Equal(t, 2, left(dyn), "the password alone signs in, so the device says nothing about a session")

	cs, _ = signInCluster(t, installer.DexImage(), nil, device)
	dexAsksForCodes(t, cs)
	_, err := cs.CoreV1().Secrets(uisessions.Namespace).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "service-session", Labels: map[string]string{uisessions.SubjectLabel: uisessions.Hash(signinfactor.Subject("u1", "local"))}}}, metav1.CreateOptions{})
	require.NoError(t, err)
	down := true
	dyn.PrependReactor("list", "authrequests", func(k8stesting.Action) (bool, runtime.Object, error) { return down, nil, errors.New("down") })
	require.ErrorContains(t, removeDevice(ctx, &bytes.Buffer{}, cs, dyn, "dev@example.com"), "Run the command again")
	devices, err := twofa.Factors(ctx, cs)
	require.NoError(t, err)
	assert.Empty(t, devices)

	down = false
	require.ErrorContains(t, removeDevice(ctx, &bytes.Buffer{}, cs, dyn, "dev@example.com"), "still open are ended")
	assert.Equal(t, 1, left(dyn), "the second run ends what the first one left")
	_, err = cs.CoreV1().Secrets(uisessions.Namespace).Get(ctx, "service-session", metav1.GetOptions{})
	assert.Error(t, err)
}
