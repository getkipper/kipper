package cmd

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/getkipper/kipper/controller/pkg/backupscope"
	"github.com/getkipper/kipper/kip/internal/deployer"
	"github.com/getkipper/kipper/kip/internal/service"
)

type fakeRestore struct {
	phases   []string
	reason   string
	scope    []string
	secrets  []restoredSecret
	audits   map[string]service.CredentialAudit
	repaired map[string][]string
	asked    []string
	answer   bool
}

func (f *fakeRestore) steps(tty bool) restoreSteps {
	s := restoreSteps{
		phase: func(context.Context) (restoreState, error) {
			p := f.phases[0]
			if len(f.phases) > 1 {
				f.phases = f.phases[1:]
			}
			return restoreState{Phase: p, Reason: f.reason, Scope: f.scope}, nil
		},
		pause:    func(ctx context.Context) error { return ctx.Err() },
		restored: func(context.Context) ([]restoredSecret, error) { return f.secrets, nil },
		audit: func(_ context.Context, ns string) (service.CredentialAudit, error) {
			return f.audits[ns], nil
		},
		repair: func(_ context.Context, ns string, audit service.CredentialAudit) ([]string, error) {
			if f.repaired == nil {
				f.repaired = map[string][]string{}
			}
			var done []string
			for _, s := range audit.Services {
				f.repaired[ns] = append(f.repaired[ns], s.Service)
				done = append(done, s.Secret+" now belongs to service "+s.Service)
			}
			return done, nil
		},
	}
	if tty {
		s.ask = func(q string) bool { f.asked = append(f.asked, q); return f.answer }
	}
	return s
}

func unowned(name string) service.CredentialReport {
	return service.CredentialReport{Service: name, Secret: name + "-credentials", State: service.CredentialUnowned}
}

func shopRestore() *fakeRestore {
	return &fakeRestore{
		phases:  []string{"New", "InProgress", "InProgress", "Completed"},
		scope:   []string{"shop"},
		secrets: []restoredSecret{{Namespace: "shop", Name: "db-credentials"}},
		audits: map[string]service.CredentialAudit{"shop": {Services: []service.CredentialReport{
			unowned("db"),
			// Existing credentials require a separate repair decision.
			unowned("cache"),
		}}},
	}
}

func TestFinishRestoreWaitsThenReattachesOnlyRestoredServicesWithTheFlag(t *testing.T) {
	f := shopRestore()
	var out bytes.Buffer

	require.NoError(t, finishRestore(context.Background(), f.steps(true), &out, true, ""))

	assert.Equal(t, map[string][]string{"shop": {"db"}}, f.repaired)
	assert.Empty(t, f.asked, "the flag is the consent")
	assert.Contains(t, out.String(), "Completed")
	assert.Contains(t, out.String(), "db-credentials now belongs to service db")
}

func TestFinishRestoreReattachesOnlySecretsTheRestoreBroughtBack(t *testing.T) {
	f := shopRestore()
	f.secrets = append(f.secrets, restoredSecret{Namespace: "billing", Name: "ledger-credentials"})
	f.audits["billing"] = service.CredentialAudit{Services: []service.CredentialReport{unowned("ledger")}}
	var out bytes.Buffer

	require.NoError(t, finishRestore(context.Background(), f.steps(true), &out, true, ""))

	assert.Equal(t, map[string][]string{"shop": {"db"}}, f.repaired)
	assert.NotContains(t, out.String(), "ledger")
	assert.NotContains(t, out.String(), "cache")
}

func TestFinishRestoreAcceptsAnyNamespaceForAnUnscopedRestore(t *testing.T) {
	f := shopRestore()
	f.scope = nil

	require.NoError(t, finishRestore(context.Background(), f.steps(true), &bytes.Buffer{}, true, ""))

	assert.Equal(t, map[string][]string{"shop": {"db"}}, f.repaired)
}

