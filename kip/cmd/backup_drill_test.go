package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/getkipper/kipper/controller/pkg/backupscope"
	"github.com/getkipper/kipper/kip/internal/installer"
	"github.com/getkipper/kipper/kip/internal/service"
)

func backupObject(name, phase, completed string, included, excluded []interface{}) unstructured.Unstructured {
	spec := map[string]interface{}{}
	if included != nil {
		spec["includedNamespaces"] = included
	}
	if excluded != nil {
		spec["excludedNamespaces"] = excluded
	}
	return unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": name},
		"spec":     spec,
		"status":   map[string]interface{}{"phase": phase, "completionTimestamp": completed},
	}}
}

func TestLatestBackupForPicksTheNewestCompletedBackupCoveringTheNamespace(t *testing.T) {
	backups := []unstructured.Unstructured{
		backupObject("daily-1", "Completed", "2026-10-16T03:05:00Z", nil, []interface{}{"velero"}),
		backupObject("daily-2", "Completed", "2026-10-17T03:05:00Z", nil, []interface{}{"velero"}),
		backupObject("daily-3", "PartiallyFailed", "2026-10-18T03:05:00Z", nil, []interface{}{"velero"}),
		backupObject("other-project", "Completed", "2026-10-18T09:00:00Z", []interface{}{"blog-prod"}, nil),
		backupObject("system", "Completed", "2026-10-18T04:05:00Z", []interface{}{"dex", "kipper-system"}, nil),
		backupObject("running", "InProgress", "", nil, nil),
	}

	got, err := latestBackupFor(backups, false, "shop-prod")
	require.NoError(t, err)
	assert.Equal(t, "daily-2", got.GetName(), "PartiallyFailed and other namespaces' backups do not count")

	got, err = latestBackupFor(backups, false, "blog-prod")
	require.NoError(t, err)
	assert.Equal(t, "other-project", got.GetName())

	got, err = latestBackupFor(backups, true, "shop-prod")
	require.NoError(t, err)
	assert.Equal(t, "daily-3", got.GetName(), "--allow-partial takes the newest finished backup")

	_, err = latestBackupFor(backups, false, "velero")
	assert.Error(t, err, "no backup covers an excluded namespace")
}

func TestAPartiallyFailedBackupNeedsConsent(t *testing.T) {
	good := backupObject("daily-1", "Completed", "2026-10-16T03:05:00Z", nil, nil)
	partial := backupObject("daily-2", "PartiallyFailed", "2026-10-17T03:05:00Z", nil, nil)
	failed := backupObject("daily-3", "Failed", "2026-10-18T03:05:00Z", nil, nil)
	choose := func(name string, allowPartial bool, backups ...unstructured.Unstructured) (string, string, error) {
		var objs []runtime.Object
		for i := range backups {
			b := backups[i].DeepCopy()
			b.SetGroupVersionKind(backupGVR.GroupVersion().WithKind("Backup"))
			b.SetNamespace("velero")
			objs = append(objs, b)
		}
		dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{backupGVR: "BackupList"}, objs...)
		var chosen string
		var err error
		out := captureStdout(t, func() {
			var b *unstructured.Unstructured
			if b, err = chooseDrillBackup(context.Background(), dyn, "shop-prod", name, allowPartial); err == nil {
				chosen = b.GetName()
			}
		})
		return chosen, out, err
	}

	chosen, out, err := choose("", false, good, partial, failed)
	require.NoError(t, err)
	assert.Equal(t, "daily-1", chosen)
	assert.Contains(t, out, "Backup daily-2 (completed 2026-10-17T03:05:00Z) is newer but PartiallyFailed", "an older backup is never used silently")

	chosen, out, err = choose("", true, good, partial, failed)
	require.NoError(t, err)
	assert.Equal(t, "daily-2", chosen)
	assert.Contains(t, out, "daily-2 is PartiallyFailed")

	_, _, err = choose("", false, partial, failed)
	assert.ErrorContains(t, err, "The latest, daily-2, is PartiallyFailed. Pass --allow-partial")
	_, _, err = choose("daily-2", false, good, partial)
	assert.ErrorContains(t, err, "--allow-partial")
	chosen, _, err = choose("daily-2", true, good, partial)
	require.NoError(t, err)
	assert.Equal(t, "daily-2", chosen)
	_, _, err = choose("daily-3", true, failed)
	assert.ErrorContains(t, err, "cannot be restored")

	chosen, out, err = choose("", false, good)
	require.NoError(t, err)
	assert.Equal(t, "daily-1", chosen)
	assert.Empty(t, out)
}

