package controllers

import (
	"context"
	"fmt"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
	"github.com/getkipper/kipper/controller/pkg/dexcfg"
	"github.com/getkipper/kipper/controller/pkg/platform"
	"github.com/getkipper/kipper/controller/pkg/serving"
	"github.com/getkipper/kipper/controller/pkg/signinfactor"
)

const (
	twoFactorPollInterval = 3 * time.Second
	// Periodic reconciliation repairs failed writes and stale factors
	// restored from backup.
	factorRefreshInterval = 5 * time.Minute
)

// SignInFactors manages the second factors that Dex checks at sign-in.
type SignInFactors interface {
	// Prepare installs enrolled factors in Dex and locks accounts without
	// one until enrollment.
	Prepare(ctx context.Context, accounts []signinfactor.Account) error
	// EndSessions revokes local Dex sessions and all service UI sessions.
	EndSessions(ctx context.Context) error
	// Withdraw removes Dex identities for the listed accounts while
	// preserving Kipper enrollments.
	Withdraw(ctx context.Context, accounts []signinfactor.Account) error
}

// TwoFactorRequired reports the requested policy for local accounts. A missing
// ClusterIdentity means false. Dex may still be restarting.
func TwoFactorRequired(ctx context.Context, c client.Reader) (bool, error) {
	var ci kipperv1.ClusterIdentity
	err := c.Get(ctx, types.NamespacedName{Name: ClusterIdentityName}, &ci)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return ci.Spec.RequireTwoFactor, err
}

func requiresTwoFactor(dexConfig string) (bool, error) {
	if dexConfig == "" {
		return false, nil
	}
	cfg, err := dexcfg.Load(dexConfig)
	if err != nil {
		return false, err
	}
	return cfg.RequiresTwoFactor(), nil
}

// prepareTwoFactor reports whether to require codes in the rendered
// configuration. Prepare factors or locks first to prevent password holders
// from enrolling directly in Dex. A failure blocks initial activation and sets
// the condition. An existing requirement stays in force on a factor write
// error.
func (r *ClusterIdentityReconciler) prepareTwoFactor(ctx context.Context, ci *kipperv1.ClusterIdentity, liveConfig string) (bool, error) {
	if !ci.Spec.RequireTwoFactor || liveConfig == "" {
		return false, nil
	}
	alreadyOn, err := requiresTwoFactor(liveConfig)
	if err != nil {
		return false, err
	}
	if !alreadyOn && meta.IsStatusConditionTrue(ci.Status.Conditions, condTwoFactorSignIn) {
		// A restore can remove the setting. Save the pending state first
		// so finishTwoFactor still revokes sessions that began without a
		// code if this pass fails.
		setCondition(ci, condTwoFactorSignIn, metav1.ConditionFalse, "Starting", "Dex stopped asking for codes and is being set up again")
		if err := r.Status().Update(ctx, ci); err != nil {
			return false, err
		}
	}
	err = r.writeSignInFactors(ctx, liveConfig)
	if err != nil && alreadyOn {
		return true, err
	}
	if err != nil {
		setCondition(ci, condTwoFactorSignIn, metav1.ConditionFalse, "FactorsNotWritten",
			fmt.Sprintf("two-factor sign-in is off because the accounts could not be prepared: %v", err))
		return false, nil
	}
	return true, nil
}

func (r *ClusterIdentityReconciler) writeSignInFactors(ctx context.Context, liveConfig string) error {
	if r.SignInFactors == nil {
		return fmt.Errorf("the factor store is not available")
	}
	accounts, err := localAccounts(liveConfig)
	if err != nil {
		return err
	}
	return r.SignInFactors.Prepare(ctx, accounts)
}

func localAccounts(dexConfig string) ([]signinfactor.Account, error) {
	cfg, err := dexcfg.Load(dexConfig)
	if err != nil {
		return nil, err
	}
	return cfg.LocalAccounts()
}

// applySignInGuard routes public sign-in forms through console-api and
// restricts direct access to Dex inside the cluster.
func (r *ClusterIdentityReconciler) applySignInGuard(ctx context.Context, ingresses []networkingv1.Ingress) error {
	if _, err := r.extendSignInGuard(ctx, ingresses); err != nil {
		return err
	}
	peer, err := ingressControllerPeer(ctx, r.Client)
	if err != nil {
		return fmt.Errorf("reading the ingress controller settings: %w", err)
	}
	desired := platform.DexNetworkPolicyObject(peer)
	policy := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: desired.Namespace, Name: desired.Name}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, policy, func() error {
		policy.Spec = desired.Spec
		return nil
	}); err != nil {
		return fmt.Errorf("applying the Dex network policy: %w", err)
	}
	return nil
}

