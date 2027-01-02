package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/getkipper/kipper/controller/pkg/dexcfg"
	"github.com/getkipper/kipper/controller/pkg/serving"
	"github.com/getkipper/kipper/controller/pkg/signinfactor"
	"github.com/getkipper/kipper/controller/pkg/twofa"
	"github.com/getkipper/kipper/kip/internal/clusteridentity"
	"github.com/getkipper/kipper/kip/internal/installer"
)

func factorSecret(name, email, userID, state string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: twofa.Namespace, Labels: map[string]string{"kipper.run/twofa": "true"}},
		Data: map[string][]byte{"factor": fmt.Appendf(nil, `{"email":%q,"subject":%q,"state":%q}`,
			email, signinfactor.Subject(userID, "local"), state)},
	}
}

func signInCluster(t *testing.T, image string, status map[string]any, factors ...*corev1.Secret) (*fake.Clientset, *clusteridentity.Client) {
	t.Helper()
	cs := fake.NewClientset(
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "dex-config", Namespace: "dex"}, Data: map[string]string{"config.yaml": `issuer: https://dex.example.com/dex
connectors:
- {type: github, id: github, name: GitHub}
staticPasswords:
- {email: admin@example.com, hash: H, username: admin}
- {email: dev@example.com, hash: H, username: dev, userID: u1}
`}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "kipper-users", Namespace: "kipper-system"},
			Data: map[string]string{"users": `{"admin@example.com":"admin","dev@example.com":"deployer"}`}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "dex", Namespace: "dex"}, Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "dex", Image: image}}}}},
			Status: appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}},
	)
	for _, f := range factors {
		_, err := cs.CoreV1().Secrets(f.Namespace).Create(context.Background(), f, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	ci := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kipper.run/v1alpha1", "kind": "ClusterIdentity", "metadata": map[string]any{"name": "cluster"},
		"spec": map[string]any{"domain": "example.com"}, "status": status,
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Group: "kipper.run", Version: "v1alpha1", Resource: "clusteridentities"}: "ClusterIdentityList",
	}, ci)
	return cs, clusteridentity.New(dyn)
}

func signInCondition(status, message string) map[string]any {
	return map[string]any{
		"activeHosts": map[string]any{"console": "console.example.com"},
		"conditions":  []any{map[string]any{"type": "TwoFactorSignIn", "status": status, "reason": "R", "message": message}},
	}
}

func assumeYes(t *testing.T) {
	t.Helper()
	twofaSignInAssumeYes = true
	signIn, off, restart, poll := twofaSignInTimeout, twofaSignInOffTimeout, twofaDexRestartTimeout, twofaSignInPollInterval
	twofaSignInTimeout, twofaSignInOffTimeout, twofaDexRestartTimeout, twofaSignInPollInterval = 50*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() {
		twofaSignInAssumeYes = false
		twofaSignInTimeout, twofaSignInOffTimeout, twofaDexRestartTimeout, twofaSignInPollInterval = signIn, off, restart, poll
	})
}

func requiresCode(t *testing.T, identities *clusteridentity.Client) bool {
	t.Helper()
	ci, err := identities.Get(context.Background())
	require.NoError(t, err)
	return ci.Spec.RequireTwoFactor
}

// dexAsksForCodes gives Dex the configuration that console-api writes.
func dexAsksForCodes(t *testing.T, cs *fake.Clientset) {
	t.Helper()
	ctx := context.Background()
	cfg, err := dexConfig(ctx, cs)
	require.NoError(t, err)
	cfg.RequireTwoFactor("example.com")
	cm, err := cs.CoreV1().ConfigMaps("dex").Get(ctx, "dex-config", metav1.GetOptions{})
	require.NoError(t, err)
	cm.Data["config.yaml"], err = cfg.Marshal()
	require.NoError(t, err)
	_, err = cs.CoreV1().ConfigMaps("dex").Update(ctx, cm, metav1.UpdateOptions{})
	require.NoError(t, err)
}

