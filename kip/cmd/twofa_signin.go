package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	"github.com/getkipper/kipper/controller/pkg/dexcfg"
	"github.com/getkipper/kipper/controller/pkg/rollout"
	"github.com/getkipper/kipper/controller/pkg/serving"
	"github.com/getkipper/kipper/controller/pkg/signinfactor"
	"github.com/getkipper/kipper/controller/pkg/twofa"
	"github.com/getkipper/kipper/kip/internal/auth"
	"github.com/getkipper/kipper/kip/internal/clusteridentity"
	"github.com/getkipper/kipper/kip/internal/installer"
)

var (
	twofaSignInTimeout      = 3 * time.Minute
	twofaSignInPollInterval = 3 * time.Second
	twofaSignInOffTimeout   = 90 * time.Second
	twofaDexRestartTimeout  = 2 * time.Minute

	twofaSignInAssumeYes bool

	errDomainIsChanging = errors.New("the cluster is changing its domain. Finish or roll back that change first.\n\n  For a lost device, kip 2fa remove and kip 2fa bootstrap work right away")
)

var twofaSignInCmd = &cobra.Command{
	Use:   "sign-in",
	Short: "Ask for an authenticator app code at every sign-in",
	Long: `When two-factor sign-in is on, enter your Kipper password and then a code
from your authenticator app in both the console and kip. Sessions last
12 hours. Use the same app entry for sign-in and cluster migrations.

Before signing in for the first time, set up a device with a code from
'kip 2fa bootstrap' if you haven't already enrolled one. For single sign-on,
your provider determines whether you need a second factor.

Two-factor sign-in is off by default. Only kip can change this setting.

Examples:
  kip 2fa sign-in status
  kip 2fa sign-in on
  kip 2fa sign-in off`,
}

var twofaSignInOnCmd = &cobra.Command{
	Use:   "on",
	Short: "Ask for a code at every sign-in",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		cs, dyn, err := twofaClients(cmd)
		if err != nil {
			return err
		}
		return twofaSignInOn(cmd.Context(), cmd.OutOrStdout(), cs, clusteridentity.New(dyn))
	},
}

var twofaSignInOffCmd = &cobra.Command{
	Use:   "off",
	Short: "Sign in with the password alone",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		cs, dyn, err := twofaClients(cmd)
		if err != nil {
			return err
		}
		return twofaSignInOff(cmd.Context(), cmd.OutOrStdout(), cs, clusteridentity.New(dyn))
	},
}

var twofaSignInStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show whether two-factor sign-in is on and who has enrolled a device",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		cs, dyn, err := twofaClients(cmd)
		if err != nil {
			return err
		}
		return twofaSignInStatus(cmd.Context(), cmd.OutOrStdout(), cs, clusteridentity.New(dyn))
	},
}

// twofaClients uses the local session or retrieves admin credentials over SSH
// so an operator who lost a device can still manage sign-in.
func twofaClients(cmd *cobra.Command) (kubernetes.Interface, dynamic.Interface, error) {
	cluster, err := loadCurrentClusterConfig()
	if err != nil {
		return nil, nil, err
	}
	sshKey, _ := cmd.Flags().GetString("ssh-key")
	store, _ := auth.Load()
	if resetOverSSH(sshKey != "", kubeconfigNeedsSession(cluster.Kubeconfig), hasLocalSession(store, cluster.Domain)) {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "\n  Connecting to %s over SSH, with admin credentials held in memory\n", cluster.Name)
		kubeconfig, err := adminKubeconfigOverSSH(cluster, sshKey)
		if err != nil {
			return nil, nil, err
		}
		restConfig, err := configFromKubeconfig(kubeconfig, cluster)
		if err != nil {
			return nil, nil, err
		}
		cs, csErr := kubernetes.NewForConfig(restConfig)
		dyn, dynErr := dynamic.NewForConfig(restConfig)
		if csErr != nil || dynErr != nil {
			return nil, nil, errors.New("the server's admin kubeconfig could not be used")
		}
		return cs, dyn, nil
	}

	_, k8sClient, err := loadCurrentCluster()
	if err == nil {
		ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
		defer cancel()
		_, err = k8sClient.Clientset().CoreV1().Namespaces().Get(ctx, twofa.Namespace, metav1.GetOptions{})
	}
	if err != nil {
		return nil, nil, fmt.Errorf("%w\n\n  Without a working session, run: %s --ssh-key <key>", err, cmd.CommandPath())
	}
	return k8sClient.Clientset(), k8sClient.Dynamic(), nil
}

