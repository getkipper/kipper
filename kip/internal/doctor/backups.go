package doctor

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/getkipper/kipper/controller/pkg/backupscope"
	"github.com/getkipper/kipper/kip/internal/backuplocation"
)

const PartBackups Part = "backups"

var (
	veleroBackupGVR   = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "backups"}
	veleroScheduleGVR = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "schedules"}
)

const readOnlyStorage = "the backup storage is read-only, as it is on recovery installs, so this cluster saves no new backups there. Restores and drills work as usual"

// BackupState holds the cluster's Velero backups and schedules. Configured
// reports whether the Velero backup resource is available, and ReadOnly
// whether the default backup storage location has the ReadOnly access mode.
type BackupState struct {
	Configured bool
	ReadOnly   bool
	Runs       []BackupRun
	Schedules  []BackupSchedule
}

// BackupRun is one Velero backup. Schedule is empty for a manual backup.
type BackupRun struct {
	Name     string
	Schedule string
	Phase    string
	Started  time.Time
	Errors   int64
	Warnings int64
}

// BackupSchedule is one Velero schedule. LastBackup is zero when its last run
// time is missing or invalid. LacksShareManagerExclusion is the result of
// backupscope.LacksShareManagerExclusion for the schedule's template.
type BackupSchedule struct {
	Name                       string
	Cron                       string
	Paused                     bool
	Created                    time.Time
	LastBackup                 time.Time
	LacksShareManagerExclusion bool
}