func TestTwoFactorSignInOnNeedsACurrentReport(t *testing.T) {
	assumeYes(t)
	cs, identities := signInCluster(t, installer.DexImage(), signInCondition("True", ""), factorSecret("a", "admin@example.com", "", "active"))
	require.Error(t, twofaSignInOn(context.Background(), &bytes.Buffer{}, cs, identities), "Dex does not ask for a code")
	assert.False(t, requiresCode(t, identities))
}

func TestTwoFactorSignInOn(t *testing.T) {
	assumeYes(t)
	adminDevice := factorSecret("a", "admin@example.com", "", "active")
	cs, identities := signInCluster(t, installer.DexImage(), signInCondition("True", ""), adminDevice)
	dexAsksForCodes(t, cs)
	var out bytes.Buffer
	require.NoError(t, twofaSignInOn(context.Background(), &out, cs, identities))
	assert.True(t, requiresCode(t, identities))
	assert.Contains(t, out.String(), "kip 2fa bootstrap dev@example.com")
	assert.NotContains(t, out.String(), "kip 2fa bootstrap admin@example.com")
	assert.Contains(t, out.String(), "GitHub")

	page, err := signInSetupPage(context.Background(), identities)
	require.NoError(t, err)
	assert.Equal(t, "https://console.example.com/two-factor-setup", page)
}

func TestTwoFactorSignInRefusesToLockOutTheAdmins(t *testing.T) {
	assumeYes(t)
	for name, factor := range map[string]*corev1.Secret{
		"unconfirmed device":          factorSecret("a", "admin@example.com", "", "pending"),
		"only a deployer has one":     factorSecret("a", "dev@example.com", "u1", "active"),
		"device of another ID":        factorSecret("a", "admin@example.com", "old", "active"),
		"device of an address's SSO ": {ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: twofa.Namespace, Labels: map[string]string{"kipper.run/twofa": "true"}}, Data: map[string][]byte{"factor": []byte(`{"email":"admin@example.com","state":"active","subject":"` + signinfactor.Subject("7", "github") + `"}`)}},
	} {
		t.Run(name, func(t *testing.T) {
			cs, identities := signInCluster(t, installer.DexImage(), signInCondition("True", ""), factor)
			err := twofaSignInOn(context.Background(), &bytes.Buffer{}, cs, identities)
			require.ErrorContains(t, err, "authenticator app")
			assert.False(t, requiresCode(t, identities))
		})
	}
}

func TestTwoFactorSignInNeedsACurrentDex(t *testing.T) {
	assumeYes(t)
	cs, identities := signInCluster(t, "ghcr.io/dexidp/dex:v2.41.1", signInCondition("True", ""), factorSecret("a", "admin@example.com", "", "active"))
	require.ErrorContains(t, twofaSignInOn(context.Background(), &bytes.Buffer{}, cs, identities), "kip upgrade")
	assert.False(t, requiresCode(t, identities))
}

func TestTwoFactorSignInTurnsOffAgainWhenDexFails(t *testing.T) {
	assumeYes(t)
	cs, identities := signInCluster(t, installer.DexImage(), signInCondition("False", "Dex runs without its authenticator"), factorSecret("a", "admin@example.com", "", "active"))
	err := twofaSignInOn(context.Background(), &bytes.Buffer{}, cs, identities)
	require.ErrorContains(t, err, "Dex runs without its authenticator")
	require.ErrorContains(t, err, "turned off again")
	assert.False(t, requiresCode(t, identities))
}

func TestTwoFactorSignInStatus(t *testing.T) {
	cs, identities := signInCluster(t, installer.DexImage(), map[string]any{}, factorSecret("a", "admin@example.com", "", "active"))
	var out bytes.Buffer
	require.NoError(t, twofaSignInStatus(context.Background(), &out, cs, identities))
	assert.Contains(t, out.String(), "off")
	assert.Regexp(t, `admin@example.com +set up`, out.String())
	assert.Regexp(t, `dev@example.com +none`, out.String())
}

