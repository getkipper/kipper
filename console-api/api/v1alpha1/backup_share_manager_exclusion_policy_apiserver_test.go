package v1alpha1

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getkipper/kipper/console-api/internal/apiservertest"
	"github.com/getkipper/kipper/controller/pkg/backupscope"
)

const (
	backupExclusionPolicy  = "../../../deploy/policies/kipper-backup-share-manager-exclusion.yaml"
	backupExclusionRefusal = "can include the longhorn-system namespace"
	veleroServerAccount    = "system:serviceaccount:velero:velero-server"
)

// veleroBackupCRD mirrors Velero 1.18's schema for the Backup fields the
// policy reads. Other spec fields are preserved without validation.
const veleroBackupCRD = `
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: backups.velero.io
spec:
  group: velero.io
  names: {kind: Backup, listKind: BackupList, plural: backups, singular: backup}
  scope: Namespaced
  versions:
    - name: v1
      served: true
      storage: true
      schema:
        openAPIV3Schema:
          type: object
          properties:
            spec:
              type: object
              x-kubernetes-preserve-unknown-fields: true
              properties:
                includedNamespaces: {type: array, nullable: true, items: {type: string}}
                excludedNamespaces: {type: array, nullable: true, items: {type: string}}
                labelSelector: &selector
                  type: object
                  nullable: true
                  x-kubernetes-map-type: atomic
                  properties:
                    matchLabels: {type: object, additionalProperties: {type: string}}
                    matchExpressions:
                      type: array
                      x-kubernetes-list-type: atomic
                      items:
                        type: object
                        required: [key, operator]
                        properties:
                          key: {type: string}
                          operator: {type: string}
                          values: {type: array, x-kubernetes-list-type: atomic, items: {type: string}}
                orLabelSelectors:
                  type: array
                  nullable: true
                  items: *selector
`

