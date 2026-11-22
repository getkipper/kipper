package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/getkipper/kipper/kip/internal/backuplocation"
)

func veleroBackup(name, phase string, labels map[string]any) *unstructured.Unstructured {
	meta := map[string]any{"name": name, "namespace": "velero", "uid": "uid-" + name, "resourceVersion": "7"}
	if labels != nil {
		meta["labels"] = labels
	}
	obj := map[string]any{"apiVersion": "velero.io/v1", "kind": "Backup", "metadata": meta}
	if phase != "" {
		obj["status"] = map[string]any{"phase": phase}
	}
	return &unstructured.Unstructured{Object: obj}
}

func veleroDeployment(replicas int64) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "velero", "namespace": "velero"},
		"spec":     map[string]any{"replicas": replicas},
	}}
}

func storageLocation(name, mode string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "velero.io/v1", "kind": "BackupStorageLocation",
		"metadata": map[string]any{"name": name, "namespace": "velero"},
		"spec":     map[string]any{"accessMode": mode},
	}}
}

// deleteTestClient includes a Velero Deployment with one desired replica.
func deleteTestClient(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return deleteTestClientWithout(append([]runtime.Object{veleroDeployment(1)}, objects...)...)
}

// deleteTestClientWithout uses only the supplied objects so tests can omit
// Velero's Deployment or set its replicas to zero.
func deleteTestClientWithout(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		backupGVR:              "BackupList",
		deleteBackupRequestGVR: "DeleteBackupRequestList",
		veleroDeploymentGVR:    "DeploymentList",
		backuplocation.GVR:     "BackupStorageLocationList",
	}, objects...)
	// Emulate API server name generation so the fake can store distinct requests.
	n := 0
	dyn.PrependReactor("create", "deletebackuprequests", func(action k8stesting.Action) (bool, runtime.Object, error) {
		obj := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
		if obj.GetName() == "" {
			n++
			obj.SetName(fmt.Sprintf("%s%d", obj.GetGenerateName(), n))
		}
		return false, nil, nil
	})
	return dyn
}

func approve(summary []string) error { return nil }

func deleteRequests(t *testing.T, dyn *dynamicfake.FakeDynamicClient) []unstructured.Unstructured {
	t.Helper()
	list, err := dyn.Resource(deleteBackupRequestGVR).Namespace("velero").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	return list.Items
}

func TestBackupDeleteAsksVeleroToDeleteAFinishedBackup(t *testing.T) {
	for _, phase := range []string{"Completed", "PartiallyFailed", "Failed", "FailedValidation"} {
		t.Run(phase, func(t *testing.T) {
			dyn := deleteTestClient(veleroBackup("nightly-1", phase, nil))
			var out bytes.Buffer
			require.NoError(t, deleteBackup(context.Background(), dyn, "nightly-1", false, approve, &out))

			reqs := deleteRequests(t, dyn)
			require.Len(t, reqs, 1)
			name, _, _ := unstructured.NestedString(reqs[0].Object, "spec", "backupName")
			assert.Equal(t, "nightly-1", name)
			assert.Equal(t, "nightly-1", reqs[0].GetLabels()["velero.io/backup-name"])
			assert.Equal(t, "uid-nightly-1", reqs[0].GetLabels()["velero.io/backup-uid"])

			_, err := dyn.Resource(backupGVR).Namespace("velero").Get(context.Background(), "nightly-1", metav1.GetOptions{})
			require.NoError(t, err, "Velero removes the Backup object after deleting its data")
			assert.Contains(t, out.String(), "Asked Velero to delete backup nightly-1")
			assert.Contains(t, out.String(), "run this command again", "a request Velero refuses leaves the backup in its phase")
		})
	}
}