// signInSetupPage returns the device setup URL, or an empty string if
// two-factor sign-in is off or the cluster has no active hosts.
func signInSetupPage(ctx context.Context, identities *clusteridentity.Client) (string, error) {
	ci, err := identities.Get(ctx)
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading the sign-in settings: %w", err)
	}
	if !ci.Spec.RequireTwoFactor || ci.Status.ActiveHosts == nil {
		return "", nil
	}
	return "https://" + ci.Status.ActiveHosts.Console + "/two-factor-setup", nil
}

type localAccount struct {
	email     string
	admin     bool
	hasDevice bool
}

// localSubject returns the token subject of the account with a Kipper password,
// or "" if the address has none.
func localSubject(ctx context.Context, cs kubernetes.Interface, email string) (string, error) {
	cfg, err := dexConfig(ctx, cs)
	if err != nil {
		return "", err
	}
	account, _, found := cfg.LocalAccount(email)
	if !found {
		return "", nil
	}
	return signinfactor.Subject(account.UserID, signinfactor.LocalConnector), nil
}

func dexConfig(ctx context.Context, cs kubernetes.Interface) (*dexcfg.Config, error) {
	cm, err := cs.CoreV1().ConfigMaps(dexNamespace).Get(ctx, dexConfigMapName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("reading the Dex configuration: %w", err)
	}
	return dexcfg.Load(cm.Data[dexConfigKey])
}

// localAccounts lists password accounts with their admin and enrollment status
// and returns single sign-on provider names separately.
func localAccounts(ctx context.Context, cs kubernetes.Interface) (accounts []localAccount, providers []string, err error) {
	cfg, err := dexConfig(ctx, cs)
	if err != nil {
		return nil, nil, err
	}
	stored, err := cfg.LocalAccounts()
	if err != nil {
		return nil, nil, fmt.Errorf("%w: reset one account's password in the console to assign it a unique ID", err)
	}
	factors, err := twofa.Factors(ctx, cs)
	if err != nil {
		return nil, nil, err
	}
	roles := getRoles(ctx, cs)
	for _, account := range stored {
		subject := signinfactor.Subject(account.UserID, signinfactor.LocalConnector)
		accounts = append(accounts, localAccount{
			email: account.Email,
			admin: roles[account.Email] == "admin",
			hasDevice: slices.ContainsFunc(factors, func(f twofa.Factor) bool {
				return f.Active() && f.Subject == subject
			}),
		})
	}
	for _, connector := range cfg.Connectors() {
		providers = append(providers, connector.Name)
	}
	return accounts, providers, nil
}

