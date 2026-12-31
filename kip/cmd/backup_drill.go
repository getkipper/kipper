package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/getkipper/kipper/controller/pkg/backupscope"
	"github.com/getkipper/kipper/controller/pkg/consistentdump"
	kipperlabels "github.com/getkipper/kipper/controller/pkg/labels"
	"github.com/getkipper/kipper/kip/internal/installer"
	"github.com/getkipper/kipper/kip/internal/k8s"
	"github.com/getkipper/kipper/kip/internal/service"
	"github.com/getkipper/kipper/kip/internal/velerolabel"
)

const drillNamespace = backupscope.DrillNamespace

var podVolumeRestoreGVR = schema.GroupVersionResource{
	Group:    "velero.io",
	Version:  "v1",
	Resource: "podvolumerestores",
}

var backupDrillCmd = &cobra.Command{
	Use:   "drill <namespace>",
	Short: "Restore a namespace's services from the latest backup into an isolated namespace and count their rows",
	Long: `Restores the database and other service pods of one namespace, with their
volumes and credentials, from its latest completed backup into the namespace
kipper-restore-drill. The files of shared volumes and project shared storage
are restored through their holder pods. App pods, Ingresses and jobs are excluded to avoid running
applications against live services or claiming live hostnames. A NetworkPolicy
allows traffic between the restored pods and outgoing cluster DNS queries.
It requires a NetworkPolicy controller and allows the node traffic exempted by
Kubernetes. For Postgres and MySQL, the drill counts rows in user tables across
databases with count(*). If the backup includes a consistent dump, the
drill then tests the restore. For Postgres, it skips loading a database if the
estimated space needed exceeds the space available alongside the restored data.
For MySQL, it replaces the listed databases in the drill copy, so --keep
preserves the data from the dump.

kip deletes the drill namespace afterward unless you specify --keep, the
restore is still running, or kip cannot check its status. Before restoring,
kip estimates the Longhorn or local storage needed for the drill, counting
each volume once per estimated copy on this cluster. Afterward, it warns
about restored volumes with fewer copies than configured.
The nano profile blocks drills because small servers lack the memory for a
second copy of the services. To check one Postgres or MySQL service's backup, use
kip service restore-dump.`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		return reportInterrupt(runBackupDrill(cmd, args))
	},
}

func init() {
	backupDrillCmd.Flags().String("backup", "", "backup to restore (default: the latest completed backup that covers the namespace)")
	backupDrillCmd.Flags().Bool("allow-partial", false, "also accept a PartiallyFailed backup. Some data or resources may be missing")
	backupDrillCmd.Flags().Bool("keep", false, "keep the drill namespace for inspection. Delete it later with --clean")
	backupDrillCmd.Flags().Bool("clean", false, "delete the drill namespace left by --keep or an interrupted drill after waiting for running drill restores")
	backupCmd.AddCommand(backupDrillCmd)
}

// drillProfileAllowed rejects nano because a second copy of a namespace's
// services exceeds small servers' memory capacity. A missing PlatformConfig
// is allowed for compatibility with older clusters. Other read errors are returned.
func drillProfileAllowed(ctx context.Context, dyn dynamic.Interface) error {
	profile, err := clusterProfile(ctx, dyn)
	if err != nil {
		return err
	}
	if profile == installer.ProfileNano {
		return fmt.Errorf("a backup drill restores a second copy of the namespace's services and needs a profile larger than 'nano'. " +
			"To check one Postgres or MySQL service's backup, restore its database dump with 'kip service restore-dump'")
	}
	return nil
}

type tableCount struct {
	Table string
	Rows  int64
}

func runBackupDrill(cmd *cobra.Command, args []string) error {
	source := args[0]
	backupName, _ := cmd.Flags().GetString("backup")
	allowPartial, _ := cmd.Flags().GetBool("allow-partial")
	keep, _ := cmd.Flags().GetBool("keep")
	clean, _ := cmd.Flags().GetBool("clean")

	cluster, k8sClient, err := loadCurrentCluster()
	if err != nil {
		return err
	}
	// Cancel on Ctrl-C or SIGTERM so deferred cleanup can still run.
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	clientset := k8sClient.Clientset()
	dyn := k8sClient.Dynamic()
	if clean {
		return cleanDrill(ctx, clientset, dyn)
	}
	if !backupsConfiguredOn(ctx, dyn) {
		return errBackupsNotConfigured
	}
	if err := drillProfileAllowed(ctx, dyn); err != nil {
		return err
	}

	if err := refuseLeftoverDrill(ctx, clientset, source); err != nil {
		return err
	}
	backup, err := chooseDrillBackup(ctx, dyn, source, backupName, allowPartial)
	if err != nil {
		return err
	}
	fmt.Printf("\n  Drilling %s from backup %s (completed %s)\n", source, backup.GetName(), completionTime(backup))
	mgr := &service.Manager{Client: clientset, Dynamic: dyn}
	reportDrillDisk(ctx, mgr, source)

	namespace, err := createDrillNamespace(ctx, clientset)
	if err != nil {
		return err
	}
	var restoreName string
	if !keep {
		defer func() {
			if err := finishDrill(context.Background(), clientset, dyn, namespace, restoreName, source); err != nil {
				fmt.Printf("  ⚠  %v\n", err)
			}
		}()
	}
	pods, err := restoreIntoDrill(ctx, clientset, dyn, namespace, backup, source, "", &restoreName)
	if err != nil {
		return withInspectHint(err, backup, source, keep)
	}
	reportDegradedDrillVolumes(ctx, mgr)

	kubeconfig, err := k8s.RESTConfig(cluster)
	if err != nil {
		return err
	}
	execClient, err := kubernetes.NewForConfig(k8s.WithoutPodSecurityWarnings(kubeconfig))
	if err != nil {
		return fmt.Errorf("creating the Kubernetes client: %w", err)
	}
	failed := false
	for _, pod := range podsToReport(pods) {
		if err := reportServiceRows(ctx, execClient, kubeconfig, pod, earliestDump(backup)); err != nil {
			fmt.Printf("  ✘  %s: %v\n", pod.Name, err)
			failed = true
		}
	}

	fmt.Printf("\n  Drill of %s from backup %s, completed %s.\n", source, backup.GetName(), completionTime(backup))
	if keep {
		fmt.Printf("  The restored services stay in namespace %s. Remove it with kip backup drill %s%s --clean.\n\n", drillNamespace, source, clusterFlag())
	}
	if failed {
		return errors.New("the drill could not check every restored service")
	}
	return nil
}

