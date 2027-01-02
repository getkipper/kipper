package controllers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
	"github.com/getkipper/kipper/controller/pkg/dexcfg"
	"github.com/getkipper/kipper/controller/pkg/platform"
	"github.com/getkipper/kipper/controller/pkg/serving"
	"github.com/getkipper/kipper/controller/pkg/signinfactor"
)

type fakeFactors struct {
	prepared  []signinfactor.Account
	ended     int
	withdrawn []signinfactor.Account
	err       error
}

func (f *fakeFactors) Prepare(_ context.Context, accounts []signinfactor.Account) error {
	f.prepared = accounts
	return f.err
}

func (f *fakeFactors) EndSessions(context.Context) error { f.ended++; return nil }

func (f *fakeFactors) Withdraw(_ context.Context, accounts []signinfactor.Account) error {
	f.withdrawn = accounts
	return nil
}

const steadyDexConfig = `issuer: https://dex--acme.kipper.run/dex
staticClients:
- {id: kipper-console, redirectURIs: ["https://console--acme.kipper.run/callback"]}
- {id: kipper-cli, public: true}
staticPasswords:
- {email: admin@acme.kipper.run, hash: HASH, username: admin}
- {email: dev@example.com, hash: HASH, username: dev, userID: u1}
`

func twoFactorCluster(t *testing.T, config string) (*ClusterIdentityReconciler, client.Client, *fakeFactors) {
	t.Helper()
	ci := newCI(kipperv1.ClusterIdentitySpec{Domain: "acme.kipper.run", RequireTwoFactor: true},
		kipperv1.ClusterIdentityStatus{ActiveHosts: newHosts()})
	dex := dexDeployment()
	dex.Spec.Template.Spec.Containers = []corev1.Container{{Name: "dex"}}
	r, c := reconcilerFor(ci, dexConfigCM(config), dex)
	factors := &fakeFactors{}
	r.SignInFactors = factors
	r.Prober = fakeProber{served: true, asks: true}
	return r, c, factors
}

// startDexRollout makes the Dex Deployment unready, as the API server does when
// its pod template changes.
func startDexRollout(t *testing.T, c client.Client) {
	t.Helper()
	dep := &appsv1.Deployment{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "dex", Name: "dex"}, dep))
	dep.Status = appsv1.DeploymentStatus{}
	require.NoError(t, c.Status().Update(context.Background(), dep))
}

func twoFactorCondition(t *testing.T, c client.Client) *metav1.Condition {
	t.Helper()
	return meta.FindStatusCondition(getCI(t, c).Status.Conditions, condTwoFactorSignIn)
}

func dexSessionsValue(t *testing.T, r *ClusterIdentityReconciler) string {
	t.Helper()
	dep, err := r.getDeployment(context.Background(), dexDeploymentName, dexNamespace)
	require.NoError(t, err)
	return envValue(dep.Spec.Template.Spec.Containers[0].Env, dexcfg.SessionsEnv)
}

func exists(t *testing.T, c client.Client, obj client.Object, namespace, name string) bool {
	t.Helper()
	err := c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, obj)
	require.NoError(t, client.IgnoreNotFound(err))
	return err == nil
}