// finishedBackupPhases identifies terminal backup phases.
var finishedBackupPhases = map[string]bool{"Completed": true, "PartiallyFailed": true, "Failed": true, "FailedValidation": true}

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
		interval := scheduleInterval(s.Cron)
		grace := 2 * interval
		if latest, ok := latestFinishedRun(state.Runs, s.Name); ok {
			switch latest.Phase {
			case "Failed", "FailedValidation":
				raise(Fail, fmt.Sprintf("the last %s backup %s failed. Run kip backup describe %s", s.Name, latest.Name, latest.Name))
			case "PartiallyFailed":
				raise(Warn, fmt.Sprintf("the last %s backup %s partially failed with %s. Run kip backup describe %s",
					s.Name, latest.Name, fmt.Sprintf("%d %s", latest.Errors, plural(int(latest.Errors), "error", "errors")), latest.Name))
			}
		}
		switch {
		case interval == 0:
		case s.LastBackup.IsZero() && now.Sub(s.Created) > grace:
			raise(Warn, fmt.Sprintf("%s has never run", s.Name))
		case !s.LastBackup.IsZero() && now.Sub(s.LastBackup) > grace:
			raise(Warn, fmt.Sprintf("%s has not run since %s", s.Name, s.LastBackup.UTC().Format("2006-01-02 15:04 UTC")))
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

// latestFinishedRun selects the named schedule's terminal backup with the latest
// start time. It returns false when none exists.
func latestFinishedRun(runs []BackupRun, schedule string) (BackupRun, bool) {
	var latest BackupRun
	found := false
	for _, r := range runs {
		if r.Schedule != schedule || !finishedBackupPhases[r.Phase] {
			continue
		}
		if !found || r.Started.After(latest.Started) {
			latest, found = r, true
		}
	}
	return latest, found
}

// scheduleInterval returns a day for a daily or faster cron expression and a
// week for one that runs on chosen weekdays, which covers Kipper's own
// schedules. It returns zero for a schedule it cannot judge, such as a monthly
// one, which is then not checked for staleness.
func scheduleInterval(cron string) time.Duration {
	switch cron {
	case "@daily", "@midnight", "@hourly":
		return 24 * time.Hour
	case "@weekly":
		return 7 * 24 * time.Hour
	}
	f := strings.Fields(cron)
	switch {
	case len(f) != 5 || f[2] != "*" || f[3] != "*":
		return 0
	case f[4] != "*":
		return 7 * 24 * time.Hour
	}
	return 24 * time.Hour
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
			state.Runs = append(state.Runs, backupRunFrom(u))
		case "Schedule":
			state.Schedules = append(state.Schedules, backupScheduleFrom(u))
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

// ReadBackupsViaAPI reads backups, schedules and the default storage location
// from the velero namespace. A missing backup resource returns an unconfigured
// state and no error. A missing schedule resource leaves the schedules empty and
// the state configured, and a missing storage location leaves ReadOnly false.
// Other API errors return an empty state and the error.
func ReadBackupsViaAPI(ctx context.Context, dyn dynamic.Interface) (BackupState, error) {
	backups, err := dyn.Resource(veleroBackupGVR).Namespace("velero").List(ctx, metav1.ListOptions{})
	if isNotFound(err) {
		return BackupState{}, nil
	}
	if err != nil {
		return BackupState{}, err
	}
	schedules, err := dyn.Resource(veleroScheduleGVR).Namespace("velero").List(ctx, metav1.ListOptions{})
	if err != nil && !isNotFound(err) {
		return BackupState{}, err
	}
	location, err := dyn.Resource(backuplocation.GVR).Namespace("velero").Get(ctx, "default", metav1.GetOptions{})
	if err != nil && !isNotFound(err) {
		return BackupState{}, err
	}
	state := BackupState{Configured: true, ReadOnly: err == nil && backuplocation.IsReadOnly(location)}
	for _, b := range backups.Items {
		state.Runs = append(state.Runs, backupRunFrom(b))
	}
	if schedules != nil {
		for _, s := range schedules.Items {
			state.Schedules = append(state.Schedules, backupScheduleFrom(s))
		}
	}
	return state, nil
}

// BackupStarted returns the backup's start time in the local time zone. If the
// start timestamp is missing or invalid, it returns the object's creation time
// unchanged. Using the start time preserves the backup's age when syncing from
// a bucket gives the object a new creation time.
func BackupStarted(u unstructured.Unstructured) time.Time {
	if started, found, _ := unstructured.NestedString(u.Object, "status", "startTimestamp"); found {
		if t, err := time.Parse(time.RFC3339, started); err == nil {
			return t.Local()
		}
	}
	return u.GetCreationTimestamp().Time
}

func backupRunFrom(u unstructured.Unstructured) BackupRun {
	phase, _, _ := unstructured.NestedString(u.Object, "status", "phase")
	return BackupRun{
		Name:     u.GetName(),
		Schedule: u.GetLabels()["velero.io/schedule-name"],
		Phase:    phase,
		Started:  BackupStarted(u).UTC(),
		Errors:   statusCount(u, "errors"),
		Warnings: statusCount(u, "warnings"),
	}
}

// statusCount accepts float64 values from JSON map decoding and int64 values
// from the API client. Missing or unsupported values return zero.
func statusCount(u unstructured.Unstructured, field string) int64 {
	v, _, _ := unstructured.NestedFieldNoCopy(u.Object, "status", field)
	switch n := v.(type) {
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}

func backupScheduleFrom(u unstructured.Unstructured) BackupSchedule {
	cron, _, _ := unstructured.NestedString(u.Object, "spec", "schedule")
	paused, _, _ := unstructured.NestedBool(u.Object, "spec", "paused")
	template, _, _ := unstructured.NestedMap(u.Object, "spec", "template")
	s := BackupSchedule{Name: u.GetName(), Cron: cron, Paused: paused, Created: u.GetCreationTimestamp().UTC(),
		LacksShareManagerExclusion: backupscope.LacksShareManagerExclusion(template)}
	if last, ok, _ := unstructured.NestedString(u.Object, "status", "lastBackup"); ok {
		if t, err := time.Parse(time.RFC3339, last); err == nil {
			s.LastBackup = t.UTC()
		}
	}
	return s
}
