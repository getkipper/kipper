package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/getkipper/kipper/console-api/handlers"
	"github.com/getkipper/kipper/controller/pkg/backuphealth"
)

var backupNow = time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)

const daily = "velero-daily-apps"

func dailyAt(lastBackup time.Time) backuphealth.Schedule {
	return backuphealth.Schedule{Name: daily, Cron: "0 3 * * *", Created: backupNow.AddDate(0, -1, 0), LastBackup: lastBackup}
}

func backupRun(schedule, name, phase string, ended time.Time) backuphealth.Run {
	return backuphealth.Run{Name: name, Schedule: schedule, Phase: phase, Started: ended.Add(-time.Minute), Ended: ended, Errors: 2}
}

func backupState(schedule backuphealth.Schedule, runs ...backuphealth.Run) backuphealth.State {
	return backuphealth.State{Configured: true, Schedules: []backuphealth.Schedule{schedule}, Runs: runs}
}

// storeAndCommit mirrors the controller tick by committing alert state only
// after storage succeeds.
func storeAndCommit(t *testing.T, rc *ResourceController, batches []alertBatch) []ResourceLogEntry {
	t.Helper()
	entries := entriesOf(batches)
	require.NoError(t, rc.createAlerts(context.Background(), entries))
	rc.commitBatches(batches)
	return entries
}

func backupPass(t *testing.T, rc *ResourceController, state backuphealth.State, now time.Time) []ResourceLogEntry {
	t.Helper()
	rc.readBackups = func(context.Context) (backuphealth.State, error) { return state, nil }
	rc.restoreAlerted(context.Background())
	return storeAndCommit(t, rc, rc.checkBackups(context.Background(), now))
}

func TestBackupAlertSeverityAndText(t *testing.T) {
	ran := backupNow.Add(-9 * time.Hour)
	never := dailyAt(time.Time{})
	for name, tc := range map[string]struct {
		state                    backuphealth.State
		action, severity, reason string
	}{
		"failed": {backupState(dailyAt(ran), backupRun(daily, "d-1", "Failed", ran)), "backup failed", "critical",
			"the last velero-daily-apps backup d-1 failed. Run kip backup describe d-1"},
		"failed validation": {backupState(dailyAt(ran), backupRun(daily, "d-1", "FailedValidation", ran)), "backup failed", "critical",
			"the last velero-daily-apps backup d-1 failed. Run kip backup describe d-1"},
		"partially failed": {backupState(dailyAt(ran), backupRun(daily, "d-1", "PartiallyFailed", ran)), "backup partially failed", "warning",
			"the last velero-daily-apps backup d-1 partially failed with 2 errors. Run kip backup describe d-1"},
		"overdue":   {backupState(dailyAt(backupNow.Add(-72 * time.Hour))), "backup overdue", "critical", "velero-daily-apps has not run since 2026-10-18 12:00 UTC"},
		"never ran": {backupState(never), "backup never ran", "critical", "velero-daily-apps has never run"},
		"overdue after a partial failure": {backupState(dailyAt(backupNow.Add(-72*time.Hour)), backupRun(daily, "d-1", "PartiallyFailed", backupNow.Add(-72*time.Hour))),
			"backup overdue", "critical", "the last velero-daily-apps backup d-1 partially failed with 2 errors. Run kip backup describe d-1. velero-daily-apps has not run since 2026-10-18 12:00 UTC"},
	} {
		t.Run(name, func(t *testing.T) {
			got := backupPass(t, NewResourceController(fake.NewClientset(), nil), tc.state, backupNow)
			require.Len(t, got, 1)
			assert.Equal(t, daily, got[0].App)
			assert.Equal(t, "velero", got[0].Namespace, "a namespace that no project can own, so only admins see it")
			assert.Equal(t, tc.action, got[0].Action)
			assert.Equal(t, tc.severity, got[0].Severity)
			assert.Equal(t, tc.reason, got[0].Reason)
		})
	}
}

