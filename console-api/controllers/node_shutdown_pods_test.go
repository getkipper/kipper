package controllers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestNodeShutdownPodCleanerRemovesOnlyReplacedPods(t *testing.T) {
	pod := func(name, owner string, phase corev1.PodPhase, message string) *corev1.Pod {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "shop", UID: types.UID(name)},
			Status:     corev1.PodStatus{Phase: phase},
		}
		if owner != "" {
			p.OwnerReferences = []metav1.OwnerReference{{Kind: owner, Name: "web", Controller: ptr.To(true)}}
		}
		if message != "" {
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: corev1.PodReasonTerminationByKubelet, Message: message}}
		}
		return p
	}
	refused := pod("refused", "ReplicaSet", corev1.PodFailed, "")
	refused.Status.Reason = "NodeShutdown"
	c := fake.NewClientBuilder().WithObjects(
		refused,
		pod("shutdown-failed", "ReplicaSet", corev1.PodFailed, nodeShutdownMessage),
		pod("shutdown-completed", "ReplicaSet", corev1.PodSucceeded, nodeShutdownMessage),
		pod("running", "ReplicaSet", corev1.PodRunning, nodeShutdownMessage),
		pod("evicted", "ReplicaSet", corev1.PodFailed, "The node was low on resource: ephemeral-storage."),
		pod("crashed", "ReplicaSet", corev1.PodFailed, ""),
		pod("job", "Job", corev1.PodFailed, nodeShutdownMessage),
		pod("holder", "", corev1.PodFailed, nodeShutdownMessage),
	).WithIndex(&corev1.Pod{}, "status.phase", func(o crclient.Object) []string {
		return []string{string(o.(*corev1.Pod).Status.Phase)}
	}).Build()

	(&NodeShutdownPodCleaner{Client: c, Reader: c}).clean(context.Background())

	var left corev1.PodList
	require.NoError(t, c.List(context.Background(), &left))
	var names []string
	for _, p := range left.Items {
		names = append(names, p.Name)
	}
	assert.ElementsMatch(t, []string{"running", "evicted", "crashed", "job", "holder"}, names)
}