func TestDrillRestoreSpecRestoresOnlyServicesIntoTheDrillNamespace(t *testing.T) {
	spec := drillRestoreSpec("daily-2", "shop-prod", "")

	assert.Equal(t, "daily-2", spec["backupName"])
	assert.Equal(t, []interface{}{"shop-prod"}, spec["includedNamespaces"])
	assert.Equal(t, map[string]interface{}{"shop-prod": drillNamespace}, spec["namespaceMapping"])
	assert.ElementsMatch(t, []interface{}{"pods", "persistentvolumeclaims", "persistentvolumes", "secrets", "configmaps"}, spec["includedResources"],
		"Deployments, ReplicaSets, Jobs, CronJobs, Ingresses and StatefulSets are excluded. Without PVs, Velero skips the step "+
			"that frees each PVC for a fresh volume and the PVC stays bound to a volume that does not exist")
	assert.Equal(t, []interface{}{
		map[string]interface{}{"matchExpressions": []interface{}{map[string]interface{}{"key": "kipper.run/service-type", "operator": "Exists"}}},
		map[string]interface{}{"matchExpressions": []interface{}{map[string]interface{}{"key": "kipper.run/tls-for", "operator": "Exists"}}},
		map[string]interface{}{"matchLabels": map[string]interface{}{"kipper.run/resource-type": "volume-holder"}},
	}, spec["orLabelSelectors"], "Restore only service pods, their credentials, their TLS objects and the shared volumes' holders. Exclude app pods.")
	assert.NotContains(t, spec, "labelSelector", "Velero accepts either labelSelector or orLabelSelectors, but rejects requests containing both.")
	assert.NotContains(t, spec, "includeClusterResources", "the PV behind each restored PVC still gets provisioned")
	assert.Contains(t, spec["excludedResources"], "projects.kipper.run")
}

// restoreSelects reports whether objectLabels matches any of the spec's
// orLabelSelectors, as Velero does for directly selected resources.
func restoreSelects(t *testing.T, spec map[string]interface{}, objectLabels map[string]string) bool {
	t.Helper()
	selectors, ok := spec["orLabelSelectors"].([]interface{})
	require.True(t, ok, "the restore selects objects by orLabelSelectors")
	for _, s := range selectors {
		var sel metav1.LabelSelector
		require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(s.(map[string]interface{}), &sel))
		selector, err := metav1.LabelSelectorAsSelector(&sel)
		require.NoError(t, err)
		if selector.Matches(labels.Set(objectLabels)) {
			return true
		}
	}
	return false
}

// postgresServiceObjects returns representative labels on a Postgres service's
// resources, keyed by object description.
func postgresServiceObjects(service string) map[string]map[string]string {
	return map[string]map[string]string{
		"pod":                {"app": service, "app.kubernetes.io/managed-by": "kipper", "kipper.run/service-type": "postgres"},
		"credentials Secret": {"app": service, "app.kubernetes.io/managed-by": "kipper", "kipper.run/service-type": "postgres"},
		"TLS Secret":         {"app.kubernetes.io/managed-by": "kipper", "kipper.run/tls-for": service},
		"pg_hba ConfigMap":   {"app": service, "app.kubernetes.io/managed-by": "kipper", "kipper.run/tls-for": service},
		"data PVC":           {"app": service},
		"dump PVC":           {"app": service, "app.kubernetes.io/managed-by": "kipper", "kipper.run/dump-for": service},
	}
}

func TestADumpRestoreSelectsOnlyTheNamedServicesObjects(t *testing.T) {
	spec := drillRestoreSpec("daily-2", "shop-prod", "orders")

	assert.Equal(t, map[string]interface{}{"shop-prod": drillNamespace}, spec["namespaceMapping"])
	assert.NotContains(t, spec, "labelSelector", "Velero accepts either labelSelector or orLabelSelectors, but rejects requests containing both.")
	own := postgresServiceObjects("orders")
	for _, object := range []string{"pod", "credentials Secret", "TLS Secret", "pg_hba ConfigMap"} {
		assert.True(t, restoreSelects(t, spec, own[object]), "the restored pod needs the service's %s to start", object)
	}
	for object, objectLabels := range postgresServiceObjects("billing") {
		assert.False(t, restoreSelects(t, spec, objectLabels), "another service's %s stays out of a dump restore", object)
	}
	assert.False(t, restoreSelects(t, spec, map[string]string{"app": "orders"}),
		"an app pod that shares the service's name stays out")
}

func TestADrillStillSelectsEveryService(t *testing.T) {
	spec := drillRestoreSpec("daily-2", "shop-prod", "")

	for _, service := range []string{"orders", "billing"} {
		objects := postgresServiceObjects(service)
		for _, object := range []string{"pod", "credentials Secret", "TLS Secret", "pg_hba ConfigMap"} {
			assert.True(t, restoreSelects(t, spec, objects[object]), "the drill restores %s's %s", service, object)
		}
	}
}

func TestADumpRestoreSubmitsARestoreLimitedToTheService(t *testing.T) {
	clientset := kubefake.NewClientset()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{restoreGVR: "RestoreList"})
	var submitted *unstructured.Unstructured
	dyn.PrependReactor("create", "restores", func(action k8stesting.Action) (bool, runtime.Object, error) {
		submitted = action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
		return true, nil, errors.New("stop after the submission")
	})
	backup := &unstructured.Unstructured{}
	backup.SetName("daily-2")
	var restoreName string

	_, err := restoreIntoDrill(context.Background(), clientset, dyn, &corev1.Namespace{}, backup, "shop-prod", "orders", &restoreName)

	require.Error(t, err)
	require.NotNil(t, submitted)
	spec, _, _ := unstructured.NestedMap(submitted.Object, "spec")
	assert.True(t, restoreSelects(t, spec, postgresServiceObjects("orders")["pod"]))
	assert.False(t, restoreSelects(t, spec, postgresServiceObjects("billing")["pod"]),
		"another service's pod would bring its data and dump volumes into the restore")
}