func TestTwoFactorSignInTurnsOnAndOff(t *testing.T) {
	r, c, factors := twoFactorCluster(t, steadyDexConfig)

	res := reconcileOnce(t, r)
	assert.Equal(t, twoFactorPollInterval, res.RequeueAfter)
	assert.Equal(t, []signinfactor.Account{{Email: "admin@acme.kipper.run"}, {Email: "dev@example.com", UserID: "u1"}}, factors.prepared)
	on, err := requiresTwoFactor(liveDexConfig(t, r))
	require.NoError(t, err)
	assert.True(t, on)
	assert.Equal(t, "true", dexSessionsValue(t, r))
	assert.Equal(t, metav1.ConditionFalse, twoFactorCondition(t, c).Status)
	assert.Zero(t, factors.ended, "a session started before Dex restarts would survive")
	assert.True(t, exists(t, c, &networkingv1.Ingress{}, "kipper-system", serving.SignInCodesIngressName))
	assert.True(t, exists(t, c, &networkingv1.NetworkPolicy{}, "dex", platform.DexNetworkPolicyName))

	markReady(t, c, "dex", "dex")
	reconcileOnce(t, r)
	assert.Equal(t, metav1.ConditionTrue, twoFactorCondition(t, c).Status)
	assert.Equal(t, 1, factors.ended)
	res = reconcileOnce(t, r)
	assert.Equal(t, factorRefreshInterval, res.RequeueAfter)
	assert.Equal(t, 1, factors.ended, "only turning it on ends sessions")

	ci := getCI(t, c)
	ci.Spec.RequireTwoFactor = false
	require.NoError(t, c.Update(context.Background(), ci))
	startDexRollout(t, c)
	reconcileOnce(t, r)
	on, err = requiresTwoFactor(liveDexConfig(t, r))
	require.NoError(t, err)
	assert.False(t, on)
	assert.Empty(t, dexSessionsValue(t, r))
	assert.Nil(t, twoFactorCondition(t, c))
	assert.True(t, exists(t, c, &networkingv1.Ingress{}, "kipper-system", serving.SignInCodesIngressName), "the old Dex still asks for codes")
	assert.True(t, exists(t, c, &networkingv1.NetworkPolicy{}, "dex", platform.DexNetworkPolicyName))
	assert.Nil(t, factors.withdrawn)

	markReady(t, c, "dex", "dex")
	reconcileOnce(t, r)
	assert.Len(t, factors.withdrawn, 2)
	assert.False(t, exists(t, c, &networkingv1.Ingress{}, "kipper-system", serving.SignInCodesIngressName))
	assert.False(t, exists(t, c, &networkingv1.NetworkPolicy{}, "dex", platform.DexNetworkPolicyName))
}

func TestTwoFactorSignInEndsSessionsAgainAfterDexLostTheSetting(t *testing.T) {
	r, c, factors := twoFactorCluster(t, steadyDexConfig)
	reconcileOnce(t, r)
	markReady(t, c, "dex", "dex")
	reconcileOnce(t, r)
	require.Equal(t, 1, factors.ended)

	cm := &corev1.ConfigMap{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "dex", Name: "dex-config"}, cm))
	cm.Data["config.yaml"] = steadyDexConfig
	require.NoError(t, c.Update(context.Background(), cm))
	startDexRollout(t, c)
	reconcileOnce(t, r)
	assert.Equal(t, metav1.ConditionFalse, twoFactorCondition(t, c).Status)
	markReady(t, c, "dex", "dex")
	reconcileOnce(t, r)
	assert.Equal(t, 2, factors.ended, "a session that began without a code would survive")
}

func TestTwoFactorGuardComesBeforeDexAsks(t *testing.T) {
	r, c, _ := twoFactorCluster(t, strings.Replace(steadyDexConfig, "dex--acme", "dex--other", 1))
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: ClusterIdentityName}})
	require.Error(t, err, "the configuration is refused because its issuer differs")
	assert.True(t, exists(t, c, &networkingv1.Ingress{}, "kipper-system", serving.SignInCodesIngressName))
	assert.True(t, exists(t, c, &networkingv1.NetworkPolicy{}, "dex", platform.DexNetworkPolicyName))
}

func TestTwoFactorSignInStaysOffWhenFactorsCannotBeWritten(t *testing.T) {
	r, c, factors := twoFactorCluster(t, steadyDexConfig)
	factors.err = errors.New("storage is down")

	res := reconcileOnce(t, r)
	assert.NotZero(t, res.RequeueAfter)
	on, err := requiresTwoFactor(liveDexConfig(t, r))
	require.NoError(t, err)
	assert.False(t, on, "Dex would offer a QR code to anyone with a password")
	assert.Contains(t, twoFactorCondition(t, c).Message, "storage is down")
}

