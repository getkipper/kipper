package controllers

import (
	"context"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
	"github.com/getkipper/kipper/controller/pkg/rollout"
)

// Pod scheduling changes may not trigger the Deployment watch, so poll
// unfinished rollouts as well.
const rolloutRequeue = 30 * time.Second

// observeRollout sets the RolloutComplete condition from deploy and reports how
// soon to look again. Pods are read only while the rollout is unfinished.
func (r *AppReconciler) observeRollout(ctx context.Context, app *kipperv1.App, deploy *appsv1.Deployment) (time.Duration, error) {
	complete := func() (time.Duration, error) {
		apimeta.SetStatusCondition(&app.Status.Conditions, metav1.Condition{
			Type:               kipperv1.ConditionRolloutComplete,
			Status:             metav1.ConditionTrue,
			Reason:             "Complete",
			Message:            "every pod runs the current version",
			ObservedGeneration: app.Generation,
		})
		return 0, nil
	}
	if appStopped(app) {
		reason, message, requeue := rollout.Stopped, "The app is stopped; it runs no pods until started.", time.Duration(0)
		if !r.podsGone(ctx, deploy) {
			reason, message, requeue = rollout.Stopping, "The app is stopping; its pods are shutting down.", rolloutRequeue
		}
		apimeta.SetStatusCondition(&app.Status.Conditions, metav1.Condition{
			Type:               kipperv1.ConditionRolloutComplete,
			Status:             metav1.ConditionTrue,
			Reason:             string(reason),
			Message:            message,
			ObservedGeneration: app.Generation,
		})
		return requeue, nil
	}
	if rollout.Settled(deploy) {
		return complete()
	}

	newPods, err := newestPods(ctx, r.hostReader(), deploy)
	if err != nil {
		return 0, err
	}
	reason, message := rollout.Explain(deploy, newPods, appStartupTimeout(app), time.Now())
	if reason == rollout.Complete {
		// A completed Deployment can still have a Pending pod after scaling.
		// Keep polling until the scheduler has handled it.
		if _, err := complete(); err != nil {
			return 0, err
		}
		for i := range newPods {
			if newPods[i].Status.Phase == corev1.PodPending {
				return rolloutRequeue, nil
			}
		}
		return 0, nil
	}
	if reason == rollout.NotBecomingReady {
		message += " " + checkHint(app, &deploy.Spec.Template)
	}
	if reason == rollout.PodsNotStarting && livenessCanRestart(app, newPods) {
		message += fmt.Sprintf(" Kipper also restarts a container that does not answer %s on port %d within %d seconds of starting.",
			app.Spec.Liveness.Path, app.Spec.Port, livenessStartupSeconds(app))
	}
	previous := apimeta.FindStatusCondition(app.Status.Conditions, kipperv1.ConditionRolloutComplete)
	if reason == rollout.Unschedulable && (previous == nil || previous.Reason != string(rollout.Unschedulable)) && r.Recorder != nil {
		r.Recorder.Event(app, corev1.EventTypeWarning, "RolloutWaitingForCapacity", message)
	}
	apimeta.SetStatusCondition(&app.Status.Conditions, metav1.Condition{
		Type:               kipperv1.ConditionRolloutComplete,
		Status:             metav1.ConditionFalse,
		Reason:             string(reason),
		Message:            message,
		ObservedGeneration: app.Generation,
	})
	return rolloutRequeue, nil
}

// podsGone confirms an observed scale-down and an empty pod list. Listing pods
// includes those still terminating; a read failure keeps the app polled.
func (r *AppReconciler) podsGone(ctx context.Context, deploy *appsv1.Deployment) bool {
	if deploy.Status.ObservedGeneration < deploy.Generation || deploy.Status.Replicas > 0 || deploy.Spec.Selector == nil {
		return false
	}
	var pods corev1.PodList
	if err := r.hostReader().List(ctx, &pods, client.InNamespace(deploy.Namespace),
		client.MatchingLabels(deploy.Spec.Selector.MatchLabels)); err != nil {
		return false
	}
	return len(pods.Items) == 0
}

// newestPods lists pods owned by the Deployment's highest-revision ReplicaSet.
func newestPods(ctx context.Context, reader client.Reader, deploy *appsv1.Deployment) ([]corev1.Pod, error) {
	if deploy.Spec.Selector == nil {
		return nil, nil
	}
	var sets appsv1.ReplicaSetList
	if err := reader.List(ctx, &sets, client.InNamespace(deploy.Namespace),
		client.MatchingLabels(deploy.Spec.Selector.MatchLabels)); err != nil {
		return nil, err
	}
	newest := rollout.NewestReplicaSet(deploy, sets.Items)
	if newest == nil {
		return nil, nil
	}
	var pods corev1.PodList
	if err := reader.List(ctx, &pods, client.InNamespace(deploy.Namespace),
		client.MatchingLabels(deploy.Spec.Selector.MatchLabels)); err != nil {
		return nil, err
	}
	return rollout.PodsOf(newest, pods.Items), nil
}

// livenessCanRestart reports whether a failed probe could explain an app
// container's crash loop. CrashLoopBackOff alone cannot identify the cause.
func livenessCanRestart(app *kipperv1.App, pods []corev1.Pod) bool {
	if app.Spec.Liveness == nil || isPlaceholder(app) {
		return false
	}
	for i := range pods {
		if pods[i].DeletionTimestamp != nil {
			continue
		}
		for _, cs := range pods[i].Status.ContainerStatuses {
			if cs.Name == app.Name && cs.State.Waiting != nil && cs.State.Waiting.Reason == "CrashLoopBackOff" {
				return true
			}
		}
	}
	return false
}

