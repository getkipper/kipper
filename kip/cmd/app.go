package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"

	"github.com/getkipper/kipper/controller/pkg/appowner"
	"github.com/getkipper/kipper/controller/pkg/gitcred"
	"github.com/getkipper/kipper/controller/pkg/giturl"
	"github.com/getkipper/kipper/controller/pkg/internalpath"
	"github.com/getkipper/kipper/controller/pkg/labels"

	"github.com/getkipper/kipper/controller/pkg/secretname"
	"github.com/getkipper/kipper/kip/internal/auth"
	"github.com/getkipper/kipper/kip/internal/config"
	"github.com/getkipper/kipper/kip/internal/deployer"
	"github.com/getkipper/kipper/kip/internal/installer"
	"github.com/getkipper/kipper/kip/internal/manifest"
	"github.com/getkipper/kipper/kip/internal/webhook"
)

var appCmd = &cobra.Command{
	Use:   "app",
	Short: "Manage applications",
}

var appDeployCmd = &cobra.Command{
	Use:   "deploy",
	Short: "Deploy an application",
	RunE:  runAppDeploy,
}

var appListCmd = &cobra.Command{
	Use:   "list",
	Short: "List all applications",
	RunE:  runAppList,
}

var appLogsCmd = &cobra.Command{
	Use:   "logs [app-name]",
	Short: "Print application logs",
	Long: `Print the last 500 log lines from each of the app's current pods and exit.
Use --tail N to change the number of lines per pod. Add -f (--follow) to stream
new lines until all streams end or you press Ctrl+C.

By default, logs are grouped by pod, oldest pod first. In follow mode, lines
from different pods interleave as they arrive. With multiple pods, each line
starts with [pod/<pod>/<container>]. Pods are listed once when the command starts;
follow mode reads those pods only.

Examples:
  kip app logs shop
  kip app logs shop --tail 50
  kip app logs shop -f`,
	Args: cobra.ExactArgs(1),
	RunE: runAppLogs,
}

var appRestartCmd = &cobra.Command{
	Use:   "restart [app-name]",
	Short: "Restart an application",
	Args:  cobra.ExactArgs(1),
	RunE:  runAppRestart,
}

var appDeleteCmd = &cobra.Command{
	Use:   "delete [app-name]",
	Short: "Delete an application",
	Args:  cobra.ExactArgs(1),
	RunE:  runAppDelete,
}

var appUpdateCmd = &cobra.Command{
	Use:   "update [app-name]",
	Short: "Update an application's image, resource profile, health check, redirect domains or refused paths",
	Args:  cobra.ExactArgs(1),
	RunE:  runAppUpdate,
}

var appScaleCmd = &cobra.Command{
	Use:   "scale <app-name> [replicas]",
	Short: "Scale an application to a given number of replicas",
	Args:  cobra.RangeArgs(1, 2),
	RunE:  runAppScale,
}

var appRebuildCmd = &cobra.Command{
	Use:   "rebuild [app-name]",
	Short: "Trigger a new build from the configured git repository",
	Args:  cobra.ExactArgs(1),
	RunE:  runAppRebuild,
}

var appBuildLogsCmd = &cobra.Command{
	Use:   "build-logs [app-name]",
	Short: "Stream build logs for a git-based application",
	Args:  cobra.ExactArgs(1),
	RunE:  runAppBuildLogs,
}

func init() {
	appDeployCmd.Flags().String("name", "", "application name")
	appDeployCmd.Flags().String("image", "", "container image to deploy")
	appDeployCmd.Flags().String("git", "", "git repository URL to build from")
	appDeployCmd.Flags().String("branch", "main", "git branch to build")
	appDeployCmd.Flags().String("git-token", "", "git access token for private repos")
	appDeployCmd.Flags().String("build-memory", "", "memory limit for the in-cluster build, e.g. 6Gi (heavy SSR/bundler builds may need several GiB)")
	appDeployCmd.Flags().String("build-cpu", "", "CPU limit for the in-cluster build, e.g. 2")
	appDeployCmd.Flags().Int("port", 0, "application port")
	appDeployCmd.Flags().Int("replicas", 1, "number of replicas")
	appDeployCmd.Flags().String("project", "", "project namespace to deploy into")
	appDeployCmd.Flags().StringArray("env", nil, "environment variables (KEY=VALUE)")
	appDeployCmd.Flags().StringArray("secret", nil, "secrets (KEY=VALUE, or KEY alone for a hidden prompt)")
	appDeployCmd.Flags().String("route", "", "path route in format group/path (e.g. blog/api/users)")
	appDeployCmd.Flags().Bool("no-security-headers", false, "disable default security headers for this app")
	appDeployCmd.Flags().Int("rate-limit", 0, "custom rate limit in requests per second (0 = cluster default of 100)")
	appDeployCmd.Flags().StringSlice("redirect-from", nil, "hostnames that 301 to this app's own hostname (e.g. www.example.com); repeat or comma-separate, max 10")
	appDeployCmd.Flags().StringSlice("internal-path", nil, "path prefixes refused at the ingress on every route this app has (e.g. /admin, /debug/pprof); matched literally, so an endpoint that must never be public belongs on an unpublished port")
	appDeployCmd.Flags().StringSlice("public-path", nil, "paths that stay public even though a refusal covers them (e.g. /actuator/prometheus)")
	appDeployCmd.Flags().String("environment", "", "target environment (e.g. test, acc, prod)")
	appDeployCmd.Flags().String("memory", "", "fixed memory size, request and limit alike (e.g. 256Mi, 1Gi)")
	appDeployCmd.Flags().String("cpu", "", "fixed CPU size, request and limit alike (e.g. 500m, 1)")
	appDeployCmd.Flags().String("profile", "", "resource profile: lightweight, standard, compute-heavy, memory-heavy, or jvm")
	addHealthFlags(appDeployCmd)
	appDeployCmd.MarkFlagsMutuallyExclusive("profile", "memory")
	appDeployCmd.MarkFlagsMutuallyExclusive("profile", "cpu")

	_ = appDeployCmd.MarkFlagRequired("name")
	_ = appDeployCmd.MarkFlagRequired("port")

	appListCmd.Flags().String("project", "", "project name")
	appListCmd.Flags().String("environment", "", "target environment")

	appRestartCmd.Flags().String("project", "", "project name")
	appRestartCmd.Flags().String("environment", "", "target environment")
	appRestartCmd.Flags().Bool("wait", false, "wait until every pod has been replaced and is ready (up to 15 minutes)")

	appUpdateCmd.Flags().String("image", "", "new container image (e.g. registry.git.example.com/app:v2)")
	appUpdateCmd.Flags().String("profile", "", "resource profile: lightweight, standard, compute-heavy, memory-heavy, or jvm")
	appUpdateCmd.Flags().String("memory", "", "fixed memory size, request and limit alike (e.g. 1Gi)")
	appUpdateCmd.Flags().String("memory-request", "", "memory the app is always guaranteed; the auto-sizer never goes below it (e.g. 512Mi)")
	appUpdateCmd.Flags().String("memory-limit", "", "most memory the app may use; the auto-sizer never goes above it (e.g. 2Gi)")
	appUpdateCmd.Flags().String("cpu", "", "fixed CPU size, request and limit alike (e.g. 500m)")
	appUpdateCmd.Flags().String("cpu-request", "", "CPU the app is always guaranteed; the auto-sizer never goes below it (e.g. 250m)")
	appUpdateCmd.Flags().String("cpu-limit", "", "most CPU the app may use; the auto-sizer never goes above it (e.g. 1)")
	appUpdateCmd.Flags().String("tuning", "", `"auto" clears the CPU and memory values so Kipper sizes the app on its own`)
	appUpdateCmd.Flags().StringSlice("redirect-from", nil, "hostnames that 301 to this app's hostname (e.g. www.example.com); pass empty to clear, max 10")
	appUpdateCmd.Flags().StringSlice("internal-path", nil, "path prefixes refused at the ingress on every route this app has, matched literally; pass empty to clear")
	appUpdateCmd.Flags().StringSlice("public-path", nil, "public paths for closed routes or exceptions to blocked prefixes; pass empty to clear")
	appUpdateCmd.Flags().Bool("closed", false, "publish only the route's public paths; use --closed=false to reopen")
	addHealthFlags(appUpdateCmd)
	appUpdateCmd.Flags().String("project", "", "project name")
	appUpdateCmd.Flags().String("environment", "", "target environment")
	appUpdateCmd.Flags().String("namespace", "", "Use this exact app namespace, bypassing namespace resolution from --project and --environment.")

	appLogsCmd.Flags().String("project", "", "project name")
	appLogsCmd.Flags().String("environment", "", "target environment")
	addLogFlags(appLogsCmd, 500)

	appDeleteCmd.Flags().String("project", "", "project name")
	appDeleteCmd.Flags().String("environment", "", "target environment")

	appScaleCmd.Flags().String("project", "", "project name")
	appScaleCmd.Flags().String("environment", "", "target environment")
	appScaleCmd.Flags().Int("replicas", 0, "number of replicas")

	appRebuildCmd.Flags().String("project", "", "project name")
	appRebuildCmd.Flags().String("environment", "", "target environment")
	appRebuildCmd.Flags().String("commit", "", "git commit SHA to build (defaults to latest)")

	appBuildLogsCmd.Flags().String("project", "", "project name")
	appBuildLogsCmd.Flags().String("environment", "", "target environment")

	appCmd.AddCommand(appDeployCmd)
	appCmd.AddCommand(appListCmd)
	appCmd.AddCommand(appLogsCmd)
	appCmd.AddCommand(appRestartCmd)
	appCmd.AddCommand(appUpdateCmd)
	appCmd.AddCommand(appDeleteCmd)
	appCmd.AddCommand(appScaleCmd)
	appCmd.AddCommand(appRebuildCmd)
	appCmd.AddCommand(appBuildLogsCmd)
	rootCmd.AddCommand(appCmd)
}