func TestTwoFactorSignInRefusesASharedUserID(t *testing.T) {
	r, c, factors := twoFactorCluster(t, steadyDexConfig+"- {email: other@example.com, hash: HASH, username: other}\n")
	reconcileOnce(t, r)
	assert.Nil(t, factors.prepared)
	assert.Contains(t, twoFactorCondition(t, c).Message, "other@example.com")
}

func TestTwoFactorSignInReportsADexThatDoesNotAsk(t *testing.T) {
	r, c, factors := twoFactorCluster(t, steadyDexConfig)
	r.Prober = fakeProber{served: true, asks: false}
	reconcileOnce(t, r)
	markReady(t, c, "dex", "dex")
	reconcileOnce(t, r)
	assert.Equal(t, metav1.ConditionFalse, twoFactorCondition(t, c).Status)
	assert.Zero(t, factors.ended)
}

func TestTwoFactorSignInSurvivesAHostChange(t *testing.T) {
	r, c, factors := twoFactorCluster(t, steadyDexConfig)
	reconcileOnce(t, r)
	// An unreadable factor must not hold up the host change.
	factors.err = errors.New("unreadable factor")
	future := metav1.NewTime(time.Now().Add(time.Hour))

	guard := []client.Object{
		&networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Namespace: "kipper-system", Name: serving.SignInCodesIngressName}},
		&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "dex", Name: platform.DexNetworkPolicyName}},
	}
	for _, phase := range []string{phaseDualServe, phaseAwaitingApproval, phaseDegraded, phaseContracting} {
		ci := getCI(t, c)
		ci.Spec.KeepOldHostsUntil = &future
		require.NoError(t, c.Update(context.Background(), ci))
		ci.Status.Transition = &kipperv1.TransitionStatus{Phase: phase, From: newHosts(), To: newHosts(), Nonce: "n",
			FromIdentity: steadyFor("acme.kipper.run", newHosts()), ToIdentity: steadyFor("acme.kipper.run", newHosts())}
		require.NoError(t, c.Status().Update(context.Background(), ci))

		factors.prepared = nil
		for _, obj := range guard {
			require.NoError(t, c.Delete(context.Background(), obj))
		}
		result := reconcileOnce(t, r)
		assert.NotZero(t, result, "nothing else refreshes the factors in phase %s", phase)
		for _, obj := range guard {
			assert.True(t, exists(t, c, obj, obj.GetNamespace(), obj.GetName()), "%T in phase %s", obj, phase)
		}
		assert.NotEmpty(t, factors.prepared, "the factors are kept current in phase %s", phase)
		on, err := requiresTwoFactor(liveDexConfig(t, r))
		require.NoError(t, err)
		assert.True(t, on, phase)
		assert.Equal(t, "true", dexSessionsValue(t, r), phase)
	}
}

// watchGuardedHosts fails the test when a write leaves Dex with a host that the
// guard does not cover. It returns a reader for the hosts of an Ingress.
func watchGuardedHosts(t *testing.T, r *ClusterIdentityReconciler, c client.Client) (hosts func(namespace, name string) []string, sawThreeHosts func() bool) {
	t.Helper()
	widened := false
	hosts = func(namespace, name string) []string {
		var ing networkingv1.Ingress
		require.NoError(t, client.IgnoreNotFound(c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, &ing)))
		return ingressHosts(ing)
	}
	check := func(err error) error {
		var guard networkingv1.Ingress
		require.NoError(t, client.IgnoreNotFound(c.Get(context.Background(), types.NamespacedName{Namespace: "kipper-system", Name: serving.SignInCodesIngressName}, &guard)))
		if len(guard.Spec.Rules) > 0 {
			assert.NotEmpty(t, guard.Annotations["traefik.ingress.kubernetes.io/router.middlewares"], "the sign-in pages need the security headers")
		}
		if len(guard.Spec.Rules) == 3 {
			assert.Equal(t, "kipper-system-security-headers-max-age@kubernetescrd", guard.Annotations["traefik.ingress.kubernetes.io/router.middlewares"],
				"an added host can belong to any domain")
			widened = true
		}
		assert.Subset(t, hosts("kipper-system", serving.SignInCodesIngressName), hosts("dex", "dex"), "every Dex host needs the guard after every write")
		return err
	}
	r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if ing, ok := obj.(*networkingv1.Ingress); ok && key.Name == "dex" && len(ing.Spec.Rules) > 1 {
				ing.Spec.Rules = ing.Spec.Rules[:1] // a cache that has not seen the last write
			}
			return nil
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			return check(c.Create(ctx, obj, opts...))
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			return check(c.Update(ctx, obj, opts...))
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			return check(c.Patch(ctx, obj, patch, opts...))
		},
	})
	return hosts, func() bool { return widened }
}