func TestBackupAlertsStaySilent(t *testing.T) {
	ran := backupNow.Add(-9 * time.Hour)
	failed := backupRun(daily, "d-1", "Failed", ran)
	paused := dailyAt(ran)
	paused.Paused = true
	readOnly := backupState(dailyAt(ran), failed, backupRun("", "manual-1", "Failed", ran))
	readOnly.ReadOnly = true
	for name, state := range map[string]backuphealth.State{
		"no Velero":                         {},
		"read-only storage":                 readOnly,
		"paused schedule":                   backupState(paused, failed),
		"healthy":                           backupState(dailyAt(ran), backupRun(daily, "d-2", "Completed", ran)),
		"old manual failure":                backupState(dailyAt(ran), backupRun("", "manual-1", "Failed", backupNow.Add(-25*time.Hour))),
		"running manual backup":             backupState(dailyAt(ran), backupRun("", "manual-1", "InProgress", ran)),
		"failed backup of a gone schedule":  backupState(dailyAt(ran), backupRun("gone", "g-1", "Failed", ran)),
		"schedule that is not yet overdue":  backupState(dailyAt(backupNow.Add(-47 * time.Hour))),
		"new schedule without a run so far": {Configured: true, Schedules: []backuphealth.Schedule{{Name: daily, Cron: "0 3 * * *", Created: ran}}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Empty(t, backupPass(t, NewResourceController(fake.NewClientset(), nil), state, backupNow))
		})
	}
}

func TestBackupsAreReadEveryFewMinutesAndAFailedReadAlertsNobody(t *testing.T) {
	rc := NewResourceController(fake.NewClientset(), nil)
	reads := 0
	rc.readBackups = func(context.Context) (backuphealth.State, error) {
		reads++
		return backuphealth.State{}, errors.New("velero is not answering")
	}
	for minute := range 11 {
		assert.Empty(t, rc.checkBackups(context.Background(), backupNow.Add(time.Duration(minute)*time.Minute)))
	}
	assert.Equal(t, 3, reads)

	assert.Empty(t, NewResourceController(fake.NewClientset(), nil).checkBackups(context.Background(), backupNow), "no client for Velero")
}

func TestScheduleIsRemindedOnceADayAndAlertsForANewFailure(t *testing.T) {
	client := fake.NewClientset()
	rc := NewResourceController(client, nil)
	ran := backupNow.Add(-9 * time.Hour)
	first := backupState(dailyAt(ran), backupRun(daily, "d-1", "Failed", ran))
	require.Len(t, backupPass(t, rc, first, backupNow), 1)
	assert.Empty(t, backupPass(t, rc, first, backupNow.Add(time.Hour)))
	assert.Empty(t, backupPass(t, rc, first, backupNow.Add(23*time.Hour+50*time.Minute)))
	require.Len(t, backupPass(t, rc, first, backupNow.Add(24*time.Hour)), 1, "a reminder after a day")
	assert.Empty(t, backupPass(t, rc, first, backupNow.Add(25*time.Hour)))

	second := backupState(dailyAt(ran), first.Runs[0], backupRun(daily, "d-2", "Failed", backupNow.Add(26*time.Hour)))
	got := backupPass(t, rc, second, backupNow.Add(26*time.Hour))
	require.Len(t, got, 1, "another failed backup is news")
	assert.Contains(t, got[0].Reason, "d-2")
}

func TestScheduleThatGetsWorseAlertsAtOnce(t *testing.T) {
	rc := NewResourceController(fake.NewClientset(), nil)
	last := backupNow.Add(-47 * time.Hour)
	state := backupState(dailyAt(last), backupRun(daily, "d-1", "PartiallyFailed", last))
	require.Len(t, backupPass(t, rc, state, backupNow), 1)
	got := backupPass(t, rc, state, backupNow.Add(2*time.Hour))
	require.Len(t, got, 1)
	assert.Equal(t, "critical", got[0].Severity)
}

func TestBackupAlertsAreNotRepeatedAfterARestart(t *testing.T) {
	client := fake.NewClientset()
	ran := backupNow.Add(-9 * time.Hour)
	state := backupState(dailyAt(ran), backupRun(daily, "d-1", "Failed", ran), backupRun("", "manual-1", "Failed", backupNow.Add(-time.Hour)))
	require.Len(t, backupPass(t, NewResourceController(client, nil), state, backupNow), 2)

	rc := NewResourceController(client, nil)
	assert.Empty(t, backupPass(t, rc, state, backupNow.Add(10*time.Minute)))
	got := backupPass(t, rc, state, backupNow.Add(24*time.Hour))
	require.Len(t, got, 1, "the schedule's daily reminder survives the restart")
	assert.Equal(t, daily, got[0].App)
}