func twofaSignInOn(ctx context.Context, out io.Writer, cs kubernetes.Interface, identities *clusteridentity.Client) error {
	ci, err := identities.Get(ctx)
	if err != nil {
		return fmt.Errorf("reading the cluster's sign-in settings: %w", err)
	}
	if ci.Spec.RequireTwoFactor {
		if err := waitForTwoFactorSignIn(ctx, cs, identities); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "\n  Two-factor sign-in is on\n\n")
		return nil
	}
	if ci.Status.Transition != nil {
		return errDomainIsChanging
	}
	dex, err := cs.AppsV1().Deployments(dexNamespace).Get(ctx, "dex", metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading the Dex deployment: %w", err)
	}
	for _, c := range dex.Spec.Template.Spec.Containers {
		if c.Name != "dex" {
			continue
		}
		if outdated, err := installer.DexUpgradeNeeded(c.Image); err == nil && outdated {
			return fmt.Errorf("two-factor sign-in needs Dex %s. Run kip upgrade first", installer.DexTarget())
		}
	}
	accounts, providers, err := localAccounts(ctx, cs)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(accounts, func(a localAccount) bool { return a.admin && a.hasDevice }) {
		return fmt.Errorf("at least one admin with a Kipper password must set up an authenticator app to keep console access to the cluster.\n\n  Set one up first: Console → Settings → Two-factor authentication")
	}

	_, _ = fmt.Fprintf(out, "\n  Everyone who uses a Kipper password must sign in again, including you.\n  Both the console and kip will require a code from your authenticator app.\n")
	if missing := withoutDevice(accounts); len(missing) > 0 {
		_, _ = fmt.Fprintf(out, "\n  These users must set up a device before they can sign in.\n\n")
		for _, email := range missing {
			_, _ = fmt.Fprintf(out, "    %-40s kip 2fa bootstrap %s\n", email, email)
		}
	}
	printProviders(out, providers)
	cfg, err := dexConfig(ctx, cs)
	if err != nil {
		return err
	}
	if absolute, idle, custom := cfg.CustomRefreshLifetimes(); custom {
		_, _ = fmt.Fprintf(out, "\n  Both custom Dex session limits will change to 12 hours. Turning two-factor sign-in\n  off restores Kipper's defaults. Save these values if you want to restore them later.\n\n")
		_, _ = fmt.Fprintf(out, "    absoluteLifetime   %s\n    validIfNotUsedFor  %s\n", cmp.Or(absolute, "no limit"), cmp.Or(idle, "no limit"))
	}
	_, _ = fmt.Fprintln(out)
	if !twofaSignInAssumeYes && !confirmPrompt("Turn on two-factor sign-in?") {
		_, _ = fmt.Fprintf(out, "\n  Two-factor sign-in remains off.\n\n")
		return nil
	}

	if err := identities.PatchSpec(ctx, map[string]any{"requireTwoFactor": true}); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "\n  Dex is restarting with two-factor sign-in\n")
	if err := waitForTwoFactorSignIn(ctx, cs, identities); err != nil {
		offCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), twofaSignInOffTimeout+twofaDexRestartTimeout+30*time.Second)
		defer cancel()
		if off := turnSignInCodesOff(offCtx, out, cs, identities); off != nil {
			return fmt.Errorf("%w\n\n  Failed to turn two-factor sign-in off again: %w\n  Run kip 2fa sign-in off", err, off)
		}
		return fmt.Errorf("%w\n\n  Two-factor sign-in was turned off again. You can sign in with just your password as before", err)
	}
	_, _ = fmt.Fprintf(out, "  ✔  Two-factor sign-in on\n\n")
	return nil
}

func twofaSignInOff(ctx context.Context, out io.Writer, cs kubernetes.Interface, identities *clusteridentity.Client) error {
	ci, err := identities.Get(ctx)
	if err != nil {
		return fmt.Errorf("reading the cluster's sign-in settings: %w", err)
	}
	if ci.Status.Transition != nil {
		// Without console-api, the change can neither finish nor be rolled back.
		running, err := consoleAPIRuns(ctx, cs)
		if err != nil {
			return err
		}
		if running {
			return errDomainIsChanging
		}
	}
	_, _ = fmt.Fprintf(out, "\n  Turning off two-factor sign-in\n")
	if err := turnSignInCodesOff(ctx, out, cs, identities); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "\n  ✔  Two-factor sign-in is off. After Dex restarts, you can sign in with just your password.\n     Devices remain enrolled, and migrations still require a code.\n\n")
	return nil
}

func consoleAPIRuns(ctx context.Context, cs kubernetes.Interface) (bool, error) {
	dep, err := cs.AppsV1().Deployments(twofa.Namespace).Get(ctx, "console-api", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading the console-api deployment: %w", err)
	}
	return dep.Status.ReadyReplicas > 0, nil
}

func turnSignInCodesOff(ctx context.Context, out io.Writer, cs kubernetes.Interface, identities *clusteridentity.Client) error {
	if err := identities.PatchSpec(ctx, map[string]any{"requireTwoFactor": false}); err != nil {
		return err
	}
	if signInStopsAsking(ctx, cs, identities) {
		return nil
	}
	_, _ = fmt.Fprintf(out, "\n  console-api has not completed the change. kip will update Dex directly.\n")
	return stopAskingInDex(ctx, cs, identities)
}