// submitDrillRestore intercepts the Restore submission and stops before waiting
// for completion. It returns the submitted Restore, any modifier ConfigMap and
// the fake Kubernetes client.
func submitDrillRestore(t *testing.T, service string) (*unstructured.Unstructured, *corev1.ConfigMap, *kubefake.Clientset) {
	t.Helper()
	clientset := kubefake.NewClientset()
	var modifier *corev1.ConfigMap
	clientset.PrependReactor("create", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		modifier = action.(k8stesting.CreateAction).GetObject().(*corev1.ConfigMap)
		return false, nil, nil
	})
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{restoreGVR: "RestoreList"})
	var submitted *unstructured.Unstructured
	dyn.PrependReactor("create", "restores", func(action k8stesting.Action) (bool, runtime.Object, error) {
		submitted = action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
		return true, nil, errors.New("stop after the submission")
	})
	backup := &unstructured.Unstructured{}
	backup.SetName("daily-2")
	var restoreName string

	_, err := restoreIntoDrill(context.Background(), clientset, dyn, &corev1.Namespace{}, backup, "shop-prod", service, &restoreName)

	require.Error(t, err)
	require.NotNil(t, submitted)
	return submitted, modifier, clientset
}

func TestAnIncompleteRestoreSaysHowToInspectIt(t *testing.T) {
	t.Setenv("KIP_CLUSTER", "lab")
	for name, tc := range map[string]struct {
		backupPhase string
		kept        bool
		want        string
	}{
		"retry":                       {"Completed", false, "Run kip backup drill shop --cluster=lab --backup daily --keep to inspect"},
		"retry with a partial backup": {"PartiallyFailed", false, "Run kip backup drill shop --cluster=lab --backup daily --allow-partial --keep to inspect"},
		"kept":                        {"PartiallyFailed", true, "stays in namespace " + drillNamespace + " for inspection. Remove it with kip backup drill shop --cluster=lab --clean"},
	} {
		t.Run(name, func(t *testing.T) {
			clientset := kubefake.NewClientset()
			dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{restoreGVR: "RestoreList"})
			dyn.PrependReactor("create", "restores", func(action k8stesting.Action) (bool, runtime.Object, error) {
				restore := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
				_ = unstructured.SetNestedField(restore.Object, "PartiallyFailed", "status", "phase")
				return false, nil, nil
			})
			backup := &unstructured.Unstructured{Object: map[string]interface{}{"status": map[string]interface{}{"phase": tc.backupPhase}}}
			backup.SetName("daily")
			var restoreName string

			_, err := restoreIntoDrill(context.Background(), clientset, dyn, &corev1.Namespace{}, backup, "shop", "", &restoreName)
			err = withInspectHint(err, backup, "shop", tc.kept)

			require.ErrorContains(t, err, "ended with phase PartiallyFailed")
			assert.ErrorContains(t, err, tc.want)
		})
	}
	other := errors.New("creating restore: refused")
	assert.Equal(t, other, withInspectHint(other, &unstructured.Unstructured{}, "shop", false))
}

func TestADumpRestoreGivesTheRestoredCopySmallRequests(t *testing.T) {
	restore, modifier, clientset := submitDrillRestore(t, "orders")

	require.NotNil(t, modifier, "a 4 GB server may lack capacity to schedule a copy with the source's 500m CPU and 1Gi memory requests")
	assert.Equal(t, "velero", modifier.Namespace, "Velero reads resource modifiers from its own namespace")
	ref, _, _ := unstructured.NestedStringMap(restore.Object, "spec", "resourceModifier")
	assert.Equal(t, map[string]string{"kind": "ConfigMap", "name": modifier.Name}, ref)

	require.Len(t, modifier.Data, 1, "Velero rejects a modifier ConfigMap with more than one key")
	var rules struct {
		Version               string `json:"version"`
		ResourceModifierRules []struct {
			Conditions struct {
				GroupResource string `json:"groupResource"`
			} `json:"conditions"`
			Patches []struct {
				Operation string `json:"operation"`
				Path      string `json:"path"`
				Value     string `json:"value"`
			} `json:"patches"`
		} `json:"resourceModifierRules"`
	}
	for _, data := range modifier.Data {
		require.NoError(t, yaml.Unmarshal([]byte(data), &rules))
	}
	assert.Equal(t, "v1", rules.Version)
	require.Len(t, rules.ResourceModifierRules, 1)
	rule := rules.ResourceModifierRules[0]
	assert.Equal(t, "pods", rule.Conditions.GroupResource)
	require.Len(t, rule.Patches, 1)
	patch := rule.Patches[0]
	assert.Equal(t, "add", patch.Operation, "add replaces the requests and leaves the limits alone")
	assert.Equal(t, "/spec/containers/0/resources/requests", patch.Path, "service pods run one container")
	var requests corev1.ResourceList
	require.NoError(t, json.Unmarshal([]byte(patch.Value), &requests), "Velero passes a value starting with { through as a JSON object")
	assert.LessOrEqual(t, requests.Cpu().MilliValue(), int64(1), "a service may set a CPU limit as low as 1m")
	assert.LessOrEqual(t, requests.Memory().Value(), int64(1<<20), "a request above the service's own limit gets the pod rejected, and no Postgres runs under 1Mi")

	_, err := clientset.CoreV1().ConfigMaps("velero").Get(context.Background(), modifier.Name, metav1.GetOptions{})
	assert.NoError(t, err, "a queued restore fails validation if its modifier is gone when Velero reaches it")
}