func TestTwoFactorGuardCoversAnAbandonedTarget(t *testing.T) {
	cfg, err := dexcfg.Load(strings.ReplaceAll(steadyDexConfig, "--acme", "-acme"))
	require.NoError(t, err)
	cfg.RequireTwoFactor("acme.kipper.run")
	asks, err := cfg.Marshal()
	require.NoError(t, err)
	third := kipperv1.ClusterIdentitySpec{Domain: "third.example.com", RequireTwoFactor: true}
	back := kipperv1.ClusterIdentitySpec{Domain: "acme.kipper.run", RequireTwoFactor: true,
		Hosts: &kipperv1.IdentityHosts{Console: oldHosts().Console, ConsoleAPI: oldHosts().ConsoleAPI, Dex: oldHosts().Dex}}
	for name, tc := range map[string]struct {
		phase string
		spec  kipperv1.ClusterIdentitySpec
		want  []string
	}{
		"another target":            {phase: phaseDualServe, spec: third, want: []string{oldHosts().Dex, serving.ResolveHosts("third.example.com", serving.Overrides{}).Dex}},
		"canceled":                  {phase: phaseAwaitingApproval, spec: back, want: []string{oldHosts().Dex}},
		"given up after a rollback": {phase: phaseDegraded, spec: back, want: []string{oldHosts().Dex}},
	} {
		t.Run(name, func(t *testing.T) {
			ci := transitioningCI(phaseDualServe, oldHosts(), newHosts())
			ci.Spec.RequireTwoFactor = true
			dex := dexDeployment()
			dex.Spec.Template.Spec.Containers = []corev1.Container{{Name: "dex"}}
			r, c := reconcilerFor(append([]client.Object{ci, dexConfigCM(asks), dex, consoleAPIDeployment(oldHosts().Issuer)}, dexSecrets()...)...)
			r.SignInFactors = &fakeFactors{}
			hosts, sawThreeHosts := watchGuardedHosts(t, r, c)

			reconcileOnce(t, r)
			require.ElementsMatch(t, []string{oldHosts().Dex, newHosts().Dex}, hosts("dex", "dex"))

			ci = getCI(t, c)
			ci.Status.Transition.Phase = tc.phase
			require.NoError(t, c.Status().Update(context.Background(), ci))
			ci.Spec = tc.spec
			require.NoError(t, c.Update(context.Background(), ci))
			for range 4 {
				reconcileOnce(t, r)
			}
			assert.ElementsMatch(t, tc.want, hosts("dex", "dex"))
			assert.Equal(t, len(tc.want) == 2, sawThreeHosts(), "the guard covers the old, the abandoned and the next target")
			assert.ElementsMatch(t, tc.want, hosts("kipper-system", serving.SignInCodesIngressName))
		})
	}
}

func TestTwoFactorGuardIgnoresARuleWithoutHost(t *testing.T) {
	r, c, _ := twoFactorCluster(t, steadyDexConfig)
	require.NoError(t, c.Create(context.Background(), &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Namespace: "dex", Name: "dex"},
		Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{}}}}))
	writes := 0
	r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if ing, ok := obj.(*networkingv1.Ingress); ok && ing.Name == serving.SignInCodesIngressName {
				writes++
				assert.Equal(t, []string{newHosts().Dex}, ingressHosts(*ing), "the API server refuses an empty TLS host")
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	reconcileOnce(t, r)
	assert.NotZero(t, writes)
}

