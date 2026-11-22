package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/getkipper/kipper/controller/pkg/backupscope"
	"github.com/getkipper/kipper/kip/internal/backuplocation"
	"github.com/getkipper/kipper/kip/internal/velerolabel"
)

var (
	deleteBackupRequestGVR = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "deletebackuprequests"}
	veleroDeploymentGVR    = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
)

var backupDeleteCmd = &cobra.Command{
	Use:   "delete <backup-name>",
	Short: "Delete a backup and its data in the backup storage",
	Long: `Asks Velero to delete a backup, the same way velero backup delete does. Velero
removes the backup's data from the backup storage, the records of restores
made from it, and then the backup itself. kip backup list shows the backup as
Deleting until Velero has finished. A deletion that fails leaves the backup in
Deleting. If Velero refuses the request, the backup keeps its earlier phase.
Either way, running the command again shows Velero's error and retries the
deletion. If Velero restarted during a deletion, the request remains
unfinished because Velero does not resume it. Pass --retry to replace it with
a new deletion request.

kip refuses to submit a deletion request when Velero is stopped, for example
during a backup storage move or a repository key reset, or when the backup's
storage location is read-only, as it is on recovery installs.

A new or queued backup holds no data, so kip removes it directly.
A backup can be waiting to start while kip keeps Velero stopped for a backup
storage move or a repository key reset. If Velero is about to start the backup
or is already running it, wait until it completes or fails before deleting it.
For AI bundle backups, use kip ai backup delete.

Examples:
  kip backup delete nightly-20261122020000
  kip backup delete my-backup --yes`,
	Args: cobra.ExactArgs(1),
	RunE: runBackupDelete,
}

func init() {
	backupDeleteCmd.Flags().BoolP("yes", "y", false, "Delete without asking for confirmation.")
	backupDeleteCmd.Flags().Bool("retry", false, "Submit a new deletion request while an earlier one is unfinished, for example after Velero restarted.")
	backupCmd.AddCommand(backupDeleteCmd)
}

func runBackupDelete(cmd *cobra.Command, args []string) error {
	yes, _ := cmd.Flags().GetBool("yes")
	retry, _ := cmd.Flags().GetBool("retry")
	_, k8sClient, err := loadCurrentCluster()
	if err != nil {
		return err
	}
	ctx := context.Background()
	if !backupsConfiguredOn(ctx, k8sClient.Dynamic()) {
		return errBackupsNotConfigured
	}
	interactive := term.IsTerminal(int(os.Stdin.Fd()))
	return deleteBackup(ctx, k8sClient.Dynamic(), args[0], retry, func(summary []string) error {
		return confirmSummary(os.Stdin, os.Stdout, interactive, yes, summary, "Delete it?", "deleting a backup")
	}, os.Stdout)
}

// deleteBackup deletes the named Backup in namespace velero after confirm accepts
// the summary. Finished and Deleting backups get a DeleteBackupRequest so Velero
// can remove their data before deleting the Backup, including after a failed attempt.
// New, Queued and empty-phase backups hold no data and are deleted directly if
// their UID and resource version still match. ReadyToStart, running, AI bundle
// and missing backups return an error. An unfinished deletion request is reported
// without changes unless retry is set, which replaces unfinished requests.
// For finished and Deleting backups, a missing or zero-replica Velero Deployment
// or read-only storage location returns an error. The backup must still exist
// with the same UID after confirmation. Confirmation and API errors are returned
// to the caller.
func deleteBackup(ctx context.Context, dyn dynamic.Interface, name string, retry bool, confirm func(summary []string) error, out io.Writer) error {
	backups := dyn.Resource(backupGVR).Namespace("velero")
	backup, err := backups.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("backup %q not found in namespace velero. Run 'kip backup list' to see the backups", name)
	}
	if err != nil {
		return fmt.Errorf("reading backup %q: %w", name, err)
	}
	if labels := backup.GetLabels(); labels["app.kubernetes.io/managed-by"] == "kipper" && labels["app.kubernetes.io/part-of"] == "kipper-ai" {
		return fmt.Errorf("backup %q belongs to the AI bundle. Run 'kip ai backup delete --name %s', which deletes the bundle's paired backups together", name, strings.TrimSuffix(name, "-aiconfig"))
	}
	phase, _, _ := unstructured.NestedString(backup.Object, "status", "phase")
	switch {
	case phase == "" || phase == "New" || phase == "Queued":
		if err := confirm([]string{
			fmt.Sprintf("Backup %s has not started, so it holds no data.", name),
			"kip deletes the backup record.",
		}); err != nil {
			return err
		}
		uid, version := backup.GetUID(), backup.GetResourceVersion()
		err := backups.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &version}})
		if apierrors.IsConflict(err) {
			return fmt.Errorf("backup %q changed while kip was deleting it, so Velero may have started it. Run this command again", name)
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("deleting backup %q: %w", name, err)
		}
		_, _ = fmt.Fprintf(out, "\n  ✔  Deleted backup %s\n\n", name)
		return nil
	case phase == "ReadyToStart":
		return fmt.Errorf("velero is about to start backup %q. Wait until it completes or fails, then run this command again", name)
	case backupscope.Unfinished(phase):
		return fmt.Errorf("velero is still running backup %q (phase %s). Wait until it completes or fails, then run this command again", name, phase)
	}
	if err := refuseUnprocessedDeletion(ctx, dyn, backup); err != nil {
		return err
	}
	unfinished, failures, err := deletionRequests(ctx, dyn, name)
	if err != nil {
		return err
	}
	if len(unfinished) > 0 && !retry {
		_, _ = fmt.Fprintf(out, "\n  Velero is already deleting backup %s. Its deletion request has been unfinished since %s. Check its status with kip backup list.\n", name, unfinished[0].GetCreationTimestamp().Format("2006-01-02 15:04"))
		_, _ = fmt.Fprintf(out, "  If Velero restarted during this deletion, run this command again with --retry because Velero does not resume interrupted deletions.\n\n")
		return nil
	}
	summary := []string{
		fmt.Sprintf("Backup %s (%s) will be deleted.", name, phase),
		"Velero deletes its data in the backup storage, the records of restores made from it, and then the backup itself.",
	}
	if len(failures) > 0 {
		summary = append(summary, "An earlier deletion stopped with: "+strings.Join(failures, "; "))
	}
	if len(unfinished) > 0 {
		summary = append(summary, fmt.Sprintf("kip replaces the unfinished deletion request from %s.", unfinished[0].GetCreationTimestamp().Format("2006-01-02 15:04")))
	}
	if err := confirm(summary); err != nil {
		return err
	}
	current, err := backups.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("backup %q was deleted while kip asked for confirmation. Nothing was changed", name)
	}
	if err != nil {
		return fmt.Errorf("reading backup %q: %w", name, err)
	}
	if current.GetUID() != backup.GetUID() {
		return fmt.Errorf("backup %q was replaced by another backup with the same name while kip asked for confirmation, so kip deleted nothing. Run this command again to delete the new one", name)
	}
	// A storage move or key reset can stop Velero while the prompt is open.
	if err := refuseUnprocessedDeletion(ctx, dyn, current); err != nil {
		return err
	}
	for _, r := range unfinished {
		uid := r.GetUID()
		err := dyn.Resource(deleteBackupRequestGVR).Namespace("velero").Delete(ctx, r.GetName(), metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return fmt.Errorf("removing the unfinished deletion request %s: %w", r.GetName(), err)
		}
	}
	req := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "velero.io/v1",
		"kind":       "DeleteBackupRequest",
		"metadata": map[string]any{
			"generateName": name + "-",
			"namespace":    "velero",
			"labels": map[string]any{
				"velero.io/backup-name": velerolabel.ValidName(name),
				"velero.io/backup-uid":  string(backup.GetUID()),
			},
		},
		"spec": map[string]any{"backupName": name},
	}}
	if _, err := dyn.Resource(deleteBackupRequestGVR).Namespace("velero").Create(ctx, req, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("asking Velero to delete backup %q: %w", name, err)
	}
	_, _ = fmt.Fprintf(out, "\n  ✔  Asked Velero to delete backup %s. kip backup list shows it as Deleting while Velero removes it. If it keeps its earlier phase, Velero refused the request, so run this command again to see why.\n\n", name)
	return nil
}