func TestADrillRestoresPodsWithTheirOwnRequests(t *testing.T) {
	restore, modifier, _ := submitDrillRestore(t, "")

	assert.Nil(t, modifier)
	_, found, _ := unstructured.NestedFieldNoCopy(restore.Object, "spec", "resourceModifier")
	assert.False(t, found)
}

func TestDrillNetworkPolicyDeniesEverythingButDNSAndTheNamespace(t *testing.T) {
	np := drillNetworkPolicy()

	assert.Equal(t, drillNamespace, np.Namespace)
	assert.Empty(t, np.Spec.PodSelector.MatchLabels, "applies to every pod in the namespace")
	assert.ElementsMatch(t, []string{"Ingress", "Egress"}, []string{string(np.Spec.PolicyTypes[0]), string(np.Spec.PolicyTypes[1])})
	require.Len(t, np.Spec.Ingress, 1)
	require.Len(t, np.Spec.Ingress[0].From, 1)
	assert.NotNil(t, np.Spec.Ingress[0].From[0].PodSelector, "ingress only from the drill's own pods")
	require.Len(t, np.Spec.Egress, 2)
	assert.NotNil(t, np.Spec.Egress[0].To[0].PodSelector, "egress to the drill's own pods")
	assert.Equal(t, int32(53), np.Spec.Egress[1].Ports[0].Port.IntVal, "and to DNS")
	require.Len(t, np.Spec.Egress[1].To, 1, "port 53 only to the cluster's DNS, not to any address")
	dns := np.Spec.Egress[1].To[0]
	assert.Equal(t, map[string]string{"kubernetes.io/metadata.name": "kube-system"}, dns.NamespaceSelector.MatchLabels)
	assert.Equal(t, map[string]string{"k8s-app": "kube-dns"}, dns.PodSelector.MatchLabels)
}

func TestDrillNamespaceStaysOutOfBackups(t *testing.T) {
	assert.Contains(t, backupscope.ExcludedNamespaces(), drillNamespace, "a kept drill never ends up in a nightly backup")
}

func TestParseRowCounts(t *testing.T) {
	counts, err := parseRowCounts("app.public.users|52\nshop.public.or|ders|0\n\n")
	require.NoError(t, err)
	assert.Equal(t, []tableCount{{Table: "app.public.users", Rows: 52}, {Table: "shop.public.or|ders", Rows: 0}}, counts,
		"the count follows the last separator, so a | in a name survives")

	_, err = parseRowCounts("ERROR:  relation does not exist\n")
	assert.Error(t, err)
}

func TestRowCountCommandCountsEveryRowWithoutStatistics(t *testing.T) {
	cmd, script, ok := rowCountCommand("postgres")
	require.True(t, ok)
	assert.Contains(t, cmd[len(cmd)-1], "pg_database", "every database is counted, not only the service's default one")
	assert.Contains(t, cmd[len(cmd)-1], "|| exit", "a failed enumeration fails the check")
	assert.Contains(t, script, "count(*)")
	assert.Contains(t, script, "current_database()")
	assert.NotContains(t, script, "n_live_tup", "statistics read 0 after crash recovery")

	cmd, script, ok = rowCountCommand("mysql")
	require.True(t, ok)
	assert.Contains(t, cmd[len(cmd)-1], "MYSQL_PWD", "the password stays out of the mysql command line")
	assert.Contains(t, cmd[len(cmd)-1], "|| exit", "a failed enumeration fails the check")
	assert.Contains(t, script, "COUNT(*)")
	assert.Contains(t, script, "QUOTE(", "names become escaped string literals")
	assert.Contains(t, script, "REPLACE(table_name, '`', '``')", "and escaped identifiers")

	_, _, ok = rowCountCommand("redis")
	assert.False(t, ok)
}

func TestMappedRestoreLeavesIngressesOutByDefault(t *testing.T) {
	spec, err := restoreSpec("nightly", "", "", "shop:shop-restored", false, false)
	require.NoError(t, err)
	assert.Contains(t, spec["excludedResources"], "ingresses.networking.k8s.io", "a duplicate hostname would confuse Traefik for the live app")
	assert.Contains(t, spec["excludedResources"], "certificates.cert-manager.io", "Excluding Certificates prevents the copy from renewing certificates for the live hostnames.")

	spec, err = restoreSpec("nightly", "", "", "shop:shop-restored", false, true)
	require.NoError(t, err)
	assert.NotContains(t, spec["excludedResources"], "ingresses.networking.k8s.io")
	assert.NotContains(t, spec["excludedResources"], "certificates.cert-manager.io")

	spec, err = restoreSpec("nightly", "shop", "", "", false, false)
	require.NoError(t, err)
	assert.NotContains(t, spec["excludedResources"], "ingresses.networking.k8s.io", "an in-place restore keeps its Ingresses")
	assert.NotContains(t, spec["excludedResources"], "certificates.cert-manager.io")
}

