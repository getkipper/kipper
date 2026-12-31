package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/getkipper/kipper/controller/pkg/labels"
)

func rolloutOf(status corev1.ConditionStatus, reason string, updated int32) appsv1.Deployment {
	replicas := int32(1)
	return appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop", Labels: map[string]string{"app": "web"},
			CreationTimestamp: metav1.NewTime(time.Now().Add(-24 * time.Hour))},
		Spec: appsv1.DeploymentSpec{Replicas: &replicas},
		Status: appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: updated, ReadyReplicas: updated, AvailableReplicas: updated, UnavailableReplicas: 1 - updated,
			Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: status, Reason: reason}}},
	}
}

func stuckRollout() appsv1.Deployment {
	return rolloutOf(corev1.ConditionFalse, "ProgressDeadlineExceeded", 0)
}

func finishedRollout() appsv1.Deployment {
	return rolloutOf(corev1.ConditionTrue, "NewReplicaSetAvailable", 1)
}

func rolloutPass(t *testing.T, rc *ResourceController, deployments ...appsv1.Deployment) []ResourceLogEntry {
	t.Helper()
	rc.restoreAlerted(context.Background())
	rc.forgetStoppedApps(context.Background(), deployments)
	return storeAndCommit(t, rc, rc.checkStuckRollouts(deployments, func(*appsv1.Deployment) string { return "A new pod cannot start." }))
}

func TestStuckRolloutResolvesOnce(t *testing.T) {
	for _, restarted := range []bool{false, true} {
		client := fake.NewClientset()
		rc := NewResourceController(client, nil)
		require.Len(t, rolloutPass(t, rc, stuckRollout()), 1)
		if restarted {
			rc = NewResourceController(client, nil)
			assert.Empty(t, rolloutPass(t, rc, stuckRollout()), "the cooldown survives a restart")
		}
		assert.Empty(t, rolloutPass(t, rc, rolloutOf(corev1.ConditionTrue, "ReplicaSetUpdated", 0)), "a rollout that moves again is not finished")
		got := rolloutPass(t, rc, finishedRollout())
		require.Len(t, got, 1, "restarted: %v", restarted)
		assert.Equal(t, ResourceLogEntry{Time: got[0].Time, App: "web", Namespace: "shop", Action: "rollout stuck resolved", Severity: "info",
			Reason: `deployment "web" finished rolling out`}, got[0])
		assert.Empty(t, rolloutPass(t, rc, finishedRollout()))
		assert.Empty(t, rolloutPass(t, NewResourceController(client, nil), finishedRollout()))
	}
	assert.Empty(t, rolloutPass(t, NewResourceController(fake.NewClientset(), nil), finishedRollout()), "a rollout that never alerted")
}

func TestStoppedDeletedOrReplacedRolloutIsNotResolved(t *testing.T) {
	stopped := finishedRollout()
	markStopped(&stopped)
	zero := int32(0)
	scaledDown := finishedRollout()
	scaledDown.Spec.Replicas = &zero
	scaledDown.Status = appsv1.DeploymentStatus{Conditions: scaledDown.Status.Conditions}
	restartedApp := finishedRollout()
	restartedApp.Annotations = map[string]string{labels.AnnoLastStop: time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)}
	recreated := finishedRollout()
	recreated.CreationTimestamp = metav1.NewTime(time.Now().Add(time.Minute))
	for name, after := range map[string][]appsv1.Deployment{
		"stopped":                    {stopped},
		"deleted":                    nil,
		"scaled to zero":             {scaledDown},
		"stopped and started again":  {restartedApp},
		"deleted and deployed again": {recreated},
	} {
		for _, restarted := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				client := fake.NewClientset()
				rc := NewResourceController(client, nil)
				require.Len(t, rolloutPass(t, rc, stuckRollout()), 1)
				if restarted {
					rc = NewResourceController(client, nil)
				}
				assert.Empty(t, rolloutPass(t, rc, after...))
				if name != "scaled to zero" {
					assert.Empty(t, rolloutPass(t, rc, finishedRollout()), "the problem is forgotten")
				}
			})
		}
	}
}