// refuseLeftoverDrill returns an error when the drill namespace exists, because
// only one drill, dump restore or account import can use it at a time.
func refuseLeftoverDrill(ctx context.Context, clientset kubernetes.Interface, source string) error {
	if _, err := clientset.CoreV1().Namespaces().Get(ctx, drillNamespace, metav1.GetOptions{}); err == nil {
		return fmt.Errorf("namespace %s already exists from a drill, dump restore or account import. Once any running restore finishes, remove it with kip backup drill %s%s --clean", drillNamespace, source, clusterFlag())
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("checking for namespace %s: %w", drillNamespace, err)
	}
	return nil
}

// createDrillNamespace creates the drill namespace. Callers must register cleanup
// only after success to avoid deleting another invocation's namespace if they
// lose the creation race.
func createDrillNamespace(ctx context.Context, clientset kubernetes.Interface) (*corev1.Namespace, error) {
	created, err := clientset.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: drillNamespace}}, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("creating namespace %s: %w", drillNamespace, err)
	}
	return created, nil
}

// restoreIntoDrill isolates the drill namespace and restores services from the
// source namespace's backup into it. A non-empty service limits the restore to
// that service and lowers its restored pod's resource requests for scheduling.
// It sets *restoreName before creating the modifier or submitting the Restore,
// so cleanup can check the Restore even if the submission's outcome is unknown.
// It returns the pods once the restore and their PVC-backed volume restores
// have completed. An empty pod list is an error.
func restoreIntoDrill(ctx context.Context, clientset kubernetes.Interface, dyn dynamic.Interface, created *corev1.Namespace, backup *unstructured.Unstructured, source, service string, restoreName *string) ([]corev1.Pod, error) {
	if _, err := clientset.NetworkingV1().NetworkPolicies(drillNamespace).Create(ctx, drillNetworkPolicy(), metav1.CreateOptions{}); err != nil {
		return nil, fmt.Errorf("isolating namespace %s: %w", drillNamespace, err)
	}

	if restores, err := dyn.Resource(restoreGVR).Namespace("velero").List(ctx, metav1.ListOptions{}); err == nil {
		for _, name := range unfinishedRestores(restores.Items) {
			fmt.Printf("  ·  Restore %s is unfinished. Velero processes restore requests one at a time, so the drill may wait for it\n", name)
		}
	}

	name := "drill-" + source + "-" + time.Now().Format("20060102-150405")
	spec := drillRestoreSpec(backup.GetName(), source, service)
	*restoreName = name
	if service != "" {
		// The copy is used only to read dump files, so lower its scheduling
		// requests to help it fit alongside the source and target.
		if _, err := clientset.CoreV1().ConfigMaps("velero").Create(ctx, minimalRequestsModifier(name), metav1.CreateOptions{}); err != nil {
			return nil, fmt.Errorf("creating the resource modifier for restore %s: %w", name, err)
		}
		spec["resourceModifier"] = map[string]interface{}{"kind": "ConfigMap", "name": name}
	}
	restore := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "velero.io/v1",
		"kind":       "Restore",
		"metadata":   map[string]interface{}{"name": name, "namespace": "velero"},
		"spec":       spec,
	}}
	if _, err := dyn.Resource(restoreGVR).Namespace("velero").Create(ctx, restore, metav1.CreateOptions{}); err != nil {
		return nil, fmt.Errorf("creating restore: %w", err)
	}
	fmt.Printf("  ·  Restore %s started\n", name)
	unschedulable := unschedulableWatch(clientset, name)
	unplaced := unplacedWatch(clientset, claimCopiesReader(clientset, dyn), name)
	phase, err := waitForRestorePhase(ctx, dyn, name, 4*time.Hour, func() error {
		if err := unschedulable(ctx); err != nil {
			return err
		}
		return unplaced(ctx)
	})
	if err != nil {
		return nil, err
	}
	if phase != "Completed" {
		outcome := ""
		if r, err := dyn.Resource(restoreGVR).Namespace("velero").Get(ctx, name, metav1.GetOptions{}); err == nil {
			outcome = restoreOutcome(r)
		}
		return nil, &incompleteRestoreError{name: name, phase: phase, outcome: outcome}
	}

	pods, err := clientset.CoreV1().Pods(drillNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing restored pods: %w", err)
	}
	if err := requireOwnDrill(ctx, clientset, created); err != nil {
		return nil, err
	}
	if len(pods.Items) == 0 && service != "" {
		return nil, fmt.Errorf("backup %s contains no pod for service %s in namespace %s", backup.GetName(), service, source)
	}
	if len(pods.Items) == 0 {
		return nil, fmt.Errorf("backup %s contains no service pods from namespace %s to test", backup.GetName(), source)
	}
	if err := requireVolumesRestored(ctx, dyn, name, pods.Items); err != nil {
		return nil, err
	}
	if service == "" {
		if err := requireVolumesCovered(ctx, dyn, backup.GetName(), source, pods.Items); err != nil {
			return nil, err
		}
	}
	return pods.Items, nil
}

