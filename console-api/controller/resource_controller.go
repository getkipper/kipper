package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/getkipper/kipper/controller/pkg/stranded"

	"github.com/getkipper/kipper/console-api/handlers"
	"github.com/getkipper/kipper/controller/pkg/backuphealth"
	"github.com/getkipper/kipper/controller/pkg/rollout"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
	"github.com/getkipper/kipper/console-api/internal/leader"
	"github.com/getkipper/kipper/console-api/internal/resourcebounds"
	quotapkg "github.com/getkipper/kipper/console-api/quota"
	"github.com/getkipper/kipper/controller/pkg/labels"
)

const (
	modeConfigMapName      = resourcebounds.ModeConfigMapName
	modeConfigMapNamespace = resourcebounds.ModeConfigMapNamespace
	resourceLogConfigMap   = "kipper-resource-log"
	maxLogEntries          = 50
	checkInterval          = 60 * time.Second

	modeAuto   = "auto"
	modeExpert = "expert"
)

// usageObservation tracks a single metrics observation for a workload.
type usageObservation struct {
	CPUMillis    int64
	MemoryBytes  int64
	OOMKilled    bool
	StuckPodName string
}

// workloadKey uniquely identifies a workload for history tracking.
type workloadKey struct {
	Namespace string
	Name      string
}

// pendingOOMMark records an OOM handled by evaluate. The caller commits it
// after saving the recommendation, so a failed save leaves the OOM eligible
// for retry.
type pendingOOMMark struct {
	key string
	at  time.Time
}

// ResourceLogEntry represents a single auto-mode resource change.
type ResourceLogEntry struct {
	Time      string `json:"time"`
	App       string `json:"app"`
	Namespace string `json:"namespace"`
	Action    string `json:"action"`
	From      string `json:"from"`
	To        string `json:"to"`
	Reason    string `json:"reason"`
	Severity  string `json:"severity,omitempty"`
	Quiet     bool   `json:"-"`
}

const (
	// defaultOOMCapBytes is the OOM cap floor and fallback when node capacity is unknown.
	defaultOOMCapBytes = int64(8 * 1024 * 1024 * 1024) // 8Gi
	// oomCapFraction sets the OOM cap from the largest node's allocatable memory, subject to the floor.
	oomCapFraction = 0.5
	// oomActionableWindow bounds how recent an OOM must be to act on. A
	// LastTerminationState lingers on a container until its pod is replaced, so
	// after a controller restart (which empties the in-memory handled-OOM map)
	// an old OOM would otherwise look new and re-double memory. Only a fresh
	// OOM within this window drives a memory bump.
	oomActionableWindow = 30 * time.Minute

	// Alert cooldowns keep a persistent failure from re-firing every tick.
	nodeAlertCooldown    = 30 * time.Minute
	rolloutAlertCooldown = 30 * time.Minute

	nodeDownAction     = "node NotReady"
	rolloutStuckAction = "rollout stuck"
	jobFailedAction    = "job failed"
	resolvedSuffix     = " resolved"

	// alertStateTTL limits the age of inactive cooldown entries and
	// restored node and rollout alerts. Active problems can refresh their
	// entries on the next tick.
	alertStateTTL = 24 * time.Hour
)

// ResourceController runs a background loop that automatically adjusts
// resource requests and limits for kipper-managed workloads.
type ResourceController struct {
	client   kubernetes.Interface
	crClient crclient.Client

	// evidenceOwed is the workloads whose logs earlier ticks could not afford to
	// read, oldest first. The queue is what drains a backlog evenly: paying
	// whichever workload the scan happens to reach first would pay the same one
	// every tick and leave the rest permanently unexamined.
	evidenceOwed []string

	// readPreviousLog fetches the log of the container that died, so a crash
	// loop can be told apart from a volume that went read-only underneath one.
	// It is a field so a test can supply a log without an API server.
	readPreviousLog func(ctx context.Context, namespace, pod, container string) string
	// fetchNodeMetricsRaw and fetchPodMetricsRaw list node and pod usage from
	// metrics-server. They are fields so a test can supply usage without an
	// API server.
	fetchNodeMetricsRaw func(ctx context.Context) ([]byte, error)
	fetchPodMetricsRaw  func(ctx context.Context) ([]byte, error)
	// listReplicas reads Longhorn's replicas, so the node alert can say where
	// a current copy of a stranded service's data is.
	listReplicas     func(ctx context.Context) ([]stranded.Replica, error)
	history          map[workloadKey][]usageObservation
	historySize      map[workloadKey]string          // Resource settings used for the samples in history.
	reportedChanges  map[workloadKey]map[string]bool // True once the alert for this proposal at this size is stored.
	skippedLogged    map[string]bool                 // namespace/name of ownerless workloads already logged
	stagedAcks       []func(context.Context)         // acknowledgments waiting for this tick's alerts to be stored
	hpaReplicas      map[string]int32                // namespace/name/uid → last seen replica count
	restarts         map[string]time.Time            // namespace/app → latest container restart within restartAlertHold
	changeTimestamps map[string][]time.Time          // namespace/name → recent resource or HPA change times
	proposedAt       map[string]time.Time            // Last change or repeated proposal for each namespace/name.
	imagePullAlerted map[string]time.Time            // namespace/pod/container → last ImagePullBackOff alert time
	crashLoopAlerted map[string]time.Time            // namespace/pod/container → last CrashLoopBackOff alert time
	// crashLoopEpisode tracks one unresolved crash loop per container, which is
	// what escalation is measured from. Separate from crashLoopAlerted, which
	// stays the hard floor of one alert per container per hour whatever else
	// happens: clearing that on recovery would let a container running twelve
	// minutes between crashes re-arm a first-tick alert and roughly double
	// today's traffic.
	crashLoopEpisode map[string]episode

	// stoppedApps holds namespace/app for each app the last pass found
	// stopped, and lastStop the stop stamp last seen on each Deployment.
	stoppedApps      map[string]bool
	lastStop         map[string]string
	oomHandledAt     map[string]time.Time // namespace/app/container → finish time of the last OOM acted on
	rolloutAlerted   map[string]time.Time // Progress resets the cooldown for each namespace/name pair.
	rolloutOpen      map[string]time.Time // Keep the alert time until completion so progress alone cannot trigger an all-clear.
	jobFailAlerted   map[string]time.Time
	nodeReadyAlerted map[string]time.Time    // node name → last NotReady alert time
	quotaBlockAlert  map[string]time.Time    // namespace/app → last quota-blocked-increase alert time
	updateFailAlert  map[string]time.Time    // namespace/app → last failed-workload-update alert time
	cpuPinned        map[string]pinnedWindow // namespace/app → CPU-saturation observation window
	atMaxAlerted     map[string]time.Time    // namespace/name/uid of an HPA → when its current at-maximum episode was alerted
	belowMaxAt       map[string]time.Time    // namespace/name/uid of an HPA → last time it ran below its maximum
	notReadyAlerted  map[string]string       // namespace/name/uid of an App → AutoscalingReady reason already alerted
	dumpFaultAlerted map[string]time.Time    // Maps Service namespace/name/UID to the reported DumpVolumeReady=False transition time.
	dumpFaultSeen    map[string]dumpFaultSighting

	// readBackups reads Velero's backups. Nil leaves backups unchecked.
	readBackups         func(ctx context.Context) (backuphealth.State, error)
	backupsCheckedAt    time.Time
	backupAlerted       map[string]backupAlert
	manualBackupAlerted map[string]time.Time

	// Restore alerts once per leadership term. When the store is full, use
	// its oldest timestamp as a cutoff and assume earlier job and backup
	// failures were already reported.
	alertedRestored bool
	evictedBefore   time.Time

	mu           sync.Mutex
	leader       leader.Worker
	oomCapBytes  int64
	nodePressure map[string]*nodePressure
}

// NewResourceController creates a controller that manages resources automatically.
func NewResourceController(client kubernetes.Interface, crClient crclient.Client) *ResourceController {
	rc := &ResourceController{
		hpaReplicas:      make(map[string]int32),
		changeTimestamps: make(map[string][]time.Time),
		proposedAt:       make(map[string]time.Time),
		imagePullAlerted: make(map[string]time.Time),
		crashLoopAlerted: make(map[string]time.Time),
		crashLoopEpisode: make(map[string]episode),
		oomHandledAt:     make(map[string]time.Time),
		rolloutAlerted:   make(map[string]time.Time),
		rolloutOpen:      make(map[string]time.Time),
		jobFailAlerted:   make(map[string]time.Time),
		nodeReadyAlerted: make(map[string]time.Time),
		quotaBlockAlert:  make(map[string]time.Time),
		nodePressure:     make(map[string]*nodePressure),
		updateFailAlert:  make(map[string]time.Time),
		cpuPinned:        make(map[string]pinnedWindow),
		atMaxAlerted:     make(map[string]time.Time),
		belowMaxAt:       make(map[string]time.Time),
		notReadyAlerted:  make(map[string]string),
		dumpFaultAlerted: make(map[string]time.Time),
		dumpFaultSeen:    make(map[string]dumpFaultSighting),
		backupAlerted:    make(map[string]backupAlert),
		client:           client,
		crClient:         crClient,
		history:          make(map[workloadKey][]usageObservation),
		historySize:      make(map[workloadKey]string),
		reportedChanges:  make(map[workloadKey]map[string]bool),
		skippedLogged:    make(map[string]bool),

		manualBackupAlerted: make(map[string]time.Time),
	}
	rc.readPreviousLog = rc.readPreviousContainerLog
	rc.listReplicas = rc.longhornReplicas
	return rc
}

// Run starts the controller loop. It blocks until the context is canceled.
func (rc *ResourceController) Run(ctx context.Context) {
	log.Printf("resource controller started (interval: %s)", checkInterval)
	rc.forgetAlerted()
	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Printf("resource controller stopped")
			return
		case <-ticker.C:
			rc.tick(ctx)
		}
	}
}