// refuseUnprocessedDeletion returns an error if Velero's Deployment is missing
// or scaled to zero, or the backup's storage location is read-only. Deployment
// read errors are returned. Storage location read errors are left for Velero
// to report when it processes the request.
func refuseUnprocessedDeletion(ctx context.Context, dyn dynamic.Interface, backup *unstructured.Unstructured) error {
	name := backup.GetName()
	deploy, err := dyn.Resource(veleroDeploymentGVR).Namespace("velero").Get(ctx, "velero", metav1.GetOptions{})
	stopped := apierrors.IsNotFound(err)
	if err != nil && !stopped {
		return fmt.Errorf("reading the Velero Deployment: %w", err)
	}
	if !stopped {
		replicas, found, _ := unstructured.NestedInt64(deploy.Object, "spec", "replicas")
		stopped = found && replicas == 0
	}
	if stopped {
		return fmt.Errorf("backup %q cannot be deleted now because Velero is not running, so nothing would process the deletion request. kip stops Velero during a backup storage move and a repository key reset. Finish the move with 'kip backup storage set' or the reset with 'kip backup repository-key reset', then run this command again", name)
	}
	location, _, _ := unstructured.NestedString(backup.Object, "spec", "storageLocation")
	if location == "" {
		location = "default"
	}
	if bsl, err := dyn.Resource(backuplocation.GVR).Namespace("velero").Get(ctx, location, metav1.GetOptions{}); err == nil && backuplocation.IsReadOnly(bsl) {
		return fmt.Errorf("backup %q is in backup storage location %s, which is read-only, as it is on recovery installs. Velero deletes nothing from read-only storage", name, location)
	}
	return nil
}

// deletionRequests returns the unfinished requests for the backup and no
// recorded errors. If all requests are Processed, it returns nil and their
// recorded errors. Request status distinguishes unfinished attempts from failed
// attempts that can be retried, including requests refused before deletion starts.
// List failures return an error.
func deletionRequests(ctx context.Context, dyn dynamic.Interface, backup string) ([]*unstructured.Unstructured, []string, error) {
	list, err := dyn.Resource(deleteBackupRequestGVR).Namespace("velero").List(ctx, metav1.ListOptions{
		LabelSelector: "velero.io/backup-name=" + velerolabel.ValidName(backup),
	})
	if err != nil {
		return nil, nil, fmt.Errorf("reading Velero's deletion requests for backup %q: %w", backup, err)
	}
	var unfinished []*unstructured.Unstructured
	var failures []string
	for i := range list.Items {
		req := &list.Items[i]
		if spec, _, _ := unstructured.NestedString(req.Object, "spec", "backupName"); spec != backup {
			continue
		}
		phase, _, _ := unstructured.NestedString(req.Object, "status", "phase")
		if phase != "Processed" {
			unfinished = append(unfinished, req)
			continue
		}
		errs, _, _ := unstructured.NestedStringSlice(req.Object, "status", "errors")
		failures = append(failures, errs...)
	}
	if len(unfinished) > 0 {
		return unfinished, nil, nil
	}
	return nil, failures, nil
}