// incompleteRestoreError records a restore's final phase and outcome when
// Velero reports a phase other than Completed.
type incompleteRestoreError struct {
	name, phase, outcome string
}

func (e *incompleteRestoreError) Error() string {
	return fmt.Sprintf("restore %s ended with phase %s%s", e.name, e.phase, e.outcome)
}

// withInspectHint explains how to inspect an incomplete restore in the retained
// namespace or by rerunning the drill with --keep. Other errors pass through.
func withInspectHint(err error, backup *unstructured.Unstructured, source string, kept bool) error {
	var incomplete *incompleteRestoreError
	if !errors.As(err, &incomplete) {
		return err
	}
	if kept {
		return fmt.Errorf("%w. The restored content stays in namespace %s for inspection. Remove it with kip backup drill %s%s --clean", err, drillNamespace, source, clusterFlag())
	}
	consent := ""
	if phase, _, _ := unstructured.NestedString(backup.Object, "status", "phase"); phase == "PartiallyFailed" {
		consent = " --allow-partial"
	}
	return fmt.Errorf("%w. Run kip backup drill %s%s --backup %s%s --keep to inspect what was restored", err, source, clusterFlag(), backup.GetName(), consent)
}

// chooseDrillBackup selects a backup covering source. It accepts Completed
// backups and, with allowPartial, PartiallyFailed backups. With no name, it selects
// the latest eligible backup by completion time and warns if it skips a newer
// partial backup. It warns before returning a partial backup and returns an
// error if the requested backup is missing or ineligible.
func chooseDrillBackup(ctx context.Context, dyn dynamic.Interface, source, name string, allowPartial bool) (*unstructured.Unstructured, error) {
	backups := dyn.Resource(backupGVR).Namespace("velero")
	if name != "" {
		b, err := backups.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("reading backup %s: %w", name, err)
		}
		if err := checkRestorable(b, nil, allowPartial); err != nil {
			return nil, err
		}
		if !backupCovers(b, source) {
			return nil, fmt.Errorf("backup %s does not cover namespace %s", name, source)
		}
		warnAboutPartialBackup(b)
		return b, nil
	}
	list, err := backups.List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing backups: %w", err)
	}
	newest, newestErr := latestBackupFor(list.Items, true, source)
	best, err := latestBackupFor(list.Items, allowPartial, source)
	switch {
	case err != nil && newestErr == nil:
		return nil, fmt.Errorf("%w. The latest, %s, is PartiallyFailed. Pass --allow-partial to use it", err, newest.GetName())
	case err != nil:
		return nil, err
	case newest.GetName() != best.GetName():
		fmt.Printf("  ⚠  Backup %s (completed %s) is newer but PartiallyFailed, so kip uses %s. Pass --allow-partial to use the newer one\n", newest.GetName(), completionTime(newest), best.GetName())
	}
	warnAboutPartialBackup(best)
	return best, nil
}

func warnAboutPartialBackup(b *unstructured.Unstructured) {
	if phase, _, _ := unstructured.NestedString(b.Object, "status", "phase"); phase == "PartiallyFailed" {
		fmt.Printf("  ⚠  Backup %s is PartiallyFailed. kip checks the volumes and dumps that it restores, but other resources may be missing\n", b.GetName())
	}
}

// latestBackupFor returns the Completed backup with the latest completion
// timestamp whose namespace selection covers all requested namespaces, or an
// error if none does. With allowPartial, PartiallyFailed backups count too.
func latestBackupFor(backups []unstructured.Unstructured, allowPartial bool, namespaces ...string) (*unstructured.Unstructured, error) {
	var best *unstructured.Unstructured
	for i := range backups {
		b := &backups[i]
		if phase, _, _ := unstructured.NestedString(b.Object, "status", "phase"); phase != "Completed" && (!allowPartial || phase != "PartiallyFailed") {
			continue
		}
		if !backupCoversAll(b, namespaces...) {
			continue
		}
		if best == nil || completionTime(b) > completionTime(best) {
			best = b
		}
	}
	if best == nil {
		return nil, fmt.Errorf("no completed backup covers %s %s", plural(len(namespaces), "namespace", "namespaces"), strings.Join(namespaces, " and "))
	}
	return best, nil
}

func backupCovers(b *unstructured.Unstructured, namespace string) bool {
	included, _, _ := unstructured.NestedStringSlice(b.Object, "spec", "includedNamespaces")
	excluded, _, _ := unstructured.NestedStringSlice(b.Object, "spec", "excludedNamespaces")
	return backupscope.Covers(included, excluded, namespace)
}

func backupCoversAll(b *unstructured.Unstructured, namespaces ...string) bool {
	for _, ns := range namespaces {
		if !backupCovers(b, ns) {
			return false
		}
	}
	return true
}