func (rc *ResourceController) tick(ctx context.Context) {
	// Drop cooldown/dedup entries for resources that are long gone so the
	// state maps stay bounded on a long-running controller.
	rc.pruneAlertState()
	restored := rc.restoreAlerted(ctx)

	// List nodes once per tick and reuse the result for every node-based
	// check below instead of listing them again in each.
	nodes := rc.listNodes(ctx)

	// Failure alerts run regardless of auto/expert mode — an operator needs
	// to know about pod, node, job, and rollout problems either way. Each check
	// stages its cooldown marks rather than setting them; the marks commit only
	// once the alert write lands, so a failed write re-fires next tick instead
	// of being suppressed for the cooldown window.
	//
	// Identify stopped apps before checking their pods for problems.
	deployments, deployErr := rc.listManagedDeployments(ctx)
	if deployErr != nil {
		log.Printf("resource controller: failed to list deployments: %v", deployErr)
	}
	rc.forgetStoppedApps(ctx, deployments)

	batches := rc.checkPodProblems(ctx)
	if restored {
		batches = append(batches, rc.checkNodeReady(ctx, nodes)...)
		batches = append(batches, rc.checkFailedJobs(ctx)...)
	}
	if restored && deployErr == nil {
		batches = append(batches, rc.checkStuckRollouts(deployments, rc.explainStuckRollout(ctx))...)
	}
	if restored {
		batches = append(batches, rc.checkBackups(ctx, time.Now())...)
	}
	batches = append(batches, rc.checkAutoscaling(ctx)...)
	batches = append(batches, rc.checkDumpVolumes(ctx, time.Now())...)

	if len(batches) > 0 {
		// Bound this tick to the store's per-write cap, dropping the oldest.
		// A dropped alert must not commit its state changes: it stays eligible
		// on the next tick, and committing its cooldown would suppress an alert
		// the operator never saw.
		kept, dropped := capBatches(batches, handlers.MaxAlertsPerWrite)
		if dropped > 0 {
			log.Printf("resource controller: %d failure alerts this tick exceeds the per-write cap, deferring the %d oldest", len(batches), dropped)
		}
		if err := rc.createAlerts(ctx, entriesOf(kept)); err != nil {
			log.Printf("resource controller: failed to persist failure alerts, will retry next tick: %v", err)
		} else {
			rc.commitBatches(kept)
		}
	}

	mode := rc.getMode(ctx)
	auto := mode == modeAuto && deployErr == nil
	var logEntries []ResourceLogEntry
	var podMetrics map[string][]podMetricsEntry
	tuned := false
	if auto {
		podMetrics, logEntries, tuned = rc.tuneWorkloads(ctx, nodes, deployments)
	}

	// Memory pressure needs attention in expert mode too. Top consumers are
	// included only when the tuning pass supplies pod metrics.
	pressureEntries, commitPressure := rc.checkNodePressure(ctx, time.Now(), rc.nodeWorkingSet(ctx), podMetrics, nodes)

	stored := true
	if len(logEntries) > 0 {
		rc.appendLogEntries(ctx, logEntries)
		if err := rc.createAlerts(ctx, alertable(logEntries)); err != nil {
			log.Printf("resource controller: failed to persist tuning alerts: %v", err)
			stored = false
		}
	}
	rc.commitStagedAcks(ctx, stored)

	// Separate writes give memory and tuning alerts independent per-write caps.
	if len(pressureEntries) > 0 {
		if err := rc.createAlerts(ctx, pressureEntries); err != nil {
			log.Printf("resource controller: failed to persist node memory alerts. Will retry next tick: %v", err)
		} else {
			commitPressure()
			// Reserve the resource log for auto mode, where the controller tunes
			// workloads. Logging after a successful alert write avoids duplicate log
			// entries when that write is retried.
			if mode == modeAuto {
				rc.appendLogEntries(ctx, pressureEntries)
			}
		}
	}

	// Preserve recommendations when tuning inputs are unavailable.
	if tuned {
		rc.detectAndRecommend(ctx)
	}
}

// tuneWorkloads resizes managed deployments and statefulsets from their
// usage and records HPA scaling. It returns the pod metrics, log entries, and
// true after completing the pass. Failure to read statefulsets or pod metrics
// returns nil, nil, and false.
func (rc *ResourceController) tuneWorkloads(ctx context.Context, nodes []corev1.Node, deployments []appsv1.Deployment) (map[string][]podMetricsEntry, []ResourceLogEntry, bool) {
	rc.refreshOOMCap(nodes)

	statefulsets, err := rc.listManagedStatefulSets(ctx)
	if err != nil {
		log.Printf("resource controller: failed to list statefulsets: %v", err)
		return nil, nil, false
	}

	podMetrics, err := rc.fetchPodMetrics(ctx)
	if err != nil {
		log.Printf("resource controller: failed to fetch metrics: %v", err)
		return nil, nil, false
	}

	// Resolve each autoscaled app's sizing rule once, rather than per deployment.
	sizing := rc.appSizingRules(ctx)

	var logEntries []ResourceLogEntry

	for i := range deployments {
		entries := rc.processDeployment(ctx, &deployments[i], podMetrics, sizing)
		logEntries = append(logEntries, entries...)
	}

	for i := range statefulsets {
		entries := rc.processStatefulSet(ctx, &statefulsets[i], podMetrics)
		logEntries = append(logEntries, entries...)
	}

	// Check HPA scaling events
	hpaEntries := rc.checkHPAScaling(ctx)
	logEntries = append(logEntries, hpaEntries...)
	return podMetrics, logEntries, true
}

// tuningPaused reports whether the workload carries an unexpired
// tuning-pause annotation. Bulk operations (kip service import/export) set
// it so a resource update cannot roll the pod mid-operation; the deadline
// bounds the pause when the client never cleans up. A malformed timestamp
// counts as not paused so a bad write cannot switch tuning off silently.
func tuningPaused(annotations map[string]string) bool {
	return resourcebounds.TuningPaused(annotations)
}

// listNodes lists all nodes once so a single tick can share the result across
// every node-based check instead of listing them repeatedly.
func (rc *ResourceController) listNodes(ctx context.Context) []corev1.Node {
	list, err := rc.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		log.Printf("resource controller: failed to list nodes: %v", err)
		return nil
	}
	return list.Items
}

func (rc *ResourceController) refreshOOMCap(nodes []corev1.Node) {
	if len(nodes) == 0 {
		if rc.oomCapBytes == 0 {
			rc.oomCapBytes = defaultOOMCapBytes
		}
		return
	}

	// Use one node's capacity because a pod's memory must fit on a single node.
	var largestBytes int64
	for _, node := range nodes {
		if mem, ok := node.Status.Allocatable[corev1.ResourceMemory]; ok && mem.Value() > largestBytes {
			largestBytes = mem.Value()
		}
	}

	cap := int64(float64(largestBytes) * oomCapFraction)
	if cap < defaultOOMCapBytes {
		cap = defaultOOMCapBytes
	}
	rc.oomCapBytes = cap
}

// getMode returns the cluster's tuning mode. A missing ConfigMap or an unknown
// value means auto. Other read errors return expert to prevent workload tuning
// while the mode is unknown.
func (rc *ResourceController) getMode(ctx context.Context) string {
	cm, err := rc.client.CoreV1().ConfigMaps(modeConfigMapNamespace).Get(ctx, modeConfigMapName, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		return modeAuto
	}
	if err != nil {
		log.Printf("resource controller: failed to read the tuning mode. Workload tuning is skipped this tick: %v", err)
		return modeExpert
	}
	mode, ok := cm.Data["mode"]
	if !ok || (mode != modeAuto && mode != modeExpert) {
		return modeAuto
	}
	return mode
}