func TestFinishDrillKeepsTheNamespaceWhileTheRestoreStateIsUnknown(t *testing.T) {
	clientset := kubefake.NewClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: drillNamespace}}, minimalRequestsModifier("drill-shop-1"))
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{restoreGVR: "RestoreList"})
	dyn.PrependReactor("get", "restores", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("the server is currently unable to handle the request")
	})

	err := finishDrill(context.Background(), clientset, dyn, &corev1.Namespace{}, "drill-shop-1", "shop")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "--clean")
	_, getErr := clientset.CoreV1().Namespaces().Get(context.Background(), drillNamespace, metav1.GetOptions{})
	assert.NoError(t, getErr, "the namespace stays while the restore may still be writing to it")
	_, getErr = clientset.CoreV1().ConfigMaps("velero").Get(context.Background(), "drill-shop-1", metav1.GetOptions{})
	assert.NoError(t, getErr, "the restore may not have read its modifier yet")
}

func TestFinishDrillDeletesTheNamespaceOnceTheRestoreIsGone(t *testing.T) {
	clientset := kubefake.NewClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: drillNamespace}}, minimalRequestsModifier("drill-shop-1"))
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{restoreGVR: "RestoreList"})

	require.NoError(t, finishDrill(context.Background(), clientset, dyn, &corev1.Namespace{}, "drill-shop-1", "shop"))
	_, getErr := clientset.CoreV1().Namespaces().Get(context.Background(), drillNamespace, metav1.GetOptions{})
	assert.Error(t, getErr)
	_, getErr = clientset.CoreV1().ConfigMaps("velero").Get(context.Background(), "drill-shop-1", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(getErr), "the restore's modifier goes with the drill")
}

func TestFinishDrillSaysHowToRemoveWhatItCouldNotDelete(t *testing.T) {
	t.Setenv("KIP_CLUSTER", "lab")
	for _, kind := range []string{"configmaps", "namespaces"} {
		t.Run(kind, func(t *testing.T) {
			clientset := kubefake.NewClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: drillNamespace}}, minimalRequestsModifier("drill-shop-1"))
			clientset.PrependReactor("delete", kind, func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("the server timed out")
			})
			dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{restoreGVR: "RestoreList"})

			err := finishDrill(context.Background(), clientset, dyn, &corev1.Namespace{}, "drill-shop-1", "shop")

			assert.ErrorContains(t, err, "timed out. Remove the drill with kip backup drill shop --cluster=lab --clean")
		})
	}
}

func TestFinishDrillKeepsAConfigMapItDidNotCreate(t *testing.T) {
	other := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "drill-shop-1", Namespace: "velero"}}
	clientset := kubefake.NewClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: drillNamespace}}, other)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{restoreGVR: "RestoreList"})

	require.NoError(t, finishDrill(context.Background(), clientset, dyn, &corev1.Namespace{}, "drill-shop-1", "shop"))

	_, err := clientset.CoreV1().ConfigMaps("velero").Get(context.Background(), "drill-shop-1", metav1.GetOptions{})
	assert.NoError(t, err)
}

func TestFinishDrillLeavesAnotherDrillAlone(t *testing.T) {
	clientset := kubefake.NewClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: drillNamespace, UID: "tuesday"}}, minimalRequestsModifier("drill-shop-2"))
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{restoreGVR: "RestoreList"})

	require.NoError(t, finishDrill(context.Background(), clientset, dyn, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{UID: "monday"}}, "drill-shop-1", "shop"))

	_, err := clientset.CoreV1().Namespaces().Get(context.Background(), drillNamespace, metav1.GetOptions{})
	assert.NoError(t, err)
	assert.ErrorContains(t, requireOwnDrill(context.Background(), clientset, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{UID: "monday"}}), "replaced by another drill")
	_, err = clientset.CoreV1().ConfigMaps("velero").Get(context.Background(), "drill-shop-2", metav1.GetOptions{})
	assert.NoError(t, err)
}

func TestFinishDrillDeletesOnlyTheNamespaceItCreated(t *testing.T) {
	clientset := kubefake.NewClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: drillNamespace, UID: "monday"}}, minimalRequestsModifier("drill-shop-1"), minimalRequestsModifier("drill-shop-2"))
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{restoreGVR: "RestoreList"})
	var asked metav1.DeleteOptions
	clientset.PrependReactor("delete", "namespaces", func(action k8stesting.Action) (bool, runtime.Object, error) {
		asked = action.(k8stesting.DeleteActionImpl).DeleteOptions
		return true, nil, apierrors.NewConflict(corev1.Resource("namespaces"), drillNamespace, errors.New("the UID in the precondition does not match"))
	})

	require.NoError(t, finishDrill(context.Background(), clientset, dyn, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{UID: "monday"}}, "drill-shop-1", "shop"))

	require.NotNil(t, asked.Preconditions)
	assert.Equal(t, "monday", string(*asked.Preconditions.UID))
	_, err := clientset.CoreV1().ConfigMaps("velero").Get(context.Background(), "drill-shop-2", metav1.GetOptions{})
	assert.NoError(t, err, "the next drill's restore still needs its modifier")
}

func TestARestoredPodIsNotReadOnceItWasReplaced(t *testing.T) {
	monday := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "db-0", Namespace: drillNamespace, UID: "monday"}}
	ran := 0
	exec := func(context.Context, []string, io.Reader, io.Writer, io.Writer) error { ran++; return nil }

	require.NoError(t, onlyInPod(kubefake.NewClientset(monday), monday, exec)(context.Background(), nil, nil, nil, nil))
	assert.Equal(t, 1, ran)

	tuesday := monday.DeepCopy()
	tuesday.UID = "tuesday"
	err := onlyInPod(kubefake.NewClientset(tuesday), monday, exec)(context.Background(), nil, nil, nil, nil)
	require.ErrorContains(t, err, "was replaced")
	assert.Equal(t, 1, ran, "the data would come from another backup")
}

