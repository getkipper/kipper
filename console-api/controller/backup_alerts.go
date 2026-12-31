package controller

import (
	"context"
	"log"
	"strings"
	"time"

	"k8s.io/client-go/dynamic"

	"github.com/getkipper/kipper/controller/pkg/backuphealth"
)

const (
	backupFailedAction          = "backup failed"
	backupPartiallyFailedAction = "backup partially failed"
	backupOverdueAction         = "backup overdue"
	backupNeverRanAction        = "backup never ran"
	backupResolvedAction        = "backup problem resolved"

	// Limit expensive backup listings on clusters with many backups.
	backupCheckInterval = 5 * time.Minute
	backupReadTimeout   = 30 * time.Second
	backupReminder      = 24 * time.Hour
	manualBackupWindow  = 24 * time.Hour
	// The reason prefix distinguishes manual backups from schedules with
	// the same name when restoring alerts.
	manualBackupPrefix = "manual backup "
	veleroNamespace    = "velero"
)

// backupAlert tracks a schedule's last alert. An assumed alert predates the
// retained history, so recovery clears it silently.
type backupAlert struct {
	at      time.Time
	action  string
	reason  string
	assumed bool
}

// WatchBackups enables periodic Velero checks using dyn. Call it before Run to
// receive schedule failure, recovery and manual backup failure alerts.
func (rc *ResourceController) WatchBackups(dyn dynamic.Interface) {
	rc.readBackups = func(ctx context.Context) (backuphealth.State, error) {
		return backuphealth.Read(ctx, dyn)
	}
}

// checkBackups polls at most once per backupCheckInterval. It skips
// unconfigured clusters and read-only storage. Read errors are logged and
// retried at the next interval.
func (rc *ResourceController) checkBackups(ctx context.Context, now time.Time) []alertBatch {
	if rc.readBackups == nil || now.Sub(rc.backupsCheckedAt) < backupCheckInterval {
		return nil
	}
	rc.backupsCheckedAt = now
	readCtx, cancel := context.WithTimeout(ctx, backupReadTimeout)
	defer cancel()
	state, err := rc.readBackups(readCtx)
	if err != nil {
		log.Printf("resource controller: failed to read Velero backups: %v", err)
		return nil
	}
	if !state.Configured || state.ReadOnly {
		return nil
	}
	return append(rc.checkBackupSchedules(state, now), rc.checkManualBackups(ctx, state, now)...)
}

// checkBackupSchedules reports new failures, escalations and daily reminders. A
// successful backup clears an open alert once the recovery is stored.
func (rc *ResourceController) checkBackupSchedules(state backuphealth.State, now time.Time) []alertBatch {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	active := make(map[string]bool, len(state.Schedules))
	var batches []alertBatch
	for _, s := range state.Schedules {
		active[s.Name] = true
		if s.Paused {
			continue
		}
		last, alerted := rc.backupAlerted[s.Name]
		problems := state.Problems(s, now)
		if len(problems) == 0 {
			latest, ok := state.LatestFinished(s.Name)
			if !alerted || !ok || latest.EndedAt().Before(last.at.Truncate(time.Second)) {
				continue
			}
			if last.assumed {
				delete(rc.backupAlerted, s.Name)
				continue
			}
			batches = append(batches, alertBatch{
				entry: backupEntry(now, s.Name, backupResolvedAction, "info", "the last "+s.Name+" backup "+latest.Name+" completed"),
				apply: []func(){func() { delete(rc.backupAlerted, s.Name) }},
			})
			continue
		}

		next := scheduleAlert(problems, now)
		if !alerted && allBefore(problems, rc.evictedBefore) {
			last, alerted = next, true
			last.at, last.assumed = rc.evictedBefore, true
			rc.backupAlerted[s.Name] = last
		}
		if alerted && !last.outdatedBy(problems) && now.Sub(last.at) < backupReminder {
			continue
		}
		batches = append(batches, alertBatch{
			entry: backupEntry(now, s.Name, next.action, backupSeverity(next.action), next.reason),
			apply: []func(){func() { rc.backupAlerted[s.Name] = next }},
		})
	}
	// Keep recent alerts for a day after they were issued. Recreating a
	// schedule can expose the same failed backups again.
	for name, last := range rc.backupAlerted {
		if !active[name] && now.Sub(last.at) >= backupReminder {
			delete(rc.backupAlerted, name)
		}
	}
	return batches
}