func (rc *ResourceController) listManagedDeployments(ctx context.Context) ([]appsv1.Deployment, error) {
	selector := labels.KipperManagedSelector
	list, err := rc.client.AppsV1().Deployments("").List(ctx, metav1.ListOptions{
		LabelSelector: selector,
	})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

func (rc *ResourceController) listManagedStatefulSets(ctx context.Context) ([]appsv1.StatefulSet, error) {
	selector := labels.KipperManagedSelector
	list, err := rc.client.AppsV1().StatefulSets("").List(ctx, metav1.ListOptions{
		LabelSelector: selector,
	})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

// startupGracePeriod excludes startup spikes from routine usage averages.
// OOM handling and the saturation override use separate checks.
const startupGracePeriod = 5 * time.Minute

// podMetricsEntry holds parsed metrics for a single pod.
type podMetricsEntry struct {
	Namespace    string
	PodName      string
	CPUMillis    int64
	MemoryBytes  int64
	Labels       map[string]string
	OOMKilled    bool
	OOMAt        time.Time
	StuckMinutes float64
	Age          time.Duration
	// Synthetic marks a zero-usage entry built only to carry a crash-looping
	// pod's OOM state (the pod reports no metrics). It drives the OOM bump but
	// must never feed the usage averaging, or its zeros would scale a still
	// crash-looping workload down.
	Synthetic bool
}

// nodeWorkingSet returns each node's working set in bytes from metrics-server.
// It returns nil when the metrics cannot be read, which checkNodePressure
// treats as a gap in readings. Nodes with invalid memory quantities are skipped.
func (rc *ResourceController) nodeWorkingSet(ctx context.Context) map[string]int64 {
	fetch := rc.fetchNodeMetricsRaw
	if fetch == nil {
		fetch = func(ctx context.Context) ([]byte, error) { return handlers.FetchNodeMetricsRaw(ctx, rc.client) }
	}
	raw, err := fetch(ctx)
	if err != nil {
		log.Printf("resource controller: failed to fetch node metrics: %v", err)
		return nil
	}
	usage, err := handlers.ParseNodeMetrics(raw)
	if err != nil {
		log.Printf("resource controller: failed to parse node metrics: %v", err)
		return nil
	}
	workingSet := make(map[string]int64, len(usage))
	for name, u := range usage {
		q, err := resource.ParseQuantity(u.Memory)
		if err != nil {
			continue
		}
		workingSet[name] = q.Value()
	}
	return workingSet
}

func (rc *ResourceController) fetchPodMetrics(ctx context.Context) (map[string][]podMetricsEntry, error) {
	result := make(map[string][]podMetricsEntry)

	fetch := rc.fetchPodMetricsRaw
	if fetch == nil {
		fetch = func(ctx context.Context) ([]byte, error) {
			return rc.client.Discovery().RESTClient().Get().
				AbsPath("/apis/metrics.k8s.io/v1beta1/pods").
				DoRaw(ctx)
		}
	}
	data, err := fetch(ctx)
	if err != nil {
		return nil, fmt.Errorf("querying metrics-server: %w", err)
	}

	var metricsResponse struct {
		Items []struct {
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
			Containers []struct {
				Name  string `json:"name"`
				Usage struct {
					CPU    string `json:"cpu"`
					Memory string `json:"memory"`
				} `json:"usage"`
			} `json:"containers"`
		} `json:"items"`
	}

	if err := json.Unmarshal(data, &metricsResponse); err != nil {
		return nil, fmt.Errorf("parsing metrics response: %w", err)
	}

	// Workload labels and failure states supplement the metrics API response.
	pods, err := rc.client.CoreV1().Pods("").List(ctx, metav1.ListOptions{
		LabelSelector: labels.WorkloadPodSelector,
	})
	if err != nil {
		return nil, fmt.Errorf("listing pods: %w", err)
	}

	podInfo := make(map[string]*corev1.Pod)
	for i := range pods.Items {
		p := &pods.Items[i]
		podInfo[p.Namespace+"/"+p.Name] = p
	}

	covered := make(map[string]bool, len(metricsResponse.Items))
	for _, item := range metricsResponse.Items {
		pod, ok := podInfo[item.Metadata.Namespace+"/"+item.Metadata.Name]
		if !ok {
			continue
		}
		covered[pod.Namespace+"/"+pod.Name] = true

		var totalCPU, totalMem int64
		for _, c := range item.Containers {
			cpuQty := resource.MustParse(c.Usage.CPU)
			memQty := resource.MustParse(c.Usage.Memory)
			totalCPU += cpuQty.MilliValue()
			totalMem += memQty.Value()
		}

		oomAt, oomKilled := latestOOMAt(pod)
		stuckMinutes := stuckDuration(pod)

		appName := pod.Labels["app"]
		if appName == "" {
			continue
		}

		age := podAge(pod, time.Now())

		key := item.Metadata.Namespace + "/" + appName
		result[key] = append(result[key], podMetricsEntry{
			Namespace:    item.Metadata.Namespace,
			PodName:      item.Metadata.Name,
			CPUMillis:    totalCPU,
			MemoryBytes:  totalMem,
			Labels:       pod.Labels,
			OOMKilled:    oomKilled,
			OOMAt:        oomAt,
			StuckMinutes: stuckMinutes,
			Age:          age,
		})
	}

	for key, entries := range oomEntriesForUncovered(podInfo, covered) {
		result[key] = append(result[key], entries...)
	}

	return result, nil
}

// oomEntriesForUncovered builds zero-usage entries carrying the OOM state of
// managed pods that reported no metrics (crash-looping pods), keyed by
// "namespace/app". Crash-looping pods are absent from metrics-server, so
// surfacing their OOM here lets a memory bump still fire without a per-app pod
// list. Only OOM-carrying pods are added, and each is flagged Synthetic so
// evaluate drops it before the CPU/memory averaging — its zero usage
// must never skew an adjustment.
func oomEntriesForUncovered(podInfo map[string]*corev1.Pod, covered map[string]bool) map[string][]podMetricsEntry {
	out := make(map[string][]podMetricsEntry)
	for name, pod := range podInfo {
		if covered[name] {
			continue
		}
		oomAt, oomKilled := latestOOMAt(pod)
		if !oomKilled {
			continue
		}
		appName := pod.Labels["app"]
		if appName == "" {
			continue
		}
		key := pod.Namespace + "/" + appName
		out[key] = append(out[key], podMetricsEntry{
			Namespace: pod.Namespace,
			PodName:   pod.Name,
			Labels:    pod.Labels,
			OOMKilled: oomKilled,
			OOMAt:     oomAt,
			Age:       podAge(pod, time.Now()),
			Synthetic: true,
		})
	}
	return out
}

// withoutSynthetic returns the entries that carry real metrics, dropping the
// zero-usage synthetic entries built only to convey a crash-looping pod's OOM
// state so they never enter the usage averaging.
func withoutSynthetic(entries []podMetricsEntry) []podMetricsEntry {
	var out []podMetricsEntry
	for _, e := range entries {
		if !e.Synthetic {
			out = append(out, e)
		}
	}
	return out
}

// latestOOMAt returns the finish time of the pod's most recent OOMKilled
// termination, across current and previous container states. The bool is
// false when no OOM termination is recorded. Tracking the time lets the
// controller act once per OOM event: the kubelet's LastTerminationState
// lingers after the pod restarts, so a plain bool would re-double memory
// and re-alert on every tick.
func latestOOMAt(pod *corev1.Pod) (time.Time, bool) {
	var latest time.Time
	found := false
	for _, cs := range pod.Status.ContainerStatuses {
		for _, term := range []*corev1.ContainerStateTerminated{cs.State.Terminated, cs.LastTerminationState.Terminated} {
			if term == nil || term.Reason != "OOMKilled" {
				continue
			}
			found = true
			if term.FinishedAt.After(latest) {
				latest = term.FinishedAt.Time
			}
		}
	}
	return latest, found
}

func isOOMKilled(pod *corev1.Pod) bool {
	_, ok := latestOOMAt(pod)
	return ok
}

func stuckDuration(pod *corev1.Pod) float64 {
	if pod.Status.Phase != corev1.PodPending {
		return 0
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.State.Waiting != nil && cs.State.Waiting.Reason == "ContainerCreating" {
			if !pod.CreationTimestamp.IsZero() {
				return time.Since(pod.CreationTimestamp.Time).Minutes()
			}
		}
	}
	return 0
}

func (rc *ResourceController) processDeployment(ctx context.Context, deploy *appsv1.Deployment, metrics map[string][]podMetricsEntry, sizing map[string]appSizing) []ResourceLogEntry {
	if len(deploy.Spec.Template.Spec.Containers) == 0 || tuningPaused(deploy.Annotations) || deploymentStopped(deploy) {
		return nil
	}
	rc.mu.Lock()
	stopped := rc.appStoppedLocked(deploy.Namespace + "/" + appNameOf(deploy))
	rc.mu.Unlock()
	if stopped {
		return nil
	}

	appName := deploy.Labels["app"]
	if appName == "" {
		appName = deploy.Name
	}

	key := deploy.Namespace + "/" + appName
	podEntries := metrics[key]

	container := &deploy.Spec.Template.Spec.Containers[0]
	var replicas int32 = 1
	if deploy.Spec.Replicas != nil {
		replicas = *deploy.Spec.Replicas
	}
	entries := rc.tuneWorkload(ctx, deploy, appName, container, replicas,
		quotapkg.DeploymentSurgePods(deploy, replicas), &deploy.Spec.Template.Spec, podEntries, sizing[key], 0)

	// Handle stuck pods
	for _, pe := range podEntries {
		if pe.StuckMinutes > 5 {
			log.Printf("resource controller: deleting stuck pod %s/%s (stuck %.0f minutes)", pe.Namespace, pe.PodName, pe.StuckMinutes)
			_ = rc.client.CoreV1().Pods(pe.Namespace).Delete(ctx, pe.PodName, metav1.DeleteOptions{})
			entries = append(entries, ResourceLogEntry{
				Time:      time.Now().UTC().Format(time.RFC3339),
				App:       appName,
				Namespace: deploy.Namespace,
				Action:    "deleted stuck pod",
				From:      pe.PodName,
				To:        "recreating",
				Reason:    fmt.Sprintf("stuck in ContainerCreating for %.0f minutes", pe.StuckMinutes),
			})
		}
	}

	return entries
}

func (rc *ResourceController) processStatefulSet(ctx context.Context, sts *appsv1.StatefulSet, metrics map[string][]podMetricsEntry) []ResourceLogEntry {
	if len(sts.Spec.Template.Spec.Containers) == 0 || tuningPaused(sts.Annotations) {
		return nil
	}

	appName := sts.Labels["app"]
	if appName == "" {
		appName = sts.Name
	}

	key := sts.Namespace + "/" + appName
	podEntries := metrics[key]

	container := &sts.Spec.Template.Spec.Containers[0]
	var replicas int32 = 1
	if sts.Spec.Replicas != nil {
		replicas = *sts.Spec.Replicas
	}
	// StatefulSets replace pods one at a time with no surge, so the
	// steady-state projection is also the admission peak.
	return rc.tuneWorkload(ctx, sts, appName, container, replicas, 0, nil, podEntries, appSizing{}, statefulSetSaturationWindow)
}

// quotaBlockCooldown keeps a persistently blocked increase from re-alerting
// every tick while the workload stays over its ceiling.
const quotaBlockCooldown = 30 * time.Minute

// updateFailCooldown throttles the alert raised when a workload's resource
// update keeps failing, so a persistent failure surfaces on a heartbeat rather
// than every tick.
const updateFailCooldown = 30 * time.Minute

// workloadUpdateFailed turns a failed resource-update apply into a throttled
// critical alert instead of a silent dropped tick. The controller retries the
// change on the next tick (the OOM mark is only committed on success), but
// without this the operator would never learn the remediation isn't landing.
func (rc *ResourceController) workloadUpdateFailed(namespace, appName string, err error) []ResourceLogEntry {
	key := namespace + "/" + appName
	now := time.Now()
	rc.mu.Lock()
	suppressed := now.Sub(rc.updateFailAlert[key]) < updateFailCooldown
	if !suppressed {
		rc.updateFailAlert[key] = now
	}
	rc.mu.Unlock()
	if suppressed {
		return nil
	}
	return []ResourceLogEntry{{
		Time:      now.UTC().Format(time.RFC3339),
		App:       appName,
		Namespace: namespace,
		Action:    "resource update failed",
		Severity:  "critical",
		Reason:    fmt.Sprintf("could not apply resource changes: %v", err),
	}}
}

// applyQuotaCeiling reverts an automatic resource increase that would push
// the namespace over its project ResourceQuota. Committing an increase the
// quota cannot admit leaves the workload stuck: the Deployment update is
// accepted but every replacement pod is rejected at admission. Instead the
// increase is dropped and a critical alert points at the project quota. The
// entry is deduplicated per workload with a cooldown so a persistently
// blocked workload alerts on a heartbeat, never per tick.
func (rc *ResourceController) applyQuotaCeiling(ctx context.Context, namespace, appName string, container *corev1.Container, before corev1.ResourceRequirements, replicas, surgePods int32, podSpec *corev1.PodSpec, entries []ResourceLogEntry) (out []ResourceLogEntry, blocked bool) {
	if len(entries) == 0 || !resourcesIncreased(before, container.Resources) {
		return entries, false
	}

	quota, err := rc.client.CoreV1().ResourceQuotas(namespace).Get(ctx, kipperv1.ProjectQuotaName, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		// No quota on the namespace: nothing to enforce here.
		return entries, false
	}
	if err != nil {
		// The quota exists but is unreadable (transient API error). Don't
		// commit an increase we can't prove fits, or admission will wedge the
		// rollout. Revert it and let a later reconcile retry once the quota
		// reads again.
		container.Resources = *before.DeepCopy()
		return nil, true
	}

	dimension, projected, hard, fits := quotapkg.Fits(quota, before, container.Resources, replicas, surgePods, podSpec)
	if fits {
		return entries, false
	}

	// Deep copy so later mutations of the container cannot alias the
	// caller's snapshot.
	container.Resources = *before.DeepCopy()

	key := namespace + "/" + appName
	now := time.Now()
	rc.mu.Lock()
	suppressed := now.Sub(rc.quotaBlockAlert[key]) < quotaBlockCooldown
	if !suppressed {
		rc.quotaBlockAlert[key] = now
	}
	rc.mu.Unlock()
	if suppressed {
		return nil, true
	}

	return []ResourceLogEntry{{
		Time:      now.UTC().Format(time.RFC3339),
		App:       appName,
		Namespace: namespace,
		Action:    "resource increase blocked by project quota",
		From:      hard,
		To:        projected,
		Severity:  "critical",
		Reason: fmt.Sprintf("raising resources would need %s of %s but the namespace quota caps at %s. Raise the project tier or environment quota, or reduce other workloads",
			projected, dimension, hard),
	}}, true
}

// resourcesIncreased reports whether any request or limit grew.
func resourcesIncreased(before, after corev1.ResourceRequirements) bool {
	grew := func(old, updated corev1.ResourceList) bool {
		for name, v := range updated {
			prev, ok := old[name]
			if !ok || v.Cmp(prev) > 0 {
				return true
			}
		}
		return false
	}
	return grew(before.Requests, after.Requests) || grew(before.Limits, after.Limits)
}

// commitOOMMark records that the controller successfully acted on an OOM
// event. Called only after the workload update lands so a failed update
// leaves the OOM eligible for retry on the next tick.
func (rc *ResourceController) commitOOMMark(mark *pendingOOMMark) {
	if mark == nil {
		return
	}
	rc.mu.Lock()
	rc.oomHandledAt[mark.key] = mark.at
	rc.mu.Unlock()
}

// pendingMark is an alert cooldown mark staged while building a tick's alerts.
// The tick commits it only after the alert write succeeds, so a failed write
// leaves the alert eligible to fire on the next tick instead of being silently
// suppressed for the cooldown window.
type pendingMark struct {
	dst map[string]time.Time
	key string
	at  time.Time
	// del removes the key instead of stamping it, which is how episode state
	// is forgotten once a service recovers. Deferred for the same reason a
	// stamp is: if the alert never reaches the store, the state has to survive
	// so the next tick can try again.
	del bool
}

// alertBatch is one problem: the alert it produces, and the state changes that
// may only be applied once that alert has actually been stored.
//
// Entries and marks used to travel as two parallel slices paired by position,
// which held only while every problem produced exactly one of each. A problem
// needing two marks, or none, silently misaligned the pair and could commit a
// mark belonging to an alert the store had dropped, suppressing it for its
// whole cooldown though nobody ever saw it.
type alertBatch struct {
	entry ResourceLogEntry
	marks []pendingMark
	// apply carries state changes that are not a timestamp in a map, such as an
	// episode transition. Deferred for the same reason marks are, and run under
	// the same lock once the alert has been stored.
	apply []func()
}

// capBatches bounds a tick to the store's per-write cap, dropping the oldest
// and returning how many went. Marks leave with the entry they belong to.
func capBatches(batches []alertBatch, max int) ([]alertBatch, int) {
	if len(batches) <= max {
		return batches, 0
	}
	drop := len(batches) - max
	return batches[drop:], drop
}

// commitBatches applies the state changes of alerts that were stored.
func (rc *ResourceController) commitBatches(batches []alertBatch) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	for _, b := range batches {
		for _, m := range b.marks {
			if m.del {
				delete(m.dst, m.key)
				continue
			}
			m.dst[m.key] = m.at
		}
		for _, fn := range b.apply {
			fn()
		}
	}
}

// entriesOf pulls the alerts out of a batch for the store, which has no
// interest in the state changes.
func entriesOf(batches []alertBatch) []ResourceLogEntry {
	entries := make([]ResourceLogEntry, 0, len(batches))
	for _, b := range batches {
		entries = append(entries, b.entry)
	}
	return entries
}

// commitMarks records staged cooldown marks under the state lock.
func (rc *ResourceController) commitMarks(marks []pendingMark) {
	if len(marks) == 0 {
		return
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	for _, m := range marks {
		m.dst[m.key] = m.at
	}
}

// pruneAlertState expires inactive alert, episode and CPU tracking entries.
// Retain OOM timestamps to avoid reprocessing LastTerminationState. Node, job,
// open rollout and backup checks remove their own stale entries.
func (rc *ResourceController) pruneAlertState() {
	rc.mu.Lock()
	defer rc.mu.Unlock()

	cutoff := time.Now().Add(-alertStateTTL)
	for _, m := range []map[string]time.Time{
		rc.imagePullAlerted, rc.crashLoopAlerted,
		rc.rolloutAlerted, rc.quotaBlockAlert, rc.updateFailAlert, rc.proposedAt,
	} {
		for k, t := range m {
			if t.Before(cutoff) {
				delete(m, k)
			}
		}
	}

	// An episode ages on lastSeen, never on firstSeen. A crash loop that has
	// run for three days has a firstSeen far past the TTL, and sweeping on it
	// would delete precisely the episode worth keeping — the one about to
	// escalate. A live episode refreshes lastSeen every tick; one whose pod is
	// gone stops and ages out.
	for k, ep := range rc.crashLoopEpisode {
		if ep.lastSeen.Before(cutoff) {
			delete(rc.crashLoopEpisode, k)
		}
	}

	// A saturation window whose last hot observation is older than the TTL
	// belongs to a deleted workload — a live one either clears its key on a
	// cool tick or keeps refreshing lastHot.
	for k, w := range rc.cpuPinned {
		if w.lastHot.Before(cutoff) {
			delete(rc.cpuPinned, k)
		}
	}
}

type appSizing struct {
	// ScaledOut means the HPA reports more replicas than its minimum.
	// This holds off decreases for untracked metrics too.
	ScaledOut bool
	Tracked   resourcebounds.Tracked
}

// appSizingRules returns sizing rules keyed by namespace/name for enabled
// policies. Listing Apps and HPAs once avoids per-deployment reads each tick.
func (rc *ResourceController) appSizingRules(ctx context.Context) map[string]appSizing {
	out := make(map[string]appSizing)
	if rc.crClient == nil {
		return out
	}

	var apps kipperv1.AppList
	if err := rc.crClient.List(ctx, &apps); err != nil {
		return out
	}
	enabled := make(map[string]*kipperv1.App)
	for i := range apps.Items {
		a := &apps.Items[i]
		if a.Spec.Autoscale != nil && a.Spec.Autoscale.Enabled {
			enabled[a.Namespace+"/"+a.Name] = a
		}
	}
	if len(enabled) == 0 {
		return out
	}

	hpas, err := rc.client.AutoscalingV2().HorizontalPodAutoscalers("").List(ctx, metav1.ListOptions{})
	if err != nil {
		log.Printf("resource controller: listing autoscalers: %v", err)
		for key, app := range enabled {
			tracked := resourcebounds.TrackedMetrics(app, nil)
			if !appPolicyUsable(app) {
				// The autoscaler an unusable policy left running may read
				// either metric.
				tracked = resourcebounds.Tracked{CPU: true, Memory: true}
			}
			out[key] = appSizing{Tracked: tracked}
		}
		return out
	}
	byKey := make(map[string]*autoscalingv2.HorizontalPodAutoscaler, len(hpas.Items))
	for i := range hpas.Items {
		hpa := &hpas.Items[i]
		byKey[hpa.Namespace+"/"+hpa.Name] = hpa
	}
	for key, app := range enabled {
		hpa := byKey[key]
		out[key] = appSizing{
			ScaledOut: hpa != nil && hpa.Spec.MinReplicas != nil && hpa.Status.CurrentReplicas > *hpa.Spec.MinReplicas,
			Tracked:   resourcebounds.TrackedMetrics(app, hpa),
		}
	}
	return out
}

func appPolicyUsable(app *kipperv1.App) bool {
	return app.Spec.Autoscale.Policy().Usable()
}

const (
	thrashingWindow    = 10 * time.Minute
	thrashingThreshold = 3
	stabilityWindow    = 30 * time.Minute
	recommendationType = "ResourceRecommendation"
	dismissAnnotation  = "kipper.run/recommendation-dismissed-at"
)

// recordChange adds a timestamp to the sliding window for a workload.
func (rc *ResourceController) recordChange(namespace, appName string) {
	key := namespace + "/" + appName
	rc.mu.Lock()
	defer rc.mu.Unlock()
	now := time.Now()
	rc.changeTimestamps[key] = append(rc.changeTimestamps[key], now)
	rc.proposedAt[key] = now
}

// detectAndRecommend checks all tracked workloads for thrashing patterns
// and sets or clears recommendation conditions on their App CRs.
func (rc *ResourceController) detectAndRecommend(ctx context.Context) {
	if rc.crClient == nil {
		return
	}

	rc.mu.Lock()
	// Build a snapshot so we don't hold the lock during API calls
	snapshot := make(map[string][]time.Time, len(rc.changeTimestamps))
	now := time.Now()
	for key, timestamps := range rc.changeTimestamps {
		var recent []time.Time
		for _, t := range timestamps {
			if now.Sub(t) < stabilityWindow {
				recent = append(recent, t)
			}
		}
		rc.changeTimestamps[key] = recent
		snapshot[key] = recent
	}
	rc.mu.Unlock()

	for key, timestamps := range snapshot {
		parts := strings.SplitN(key, "/", 2)
		if len(parts) != 2 {
			continue
		}
		namespace, appName := parts[0], parts[1]

		// Count changes within the thrashing window
		recentCount := 0
		for _, t := range timestamps {
			if now.Sub(t) < thrashingWindow {
				recentCount++
			}
		}

		var app kipperv1.App
		if err := rc.crClient.Get(ctx, crclient.ObjectKey{Namespace: namespace, Name: appName}, &app); err != nil {
			continue
		}

		if recentCount >= thrashingThreshold {
			rc.setRecommendation(ctx, &app)
		} else if recentCount == 0 {
			rc.clearRecommendation(ctx, &app)
		}
	}
}

func (rc *ResourceController) setRecommendation(ctx context.Context, app *kipperv1.App) {
	// Check if dismissed recently
	if dismissed, ok := app.Annotations[dismissAnnotation]; ok {
		if t, err := time.Parse(time.RFC3339, dismissed); err == nil {
			if time.Since(t) < stabilityWindow {
				return
			}
		}
	}

	profile := rc.recommendProfile(app)
	message := fmt.Sprintf(
		"This app frequently changes resources or replica counts. Consider the %s profile for more stable resource allocation.",
		profile,
	)

	condition := metav1.Condition{
		Type:               recommendationType,
		Status:             metav1.ConditionTrue,
		Reason:             "Recommend" + strings.ToUpper(profile[:1]) + profile[1:],
		Message:            message,
		LastTransitionTime: metav1.Now(),
	}

	// Only update if the condition doesn't already exist
	for _, c := range app.Status.Conditions {
		if c.Type == recommendationType && c.Status == metav1.ConditionTrue {
			return
		}
	}

	meta.SetStatusCondition(&app.Status.Conditions, condition)
	if err := rc.crClient.Status().Update(ctx, app); err != nil {
		log.Printf("resource controller: failed to set recommendation for %s/%s: %v", app.Namespace, app.Name, err)
	}
}

func (rc *ResourceController) clearRecommendation(ctx context.Context, app *kipperv1.App) {
	found := false
	for _, c := range app.Status.Conditions {
		if c.Type == recommendationType {
			found = true
			break
		}
	}
	if !found {
		return
	}

	meta.RemoveStatusCondition(&app.Status.Conditions, recommendationType)
	if err := rc.crClient.Status().Update(ctx, app); err != nil {
		log.Printf("resource controller: failed to clear recommendation for %s/%s: %v", app.Namespace, app.Name, err)
	}
}

// recommendProfile suggests a resource profile based on the app's image and usage pattern.
func (rc *ResourceController) recommendProfile(app *kipperv1.App) string {
	image := strings.ToLower(app.Spec.Image)
	jvmIndicators := []string{"java", "jdk", "jre", "spring", "quarkus", "gradle", "maven", "tomcat", "wildfly", "openjdk"}
	for _, indicator := range jvmIndicators {
		if strings.Contains(image, indicator) {
			return "jvm"
		}
	}

	currentProfile := app.Spec.Resources.Profile
	switch currentProfile {
	case "lightweight", "standard", "":
		return "compute-heavy"
	default:
		return currentProfile
	}
}

// checkHPAScaling records app HPA replica changes, marking entries as
// log-only during a restart hold.
func (rc *ResourceController) checkHPAScaling(ctx context.Context) []ResourceLogEntry {
	hpaList, err := rc.client.AutoscalingV2().HorizontalPodAutoscalers("").List(ctx, metav1.ListOptions{
		LabelSelector: appAutoscalerSelector,
	})
	if err != nil {
		return nil
	}

	var entries []ResourceLogEntry
	var firstSight []*autoscalingv2.HorizontalPodAutoscaler
	nowTime := time.Now()
	now := nowTime.UTC().Format(time.RFC3339)
	present := make(map[string]bool, len(hpaList.Items))

	rc.mu.Lock()
	for i := range hpaList.Items {
		hpa := &hpaList.Items[i]
		key := hpa.Namespace + "/" + hpa.Name
		state := hpaKey(hpa)
		present[state] = true
		current := hpa.Status.CurrentReplicas
		prev, seen := rc.hpaReplicas[state]
		rc.hpaReplicas[state] = current

		if !seen {
			if scaledRecentlyFromMinimum(hpa, nowTime) {
				firstSight = append(firstSight, hpa)
			}
			continue
		}
		if current == prev {
			continue
		}

		var action string
		if current > prev {
			action = fmt.Sprintf("scaled out (%d → %s)", prev, podCount(current))
		} else {
			action = fmt.Sprintf("scaled in (%d → %s)", prev, podCount(current))
		}

		entries = append(entries, ResourceLogEntry{
			Time:      now,
			App:       hpa.Name,
			Namespace: hpa.Namespace,
			Action:    action,
			From:      fmt.Sprintf("%d", prev),
			To:        fmt.Sprintf("%d", current),
			Reason:    handlers.HPAScaleReason,
			Severity:  "info",
			Quiet:     rc.restartHeldLocked(hpa.Namespace, hpa.Name, nowTime),
		})

		log.Printf("resource controller: HPA %s %s", key, action)
	}
	// An autoscaler created again later, or replaced under the same name, is
	// seen for the first time again.
	for key := range rc.hpaReplicas {
		if !present[key] {
			delete(rc.hpaReplicas, key)
		}
	}
	rc.mu.Unlock()

	// recordChange takes the state lock itself.
	for _, e := range entries {
		rc.recordChange(e.Namespace, e.App)
	}
	return append(entries, rc.firstSightScales(ctx, firstSight)...)
}

// scaledRecentlyFromMinimum identifies recent scaling with a count different
// from the minimum. On first observation, there is no previous count to compare.
func scaledRecentlyFromMinimum(hpa *autoscalingv2.HorizontalPodAutoscaler, now time.Time) bool {
	last := hpa.Status.LastScaleTime
	if last == nil || now.Sub(last.Time) > firstSightWindow {
		return false
	}
	return hpa.Status.CurrentReplicas != hpaMinimum(hpa)
}

func podCount(n int32) string {
	if n == 1 {
		return "1 pod"
	}
	return fmt.Sprintf("%d pods", n)
}

func hpaMinimum(hpa *autoscalingv2.HorizontalPodAutoscaler) int32 {
	if hpa.Spec.MinReplicas == nil {
		return 1
	}
	return *hpa.Spec.MinReplicas
}

// firstSightScales records the scales of autoscalers seen for the first time,
// counted from the minimum because the count before the scale is unknown. A
// scale the resource log already holds was recorded before a restart and is
// left out.
func (rc *ResourceController) firstSightScales(ctx context.Context, hpas []*autoscalingv2.HorizontalPodAutoscaler) []ResourceLogEntry {
	if len(hpas) == 0 {
		return nil
	}
	logged, err := rc.readLogEntries(ctx)
	if err != nil {
		log.Printf("resource controller: reading resource log: %v", err)
	}
	var entries []ResourceLogEntry
	for _, hpa := range hpas {
		scaledAt := hpa.Status.LastScaleTime.Time
		if scaleLogged(logged, hpa.Namespace, hpa.Name, scaledAt) {
			continue
		}
		minimum, current := hpaMinimum(hpa), hpa.Status.CurrentReplicas
		action := fmt.Sprintf("scaled out from the minimum (%d → %s)", minimum, podCount(current))
		entries = append(entries, ResourceLogEntry{
			Time:      scaledAt.UTC().Format(time.RFC3339),
			App:       hpa.Name,
			Namespace: hpa.Namespace,
			Action:    action,
			From:      fmt.Sprintf("%d", minimum),
			To:        fmt.Sprintf("%d", current),
			Reason:    handlers.HPAScaleReason,
			Severity:  "info",
			Quiet:     rc.restartHeld(hpa.Namespace, hpa.Name, time.Now()),
		})
		log.Printf("resource controller: HPA %s/%s %s", hpa.Namespace, hpa.Name, action)
		rc.recordChange(hpa.Namespace, hpa.Name)
	}
	return entries
}

// scaleLogged reports whether the log holds a scale of the app recorded at or
// after scaledAt.
func scaleLogged(logged []ResourceLogEntry, namespace, app string, scaledAt time.Time) bool {
	for _, e := range logged {
		if e.Namespace != namespace || e.App != app || e.Reason != handlers.HPAScaleReason {
			continue
		}
		if at, err := time.Parse(time.RFC3339, e.Time); err == nil && !at.Before(scaledAt.Truncate(time.Second)) {
			return true
		}
	}
	return false
}

// readLogEntries returns the resource log. A log that does not exist yet is
// empty.
func (rc *ResourceController) readLogEntries(ctx context.Context) ([]ResourceLogEntry, error) {
	cm, err := rc.client.CoreV1().ConfigMaps(modeConfigMapNamespace).Get(ctx, resourceLogConfigMap, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []ResourceLogEntry
	if data, ok := cm.Data["entries"]; ok {
		if err := json.Unmarshal([]byte(data), &entries); err != nil {
			return nil, err
		}
	}
	return entries, nil
}

// evaluate proposes resources from usage by modifying container in place.
// cpuLimitMovable enables the saturation shortcut for automatic CPU sizing.
// Otherwise, ordinary evaluation can still adjust bounded CPU and memory.
func (rc *ResourceController) evaluate(
	namespace, appName string,
	container *corev1.Container,
	podEntries []podMetricsEntry,
	objectLabels map[string]string,
	replicas int32,
	blockDecrease bool,
	sustainSaturationFor time.Duration,
	cpuLimitMovable bool,
) (entries []ResourceLogEntry, oomMark *pendingOOMMark) {
	now := time.Now().UTC().Format(time.RFC3339)

	// Apply defaults if no resource requests are set
	if container.Resources.Requests == nil && container.Resources.Limits == nil {
		defaults := profileDefaults(objectLabels[labels.ResourceProfile])
		container.Resources = corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse(defaults.cpu),
				corev1.ResourceMemory: resource.MustParse(defaults.memory),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse(defaults.cpuLimit()),
				corev1.ResourceMemory: resource.MustParse(defaults.memory),
			},
		}
		entries = append(entries, ResourceLogEntry{
			Time:      now,
			App:       appName,
			Namespace: namespace,
			Action:    "applied default resources",
			From:      "none",
			To:        fmt.Sprintf("%s CPU, %s memory", defaults.cpu, defaults.memory),
			Reason:    fmt.Sprintf("no resources set, using %s profile", defaults.name),
		})
		return
	}

	// Find the most recent OOMKilled event for this workload. Tracking the
	// finish time (not just a bool) lets us act once per OOM: the kubelet's
	// LastTerminationState lingers after the pod restarts, so a bool would
	// re-double memory and re-alert on every 60s tick.
	// fetchPodMetrics already folds crash-looping (no-metrics) pods into
	// podEntries with their OOM time, so the most recent OOM is the newest
	// OOMAt across the entries.
	var oomAt time.Time
	for _, pe := range podEntries {
		if pe.OOMAt.After(oomAt) {
			oomAt = pe.OOMAt
		}
	}

	// Act on an OOM only if it is both new (not already handled this lifetime)
	// and recent. An already-handled OOM whose LastTerminationState still
	// lingers, or one old enough to have survived a controller restart, must
	// not re-double memory or re-alert — fall through to usage-based tuning
	// instead of returning, so a scarred workload still gets tuned.
	oomKey := namespace + "/" + appName + "/" + container.Name
	rc.mu.Lock()
	isNewOOM := !oomAt.IsZero() && oomAt.After(rc.oomHandledAt[oomKey])
	rc.mu.Unlock()
	if isNewOOM && time.Since(oomAt) < oomActionableWindow {
		// Commit this mark only after the recommendation is saved, so failed
		// saves leave the OOM eligible for retry.
		oomMark = &pendingOOMMark{key: oomKey, at: oomAt}
		if container.Resources.Requests == nil {
			container.Resources.Requests = corev1.ResourceList{}
		}
		if container.Resources.Limits == nil {
			container.Resources.Limits = corev1.ResourceList{}
		}

		memReq := container.Resources.Requests[corev1.ResourceMemory]
		memLimit := container.Resources.Limits[corev1.ResourceMemory]
		// Use the larger of request or limit as the base
		base := memReq.Value()
		if memLimit.Value() > base {
			base = memLimit.Value()
		}
		if base == 0 {
			base = 128 * 1024 * 1024 // default 128Mi
		}

		cap := rc.oomCapBytes
		if cap == 0 {
			cap = defaultOOMCapBytes
		}

		newBytes := base * 2
		if newBytes > cap {
			newBytes = cap
		}

		oldVal := memReq.String()
		newQty := roundMemory(newBytes)

		// If already at cap, don't update — just alert
		if newQty.Value() <= base {
			entries = append(entries, ResourceLogEntry{
				Time:      now,
				App:       appName,
				Namespace: namespace,
				Action:    "OOMKilled at memory cap",
				From:      oldVal,
				To:        oldVal,
				Reason:    fmt.Sprintf("container was OOMKilled but already at cap (%s). Increase manually or check for memory leaks", newQty.String()),
			})
			return
		}

		container.Resources.Requests[corev1.ResourceMemory] = newQty
		container.Resources.Limits[corev1.ResourceMemory] = newQty
		entries = append(entries, ResourceLogEntry{
			Time:      now,
			App:       appName,
			Namespace: namespace,
			Action:    "doubled memory (OOMKilled)",
			From:      oldVal,
			To:        newQty.String(),
			Reason:    "container was OOMKilled: doubling memory",
		})
		return
	}

	// Past the OOM handling, drop synthetic OOM-only entries. They exist only to
	// drive the bump above; a non-actionable OOM (already handled or stale) falls
	// through to here, and their zero usage would otherwise pull a still
	// crash-looping workload down through the averaging below.
	podEntries = withoutSynthetic(podEntries)

	if len(podEntries) == 0 {
		return nil, nil
	}

	// Saturation override: if any pod is sitting at >= cpuSaturationPct of its
	// CPU limit, that's not transient warmup noise — the cgroup is the
	// bottleneck. Bump CPU now, before the 5-minute grace period and 3-tick
	// hysteresis would otherwise delay action by 8+ minutes (long enough that
	// HPA reacts first and never lets a single pod mature past grace).
	if cpuLimitMovable {
		if entry := rc.maybeBumpForSaturation(namespace, appName, container, podEntries, sustainSaturationFor); entry != nil {
			entries = append(entries, *entry)
			return
		}
	}

	// Filter out pods still in the startup grace period to avoid reacting
	// to transient CPU spikes during JVM class loading, JIT compilation, etc.
	var maturePods []podMetricsEntry
	for _, pe := range podEntries {
		if pe.Age >= startupGracePeriod {
			maturePods = append(maturePods, pe)
		}
	}
	if len(maturePods) == 0 {
		return nil, nil
	}

	// Calculate average usage across mature pods only
	var totalCPU, totalMem int64
	for _, pe := range maturePods {
		totalCPU += pe.CPUMillis
		totalMem += pe.MemoryBytes
	}
	avgCPU := totalCPU / int64(len(maturePods))
	avgMem := totalMem / int64(len(maturePods))

	wk := workloadKey{Namespace: namespace, Name: appName}
	rc.mu.Lock()
	rc.history[wk] = append(rc.history[wk], usageObservation{
		CPUMillis:   avgCPU,
		MemoryBytes: avgMem,
		// An actionable OOM returns earlier, so this path is always non-OOM.
		OOMKilled: false,
	})
	// Keep only last 3 observations
	if len(rc.history[wk]) > 3 {
		rc.history[wk] = rc.history[wk][len(rc.history[wk])-3:]
	}
	history := make([]usageObservation, len(rc.history[wk]))
	copy(history, rc.history[wk])
	rc.mu.Unlock()

	// Ensure resource maps are initialized
	if container.Resources.Requests == nil {
		container.Resources.Requests = corev1.ResourceList{}
	}
	if container.Resources.Limits == nil {
		container.Resources.Limits = corev1.ResourceList{}
	}

	// consistentHigh* checks every history entry, so once the window is full
	// an increase already needs three hot ticks. With fresh history (new
	// workload, controller restart) a single hot sample is enough — fine for
	// a stateless Deployment, but rolling a StatefulSet on one hot sample
	// kills whatever the database is doing (a restore, a bulk load), so those
	// need a second observation.
	minHotObservations := 1
	if sustainSaturationFor > 0 {
		minHotObservations = 2
	}

	// Memory adjustments (with hysteresis)
	if memReq, ok := container.Resources.Requests[corev1.ResourceMemory]; ok {
		reqBytes := memReq.Value()
		if reqBytes > 0 {
			usagePct := float64(avgMem) / float64(reqBytes) * 100

			if usagePct > 80 && len(history) >= minHotObservations && consistentHighMemory(history, reqBytes) {
				oldVal := memReq.String()
				newBytes := int64(math.Ceil(float64(reqBytes) * 1.5))
				newQty := roundMemory(newBytes)
				container.Resources.Requests[corev1.ResourceMemory] = newQty
				// Keep a burstable profile's higher limit; only raise the limit
				// when the request would otherwise exceed it. Collapsing the
				// limit to the request would strip a jvm workload of its
				// cold-start headroom.
				if curLim, ok := container.Resources.Limits[corev1.ResourceMemory]; !ok || newQty.Cmp(curLim) > 0 {
					container.Resources.Limits[corev1.ResourceMemory] = newQty
				}
				entries = append(entries, ResourceLogEntry{
					Time:      now,
					App:       appName,
					Namespace: namespace,
					Action:    "increased memory",
					From:      oldVal,
					To:        newQty.String(),
					Reason:    fmt.Sprintf("usage at %.0f%%", usagePct),
				})
			} else if usagePct < 20 && len(history) >= 3 && consistentLowMemory(history, reqBytes) && replicas >= 2 && !blockDecrease {
				profileMin := profileDefaults(objectLabels[labels.ResourceProfile])
				minQty := resource.MustParse(profileMin.memory)
				minBytes := minQty.Value()
				newBytes := int64(math.Ceil(float64(reqBytes) * 0.5))
				if newBytes < minBytes {
					newBytes = minBytes
				}
				newQty := roundMemory(newBytes)
				if newQty.Value() < reqBytes {
					oldVal := memReq.String()
					container.Resources.Requests[corev1.ResourceMemory] = newQty
					container.Resources.Limits[corev1.ResourceMemory] = newQty
					entries = append(entries, ResourceLogEntry{
						Time:      now,
						App:       appName,
						Namespace: namespace,
						Action:    "decreased memory",
						From:      oldVal,
						To:        newQty.String(),
						Reason:    fmt.Sprintf("usage at %.0f%% for 3+ checks", usagePct),
					})
				}
			}
		}
	}

	// CPU adjustments (with hysteresis)
	if cpuReq, ok := container.Resources.Requests[corev1.ResourceCPU]; ok {
		reqMillis := cpuReq.MilliValue()
		if reqMillis > 0 {
			usagePct := float64(avgCPU) / float64(reqMillis) * 100

			if usagePct > 80 && len(history) >= minHotObservations && consistentHighCPU(history, reqMillis) {
				oldVal := cpuReq.String()
				newMillis := int64(math.Ceil(float64(reqMillis) * 1.5))
				newQty := roundCPU(newMillis)
				container.Resources.Requests[corev1.ResourceCPU] = newQty
				// Preserve a higher CPU limit to retain headroom for startup.
				if curLim, ok := container.Resources.Limits[corev1.ResourceCPU]; !ok || newQty.Cmp(curLim) > 0 {
					container.Resources.Limits[corev1.ResourceCPU] = newQty
				}
				entries = append(entries, ResourceLogEntry{
					Time:      now,
					App:       appName,
					Namespace: namespace,
					Action:    "increased CPU",
					From:      oldVal,
					To:        newQty.String(),
					Reason:    fmt.Sprintf("usage at %.0f%%", usagePct),
				})
			} else if usagePct < 20 && len(history) >= 3 && consistentLowCPU(history, reqMillis) && replicas >= 2 && !blockDecrease {
				profileMin := profileDefaults(objectLabels[labels.ResourceProfile])
				minQty := resource.MustParse(profileMin.cpu)
				minMillis := minQty.MilliValue()
				newMillis := int64(math.Ceil(float64(reqMillis) * 0.5))
				if newMillis < minMillis {
					newMillis = minMillis
				}
				newQty := roundCPU(newMillis)
				if newQty.MilliValue() < reqMillis {
					oldVal := cpuReq.String()
					container.Resources.Requests[corev1.ResourceCPU] = newQty
					// Retain the profile's startup headroom as the request shrinks.
					limit := newQty
					if minLimit := resource.MustParse(profileMin.cpuLimit()); limit.Cmp(minLimit) < 0 {
						limit = minLimit
					}
					container.Resources.Limits[corev1.ResourceCPU] = limit
					entries = append(entries, ResourceLogEntry{
						Time:      now,
						App:       appName,
						Namespace: namespace,
						Action:    "decreased CPU",
						From:      oldVal,
						To:        newQty.String(),
						Reason:    fmt.Sprintf("usage at %.0f%% for 3+ checks", usagePct),
					})
				}
			}
		}
	}

	return
}

// cpuSaturationPct is the threshold at which CPU usage is treated as a hard
// signal that the cgroup is the bottleneck — not transient startup noise.
// At this level the controller bypasses the startup grace period and the
// 3-tick hysteresis and bumps CPU immediately.
const cpuSaturationPct = 95

// minTimeBetweenSaturationBumps prevents thrashing: a pod that just got
// bumped is given time to settle (and either drop below saturation or come
// back asking for more). Slightly less than the 60s tick interval so we can
// react on the next tick if the pod is still pinned.
const minTimeBetweenSaturationBumps = 50 * time.Second

// saturationWarmup excludes freshly started pods from the saturation peak.
// A booting workload (JVM class loading, mongod cache warmup) legitimately
// pins its CPU limit; bumping on that rolls the pod, whose replacement boots
// pinned again — a restart loop. A pod still pinned past this age is genuinely
// bottlenecked and the bump fires (still well inside the 5-minute
// startupGracePeriod the averaging path uses).
const saturationWarmup = 2 * time.Minute

// statefulSetSaturationWindow is how long a StatefulSet must stay pinned
// before the saturation bump fires. Rolling a StatefulSet kills whatever the
// database is doing (a restore, a bulk load), so one hot tick is never enough
// evidence — the window spans at least two 60s ticks.
const statefulSetSaturationWindow = 90 * time.Second

// maxSaturationGap bounds the time between two hot observations that still
// count as one continuous window. A larger gap means ticks went unobserved
// (metrics fetch failed, an OOM intervened), so "sustained" can't be
// affirmed and the window restarts. Slightly over two 60s ticks tolerates
// one missed tick.
const maxSaturationGap = 150 * time.Second

// pinnedWindow tracks a workload's continuous CPU-saturation observations.
type pinnedWindow struct {
	since   time.Time // first hot observation of the current window
	lastHot time.Time // most recent hot observation
}

func (rc *ResourceController) maybeBumpForSaturation(
	namespace, appName string,
	container *corev1.Container,
	podEntries []podMetricsEntry,
	sustainFor time.Duration,
) *ResourceLogEntry {
	if container.Resources.Limits == nil {
		return nil
	}
	cpuLim, ok := container.Resources.Limits[corev1.ResourceCPU]
	if !ok {
		return nil
	}
	limMillis := cpuLim.MilliValue()
	if limMillis == 0 {
		return nil
	}

	// Use the highest-pressure pod, not the average. If even one replica is
	// pinned, the per-pod ceiling is too low. Pods still inside the warmup
	// window don't count: their boot pinning is expected and transient.
	var peakMillis int64
	for _, pe := range podEntries {
		if pe.Age < saturationWarmup {
			continue
		}
		if pe.CPUMillis > peakMillis {
			peakMillis = pe.CPUMillis
		}
	}

	key := namespace + "/" + appName
	usagePct := float64(peakMillis) / float64(limMillis) * 100
	if peakMillis == 0 || usagePct < cpuSaturationPct {
		rc.mu.Lock()
		delete(rc.cpuPinned, key)
		rc.mu.Unlock()
		return nil
	}

	// Workloads that must sustain saturation (StatefulSets) only bump once
	// they have stayed pinned for the whole window. The window must be
	// gap-free: a stretch with no hot observation (metrics outage, an early
	// return elsewhere in the tick) breaks continuity and restarts it.
	now := time.Now()
	rc.mu.Lock()
	w, pinned := rc.cpuPinned[key]
	if !pinned || now.Sub(w.lastHot) > maxSaturationGap {
		w.since = now
	}
	w.lastHot = now
	rc.cpuPinned[key] = w
	sustained := now.Sub(w.since) >= sustainFor
	rc.mu.Unlock()
	if !sustained {
		return nil
	}

	// Don't double-bump in quick succession.
	if rc.recentlyChanged(namespace, appName, minTimeBetweenSaturationBumps) {
		return nil
	}

	oldVal := cpuLim.String()
	newMillis := int64(math.Ceil(float64(limMillis) * 1.5))
	newQty := roundCPU(newMillis)
	if newQty.MilliValue() <= limMillis {
		return nil
	}

	if container.Resources.Requests == nil {
		container.Resources.Requests = corev1.ResourceList{}
	}
	// Bump the limit, but keep request unchanged so we don't suddenly
	// reserve a full core on the node. This is the burstable mode the
	// jvm profile uses by default.
	container.Resources.Limits[corev1.ResourceCPU] = newQty
	if reqQty, ok := container.Resources.Requests[corev1.ResourceCPU]; !ok || reqQty.MilliValue() == 0 {
		// No request set — fall back to mirroring limit.
		container.Resources.Requests[corev1.ResourceCPU] = newQty
	}

	// The bump restarts the pinned window: a further bump needs fresh
	// sustained evidence at the new, higher limit.
	rc.mu.Lock()
	delete(rc.cpuPinned, key)
	rc.mu.Unlock()

	return &ResourceLogEntry{
		Time:      time.Now().UTC().Format(time.RFC3339),
		App:       appName,
		Namespace: namespace,
		Action:    "increased CPU (saturated)",
		From:      oldVal,
		To:        newQty.String(),
		Reason:    fmt.Sprintf("pod at %.0f%% of CPU limit, bypassing startup grace", usagePct),
	}
}

// recentlyChanged reports whether the controller recorded a change or
// repeated a pending proposal for this app within the given interval.
func (rc *ResourceController) recentlyChanged(namespace, appName string, within time.Duration) bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return time.Since(rc.proposedAt[namespace+"/"+appName]) < within
}