func TestFinishRestoreAsksOnATerminal(t *testing.T) {
	f := shopRestore()
	f.answer = true
	var out bytes.Buffer

	require.NoError(t, finishRestore(context.Background(), f.steps(true), &out, false, ""))

	require.Len(t, f.asked, 1)
	assert.True(t, strings.HasPrefix(f.asked[0], "Re-attach"), "confirm indents the question itself")
	assert.Contains(t, out.String(), "shop/db")
	assert.Equal(t, map[string][]string{"shop": {"db"}}, f.repaired)
}

func TestFinishRestoreLeavesCredentialsAloneWhenTheOperatorDeclines(t *testing.T) {
	for name, tty := range map[string]bool{"declined": true, "no terminal": false} {
		f := shopRestore()
		var out bytes.Buffer

		require.NoError(t, finishRestore(context.Background(), f.steps(tty), &out, false, ""), name)

		assert.Empty(t, f.repaired, name)
		assert.Contains(t, out.String(), "kip service credentials --project shop --repair", name)
	}
}

func TestFinishRestoreReportsAFailedRestore(t *testing.T) {
	f := shopRestore()
	f.phases = []string{"InProgress", "Failed"}
	f.reason = "error getting backup: not found"
	var out bytes.Buffer

	err := finishRestore(context.Background(), f.steps(true), &out, true, "")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "error getting backup: not found")
	assert.Empty(t, f.repaired, "nothing is re-attached after a failed restore")
}

func TestFinishRestoreWarnsAboutPartialDataOnlyOnceTheRestoreRan(t *testing.T) {
	for phase, warns := range map[string]bool{"Failed": true, "FailedValidation": false} {
		f := shopRestore()
		f.phases = []string{phase}
		err := finishRestore(context.Background(), f.steps(true), &bytes.Buffer{}, true, "")
		require.ErrorContains(t, err, phase)
		assert.Equal(t, warns, strings.Contains(err.Error(), "incomplete data"), phase)
		assert.NotContains(t, err.Error(), "delete", "the projects may be older than the restore")
	}
}

func TestFinishRestoreStopsWaitingWhenTheContextEnds(t *testing.T) {
	f := shopRestore()
	f.phases = []string{"InProgress"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := finishRestore(ctx, f.steps(true), &bytes.Buffer{}, true, "")

	require.Error(t, err)
	assert.True(t, errors.Is(err, context.Canceled))
	assert.True(t, errors.Is(err, errWaitStopped), "the caller prints the follow-up")
	assert.Contains(t, err.Error(), "continues on the cluster")
	assert.Empty(t, f.repaired)
}

func TestFinishRestoreSaysWhenRestoredServicesOwnTheirCredentials(t *testing.T) {
	f := shopRestore()
	f.audits["shop"] = service.CredentialAudit{Services: []service.CredentialReport{{Service: "db", Secret: "db-credentials", State: service.CredentialOwned}}}
	var out bytes.Buffer

	require.NoError(t, finishRestore(context.Background(), f.steps(true), &out, false, ""))

	assert.Empty(t, f.asked)
	assert.Contains(t, out.String(), "belong to their services")
}

func TestFinishRestoreReportsCredentialsItCannotReattach(t *testing.T) {
	f := shopRestore()
	f.secrets = []restoredSecret{{Namespace: "shop", Name: "queue-credentials"}}
	f.audits["shop"] = service.CredentialAudit{Services: []service.CredentialReport{
		{Service: "db", Secret: "db-credentials", State: service.CredentialMissing},
		{Service: "queue", Secret: "queue-credentials", State: service.CredentialForeign, Owner: "App/other"}, //nolint:gosec // a Secret name, not a credential
	}}
	var out bytes.Buffer

	err := finishRestore(context.Background(), f.steps(true), &out, true, "")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "shop/queue (foreign")
	assert.Contains(t, out.String(), "need review", "missing credentials require a separate review")
	assert.NotContains(t, out.String(), "belong to their services")
	assert.Empty(t, f.repaired)
}

func TestFinishRestoreSaysWhenItBroughtBackNoSecrets(t *testing.T) {
	f := shopRestore()
	f.secrets = nil
	var out bytes.Buffer

	require.NoError(t, finishRestore(context.Background(), f.steps(true), &out, false, ""))

	assert.Contains(t, out.String(), "brought back no Secrets")
}