func TestTwoFactorGuardReturnsDespiteAnUnreadableFactor(t *testing.T) {
	cfg, err := dexcfg.Load(steadyDexConfig)
	require.NoError(t, err)
	cfg.RequireTwoFactor("acme.kipper.run")
	asks, err := cfg.Marshal()
	require.NoError(t, err)
	r, c, factors := twoFactorCluster(t, asks)
	factors.err = errors.New("unreadable factor")

	_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: ClusterIdentityName}})
	require.ErrorContains(t, err, "unreadable factor")
	assert.True(t, exists(t, c, &networkingv1.Ingress{}, "kipper-system", serving.SignInCodesIngressName))
	assert.True(t, exists(t, c, &networkingv1.NetworkPolicy{}, "dex", platform.DexNetworkPolicyName))
}

func TestTwoFactorGuardOutlastsTheOldDexHost(t *testing.T) {
	cfg, err := dexcfg.Load(steadyDexConfig)
	require.NoError(t, err)
	cfg.RequireTwoFactor("acme.kipper.run")
	asks, err := cfg.Marshal()
	require.NoError(t, err)
	future, past := metav1.NewTime(time.Now().Add(time.Hour)), metav1.NewTime(time.Now().Add(-time.Hour))
	ci := transitioningCI(phaseContracting, oldHosts(), newHosts())
	ci.Spec.RequireTwoFactor, ci.Spec.KeepOldHostsUntil = true, &future
	dex := dexDeployment()
	dex.Spec.Template.Spec.Containers = []corev1.Container{{Name: "dex"}}
	r, c := reconcilerFor(append([]client.Object{ci, dexConfigCM(asks), dex, consoleAPIDeployment(newHosts().Issuer)}, dexSecrets()...)...)
	r.SignInFactors = &fakeFactors{}

	hosts, _ := watchGuardedHosts(t, r, c)

	reconcileOnce(t, r)
	reconcileOnce(t, r)
	require.ElementsMatch(t, []string{oldHosts().Dex, newHosts().Dex}, hosts("dex", "dex"))

	guards := map[string]bool{}
	watched := r.Client
	recordGuards := func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if ing, ok := obj.(*networkingv1.Ingress); ok && ing.Name == serving.SignInCodesIngressName {
			guards[fmt.Sprint(ingressHosts(*ing), ing.Annotations)] = true
		}
		return c.Patch(ctx, obj, patch, opts...)
	}
	r.Client = interceptor.NewClient(watched.(client.WithWatch), interceptor.Funcs{Patch: recordGuards})
	reconcileOnce(t, r)
	assert.Len(t, guards, 1, "a guard that changes within a pass starts the next pass at once")
	r.Client = watched

	ci = getCI(t, c)
	ci.Spec.KeepOldHostsUntil = &past
	require.NoError(t, c.Update(context.Background(), ci))
	r.Client = interceptor.NewClient(watched.(client.WithWatch), interceptor.Funcs{
		Patch: recordGuards,
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return errors.New("status not saved")
		},
	})
	for range 2 {
		clear(guards)
		_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: ClusterIdentityName}})
		require.ErrorContains(t, err, "status not saved")
	}
	assert.Len(t, guards, 1, "a retry after the contraction must not bring the old host back")
	r.Client = watched
	reconcileOnce(t, r)
	assert.Equal(t, []string{newHosts().Dex}, hosts("dex", "dex"))
	assert.Equal(t, []string{newHosts().Dex}, hosts("kipper-system", serving.SignInCodesIngressName))
}

func TestAsksForCodes(t *testing.T) {
	for status, want := range map[int]bool{http.StatusNotFound: false, http.StatusInternalServerError: true} {
		dex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/dex/mfa", r.URL.Path)
			w.WriteHeader(status)
		}))
		asks, err := httpOIDCProber{client: dex.Client(), base: dex.URL + "/dex"}.AsksForCodes(context.Background())
		dex.Close()
		require.NoError(t, err)
		assert.Equal(t, want, asks)
	}
}