func consistentHighMemory(history []usageObservation, reqBytes int64) bool {
	for _, obs := range history {
		if float64(obs.MemoryBytes)/float64(reqBytes)*100 <= 80 {
			return false
		}
	}
	return true
}

func consistentLowMemory(history []usageObservation, reqBytes int64) bool {
	for _, obs := range history {
		if float64(obs.MemoryBytes)/float64(reqBytes)*100 >= 20 {
			return false
		}
	}
	return true
}

func consistentHighCPU(history []usageObservation, reqMillis int64) bool {
	for _, obs := range history {
		if float64(obs.CPUMillis)/float64(reqMillis)*100 <= 80 {
			return false
		}
	}
	return true
}

func consistentLowCPU(history []usageObservation, reqMillis int64) bool {
	for _, obs := range history {
		if float64(obs.CPUMillis)/float64(reqMillis)*100 >= 20 {
			return false
		}
	}
	return true
}

// roundMemory rounds bytes up to the nearest 64Mi.
func roundMemory(bytes int64) resource.Quantity {
	mib := int64(64 * 1024 * 1024)
	rounded := ((bytes + mib - 1) / mib) * mib
	return *resource.NewQuantity(rounded, resource.BinarySI)
}

// roundCPU rounds millicores up to the nearest 50m.
func roundCPU(millis int64) resource.Quantity {
	rounded := ((millis + 49) / 50) * 50
	return *resource.NewMilliQuantity(rounded, resource.DecimalSI)
}