func TestTwoFactorSignInStatusOfAnInterruptedSwitchOff(t *testing.T) {
	cs, identities := signInClusterToTurnOff(t, signInCondition("True", ""), true, true)
	status := func() string {
		t.Helper()
		var out bytes.Buffer
		require.NoError(t, twofaSignInStatus(context.Background(), &out, cs, identities))
		return out.String()
	}
	require.NoError(t, identities.PatchSpec(context.Background(), map[string]any{"requireTwoFactor": false}))
	assert.NotContains(t, status(), "The password alone signs in")
	assert.Contains(t, status(), "kip 2fa sign-in off")

	assumeYes(t)
	require.NoError(t, twofaSignInOff(context.Background(), &bytes.Buffer{}, cs, identities))
	assert.Contains(t, status(), "off. The password alone signs in.")
}

func TestTwoFactorSignInStatusNeedsADexThatAsks(t *testing.T) {
	cs, identities := signInCluster(t, installer.DexImage(), signInCondition("True", ""))
	require.NoError(t, identities.PatchSpec(context.Background(), map[string]any{"requireTwoFactor": true}))
	var out bytes.Buffer
	require.NoError(t, twofaSignInStatus(context.Background(), &out, cs, identities))
	assert.Contains(t, out.String(), "not working yet")
	dexAsksForCodes(t, cs)
	out.Reset()
	require.NoError(t, twofaSignInStatus(context.Background(), &out, cs, identities))
	assert.Contains(t, out.String(), "Two-factor sign-in: on\n")
}

func TestTwoFactorSignInOnNamesTheSessionLifetimesItReplaces(t *testing.T) {
	assumeYes(t)
	turnOn := func(expiry string) string {
		t.Helper()
		ctx := context.Background()
		cs, identities := signInCluster(t, installer.DexImage(), nil, factorSecret("a", "admin@example.com", "", "active"))
		cm, err := cs.CoreV1().ConfigMaps("dex").Get(ctx, "dex-config", metav1.GetOptions{})
		require.NoError(t, err)
		cm.Data["config.yaml"] += expiry
		_, err = cs.CoreV1().ConfigMaps("dex").Update(ctx, cm, metav1.UpdateOptions{})
		require.NoError(t, err)
		var out bytes.Buffer
		require.Error(t, twofaSignInOn(ctx, &out, cs, identities), "no console-api in this test")
		return out.String()
	}
	out := turnOn("expiry: {refreshTokens: {absoluteLifetime: 48h}}\n")
	assert.Contains(t, out, "absoluteLifetime   48h")
	assert.Contains(t, out, "validIfNotUsedFor  no limit")
	assert.NotContains(t, turnOn("expiry: {refreshTokens: {absoluteLifetime: 720h, validIfNotUsedFor: 168h}}\n"), "absoluteLifetime")
}

func TestTwoFactorSignInOffReportsWhyDexIsNotReady(t *testing.T) {
	assumeYes(t)
	cs, identities := signInClusterToTurnOff(t, signInCondition("True", ""), true, true)
	dex, err := cs.AppsV1().Deployments("dex").Get(context.Background(), "dex", metav1.GetOptions{})
	require.NoError(t, err)
	dex.Status = appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, UnavailableReplicas: 1}
	_, err = cs.AppsV1().Deployments("dex").UpdateStatus(context.Background(), dex, metav1.UpdateOptions{})
	require.NoError(t, err)
	err = twofaSignInOff(context.Background(), &bytes.Buffer{}, cs, identities)
	require.ErrorContains(t, err, "0 of 1 pods")
	assert.ErrorContains(t, err, "kip 2fa sign-in off")

	cs.PrependReactor("get", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	assert.ErrorContains(t, waitForDexRestart(context.Background(), cs), "connection refused")
}