func runAppDeploy(cmd *cobra.Command, args []string) error {
	name, _ := cmd.Flags().GetString("name")
	image, _ := cmd.Flags().GetString("image")
	gitURL, _ := cmd.Flags().GetString("git")
	gitToken, _ := cmd.Flags().GetString("git-token")
	gitBranch, _ := cmd.Flags().GetString("branch")
	port, _ := cmd.Flags().GetInt("port")
	replicas, _ := cmd.Flags().GetInt("replicas")
	envSlice, _ := cmd.Flags().GetStringArray("env")
	route, _ := cmd.Flags().GetString("route")

	if image == "" && gitURL == "" {
		return fmt.Errorf("either --image or --git is required")
	}
	if image != "" && gitURL != "" {
		return fmt.Errorf("--image and --git are mutually exclusive")
	}
	// The token is stored against the host its repository names, so with no
	// repository there is no host to record. Storing it anyway wrote a
	// credential with no host recorded, which every path that sends a token
	// then treats as one written before hosts were recorded at all.
	if gitToken != "" && gitURL == "" {
		return fmt.Errorf("--git-token needs --git: a token is stored for the repository it clones")
	}

	// Git-based apps use a placeholder image until the first build completes
	if gitURL != "" && image == "" {
		image = "busybox:latest"
	}

	cluster, k8sClient, err := loadCurrentCluster()
	if err != nil {
		return err
	}

	project, environment := resolveProjectAndEnvironment(cmd, cluster)
	if project == "" {
		project = "default"
	}

	// Resolve namespace from org + project + environment
	namespace := cluster.ResolveNamespace(project, environment)
	if environment != "" {
		clientset := k8sClient.Clientset()
		if _, err := clientset.CoreV1().Namespaces().Get(context.Background(), namespace, metav1.GetOptions{}); err != nil {
			return fmt.Errorf("environment %q not found for project %q (namespace %s does not exist. Create the project first with: kip project create %s --environments %s,...)", environment, project, namespace, project, environment)
		}
	}

	env, err := parseEnvVars(envSlice)
	if err != nil {
		return err
	}

	secretSlice, _ := cmd.Flags().GetStringArray("secret")
	secrets, err := collectDeploySecrets(secretSlice, env)
	if err != nil {
		return err
	}

	warnIfSensitiveEnvKeys(env, "pass them via --secret instead")

	var routeGroup, routePath, domain string
	if route != "" {
		parts := strings.SplitN(route, "/", 2)
		routeGroup = parts[0]
		if len(parts) == 2 {
			routePath = "/" + parts[1]
		} else {
			routePath = "/"
		}
		if environment != "" {
			domain = installer.SubdomainFor(fmt.Sprintf("%s-%s", routeGroup, environment), cluster.Domain)
		} else {
			domain = installer.SubdomainFor(routeGroup, cluster.Domain)
		}
	} else {
		if environment != "" {
			domain = installer.SubdomainFor(fmt.Sprintf("%s-%s", name, environment), cluster.Domain)
		} else {
			domain = installer.SubdomainFor(name, cluster.Domain)
		}
	}

	d := &deployer.Deployer{Client: k8sClient.Clientset(), Dynamic: k8sClient.Dynamic()}
	ctx := context.Background()

	fmt.Printf("\n  Deploying %s...\n", name)
	noSecurityHeaders, _ := cmd.Flags().GetBool("no-security-headers")
	rateLimit, _ := cmd.Flags().GetInt("rate-limit")
	redirectFrom, _ := cmd.Flags().GetStringSlice("redirect-from")
	// Checked before anything is written, and by the same rule kipper.yaml
	// applies, so the two routes to this field cannot disagree about what a
	// valid redirect host is.
	if err := manifest.ValidateRedirectFromHosts(redirectFrom); err != nil {
		return err
	}
	internalPaths, _ := cmd.Flags().GetStringSlice("internal-path")
	publicPaths, _ := cmd.Flags().GetStringSlice("public-path")
	if err := internalpath.Validate(internalPaths); err != nil {
		return fmt.Errorf("--internal-path: %w", err)
	}
	if err := internalpath.Validate(publicPaths); err != nil {
		return fmt.Errorf("--public-path: %w", err)
	}
	memory, _ := cmd.Flags().GetString("memory")
	cpu, _ := cmd.Flags().GetString("cpu")
	profile, _ := cmd.Flags().GetString("profile")
	if profile != "" {
		if err := validateAppProfile(profile); err != nil {
			return err
		}
	}
	buildMemory, _ := cmd.Flags().GetString("build-memory")
	buildCPU, _ := cmd.Flags().GetString("build-cpu")
	healthEdit, err := readHealthFlags(cmd)
	if err != nil {
		return err
	}

	// Record which flags the user actually set so an update only writes those
	// fields (a bare redeploy must not reset replicas, route or branch to their
	// flag defaults). The deployer keys the git-source check off Changed["image"]
	// so setting an image on an app that builds from git is refused rather than
	// silently overwritten by the next build.
	changed := map[string]bool{}
	for _, f := range []string{"image", "git", "branch", "port", "replicas", "env", "route", "no-security-headers", "rate-limit", "redirect-from", "internal-path", "public-path", "memory", "cpu", "profile", "build-memory", "build-cpu"} {
		if cmd.Flags().Changed(f) {
			changed[f] = true
		}
	}

	// Everything from the first Secret write to the App CR write runs inside
	// one closure so that EVERY error return after a Secret exists — the app
	// lookup, the secret pre-check, saveSecret, and Deploy itself — funnels
	// through cleanupDeploySecrets. If the App CR never materialises there is
	// no owner to garbage-collect an invocation-created Secret, so the failure
	// path removes it rather than leaving plaintext credentials behind.
	var gitCredentials string
	var gitCredentialVersion string
	gitCredsCreated := false
	appExisted := false
	secretsCreated := false
	droppedStartup := d.DroppedStartupTimeout(ctx, namespace, name, healthEdit)
	deployErr := func() error {
		// Store git credentials as a K8s Secret if provided.
		if gitToken != "" {
			owner, ownerErr := liveAppOwner(ctx, k8sClient.Dynamic(), namespace, name)
			if ownerErr != nil {
				return ownerErr
			}
			secretName, secretVersion, fresh, err := storeGitCredential(ctx, k8sClient.Clientset(), namespace, name, gitToken, gitURL, owner)
			if err != nil {
				return err
			}
			// Only a Secret this run created is one this run may delete if the
			// deploy then fails. One that was already there belongs to whatever
			// put it there.
			gitCredsCreated = fresh
			gitCredentials = secretName
			gitCredentialVersion = secretVersion
			fmt.Printf("  ✔  Git credentials stored\n")
		}

		// Write the secrets before the App CR so even the first pod start reads
		// them: the reconciler folds app-<app>-secrets into the environment it
		// publishes, and one written afterwards would not be in the generation
		// the first pod starts on. On a redeploy the CR update alone may not roll
		// the pods, so remember whether the app existed and restart it afterwards.
		if len(secrets) > 0 {
			// Only NotFound means "new app". Any other lookup failure aborts
			// before the Secret is touched: silently treating it as new would
			// skip the restart below and leave running pods on the old values.
			_, getErr := d.Dynamic.Resource(deployer.AppGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
			switch {
			case getErr == nil:
				appExisted = true
			case !errors.IsNotFound(getErr):
				return fmt.Errorf("checking for existing app before storing secrets: %w", getErr)
			}
			// The pre-check must distinguish "missing" from "unknown": a
			// transient error mistaken for "pre-existing" would exempt a Secret
			// this invocation is about to create from the failure cleanup.
			_, secErr := k8sClient.Clientset().CoreV1().Secrets(namespace).Get(ctx, secretname.Secrets(secretname.KindApp, name), metav1.GetOptions{})
			switch {
			case errors.IsNotFound(secErr):
				secretsCreated = true
			case secErr != nil:
				return fmt.Errorf("checking for existing secrets before writing: %w", secErr)
			}
			data := make(map[string][]byte, len(secrets))
			for k, v := range secrets {
				data[k] = []byte(v)
			}
			if err := saveSecret(ctx, k8sClient.Clientset(), secretname.KindApp, namespace, name, data); err != nil {
				return fmt.Errorf("storing secrets: %w", err)
			}
			fmt.Printf("  ✔  Secrets stored (%d)\n", len(secrets))
		}

		return d.Deploy(ctx, deployer.Options{
			Name:              name,
			Namespace:         namespace,
			Image:             image,
			Port:              int32(port),     //nolint:gosec // CLI flag values are bounded
			Replicas:          int32(replicas), //nolint:gosec // CLI flag values are bounded
			Domain:            domain,
			Env:               env,
			RouteGroup:        routeGroup,
			RoutePath:         routePath,
			NoSecurityHeaders: noSecurityHeaders,
			RateLimit:         rateLimit,
			RedirectFrom:      redirectFrom,
			InternalPaths:     internalPaths,
			PublicPaths:       publicPaths,
			MemoryLimit:       memory,
			CPULimit:          cpu,
			Profile:           profile,
			GitURL:            gitURL,
			GitBranch:         gitBranch,
			GitCredentials:    gitCredentials,
			BuildMemory:       buildMemory,
			BuildCPU:          buildCPU,
			Health:            healthEdit,
			Changed:           changed,
		})
	}()
	if deployErr != nil {
		cleanupDeploySecrets(ctx, k8sClient.Clientset(), d, namespace, name, gitCredentials, gitCredentialVersion, secretsCreated, gitCredsCreated)
		// A rotation over a pre-existing Secret has already been written at
		// this point: the pods keep the old values, the Secret holds the new
		// ones, and any later restart would flip credentials silently.
		if len(secrets) > 0 && !secretsCreated {
			fmt.Printf("  ⚠  New secret values are stored but not live: the deploy failed, so running pods keep the previous values until a successful deploy or restart\n")
		}
		return deployErr
	}

	// A redeploy that only changed secrets leaves the CR untouched, so the
	// reconciler never rolls the pods; restart explicitly. A brand-new app
	// reads the secrets on its first start and needs no restart. A failed
	// restart fails the command: exit 0 would tell automation the new values
	// are live while the pods still run the old ones, which is exactly wrong
	// during a credential rotation.
	if appExisted && len(secrets) > 0 {
		if restartErr := restartWorkload(ctx, k8sClient.Clientset(), k8sClient.Dynamic(), secretname.KindApp, namespace, name); restartErr != nil {
			return fmt.Errorf("secrets stored, but the app restart failed so running pods still use the old values. Run 'kip app restart %s': %w", name, restartErr)
		}
	}

	if changed["replicas"] {
		if on, err := d.Autoscaled(ctx, namespace, name); err == nil && on {
			fmt.Println(autoscaledReplicasNote(name, replicas))
		}
	}

	fmt.Printf("  ✔  Deployment created\n")
	fmt.Printf("  ✔  Service created\n")
	if note := droppedStartupTimeoutNote(droppedStartup); note != "" {
		fmt.Printf("  ⚠  %s\n", note)
	}
	if gitURL != "" {
		fmt.Printf("  ✔  Git source configured: %s (%s)\n", gitURL, gitBranch)
		fmt.Printf("     Configure a webhook or run 'kip app rebuild %s' to trigger the first build\n", name)
	}
	if routeGroup != "" {
		fmt.Printf("  ✔  Route added: %s → %s\n", routePath, name)
	}
	// Read back the saved route: a bare redeploy preserves a custom host or
	// absent route. Check the outcome because a requested route may be refused.
	line, app := waitForRouteOutcome(ctx, routeReader(d, namespace, name, derivedRouteHost(name, environment, cluster.Domain)), routeOutcomeWait, time.Second)
	fmt.Printf("%s\n\n", line)
	if app != nil {
		if _, stopped, _ := unstructured.NestedMap(app.Object, "spec", "stopped"); stopped {
			fmt.Printf("  !   %s is stopped, so the changes apply when it is started: kip app start %s\n\n", name, name)
		}
	}

	return nil
}

func runAppList(cmd *cobra.Command, args []string) error {
	cluster, k8sClient, err := loadCurrentCluster()
	if err != nil {
		return err
	}

	project, environment := resolveProjectAndEnvironment(cmd, cluster)
	if project == "" {
		project = "default"
	}
	namespace := cluster.ResolveNamespace(project, environment)

	d := &deployer.Deployer{Client: k8sClient.Clientset(), Dynamic: k8sClient.Dynamic()}
	ctx := context.Background()

	apps, err := d.List(ctx, namespace)
	if err != nil {
		return err
	}

	if len(apps) == 0 {
		fmt.Printf("\n  No apps deployed in %q\n\n", namespace)
		return nil
	}

	fmt.Printf("\n  %-20s %-10s %-40s %-10s\n", "NAME", "STATUS", "IMAGE", "READY")
	for _, app := range apps {
		fmt.Printf("  %-20s %-10s %-40s %d/%d\n",
			app.Name, app.Status, app.Image, app.Ready, app.Replicas)
	}
	fmt.Println()

	// An app reads Running whenever its own pods are up, which stays true while
	// the database behind it is dead. The note goes below the table because it
	// is a sentence, and because the app's own status is not what is wrong.
	for _, app := range apps {
		if app.Stopped == nil {
			continue
		}
		fmt.Printf("  !   %s\n", stoppedNote(app.Name, *app.Stopped))
		fmt.Printf("      kip app start %s  starts it again\n\n", app.Name)
	}
	for _, app := range apps {
		if app.BrokenDependency == "" || app.Stopped != nil {
			continue
		}
		fmt.Printf("  !   %s depends on %s, which is crash-looping\n", app.Name, app.BrokenDependency)
		fmt.Printf("      kip service list  shows why, and what to try\n\n")
	}
	for _, app := range apps {
		if app.RolloutWaiting == "" {
			continue
		}
		fmt.Printf("  !   %s is still rolling out: %s\n\n", app.Name, app.RolloutWaiting)
	}

	return nil
}

func runAppLogs(cmd *cobra.Command, args []string) error {
	appName := args[0]

	ns, k8sClient, err := resolveAppNamespace(cmd, appName)
	if err != nil {
		return err
	}

	return appLogs(context.Background(), k8sClient.Clientset(), ns, appName, readLogFlags(cmd), os.Stdout, os.Stderr)
}

const (
	restartWaitBudget   = 15 * time.Minute
	restartWaitInterval = 3 * time.Second
)

func runAppRestart(cmd *cobra.Command, args []string) error {
	appName := args[0]

	ns, k8sClient, err := resolveAppNamespace(cmd, appName)
	if err != nil {
		return err
	}

	d := &deployer.Deployer{Client: k8sClient.Clientset(), Dynamic: k8sClient.Dynamic()}
	ctx := context.Background()

	fmt.Printf("\n  Restarting %s...\n", appName)
	stamp, err := d.Restart(ctx, ns, appName)
	if err != nil {
		return err
	}
	fmt.Printf("  ✔  Restart triggered\n")
	if wait, _ := cmd.Flags().GetBool("wait"); wait {
		fmt.Printf("  ...  Waiting for every pod to be replaced and ready\n")
		if err := d.WaitForRestart(ctx, ns, appName, stamp, restartWaitBudget, restartWaitInterval); err != nil {
			return err
		}
		fmt.Printf("  ✔  All pods for %s have been replaced and are ready\n", appName)
	}
	fmt.Println()

	return nil
}

func runAppUpdate(cmd *cobra.Command, args []string) error {
	appName := args[0]
	image, _ := cmd.Flags().GetString("image")
	profile, _ := cmd.Flags().GetString("profile")
	redirectSet := cmd.Flags().Changed("redirect-from")
	redirectFrom, _ := cmd.Flags().GetStringSlice("redirect-from")
	if redirectSet {
		if err := manifest.ValidateRedirectFromHosts(redirectFrom); err != nil {
			return err
		}
	}
	internalSet := cmd.Flags().Changed("internal-path")
	internalPaths, _ := cmd.Flags().GetStringSlice("internal-path")
	publicSet := cmd.Flags().Changed("public-path")
	publicPaths, _ := cmd.Flags().GetStringSlice("public-path")
	if err := internalpath.Validate(internalPaths); err != nil {
		return fmt.Errorf("--internal-path: %w", err)
	}
	if err := internalpath.Validate(publicPaths); err != nil {
		return fmt.Errorf("--public-path: %w", err)
	}
	resourceEdits, err := readResourceFlags(cmd).edits()
	if err != nil {
		return err
	}
	healthEdit, err := readHealthFlags(cmd)
	if err != nil {
		return err
	}
	closedSet := cmd.Flags().Changed("closed")
	closed, _ := cmd.Flags().GetBool("closed")
	if image == "" && profile == "" && !redirectSet && !internalSet && !publicSet && !closedSet && resourceEdits == nil && !healthEdit.Any() {
		return fmt.Errorf("nothing to update. Pass one or more of --image, --profile, --memory, --cpu, their -request or -limit forms, --tuning auto, --redirect-from, --internal-path, --public-path, --closed, --health, a --health-* flag, or --liveness-path")
	}

	ns, k8sClient, err := resolveAppNamespace(cmd, appName)
	if err != nil {
		return err
	}

	d := &deployer.Deployer{Client: k8sClient.Clientset(), Dynamic: k8sClient.Dynamic()}
	ctx := context.Background()

	if profile != "" {
		if err := validateAppProfile(profile); err != nil {
			return err
		}
		if err := d.UpdateProfile(ctx, ns, appName, profile); err != nil {
			return err
		}
		fmt.Printf("\n  ✔  Resource profile set to %s: rollout in progress\n", profile)
	}

	if resourceEdits != nil {
		if err := d.UpdateResources(ctx, ns, appName, *resourceEdits); err != nil {
			return err
		}
		fmt.Printf("\n  ✔  %s\n", describeResourceEdits(*resourceEdits))
	}

	if healthEdit.Any() {
		dropped := d.DroppedStartupTimeout(ctx, ns, appName, healthEdit)
		if err := d.UpdateHealth(ctx, ns, appName, healthEdit); err != nil {
			return err
		}
		for _, line := range describeHealthEdit(healthEdit) {
			fmt.Printf("\n  ✔  %s\n", line)
		}
		if note := droppedStartupTimeoutNote(dropped); note != "" {
			fmt.Printf("  ⚠  %s\n", note)
		}
	}

	if redirectSet {
		if err := d.UpdateRedirectFrom(ctx, ns, appName, redirectFrom); err != nil {
			return err
		}
		if len(redirectFrom) == 0 {
			fmt.Printf("\n  ✔  Redirect domains cleared. No restart: the route is rebuilt in place\n")
		} else {
			fmt.Printf("\n  ✔  Redirecting %s. No restart: the route is rebuilt in place\n", strings.Join(redirectFrom, ", "))
			fmt.Printf("     Each needs its own A record pointing at this cluster.\n")
		}
	}

	if internalSet {
		if err := d.UpdateInternalPaths(ctx, ns, appName, internalPaths); err != nil {
			return err
		}
		if len(internalPaths) == 0 {
			fmt.Printf("\n  ✔  Refused paths cleared. No restart: the route is rebuilt in place\n")
		} else {
			fmt.Printf("\n  ✔  Refusing %s. No restart: the route is rebuilt in place\n", strings.Join(internalPaths, ", "))
		}
	}

	if publicSet {
		if err := d.UpdatePublicPaths(ctx, ns, appName, publicPaths); err != nil {
			return err
		}
		if len(publicPaths) == 0 {
			fmt.Printf("\n  ✔  Published paths cleared. No restart: the route is rebuilt in place\n")
		} else {
			fmt.Printf("\n  ✔  Public paths set to %s\n", strings.Join(publicPaths, ", "))
		}
	}

	if closedSet {
		if err := d.UpdateRouteClosed(ctx, ns, appName, closed); err != nil {
			return err
		}
		if closed {
			fmt.Printf("\n  ✔  Route set to closed: only public paths will be published\n")
		} else {
			fmt.Printf("\n  ✔  Route set to open\n")
		}
	}

	if image != "" {
		fmt.Printf("\n  Updating %s → %s\n", appName, image)
		if err := d.UpdateImage(ctx, ns, appName, image); err != nil {
			return err
		}
		_ = webhook.RecordDeploy(ctx, k8sClient.Dynamic(), ns, appName, image, "", "manual")
		fmt.Printf("  ✔  Image updated: rollout in progress\n")
	}
	fmt.Println()

	return nil
}

// validateAppProfile checks a --profile value against the App CRD's named
// profiles. custom is excluded: it is what explicit --cpu/--memory values
// produce, never something to ask for by name.
func validateAppProfile(profile string) error {
	switch profile {
	case "lightweight", "standard", "compute-heavy", "memory-heavy", "jvm":
		return nil
	}
	return fmt.Errorf("unknown profile %q (available: lightweight, standard, compute-heavy, memory-heavy, jvm)", profile)
}

func runAppDelete(cmd *cobra.Command, args []string) error {
	appName := args[0]

	ns, k8sClient, err := resolveAppNamespace(cmd, appName)
	if err != nil {
		return err
	}

	d := &deployer.Deployer{Client: k8sClient.Clientset(), Dynamic: k8sClient.Dynamic()}
	ctx := context.Background()

	fmt.Printf("\n  Deleting %s...\n", appName)
	if err := d.Delete(ctx, ns, appName); err != nil {
		return err
	}
	fmt.Printf("  ✔  App deleted\n\n")

	return nil
}

func runAppScale(cmd *cobra.Command, args []string) error {
	appName := args[0]
	flagReplicas, _ := cmd.Flags().GetInt("replicas")
	replicas, err := scaleCount(args, flagReplicas, cmd.Flags().Changed("replicas"))
	if err != nil {
		return err
	}

	ns, k8sClient, err := resolveAppNamespace(cmd, appName)
	if err != nil {
		return err
	}

	d := &deployer.Deployer{Client: k8sClient.Clientset(), Dynamic: k8sClient.Dynamic()}
	ctx := context.Background()

	fmt.Printf("\n  Scaling %s to %d replicas...\n", appName, replicas)
	if err := d.Scale(ctx, ns, appName, int32(replicas)); err != nil { //nolint:gosec // CLI flag values are bounded
		return err
	}
	if stopped, err := d.Stopped(ctx, ns, appName); err == nil && stopped {
		fmt.Printf("  ✔  %s is stopped. It will run %d replicas when started\n\n", appName, replicas)
		return nil
	}
	fmt.Printf("  ✔  Scaled to %d replicas\n\n", replicas)

	return nil
}

// scaleCount reads the replica count from the second argument or --replicas.
// It requires an app name in args[0] and a count between zero and math.MaxInt32.
// If both forms are supplied, they must agree. Requiring a count prevents
// accidental scaling to zero when the flag is omitted.
func scaleCount(args []string, flagValue int, flagSet bool) (int, error) {
	if len(args) < 2 {
		if !flagSet {
			return 0, fmt.Errorf("specify how many replicas to run, for example: kip app scale %s 3, or use --replicas 3", args[0])
		}
		if flagValue < 0 || flagValue > math.MaxInt32 {
			return 0, fmt.Errorf("invalid replica count %d for --replicas. Use a whole number from 0 to 2147483647", flagValue)
		}
		return flagValue, nil
	}
	n, err := strconv.Atoi(args[1])
	if err != nil || n < 0 || n > math.MaxInt32 {
		return 0, fmt.Errorf("invalid replica count %q. Use a whole number from 0 to 2147483647", args[1])
	}
	if flagSet && flagValue != n {
		return 0, fmt.Errorf("the count %d and --replicas %d differ. Specify the count in one place", n, flagValue)
	}
	return n, nil
}

func runAppRebuild(cmd *cobra.Command, args []string) error {
	appName := args[0]
	commit, _ := cmd.Flags().GetString("commit")

	cluster, k8sClient, err := loadCurrentCluster()
	if err != nil {
		return err
	}

	project, environment := resolveProjectAndEnvironment(cmd, cluster)
	if project == "" {
		project = "default"
	}
	ns := cluster.ResolveNamespace(project, environment)

	// Verify the app has git configured
	ctx := context.Background()
	appObj, err := k8sClient.Dynamic().Resource(deployer.AppGVR).Namespace(ns).Get(ctx, appName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("app %q not found: %w", appName, err)
	}

	gitSpec, found, _ := unstructured.NestedMap(appObj.Object, "spec", "git")
	if !found || gitSpec == nil {
		return fmt.Errorf("app %q has no git source configured: deploy with --git first", appName)
	}

	job, err := requestRebuild(ctx, cluster, ns, appName, commit)
	if err != nil {
		return err
	}

	fmt.Printf("\n  ✔  Build triggered for %s\n", appName)
	if job != "" {
		fmt.Printf("     Job: %s\n", job)
	}
	fmt.Printf("     Stream logs: kip app build-logs %s --project %s", appName, project)
	if environment != "" {
		fmt.Printf(" --environment %s", environment)
	}
	fmt.Printf("\n\n")

	return nil
}

// requestRebuild asks the console API to build the app from its Git source and
// returns the build Job's name, or "" when the API does not report it. An empty
// commit lets the API choose the image tag.
func requestRebuild(ctx context.Context, cluster *config.Cluster, namespace, appName, commit string) (string, error) {
	store, err := auth.Load()
	if err != nil {
		return "", fmt.Errorf("loading auth: %w", err)
	}
	token, err := store.Token(cluster.Domain, cluster.DexHost())
	if err != nil {
		return "", err
	}

	body, _ := json.Marshal(map[string]string{"commit": commit})
	url := fmt.Sprintf("https://%s/api/v1/projects/%s/apps/%s/rebuild", cluster.ConsoleAPIHost(), namespace, appName)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("calling rebuild API: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized {
		return "", authRejectedError(ctx, cluster)
	}
	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("rebuild failed: %s", string(respBody))
	}
	var result struct {
		Job string `json:"job"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&result)
	return result.Job, nil
}

// latestBuildPod returns the most recent build Pod for an app.
//
// Builds run in labels.BuildsNamespace, never beside the app they build, so the
// app's own namespace is the wrong place to look: listing there finds nothing
// however well the build went, and reported "no build found" for apps that had
// built and were serving. The app's namespace still matters as a filter, since
// two projects may each hold an app of the same name and their builds share one
// namespace.
func latestBuildPod(ctx context.Context, clientset kubernetes.Interface, appName, appNamespace string) (*corev1.Pod, error) {
	pods, err := clientset.CoreV1().Pods(labels.BuildsNamespace).List(ctx, metav1.ListOptions{LabelSelector: buildSelector(appName, appNamespace)})
	if err != nil {
		// Distinct from an empty list. Reporting a refused or failed request as
		// "no build found" sends the reader hunting for a build that may be
		// running perfectly well.
		return nil, fmt.Errorf("listing builds for %q in %s: %w", appName, labels.BuildsNamespace, err)
	}
	if len(pods.Items) == 0 {
		return nil, fmt.Errorf("no build found for %q in project namespace %s. A build's pod is removed an hour after it finishes, "+
			"so a build that finished over an hour ago also produces this result. Run 'kip app rebuild %s' to start a new one",
			appName, appNamespace, appName)
	}

	return newestPod(pods.Items), nil
}

// buildStartWait bounds how long kip app build-logs waits for a build that has
// no pod yet, so a build stuck in the queue cannot hold the command forever.
const buildStartWait = 30 * time.Minute

// buildPodToFollow returns the pod of the app's newest build Job. While that
// Job has no pod, it writes a notice to out saying whether the build waits for
// a slot or is starting, then polls at interval for up to startWait. A Job
// that finishes or is deleted without a pod, a wait that runs out, lookup
// failures and context cancellation return an error. Only an app with no build
// Job falls back to latestBuildPod.
func buildPodToFollow(ctx context.Context, clientset kubernetes.Interface, appName, appNamespace string, out io.Writer, interval, startWait time.Duration) (*corev1.Pod, error) {
	jobs, err := clientset.BatchV1().Jobs(labels.BuildsNamespace).List(ctx, metav1.ListOptions{LabelSelector: buildSelector(appName, appNamespace)})
	if err != nil {
		return nil, fmt.Errorf("listing builds for %q in %s: %w", appName, labels.BuildsNamespace, err)
	}
	job := newestBuildJob(jobs.Items)
	if job == nil {
		return latestBuildPod(ctx, clientset, appName, appNamespace)
	}

	pod, err := buildPodOf(ctx, clientset, job)
	if err != nil || pod != nil {
		return pod, err
	}
	queued := buildQueued(job)
	switch {
	case buildJobFinished(job):
		return nil, fmt.Errorf("the build of %s has no log to show. Its pod was removed after the build ended, or the build ended before its pod started. "+
			"Run 'kip app rebuild %s' to start a new build", appName, appName)
	case queued:
		_, _ = fmt.Fprintf(out, "  Waiting for a build slot. The build of %s starts once the builds ahead of it finish.\n", appName)
	default:
		_, _ = fmt.Fprintf(out, "  Starting the build of %s.\n", appName)
	}

	// The bound covers the requests too, so a stalled API call cannot outlast it.
	waitCtx, cancel := context.WithTimeout(ctx, startWait)
	defer cancel()
	stopped := func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("the build of %s did not start within %s, so kip stopped following it. The build keeps its place in the queue. "+
			"Run 'kip app build-logs %s' to follow it again", appName, startWait, appName)
	}
	for {
		select {
		case <-waitCtx.Done():
			return nil, stopped()
		case <-time.After(interval):
		}
		pod, err := buildPodOf(waitCtx, clientset, job)
		if waitCtx.Err() != nil {
			return nil, stopped()
		}
		if err != nil || pod != nil {
			return pod, err
		}
		current, err := clientset.BatchV1().Jobs(labels.BuildsNamespace).Get(waitCtx, job.Name, metav1.GetOptions{})
		if waitCtx.Err() != nil {
			return nil, stopped()
		}
		if err != nil && !errors.IsNotFound(err) {
			return nil, fmt.Errorf("reading build %s: %w", job.Name, err)
		}
		if err != nil || buildJobFinished(current) {
			if queued {
				return nil, fmt.Errorf("the build of %s left the queue without starting. It may have been canceled or replaced by a newer build. "+
					"Run 'kip app build-logs %s' to follow the newest build", appName, appName)
			}
			return nil, fmt.Errorf("the build of %s ended before its pod started. It may have been canceled or replaced by a newer build. "+
				"Run 'kip app build-logs %s' to follow the newest build", appName, appName)
		}
	}
}

// buildPodOf returns the newest pod of a build Job, or nil while it has none.
func buildPodOf(ctx context.Context, clientset kubernetes.Interface, job *batchv1.Job) (*corev1.Pod, error) {
	pods, err := clientset.CoreV1().Pods(labels.BuildsNamespace).List(ctx, metav1.ListOptions{LabelSelector: batchv1.JobNameLabel + "=" + job.Name})
	if err != nil {
		return nil, fmt.Errorf("listing the pods of build %s: %w", job.Name, err)
	}
	if len(pods.Items) == 0 {
		return nil, nil
	}
	return newestPod(pods.Items), nil
}

func buildSelector(appName, appNamespace string) string {
	return fmt.Sprintf("%s=%s,%s=%s,%s=%s",
		labels.AppRef, appName,
		labels.Build, labels.BuildTrue,
		labels.SourceNamespace, appNamespace)
}

// newestBuildJob returns the newest Job, or nil for an empty list.
// Creation-time ties select the lexicographically greatest name, matching console-api.
func newestBuildJob(jobs []batchv1.Job) *batchv1.Job {
	var newest *batchv1.Job
	for i := range jobs {
		j := &jobs[i]
		if newest == nil || j.CreationTimestamp.After(newest.CreationTimestamp.Time) ||
			(j.CreationTimestamp.Equal(&newest.CreationTimestamp) && j.Name > newest.Name) {
			newest = j
		}
	}
	return newest
}

func newestPod(pods []corev1.Pod) *corev1.Pod {
	newest := &pods[0]
	for i := range pods {
		if pods[i].CreationTimestamp.After(newest.CreationTimestamp.Time) {
			newest = &pods[i]
		}
	}
	return newest
}

// buildQueued reports whether a build Job still waits for console-api to
// resume it, which it does when a build slot frees up.
func buildQueued(job *batchv1.Job) bool {
	return job.Spec.Suspend != nil && *job.Spec.Suspend && !buildJobFinished(job)
}

func buildJobFinished(job *batchv1.Job) bool {
	if job.Status.Succeeded > 0 || job.Status.Failed > 0 {
		return true
	}
	for _, c := range job.Status.Conditions {
		if (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func runAppBuildLogs(cmd *cobra.Command, args []string) error {
	appName := args[0]

	appNamespace, k8sClient, err := resolveAppNamespace(cmd, appName)
	if err != nil {
		return err
	}

	ctx := context.Background()
	clientset := k8sClient.Clientset()

	latest, err := buildPodToFollow(ctx, clientset, appName, appNamespace, os.Stdout, 2*time.Second, buildStartWait)
	if err != nil {
		return err
	}

	fmt.Printf("  Streaming build logs for %s (pod: %s)...\n\n", appName, latest.Name)
	return followBuild(ctx, clientset, latest, os.Stdout, 2*time.Second)
}

// followBuild streams stage logs in pod specification order, starting with init
// containers and the last 1000 lines of each log. It waits for each stage to
// start and stops reading stages if the pod finishes before one starts.
// Errors opening log streams are printed and skipped. Once the pod finishes,
// it returns buildOutcome's result. Pod lookup errors and context cancellation
// stop polling.
func followBuild(ctx context.Context, clientset kubernetes.Interface, pod *corev1.Pod, out io.Writer, interval time.Duration) error {
	pods := clientset.CoreV1().Pods(pod.Namespace)
	for _, c := range append(append([]corev1.Container{}, pod.Spec.InitContainers...), pod.Spec.Containers...) {
		current, err := waitForBuildPod(ctx, pods.Get, pod.Name, interval, func(p *corev1.Pod) bool {
			state := buildContainerState(p, c.Name)
			return state.Running != nil || state.Terminated != nil || buildFinished(p)
		})
		if err != nil {
			return err
		}
		if state := buildContainerState(current, c.Name); state.Running == nil && state.Terminated == nil {
			break
		}
		tailLines := int64(1000)
		stream, err := pods.GetLogs(pod.Name, &corev1.PodLogOptions{Container: c.Name, Follow: true, TailLines: &tailLines}).Stream(ctx)
		if err != nil {
			_, _ = fmt.Fprintf(out, "--- %s ---\n  ⚠  could not read this stage's log: %v\n", c.Name, err)
			continue
		}
		_, _ = fmt.Fprintf(out, "--- %s ---\n", c.Name)
		_, _ = io.Copy(out, stream)
		_ = stream.Close()
	}
	final, err := waitForBuildPod(ctx, pods.Get, pod.Name, interval, buildFinished)
	if err != nil {
		return err
	}
	return buildOutcome(final)
}

func buildFinished(p *corev1.Pod) bool {
	return p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
}

// waitForBuildPod polls at interval until done accepts the pod, a lookup fails,
// or the context is cancelled. It returns the accepted pod or an error.
func waitForBuildPod(ctx context.Context, get func(context.Context, string, metav1.GetOptions) (*corev1.Pod, error), name string, interval time.Duration, done func(*corev1.Pod) bool) (*corev1.Pod, error) {
	for {
		p, err := get(ctx, name, metav1.GetOptions{})
		if errors.IsNotFound(err) {
			return nil, fmt.Errorf("the build pod %s was removed before the build finished", name)
		}
		if err != nil {
			return nil, fmt.Errorf("reading the build pod %s: %w", name, err)
		}
		if done(p) {
			return p, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
	}
}

func buildContainerState(p *corev1.Pod, name string) corev1.ContainerState {
	for _, s := range append(append([]corev1.ContainerStatus{}, p.Status.InitContainerStatuses...), p.Status.ContainerStatuses...) {
		if s.Name == name {
			return s.State
		}
	}
	return corev1.ContainerState{}
}

// buildOutcome returns nil for a successful pod. Otherwise, it returns an error
// naming the first stage in specification order with a non-zero exit code and
// includes its exit code and reason. If none is found, it uses the pod's reason
// and message.
func buildOutcome(p *corev1.Pod) error {
	if p.Status.Phase == corev1.PodSucceeded {
		return nil
	}
	for _, c := range append(append([]corev1.Container{}, p.Spec.InitContainers...), p.Spec.Containers...) {
		if t := buildContainerState(p, c.Name).Terminated; t != nil && t.ExitCode != 0 {
			return fmt.Errorf("the build failed: stage %s exited with code %d (%s)", c.Name, t.ExitCode, t.Reason)
		}
	}
	return fmt.Errorf("the build failed: %s", strings.TrimSpace(p.Status.Reason+" "+p.Status.Message))
}

// parseEnvVars turns KEY=VALUE strings into a map. A malformed entry (no '=',
// or an empty key) fails the whole batch rather than being silently dropped, so
// a typo like `env set app FOO` is reported instead of quietly setting nothing.
func parseEnvVars(envSlice []string) (map[string]string, error) {
	env := make(map[string]string, len(envSlice))
	for _, e := range envSlice {
		key, value, found := strings.Cut(e, "=")
		if !found {
			return nil, fmt.Errorf("invalid env var %q: expected KEY=VALUE", e)
		}
		if key == "" {
			return nil, fmt.Errorf("invalid env var %q: empty key", e)
		}
		env[key] = value
	}
	return env, nil
}

// promptSecretValue is swapped in tests; interactive hidden input otherwise.
var promptSecretValue = promptHidden

// collectDeploySecrets turns --secret entries into a key→value map. Entries
// with '=' carry the value inline (with a shell-history warning); bare keys
// prompt for the value with hidden input. A key also passed via --env fails
// the deploy: the same name in both stores would shadow one of the values at
// envFrom merge time. The overlap check runs before any prompt so the user is
// not asked to type values into a deploy that is going to be rejected.
func collectDeploySecrets(entries []string, env map[string]string) (map[string]string, error) {
	secrets := make(map[string]string, len(entries))
	var bare []string
	inlineCount := 0
	for _, e := range entries {
		key, value, found := strings.Cut(e, "=")
		if key == "" {
			// The entry may carry a secret value after the '='; naming it in
			// the error would put the value into terminal output and CI logs.
			return nil, fmt.Errorf("invalid --secret entry: empty key before '='")
		}
		if found {
			secrets[key] = value
			inlineCount++
		} else {
			bare = append(bare, key)
		}
	}

	var overlap []string
	for _, k := range bare {
		if _, ok := env[k]; ok {
			overlap = append(overlap, k)
		}
	}
	for k := range secrets {
		if _, ok := env[k]; ok {
			overlap = append(overlap, k)
		}
	}
	if len(overlap) > 0 {
		sort.Strings(overlap)
		return nil, fmt.Errorf("passed as both --env and --secret: %s", strings.Join(overlap, ", "))
	}

	if inlineCount > 0 {
		fmt.Fprintf(os.Stderr, "  Warning: inline secret values are visible in shell history. Use '--secret KEY' without =VALUE for hidden input.\n")
	}

	for _, k := range bare {
		if _, exists := secrets[k]; exists {
			continue
		}
		value, err := promptSecretValue(fmt.Sprintf("  Enter value for %s: ", k))
		if err != nil {
			return nil, fmt.Errorf("reading value for %s: %w", k, err)
		}
		secrets[k] = value
	}

	return secrets, nil
}

// cleanupDeploySecrets best-effort deletes Secrets created by this invocation
// only after confirming the App is absent. Existing or unreadable App state
// preserves them. gitCredentialVersion fences deletion against a concurrent
// writer claiming the same digest-named credential.
func cleanupDeploySecrets(ctx context.Context, clientset kubernetes.Interface, d *deployer.Deployer, namespace, name, gitCredential, gitCredentialVersion string, secretsCreated, gitCredsCreated bool) {
	if !secretsCreated && !gitCredsCreated {
		return
	}
	// The App-absent gate is what makes deleting a credential safe here, and it
	// is a check across two objects: a concurrent deploy of the same app with
	// the same token and host could create the CR after this read and before
	// the delete lands. It needs both deploys to carry the identical pair
	// inside one window, the output names what was removed, and re-entering the
	// token repairs it. Without the gate there is no sweeper at all for a
	// credential written for an App that never came into existence, which is
	// the case this exists for.
	if _, err := d.Dynamic.Resource(deployer.AppGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{}); err == nil || !errors.IsNotFound(err) {
		if err != nil {
			// The conservative keep is right when the check itself failed,
			// but silence would leave a plaintext Secret nobody knows about.
			fmt.Printf("  ⚠  Could not confirm whether app %s exists (%v); its stored secrets were kept. Remove %s by hand if the deploy never went through\n", name, err, secretname.Secrets(secretname.KindApp, name))
		}
		return
	}
	var toDelete []string
	if secretsCreated {
		toDelete = append(toDelete, secretname.Secrets(secretname.KindApp, name))
	}
	if gitCredsCreated {
		// The exact object this run created. A credential is one object per
		// token-and-host pair now, so removing anything else would take one
		// another deploy is using.
		toDelete = append(toDelete, gitCredential)
	}
	for _, sec := range toDelete {
		opts := metav1.DeleteOptions{}
		if sec == gitCredential && gitCredentialVersion != "" {
			// A credential is one object per token-and-host pair, so another
			// deploy of the same token converges on this one and may have
			// claimed it since. The version says whether anything has touched
			// it. Checked here and sent as a precondition: the apiserver's is
			// the one that decides, and the read is what makes the intent
			// legible.
			if live, err := clientset.CoreV1().Secrets(namespace).Get(ctx, sec, metav1.GetOptions{}); err == nil &&
				live.ResourceVersion != gitCredentialVersion {
				fmt.Fprintf(os.Stderr, "  ⚠  %s changed since this deploy wrote it, so it was left alone: another deploy is using it.\n", sec)
				continue
			}
			opts.Preconditions = &metav1.Preconditions{ResourceVersion: &gitCredentialVersion}
		}
		switch err := clientset.CoreV1().Secrets(namespace).Delete(ctx, sec, opts); {
		case err == nil:
			fmt.Fprintf(os.Stderr, "  Removed Secret %s created by this failed deploy so no credentials are left behind.\n", sec)
		case errors.IsNotFound(err):
			// Already gone, which is the goal state.
		case errors.IsConflict(err):
			fmt.Fprintf(os.Stderr, "  %s changed since this deploy wrote it, so it was left alone: another deploy is using it.\n", sec)
		default:
			fmt.Fprintf(os.Stderr, "  ⚠  the deploy failed and the %s Secret it created could not be removed: %v. Delete it manually: kubectl delete secret %s -n %s\n", sec, err, sec, namespace)
		}
	}
}

// workloadNotFoundError reports a lookup that completed and matched nothing, as
// distinct from one that failed. Only the first may be defaulted away: an
// unavailable or forbidden API answers neither "it is here" nor "it is not".
type workloadNotFoundError struct {
	kind secretname.Kind
	name string
}

func (e *workloadNotFoundError) Error() string {
	return fmt.Sprintf("%s %q not found", e.kind, e.name)
}

// ambiguousWorkloadError reports a name that exists in more than one namespace,
// so no single namespace can be inferred from it.
type ambiguousWorkloadError struct {
	kind       secretname.Kind
	name       string
	namespaces []string
}

func (e *ambiguousWorkloadError) Error() string {
	return fmt.Sprintf("%s %q exists in %d namespaces (%s): name the one you mean with --project, plus --environment if the project has environments",
		e.kind, e.name, len(e.namespaces), strings.Join(e.namespaces, ", "))
}

// findWorkloadNamespace locates the namespace holding the named workload of the
// given kind.
//
// It asks for that kind's CRs rather than matching the app=<name> Deployment
// label, which Apps and Functions share. With an App and a Function both called
// api the label match returns whichever the apiserver lists first, so
// `kip function env set api` could act in the App's namespace — and now that
// each kind reads its own Secret, write one the Function never sees.
//
// A name matching in several namespaces is an error rather than a choice. One
// project's environments each get a namespace, so the same app name across
// blog-test and blog-prod is ordinary, and returning the first match makes
// `kip app env set blog DATABASE_URL=…` write to whichever the apiserver
// happened to list first and restart it.
func findWorkloadNamespace(ctx context.Context, clientset kubernetes.Interface, dyn dynamic.Interface, kind secretname.Kind, name string) (string, error) {
	if dyn != nil {
		list, err := dyn.Resource(workloadGVR(kind)).List(ctx, metav1.ListOptions{})
		if err != nil {
			// This list is the authoritative lookup, so its failure is the
			// answer. Reporting "not found" instead would turn an RBAC denial or
			// an apiserver outage into a command that quietly acts somewhere else.
			return "", fmt.Errorf("looking for %s %q: %w", kind, name, err)
		}
		var found []string
		for i := range list.Items {
			if list.Items[i].GetName() == name {
				found = append(found, list.Items[i].GetNamespace())
			}
		}
		if ns, err := onlyNamespace(kind, name, found); err != nil || ns != "" {
			return ns, err
		}
	}

	// `kip app promote` builds a Deployment with no App CR behind it, so an App
	// may have nothing to find above. Functions always have a CR, and excluding
	// their Deployments here is the point of the resource-type clause.
	if kind == secretname.KindApp {
		deployments, err := clientset.AppsV1().Deployments("").List(ctx, metav1.ListOptions{
			LabelSelector: fmt.Sprintf("app=%s,%s=%s,kipper.run/resource-type!=function", name, "app.kubernetes.io/managed-by", "kipper"),
		})
		if err != nil {
			return "", fmt.Errorf("finding %q: %w", name, err)
		}
		found := make([]string, 0, len(deployments.Items))
		for i := range deployments.Items {
			found = append(found, deployments.Items[i].Namespace)
		}
		if ns, err := onlyNamespace(kind, name, found); err != nil || ns != "" {
			return ns, err
		}
	}

	return "", &workloadNotFoundError{kind: kind, name: name}
}

// onlyNamespace reduces the namespaces a name matched to the single one a
// command can act in. It returns "" with no error when nothing matched, so the
// caller carries on to its next lookup, and an ambiguousWorkloadError when more
// than one did.
func onlyNamespace(kind secretname.Kind, name string, found []string) (string, error) {
	switch len(found) {
	case 0:
		return "", nil
	case 1:
		return found[0], nil
	default:
		sorted := append([]string(nil), found...)
		sort.Strings(sorted) // the same two namespaces must read the same way twice
		return "", &ambiguousWorkloadError{kind: kind, name: name, namespaces: sorted}
	}
}

// findFunctionNamespaceOrDefault falls back to the default namespace when no
// function of that name exists, which is what `kip function create` wants for
// one that is not there yet. An ambiguous name still fails: falling back would
// act on "default" while the function the user meant sits in one of the
// namespaces the error names. App commands have no equivalent, because they all
// address a workload that already exists.
func findFunctionNamespaceOrDefault(ctx context.Context, clientset kubernetes.Interface, dyn dynamic.Interface, name string) (string, error) {
	ns, err := findWorkloadNamespace(ctx, clientset, dyn, secretname.KindFunction, name)
	if err == nil {
		return ns, nil
	}
	// Default only on a lookup that answered "nothing of that name". An
	// ambiguous name, or a lookup that could not run at all, both mean the
	// namespace is unknown, and "default" holds none of the candidates.
	var notFound *workloadNotFoundError
	if stderrors.As(err, &notFound) {
		return "default", nil
	}
	return "", err
}

// storeGitCredential stores a token for one clone host and returns the Secret
// holding it, with whether this call created it.
//
// The name is a digest of the token and the host, so the object is immutable
// and a rotation writes a new one rather than replacing what the App is still
// cloning with. The App moves by naming it, which is one atomic update. The
// created flag is what decides whether a failed deploy may remove it again.
// owner is the App this credential is for when it already exists, and nil on a
// first deploy, where the reconciler takes ownership once the App is there.
func storeGitCredential(ctx context.Context, clientset kubernetes.Interface, namespace, appName, token, cloneURL string, owner *metav1.OwnerReference) (string, string, bool, error) {
	// An unparseable URL records nothing rather than a wrong host; the source
	// validation upstream is what rejects it.
	authority, _ := giturl.CanonicalAuthority(cloneURL)
	name := secretname.GitCredential(appName, secretname.GitCredentialDigest(token, authority))

	fresh := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "kipper",
				"kipper.run/app":               appName,
			},
		},
		Data: map[string][]byte{"token": []byte(token)},
	}
	if authority != "" {
		fresh.Annotations = map[string]string{labels.AnnoGitAuthority: authority}
	}
	// Bound at once when the App is already there, the same as the console
	// does. Leaving it for the reconciler is only for a first deploy, where
	// there is no App to bind to yet.
	if owner != nil {
		fresh.OwnerReferences = []metav1.OwnerReference{*owner}
	}

	made, err := clientset.CoreV1().Secrets(namespace).Create(ctx, fresh, metav1.CreateOptions{})
	if err == nil {
		return name, made.ResourceVersion, true, nil
	}
	if !errors.IsAlreadyExists(err) {
		return "", "", false, fmt.Errorf("creating git credentials secret: %w", err)
	}
	// AlreadyExists says the name is taken, not that the object holds the pair
	// the name stands for, so the claim checks what is there before the app is
	// pointed at it. It is the same decision the console makes, from the same
	// package, because a check only one writer makes protects only the apps
	// deployed through that one.
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		live, getErr := clientset.CoreV1().Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
		if getErr != nil {
			return getErr
		}
		// The CLI's own clock, because there is no server clock a CLI writer
		// can read. A clock far enough out either way loses the protection
		// rather than misusing it: too slow writes a claim already past, too
		// fast writes one the controller rejects as implausible, and the sweep
		// then judges by creation time as it did before claims existed.
		if claimErr := gitcred.Claim(live, appName, token, authority, owner, time.Now()); claimErr != nil {
			return claimErr
		}
		_, updErr := clientset.CoreV1().Secrets(namespace).Update(ctx, live, metav1.UpdateOptions{})
		return updErr
	}); err != nil {
		return "", "", false, fmt.Errorf("claiming git credentials secret: %w", err)
	}
	return name, "", false, nil
}

// liveAppOwner is the owner reference for an App that already exists, or nil
// when it does not. A credential written for a live App can be bound to it at
// once; one written before the App exists is bound by the reconciler.
//
// Only NotFound means there is no App. Any other failure is unknown rather than
// absent, and the two lead opposite ways: a missing App means the credential is
// written unowned for the reconciler to bind, while an unreadable one would
// send a redeploy down that same path and strip the ownership the reconciler
// had already set. The same distinction is made on the deploy's own pre-check
// further up this file.
func liveAppOwner(ctx context.Context, dyn dynamic.Interface, namespace, name string) (*metav1.OwnerReference, error) {
	live, err := dyn.Resource(deployer.AppGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	switch {
	case err == nil:
		ref := appowner.Reference(deployer.AppGVR.GroupVersion().String(), name, live.GetUID())
		return &ref, nil
	case errors.IsNotFound(err):
		return nil, nil
	default:
		return nil, fmt.Errorf("checking whether app %s exists: %w", name, err)
	}
}