type profileDefaults_ struct {
	name        string
	cpu         string
	minCPULimit string
	memory      string
}

func (p profileDefaults_) cpuLimit() string {
	if p.minCPULimit != "" {
		return p.minCPULimit
	}
	return p.cpu
}

func profileDefaults(profile string) profileDefaults_ {
	switch strings.ToLower(profile) {
	case "lightweight":
		return profileDefaults_{name: "lightweight", cpu: "50m", memory: "64Mi"}
	case "standard":
		return profileDefaults_{name: "standard", cpu: "100m", memory: "128Mi"}
	case "compute-heavy":
		return profileDefaults_{name: "compute-heavy", cpu: "500m", memory: "256Mi"}
	case "memory-heavy":
		return profileDefaults_{name: "memory-heavy", cpu: "100m", memory: "512Mi"}
	case "jvm":
		// Separate floors let the request shrink while retaining CPU headroom for startup.
		return profileDefaults_{name: "jvm", cpu: "100m", minCPULimit: "500m", memory: "2Gi"}
	case "database":
		return profileDefaults_{name: "database", cpu: "500m", memory: "1Gi"}
	default:
		return profileDefaults_{name: "standard", cpu: "100m", memory: "128Mi"}
	}
}

func (rc *ResourceController) appendLogEntries(ctx context.Context, newEntries []ResourceLogEntry) {
	cm, err := rc.client.CoreV1().ConfigMaps(modeConfigMapNamespace).Get(ctx, resourceLogConfigMap, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		data, _ := json.Marshal(newEntries)
		cm = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      resourceLogConfigMap,
				Namespace: modeConfigMapNamespace,
				Labels: map[string]string{
					"app.kubernetes.io/managed-by": "kipper",
				},
			},
			Data: map[string]string{"entries": string(data)},
		}
		if _, err := rc.client.CoreV1().ConfigMaps(modeConfigMapNamespace).Create(ctx, cm, metav1.CreateOptions{}); err != nil {
			log.Printf("resource controller: failed to create resource log: %v", err)
		}
		return
	}
	if err != nil {
		log.Printf("resource controller: failed to read resource log: %v", err)
		return
	}

	var existing []ResourceLogEntry
	if logData, ok := cm.Data["entries"]; ok {
		_ = json.Unmarshal([]byte(logData), &existing)
	}

	existing = append(existing, newEntries...)
	if len(existing) > maxLogEntries {
		existing = existing[len(existing)-maxLogEntries:]
	}

	data, _ := json.Marshal(existing)
	if cm.Data == nil {
		cm.Data = make(map[string]string)
	}
	cm.Data["entries"] = string(data)

	if _, err := rc.client.CoreV1().ConfigMaps(modeConfigMapNamespace).Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
		log.Printf("resource controller: failed to update resource log: %v", err)
	}
}

