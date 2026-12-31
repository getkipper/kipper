// Package backuphealth reads Velero backups and schedules and identifies failed
// and overdue scheduled backups.
package backuphealth

import (
	"context"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/getkipper/kipper/controller/pkg/backupscope"
)

// BackupGVR, ScheduleGVR and LocationGVR identify the Velero v1 resources used by [Read].
var (
	BackupGVR   = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "backups"}
	ScheduleGVR = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "schedules"}
	LocationGVR = schema.GroupVersionResource{Group: "velero.io", Version: "v1", Resource: "backupstoragelocations"}
)

// PhaseCompleted is the phase of a backup that ended without errors.
const PhaseCompleted = "Completed"

// State holds the cluster's Velero backups and schedules. Configured reports
// whether the Velero backup resource is available, and ReadOnly whether the
// default backup storage location has the ReadOnly access mode.
type State struct {
	Configured bool
	ReadOnly   bool
	Runs       []Run
	Schedules  []Schedule
}

// Run represents a Velero backup. Manual backups have no schedule. A zero end
// time means the completion timestamp was missing or invalid.
type Run struct {
	Name     string
	Schedule string
	Phase    string
	Started  time.Time
	Ended    time.Time
	Errors   int64
	Warnings int64
}

// Schedule represents a Velero schedule and its template's share-manager
// exclusion status. LastBackup is zero for a missing or invalid timestamp.
type Schedule struct {
	Name                       string
	Cron                       string
	Paused                     bool
	Created                    time.Time
	LastBackup                 time.Time
	LacksShareManagerExclusion bool
}

// Failed reports whether the backup ended in Failed or FailedValidation.
func (r Run) Failed() bool {
	return r.Phase == "Failed" || r.Phase == "FailedValidation"
}

// PartiallyFailed reports whether the backup ended with errors but was saved.
func (r Run) PartiallyFailed() bool {
	return r.Phase == "PartiallyFailed"
}

// Finished reports whether the backup completed, failed validation, failed or
// partially failed.
func (r Run) Finished() bool {
	return r.Phase == PhaseCompleted || r.PartiallyFailed() || r.Failed()
}

// EndedAt returns the completion time, or the start time when there is none.
func (r Run) EndedAt() time.Time {
	if r.Ended.IsZero() {
		return r.Started
	}
	return r.Ended
}

// Outcome describes a failed or partially failed backup and gives the command
// to inspect it. Call it only for these phases because it treats every other
// phase as a failure.
func (r Run) Outcome() string {
	if r.PartiallyFailed() {
		noun := "errors"
		if r.Errors == 1 {
			noun = "error"
		}
		return fmt.Sprintf("backup %s partially failed with %d %s. Run kip backup describe %s", r.Name, r.Errors, noun, r.Name)
	}
	return fmt.Sprintf("backup %s failed. Run kip backup describe %s", r.Name, r.Name)
}

// Kind identifies a schedule failure or a missed run.
type Kind int

const (
	RunPartiallyFailed Kind = iota
	RunFailed
	NeverRan
	Overdue
)

// Problem describes a schedule issue and when it began. Only failed and
// partially failed runs include a backup name.
type Problem struct {
	Kind    Kind
	Message string
	Run     string
	Since   time.Time
}

// Problems returns the failure of the latest finished backup by start time,
// followed by any missed run. A paused or healthy schedule returns nil. Daily
// or more frequent schedules have a two-day grace period and weekly schedules
// have two weeks. The grace period starts at the last recorded run or, if
// absent, at creation. Unrecognized schedules are checked only for failures.
func (s State) Problems(schedule Schedule, now time.Time) []Problem {
	if schedule.Paused {
		return nil
	}
	var problems []Problem
	if latest, ok := s.LatestFinished(schedule.Name); ok && latest.Phase != PhaseCompleted {
		kind := RunFailed
		if latest.PartiallyFailed() {
			kind = RunPartiallyFailed
		}
		problems = append(problems, Problem{Kind: kind, Run: latest.Name, Since: latest.EndedAt(),
			Message: fmt.Sprintf("the last %s %s", schedule.Name, latest.Outcome())})
	}
	grace := 2 * interval(schedule.Cron)
	switch {
	case grace == 0:
	case schedule.LastBackup.IsZero() && now.Sub(schedule.Created) > grace:
		problems = append(problems, Problem{Kind: NeverRan, Since: schedule.Created.Add(grace),
			Message: fmt.Sprintf("%s has never run", schedule.Name)})
	case !schedule.LastBackup.IsZero() && now.Sub(schedule.LastBackup) > grace:
		problems = append(problems, Problem{Kind: Overdue, Since: schedule.LastBackup.Add(grace),
			Message: fmt.Sprintf("%s has not run since %s", schedule.Name, schedule.LastBackup.UTC().Format("2006-01-02 15:04 UTC"))})
	}
	return problems
}