func readyNode(status corev1.ConditionStatus) []corev1.Node {
	return []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "worker-1"},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}}}}
}

func nodePass(t *testing.T, rc *ResourceController, nodes []corev1.Node) []ResourceLogEntry {
	t.Helper()
	rc.restoreAlerted(context.Background())
	return storeAndCommit(t, rc, rc.checkNodeReady(context.Background(), nodes))
}

func TestNodeResolvesOnceWhenItIsReadyAgain(t *testing.T) {
	for _, restarted := range []bool{false, true} {
		client := fake.NewClientset()
		rc := NewResourceController(client, nil)
		require.Len(t, nodePass(t, rc, readyNode(corev1.ConditionFalse)), 1)
		if restarted {
			rc = NewResourceController(client, nil)
		}
		assert.Empty(t, nodePass(t, rc, nil), "an unreadable node list says nothing")
		got := nodePass(t, rc, readyNode(corev1.ConditionTrue))
		require.Len(t, got, 1, "restarted: %v", restarted)
		assert.Equal(t, ResourceLogEntry{Time: got[0].Time, App: "cluster", Namespace: "kube-system", Action: "node NotReady resolved", Severity: "info",
			Reason: `node "worker-1" is Ready again`}, got[0])
		assert.Empty(t, nodePass(t, rc, readyNode(corev1.ConditionTrue)))
		assert.Empty(t, nodePass(t, NewResourceController(client, nil), readyNode(corev1.ConditionTrue)))
		require.Len(t, nodePass(t, rc, readyNode(corev1.ConditionFalse)), 1, "the next outage alerts at once")
	}
	assert.Empty(t, nodePass(t, NewResourceController(fake.NewClientset(), nil), readyNode(corev1.ConditionTrue)), "a node that never alerted")
}

func TestAnUnstoredResolutionIsSentAgain(t *testing.T) {
	rc := NewResourceController(fake.NewClientset(), nil)
	require.Len(t, nodePass(t, rc, readyNode(corev1.ConditionFalse)), 1)
	require.Len(t, rc.checkNodeReady(context.Background(), readyNode(corev1.ConditionTrue)), 1)
	assert.Len(t, nodePass(t, rc, readyNode(corev1.ConditionTrue)), 1)
}

// TestANewLeadershipTermStartsFromTheStoredAlerts guards against repeating an
// all-clear sent by another leader while this pod lacked the lease.
func TestANewLeadershipTermStartsFromTheStoredAlerts(t *testing.T) {
	client := fake.NewClientset()
	first, second := NewResourceController(client, nil), NewResourceController(client, nil)
	require.Len(t, nodePass(t, first, readyNode(corev1.ConditionFalse)), 1)
	require.Len(t, nodePass(t, second, readyNode(corev1.ConditionTrue)), 1)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	first.Run(canceled)
	assert.Empty(t, nodePass(t, first, readyNode(corev1.ConditionTrue)))
}

func TestRestoreIsRetriedAfterAFailedRead(t *testing.T) {
	client := fake.NewClientset()
	require.Len(t, nodePass(t, NewResourceController(client, nil), readyNode(corev1.ConditionFalse)), 1)
	fail := true
	client.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return fail, nil, assert.AnError
	})
	rc := NewResourceController(client, nil)
	rc.restoreAlerted(context.Background())
	fail = false
	assert.Len(t, nodePass(t, rc, readyNode(corev1.ConditionTrue)), 1)
}

func failedJobAt(uid string, at time.Time) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "import-" + uid, Namespace: "shop", UID: types.UID(uid), Labels: map[string]string{"app.kubernetes.io/managed-by": "kipper", "app": "import"}},
		Status:     batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(at)}}},
	}
}

func jobPass(t *testing.T, rc *ResourceController) []ResourceLogEntry {
	t.Helper()
	rc.restoreAlerted(context.Background())
	return storeAndCommit(t, rc, rc.checkFailedJobs(context.Background()))
}