func TestFinishRestoreRidesOutATransientReadError(t *testing.T) {
	f := shopRestore()
	steps := f.steps(true)
	reads := 0
	inner := steps.phase
	steps.phase = func(ctx context.Context) (restoreState, error) {
		reads++
		if reads == 2 {
			return restoreState{}, errors.New("connection reset by peer")
		}
		return inner(ctx)
	}

	require.NoError(t, finishRestore(context.Background(), steps, &bytes.Buffer{}, true, ""))
	assert.Equal(t, map[string][]string{"shop": {"db"}}, f.repaired)
}

func TestFinishRestoreGivesUpAfterRepeatedReadErrors(t *testing.T) {
	f := shopRestore()
	steps := f.steps(true)
	steps.phase = func(context.Context) (restoreState, error) { return restoreState{}, errors.New("connection refused") }

	err := finishRestore(context.Background(), steps, &bytes.Buffer{}, true, "")

	require.Error(t, err)
	assert.True(t, errors.Is(err, errWaitStopped), "the caller prints the follow-up")
	assert.Contains(t, err.Error(), "continues on the cluster")
}

func TestFinishRestoreSaysWhenTheWaitIsOver(t *testing.T) {
	f := shopRestore()
	steps := f.steps(true)
	waited := false
	steps.waited = func() { waited = true }

	require.NoError(t, finishRestore(context.Background(), steps, &bytes.Buffer{}, true, ""))
	assert.True(t, waited)
}

func TestFinishRestoreHandlesPartiallyFailedAndAbandoned(t *testing.T) {
	f := shopRestore()
	f.phases = []string{"InProgress", "PartiallyFailed"}
	f.audits["shop"] = service.CredentialAudit{Services: []service.CredentialReport{{Service: "db", Secret: "db-credentials", State: service.CredentialAbandoned}}}

	err := finishRestore(context.Background(), f.steps(true), &bytes.Buffer{}, true, "")

	require.Error(t, err, "a partially failed restore is not a success, whatever the credentials")
	assert.Contains(t, err.Error(), "PartiallyFailed")
	assert.Equal(t, map[string][]string{"shop": {"db"}}, f.repaired, "the credentials are still re-attached")
}

func TestFinishRestoreReportsAPartiallyFailedRestoreWithNothingToRepair(t *testing.T) {
	for name, secrets := range map[string][]restoredSecret{"no Secrets": nil, "all owned": {{Namespace: "shop", Name: "db-credentials"}}} {
		f := shopRestore()
		f.phases = []string{"PartiallyFailed"}
		f.secrets = secrets
		f.audits["shop"] = service.CredentialAudit{Services: []service.CredentialReport{{Service: "db", Secret: "db-credentials", State: service.CredentialOwned}}}

		err := finishRestore(context.Background(), f.steps(true), &bytes.Buffer{}, true, "")

		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "PartiallyFailed", name)
	}
}

func TestFinishRestorePointsAtCredentialsItLeavesToTheOperator(t *testing.T) {
	f := shopRestore()
	f.audits["shop"] = service.CredentialAudit{
		Services:    []service.CredentialReport{{Service: "db", Secret: "db-credentials", State: service.CredentialOwned}, unowned("cache")},
		Projections: []service.StaleProjection{{Name: "web-db-binding"}},
	}
	var out bytes.Buffer

	require.NoError(t, finishRestore(context.Background(), f.steps(true), &out, true, ""))

	assert.Contains(t, out.String(), "kip service credentials --project shop")
	assert.NotContains(t, out.String(), "✔  The restored credentials Secrets belong to their services")
	assert.Empty(t, f.repaired)
}

func TestRestoreStateOfReadsTheMappedScope(t *testing.T) {
	restore := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{
			"includedNamespaces": []interface{}{"shop", "billing"},
			"namespaceMapping":   map[string]interface{}{"shop": "shop-copy"},
		},
		"status": map[string]interface{}{"phase": "Failed", "failureReason": "no backup"},
	}}

	state := restoreStateOf(restore)

	assert.Equal(t, restoreState{Phase: "Failed", Reason: "no backup", Scope: []string{"shop-copy", "billing"}}, state)
}