func TestCleanRemovesRestoreModifiersOnceTheRestoresHaveFinished(t *testing.T) {
	other := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "velero-settings", Namespace: "velero"}}
	clientset := kubefake.NewClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: drillNamespace}}, minimalRequestsModifier("drill-shop-1"), other)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{restoreGVR: "RestoreList"})

	require.NoError(t, cleanDrill(context.Background(), clientset, dyn))
	_, getErr := clientset.CoreV1().ConfigMaps("velero").Get(context.Background(), "drill-shop-1", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(getErr), "an interrupted restore-dump leaves its modifier for --clean")
	_, getErr = clientset.CoreV1().ConfigMaps("velero").Get(context.Background(), "velero-settings", metav1.GetOptions{})
	assert.NoError(t, getErr, "other ConfigMaps in the velero namespace stay")
}

func TestUnfinishedRestoresNamesWhatADrillWouldWaitBehind(t *testing.T) {
	restore := func(name, phase string) unstructured.Unstructured {
		r := unstructured.Unstructured{Object: map[string]interface{}{}}
		r.SetName(name)
		if phase != "" {
			_ = unstructured.SetNestedField(r.Object, phase, "status", "phase")
		}
		return r
	}
	got := unfinishedRestores([]unstructured.Unstructured{
		restore("done", "Completed"), restore("stuck", "InProgress"), restore("queued", ""), restore("broken", "PartiallyFailed"),
	})
	assert.Equal(t, []string{"stuck", "queued"}, got)
}

func TestCleanWaitsUntilTheNamespaceIsGone(t *testing.T) {
	clientset := kubefake.NewClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: drillNamespace}})
	require.NoError(t, deleteDrillNamespace(context.Background(), clientset, metav1.DeleteOptions{}))

	assert.NoError(t, waitForDrillNamespaceGone(context.Background(), clientset, time.Second))
}

func TestCleanKeepsWaitingWhileTheNamespaceTerminates(t *testing.T) {
	clientset := kubefake.NewClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: drillNamespace}})
	gets := 0
	clientset.PrependReactor("get", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
		gets++
		if gets < 2 {
			return true, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: drillNamespace}}, nil
		}
		return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, drillNamespace)
	})

	require.NoError(t, waitForDrillNamespaceGone(context.Background(), clientset, time.Minute))
	assert.Equal(t, 2, gets, "a terminating namespace is polled until it is gone")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	stuck := kubefake.NewClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: drillNamespace}})
	assert.ErrorIs(t, waitForDrillNamespaceGone(ctx, stuck, time.Minute), context.Canceled)
}

func TestAFailedDrillRestoreSaysWhatWentWrong(t *testing.T) {
	r := &unstructured.Unstructured{Object: map[string]interface{}{"status": map[string]interface{}{
		"phase": "PartiallyFailed", "errors": int64(2), "warnings": int64(1)}}}
	assert.Equal(t, " (2 errors, 1 warning)", restoreOutcome(r))
	r.Object["status"] = map[string]interface{}{"phase": "Failed", "failureReason": "found a restore with status InProgress during the server starting"}
	assert.Equal(t, " (found a restore with status InProgress during the server starting)", restoreOutcome(r))
	r.Object["status"] = map[string]interface{}{"phase": "PartiallyFailed"}
	assert.Empty(t, restoreOutcome(r))
}

func unschedulablePod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "db-0", Namespace: drillNamespace, UID: "pod-1"},
		Status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{
			Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable,
			Message: "0/1 nodes are available: 1 Insufficient cpu", LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Hour)),
		}}},
	}
}

func TestADrillGivesUpOnAPodTheNodeCannotFit(t *testing.T) {
	t.Setenv("KIP_CLUSTER", "lab")
	grace := drillUnschedulableGrace
	drillUnschedulableGrace = 50 * time.Millisecond
	t.Cleanup(func() { drillUnschedulableGrace = grace })
	clientset := kubefake.NewClientset(unschedulablePod())
	check := unschedulableWatch(clientset, "drill-x")
	ctx := context.Background()

	assert.NoError(t, check(ctx), "an old condition timestamp is not how long kip has seen the pod waiting")
	time.Sleep(60 * time.Millisecond)
	err := check(ctx)
	assert.ErrorContains(t, err, "Insufficient cpu")
	assert.ErrorContains(t, err, "kip stopped waiting for restore drill-x. The restore is still running")
	assert.ErrorContains(t, err, "kip backup restore --cancel drill-x --cluster=lab. Then remove the drill namespace with kip backup drill <namespace> --cluster=lab --clean", "A stuck restore blocks all later restores, so the message gives the command to end it.")
}

