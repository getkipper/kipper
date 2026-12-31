package doctor

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/getkipper/kipper/controller/pkg/backuphealth"
)

const PartBackups Part = "backups"

const readOnlyStorage = "the backup storage is read-only, as it is on recovery installs, so this cluster saves no new backups there. Restores and drills work as usual"

// BackupState, BackupRun and BackupSchedule share Velero data types with the
// alert controller so both checks use the same schedule history.
type (
	BackupState    = backuphealth.State
	BackupRun      = backuphealth.Run
	BackupSchedule = backuphealth.Schedule
)

// CheckBackups checks each unpaused schedule's newest terminal backup by start
// time. Failed and FailedValidation backups fail the check, and PartiallyFailed
// backups warn. Recognized daily or faster schedules warn after two days without
// a run, and weekly schedules warn after two weeks. Schedules with no recorded
// run use their creation time for this grace period. Other cadences are checked
// only for backup failures. Manual backups are excluded.
//
// Read-only storage and schedules flagged by LacksShareManagerExclusion warn,
// including paused schedules. Missing backup data or an unavailable Velero
// backup resource skips the check. Otherwise, the result uses the highest
// severity. The storage warning comes first, followed by backup problems ordered
// by schedule name, then the selector warning with schedule names in order.
// With no detected problems, the result is Pass, even if no schedules are active
// or no backup has finished yet.
func CheckBackups(snap Snapshot, now time.Time) Result {
	const id, label = "backups", "Backups"
	if err, ok := snap.Missing[PartBackups]; ok {
		return notChecked(id, label, PartBackups, err)
	}
	state := snap.Backups
	if !state.Configured {
		return Result{ID: id, Label: label, Status: Skip, Message: "not checked (backups are not set up on this cluster)"}
	}

	status := Pass
	var problems []string
	active := 0
	var unscoped []string
	raise := func(s Status, problem string) {
		if s > status {
			status = s
		}
		problems = append(problems, problem)
	}
	schedules := append([]BackupSchedule(nil), state.Schedules...)
	sort.Slice(schedules, func(i, j int) bool { return schedules[i].Name < schedules[j].Name })
	for _, s := range schedules {
		if s.LacksShareManagerExclusion {
			unscoped = append(unscoped, s.Name)
		}
		if s.Paused {
			continue
		}
		active++
		for _, p := range state.Problems(s, now) {
			severity := Warn
			if p.Kind == backuphealth.RunFailed {
				severity = Fail
			}
			raise(severity, p.Message)
		}
	}
	if n := len(unscoped); n > 0 {
		raise(Warn, fmt.Sprintf("the Velero %s %s can back up longhorn-system without excluding Longhorn's share-manager pods. "+
			"Run 'kip upgrade' to rewrite the schedules kip installed, and add the label selector requirement longhorn.io/component NotIn (share-manager) to the template of any other schedule",
			plural(n, "schedule", "schedules"), joinNames(unscoped)))
	}
	if state.ReadOnly {
		note := readOnlyStorage
		if active == 0 {
			note = "no active backup schedules, and " + note
		}
		problems = append([]string{note}, problems...)
		status = max(status, Warn)
	}
	switch {
	case len(problems) > 0:
		return Result{ID: id, Label: label, Status: status, Message: strings.Join(problems, ". ")}
	case active == 0:
		return Result{ID: id, Label: label, Status: Pass, Message: "no active backup schedules"}
	}
	return Result{ID: id, Label: label, Status: Pass, Message: "no problems found in scheduled backups"}
}

// joinNames lists names as "a", "a and b" or "a, b and c".
func joinNames(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// fetchBackupsOverSSH reads Velero's backups, schedules and default storage
// location with kubectl.
func fetchBackupsOverSSH(r Runner) (BackupState, error) {
	out, err := r.Run("kubectl get crd backups.velero.io -o name --ignore-not-found " + requestTimeout)
	if err != nil {
		return BackupState{}, commandError(out, err)
	}
	if strings.TrimSpace(out) == "" {
		return BackupState{}, nil
	}
	var list struct {
		Items []map[string]any `json:"items"`
	}
	if err := runJSON(r, "kubectl get backups.velero.io,schedules.velero.io -n velero -o json "+requestTimeout, &list); err != nil {
		return BackupState{}, err
	}
	state := BackupState{Configured: true}
	for _, item := range list.Items {
		u := unstructured.Unstructured{Object: item}
		switch u.GetKind() {
		case "Backup":
			state.Runs = append(state.Runs, backuphealth.RunFrom(u))
		case "Schedule":
			state.Schedules = append(state.Schedules, backuphealth.ScheduleFrom(u))
		}
	}
	// A cluster without the storage location kind still has backups to judge.
	mode, err := r.Run("kubectl -n velero get backupstoragelocations.velero.io default --ignore-not-found -o jsonpath='{.spec.accessMode}' " + requestTimeout)
	switch {
	case err != nil && !strings.Contains(mode, "doesn't have a resource type"):
		return BackupState{}, commandError(mode, err)
	case err == nil:
		state.ReadOnly = withoutWarnings(mode) == "ReadOnly"
	}
	return state, nil
}
