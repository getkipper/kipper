package controllers

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
)

func livenessApp(health *kipperv1.AppHealth) *kipperv1.App {
	app := healthApp(health)
	app.Spec.Liveness = &kipperv1.AppLiveness{Path: "/livez"}
	return app
}

func shapedDeployment(t *testing.T, app *kipperv1.App, inf inference) *appsv1.Deployment {
	t.Helper()
	r := &AppReconciler{
		Client: crfake.NewClientBuilder().WithScheme(testScheme()).Build(),
		Scheme: testScheme(), SidecarImage: "ghcr.io/getkipper/kipper-sidecar:latest",
	}
	dep, err := r.buildDeployment(context.Background(), app, nil, "gen-1", "")
	require.NoError(t, err)
	applyPlatformShape(&dep.Spec.Template, app, inf, true)
	return dep
}

func TestLivenessProbes(t *testing.T) {
	i32 := func(v int32) *int32 { return &v }
	get := corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
		Path: "/livez", Port: intstr.FromInt32(8080), Scheme: corev1.URISchemeHTTP,
	}}
	want := &corev1.Probe{ProbeHandler: get, PeriodSeconds: 10, TimeoutSeconds: 5, FailureThreshold: 6, SuccessThreshold: 1}

	tests := []struct {
		name            string
		health          *kipperv1.AppHealth
		startupFailures int32
	}{
		{name: "automatic readiness has the default startup time", startupFailures: 61},
		{name: "no readiness check", health: &kipperv1.AppHealth{Type: "none"}, startupFailures: 61},
		{name: "a port check with more startup time", health: &kipperv1.AppHealth{Type: "tcp", StartupTimeoutSeconds: i32(600)}, startupFailures: 121},
		{
			name:            "a readiness check on a management port with its own timeout",
			health:          &kipperv1.AppHealth{Type: "http", Path: "/ready", Port: i32(8081), TimeoutSeconds: i32(30), StartupTimeoutSeconds: i32(12)},
			startupFailures: 61,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := livenessApp(tt.health)
			liveness, startup := livenessProbes(app)

			assert.Equal(t, want, liveness)
			assert.Equal(t, &corev1.Probe{
				ProbeHandler: get, PeriodSeconds: 5, TimeoutSeconds: 5, FailureThreshold: tt.startupFailures, SuccessThreshold: 1,
			}, startup)
			assert.GreaterOrEqual(t, (startup.FailureThreshold-1)*startup.PeriodSeconds, max(appStartupTimeoutSeconds(app), 300),
				"the app has its whole startup time before a restart, and never less than the default")
		})
	}

	t.Run("off by default", func(t *testing.T) {
		liveness, startup := livenessProbes(healthApp(&kipperv1.AppHealth{Type: "http", Path: "/ready"}))
		assert.Nil(t, liveness)
		assert.Nil(t, startup)
	})
	t.Run("the build placeholder does not answer the path", func(t *testing.T) {
		app := placeholderApp(nil)
		app.Spec.Liveness = &kipperv1.AppLiveness{Path: "/livez"}
		liveness, startup := livenessProbes(app)
		assert.Nil(t, liveness)
		assert.Nil(t, startup)
	})
}

func TestLiveness_OnlyAddsItsProbesToTheAppContainer(t *testing.T) {
	for _, tt := range []struct {
		name   string
		health *kipperv1.AppHealth
		inf    inference
	}{
		{name: "pending readiness", inf: inferencePending},
		{name: "inferred port check", inf: inferredTCP},
		{name: "inferred no check", inf: inferredNone},
		{name: "declared port check", health: &kipperv1.AppHealth{Type: "tcp"}},
		{name: "declared http check", health: &kipperv1.AppHealth{Type: "http", Path: "/ready"}},
		{name: "readiness off", health: &kipperv1.AppHealth{Type: "none"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			off, on := healthApp(tt.health), livenessApp(tt.health)
			for _, app := range []*kipperv1.App{off, on} {
				app.Spec.Route = &kipperv1.AppRoute{}
				app.Spec.Autoscale = &kipperv1.AppAutoscale{Enabled: true}
			}
			without, with := shapedDeployment(t, off, tt.inf), shapedDeployment(t, on, tt.inf)

			require.Len(t, without.Spec.Template.Spec.Containers, 2)
			for _, c := range without.Spec.Template.Spec.Containers {
				assert.Nil(t, c.LivenessProbe, c.Name)
				assert.Nil(t, c.StartupProbe, c.Name)
			}
			container := &with.Spec.Template.Spec.Containers[0]
			require.NotNil(t, container.LivenessProbe)
			require.NotNil(t, container.StartupProbe)
			assert.Equal(t, int32(8080), container.LivenessProbe.HTTPGet.Port.IntVal, "the app itself, not the instance proxy")
			// Any other template change could roll out apps with liveness disabled.
			container.LivenessProbe, container.StartupProbe = nil, nil
			assert.Equal(t, without, with)
		})
	}
}

func TestAdoption_TurningLivenessOnAndOffRolls(t *testing.T) {
	w := newAdoptionWorld(t, true)
	w.editApp(func(a *kipperv1.App) { a.Spec.Liveness = &kipperv1.AppLiveness{Path: "/livez"} })
	w.reconcile(w.r)

	tpl := w.deployment().Spec.Template
	require.NotNil(t, tpl.Spec.Containers[0].LivenessProbe)
	assert.Equal(t, "/livez", tpl.Spec.Containers[0].LivenessProbe.HTTPGet.Path)
	require.NotNil(t, tpl.Spec.Containers[0].StartupProbe)
	assert.Nil(t, tpl.Spec.Containers[1].LivenessProbe, "the instance proxy")
	assert.Equal(t, "tcp", tpl.Annotations[inferredReadinessAnnotation], "readiness stays automatic")
	assertShaped(t, tpl, true)

	w.reconcile(w.r)
	assert.Equal(t, tpl, w.deployment().Spec.Template, "and it settles there")

	w.editApp(func(a *kipperv1.App) { a.Spec.Liveness = nil })
	w.reconcile(w.r)
	tpl = w.deployment().Spec.Template
	assert.Nil(t, tpl.Spec.Containers[0].LivenessProbe)
	assert.Nil(t, tpl.Spec.Containers[0].StartupProbe)
	assertShaped(t, tpl, true)
}