// signInStopsAsking reports whether console-api has turned the setting off
// within twofaSignInOffTimeout.
func signInStopsAsking(ctx context.Context, cs kubernetes.Interface, identities *clusteridentity.Client) bool {
	ctx, cancel := context.WithTimeout(ctx, twofaSignInOffTimeout)
	defer cancel()
	for {
		if signInCodesAreOff(ctx, cs, identities) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(twofaSignInPollInterval):
		}
	}
}

// signInCodesAreOff checks the config, rollout, sign-in Ingress, and status
// condition because an interrupted change can leave them out of sync.
func signInCodesAreOff(ctx context.Context, cs kubernetes.Interface, identities *clusteridentity.Client) bool {
	cfg, err := dexConfig(ctx, cs)
	if err != nil || cfg.RequiresTwoFactor() {
		return false
	}
	_, err = cs.NetworkingV1().Ingresses(twofa.Namespace).Get(ctx, serving.SignInCodesIngressName, metav1.GetOptions{})
	if !apierrors.IsNotFound(err) {
		return false
	}
	dex, err := cs.AppsV1().Deployments(dexNamespace).Get(ctx, "dex", metav1.GetOptions{})
	if err != nil || !rollout.Settled(dex) || (hasDexSessions(dex) && !cfg.UsesSessions()) {
		return false
	}
	ci, err := identities.Get(ctx)
	return err == nil && ci.Condition(clusteridentity.ConditionTwoFactorSignIn) == nil
}

// stopAskingInDex restores password access when console-api is unavailable and
// users cannot sign in to repair it. Keep routing through console-api until
// Dex finishes restarting without code prompts.
func stopAskingInDex(ctx context.Context, cs kubernetes.Interface, identities *clusteridentity.Client) error {
	cm, err := cs.CoreV1().ConfigMaps(dexNamespace).Get(ctx, dexConfigMapName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading the Dex configuration: %w", err)
	}
	cfg, err := dexcfg.Load(cm.Data[dexConfigKey])
	if err != nil {
		return err
	}
	cfg.DropTwoFactor()
	if cm.Data[dexConfigKey], err = cfg.Marshal(); err != nil {
		return err
	}
	if _, err := cs.CoreV1().ConfigMaps(dexNamespace).Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("writing the Dex configuration: %w", err)
	}
	if err := rolloutRestartDex(ctx, cs, dropDexSessions); err != nil {
		return err
	}
	if err := waitForDexRestart(ctx, cs); err != nil {
		return err
	}
	err = cs.NetworkingV1().Ingresses(twofa.Namespace).Delete(ctx, serving.SignInCodesIngressName, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("restoring direct access to the Dex sign-in pages: %w", err)
	}
	// A stale condition could report success too early the next time
	// two-factor sign-in is enabled.
	return identities.RemoveCondition(ctx, clusteridentity.ConditionTwoFactorSignIn)
}

func waitForDexRestart(ctx context.Context, cs kubernetes.Interface) error {
	ctx, cancel := context.WithTimeout(ctx, twofaDexRestartTimeout)
	defer cancel()
	var last string
	for {
		dex, err := cs.AppsV1().Deployments(dexNamespace).Get(ctx, "dex", metav1.GetOptions{})
		switch {
		case err == nil && rollout.Settled(dex):
			return nil
		case err == nil:
			last = fmt.Sprintf("%d of %d pods of the new version are available", min(dex.Status.UpdatedReplicas, dex.Status.AvailableReplicas), ptr.Deref(dex.Spec.Replicas, 1))
		case ctx.Err() == nil:
			last = err.Error()
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("dex was not ready within %s: %s.\n\n  Two-factor sign-in is off in the Dex configuration. To finish applying the change,\n  wait for Dex to start and run kip 2fa sign-in off again", twofaDexRestartTimeout, last)
		case <-time.After(twofaSignInPollInterval):
		}
	}
}