// checkHint explains which checks a pod must pass and suggests next steps.
func checkHint(app *kipperv1.App, live *corev1.PodTemplateSpec) string {
	h := app.Spec.Health
	if app.Spec.Liveness == nil || isPlaceholder(app) {
		return readinessHint(app, live)
	}
	hint := fmt.Sprintf("The liveness check requests %s on port %d. The pod can become ready only after this path returns HTTP 200-399.", app.Spec.Liveness.Path, app.Spec.Port)
	switch {
	case h == nil && storedInference(app, live) != inferredTCP:
		return fmt.Sprintf("%s Inspect the logs with `kip app logs %s`. To allow more startup time, declare a TCP readiness check with `kip app update %s --health tcp --health-startup-timeout %d`.", hint, app.Name, app.Name, longerStartupTimeout(app))
	case h != nil && h.Type == "none":
		return fmt.Sprintf("%s Inspect the logs with `kip app logs %s`. If the startup timeout is below 3600 seconds, extend it with `kip app update %s --health-startup-timeout %d`.", hint, app.Name, app.Name, longerStartupTimeout(app))
	}
	return hint + " " + readinessHint(app, live)
}

// readinessHint describes the declared or inferred readiness check.
func readinessHint(app *kipperv1.App, live *corev1.PodTemplateSpec) string {
	h := app.Spec.Health
	switch {
	case h == nil && storedInference(app, live) != inferredTCP, h != nil && h.Type == "none":
		return fmt.Sprintf("The app container has no check. Inspect the pod and its container logs with `kip app logs %s`.", app.Name)
	case h == nil:
		return fmt.Sprintf("Kipper checks whether port %d accepts connections because earlier pods accepted them. If this version needs more time to start, set a longer timeout with `kip app update %s --health tcp --health-startup-timeout %d`.", app.Spec.Port, app.Name, longerStartupTimeout(app))
	case h.Type == "http" && !isPlaceholder(app):
		port := app.Spec.Port
		if h.Port != nil {
			port = *h.Port
		}
		return fmt.Sprintf("Kipper runs an HTTP check of %s on port %d. The endpoint must return HTTP 200-399 when the app is ready. If the startup timeout is below 3600 seconds, extend it with `kip app update %s --health-startup-timeout %d`.", h.Path, port, app.Name, longerStartupTimeout(app))
	}
	port := app.Spec.Port
	if h.Port != nil && !isPlaceholder(app) {
		port = *h.Port
	}
	return fmt.Sprintf("Kipper checks that port %d accepts connections. If the app listens only on localhost, bind it to 0.0.0.0. If the startup timeout is below 3600 seconds, extend it with `kip app update %s --health-startup-timeout %d`.", port, app.Name, longerStartupTimeout(app))
}

// longerStartupTimeout doubles the timeout and limits the suggestion to
// 600 through 3600 seconds. At the schema maximum it returns the current value.
func longerStartupTimeout(app *kipperv1.App) int32 {
	return min(2*livenessStartupSeconds(app), maxStartupTimeoutSeconds)
}

// healthCheckStatus describes the desired check and whether the live template
// has it. Automatic checks are read from the template's inference annotation.
func healthCheckStatus(app *kipperv1.App, live *corev1.PodTemplateSpec) kipperv1.AppHealthCheckStatus {
	h := app.Spec.Health
	switch {
	case isPlaceholder(app):
		if h == nil || h.Type == "none" {
			return kipperv1.AppHealthCheckStatus{Type: "none", Source: "building"}
		}
		return kipperv1.AppHealthCheckStatus{Type: "tcp", Port: app.Spec.Port, Source: "building"}
	case h != nil:
		st := kipperv1.AppHealthCheckStatus{Type: h.Type, Path: h.Path, Source: "declared"}
		if h.Type != "none" {
			st.Port = app.Spec.Port
			if h.Port != nil {
				st.Port = *h.Port
			}
		}
		// The declared probe has not reached the Deployment template yet.
		if !equality.Semantic.DeepEqual(live.Spec.Containers[0].ReadinessProbe, declaredReadiness(app)) {
			st.Source = "applying"
		}
		return st
	}
	switch storedInference(app, live) {
	case inferredTCP:
		return kipperv1.AppHealthCheckStatus{Type: "tcp", Port: app.Spec.Port, Source: "inferred"}
	case inferredNone:
		return kipperv1.AppHealthCheckStatus{Type: "none", Source: "inferred"}
	}
	return kipperv1.AppHealthCheckStatus{Type: "none", Source: "pending"}
}

// liveRolloutPhase classifies the rollout for resource tuning. A pod read
// failure postpones recommendations until the rollout state is known.
func (r *AppReconciler) liveRolloutPhase(ctx context.Context, app *kipperv1.App, deploy *appsv1.Deployment) rolloutPhase {
	// Postpone sizing recommendations while stopped and during the start pass.
	if appStopped(app) || deploy.Annotations[stoppedAnnotation] != "" {
		return phaseInFlight
	}
	if rollout.Settled(deploy) {
		return phaseSettled
	}
	pods, err := newestPods(ctx, r.hostReader(), deploy)
	if err != nil {
		log.FromContext(ctx).Error(err, "could not read rollout pods; postponing the resource recommendation", "app", app.Name)
		return phaseInFlight
	}
	reason, _ := rollout.Explain(deploy, pods, appStartupTimeout(app), time.Now())
	phase := rolloutPhaseFor(reason)
	// Resume recommendations after the progress deadline, even when the
	// explanation names a more specific readiness problem.
	if phase == phaseInFlight && rollout.Failed(deploy) {
		return phaseFailed
	}
	return phase
}