func TestRemoveFactorsTakesEveryFactorOfAnAddress(t *testing.T) {
	cs, _ := signInCluster(t, installer.DexImage(), nil,
		factorSecret("a", "dev@example.com", "u1", "active"), factorSecret("b", "dev@example.com", "old", "active"), factorSecret("c", "admin@example.com", "", "active"))
	removed, err := twofa.RemoveFactors(context.Background(), cs, "dev@example.com", "")
	require.NoError(t, err)
	assert.Equal(t, 2, removed)
	left, err := twofa.Factors(context.Background(), cs)
	require.NoError(t, err)
	require.Len(t, left, 1)
	assert.Equal(t, "admin@example.com", left[0].Email)
}

func TestRemoveFactorsFollowsAnAccountWhoseAddressChanged(t *testing.T) {
	cs, _ := signInCluster(t, installer.DexImage(), nil,
		factorSecret("a", "admin@before.example.com", "", "active"), factorSecret("b", "dev@example.com", "u1", "active"))
	subject, err := localSubject(context.Background(), cs, "admin@example.com")
	require.NoError(t, err)
	removed, err := twofa.RemoveFactors(context.Background(), cs, "admin@example.com", subject)
	require.NoError(t, err)
	assert.Equal(t, 1, removed)

	subject, err = localSubject(context.Background(), cs, "someone@example.com")
	require.NoError(t, err)
	removed, err = twofa.RemoveFactors(context.Background(), cs, "someone@example.com", subject)
	require.NoError(t, err)
	assert.Zero(t, removed)
}

func TestTwoFactorSignInOnLeavesAnActiveSettingOn(t *testing.T) {
	assumeYes(t)
	cs, identities := signInCluster(t, installer.DexImage(), signInCondition("False", "Dex is restarting"), factorSecret("a", "admin@example.com", "", "active"))
	require.NoError(t, identities.PatchSpec(context.Background(), map[string]any{"requireTwoFactor": true}))
	require.Error(t, twofaSignInOn(context.Background(), &bytes.Buffer{}, cs, identities))
	assert.True(t, requiresCode(t, identities), "a slow answer must not turn off a setting that was already on")
}

func TestTwoFactorSignInStaysWhileTheDomainChanges(t *testing.T) {
	assumeYes(t)
	cs, identities := signInCluster(t, installer.DexImage(), map[string]any{"transition": map[string]any{"phase": "AwaitingApproval"}},
		factorSecret("a", "admin@example.com", "", "active"))
	require.ErrorIs(t, twofaSignInOn(context.Background(), &bytes.Buffer{}, cs, identities), errDomainIsChanging)
	assert.False(t, requiresCode(t, identities))

	consoleAPI, err := cs.AppsV1().Deployments("kipper-system").Create(context.Background(), &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "console-api"}, Status: appsv1.DeploymentStatus{ReadyReplicas: 1}}, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, identities.PatchSpec(context.Background(), map[string]any{"requireTwoFactor": true}))
	dexAsksForCodes(t, cs)
	require.ErrorIs(t, twofaSignInOff(context.Background(), &bytes.Buffer{}, cs, identities), errDomainIsChanging)
	assert.True(t, requiresCode(t, identities))

	consoleAPI.Status.ReadyReplicas = 0
	_, err = cs.AppsV1().Deployments("kipper-system").UpdateStatus(context.Background(), consoleAPI, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, twofaSignInOff(context.Background(), &bytes.Buffer{}, cs, identities), "nobody can sign in to repair console-api")
	assert.False(t, asksForCodes(context.Background(), cs))
}