func TestBackupShareManagerExclusionPolicy(t *testing.T) {
	cfg := apiservertest.Start(t)
	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	admin, err := crclient.New(cfg, crclient.Options{Scheme: s})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	createManifest(ctx, t, admin, []byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"velero"}}`))
	createManifest(ctx, t, admin, []byte(veleroBackupCRD))

	n := 0
	backup := func(spec map[string]interface{}) *unstructured.Unstructured {
		n++
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "velero.io/v1",
			"kind":       "Backup",
			"metadata":   map[string]interface{}{"name": fmt.Sprintf("backup-%d", n), "namespace": "velero"},
			"spec":       spec,
		}}
	}
	refused := func(err error) bool { return err != nil && strings.Contains(err.Error(), backupExclusionRefusal) }
	wholeCluster := func() map[string]interface{} { return map[string]interface{}{"ttl": "720h0m0s"} }

	eventually(t, "the Backup kind was never served", func() error {
		return admin.Create(ctx, backup(wholeCluster()), crclient.DryRunAll)
	})
	early := backup(wholeCluster())
	if err := admin.Create(ctx, early); err != nil {
		t.Fatal(err)
	}
	createManifest(ctx, t, admin, policyFile(t, backupExclusionPolicy))
	eventually(t, "the policy never refused a whole-cluster backup without the exclusion", func() error {
		if err := admin.Create(ctx, backup(wholeCluster())); !refused(err) {
			return fmt.Errorf("want the exclusion refusal, got %v", err)
		}
		return nil
	})

	exclusion := backupscope.ShareManagerSelector
	other := func() map[string]interface{} {
		return map[string]interface{}{"matchLabels": map[string]interface{}{"app": "web"}}
	}

	t.Run("a backup that can include longhorn-system without the exclusion is refused", func(t *testing.T) {
		for name, spec := range map[string]map[string]interface{}{
			"no namespace selection": wholeCluster(),
			"null selectors": {
				"includedNamespaces": nil, "excludedNamespaces": nil, "labelSelector": nil, "orLabelSelectors": nil,
			},
			"an empty inclusion list":                {"includedNamespaces": []interface{}{}},
			"longhorn-system included":               {"includedNamespaces": []interface{}{"apps", "longhorn-system"}},
			"a wildcard inclusion":                   {"includedNamespaces": []interface{}{"*"}},
			"a pattern inclusion":                    {"includedNamespaces": []interface{}{"long?orn-system"}},
			"a pattern exclusion only":               {"excludedNamespaces": []interface{}{"longhorn-*"}},
			"a selector on other labels":             {"labelSelector": other()},
			"an In requirement on the label":         {"labelSelector": map[string]interface{}{"matchExpressions": []interface{}{map[string]interface{}{"key": "longhorn.io/component", "operator": "In", "values": []interface{}{"share-manager"}}}}},
			"a NotIn requirement on another value":   {"labelSelector": map[string]interface{}{"matchExpressions": []interface{}{map[string]interface{}{"key": "longhorn.io/component", "operator": "NotIn", "values": []interface{}{"instance-manager"}}}}},
			"an or-selector branch without it":       {"orLabelSelectors": []interface{}{exclusion(), other()}},
			"the exclusion beside non-empty or-list": {"labelSelector": exclusion(), "orLabelSelectors": []interface{}{other()}},
		} {
			if err := admin.Create(ctx, backup(spec)); !refused(err) {
				t.Errorf("%s: want the exclusion refusal, got %v", name, err)
			}
		}
	})

	t.Run("the backups kip creates are accepted", func(t *testing.T) {
		whole := wholeCluster()
		backupscope.BackupWholeCluster(whole)
		workloads := wholeCluster()
		backupscope.Backup(workloads)
		workloads["excludedNamespaces"] = toInterfaces(backupscope.ExcludedNamespaces())
		project := wholeCluster()
		backupscope.Backup(project)
		project["includedNamespaces"] = []interface{}{"shop-production"}
		branches := wholeCluster()
		branches["orLabelSelectors"] = []interface{}{other(), map[string]interface{}{}}
		backupscope.ExcludeShareManagers(branches)
		for name, spec := range map[string]map[string]interface{}{
			"kip backup create --include-system": whole,
			"kip backup create":                  workloads,
			"a project backup":                   project,
			"or-selectors with the exclusion":    branches,
		} {
			if err := admin.Create(ctx, backup(spec)); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
	})

	t.Run("a backup that cannot include longhorn-system needs no exclusion", func(t *testing.T) {
		for name, spec := range map[string]map[string]interface{}{
			"longhorn-system excluded":         {"excludedNamespaces": []interface{}{"kube-system", "longhorn-system"}},
			"literal namespaces only":          {"includedNamespaces": []interface{}{"apps", "shop-production"}},
			"an older kip's workload backup":   {"excludedNamespaces": toInterfaces(backupscope.ExcludedNamespaces())},
			"an older kip's project backup":    {"includedNamespaces": []interface{}{"shop-production"}, "labelSelector": other()},
			"excluded beside a pattern inside": {"includedNamespaces": []interface{}{"*"}, "excludedNamespaces": []interface{}{"longhorn-system"}},
		} {
			if err := admin.Create(ctx, backup(spec)); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
	})

	t.Run("Velero's own account is not checked, so schedules and synced backups keep working", func(t *testing.T) {
		impersonated := rest.CopyConfig(cfg)
		impersonated.Impersonate = rest.ImpersonationConfig{UserName: veleroServerAccount, Groups: []string{"system:masters"}}
		velero, err := crclient.New(impersonated, crclient.Options{Scheme: s})
		if err != nil {
			t.Fatal(err)
		}
		if err := velero.Create(ctx, backup(wholeCluster())); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a backup created before the policy can still be updated", func(t *testing.T) {
		if err := admin.Get(ctx, crclient.ObjectKeyFromObject(early), early); err != nil {
			t.Fatal(err)
		}
		early.SetLabels(map[string]string{"kipper.run/probe": "1"})
		if err := admin.Update(ctx, early); err != nil {
			t.Fatal(err)
		}
	})
}

func toInterfaces(items []string) []interface{} {
	out := make([]interface{}, len(items))
	for i, item := range items {
		out[i] = item
	}
	return out
}