// LatestFinished returns the finished backup with the latest start time for
// schedule, keeping the first match on ties. An empty schedule selects manual
// backups. It returns false if none qualify.
func (s State) LatestFinished(schedule string) (Run, bool) {
	var latest Run
	found := false
	for _, r := range s.Runs {
		if r.Schedule != schedule || !r.Finished() {
			continue
		}
		if !found || r.Started.After(latest.Started) {
			latest, found = r, true
		}
	}
	return latest, found
}

// interval estimates the cadence of Kipper's schedules. It treats a restricted
// weekday field as weekly. Zero skips overdue checks for unsupported
// expressions such as monthly schedules.
func interval(cron string) time.Duration {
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

// Read lists backups and schedules and fetches the default storage location in
// the velero namespace. A missing backup resource returns an unconfigured state
// without an error. A missing schedule resource leaves the cluster configured
// with no schedules. A missing location leaves ReadOnly false. Other API errors
// return an empty state and the error.
func Read(ctx context.Context, dyn dynamic.Interface) (State, error) {
	backups, err := dyn.Resource(BackupGVR).Namespace("velero").List(ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) {
		return State{}, nil
	}
	if err != nil {
		return State{}, err
	}
	schedules, err := dyn.Resource(ScheduleGVR).Namespace("velero").List(ctx, metav1.ListOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return State{}, err
	}
	location, err := dyn.Resource(LocationGVR).Namespace("velero").Get(ctx, "default", metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return State{}, err
	}
	state := State{Configured: true, ReadOnly: err == nil && IsReadOnly(location)}
	for _, b := range backups.Items {
		state.Runs = append(state.Runs, RunFrom(b))
	}
	if schedules != nil {
		for _, s := range schedules.Items {
			state.Schedules = append(state.Schedules, ScheduleFrom(s))
		}
	}
	return state, nil
}

// IsReadOnly reports whether location has the ReadOnly access mode.
// The location must be non-nil. A missing or non-string access mode returns false.
func IsReadOnly(location *unstructured.Unstructured) bool {
	mode, _, _ := unstructured.NestedString(location.Object, "spec", "accessMode")
	return mode == "ReadOnly"
}

// Started returns the backup's start time in the local time zone. If the start
// timestamp is missing or invalid, it returns the object's creation time
// unchanged. Using the start time preserves the backup's age when syncing from
// a bucket gives the object a new creation time.
func Started(u unstructured.Unstructured) time.Time {
	if t, ok := statusTime(u, "startTimestamp"); ok {
		return t.Local()
	}
	return u.GetCreationTimestamp().Time
}

// RunFrom reads a Velero Backup with UTC timestamps. The start time falls back
// to creation time. Missing or invalid completion times and unsupported counts
// default to zero.
func RunFrom(u unstructured.Unstructured) Run {
	phase, _, _ := unstructured.NestedString(u.Object, "status", "phase")
	ended, _ := statusTime(u, "completionTimestamp")
	return Run{
		Name:     u.GetName(),
		Schedule: u.GetLabels()["velero.io/schedule-name"],
		Phase:    phase,
		Started:  Started(u).UTC(),
		Ended:    ended,
		Errors:   statusCount(u, "errors"),
		Warnings: statusCount(u, "warnings"),
	}
}

// ScheduleFrom reads a Velero Schedule with UTC timestamps and checks its
// template for the share-manager exclusion. Missing or non-string cron values
// default to an empty string. Missing or non-boolean pause flags default to
// false.
func ScheduleFrom(u unstructured.Unstructured) Schedule {
	cron, _, _ := unstructured.NestedString(u.Object, "spec", "schedule")
	paused, _, _ := unstructured.NestedBool(u.Object, "spec", "paused")
	template, _, _ := unstructured.NestedMap(u.Object, "spec", "template")
	lastBackup, _ := statusTime(u, "lastBackup")
	return Schedule{Name: u.GetName(), Cron: cron, Paused: paused, Created: u.GetCreationTimestamp().UTC(), LastBackup: lastBackup,
		LacksShareManagerExclusion: backupscope.LacksShareManagerExclusion(template)}
}

// statusTime returns a status timestamp in UTC, or false when it is missing or
// invalid.
func statusTime(u unstructured.Unstructured, field string) (time.Time, bool) {
	raw, _, _ := unstructured.NestedString(u.Object, "status", field)
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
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