// fillStore evicts all earlier alerts with unrelated entries timestamped at the
// supplied time.
func fillStore(t *testing.T, client kubernetes.Interface, at time.Time) {
	t.Helper()
	for range 2 {
		alerts := make([]handlers.Alert, handlers.MaxAlertsPerWrite)
		for i := range alerts {
			alerts[i] = handlers.Alert{Time: at.UTC().Format(time.RFC3339), Namespace: "shop", App: "web", Action: "increased CPU", Severity: "info"}
		}
		require.NoError(t, handlers.AddAlerts(context.Background(), client, alerts))
	}
}

func TestBackupAlertsPushedOutOfTheStoreAreNotRepeatedAfterARestart(t *testing.T) {
	client := fake.NewClientset()
	ran := backupNow.Add(-9 * time.Hour)
	state := backupState(dailyAt(ran), backupRun(daily, "d-1", "Failed", ran), backupRun("", "manual-1", "Failed", ran))
	require.Len(t, backupPass(t, NewResourceController(client, nil), state, backupNow), 2)
	fillStore(t, client, backupNow.Add(time.Hour))

	rc := NewResourceController(client, nil)
	assert.Empty(t, backupPass(t, rc, state, backupNow.Add(2*time.Hour)))
	fresh := state
	fresh.Runs = append(fresh.Runs, backupRun("", "manual-2", "Failed", backupNow.Add(3*time.Hour)))
	got := backupPass(t, rc, fresh, backupNow.Add(3*time.Hour))
	require.Len(t, got, 1)
	assert.Equal(t, "manual-2", got[0].App)
}

func TestManualBackupAlertsOnce(t *testing.T) {
	rc := NewResourceController(fake.NewClientset(), nil)
	ran := backupNow.Add(-9 * time.Hour)
	state := backupState(dailyAt(ran), backupRun("", "manual-1", "Failed", ran), backupRun("", "manual-2", "PartiallyFailed", ran))
	got := backupPass(t, rc, state, backupNow)
	require.Len(t, got, 2)
	assert.Equal(t, ResourceLogEntry{Time: "2026-10-21T12:00:00Z", App: "manual-1", Namespace: "velero", Action: "backup failed", Severity: "critical",
		Reason: "manual backup manual-1 failed. Run kip backup describe manual-1"}, got[0])
	assert.Equal(t, "warning", got[1].Severity)
	for _, later := range []time.Duration{10 * time.Minute, 14 * time.Hour, 25 * time.Hour} {
		assert.Empty(t, backupPass(t, rc, state, backupNow.Add(later)), later)
	}
}

func TestScheduleResolvesOnceWhenItsNewestBackupCompletes(t *testing.T) {
	ran := backupNow.Add(-9 * time.Hour)
	broken := backupState(dailyAt(ran), backupRun(daily, "d-1", "Failed", ran))
	next := backupNow.Add(15 * time.Hour)
	running := backupState(dailyAt(next), broken.Runs[0], backupRun(daily, "d-2", "InProgress", next))
	fixed := backupState(dailyAt(next), broken.Runs[0], backupRun(daily, "d-2", "Completed", next.Add(time.Minute)))
	for _, restarted := range []bool{false, true} {
		client := fake.NewClientset()
		rc := NewResourceController(client, nil)
		require.Len(t, backupPass(t, rc, broken, backupNow), 1)
		if restarted {
			rc = NewResourceController(client, nil)
		}
		assert.Empty(t, backupPass(t, rc, running, next), "a running backup resolves nothing")
		got := backupPass(t, rc, fixed, next.Add(10*time.Minute))
		require.Len(t, got, 1, "restarted: %v", restarted)
		assert.Equal(t, ResourceLogEntry{Time: next.Add(10 * time.Minute).Format(time.RFC3339), App: daily, Namespace: "velero",
			Action: "backup problem resolved", Severity: "info", Reason: "the last velero-daily-apps backup d-2 completed"}, got[0])
		assert.Empty(t, backupPass(t, rc, fixed, next.Add(20*time.Minute)))
		assert.Empty(t, backupPass(t, NewResourceController(client, nil), fixed, next.Add(30*time.Minute)), "resolved is said once across restarts")
	}
}