// checkPodProblems checks Kipper workload pods for image pull failures and
// non-OOM crash loops. OOM-only crash loops use the memory adjustment path.
// Image pull and crash-loop alerts are limited to once per workload per hour
// to avoid alert storms. Read-only volume diagnoses have separate deduplication
// so a recent crash-loop alert cannot delay a new diagnosis.
func (rc *ResourceController) checkPodProblems(ctx context.Context) []alertBatch {
	pods, err := rc.client.CoreV1().Pods("").List(ctx, metav1.ListOptions{
		LabelSelector: labels.WorkloadPodSelector,
	})
	if err != nil {
		return nil
	}

	rc.mu.Lock()
	defer rc.mu.Unlock()

	cooldown := crashLoopCooldown
	evidence := rc.evidenceBudget()
	defer func() { rc.evidenceOwed = evidence.carry() }()
	now := time.Now()
	rc.recordRestartsLocked(pods.Items, now)
	nowStr := now.UTC().Format(time.RFC3339)
	var batches []alertBatch

	// One observation per workload per tick, not one per pod.
	//
	// The episode is keyed by workload, so a Deployment's replicas all write to
	// the same state. Left per-pod, two failing replicas each raised the first
	// alert and each committed a whole episode over the other's, and two healthy
	// replicas with unrelated lifetime restart counts took turns failing each
	// other's cleanliness check, zeroing the recovery clock every tick so ten
	// clean minutes could never elapse.
	for _, obs := range observeWorkloads(pods.Items) {
		key := obs.key
		if namespace, rest, _ := strings.Cut(key, "/"); rc.appStoppedLocked(namespace + "/" + strings.SplitN(rest, "/", 2)[0]) {
			continue
		}

		if obs.waiting == "" {
			if b, ok := rc.observeCrashLoopRecovery(key, obs, now, nowStr); ok {
				batches = append(batches, b)
			}
			continue
		}

		// Waiting means the container is not running clean, whatever the
		// reason. An episode already open has its recovery run restarted
		// here; CrashLoopBackOff sets its own state below.
		if obs.waiting != "CrashLoopBackOff" {
			rc.holdEpisode(key, now)
		}

		// A pull failure and a crash loop are independent, so both are
		// considered rather than whichever one the reduction called the
		// workload's reason.
		if len(obs.pulling) > 0 {
			if last, seen := rc.imagePullAlerted[key]; !seen || now.Sub(last) >= cooldown {
				pod, cs := obs.pulling[0].pod, obs.pulling[0].status
				batches = append(batches, alertBatch{
					entry: ResourceLogEntry{
						Time:      nowStr,
						App:       pod.Labels["app"],
						Namespace: pod.Namespace,
						Action:    "ImagePullBackOff",
						Reason:    fmt.Sprintf("container %q cannot pull image: registry credentials may be expired", cs.Name),
					},
					marks: []pendingMark{{dst: rc.imagePullAlerted, key: key, at: now}},
				})
			}
		}

		if len(obs.failing) > 0 {
			// The OOM path already bumps memory for OOM crash loops;
			// alerting here too would double-count them. Every failing replica
			// has to be OOM for that: one replica failing for its own reason
			// still deserves an alert.
			if obs.oomOnly() {
				// Alerted through the memory path, but still a crash loop:
				// an episode already open must not read as recovered when
				// the container comes back, nor age out of the sweep.
				rc.holdEpisode(key, now)
				continue
			}
			// The hourly floor applies to the crash-loop alert, which repeats
			// the same sentence, and not to the read-only diagnosis, which is
			// a different failure with a recovery behind it. A volume that
			// goes read-only a minute after the last alert would otherwise
			// wait out the hour.
			//
			// Saying it once is readOnlySeen's job, so lifting the floor here
			// cannot storm.
			if last, seen := rc.crashLoopAlerted[key]; seen && now.Sub(last) < cooldown {
				if b, ok := rc.readOnlyAlert(ctx, evidence, key, obs, now, nowStr); ok {
					batches = append(batches, b)
					continue
				}
				rc.touchEpisode(key, obs, now)
				continue
			}
			if b, ok := rc.crashLoopAlert(ctx, evidence, key, obs, now, nowStr); ok {
				batches = append(batches, b)
			}
		}
	}

	return batches
}