// scheduleAlert combines all problems under the first critical action, or the
// partial failure warning if there is no critical problem.
func scheduleAlert(problems []backuphealth.Problem, now time.Time) backupAlert {
	alert := backupAlert{at: now}
	var texts []string
	for _, p := range problems {
		action := map[backuphealth.Kind]string{
			backuphealth.RunFailed:          backupFailedAction,
			backuphealth.RunPartiallyFailed: backupPartiallyFailedAction,
			backuphealth.NeverRan:           backupNeverRanAction,
			backuphealth.Overdue:            backupOverdueAction,
		}[p.Kind]
		if alert.action == "" || alert.action == backupPartiallyFailedAction {
			alert.action = action
		}
		texts = append(texts, p.Message)
	}
	alert.reason = strings.Join(texts, ". ")
	return alert
}

// outdatedBy reports a missed run after a warning or a new failed backup since
// the alert. Check both time and name because deleting a newer backup can make
// an old failure the latest result again.
func (a backupAlert) outdatedBy(problems []backuphealth.Problem) bool {
	for _, p := range problems {
		if p.Run == "" && backupSeverity(a.action) == "warning" {
			return true
		}
		if p.Run != "" && !p.Since.Before(a.at.Truncate(time.Second)) && !strings.Contains(a.reason, "backup "+p.Run+" ") {
			return true
		}
	}
	return false
}

func allBefore(problems []backuphealth.Problem, at time.Time) bool {
	for _, p := range problems {
		if !p.Since.Before(at) {
			return false
		}
	}
	return true
}

// checkManualBackups reports each failed or partially failed manual backup once
// within manualBackupWindow of its end time.
func (rc *ResourceController) checkManualBackups(ctx context.Context, state backuphealth.State, now time.Time) []alertBatch {
	rc.mu.Lock()
	recent := make(map[string]bool)
	var due []alertEpisode
	for _, run := range state.Runs {
		ended := run.EndedAt()
		if run.Schedule != "" || (!run.Failed() && !run.PartiallyFailed()) || now.Sub(ended) > manualBackupWindow {
			continue
		}
		recent[run.Name] = true
		if rc.manualBackupAlerted[run.Name].Equal(ended) || ended.Before(rc.evictedBefore) {
			continue
		}
		action := backupFailedAction
		if run.PartiallyFailed() {
			action = backupPartiallyFailedAction
		}
		due = append(due, alertEpisode{since: ended, batch: alertBatch{
			entry: backupEntry(now, run.Name, action, backupSeverity(action), "manual "+run.Outcome()),
			marks: []pendingMark{{dst: rc.manualBackupAlerted, key: run.Name, at: ended}},
		}})
	}
	for name := range rc.manualBackupAlerted {
		if !recent[name] {
			delete(rc.manualBackupAlerted, name)
		}
	}
	rc.mu.Unlock()
	return rc.unstoredEpisodes(ctx, due)
}

func backupSeverity(action string) string {
	if action == backupPartiallyFailedAction {
		return "warning"
	}
	return "critical"
}

// backupEntry uses Velero's namespace to restrict console visibility to cluster
// admins.
func backupEntry(now time.Time, name, action, severity, reason string) ResourceLogEntry {
	return ResourceLogEntry{Time: now.UTC().Format(time.RFC3339), App: name, Namespace: veleroNamespace, Action: action, Severity: severity, Reason: reason}
}