func TestAdoption_AStoppedAppKeepsItsLivenessCheck(t *testing.T) {
	w := newAdoptionWorld(t, false)
	w.editApp(func(a *kipperv1.App) { a.Spec.Liveness = &kipperv1.AppLiveness{Path: "/livez"} })
	w.reconcile(w.r)
	before := w.deployment().Spec.Template

	w.editApp(func(a *kipperv1.App) { a.Spec.Stopped = &kipperv1.AppStopped{} })
	w.reconcile(w.r)
	assert.Zero(t, *w.deployment().Spec.Replicas)
	w.editApp(func(a *kipperv1.App) { a.Spec.Stopped = nil })
	w.reconcile(w.r)

	dep := w.deployment()
	assert.Equal(t, int32(1), *dep.Spec.Replicas)
	assert.Equal(t, before, dep.Spec.Template)
}

func TestCheckHint_NamesTheLivenessPath(t *testing.T) {
	live := shapeTemplate(false)
	for _, health := range []*kipperv1.AppHealth{nil, {Type: "none"}, {Type: "tcp"}, {Type: "http", Path: "/ready"}} {
		hint := checkHint(livenessApp(health), live)
		assert.Contains(t, hint, "/livez on port 8080")
		assert.NotContains(t, hint, "has no check")
		assert.Contains(t, hint, "--health-startup-timeout 600")
	}
	assert.Contains(t, checkHint(livenessApp(nil), live), "--health tcp --health-startup-timeout 600",
		"an automatic app has to declare its check to change the startup time")
	assert.NotContains(t, checkHint(healthApp(nil), live), "iveness")
}

func TestCheckHint_NeverSuggestsLessStartupTime(t *testing.T) {
	live := shapeTemplate(false)
	for current, want := range map[int32]string{120: "timeout 600", 900: "timeout 1800", 3000: "timeout 3600"} {
		for _, health := range []kipperv1.AppHealth{{Type: "none"}, {Type: "tcp"}, {Type: "http", Path: "/ready"}} {
			health.StartupTimeoutSeconds = &current
			assert.Contains(t, checkHint(livenessApp(&health), live), want, health.Type)
		}
	}
}

func TestLiveness_AShortStartupTimeoutStillReportsEarly(t *testing.T) {
	short := int32(60)
	app := livenessApp(&kipperv1.AppHealth{Type: "tcp", StartupTimeoutSeconds: &short})
	assert.Equal(t, time.Minute, appStartupTimeout(app))
}

func TestObserveRollout_ACrashLoopNamesTheLivenessPath(t *testing.T) {
	crashing := func(container string) corev1.ContainerStatus {
		return corev1.ContainerStatus{
			Name: container, RestartCount: 2,
			State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "Error"}},
		}
	}
	const sentence = "Kipper also restarts a container that does not answer /livez on port 8080 within 300 seconds of starting."
	short := int32(60)
	withShort := livenessApp(&kipperv1.AppHealth{Type: "tcp", StartupTimeoutSeconds: &short})
	placeholder := placeholderApp(nil)
	placeholder.Spec.Liveness = &kipperv1.AppLiveness{Path: "/livez"}

	for _, tt := range []struct {
		name   string
		app    *kipperv1.App
		status corev1.ContainerStatus
		want   bool
	}{
		{name: "the app container", app: livenessApp(nil), status: crashing("shop"), want: true},
		{name: "a short startup timeout", app: withShort, status: crashing("shop"), want: true},
		{name: "no liveness check", app: healthApp(nil), status: crashing("shop")},
		{name: "the instance proxy", app: livenessApp(nil), status: crashing(sidecarContainerName)},
		{name: "the build placeholder", app: placeholder, status: crashing("shop")},
		{name: "an image that cannot be pulled", app: livenessApp(nil), status: corev1.ContainerStatus{
			Name: "shop", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dep := shapedDeployment(t, tt.app, inferencePending)
			dep.UID = "uid-deploy"
			controller := true
			rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
				Name: "shop-1", Namespace: dep.Namespace, UID: "uid-rs", Labels: map[string]string{"app": "shop"},
				Annotations:     map[string]string{"deployment.kubernetes.io/revision": "1"},
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "shop", UID: dep.UID, Controller: &controller}},
			}}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "shop-1-a", Namespace: dep.Namespace, Labels: map[string]string{"app": "shop"},
					OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: &controller}},
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{tt.status}},
			}
			r := &AppReconciler{Client: crfake.NewClientBuilder().WithScheme(testScheme()).WithObjects(rs, pod).Build(), Scheme: testScheme()}

			_, err := r.observeRollout(context.Background(), tt.app, dep)

			require.NoError(t, err)
			cond := apimeta.FindStatusCondition(tt.app.Status.Conditions, kipperv1.ConditionRolloutComplete)
			require.NotNil(t, cond)
			require.Equal(t, "PodsNotStarting", cond.Reason)
			if tt.want {
				assert.Contains(t, cond.Message, "keeps crashing")
				assert.Contains(t, cond.Message, sentence)
			} else {
				assert.NotContains(t, cond.Message, "/livez")
			}
		})
	}
}