func TestAPodThatGetsScheduledResetsTheDrillsPatience(t *testing.T) {
	grace := drillUnschedulableGrace
	drillUnschedulableGrace = 50 * time.Millisecond
	t.Cleanup(func() { drillUnschedulableGrace = grace })
	pod := unschedulablePod()
	clientset := kubefake.NewClientset(pod)
	check := unschedulableWatch(clientset, "drill-x")
	ctx := context.Background()

	require.NoError(t, check(ctx))
	pod.Status.Conditions[0].Status = corev1.ConditionTrue
	_, err := clientset.CoreV1().Pods(drillNamespace).UpdateStatus(ctx, pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	time.Sleep(60 * time.Millisecond)
	require.NoError(t, check(ctx))
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	_, err = clientset.CoreV1().Pods(drillNamespace).UpdateStatus(ctx, pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	assert.NoError(t, check(ctx), "the wait starts again after the pod was schedulable")
}

func TestADrillIsRefusedOnTheNanoProfile(t *testing.T) {
	err := drillProfileAllowed(context.Background(), platformClient(installer.ProfileNano))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nano")
	assert.Contains(t, err.Error(), "kip service restore-dump")

	for _, profile := range []string{installer.ProfileSmall, installer.ProfileMedium, installer.ProfileLarge, installer.ProfileXLarge} {
		assert.NoError(t, drillProfileAllowed(context.Background(), platformClient(profile)), profile)
	}
}

func TestADrillIsAllowedOnAClusterWithoutPlatformConfig(t *testing.T) {
	assert.NoError(t, drillProfileAllowed(context.Background(), platformClient("")))
}

func TestADrillStopsWhenThePlatformConfigCannotBeRead(t *testing.T) {
	refusing := platformClient(installer.ProfileSmall)
	refusing.PrependReactor("get", "platformconfigs", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewServiceUnavailable("the apiserver is busy")
	})
	assert.Error(t, drillProfileAllowed(context.Background(), refusing))
}

func TestAnInterruptedDrillSaysSoInsteadOfContextCanceled(t *testing.T) {
	err := reportInterrupt(fmt.Errorf("waiting for restore drill-shop-1: %w", context.Canceled))
	require.Error(t, err)
	assert.Equal(t, "waiting for restore drill-shop-1: interrupted", err.Error())

	load := fmt.Errorf("database app: %w. Databases listed above were restored. Delete and recreate pg2 before trying again", context.Canceled)
	assert.Equal(t, "database app: interrupted. Databases listed above were restored. Delete and recreate pg2 before trying again",
		reportInterrupt(load).Error(), "the recovery advice around the cancellation stays")

	other := errors.New("restore drill-shop-1 ended with phase Failed")
	assert.Equal(t, other, reportInterrupt(other))
	assert.NoError(t, reportInterrupt(nil))
}

// holderPods returns the labels of a shared Volume's holder and of a
// project's shared storage holder, keyed by description.
func holderPods() map[string]map[string]string {
	return map[string]map[string]string{
		"volume holder":  {"app.kubernetes.io/managed-by": "kipper", "kipper.run/resource-type": "volume-holder", "kipper.run/volume-name": "uploads"},
		"project holder": {"app.kubernetes.io/managed-by": "kipper", "kipper.run/resource-type": "volume-holder", "kipper.run/project": "shop"},
	}
}

func TestADrillRestoresSharedVolumesThroughTheirHolders(t *testing.T) {
	spec := drillRestoreSpec("daily-2", "shop-prod", "")
	for holder, holderLabels := range holderPods() {
		assert.True(t, restoreSelects(t, spec, holderLabels), "the drill restores the %s, and with it the shared claim it mounts", holder)
	}
	assert.False(t, restoreSelects(t, spec, map[string]string{"app.kubernetes.io/managed-by": "kipper", "app": "web"}),
		"app pods stay out")
}

func TestADumpRestoreLeavesSharedVolumesOut(t *testing.T) {
	spec := drillRestoreSpec("daily-2", "shop-prod", "orders")
	for holder, holderLabels := range holderPods() {
		assert.False(t, restoreSelects(t, spec, holderLabels), "a dump restore of one service leaves the %s out", holder)
	}
}

func TestADrillReportsAHolderAsARestoredSharedVolume(t *testing.T) {
	holder := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "volume-holder-uploads", Labels: holderPods()["volume holder"]},
		Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "shared-uploads"}}}}},
	}
	claim, ok := drillHolderClaim(&holder)
	assert.True(t, ok)
	assert.Equal(t, "shared-uploads", claim)

	service := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "db-0", Labels: map[string]string{"kipper.run/service-type": "postgres"}}}
	_, ok = drillHolderClaim(&service)
	assert.False(t, ok, "a service pod gets its row check")
}

func drillClaimIn(name string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: drillNamespace, Name: name, UID: types.UID(name + "-uid")}}
}

func TestADrillGivesUpOnAVolumeLonghornCannotPlace(t *testing.T) {
	t.Setenv("KIP_CLUSTER", "lab")
	grace := drillUnschedulableGrace
	drillUnschedulableGrace = 50 * time.Millisecond
	t.Cleanup(func() { drillUnschedulableGrace = grace })
	clientset := kubefake.NewClientset(drillClaimIn("data-db-0"), drillClaimIn("db-dump"))
	copies := func(_ context.Context, c *corev1.PersistentVolumeClaim) (service.ClaimCopies, error) {
		if c.Name == "db-dump" {
			return service.ClaimCopies{Wanted: 1, Placed: 1}, nil
		}
		return service.ClaimCopies{Wanted: 1, Unscheduled: "ReplicaSchedulingFailure: insufficient storage"}, nil
	}
	check := unplacedWatch(clientset, copies, "drill-x")
	ctx := context.Background()

	assert.NoError(t, check(ctx), "a new volume gets time for Longhorn to place it")
	time.Sleep(60 * time.Millisecond)
	err := check(ctx)
	assert.ErrorContains(t, err, "data-db-0")
	assert.NotContains(t, err.Error(), "db-dump")
	assert.ErrorContains(t, err, "insufficient storage")
	assert.ErrorContains(t, err, "kip stopped waiting for restore drill-x. The restore is still running")
	assert.ErrorContains(t, err, "kip backup restore --cancel drill-x --cluster=lab. Then remove the drill namespace with kip backup drill <namespace> --cluster=lab --clean")
}