func TestRestoreStateOfTreatsAWildcardAsAnyNamespace(t *testing.T) {
	restore := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{"includedNamespaces": []interface{}{"*"}},
	}}

	assert.Empty(t, restoreStateOf(restore).Scope)
}

func TestFinishRestoreNamesRestoredCredentialsWithoutAService(t *testing.T) {
	f := shopRestore()
	f.audits["shop"] = service.CredentialAudit{}
	var out bytes.Buffer

	require.NoError(t, finishRestore(context.Background(), f.steps(true), &out, true, ""))

	assert.Contains(t, out.String(), "have no matching service: shop/db-credentials")
	assert.NotContains(t, out.String(), "belong to their services")
	assert.Empty(t, f.repaired)
}

func registryVolume() replacedVolume {
	return replacedVolume{Namespace: "kipper-system", Pod: "zot-669774c5df-bbbk2", Volume: "data"}
}

func TestARestoreThatOnlySkippedPlatformVolumesSucceeds(t *testing.T) {
	f := shopRestore()
	f.phases = []string{"InProgress", "PartiallyFailed"}
	steps := f.steps(true)
	steps.phase = withErrors(steps.phase, 1)
	steps.replaced = func(context.Context) ([]replacedVolume, error) { return []replacedVolume{registryVolume()}, nil }

	var out bytes.Buffer
	require.NoError(t, finishRestore(context.Background(), steps, &out, true, ""))
	assert.Contains(t, out.String(), "zot-669774c5df-bbbk2")
	assert.Contains(t, out.String(), "this cluster's own")
}

func TestARestoreThatSkippedAnAppsVolumeFails(t *testing.T) {
	f := shopRestore()
	f.phases = []string{"PartiallyFailed"}
	steps := f.steps(true)
	steps.phase = withErrors(steps.phase, 2)
	steps.replaced = func(context.Context) ([]replacedVolume, error) {
		return []replacedVolume{registryVolume(), {Namespace: "shop", Pod: "web-abc", Volume: "uploads"}}, nil
	}

	var out bytes.Buffer
	err := finishRestore(context.Background(), steps, &out, true, "")
	require.ErrorContains(t, err, "PartiallyFailed")
	assert.Contains(t, out.String(), "uploads of shop/web-abc")
	assert.Contains(t, out.String(), "--namespace-mapping")
}

func TestOtherRestoreErrorsStillFailBesideASkippedPlatformVolume(t *testing.T) {
	for name, readErr := range map[string]error{
		"more errors than skipped volumes": nil,
		"skipped volumes unreadable":       errors.New("no access"),
	} {
		t.Run(name, func(t *testing.T) {
			f := shopRestore()
			f.phases = []string{"PartiallyFailed"}
			steps := f.steps(true)
			steps.phase = withErrors(steps.phase, 2)
			steps.replaced = func(context.Context) ([]replacedVolume, error) { return []replacedVolume{registryVolume()}, readErr }
			require.ErrorContains(t, finishRestore(context.Background(), steps, &bytes.Buffer{}, true, ""), "PartiallyFailed")
		})
	}
}

func withErrors(phase func(context.Context) (restoreState, error), count int64) func(context.Context) (restoreState, error) {
	return func(ctx context.Context) (restoreState, error) {
		s, err := phase(ctx)
		s.Errors = count
		return s, err
	}
}

