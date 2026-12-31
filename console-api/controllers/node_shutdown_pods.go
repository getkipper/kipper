package controllers

import (
	"context"
	"log"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const nodeShutdownPodInterval = 10 * time.Minute

// nodeShutdownMessage distinguishes shutdowns from evictions and preemptions
// that share the same disruption reason.
const nodeShutdownMessage = "Pod was terminated in response to imminent node shutdown."

// NodeShutdownPodCleaner deletes ReplicaSet pods in the Failed or Succeeded
// phase that the kubelet terminated or rejected during shutdown. It checks
// ownership without waiting for a replacement. Kubernetes retains up to 12,500
// terminated pods by default, so old failures can linger in app status.
// Use a direct API reader to query pod phases outside the controller cache.
type NodeShutdownPodCleaner struct {
	Client client.Client
	Reader client.Reader
}

// Start runs cleanup immediately because console-api restarts with the server.
// It logs cleanup errors, waits ten minutes between runs, and returns nil
// when ctx is canceled.
func (c *NodeShutdownPodCleaner) Start(ctx context.Context) error {
	for {
		c.clean(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(nodeShutdownPodInterval):
		}
	}
}

func (c *NodeShutdownPodCleaner) clean(ctx context.Context) {
	for _, phase := range []corev1.PodPhase{corev1.PodFailed, corev1.PodSucceeded} {
		var pods corev1.PodList
		if err := c.Reader.List(ctx, &pods, client.MatchingFieldsSelector{Selector: fields.OneTermEqualSelector("status.phase", string(phase))}); err != nil {
			log.Printf("failed to list pods for node shutdown cleanup: %v", err)
			return
		}
		for i := range pods.Items {
			pod := &pods.Items[i]
			if !endedByNodeShutdown(pod) {
				continue
			}
			uid := pod.UID
			if err := client.IgnoreNotFound(c.Client.Delete(ctx, pod, client.Preconditions{UID: &uid})); err != nil {
				log.Printf("failed to delete pod %s/%s after node shutdown: %v", pod.Namespace, pod.Name, err)
			}
		}
	}
}

// endedByNodeShutdown reports whether the kubelet terminated or rejected a
// ReplicaSet pod during shutdown. Other evictions and preemptions can help
// diagnose problems such as a full disk. Jobs track and clean up their own pods.
func endedByNodeShutdown(pod *corev1.Pod) bool {
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != "ReplicaSet" {
		return false
	}
	// The kubelet refuses pods that reach the node during the shutdown.
	if pod.Status.Reason == "NodeShutdown" {
		return true
	}
	return slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.DisruptionTarget && c.Status == corev1.ConditionTrue && c.Message == nodeShutdownMessage
	})
}
