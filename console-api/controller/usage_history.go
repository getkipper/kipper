package controller

import (
	"context"
	"fmt"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/getkipper/kipper/console-api/handlers"
)

const (
	pressureWarnPct = 80
	pressureCritPct = 90
	// pressureClearPct keeps an alerted episode active while usage hovers
	// around the warning threshold.
	pressureClearPct = 75
	// nodePressureFor is how long a node must stay at or above the warning
	// threshold before it alerts, the same as the node-exporter mixin's
	// NodeMemoryHighUtilization alert.
	nodePressureFor = 15 * time.Minute
	// nodePressureReminder repeats an alert while an episode lasts, matching
	// Alertmanager's default repeat interval.
	nodePressureReminder = 4 * time.Hour
	// nodePressureGap lets the pending period tolerate gaps up to Prometheus's
	// default lookback duration.
	nodePressureGap = 5 * time.Minute
)

// nodePressure tracks one node's memory pressure episode from its first
// warning-level reading. The severity is the highest level successfully alerted
// in this episode, or empty before the first stored alert.
type nodePressure struct {
	uid       types.UID
	since     time.Time
	lastSeen  time.Time
	alertedAt time.Time
	severity  string
}

// checkNodePressure returns an alert for each node whose working set has
// stayed at or above the warning threshold of its allocatable memory for
// nodePressureFor. nodeWorkingSet maps node names to bytes from metrics-server,
// including k3s and system pods. The kubelet also uses the working set to
// calculate memory availability for eviction, relative to capacity.
//
// Each episode has an initial alert and at most one escalation from warning
// to critical. Reminders follow at most every nodePressureReminder while usage
// is at or above the warning threshold.
// Before the first stored alert, a reading below pressureWarnPct resets the
// episode. Afterward, it ends when usage falls below pressureClearPct. A gap
// longer than nodePressureGap restarts a pending period that was incomplete at
// the last reading. Episodes with an alert already due or stored survive gaps.
// A node missing from a non-empty node list, or replaced under the same
// name, loses its episode. At most handlers.MaxAlertsPerWrite alerts are
// returned, and the rest wait for the next tick. The returned function records
// the alerts as stored. Call it after a successful write so failed writes
// leave alerts eligible for retry.
// podMetrics supplies the top consumers across managed workloads, regardless
// of node.
func (rc *ResourceController) checkNodePressure(_ context.Context, now time.Time, nodeWorkingSet map[string]int64, podMetrics map[string][]podMetricsEntry, nodes []corev1.Node) ([]ResourceLogEntry, func()) {
	rc.mu.Lock()
	defer rc.mu.Unlock()

	listed := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		listed[n.Name] = true
		if state := rc.nodePressure[n.Name]; state != nil && state.uid != n.UID {
			delete(rc.nodePressure, n.Name)
		}
	}
	// Treat an empty list as a failed read to preserve episodes during API outages.
	if len(nodes) > 0 {
		for name := range rc.nodePressure {
			if !listed[name] {
				delete(rc.nodePressure, name)
			}
		}
	}

	var entries []ResourceLogEntry
	type mark struct{ node, severity string }
	var marks []mark
	for _, n := range nodes {
		mem, hasMem := n.Status.Allocatable[corev1.ResourceMemory]
		if !hasMem || mem.Value() <= 0 {
			continue
		}
		used, ok := nodeWorkingSet[n.Name]
		if !ok {
			continue
		}
		pct := float64(used) / float64(mem.Value()) * 100
		state := rc.nodePressure[n.Name]

		if pct < float64(pressureClearPct) {
			delete(rc.nodePressure, n.Name)
			continue
		}
		if pct < float64(pressureWarnPct) {
			// Before the first alert, a dip below the warning line means the
			// pressure was not continuous.
			if state != nil && state.severity == "" {
				delete(rc.nodePressure, n.Name)
			}
			continue
		}
		if state == nil {
			state = &nodePressure{uid: n.UID, since: now, lastSeen: now}
			rc.nodePressure[n.Name] = state
		}
		// Preserve due alerts across gaps so failed or deferred writes can be retried.
		waitDone := state.lastSeen.Sub(state.since) >= nodePressureFor
		if state.severity == "" && !waitDone && now.Sub(state.lastSeen) > nodePressureGap {
			state.since = now
		}
		state.lastSeen = now
		if now.Sub(state.since) < nodePressureFor {
			continue
		}

		severity := "warning"
		if pct >= float64(pressureCritPct) {
			severity = "critical"
		}
		first := state.severity == ""
		escalated := severity == "critical" && state.severity == "warning"
		reminder := now.Sub(state.alertedAt) >= nodePressureReminder
		if !first && !escalated && !reminder {
			continue
		}
		// Match the store's per-write cap so every committed mark has a stored alert.
		if len(entries) == handlers.MaxAlertsPerWrite {
			continue
		}

		entries = append(entries, nodePressureEntry(now, n.Name, pct, severity, podMetrics))
		marks = append(marks, mark{n.Name, severity})
	}
	return entries, func() {
		rc.mu.Lock()
		defer rc.mu.Unlock()
		for _, m := range marks {
			if s := rc.nodePressure[m.node]; s != nil {
				// Keep critical once reached, so a warning reminder does not
				// re-arm the escalation.
				s.alertedAt = now
				if s.severity != "critical" {
					s.severity = m.severity
				}
			}
		}
	}
}

func nodePressureEntry(now time.Time, node string, pct float64, severity string, podMetrics map[string][]podMetricsEntry) ResourceLogEntry {
	return ResourceLogEntry{
		Time:      now.UTC().Format(time.RFC3339),
		App:       "cluster",
		Namespace: handlers.NodeAlertNamespace,
		Action:    "node memory pressure",
		From:      fmt.Sprintf("%.0f%%", pct),
		To:        fmt.Sprintf("%.0f%%", pct),
		Reason:    fmt.Sprintf("node memory at %.0f%% on %s%s", pct, node, topConsumers(podMetrics)),
		Severity:  severity,
	}
}

// topConsumers returns a ". Top consumers across the cluster: ..." suffix
// naming up to three managed workloads using the most memory right now, on any
// node, or an empty string when there are none.
func topConsumers(podMetrics map[string][]podMetricsEntry) string {
	type workloadUsage struct {
		name      string
		namespace string
		memBytes  int64
	}

	var users []workloadUsage
	for key, pods := range podMetrics {
		parts := splitKey(key)
		if parts == nil {
			continue
		}
		var memSum int64
		for _, pe := range pods {
			memSum += pe.MemoryBytes
		}
		users = append(users, workloadUsage{name: parts[1], namespace: parts[0], memBytes: memSum})
	}
	if len(users) == 0 {
		return ""
	}

	sort.Slice(users, func(i, j int) bool { return users[i].memBytes > users[j].memBytes })

	limit := 3
	if len(users) < limit {
		limit = len(users)
	}
	out := ". Top consumers across the cluster: "
	for i := 0; i < limit; i++ {
		if i > 0 {
			out += ", "
		}
		u := users[i]
		out += fmt.Sprintf("%s/%s %dMi", u.namespace, u.name, u.memBytes/(1024*1024))
	}
	return out
}

func splitKey(key string) []string {
	idx := -1
	for i, c := range key {
		if c == '/' {
			idx = i
			break
		}
	}
	if idx < 0 || idx == len(key)-1 {
		return nil
	}
	return []string{key[:idx], key[idx+1:]}
}