func TestTwoFactorSignInOff(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		status      map[string]any
		asks, guard bool
		restarted   bool
		changed     bool
	}{
		"console-api did it":           {status: map[string]any{}, restarted: true},
		"console-api is not there":     {status: signInCondition("True", ""), asks: true, guard: true, changed: true},
		"console-api stops halfway":    {status: map[string]any{}, guard: true, changed: true},
		"the guard is already missing": {status: map[string]any{}, asks: true, changed: true},
		"kip was interrupted":          {status: signInCondition("True", ""), changed: true},
		"Dex has not been restarted":   {status: map[string]any{}, changed: true},
	} {
		t.Run(name, func(t *testing.T) {
			cs, identities := signInClusterToTurnOff(t, tc.status, tc.asks, tc.guard)
			if tc.restarted {
				dex, err := cs.AppsV1().Deployments("dex").Get(ctx, "dex", metav1.GetOptions{})
				require.NoError(t, err)
				dropDexSessions(dex)
				_, err = cs.AppsV1().Deployments("dex").Update(ctx, dex, metav1.UpdateOptions{})
				require.NoError(t, err)
			}

			require.NoError(t, twofaSignInOff(ctx, &bytes.Buffer{}, cs, identities))
			assert.False(t, requiresCode(t, identities))
			assert.False(t, asksForCodes(ctx, cs))
			ingresses, err := cs.NetworkingV1().Ingresses("kipper-system").List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			assert.Empty(t, ingresses.Items)
			ci, err := identities.Get(ctx)
			require.NoError(t, err)
			assert.Nil(t, ci.Condition(clusteridentity.ConditionTwoFactorSignIn), "turning it on again must wait for Dex")
			dex, err := cs.AppsV1().Deployments("dex").Get(ctx, "dex", metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, tc.changed, dex.Spec.Template.Annotations["kipper.run/user-imported-at"] != "", "Dex reads its configuration only when it starts")
			assert.Empty(t, dex.Spec.Template.Spec.Containers[0].Env, "a browser session must not skip the password")
		})
	}
}

func TestTwoFactorSignInOffKeepsTheGuardWhileAnOldDexServes(t *testing.T) {
	ctx := context.Background()
	cs, identities := signInClusterToTurnOff(t, signInCondition("True", ""), true, true)
	dex, err := cs.AppsV1().Deployments("dex").Get(ctx, "dex", metav1.GetOptions{})
	require.NoError(t, err)
	dex.Status = appsv1.DeploymentStatus{Replicas: 2, UpdatedReplicas: 1, AvailableReplicas: 1, UnavailableReplicas: 1}
	_, err = cs.AppsV1().Deployments("dex").UpdateStatus(ctx, dex, metav1.UpdateOptions{})
	require.NoError(t, err)

	require.ErrorContains(t, twofaSignInOff(ctx, &bytes.Buffer{}, cs, identities), "run kip 2fa sign-in off again")
	_, err = cs.NetworkingV1().Ingresses("kipper-system").Get(ctx, serving.SignInCodesIngressName, metav1.GetOptions{})
	require.NoError(t, err)

	require.NoError(t, cs.NetworkingV1().Ingresses("kipper-system").Delete(ctx, serving.SignInCodesIngressName, metav1.DeleteOptions{}))
	require.NoError(t, identities.RemoveCondition(ctx, clusteridentity.ConditionTwoFactorSignIn))
	require.Error(t, twofaSignInOff(ctx, &bytes.Buffer{}, cs, identities), "only the running Dex shows that it still asks for a code")

	dex.Status = appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	_, err = cs.AppsV1().Deployments("dex").UpdateStatus(ctx, dex, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, twofaSignInOff(ctx, &bytes.Buffer{}, cs, identities))
}

func signInClusterToTurnOff(t *testing.T, status map[string]any, asks, guard bool) (*fake.Clientset, *clusteridentity.Client) {
	t.Helper()
	assumeYes(t)
	ctx := context.Background()
	cs, identities := signInCluster(t, installer.DexImage(), status)
	require.NoError(t, identities.PatchSpec(ctx, map[string]any{"requireTwoFactor": true}))
	if asks {
		dexAsksForCodes(t, cs)
	}
	if guard {
		_, err := cs.NetworkingV1().Ingresses("kipper-system").Create(ctx, &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: serving.SignInCodesIngressName}}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	dex, err := cs.AppsV1().Deployments("dex").Get(ctx, "dex", metav1.GetOptions{})
	require.NoError(t, err)
	dex.Spec.Template.Spec.Containers[0].Env = []corev1.EnvVar{{Name: dexcfg.SessionsEnv, Value: "true"}}
	_, err = cs.AppsV1().Deployments("dex").Update(ctx, dex, metav1.UpdateOptions{})
	require.NoError(t, err)
	return cs, identities
}