// checkNodeReady prepares cooldown-limited alerts for unready or fenced nodes.
// Storing an all-clear resets the cooldown for the next outage. Service lookups
// run outside the lock only for alerts that are due. An empty list may indicate
// a failed read, so it leaves alert state intact.
func (rc *ResourceController) checkNodeReady(ctx context.Context, nodes []corev1.Node) []alertBatch {
	if len(nodes) == 0 {
		return nil
	}
	now := time.Now()
	nowStr := now.UTC().Format(time.RFC3339)
	var due []*corev1.Node
	var batches []alertBatch
	present := make(map[string]bool, len(nodes))
	rc.mu.Lock()
	for i := range nodes {
		node := &nodes[i]
		present[node.Name] = true
		last, alerted := rc.nodeReadyAlerted[node.Name]
		if alerted && node.CreationTimestamp.After(last) {
			// The alert was about an earlier node with the same name.
			delete(rc.nodeReadyAlerted, node.Name)
			alerted = false
		}
		if stranded.Ready(node) {
			if alerted {
				batches = append(batches, alertBatch{
					entry: ResourceLogEntry{
						Time:      nowStr,
						App:       "cluster",
						Namespace: handlers.NodeAlertNamespace,
						Action:    nodeDownAction + resolvedSuffix,
						Reason:    fmt.Sprintf("node %q is Ready again", node.Name),
						Severity:  "info",
					},
					marks: []pendingMark{{dst: rc.nodeReadyAlerted, key: node.Name, del: true}},
				})
			}
			continue
		}
		if alerted && now.Sub(last) < nodeAlertCooldown {
			continue
		}
		due = append(due, node)
	}
	for name := range rc.nodeReadyAlerted {
		if !present[name] {
			delete(rc.nodeReadyAlerted, name)
		}
	}
	rc.mu.Unlock()

	for _, node := range due {
		batches = append(batches, alertBatch{
			entry: ResourceLogEntry{
				Time:      nowStr,
				App:       "cluster",
				Namespace: handlers.NodeAlertNamespace,
				Action:    nodeDownAction,
				Reason:    rc.nodeDownReason(ctx, node),
				Severity:  "critical",
			},
			marks: []pendingMark{{dst: rc.nodeReadyAlerted, key: node.Name, at: now}},
		})
	}
	return batches
}