func completionTime(b *unstructured.Unstructured) string {
	t, _, _ := unstructured.NestedString(b.Object, "status", "completionTimestamp")
	return t
}

// dumpClockSkew allows for different clocks on the nodes that run Velero and
// the database.
const dumpClockSkew = 10 * time.Minute

// earliestDump returns the earliest acceptable dump start time, or zero if
// the backup start time is missing or invalid. Completed backups allow for
// clock skew. A failed hook in a PartiallyFailed backup can leave an older
// dump on the volume, so even a small discrepancy matters.
func earliestDump(b *unstructured.Unstructured) time.Time {
	raw, _, _ := unstructured.NestedString(b.Object, "status", "startTimestamp")
	started, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}
	}
	if phase, _, _ := unstructured.NestedString(b.Object, "status", "phase"); phase == "Completed" {
		return started.Add(-dumpClockSkew)
	}
	return started
}

func labelExists(key string) map[string]interface{} {
	return map[string]interface{}{"matchExpressions": []interface{}{map[string]interface{}{"key": key, "operator": "Exists"}}}
}

// drillRestoreSpec selects service-labelled pods, Secrets and ConfigMaps from
// source for the drill namespace, and the holder pods of its shared volumes.
// A non-empty service limits the selection to that service. Velero adds the
// selected pods' PVCs and PVs as dependencies, limiting volumes to the
// selected services and shared volumes. Including PVs lets Velero clear each
// PVC's old binding so a fresh volume can receive the restored files.
func drillRestoreSpec(backupName, source, service string) map[string]interface{} {
	// TLS services also need certificate Secrets and pg_hba ConfigMaps
	// labelled with their service name under tls-for. Include these
	// alongside the pods and credentials selected by service-type.
	selectors := []interface{}{
		labelExists("kipper.run/service-type"),
		labelExists("kipper.run/tls-for"),
		map[string]interface{}{"matchLabels": map[string]interface{}{kipperlabels.ResourceType: kipperlabels.ResourceTypeVolumeHolder}},
	}
	if service != "" {
		ownPods := labelExists("kipper.run/service-type")
		ownPods["matchLabels"] = map[string]interface{}{"app": service}
		selectors = []interface{}{
			ownPods,
			map[string]interface{}{"matchLabels": map[string]interface{}{"kipper.run/tls-for": service}},
		}
	}
	spec := map[string]interface{}{
		"backupName":         backupName,
		"includedNamespaces": []interface{}{source},
		"namespaceMapping":   map[string]interface{}{source: drillNamespace},
		"includedResources":  []interface{}{"pods", "persistentvolumeclaims", "persistentvolumes", "secrets", "configmaps"},
		"orLabelSelectors":   selectors,
	}
	backupscope.Restore(spec, false)
	return spec
}

const drillModifierLabel = "kipper.run/drill-modifier"

// minimalRequestsModifier returns a Velero resource modifier ConfigMap with the given name.
// It replaces the requests of each restored pod's first container with 1m CPU
// and 1 MiB of memory, preserving the backed-up limits. The smallest positive
// CPU request is 1m, and Postgres needs more than 1 MiB of memory, so these
// requests fit within a working Postgres service's limits.
func minimalRequestsModifier(name string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "velero",
			Labels:    map[string]string{"app.kubernetes.io/managed-by": "kipper", drillModifierLabel: "true"},
		},
		Data: map[string]string{"rules.yaml": `version: v1
resourceModifierRules:
- conditions:
    groupResource: pods
  patches:
  - operation: add
    path: /spec/containers/0/resources/requests
    value: '{"cpu":"1m","memory":"1Mi"}'
`},
	}
}

// drillNetworkPolicy allows traffic between drill pods and outgoing DNS queries
// to kube-dns in kube-system on TCP and UDP port 53. Enforcement requires a
// NetworkPolicy controller and retains Kubernetes' node-traffic exemptions.
func drillNetworkPolicy() *networkingv1.NetworkPolicy {
	udp, tcp := corev1.ProtocolUDP, corev1.ProtocolTCP
	dns := intstr.FromInt32(53)
	sameNamespace := []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}}
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "isolate-drill", Namespace: drillNamespace},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{{From: sameNamespace}},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{To: sameNamespace},
				{
					To: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "kube-system"}},
						PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"k8s-app": "kube-dns"}},
					}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &dns}, {Protocol: &tcp, Port: &dns}},
				},
			},
		},
	}
}

// finishDrill removes the restore's modifier and requests namespace deletion
// once the restore has finished or is absent. A running restore could recreate
// the namespace, so a running or unknown status yields cleanup instructions.
// If the namespace is already gone or has a different UID, cleanup is skipped.
func finishDrill(ctx context.Context, clientset kubernetes.Interface, dyn dynamic.Interface, created *corev1.Namespace, restoreName, source string) error {
	err := requireOwnDrill(ctx, clientset, created)
	if errors.Is(err, errDrillReplaced) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w. Remove the drill with kip backup drill %s%s --clean", err, source, clusterFlag())
	}
	if restoreName != "" {
		r, err := dyn.Resource(restoreGVR).Namespace("velero").Get(ctx, restoreName, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return fmt.Errorf("could not determine whether restore %s has finished (%w). Once it has, remove the drill with kip backup drill %s%s --clean", restoreName, err, source, clusterFlag())
		case !restoreFinished(r):
			return fmt.Errorf("restore %s is still running. Once it finishes, remove the drill with kip backup drill %s%s --clean", restoreName, source, clusterFlag())
		}
		modifier, err := clientset.CoreV1().ConfigMaps("velero").Get(ctx, restoreName, metav1.GetOptions{})
		if err == nil && modifier.Labels[drillModifierLabel] != "" {
			err = deleteDrillModifier(ctx, clientset, modifier)
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("removing the resource modifier of restore %s: %w. Remove the drill with kip backup drill %s%s --clean", restoreName, err, source, clusterFlag())
		}
	}
	if err := deleteDrillNamespace(ctx, clientset, metav1.DeleteOptions{Preconditions: metav1.NewUIDPreconditions(string(created.UID))}); err != nil {
		return fmt.Errorf("%w. Remove the drill with kip backup drill %s%s --clean", err, source, clusterFlag())
	}
	return nil
}