func TestScheduleDoesNotResolveWithoutANewCompletedBackup(t *testing.T) {
	ran := backupNow.Add(-9 * time.Hour)
	good := backupRun(daily, "d-0", "Completed", ran.Add(-24*time.Hour))
	broken := backupState(dailyAt(ran), good, backupRun(daily, "d-1", "Failed", ran))
	healthy := backupState(dailyAt(ran), good)
	paused := broken
	paused.Schedules = []backuphealth.Schedule{dailyAt(ran)}
	paused.Schedules[0].Paused = true
	for name, after := range map[string]backuphealth.State{
		"the failed backup was deleted": healthy,
		"the schedule was paused":       paused,
		"the schedule was deleted":      {Configured: true},
	} {
		t.Run(name, func(t *testing.T) {
			rc := NewResourceController(fake.NewClientset(), nil)
			require.Len(t, backupPass(t, rc, broken, backupNow), 1)
			assert.Empty(t, backupPass(t, rc, after, backupNow.Add(time.Hour)))
		})
	}

	rc := NewResourceController(fake.NewClientset(), nil)
	assert.Empty(t, backupPass(t, rc, healthy, backupNow), "a problem nobody heard about is not resolved")
}

func TestAnUnstoredBackupAlertIsRaisedAgain(t *testing.T) {
	rc := NewResourceController(fake.NewClientset(), nil)
	ran := backupNow.Add(-9 * time.Hour)
	state := backupState(dailyAt(ran), backupRun(daily, "d-1", "Failed", ran), backupRun("", "manual-1", "Failed", ran))
	rc.readBackups = func(context.Context) (backuphealth.State, error) { return state, nil }
	require.Len(t, rc.checkBackups(context.Background(), backupNow), 2)
	assert.Len(t, rc.checkBackups(context.Background(), backupNow.Add(5*time.Minute)), 2)
}

func TestPausingAScheduleDoesNotRepeatItsAlert(t *testing.T) {
	rc := NewResourceController(fake.NewClientset(), nil)
	ran := backupNow.Add(-9 * time.Hour)
	state := backupState(dailyAt(ran), backupRun(daily, "d-1", "Failed", ran))
	require.Len(t, backupPass(t, rc, state, backupNow), 1)
	paused := backupState(dailyAt(ran), state.Runs...)
	paused.Schedules[0].Paused = true
	assert.Empty(t, backupPass(t, rc, paused, backupNow.Add(5*time.Minute)))
	assert.Empty(t, backupPass(t, rc, state, backupNow.Add(10*time.Minute)))

	paused.Runs = append(paused.Runs, backupRun(daily, "d-2", "Failed", backupNow.Add(12*time.Minute)))
	assert.Empty(t, backupPass(t, rc, paused, backupNow.Add(15*time.Minute)), "a paused schedule is neither broken nor repaired")
}

func TestAManualBackupNamedLikeAScheduleDoesNotResolveIt(t *testing.T) {
	client := fake.NewClientset()
	failed := backupRun("", daily, "Failed", backupNow.Add(-time.Hour))
	require.Len(t, backupPass(t, NewResourceController(client, nil), backupState(dailyAt(backupNow.Add(-9*time.Hour)), failed), backupNow), 1)
	next := backupNow.Add(15 * time.Hour)
	assert.Empty(t, backupPass(t, NewResourceController(client, nil),
		backupState(dailyAt(next), failed, backupRun(daily, "d-2", "Completed", next)), next.Add(time.Minute)))
}