// extendSignInGuard covers both current and requested Dex hosts when a guard
// is configured. If extra hosts were needed, it returns the narrower Ingress
// to apply after Dex switches hosts. Otherwise it returns nil.
func (r *ClusterIdentityReconciler) extendSignInGuard(ctx context.Context, ingresses []networkingv1.Ingress) (*networkingv1.Ingress, error) {
	i := slices.IndexFunc(ingresses, func(ing networkingv1.Ingress) bool { return ing.Name == serving.SignInCodesIngressName })
	if i < 0 {
		return nil, nil
	}
	// The cache can lag behind, and a host missing from it would lose the guard.
	var dex networkingv1.Ingress
	err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: dexNamespace, Name: "dex"}, &dex)
	if client.IgnoreNotFound(err) != nil {
		return nil, fmt.Errorf("reading the Dex ingress: %w", err)
	}
	guard := ingresses[i].DeepCopy()
	var narrower *networkingv1.Ingress
	for _, host := range ingressHosts(dex) {
		if host == "" || slices.Contains(ingressHosts(*guard), host) {
			continue
		}
		rule := guard.Spec.Rules[0].DeepCopy()
		rule.Host = host
		guard.Spec.Rules = append(guard.Spec.Rules, *rule)
		guard.Spec.TLS[0].Hosts = append(guard.Spec.TLS[0].Hosts, host)
		narrower = ingresses[i].DeepCopy()
	}
	if narrower != nil {
		// The added hosts can belong to any domain, so none gets domain-wide HSTS.
		guard.Annotations["traefik.ingress.kubernetes.io/router.middlewares"] = serving.SecurityHeadersRef(guard.Namespace, ingressHosts(*guard))
	}
	if err := r.applySecurityHeaders(ctx, []networkingv1.Ingress{*guard}); err != nil {
		return nil, err
	}
	if err := r.serverSideApply(ctx, guard); err != nil {
		return nil, fmt.Errorf("applying the sign-in guard: %w", err)
	}
	return narrower, nil
}

func ingressHosts(ing networkingv1.Ingress) []string {
	var hosts []string
	for _, rule := range ing.Spec.Rules {
		hosts = append(hosts, rule.Host)
	}
	return hosts
}

// keepTwoFactorCurrent refreshes factors and the sign-in guard during host
// changes, including while awaiting operator approval. A nonzero duration
// schedules the next refresh.
func (r *ClusterIdentityReconciler) keepTwoFactorCurrent(ctx context.Context, ci *kipperv1.ClusterIdentity) (time.Duration, error) {
	carry, err := r.dexCarry(ctx)
	if err != nil {
		return 0, err
	}
	spec, err := r.transitionSpec(ci, carry)
	if err != nil || !spec.RequireTwoFactor {
		return 0, err
	}
	if spec.Transition != nil && spec.Transition.Phase == serving.PhaseContracting && !contractGraceElapsed(ci) {
		// Match the guard that stepContracting applies during the grace
		// period to avoid alternating Ingress updates that trigger more
		// reconciliations.
		spec.Transition.Phase = serving.PhaseVerifying
	}
	if err := r.writeSignInFactors(ctx, carry.ExistingDexConfig); err != nil {
		// Allow the host change or rollback to finish using the factors
		// already stored in Dex.
		log.FromContext(ctx).Error(err, "refreshing the second factors during a host change")
	}
	objs, err := serving.Render(spec, carry)
	if err != nil {
		return 0, fmt.Errorf("rendering the sign-in guard: %w", err)
	}
	return factorRefreshInterval, r.applySignInGuard(ctx, objs.Ingresses)
}