// dropDexSessions turns off Dex's browser sessions. Without the settings that
// two-factor sign-in gives them, they skip the password for 24 hours.
func dropDexSessions(dex *appsv1.Deployment) {
	containers := dex.Spec.Template.Spec.Containers
	for i := range containers {
		containers[i].Env = slices.DeleteFunc(containers[i].Env, isDexSessionsEnv)
	}
}

func hasDexSessions(dex *appsv1.Deployment) bool {
	return slices.ContainsFunc(dex.Spec.Template.Spec.Containers, func(c corev1.Container) bool {
		return slices.ContainsFunc(c.Env, isDexSessionsEnv)
	})
}

func isDexSessionsEnv(e corev1.EnvVar) bool { return e.Name == dexcfg.SessionsEnv }

// asksForCodes checks the Dex configuration because an interrupted shutdown
// can leave a stale status condition.
func asksForCodes(ctx context.Context, cs kubernetes.Interface) bool {
	cfg, err := dexConfig(ctx, cs)
	return err == nil && cfg.RequiresTwoFactor()
}

func waitForTwoFactorSignIn(ctx context.Context, cs kubernetes.Interface, identities *clusteridentity.Client) error {
	ctx, cancel := context.WithTimeout(ctx, twofaSignInTimeout)
	defer cancel()
	last := "the cluster has not reported any progress"
	for {
		ci, err := identities.Get(ctx)
		if err == nil {
			if !ci.Spec.RequireTwoFactor {
				return fmt.Errorf("this cluster does not recognize the two-factor sign-in setting. Run kip upgrade first")
			}
			if c := ci.Condition(clusteridentity.ConditionTwoFactorSignIn); c != nil {
				if c.Status == "True" && asksForCodes(ctx, cs) {
					return nil
				}
				last = c.Message
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("two-factor sign-in was not ready within %s: %s", twofaSignInTimeout, last)
		case <-time.After(twofaSignInPollInterval):
		}
	}
}

func twofaSignInStatus(ctx context.Context, out io.Writer, cs kubernetes.Interface, identities *clusteridentity.Client) error {
	ci, err := identities.Get(ctx)
	if err != nil {
		return fmt.Errorf("reading the cluster's sign-in settings: %w", err)
	}
	accounts, providers, err := localAccounts(ctx, cs)
	if err != nil {
		return err
	}

	condition := ci.Condition(clusteridentity.ConditionTwoFactorSignIn)
	switch {
	case !ci.Spec.RequireTwoFactor && !signInCodesAreOff(ctx, cs, identities):
		_, _ = fmt.Fprintf(out, "\n  Two-factor sign-in: turning off. Dex may still ask for a code.\n  If this takes more than two minutes, run kip 2fa sign-in off\n")
	case !ci.Spec.RequireTwoFactor:
		_, _ = fmt.Fprintf(out, "\n  Two-factor sign-in: off. The password alone signs in.\n")
	case condition != nil && condition.Status == "True" && asksForCodes(ctx, cs):
		_, _ = fmt.Fprintf(out, "\n  Two-factor sign-in: on\n")
	case condition != nil && condition.Status != "True":
		_, _ = fmt.Fprintf(out, "\n  Two-factor sign-in: not working yet. %s\n", condition.Message)
	default:
		_, _ = fmt.Fprintf(out, "\n  Two-factor sign-in: not working yet. The cluster has not applied the setting.\n")
	}

	_, _ = fmt.Fprintf(out, "\n  %-40s %s\n", "ACCOUNT", "DEVICE")
	for _, account := range accounts {
		device := "none"
		if account.hasDevice {
			device = "set up"
		}
		_, _ = fmt.Fprintf(out, "  %-40s %s\n", account.email, device)
	}
	printProviders(out, providers)
	_, _ = fmt.Fprintln(out)
	return nil
}

func withoutDevice(accounts []localAccount) []string {
	var emails []string
	for _, account := range accounts {
		if !account.hasDevice {
			emails = append(emails, account.email)
		}
	}
	return emails
}

func printProviders(out io.Writer, providers []string) {
	if len(providers) > 0 {
		_, _ = fmt.Fprintf(out, "\n  For accounts from %s, each provider decides whether to require a second factor.\n", strings.Join(providers, ", "))
	}
}