var errDrillReplaced = fmt.Errorf("namespace %s was removed or replaced by another drill, dump restore or account import. Wait for any other operation to finish, then try again", drillNamespace)

// requireOwnDrill returns errDrillReplaced if the namespace is gone or its
// UID has changed. It wraps other lookup errors.
func requireOwnDrill(ctx context.Context, clientset kubernetes.Interface, created *corev1.Namespace) error {
	current, err := clientset.CoreV1().Namespaces().Get(ctx, drillNamespace, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || err == nil && current.UID != created.UID {
		return errDrillReplaced
	}
	if err != nil {
		return fmt.Errorf("checking namespace %s: %w", drillNamespace, err)
	}
	return nil
}

// cleanDrill waits up to an hour for each unfinished restore named with the
// drill- prefix, then deletes drill modifiers, requests namespace deletion and
// waits up to five minutes for removal. A restore wait error leaves the
// modifiers and namespace in place.
func cleanDrill(ctx context.Context, clientset kubernetes.Interface, dyn dynamic.Interface) error {
	list, err := dyn.Resource(restoreGVR).Namespace("velero").List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("listing restores: %w", err)
	}
	for i := range list.Items {
		r := &list.Items[i]
		if !strings.HasPrefix(r.GetName(), "drill-") || restoreFinished(r) {
			continue
		}
		fmt.Printf("  ·  Waiting for restore %s to finish before removing the drill\n", r.GetName())
		if _, err := waitForRestorePhase(ctx, dyn, r.GetName(), time.Hour, nil); err != nil {
			return err
		}
	}
	if err := deleteDrillModifiers(ctx, clientset); err != nil {
		return err
	}
	if err := deleteDrillNamespace(ctx, clientset, metav1.DeleteOptions{}); err != nil {
		return err
	}
	if err := waitForDrillNamespaceGone(ctx, clientset, 5*time.Minute); err != nil {
		return err
	}
	fmt.Printf("  ✔  Removed namespace %s\n", drillNamespace)
	return nil
}

// waitForDrillNamespaceGone waits for namespace removal so the next drill can
// recreate it. It polls every two seconds and returns an error on lookup failure,
// context cancellation or expiry of limit.
func waitForDrillNamespaceGone(ctx context.Context, clientset kubernetes.Interface, limit time.Duration) error {
	namespace := drillNamespace
	deadline := time.Now().Add(limit)
	for {
		_, err := clientset.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("checking namespace %s: %w", namespace, err)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("namespace %s is still being removed after %s", namespace, limit)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// unfinishedRestores returns names of restores that may delay a new restore,
// in input order. Missing or unknown phases count as unfinished.
func unfinishedRestores(restores []unstructured.Unstructured) []string {
	var names []string
	for i := range restores {
		if !restoreFinished(&restores[i]) {
			names = append(names, restores[i].GetName())
		}
	}
	return names
}

func restoreFinished(r *unstructured.Unstructured) bool {
	phase, _, _ := unstructured.NestedString(r.Object, "status", "phase")
	return restorePhaseFinal(phase)
}

func restorePhaseFinal(phase string) bool {
	switch phase {
	case "Completed", "PartiallyFailed", "Failed", "FailedValidation":
		return true
	}
	return false
}

// deleteDrillModifiers deletes ConfigMaps in velero carrying drillModifierLabel.
// Callers must ensure all drill restores have finished so their modifiers
// remain available until Velero has read them.
func deleteDrillModifiers(ctx context.Context, clientset kubernetes.Interface) error {
	list, err := clientset.CoreV1().ConfigMaps("velero").List(ctx, metav1.ListOptions{LabelSelector: drillModifierLabel})
	if err != nil {
		return fmt.Errorf("listing drill resource modifiers: %w", err)
	}
	for i := range list.Items {
		if err := deleteDrillModifier(ctx, clientset, &list.Items[i]); err != nil {
			return err
		}
	}
	return nil
}

func deleteDrillModifier(ctx context.Context, clientset kubernetes.Interface, cm *corev1.ConfigMap) error {
	opts := metav1.DeleteOptions{Preconditions: metav1.NewUIDPreconditions(string(cm.UID))}
	if err := clientset.CoreV1().ConfigMaps("velero").Delete(ctx, cm.Name, opts); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting ConfigMap velero/%s: %w", cm.Name, err)
	}
	return nil
}

// reportInterrupt replaces "context canceled" with "interrupted" in errors
// matching context.Canceled, including cancellation by Ctrl-C or SIGTERM.
// It preserves the rest of the message but discards the error chain.
// Other inputs, including nil, pass through unchanged.
func reportInterrupt(err error) error {
	if errors.Is(err, context.Canceled) {
		return errors.New(strings.ReplaceAll(err.Error(), context.Canceled.Error(), "interrupted"))
	}
	return err
}

// deleteDrillNamespace treats a missing namespace or a conflict with the UID
// precondition as success because the original namespace is already gone.
func deleteDrillNamespace(ctx context.Context, clientset kubernetes.Interface, opts metav1.DeleteOptions) error {
	err := clientset.CoreV1().Namespaces().Delete(ctx, drillNamespace, opts)
	replaced := opts.Preconditions != nil && apierrors.IsConflict(err)
	if err != nil && !apierrors.IsNotFound(err) && !replaced {
		return fmt.Errorf("deleting namespace %s: %w", drillNamespace, err)
	}
	return nil
}

// restoreOutcome formats a finished restore's positive error and warning counts
// and failure reason, for example " (2 errors, 1 warning: reason)". It returns ""
// when no positive counts or failure reason are available.
func restoreOutcome(r *unstructured.Unstructured) string {
	errs, _, _ := unstructured.NestedInt64(r.Object, "status", "errors")
	warnings, _, _ := unstructured.NestedInt64(r.Object, "status", "warnings")
	reason, _, _ := unstructured.NestedString(r.Object, "status", "failureReason")
	var parts []string
	if errs > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", errs, plural(int(errs), "error", "errors")))
	}
	if warnings > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", warnings, plural(int(warnings), "warning", "warnings")))
	}
	summary := strings.Join(parts, ", ")
	switch {
	case reason != "" && summary != "":
		summary += ": " + reason
	case reason != "":
		summary = reason
	}
	if summary == "" {
		return ""
	}
	return " (" + summary + ")"
}