func TestFailedJobIsNotRepeatedAfterARestart(t *testing.T) {
	client := fake.NewClientset(failedJobAt("old", time.Now().Add(-time.Hour)))
	require.Len(t, jobPass(t, NewResourceController(client, nil)), 1)

	_, err := client.BatchV1().Jobs("shop").Create(context.Background(), failedJobAt("new", time.Now().Add(-time.Minute)), metav1.CreateOptions{})
	require.NoError(t, err)
	rc := NewResourceController(client, nil)
	got := jobPass(t, rc)
	require.Len(t, got, 1, "only the job that failed while console-api was down")
	assert.Contains(t, got[0].Reason, "import-new")
	for key := range rc.jobFailAlerted {
		rc.jobFailAlerted[key] = time.Now().Add(-48 * time.Hour)
	}
	rc.pruneAlertState()
	assert.Empty(t, jobPass(t, rc), "a failed job is reported once, however long it stays")
}

func TestFailedJobWhoseAlertLeftTheStoreIsNotRepeatedAfterARestart(t *testing.T) {
	client := fake.NewClientset(failedJobAt("old", time.Now().Add(-time.Hour)))
	require.Len(t, jobPass(t, NewResourceController(client, nil)), 1)
	fillStore(t, client, time.Now().Add(-time.Minute))
	assert.Empty(t, jobPass(t, NewResourceController(client, nil)))
}

func storeAlertsAt(t *testing.T, client kubernetes.Interface, at time.Time, entries ...ResourceLogEntry) {
	t.Helper()
	for i := range entries {
		entries[i].Time = at.UTC().Format(time.RFC3339)
	}
	require.NoError(t, NewResourceController(client, nil).createAlerts(context.Background(), entries))
}

var (
	storedNodeAlert    = ResourceLogEntry{App: "cluster", Namespace: "system", Action: "node NotReady", Reason: `node "worker-1" is not Ready`, Severity: "critical"}
	storedRolloutAlert = ResourceLogEntry{App: "web", Namespace: "shop", Action: "rollout stuck", Reason: `deployment "web" did not roll out`, Severity: "warning"}
)

func TestOldStoredProblemsGetNoAllClear(t *testing.T) {
	for _, tc := range []struct {
		age  time.Duration
		want int
	}{{20 * time.Hour, 1}, {25 * time.Hour, 0}} {
		client := fake.NewClientset()
		storeAlertsAt(t, client, time.Now().Add(-tc.age), storedNodeAlert, storedRolloutAlert)
		assert.Len(t, nodePass(t, NewResourceController(client, nil), readyNode(corev1.ConditionTrue)), tc.want, "node alert %s old", tc.age)
		assert.Len(t, rolloutPass(t, NewResourceController(client, nil), finishedRollout()), tc.want, "rollout alert %s old", tc.age)
	}
}

func TestANodeThatReplacedAnAlertedOneIsNotResolved(t *testing.T) {
	client := fake.NewClientset()
	storeAlertsAt(t, client, time.Now().Add(-time.Hour), storedNodeAlert)
	replacement := readyNode(corev1.ConditionTrue)
	replacement[0].CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Minute))
	assert.Empty(t, nodePass(t, NewResourceController(client, nil), replacement))

	replacement[0].Status = readyNode(corev1.ConditionFalse)[0].Status
	storeAlertsAt(t, client, time.Now().Add(-10*time.Minute), storedNodeAlert)
	assert.Len(t, nodePass(t, NewResourceController(client, nil), replacement), 1, "the cooldown belongs to the old node")
}

func TestMalformedStoredAlertsDoNotSilenceTheChecks(t *testing.T) {
	client := fake.NewClientset(failedJobAt("old", time.Now().Add(-time.Hour)),
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "kipper-alerts", Namespace: "kipper-system"}, Data: map[string]string{"alerts": "[{"}})
	rc := NewResourceController(client, nil)
	assert.True(t, rc.restoreAlerted(context.Background()))
	assert.Len(t, jobPass(t, rc), 1)
}