func TestARestoreRebuildsAppsWhoseImageIsMissing(t *testing.T) {
	f := shopRestore()
	steps := f.steps(true)
	steps.missingImages = func(_ context.Context, scope []string) ([]builtApp, []builtApp, error) {
		assert.Equal(t, []string{"shop"}, scope)
		return []builtApp{{"shop", "api", "", true}, {"shop", "web", "", true}, {"shop", "pinned", "", true}, {"shop", "promoted", "", false}},
			[]builtApp{{"shop", "idle", "", true}}, nil
	}
	var rebuilt []string
	steps.rebuild = func(_ context.Context, a builtApp) error {
		rebuilt = append(rebuilt, a.Name)
		switch a.Name {
		case "web":
			return errors.New("not signed in")
		case "pinned":
			return errAppChanged
		}
		return nil
	}

	var out bytes.Buffer
	err := finishRestore(context.Background(), steps, &out, true, "")
	require.ErrorContains(t, err, "shop/web, shop/promoted")
	assert.Equal(t, []string{"api", "web", "pinned"}, rebuilt)
	assert.Contains(t, out.String(), "kip app promote")
	assert.NotContains(t, err.Error(), "pinned")
	assert.Contains(t, out.String(), "current state of its branch")
	assert.Contains(t, out.String(), "kip app rebuild web --project shop")
	assert.NotContains(t, out.String(), "kip app rebuild api")
	assert.Contains(t, out.String(), "kip app rebuild idle --project shop")
}

func TestIncompleteDataLeavesRebuildsToTheOperator(t *testing.T) {
	for name, tc := range map[string]struct {
		phase         string
		partialBackup bool
	}{
		"partially failed restore": {phase: "PartiallyFailed"},
		"partially failed backup":  {phase: "Completed", partialBackup: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := shopRestore()
			f.phases = []string{tc.phase}
			steps := f.steps(true)
			steps.partialBackup = tc.partialBackup
			steps.missingImages = func(context.Context, []string) ([]builtApp, []builtApp, error) {
				return []builtApp{{"shop", "api", "", true}}, nil, nil
			}
			steps.rebuild = func(_ context.Context, a builtApp) error {
				t.Errorf("rebuilt %s on data that may be incomplete", a.Name)
				return nil
			}

			var out bytes.Buffer
			err := finishRestore(context.Background(), steps, &out, true, "")
			if tc.partialBackup {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "PartiallyFailed")
			}
			assert.Contains(t, out.String(), "kip app rebuild api --project shop")
		})
	}
}

func TestMissingImage(t *testing.T) {
	web := builtApp{Namespace: "shop", Name: "web", Image: "zot:5000/shop/web:2"}
	pod := func(container, image, reason, message string) corev1.Pod {
		return corev1.Pod{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: image}, {Name: "proxy", Image: "proxy:1"}}},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name: container, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: message}},
			}}},
		}
	}
	notFound := "rpc error: code = NotFound desc = failed to resolve reference: not found"
	assert.True(t, imageMissing([]corev1.Pod{pod("web", web.Image, "ContainerCreating", ""), pod("web", web.Image, "ImagePullBackOff", notFound)}, web))
	assert.True(t, imageMissing([]corev1.Pod{pod("web", web.Image, "ErrImagePull", notFound)}, web))
	assert.False(t, imageMissing([]corev1.Pod{pod("web", web.Image, "ErrImagePull", "failed to authorize: 401 Unauthorized")}, web))
	assert.False(t, imageMissing([]corev1.Pod{pod("proxy", web.Image, "ErrImagePull", notFound)}, web), "a sidecar has another image")
	assert.False(t, imageMissing([]corev1.Pod{pod("web", "zot:5000/shop/web:1", "ErrImagePull", notFound)}, web), "an older revision is not the app's image")
	assert.False(t, imageMissing([]corev1.Pod{pod("web", web.Image, "CrashLoopBackOff", "")}, web))
	assert.False(t, imageMissing(nil, web))
}