func TestADrillWaitsForAVolumeLonghornPlacesLate(t *testing.T) {
	grace := drillUnschedulableGrace
	drillUnschedulableGrace = 50 * time.Millisecond
	t.Cleanup(func() { drillUnschedulableGrace = grace })
	clientset := kubefake.NewClientset(drillClaimIn("data-db-0"))
	placed := false
	copies := func(context.Context, *corev1.PersistentVolumeClaim) (service.ClaimCopies, error) {
		if placed {
			return service.ClaimCopies{Wanted: 2, Placed: 1, Unscheduled: "ReplicaSchedulingFailure: insufficient storage"}, nil
		}
		return service.ClaimCopies{Wanted: 2, Unscheduled: "ReplicaSchedulingFailure: insufficient storage"}, nil
	}
	check := unplacedWatch(clientset, copies, "drill-x")
	ctx := context.Background()

	require.NoError(t, check(ctx))
	placed = true
	time.Sleep(60 * time.Millisecond)
	assert.NoError(t, check(ctx), "one placed copy serves the drill, as a degraded volume does")
	placed = false
	assert.NoError(t, check(ctx), "the wait starts again after a copy was placed")
}

func TestADrillAcceptsAClaimRestoredThroughOneOfTwoHolders(t *testing.T) {
	holder := func(name, claim string) corev1.Pod {
		return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.PodSpec{Volumes: []corev1.Volume{{
			Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim}},
		}}}}
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{podVolumeRestoreGVR: "PodVolumeRestoreList"},
		&unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "velero.io/v1", "kind": "PodVolumeRestore",
			"metadata": map[string]interface{}{"name": "uploads", "namespace": "velero", "labels": map[string]interface{}{"velero.io/restore-name": "drill-1"}},
			"spec":     map[string]interface{}{"volume": "data", "pod": map[string]interface{}{"name": "0--volume-holder-uploads"}},
			"status":   map[string]interface{}{"phase": "Completed"},
		}})
	pods := []corev1.Pod{holder("0--volume-holder-uploads", "volume-uploads"), holder("volume-holder-uploads", "volume-uploads")}
	require.NoError(t, requireVolumesRestored(context.Background(), dyn, "drill-1", pods))

	pods = append(pods, holder("0--volume-holder-media", "volume-media"))
	err := requireVolumesRestored(context.Background(), dyn, "drill-1", pods)
	require.ErrorContains(t, err, "0--volume-holder-media/data")
	assert.NotContains(t, err.Error(), "uploads")
}

func TestADrillReportsVolumesSavedThroughAnAppPod(t *testing.T) {
	saved := func(namespace, pod string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "velero.io/v1", "kind": "PodVolumeBackup",
			"metadata": map[string]interface{}{"name": namespace + "-" + pod, "namespace": "velero", "labels": map[string]interface{}{"velero.io/backup-name": "daily-1", "velero.io/pvc-uid": "c1"}},
			"spec":     map[string]interface{}{"volume": "uploads", "pod": map[string]interface{}{"namespace": namespace, "name": pod}},
		}}
	}
	temporary := saved("shop", "mover")
	temporary.SetLabels(map[string]string{"velero.io/backup-name": "daily-1"})
	kinds := map[schema.GroupVersionResource]string{podVolumeBackupGVR: "PodVolumeBackupList"}
	pods := []corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Name: "db-0"}}}

	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kinds, saved("shop", "db-0"), saved("other", "web-1"), temporary)
	require.NoError(t, requireVolumesCovered(context.Background(), dyn, "daily-1", "shop", pods))

	dyn = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kinds, saved("shop", "db-0"), saved("shop", "web-1"))
	err := requireVolumesCovered(context.Background(), dyn, "daily-1", "shop", pods)
	require.ErrorContains(t, err, "web-1/uploads")
	assert.NotContains(t, err.Error(), "db-0")
}

func TestDrillReportsASharedVolumeOnce(t *testing.T) {
	holder := func(name, claim string) corev1.Pod {
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: holderPods()["volume holder"]},
			Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
			}}}},
		}
	}
	pods := []corev1.Pod{
		holder("0--volume-holder-uploads", "shared-uploads"),
		{ObjectMeta: metav1.ObjectMeta{Name: "db-0"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "db-1"}},
		holder("0--volume-holder-media", "shared-media"),
		holder("volume-holder-uploads", "shared-uploads"),
	}

	var names []string
	for _, pod := range podsToReport(pods) {
		names = append(names, pod.Name)
	}

	assert.Equal(t, []string{"0--volume-holder-uploads", "db-0", "db-1", "0--volume-holder-media"}, names)
}
