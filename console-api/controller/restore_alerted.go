package controller

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/getkipper/kipper/console-api/handlers"
)

// forgetAlerted resets node, rollout and schedule tracking so the next leader
// starts from stored alerts.
func (rc *ResourceController) forgetAlerted() {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.alertedRestored = false
	rc.backupsCheckedAt = time.Time{}
	clear(rc.nodeReadyAlerted)
	clear(rc.rolloutAlerted)
	clear(rc.rolloutOpen)
	clear(rc.backupAlerted)
}

// restoreAlerted replays stored node, rollout and backup alerts once per
// leadership term. A failed read returns false so dependent checks wait until
// the next tick and avoid duplicate reports. Node and rollout reminders
// normally refresh open alerts within alertStateTTL, so older entries are
// ignored.
func (rc *ResourceController) restoreAlerted(ctx context.Context) bool {
	if rc.alertedRestored {
		return true
	}
	stored, err := handlers.StoredAlerts(ctx, rc.client)
	if err != nil {
		log.Printf("resource controller: reading stored alerts: %v", err)
		return false
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.alertedRestored = true
	cutoff := time.Now().Add(-alertStateTTL)
	for i, a := range stored {
		at, err := time.Parse(time.RFC3339, a.Time)
		if err != nil {
			continue
		}
		if i == 0 && handlers.StoreFull(stored) {
			rc.evictedBefore = at
		}
		switch a.Action {
		case nodeDownAction:
			if node, ok := quotedName(a.Reason, "node"); ok && at.After(cutoff) {
				rc.nodeReadyAlerted[node] = at
			}
		case nodeDownAction + resolvedSuffix:
			if node, ok := quotedName(a.Reason, "node"); ok {
				delete(rc.nodeReadyAlerted, node)
			}
		case rolloutStuckAction:
			if name, ok := quotedName(a.Reason, "deployment"); ok && at.After(cutoff) {
				rc.rolloutAlerted[a.Namespace+"/"+name] = at
				rc.rolloutOpen[a.Namespace+"/"+name] = at
			}
		case rolloutStuckAction + resolvedSuffix:
			if name, ok := quotedName(a.Reason, "deployment"); ok {
				delete(rc.rolloutAlerted, a.Namespace+"/"+name)
				delete(rc.rolloutOpen, a.Namespace+"/"+name)
			}
		case backupFailedAction, backupPartiallyFailedAction, backupOverdueAction, backupNeverRanAction:
			if !strings.HasPrefix(a.Reason, manualBackupPrefix) {
				rc.backupAlerted[a.App] = backupAlert{at: at, action: a.Action, reason: a.Reason}
			}
		case backupResolvedAction:
			delete(rc.backupAlerted, a.App)
		}
	}
	return true
}

// quotedName extracts a quoted resource name after a leading kind, as in node
// "worker-1".
func quotedName(reason, kind string) (string, bool) {
	var name string
	_, err := fmt.Sscanf(reason, kind+" %q", &name)
	return name, err == nil
}