// TestATickWithoutTheStoredAlertsLeavesTheirProblemsForTheNextOne guards
// against duplicate alerts when the initial read fails.
func TestATickWithoutTheStoredAlertsLeavesTheirProblemsForTheNextOne(t *testing.T) {
	now := time.Now()
	client := fake.NewClientset(&readyNode(corev1.ConditionFalse)[0], failedJobAt("old", now.Add(-time.Minute)))
	state := backupState(backuphealth.Schedule{Name: daily, Cron: "0 3 * * *", Created: now.AddDate(0, -1, 0), LastBackup: now},
		backupRun(daily, "d-1", "Failed", now.Add(-time.Minute)))
	start := func() *ResourceController {
		rc := NewResourceController(client, nil)
		rc.readBackups = func(context.Context) (backuphealth.State, error) { return state, nil }
		rc.fetchPodMetricsRaw = func(context.Context) ([]byte, error) { return []byte(`{"items":[]}`), nil }
		return rc
	}
	start().tick(context.Background())
	stored, err := handlers.StoredAlerts(context.Background(), client)
	require.NoError(t, err)
	require.Len(t, stored, 3, "the node, the job and the backup")

	reads := 0
	client.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		reads++
		return reads == 1, nil, errors.New("the API server is not answering")
	})
	rc := start()
	rc.tick(context.Background())
	rc.tick(context.Background())
	stored, err = handlers.StoredAlerts(context.Background(), client)
	require.NoError(t, err)
	assert.Len(t, stored, 3)
}

func TestAScheduleDoesNotHideAManualBackupOfTheSameName(t *testing.T) {
	client := fake.NewClientset()
	ran := backupNow.Add(-time.Hour)
	require.Len(t, backupPass(t, NewResourceController(client, nil), backupState(dailyAt(ran), backupRun(daily, "d-1", "Failed", ran)), backupNow), 1)
	got := backupPass(t, NewResourceController(client, nil),
		backupState(dailyAt(ran), backupRun(daily, "d-1", "Failed", ran), backupRun("", daily, "Failed", ran)), backupNow.Add(time.Minute))
	require.Len(t, got, 1)
	assert.Contains(t, got[0].Reason, "manual backup")
}

func TestDeletingTheNewestFailedBackupDoesNotRepeatTheOneBefore(t *testing.T) {
	for _, phase := range []string{"Failed", "PartiallyFailed"} {
		client := fake.NewClientset()
		rc := NewResourceController(client, nil)
		ran := backupNow.Add(-time.Hour)
		first := backupRun(daily, "d-1", "Failed", ran)
		require.Len(t, backupPass(t, rc, backupState(dailyAt(ran), first), backupNow), 1)
		later := backupNow.Add(time.Hour)
		require.Len(t, backupPass(t, rc, backupState(dailyAt(later), first, backupRun(daily, "d-2", phase, later)), later.Add(time.Minute)), 1)
		assert.Empty(t, backupPass(t, rc, backupState(dailyAt(later), first), later.Add(10*time.Minute)), phase)
		assert.Empty(t, backupPass(t, NewResourceController(client, nil), backupState(dailyAt(later), first), later.Add(20*time.Minute)), phase)
	}
}

func TestRecreatingAScheduleDoesNotRepeatItsAlert(t *testing.T) {
	rc := NewResourceController(fake.NewClientset(), nil)
	ran := backupNow.Add(-time.Hour)
	state := backupState(dailyAt(ran), backupRun(daily, "d-1", "Failed", ran))
	require.Len(t, backupPass(t, rc, state, backupNow), 1)
	assert.Empty(t, backupPass(t, rc, backuphealth.State{Configured: true, Runs: state.Runs}, backupNow.Add(5*time.Minute)))
	recreated := backupState(dailyAt(time.Time{}), state.Runs...)
	recreated.Schedules[0].Created = backupNow.Add(8 * time.Minute)
	assert.Empty(t, backupPass(t, rc, recreated, backupNow.Add(10*time.Minute)))
}

func TestAScheduleNamedManualIsRememberedAfterARestart(t *testing.T) {
	client := fake.NewClientset()
	state := backupState(dailyAt(backupNow.Add(-72 * time.Hour)))
	state.Schedules[0].Name = "manual"
	require.Len(t, backupPass(t, NewResourceController(client, nil), state, backupNow), 1)
	assert.Empty(t, backupPass(t, NewResourceController(client, nil), state, backupNow.Add(10*time.Minute)))
}