func TestReadMissingImagesLeavesStoppedAppsUnknown(t *testing.T) {
	registry := "zot.kipper-system.svc.cluster.local:5000/shop/"
	source := map[string]interface{}{"url": "https://git.example.com/shop.git"}
	restored := func(name string, spec map[string]interface{}) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "kipper.run/v1alpha1", "kind": "App",
			"metadata": map[string]interface{}{"name": name, "namespace": "shop", "labels": map[string]interface{}{"velero.io/restore-name": "restore-1"}},
			"spec":     spec,
		}}
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{deployer.AppGVR: "AppList"},
		restored("web", map[string]interface{}{"image": registry + "web:1", "git": source}),
		restored("idle", map[string]interface{}{"image": registry + "idle:1", "git": source, "stopped": map[string]interface{}{"by": "someone"}}),
		restored("promoted", map[string]interface{}{"image": registry + "promoted:1", "stopped": map[string]interface{}{"by": "someone"}}),
		restored("public", map[string]interface{}{"image": "ghcr.io/example/web:1"}))
	clientset := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web-1", Namespace: "shop", Labels: map[string]string{"app": "web"}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: "zot.kipper-system.svc.cluster.local:5000/shop/web:1"}}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: "web", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull", Message: "web:1: not found"}},
		}}},
	})

	missing, unknown, err := readMissingImages(context.Background(), clientset, dyn, "restore-1", nil)
	require.NoError(t, err)
	assert.Equal(t, []builtApp{{"shop", "web", registry + "web:1", true}}, missing)
	assert.ElementsMatch(t, []builtApp{{"shop", "idle", registry + "idle:1", true}, {"shop", "promoted", registry + "promoted:1", false}}, unknown)

	require.NoError(t, requireUnchanged(context.Background(), dyn, missing[0]))
	changed := missing[0]
	changed.Image = "ghcr.io/example/web:9"
	require.ErrorIs(t, requireUnchanged(context.Background(), dyn, changed), errAppChanged)
	for _, stopped := range unknown {
		require.ErrorIs(t, requireUnchanged(context.Background(), dyn, stopped), errAppChanged, "a stopped app is not rebuilt")
	}

	live, err := dyn.Resource(deployer.AppGVR).Namespace("shop").Get(context.Background(), "web", metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, unstructured.SetNestedField(live.Object, "Pending", "status", "build", "phase"))
	_, err = dyn.Resource(deployer.AppGVR).Namespace("shop").Update(context.Background(), live, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.ErrorIs(t, requireUnchanged(context.Background(), dyn, missing[0]), errAppChanged, "a build is already in progress")
}

func TestReadReplacedVolumesCountsOnlyCanceledOnes(t *testing.T) {
	volume := func(name, phase, replaced, restoreUID string) *unstructured.Unstructured {
		v := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "velero.io/v1", "kind": "PodVolumeRestore",
			"metadata": map[string]interface{}{"name": name, "namespace": "velero", "labels": map[string]interface{}{"velero.io/restore-uid": restoreUID}},
			"spec":     map[string]interface{}{"volume": "data", "pod": map[string]interface{}{"namespace": "kipper-system", "name": name}},
			"status":   map[string]interface{}{"phase": phase},
		}}
		if replaced != "" {
			v.SetAnnotations(map[string]string{backupscope.PodReplacedAnnotation: replaced})
		}
		return v
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{podVolumeRestoreGVR: "PodVolumeRestoreList", restoreGVR: "RestoreList"},
		&unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "velero.io/v1", "kind": "Restore",
			"metadata": map[string]interface{}{"name": "restore-1", "namespace": "velero", "uid": "now"},
		}},
		volume("zot", "Canceled", "true", "now"), volume("failed", "Failed", "true", "now"), volume("stopped", "Canceled", "", "now"),
		volume("zot-before", "Canceled", "true", "earlier restore of the same name"))
	got, err := readReplacedVolumes(context.Background(), dyn, "restore-1")
	require.NoError(t, err)
	assert.Equal(t, []replacedVolume{{Namespace: "kipper-system", Pod: "zot", Volume: "data"}}, got)
}

func TestReplaceImageHintNamesTheClusterAndRefusesUnreachableNamespaces(t *testing.T) {
	t.Setenv("KIP_CLUSTER", "recovery")
	assert.Equal(t, "kip app rebuild web --project acme-shop-prod --cluster=recovery", replaceImageHint(builtApp{Namespace: "acme-shop-prod", Name: "web", Git: true}, "acme"))
	assert.NotContains(t, replaceImageHint(builtApp{Namespace: "review", Name: "web", Git: true}, "acme"), "--project")
}