// checkFailedJobs reports each failed Kipper-managed Job once, including app
// builds, one-off Jobs and CronJob runs. After a restart, it treats failures
// older than the oldest alert in a full store as already reported.
func (rc *ResourceController) checkFailedJobs(ctx context.Context) []alertBatch {
	jobs, err := rc.client.BatchV1().Jobs("").List(ctx, metav1.ListOptions{
		LabelSelector: labels.KipperManagedSelector,
	})
	if err != nil {
		return nil
	}

	now := time.Now()
	present := make(map[string]bool, len(jobs.Items))
	var due []alertEpisode
	rc.mu.Lock()
	for i := range jobs.Items {
		job := &jobs.Items[i]
		failedAt, failed := jobFailedAt(job)
		if !failed {
			continue
		}
		// Key on the Job UID, not its name: a build Job is deleted and
		// recreated with the same name per commit, and keying on name would
		// suppress the alert for a genuinely new failed run.
		key := string(job.UID)
		present[key] = true
		if _, seen := rc.jobFailAlerted[key]; seen || failedAt.Before(rc.evictedBefore) {
			continue
		}
		due = append(due, alertEpisode{since: failedAt, batch: alertBatch{
			entry: ResourceLogEntry{
				Time:      now.UTC().Format(time.RFC3339),
				App:       job.Labels["app"],
				Namespace: job.Namespace,
				Action:    jobFailedAction,
				Reason:    fmt.Sprintf("job %q failed. Check its logs", job.Name),
				Severity:  "warning",
			},
			marks: []pendingMark{{dst: rc.jobFailAlerted, key: key, at: now}},
		}})
	}
	for key := range rc.jobFailAlerted {
		if !present[key] {
			delete(rc.jobFailAlerted, key)
		}
	}
	rc.mu.Unlock()
	return rc.unstoredEpisodes(ctx, due)
}

// jobFailedAt returns the transition time of a true JobFailed condition and
// whether one exists.
func jobFailedAt(job *batchv1.Job) (time.Time, bool) {
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			return c.LastTransitionTime.Time, true
		}
	}
	return time.Time{}, false
}

// checkStuckRollouts requires a complete deployment list to detect deletions.
// It limits ProgressDeadlineExceeded alerts by cooldown and calls explain
// outside the lock only for alerts that are due. Progress resets the cooldown,
// but an all-clear waits for completion with nonzero replicas. Stopping,
// deleting or replacing the app discards its pending all-clear.
func (rc *ResourceController) checkStuckRollouts(deployments []appsv1.Deployment, explain func(*appsv1.Deployment) string) []alertBatch {
	now := time.Now()
	nowStr := now.UTC().Format(time.RFC3339)
	var due []*appsv1.Deployment
	var batches []alertBatch
	present := make(map[string]bool, len(deployments))
	rc.mu.Lock()
	for i := range deployments {
		d := &deployments[i]
		key := d.Namespace + "/" + d.Name
		present[key] = true
		if deploymentStopped(d) || rc.appStoppedLocked(d.Namespace+"/"+appNameOf(d)) {
			delete(rc.rolloutAlerted, key)
			delete(rc.rolloutOpen, key)
			continue
		}
		if at, open := rc.rolloutOpen[key]; open && replacedSince(d, at) {
			delete(rc.rolloutAlerted, key)
			delete(rc.rolloutOpen, key)
		}
		if rollout.Failed(d) {
			if last, seen := rc.rolloutAlerted[key]; !seen || now.Sub(last) >= rolloutAlertCooldown {
				due = append(due, d)
			}
			continue
		}
		delete(rc.rolloutAlerted, key)
		if _, open := rc.rolloutOpen[key]; !open || !rollout.Finished(d) || (d.Spec.Replicas != nil && *d.Spec.Replicas == 0) {
			continue
		}
		batches = append(batches, alertBatch{
			entry: ResourceLogEntry{
				Time:      nowStr,
				App:       d.Labels["app"],
				Namespace: d.Namespace,
				Action:    rolloutStuckAction + resolvedSuffix,
				Reason:    fmt.Sprintf("deployment %q finished rolling out", d.Name),
				Severity:  "info",
			},
			marks: []pendingMark{{dst: rc.rolloutOpen, key: key, del: true}},
		})
	}
	for key := range rc.rolloutOpen {
		if !present[key] {
			delete(rc.rolloutOpen, key)
		}
	}
	rc.mu.Unlock()

	for _, d := range due {
		key := d.Namespace + "/" + d.Name
		batches = append(batches, alertBatch{
			entry: ResourceLogEntry{
				Time:      nowStr,
				App:       d.Labels["app"],
				Namespace: d.Namespace,
				Action:    rolloutStuckAction,
				Reason:    fmt.Sprintf("deployment %q did not roll out within its progress deadline. %s", d.Name, explain(d)),
				Severity:  "warning",
			},
			marks: []pendingMark{{dst: rc.rolloutAlerted, key: key, at: now}, {dst: rc.rolloutOpen, key: key, at: now}},
		})
	}
	return batches
}

// replacedSince reports whether the Deployment was created or the app stopped
// after the alert.
func replacedSince(d *appsv1.Deployment, at time.Time) bool {
	if d.CreationTimestamp.After(at) {
		return true
	}
	stopped, err := time.Parse(time.RFC3339, d.Annotations[labels.AnnoLastStop])
	return err == nil && stopped.After(at)
}

// explainStuckRollout uses the newest pods to explain a stalled rollout,
// falling back to the Deployment condition if it cannot read them.
func (rc *ResourceController) explainStuckRollout(ctx context.Context) func(*appsv1.Deployment) string {
	return func(d *appsv1.Deployment) string {
		// Estimate the startup timeout from the progress deadline. For Apps
		// with a startup timeout below five minutes, this overestimates it.
		budget := 5 * time.Minute
		if d.Spec.ProgressDeadlineSeconds != nil {
			budget = max(time.Duration(*d.Spec.ProgressDeadlineSeconds)*time.Second-5*time.Minute, time.Minute)
		}
		if rc.client == nil || d.Spec.Selector == nil {
			return rollout.Message(d)
		}
		selector := metav1.FormatLabelSelector(d.Spec.Selector)
		sets, err := rc.client.AppsV1().ReplicaSets(d.Namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err != nil {
			return rollout.Message(d)
		}
		pods, err := rc.client.CoreV1().Pods(d.Namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err != nil {
			return rollout.Message(d)
		}
		newPods := rollout.PodsOf(rollout.NewestReplicaSet(d, sets.Items), pods.Items)
		_, message := rollout.Explain(d, newPods, budget, time.Now())
		return message
	}
}

func (rc *ResourceController) createAlerts(ctx context.Context, entries []ResourceLogEntry) error {
	if len(entries) == 0 {
		return nil
	}
	alerts := make([]handlers.Alert, 0, len(entries))
	for i, entry := range entries {
		severity := entry.Severity
		if severity == "" {
			severity = alertSeverity(entry.Action)
		}
		// Only append the "(from → to)" transition when there is one. Failure
		// alerts (image pull, crash loop, node not ready, job failed, stuck
		// rollout) carry no from/to and would otherwise render "( → )".
		action := entry.Action
		if !strings.Contains(entry.Action, "→") && (entry.From != "" || entry.To != "") {
			action = fmt.Sprintf("%s (%s → %s)", entry.Action, entry.From, entry.To)
		}
		alerts = append(alerts, handlers.Alert{
			ID:        fmt.Sprintf("%s-%s-%d-%d", entry.Namespace, entry.App, time.Now().UnixNano(), i),
			Time:      entry.Time,
			App:       entry.App,
			Namespace: entry.Namespace,
			Action:    action,
			Severity:  severity,
			Reason:    entry.Reason,
		})
	}
	// Batch these alerts into one write with conflict retries to reduce API calls.
	return handlers.AddAlerts(ctx, rc.client, alerts)
}

func alertSeverity(action string) string {
	switch {
	case strings.Contains(action, "OOM"), strings.Contains(action, "doubled memory"):
		return "critical"
	case strings.Contains(action, "stuck"), strings.Contains(action, "increased"), strings.Contains(action, "ImagePullBackOff"), strings.Contains(action, "CrashLoopBackOff"):
		return "warning"
	default:
		return "info"
	}
}

// marksOf flattens a batch's state changes. Tests use it to assert what a check
// would commit; the tick commits through commitBatches instead, which keeps
// each mark with the alert that earns it.
func marksOf(batches []alertBatch) []pendingMark {
	var marks []pendingMark
	for _, b := range batches {
		marks = append(marks, b.marks...)
	}
	return marks
}