func waitForRestorePhase(ctx context.Context, dyn dynamic.Interface, name string, limit time.Duration, check func() error) (string, error) {
	deadline := time.Now().Add(limit)
	for {
		r, err := dyn.Resource(restoreGVR).Namespace("velero").Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return "", fmt.Errorf("reading restore %s: %w", name, err)
		}
		switch phase, _, _ := unstructured.NestedString(r.Object, "status", "phase"); phase {
		case "Completed", "PartiallyFailed", "Failed", "FailedValidation":
			return phase, nil
		}
		if check != nil {
			if err := check(); err != nil {
				return "", err
			}
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("restore %s did not finish within %s", name, limit)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

var drillUnschedulableGrace = 2 * time.Minute

// unschedulableWatch returns a check that reports an error once a pod in the drill
// namespace has been unschedulable on every successful poll for at least
// drillUnschedulableGrace, since volume restoration needs the pod to be scheduled.
// It times observations by pod UID because the condition timestamp tracks status
// transitions and can predate the unschedulable reason.
func unschedulableWatch(clientset kubernetes.Interface, restore string) func(context.Context) error {
	since := map[types.UID]time.Time{}
	return func(ctx context.Context) error {
		pods, err := clientset.CoreV1().Pods(drillNamespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil //nolint:nilerr // Keep waiting for the restore and retry the pod check on the next poll.
		}
		now := time.Now()
		seen := map[types.UID]time.Time{}
		for _, pod := range pods.Items {
			for _, c := range pod.Status.Conditions {
				if c.Type != corev1.PodScheduled || c.Status != corev1.ConditionFalse || c.Reason != corev1.PodReasonUnschedulable {
					continue
				}
				first, ok := since[pod.UID]
				if !ok {
					first = now
				}
				seen[pod.UID] = first
				if now.Sub(first) >= drillUnschedulableGrace {
					return fmt.Errorf("the restored copy of %s in namespace %s has been unschedulable for %s (%s), so kip stopped waiting for restore %s. The restore is still running and blocks later restores. Resolve the scheduler error or end the restore with kip backup restore --cancel %s%s. Then remove the drill namespace with kip backup drill <namespace>%s --clean",
						pod.Name, drillNamespace, drillUnschedulableGrace, c.Message, restore, restore, clusterFlag(), clusterFlag())
				}
			}
		}
		since = seen
		return nil
	}
}

func claimCopiesReader(clientset kubernetes.Interface, dyn dynamic.Interface) func(context.Context, *corev1.PersistentVolumeClaim) (service.ClaimCopies, error) {
	return (&service.Manager{Client: clientset, Dynamic: dyn}).ClaimCopies
}

// unplacedWatch gives Longhorn time to place a volume so its pod can start.
// One placed copy is enough because drills accept degraded volumes.
//
// The check fails if a drill claim reports a scheduling failure with no placed
// copies for at least drillUnschedulableGrace. A placed copy, an empty reason,
// or a copy read error resets the timer for that claim UID. If listing claims
// fails, all timers carry over to the next poll.
func unplacedWatch(clientset kubernetes.Interface, copies func(context.Context, *corev1.PersistentVolumeClaim) (service.ClaimCopies, error), restore string) func(context.Context) error {
	since := map[types.UID]time.Time{}
	return func(ctx context.Context) error {
		claims, err := clientset.CoreV1().PersistentVolumeClaims(drillNamespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil //nolint:nilerr // Keep waiting for the restore and retry the volume check on the next poll.
		}
		now := time.Now()
		seen := map[types.UID]time.Time{}
		for i := range claims.Items {
			claim := &claims.Items[i]
			c, err := copies(ctx, claim)
			if err != nil || c.Placed > 0 || c.Unscheduled == "" {
				continue
			}
			first, ok := since[claim.UID]
			if !ok {
				first = now
			}
			seen[claim.UID] = first
			if now.Sub(first) >= drillUnschedulableGrace {
				return fmt.Errorf("for claim %s in namespace %s, Longhorn has been unable to place any copy of the restored volume for %s (%s), so kip stopped waiting for restore %s. The restore is still running and blocks later restores. Free up disk space or cancel the restore with kip backup restore --cancel %s%s. Then remove the drill namespace with kip backup drill <namespace>%s --clean",
					claim.Name, drillNamespace, drillUnschedulableGrace, c.Unscheduled, restore, restore, clusterFlag(), clusterFlag())
			}
		}
		since = seen
		return nil
	}
}

// requireVolumesRestored requires one completed PodVolumeRestore per claim.
// Velero backs up a shared claim through just one of the pods that mount it.
func requireVolumesRestored(ctx context.Context, dyn dynamic.Interface, restoreName string, pods []corev1.Pod) error {
	list, err := dyn.Resource(podVolumeRestoreGVR).Namespace("velero").List(ctx, metav1.ListOptions{
		LabelSelector: "velero.io/restore-name=" + velerolabel.ValidName(restoreName),
	})
	if err != nil {
		return fmt.Errorf("listing volume restores: %w", err)
	}
	done := map[string]bool{}
	for _, v := range list.Items {
		pod, _, _ := unstructured.NestedString(v.Object, "spec", "pod", "name")
		volume, _, _ := unstructured.NestedString(v.Object, "spec", "volume")
		if phase, _, _ := unstructured.NestedString(v.Object, "status", "phase"); phase == "Completed" {
			done[pod+"/"+volume] = true
		}
	}
	restored := map[string]bool{}
	for _, pod := range pods {
		for _, vol := range pod.Spec.Volumes {
			if vol.PersistentVolumeClaim != nil && done[pod.Name+"/"+vol.Name] {
				restored[vol.PersistentVolumeClaim.ClaimName] = true
			}
		}
	}
	var missing []string
	for _, pod := range pods {
		for _, vol := range pod.Spec.Volumes {
			if vol.PersistentVolumeClaim != nil && !restored[vol.PersistentVolumeClaim.ClaimName] {
				missing = append(missing, pod.Name+"/"+vol.Name)
			}
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("these volumes were not restored from the backup: %s", strings.Join(missing, ", "))
	}
	return nil
}

// requireVolumesCovered checks that the drill includes every source pod
// named in a PVC backup. If a holder was down, Velero may have backed up
// files through an app pod, which the drill skips.
func requireVolumesCovered(ctx context.Context, dyn dynamic.Interface, backupName, source string, pods []corev1.Pod) error {
	list, err := dyn.Resource(podVolumeBackupGVR).Namespace("velero").List(ctx, metav1.ListOptions{
		LabelSelector: "velero.io/backup-name=" + velerolabel.ValidName(backupName),
	})
	if err != nil {
		return fmt.Errorf("listing the backup's volumes: %w", err)
	}
	restored := map[string]bool{}
	for _, pod := range pods {
		restored[pod.Name] = true
	}
	var unchecked []string
	for _, v := range list.Items {
		namespace, _, _ := unstructured.NestedString(v.Object, "spec", "pod", "namespace")
		pod, _, _ := unstructured.NestedString(v.Object, "spec", "pod", "name")
		volume, _, _ := unstructured.NestedString(v.Object, "spec", "volume")
		if namespace == source && !restored[pod] && v.GetLabels()["velero.io/pvc-uid"] != "" {
			unchecked = append(unchecked, pod+"/"+volume)
		}
	}
	if len(unchecked) > 0 {
		sort.Strings(unchecked)
		return fmt.Errorf("the drill could not check the files in these volumes because it skipped the pods used for backup: %s. Drills skip app pods. Run kip volume list to verify that every shared volume has a running backup holder. Then create a new backup and run the drill on it", strings.Join(unchecked, ", "))
	}
	return nil
}

// drillHolderClaim returns the first PVC referenced by a pod labelled as a
// holder. It returns false when the label or a PVC reference is missing.
func drillHolderClaim(pod *corev1.Pod) (string, bool) {
	if pod.Labels[kipperlabels.ResourceType] != kipperlabels.ResourceTypeVolumeHolder {
		return "", false
	}
	for _, v := range pod.Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			return v.PersistentVolumeClaim.ClaimName, true
		}
	}
	return "", false
}

// podsToReport preserves pod order and keeps only the first holder for each
// claim because a backup can include both the old holder and its replacement.
func podsToReport(pods []corev1.Pod) []*corev1.Pod {
	seen := map[string]bool{}
	var kept []*corev1.Pod
	for i := range pods {
		if claim, ok := drillHolderClaim(&pods[i]); ok {
			if seen[claim] {
				continue
			}
			seen[claim] = true
		}
		kept = append(kept, &pods[i])
	}
	return kept
}

func reportServiceRows(ctx context.Context, clientset kubernetes.Interface, restConfig *rest.Config, pod *corev1.Pod, earliest time.Time) error {
	// requireVolumesRestored has already checked the holder's volume restore,
	// and a shared volume has no rows to count.
	if claim, ok := drillHolderClaim(pod); ok {
		fmt.Printf("  ✔  shared volume %s: files restored\n", claim)
		return nil
	}
	serviceType := pod.Labels["kipper.run/service-type"]
	if err := waitForPodRunning(ctx, clientset, pod.Name, 5*time.Minute); err != nil {
		return err
	}
	command, script, ok := rowCountCommand(serviceType)
	if !ok {
		fmt.Printf("  ✔  %s (%s): volume restored. Row checks are unavailable for this service type\n", pod.Name, serviceType)
		return nil
	}
	exec := drillPodExec(clientset, restConfig, pod, workloadContainerName(pod, pod.Labels["app"]))
	return checkServiceData(ctx, exec, serviceType, pod.Name, command, script, earliest)
}

// checkServiceData reports row counts from the volume copy before testing
// any dump. It pauses MySQL events before counting rows and leaves them
// paused to protect the counts and the test load. A dump must be complete
// and start at or after earliest. A missing dump allows a volume-only check.
func checkServiceData(ctx context.Context, exec podExecFunc, serviceType, podName string, command []string, script string, earliest time.Time) error {
	if serviceType == "mysql" {
		if _, err := runMySQLScript(ctx, exec, consistentdump.MySQLPauseEventsScript); err != nil {
			return fmt.Errorf("pausing scheduled events: %w", err)
		}
	}
	var stdout, stderr bytes.Buffer
	if err := exec(ctx, command, strings.NewReader(script), &stdout, &stderr); err != nil {
		return fmt.Errorf("counting rows: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	counts, err := parseRowCounts(stdout.String())
	if err != nil {
		return err
	}
	fmt.Printf("  ✔  %s (%s): %d tables\n", podName, serviceType, len(counts))
	for _, c := range counts {
		fmt.Printf("       %-50s %d\n", c.Table, c.Rows)
	}
	if consistentdump.Supported(serviceType) {
		manifest, err := readDumpManifest(ctx, exec)
		if err != nil && !errors.Is(err, errNoDump) {
			return err
		}
		if err == nil {
			if err := requireCompleteDump(manifest); err != nil {
				return err
			}
			if err := requireDumpFrom(manifest, earliest); err != nil {
				return err
			}
		}
	}
	switch serviceType {
	case "postgres":
		return checkConsistentDump(ctx, exec, podName)
	case "mysql":
		return checkMySQLDump(ctx, exec, podName)
	}
	return nil
}

func waitForPodRunning(ctx context.Context, clientset kubernetes.Interface, name string, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for {
		p, err := clientset.CoreV1().Pods(drillNamespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("reading pod %s: %w", name, err)
		}
		if podReady(p) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("pod %s did not become ready within %s", name, limit)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

func podReady(p *corev1.Pod) bool {
	if p.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, c := range p.Status.ContainerStatuses {
		if !c.Ready {
			return false
		}
	}
	return true
}

// rowCountCommand returns a command and stdin script that count user-table rows
// with count(*). Postgres emits "database.schema.table|rows" for connectable,
// non-template databases. MySQL emits "database.table|rows" outside system schemas.
// Direct counts remain useful after crash recovery resets Postgres statistics
// during startup of a restored file-system copy. SQL names are escaped as literals
// and identifiers, and enumeration errors fail the command. The MySQL password
// stays in the environment rather than the command line. Unsupported service types
// return nil, an empty script and false.
func rowCountCommand(serviceType string) ([]string, string, bool) {
	switch serviceType {
	case "postgres":
		return []string{"sh", "-c", `sql=$(mktemp) && cat > "$sql" && dbs=$(mktemp) || exit 1
psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -X -A -t -q -v ON_ERROR_STOP=1 -c "SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate ORDER BY 1" > "$dbs" || exit 1
while IFS= read -r db; do
  psql -U "$POSTGRES_USER" -d "$db" -X -A -t -q -v ON_ERROR_STOP=1 -f "$sql" || exit 1
done < "$dbs"`},
			`SELECT format('SELECT %L || ''|'' || count(*) FROM %I.%I', current_database() || '.' || schemaname || '.' || tablename, schemaname, tablename)
FROM pg_catalog.pg_tables WHERE schemaname NOT IN ('pg_catalog', 'information_schema')
ORDER BY 1 \gexec
`, true
	case "mysql":
		return []string{"sh", "-c", `export MYSQL_PWD="$MYSQL_ROOT_PASSWORD"; q=$(mktemp) || exit 1
mysql -uroot -N -B -r > "$q" || exit 1
mysql -uroot -N -B < "$q" || exit 1`},
			"SELECT CONCAT('SELECT CONCAT(', QUOTE(CONCAT(table_schema, '.', table_name)), ', ''|'', COUNT(*)) FROM `', " +
				"REPLACE(table_schema, '`', '``'), '`.`', REPLACE(table_name, '`', '``'), '`;') " +
				"FROM information_schema.tables WHERE table_type = 'BASE TABLE' " +
				"AND table_schema NOT IN ('mysql', 'sys', 'performance_schema', 'information_schema') ORDER BY table_schema, table_name;\n", true
	}
	return nil, "", false
}

// parseRowCounts reads "table|rows" lines. The count follows the last "|", so
// a table name may contain one.
func parseRowCounts(out string) ([]tableCount, error) {
	var counts []tableCount
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		sep := strings.LastIndex(line, "|")
		if sep < 0 {
			return nil, fmt.Errorf("unexpected row count output: %q", line)
		}
		table, rows := line[:sep], line[sep+1:]
		n, err := strconv.ParseInt(strings.TrimSpace(rows), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("unexpected row count output: %q", line)
		}
		counts = append(counts, tableCount{Table: table, Rows: n})
	}
	return counts, nil
}
