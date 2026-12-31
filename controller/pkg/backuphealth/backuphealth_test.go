package backuphealth

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

var now = time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)

func TestProblems(t *testing.T) {
	ran := now.Add(-9 * time.Hour)
	daily := Schedule{Name: "daily", Cron: "0 3 * * *", Created: now.AddDate(0, -1, 0), LastBackup: ran}
	run := func(name, phase string, started time.Time) Run {
		return Run{Name: name, Schedule: "daily", Phase: phase, Started: started, Ended: started.Add(time.Minute), Errors: 1}
	}
	late, never := daily, daily
	late.LastBackup, never.LastBackup = now.Add(-72*time.Hour), time.Time{}
	paused := never
	paused.Paused = true
	for name, tc := range map[string]struct {
		schedule Schedule
		runs     []Run
		want     []Problem
	}{
		"completed": {daily, []Run{run("b1", "Failed", ran.Add(-24*time.Hour)), run("b2", "Completed", ran)}, nil},
		"failed": {daily, []Run{run("b1", "Failed", ran)}, []Problem{{Kind: RunFailed, Run: "b1", Since: ran.Add(time.Minute),
			Message: "the last daily backup b1 failed. Run kip backup describe b1"}}},
		"partially failed": {daily, []Run{run("b1", "PartiallyFailed", ran)}, []Problem{{Kind: RunPartiallyFailed, Run: "b1", Since: ran.Add(time.Minute),
			Message: "the last daily backup b1 partially failed with 1 error. Run kip backup describe b1"}}},
		"overdue":   {late, nil, []Problem{{Kind: Overdue, Since: now.Add(-24 * time.Hour), Message: "daily has not run since 2026-10-18 12:00 UTC"}}},
		"never ran": {never, nil, []Problem{{Kind: NeverRan, Since: never.Created.Add(48 * time.Hour), Message: "daily has never run"}}},
		"paused":    {paused, []Run{run("b1", "Failed", ran)}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, State{Configured: true, Runs: tc.runs}.Problems(tc.schedule, now))
		})
	}
}

func TestRunFromReadsWhenTheBackupEnded(t *testing.T) {
	u := unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "manual-1"},
		"status":   map[string]any{"phase": "Failed", "startTimestamp": "2026-10-21T08:00:00Z", "completionTimestamp": "2026-10-21T08:05:00Z"},
	}}
	assert.Equal(t, time.Date(2026, 10, 21, 8, 5, 0, 0, time.UTC), RunFrom(u).EndedAt())

	unstructured.RemoveNestedField(u.Object, "status", "completionTimestamp")
	assert.Equal(t, time.Date(2026, 10, 21, 8, 0, 0, 0, time.UTC), RunFrom(u).EndedAt(), "a backup refused before it ran has no completion time")
}

func TestRead(t *testing.T) {
	backup := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "velero.io/v1", "kind": "Backup",
		"metadata": map[string]any{"name": "manual-1", "namespace": "velero", "creationTimestamp": "2026-10-21T08:00:00Z"},
		"status":   map[string]any{"phase": "Failed"},
	}}
	schedule := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "velero.io/v1", "kind": "Schedule",
		"metadata": map[string]any{"name": "velero-daily-apps", "namespace": "velero"},
		"spec":     map[string]any{"schedule": "0 3 * * *", "paused": true},
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{BackupGVR: "BackupList", ScheduleGVR: "ScheduleList"}, backup, schedule)

	state, err := Read(context.Background(), dyn)

	require.NoError(t, err)
	assert.True(t, state.Configured)
	require.Len(t, state.Runs, 1)
	assert.Equal(t, "Failed", state.Runs[0].Phase)
	assert.Equal(t, "", state.Runs[0].Schedule, "a manual backup belongs to no schedule")
	require.Len(t, state.Schedules, 1)
	assert.True(t, state.Schedules[0].Paused)
}

func TestStartedPrefersTheStartTimeOverASyncedCopysCreationTime(t *testing.T) {
	synced := unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "pre-move", "creationTimestamp": "2026-11-02T10:59:00Z"},
		"status":   map[string]any{"phase": "Completed", "startTimestamp": "2026-11-02T10:43:00Z"},
	}}
	pending := unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "queued", "creationTimestamp": "2026-11-02T11:00:00Z"},
	}}

	assert.Equal(t, time.Date(2026, 11, 2, 10, 43, 0, 0, time.UTC), Started(synced).UTC())
	assert.Equal(t, time.Date(2026, 11, 2, 10, 43, 0, 0, time.UTC), RunFrom(synced).Started)
	assert.Equal(t, time.Date(2026, 11, 2, 11, 0, 0, 0, time.UTC), Started(pending).UTC(), "a backup that has not started yet")
}

func TestReadWithoutVelero(t *testing.T) {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{BackupGVR: "BackupList", ScheduleGVR: "ScheduleList"})
	dyn.PrependReactor("list", "backups", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(BackupGVR.GroupResource(), "")
	})

	state, err := Read(context.Background(), dyn)

	require.NoError(t, err)
	assert.False(t, state.Configured)
}

func TestReadReadsTheStorageMode(t *testing.T) {
	location := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "velero.io/v1", "kind": "BackupStorageLocation",
		"metadata": map[string]any{"name": "default", "namespace": "velero"},
		"spec":     map[string]any{"accessMode": "ReadOnly"},
	}}
	schedule := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "velero.io/v1", "kind": "Schedule",
		"metadata": map[string]any{"name": "user-all", "namespace": "velero"},
		"spec":     map[string]any{"schedule": "0 4 * * *", "template": map[string]any{}},
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{BackupGVR: "BackupList", ScheduleGVR: "ScheduleList", LocationGVR: "BackupStorageLocationList"}, location, schedule)

	state, err := Read(context.Background(), dyn)

	require.NoError(t, err)
	assert.True(t, state.ReadOnly)
	require.Len(t, state.Schedules, 1)
	assert.True(t, state.Schedules[0].LacksShareManagerExclusion)
}

func TestReadWithoutAStorageLocation(t *testing.T) {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{BackupGVR: "BackupList", ScheduleGVR: "ScheduleList", LocationGVR: "BackupStorageLocationList"})

	state, err := Read(context.Background(), dyn)

	require.NoError(t, err)
	assert.True(t, state.Configured)
	assert.False(t, state.ReadOnly)
}