func TestBackupDeleteRefusesABackupReplacedWhileAsking(t *testing.T) {
	dyn := deleteTestClient(veleroBackup("manual", "Completed", nil))
	replace := func([]string) error {
		backups := dyn.Resource(backupGVR).Namespace("velero")
		require.NoError(t, backups.Delete(context.Background(), "manual", metav1.DeleteOptions{}))
		other := veleroBackup("manual", "Completed", nil)
		other.SetUID("uid-other")
		_, err := backups.Create(context.Background(), other, metav1.CreateOptions{})
		require.NoError(t, err)
		return nil
	}
	err := deleteBackup(context.Background(), dyn, "manual", false, replace, &bytes.Buffer{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "replaced")
	assert.Empty(t, deleteRequests(t, dyn), "the confirmation was for the backup that is gone")
}

func TestBackupDeleteRefusesABackupDeletedWhileAsking(t *testing.T) {
	dyn := deleteTestClient(veleroBackup("manual", "Completed", nil))
	gone := func([]string) error {
		return dyn.Resource(backupGVR).Namespace("velero").Delete(context.Background(), "manual", metav1.DeleteOptions{})
	}
	err := deleteBackup(context.Background(), dyn, "manual", false, gone, &bytes.Buffer{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "was deleted")
	assert.Empty(t, deleteRequests(t, dyn))
}

func TestBackupDeleteRefusesAFinishedBackupWhileVeleroIsStopped(t *testing.T) {
	for name, velero := range map[string][]runtime.Object{"stopped": {veleroDeployment(0)}, "missing": nil} {
		t.Run(name, func(t *testing.T) {
			dyn := deleteTestClientWithout(append(velero, veleroBackup("nightly-1", "Completed", nil))...)
			asked := false
			err := deleteBackup(context.Background(), dyn, "nightly-1", false, func([]string) error { asked = true; return nil }, &bytes.Buffer{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "Velero is not running")
			assert.Contains(t, err.Error(), "kip backup storage set")
			assert.False(t, asked)
			assert.Empty(t, deleteRequests(t, dyn), "a request nobody processes would hold up the storage move")
		})
	}
}

func TestBackupDeleteRefusesWhenVeleroStopsWhileAsking(t *testing.T) {
	dyn := deleteTestClient(veleroBackup("nightly-1", "Completed", nil))
	stop := func([]string) error {
		_, err := dyn.Resource(veleroDeploymentGVR).Namespace("velero").Update(context.Background(), veleroDeployment(0), metav1.UpdateOptions{})
		return err
	}
	err := deleteBackup(context.Background(), dyn, "nightly-1", false, stop, &bytes.Buffer{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Velero is not running")
	assert.Empty(t, deleteRequests(t, dyn), "a request nobody processes would hold up the storage move")
}

func TestBackupDeleteRemovesAnUnstartedBackupWhileVeleroIsStopped(t *testing.T) {
	dyn := deleteTestClientWithout(veleroDeployment(0), veleroBackup("stuck", "New", nil))
	require.NoError(t, deleteBackup(context.Background(), dyn, "stuck", false, approve, &bytes.Buffer{}))
	_, err := dyn.Resource(backupGVR).Namespace("velero").Get(context.Background(), "stuck", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestBackupDeleteRefusesABackupOnReadOnlyStorage(t *testing.T) {
	offsite := veleroBackup("old-1", "Completed", nil)
	require.NoError(t, unstructured.SetNestedField(offsite.Object, "offsite", "spec", "storageLocation"))
	cases := map[string][]runtime.Object{
		"default location": {veleroBackup("old-1", "Completed", nil), storageLocation("default", "ReadOnly")},
		"named location":   {offsite, storageLocation("default", "ReadWrite"), storageLocation("offsite", "ReadOnly")},
	}
	for name, objects := range cases {
		t.Run(name, func(t *testing.T) {
			dyn := deleteTestClient(objects...)
			asked := false
			err := deleteBackup(context.Background(), dyn, "old-1", false, func([]string) error { asked = true; return nil }, &bytes.Buffer{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "read-only")
			assert.False(t, asked)
			assert.Empty(t, deleteRequests(t, dyn))
		})
	}
}

func TestBackupDeleteRemovesABackupVeleroNeverStarted(t *testing.T) {
	for _, phase := range []string{"", "New", "Queued"} {
		t.Run("phase "+phase, func(t *testing.T) {
			dyn := deleteTestClient(veleroBackup("stuck", phase, nil))
			var out bytes.Buffer
			require.NoError(t, deleteBackup(context.Background(), dyn, "stuck", false, approve, &out))

			_, err := dyn.Resource(backupGVR).Namespace("velero").Get(context.Background(), "stuck", metav1.GetOptions{})
			assert.True(t, apierrors.IsNotFound(err), "a backup with no data is removed directly")
			assert.Empty(t, deleteRequests(t, dyn))
		})
	}
}

func TestBackupDeleteOfAnUnstartedBackupIsConditionalOnItsVersion(t *testing.T) {
	dyn := deleteTestClient(veleroBackup("stuck", "New", nil))
	var got *metav1.Preconditions
	dyn.PrependReactor("delete", "backups", func(action k8stesting.Action) (bool, runtime.Object, error) {
		got = action.(k8stesting.DeleteAction).GetDeleteOptions().Preconditions
		return false, nil, nil
	})
	require.NoError(t, deleteBackup(context.Background(), dyn, "stuck", false, approve, &bytes.Buffer{}))
	require.NotNil(t, got, "Velero may start the backup between the read and the delete")
	require.NotNil(t, got.UID)
	require.NotNil(t, got.ResourceVersion)
	assert.Equal(t, "uid-stuck", string(*got.UID))
	assert.Equal(t, "7", *got.ResourceVersion)
}

func TestBackupDeleteRefusesABackupAboutToStart(t *testing.T) {
	dyn := deleteTestClient(veleroBackup("next", "ReadyToStart", nil))

	err := deleteBackup(context.Background(), dyn, "next", false, approve, &bytes.Buffer{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "about to start")
	assert.Empty(t, deleteRequests(t, dyn))
}

func TestBackupDeleteRefusesARunningBackup(t *testing.T) {
	for _, phase := range []string{"InProgress", "WaitingForPluginOperations", "Finalizing"} {
		t.Run(phase, func(t *testing.T) {
			dyn := deleteTestClient(veleroBackup("busy", phase, nil))
			err := deleteBackup(context.Background(), dyn, "busy", false, approve, &bytes.Buffer{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), phase)
			assert.Contains(t, err.Error(), "Wait until it completes or fails")
			assert.Empty(t, deleteRequests(t, dyn))
		})
	}
}

func deleteRequestFor(backup, phase string, errs ...any) *unstructured.Unstructured {
	status := map[string]any{"phase": phase}
	if len(errs) > 0 {
		status["errors"] = errs
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "velero.io/v1",
		"kind":       "DeleteBackupRequest",
		"metadata": map[string]any{
			"name": backup + "-old", "namespace": "velero",
			"labels": map[string]any{"velero.io/backup-name": backup},
		},
		"spec":   map[string]any{"backupName": backup},
		"status": status,
	}}
}

func TestBackupDeleteLeavesAnActiveDeletionAlone(t *testing.T) {
	for _, tc := range []struct{ backupPhase, requestPhase string }{
		{"Deleting", "InProgress"}, {"Deleting", "New"}, {"Completed", ""},
	} {
		t.Run(tc.backupPhase+"/"+tc.requestPhase, func(t *testing.T) {
			dyn := deleteTestClient(veleroBackup("going", tc.backupPhase, nil), deleteRequestFor("going", tc.requestPhase))
			var out bytes.Buffer
			asked := false
			require.NoError(t, deleteBackup(context.Background(), dyn, "going", false, func([]string) error { asked = true; return nil }, &out))
			assert.False(t, asked)
			assert.Len(t, deleteRequests(t, dyn), 1)
			assert.Contains(t, out.String(), "already deleting")
		})
	}
}

func TestBackupDeleteNamesWhenAnActiveDeletionStarted(t *testing.T) {
	req := deleteRequestFor("going", "InProgress")
	req.SetCreationTimestamp(metav1.NewTime(time.Date(2026, 11, 22, 9, 30, 0, 0, time.Local)))
	dyn := deleteTestClient(veleroBackup("going", "Deleting", nil), req)
	var out bytes.Buffer
	require.NoError(t, deleteBackup(context.Background(), dyn, "going", false, approve, &out))
	assert.Contains(t, out.String(), "since 2026-11-22 09:30")
	assert.Contains(t, out.String(), "--retry", "Velero does not resume a deletion it was running when it restarted")
	assert.Len(t, deleteRequests(t, dyn), 1)
}

func TestBackupDeleteRetryReplacesAnUnfinishedRequest(t *testing.T) {
	stale := deleteRequestFor("going", "InProgress")
	stale.SetUID("uid-stale")
	dyn := deleteTestClient(veleroBackup("going", "Deleting", nil), stale)
	var got *metav1.Preconditions
	dyn.PrependReactor("delete", "deletebackuprequests", func(action k8stesting.Action) (bool, runtime.Object, error) {
		got = action.(k8stesting.DeleteAction).GetDeleteOptions().Preconditions
		return false, nil, nil
	})
	asked := false
	require.NoError(t, deleteBackup(context.Background(), dyn, "going", true, func([]string) error { asked = true; return nil }, &bytes.Buffer{}))
	assert.True(t, asked, "a retry still asks first")
	reqs := deleteRequests(t, dyn)
	require.Len(t, reqs, 1, "an unfinished request Velero will never resume would hold up a backup storage move")
	assert.NotEqual(t, "going-old", reqs[0].GetName())
	require.NotNil(t, got)
	require.NotNil(t, got.UID)
	assert.Equal(t, "uid-stale", string(*got.UID))
}

func TestBackupDeleteRetriesADeletionThatStopped(t *testing.T) {
	cases := map[string][]runtime.Object{
		"failed request": {veleroBackup("stuck", "Deleting", nil), deleteRequestFor("stuck", "Processed", "error deleting backup from backup storage: timeout")},
		"no request":     {veleroBackup("stuck", "Deleting", nil)},
	}
	for name, objects := range cases {
		t.Run(name, func(t *testing.T) {
			dyn := deleteTestClient(objects...)
			var summary []string
			require.NoError(t, deleteBackup(context.Background(), dyn, "stuck", false, func(s []string) error { summary = s; return nil }, &bytes.Buffer{}))
			assert.Len(t, deleteRequests(t, dyn), len(objects), "one new request")
			if name == "failed request" {
				assert.Contains(t, strings.Join(summary, " "), "error deleting backup from backup storage: timeout")
			}
		})
	}
}

func TestBackupDeleteOfAnUnstartedBackupStopsWhenVeleroStartsIt(t *testing.T) {
	dyn := deleteTestClient(veleroBackup("stuck", "New", nil))
	dyn.PrependReactor("delete", "backups", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "velero.io", Resource: "backups"}, "stuck", errors.New("the object has been modified"))
	})
	err := deleteBackup(context.Background(), dyn, "stuck", false, approve, &bytes.Buffer{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Velero may have started it")
}

func TestBackupDeletePointsAIBackupsAtTheirOwnCommand(t *testing.T) {
	labels := map[string]any{"app.kubernetes.io/managed-by": "kipper", "app.kubernetes.io/part-of": "kipper-ai"}
	dyn := deleteTestClient(veleroBackup("chat-1-aiconfig", "Completed", labels))
	err := deleteBackup(context.Background(), dyn, "chat-1-aiconfig", false, approve, &bytes.Buffer{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "'kip ai backup delete --name chat-1'")
	assert.Empty(t, deleteRequests(t, dyn))
}

func TestBackupDeleteNamesAMissingBackup(t *testing.T) {
	err := deleteBackup(context.Background(), deleteTestClient(), "gone", false, approve, &bytes.Buffer{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `backup "gone" not found`)
	assert.Contains(t, err.Error(), "kip backup list")
}

func TestBackupDeleteChangesNothingWithoutConsent(t *testing.T) {
	dyn := deleteTestClient(veleroBackup("nightly-1", "Completed", nil), veleroBackup("stuck", "New", nil))
	var summary []string
	refuse := func(s []string) error { summary = s; return errors.New("canceled") }
	for _, name := range []string{"nightly-1", "stuck"} {
		require.EqualError(t, deleteBackup(context.Background(), dyn, name, false, refuse, &bytes.Buffer{}), "canceled")
		_, err := dyn.Resource(backupGVR).Namespace("velero").Get(context.Background(), name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.NotEmpty(t, summary)
		assert.Contains(t, summary[0], name)
	}
	assert.Empty(t, deleteRequests(t, dyn))
}