// finishTwoFactor records rollout progress and revokes sessions once Dex
// starts asking for codes. When disabling two-factor sign-in, it keeps the
// guard until the rollout completes. A nonzero duration schedules another
// pass.
func (r *ClusterIdentityReconciler) finishTwoFactor(ctx context.Context, ci *kipperv1.ClusterIdentity, required bool, configYAML string) (time.Duration, error) {
	if !required {
		if !ci.Spec.RequireTwoFactor {
			meta.RemoveStatusCondition(&ci.Status.Conditions, condTwoFactorSignIn)
		}
		requeue, err := r.withdrawSignInGuard(ctx, configYAML)
		if err != nil {
			return 0, err
		}
		if ci.Spec.RequireTwoFactor {
			return dualServePollInterval, nil
		}
		return requeue, nil
	}

	if meta.IsStatusConditionTrue(ci.Status.Conditions, condTwoFactorSignIn) {
		setCondition(ci, condTwoFactorSignIn, metav1.ConditionTrue, "Required", "local accounts enter a code at sign-in")
		return factorRefreshInterval, nil
	}

	waiting := func(message string) (time.Duration, error) {
		setCondition(ci, condTwoFactorSignIn, metav1.ConditionFalse, "Starting", message)
		return twoFactorPollInterval, nil
	}
	dep, err := r.getDeployment(ctx, dexDeploymentName, dexNamespace)
	if err != nil {
		return 0, err
	}
	if !dexReadyOnConfig(dep, configYAML) {
		return waiting("Dex is restarting with two-factor sign-in")
	}
	asks, err := r.prober().AsksForCodes(ctx)
	if err != nil {
		return waiting(fmt.Sprintf("Dex has not responded yet: %v", err))
	}
	if !asks {
		return waiting("Dex is running without an authenticator. Two-factor sign-in requires Dex 2.46 or later. Check the Dex log for settings it could not read.")
	}
	if err := r.SignInFactors.EndSessions(ctx); err != nil {
		return 0, err
	}
	setCondition(ci, condTwoFactorSignIn, metav1.ConditionTrue, "Required", "local accounts enter a code at sign-in")
	return factorRefreshInterval, nil
}

// withdrawSignInGuard waits for the Dex rollout before removing local Dex
// identities, the sign-in Ingress, and the network policy. A nonzero duration
// indicates when to retry.
func (r *ClusterIdentityReconciler) withdrawSignInGuard(ctx context.Context, configYAML string) (time.Duration, error) {
	var present []client.Object
	for _, obj := range []client.Object{
		&networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Namespace: kipperSystemNamespace, Name: serving.SignInCodesIngressName}},
		&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: dexNamespace, Name: platform.DexNetworkPolicyName}},
	} {
		err := r.Get(ctx, client.ObjectKeyFromObject(obj), obj)
		if err == nil {
			present = append(present, obj)
		} else if client.IgnoreNotFound(err) != nil {
			return 0, err
		}
	}
	if len(present) == 0 {
		return 0, nil
	}
	dep, err := r.getDeployment(ctx, dexDeploymentName, dexNamespace)
	if err != nil {
		return 0, err
	}
	if !dexReadyOnConfig(dep, configYAML) {
		return twoFactorPollInterval, nil
	}
	accounts, err := localAccounts(configYAML)
	if err != nil {
		return 0, err
	}
	if err := r.SignInFactors.Withdraw(ctx, accounts); err != nil {
		return 0, err
	}
	for _, obj := range present {
		if err := client.IgnoreNotFound(r.Delete(ctx, obj)); err != nil {
			return 0, fmt.Errorf("removing %s: %w", obj.GetName(), err)
		}
	}
	return 0, nil
}

// setDexSessions enables browser sessions when Dex requires codes and removes
// the flag when no session settings remain. It reports whether the Deployment
// changed.
func setDexSessions(dep *appsv1.Deployment, configYAML string) (bool, error) {
	cfg, err := dexcfg.Load(configYAML)
	if err != nil {
		return false, err
	}
	i := containerIndex(dep.Spec.Template.Spec.Containers, "dex")
	if i < 0 {
		return false, nil
	}
	c := &dep.Spec.Template.Spec.Containers[i]
	if cfg.RequiresTwoFactor() {
		return mergeEnv(c, []corev1.EnvVar{{Name: dexcfg.SessionsEnv, Value: "true"}}), nil
	}
	j := envIndex(c.Env, dexcfg.SessionsEnv)
	if j < 0 || cfg.UsesSessions() {
		return false, nil
	}
	c.Env = append(c.Env[:j], c.Env[j+1:]...)
	return true, nil
}
