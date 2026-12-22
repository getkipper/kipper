package backupscope

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/getkipper/kipper/controller/pkg/labels"
)

func TestBackupUsesOnlyTheScopedFiltersVeleroAllowsTogether(t *testing.T) {
	spec := map[string]interface{}{}
	Backup(spec)

	// Velero rejects a backup that mixes these with the scoped filters.
	assert.NotContains(t, spec, "excludedResources")
	assert.NotContains(t, spec, "includedResources")
	assert.NotContains(t, spec, "includeClusterResources")

	assert.Equal(t, toAnySlice(TransientResources()), spec["excludedNamespaceScopedResources"])
	assert.Equal(t, []interface{}{
		"projects.kipper.run",
		"resourceadjustments.kipper.run",
		"platformconfigs.kipper.run",
		"clusteridentities.kipper.run",
	}, spec["includedClusterScopedResources"])
}

func TestBackupOfTheWholeClusterTakesEveryClusterScopedKind(t *testing.T) {
	spec := map[string]interface{}{}
	BackupWholeCluster(spec)

	assert.Equal(t, []interface{}{"*"}, spec["includedClusterScopedResources"])
	assert.Contains(t, spec["excludedNamespaceScopedResources"], "orders.acme.cert-manager.io")
	assert.NotContains(t, spec, "excludedResources")
}

func TestRestoreLeavesKipperClusterObjectsOutByDefault(t *testing.T) {
	spec := map[string]interface{}{}
	Restore(spec, false)

	// Automatic selection allows Velero to restore PVs related to restored PVCs.
	assert.NotContains(t, spec, "includeClusterResources")
	assert.Equal(t, append(toAnySlice(TransientResources()),
		"projects.kipper.run",
		"resourceadjustments.kipper.run",
		"platformconfigs.kipper.run",
		"clusteridentities.kipper.run",
	), spec["excludedResources"])
}

func TestRestoreWithClusterResourcesBringsBackProjectsOnly(t *testing.T) {
	spec := map[string]interface{}{}
	Restore(spec, true)

	assert.Equal(t, true, spec["includeClusterResources"])
	excluded := spec["excludedResources"]
	assert.NotContains(t, excluded, "projects.kipper.run")
	assert.NotContains(t, excluded, "resourceadjustments.kipper.run")
	// A live cluster already has its own identity, and Velero skips existing objects.
	assert.Contains(t, excluded, "platformconfigs.kipper.run")
	assert.Contains(t, excluded, "clusteridentities.kipper.run")
	assert.Contains(t, excluded, "orders.acme.cert-manager.io")
}

func TestExcludedNamespacesKeepVeleroOut(t *testing.T) {
	// Excluding velero prevents backups from reading the MinIO PVC
	// that stores their own output, which can leave them stuck in progress.
	assert.Equal(t, []string{
		"kube-system", "kube-public", "kube-node-lease",
		"monitoring", "keda", "longhorn-system", "traefik", "velero", DrillNamespace, labels.BuildsNamespace,
	}, ExcludedNamespaces())
}

func TestExcludedNamespacesLeaveBuildsOut(t *testing.T) {
	// A build pod's scratch volumes are gone by the time Velero reads them, and the
	// installer recreates everything else the namespace holds.
	assert.Contains(t, ExcludedNamespaces(), labels.BuildsNamespace)
}

func TestTransientResourcesKeepCertificatesAndTheirSecrets(t *testing.T) {
	// A restore needs the Certificate and its Secret. Restoring stale issuance
	// objects can interfere with renewal.
	assert.NotContains(t, TransientResources(), "certificates.cert-manager.io")
	assert.NotContains(t, TransientResources(), "secrets")
}

// TestBackupsLeaveDexSessionsAndKeysOut protects against backup readers using
// signing keys or refresh tokens to create or renew console sessions, and against
// restoring sessions revoked since the backup. Accounts and connectors remain eligible.
func TestBackupsLeaveDexSessionsAndKeysOut(t *testing.T) {
	for _, kind := range []string{
		"authcodes.dex.coreos.com",
		"authrequests.dex.coreos.com",
		"signingkeies.dex.coreos.com",
		"refreshtokens.dex.coreos.com",
		"offlinesessionses.dex.coreos.com",
		"devicerequests.dex.coreos.com",
		"devicetokens.dex.coreos.com",
		"authsessions.dex.coreos.com",
	} {
		assert.Contains(t, TransientResources(), kind)
	}
	for _, kind := range []string{"passwords.dex.coreos.com", "oauth2clients.dex.coreos.com", "connectors.dex.coreos.com", "useridentities.dex.coreos.com"} {
		assert.NotContains(t, TransientResources(), kind)
	}

	restore := map[string]interface{}{}
	Restore(restore, true)
	assert.Contains(t, restore["excludedResources"], "signingkeies.dex.coreos.com", "an older backup must not bring old keys back either")
}

func TestListsAreFreshOnEveryCall(t *testing.T) {
	a := ExcludedNamespaces()
	a[0] = "changed"
	assert.NotEqual(t, "changed", ExcludedNamespaces()[0])

	b := BackedUpClusterResources()
	b[0] = "changed"
	assert.NotEqual(t, "changed", BackedUpClusterResources()[0])
}

func TestCoversFollowsVeleroNamespacePatterns(t *testing.T) {
	for _, tc := range []struct {
		name               string
		included, excluded []string
		covers, mayCover   bool
	}{
		{"no lists", nil, nil, true, true},
		{"star", []string{"*"}, nil, true, true},
		{"name", []string{"shop"}, nil, true, true},
		{"other name", []string{"blog"}, nil, false, false},
		{"prefix glob", []string{"sh*"}, nil, true, true},
		{"single character", []string{"sho?"}, nil, true, true},
		{"bracket range is uncertain", []string{"[r-t]hop"}, nil, false, true},
		{"negated set is uncertain", []string{"[!d]*"}, nil, false, true},
		{"alternatives are uncertain", []string{"{shop,blog}"}, nil, false, true},
		{"uncertain exclusion", []string{"*"}, []string{"[!s]*"}, false, true},
		{"glob for others", []string{"blog-*"}, nil, false, false},
		{"excluded name", nil, []string{"shop"}, false, false},
		{"excluded star", nil, []string{"*"}, false, false},
		{"excluded glob wins", []string{"*"}, []string{"sh*"}, false, false},
		{"excluded glob for others", []string{"*"}, []string{"blog-*"}, true, true},
		{"unparsed inclusion", []string{"[shop"}, nil, false, true},
		{"unparsed exclusion", nil, []string{"[shop"}, false, true},
		{"escape", []string{`sh\op`}, nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.covers, Covers(tc.included, tc.excluded, "shop"), "Covers")
			assert.Equal(t, tc.mayCover, MayCover(tc.included, tc.excluded, "shop"), "MayCover")
		})
	}
}

func TestUnfinishedCountsEveryPhaseThatIsNotAnEnd(t *testing.T) {
	for _, phase := range []string{"", "New", "InProgress", "WaitingForPluginOperations", "Finalizing", "Queued", "ReadyToStart"} {
		assert.True(t, Unfinished(phase), phase)
	}
	for _, phase := range []string{"Completed", "PartiallyFailed", "Failed", "FailedValidation", "Deleting"} {
		assert.False(t, Unfinished(phase), phase)
	}
}

func shareManagerExclusion() map[string]interface{} {
	return map[string]interface{}{"key": ShareManagerLabel, "operator": "NotIn", "values": []interface{}{ShareManagerComponent}}
}

// Longhorn's share-manager pods are recreated from their volume, so no backup
// needs them. Objects without the label still match NotIn.
func TestBackupLeavesShareManagerPodsOut(t *testing.T) {
	spec := map[string]interface{}{}
	Backup(spec)
	assert.Equal(t, map[string]interface{}{"matchExpressions": []interface{}{shareManagerExclusion()}}, spec["labelSelector"])
	assert.NotContains(t, spec, "orLabelSelectors")

	spec = map[string]interface{}{}
	BackupWholeCluster(spec)
	assert.Equal(t, map[string]interface{}{"matchExpressions": []interface{}{shareManagerExclusion()}}, spec["labelSelector"])
}

// Velero allows at most one selector field, so the exclusion extends the
// selector the caller supplied.
func TestBackupAddsTheExclusionToAnExistingSelector(t *testing.T) {
	spec := map[string]interface{}{"labelSelector": map[string]interface{}{
		"matchLabels":      map[string]interface{}{"app": "db"},
		"matchExpressions": []interface{}{map[string]interface{}{"key": "tier", "operator": "Exists"}},
	}}
	Backup(spec)
	assert.Equal(t, map[string]interface{}{
		"matchLabels": map[string]interface{}{"app": "db"},
		"matchExpressions": []interface{}{
			map[string]interface{}{"key": "tier", "operator": "Exists"},
			shareManagerExclusion(),
		},
	}, spec["labelSelector"])

	spec = map[string]interface{}{"orLabelSelectors": []interface{}{
		map[string]interface{}{"matchLabels": map[string]interface{}{"app": "db"}},
		map[string]interface{}{"matchLabels": map[string]interface{}{"app": "web"}},
	}}
	Backup(spec)
	assert.NotContains(t, spec, "labelSelector")
	assert.Equal(t, []interface{}{
		map[string]interface{}{"matchLabels": map[string]interface{}{"app": "db"}, "matchExpressions": []interface{}{shareManagerExclusion()}},
		map[string]interface{}{"matchLabels": map[string]interface{}{"app": "web"}, "matchExpressions": []interface{}{shareManagerExclusion()}},
	}, spec["orLabelSelectors"])

	Backup(spec)
	assert.Len(t, spec["orLabelSelectors"].([]interface{})[0].(map[string]interface{})["matchExpressions"], 1, "a second call adds nothing")
}

// A NotIn requirement for another component still matches share-manager pods,
// so the selector also needs a requirement that excludes share-manager.
func TestBackupExcludesShareManagersPastANotInForAnotherComponent(t *testing.T) {
	other := map[string]interface{}{"key": ShareManagerLabel, "operator": "NotIn", "values": []interface{}{"engine"}}
	spec := map[string]interface{}{"labelSelector": map[string]interface{}{"matchExpressions": []interface{}{other}}}
	Backup(spec)
	assert.Equal(t, []interface{}{other, shareManagerExclusion()}, spec["labelSelector"].(map[string]interface{})["matchExpressions"])

	spec = map[string]interface{}{"orLabelSelectors": []interface{}{
		map[string]interface{}{"matchExpressions": []interface{}{other}},
	}}
	Backup(spec)
	assert.Equal(t, []interface{}{other, shareManagerExclusion()},
		spec["orLabelSelectors"].([]interface{})[0].(map[string]interface{})["matchExpressions"])
}

// Velero rejects both selector fields together, even when orLabelSelectors is empty.
func TestBackupDropsAnEmptyOrSelectorList(t *testing.T) {
	spec := map[string]interface{}{"orLabelSelectors": []interface{}{}}
	Backup(spec)
	assert.NotContains(t, spec, "orLabelSelectors")
	assert.Equal(t, map[string]interface{}{"matchExpressions": []interface{}{shareManagerExclusion()}}, spec["labelSelector"])
}

func TestExcludesShareManagers(t *testing.T) {
	assert.False(t, ExcludesShareManagers(nil))
	assert.False(t, ExcludesShareManagers(map[string]interface{}{"matchExpressions": []interface{}{
		map[string]interface{}{"key": ShareManagerLabel, "operator": "NotIn", "values": []interface{}{"engine"}},
	}}))
	assert.False(t, ExcludesShareManagers(map[string]interface{}{"matchExpressions": []interface{}{
		map[string]interface{}{"key": ShareManagerLabel, "operator": "In", "values": []interface{}{ShareManagerComponent}},
	}}))
	assert.True(t, ExcludesShareManagers(map[string]interface{}{"matchExpressions": []interface{}{
		map[string]interface{}{"key": ShareManagerLabel, "operator": "NotIn", "values": []interface{}{"engine", ShareManagerComponent}},
	}}))
}

func TestLacksShareManagerExclusionFollowsTheAdmissionPolicy(t *testing.T) {
	notIn := map[string]interface{}{"matchExpressions": []interface{}{
		map[string]interface{}{"key": ShareManagerLabel, "operator": "NotIn", "values": []interface{}{ShareManagerComponent}},
	}}
	other := map[string]interface{}{"matchLabels": map[string]interface{}{"app": "shop"}}
	for name, tc := range map[string]struct {
		spec map[string]interface{}
		want bool
	}{
		"no selection at all":                      {map[string]interface{}{}, true},
		"labelSelector with the exclusion":         {map[string]interface{}{"labelSelector": notIn}, false},
		"labelSelector without it":                 {map[string]interface{}{"labelSelector": other}, true},
		"every orLabelSelectors branch has it":     {map[string]interface{}{"orLabelSelectors": []interface{}{notIn, notIn}}, false},
		"one orLabelSelectors branch lacks it":     {map[string]interface{}{"orLabelSelectors": []interface{}{notIn, other}}, true},
		"longhorn-system excluded":                 {map[string]interface{}{"excludedNamespaces": []interface{}{"velero", "longhorn-system"}}, false},
		"a pattern that matches longhorn-system":   {map[string]interface{}{"excludedNamespaces": []interface{}{"longhorn-*"}}, true},
		"only literal names of other namespaces":   {map[string]interface{}{"includedNamespaces": []interface{}{"shop", "db-1"}}, false},
		"longhorn-system included":                 {map[string]interface{}{"includedNamespaces": []interface{}{"shop", "longhorn-system"}}, true},
		"an included pattern":                      {map[string]interface{}{"includedNamespaces": []interface{}{"shop", "long*"}}, true},
		"an empty inclusion list":                  {map[string]interface{}{"includedNamespaces": []interface{}{}}, true},
		"included literal names and the exclusion": {map[string]interface{}{"includedNamespaces": []interface{}{"shop"}, "labelSelector": notIn}, false},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, LacksShareManagerExclusion(tc.spec))
		})
	}
}

func TestRestoreJobsWithoutRunning(t *testing.T) {
	spec := map[string]interface{}{}
	Restore(spec, false)
	RestoreJobsWithoutRunning(spec, nil)

	assert.Contains(t, spec["excludedResources"], "jobs.batch")
	assert.Contains(t, spec["excludedResources"], "signingkeies.dex.coreos.com", "earlier exclusions stay")
	assert.NotContains(t, spec["excludedResources"], "cronjobs.batch")
	assert.Equal(t, map[string]interface{}{"includedResources": []interface{}{"jobs.kipper.run"}}, spec["restoreStatus"])
	assert.Equal(t, map[string]interface{}{"matchExpressions": []interface{}{
		map[string]interface{}{"key": "batch.kubernetes.io/job-name", "operator": "DoesNotExist"},
	}}, spec["labelSelector"])
}

func TestRestoreJobsWithoutRunningKeepsBatchJobsThatWereAskedFor(t *testing.T) {
	for _, requested := range [][]string{{"jobs"}, {"secrets", " jobs.batch"}} {
		spec := map[string]interface{}{}
		Restore(spec, false)
		RestoreJobsWithoutRunning(spec, requested)
		assert.NotContains(t, spec["excludedResources"], "jobs.batch")
		assert.NotContains(t, spec, "labelSelector")
	}
}

func TestRestoreJobsWithoutRunningLeavesOtherKindsUnfiltered(t *testing.T) {
	for requested, filtered := range map[string]bool{"secrets": false, "pods": true} {
		spec := map[string]interface{}{}
		RestoreJobsWithoutRunning(spec, []string{requested})
		_, ok := spec["labelSelector"]
		assert.Equal(t, filtered, ok, requested)
		assert.Contains(t, spec["excludedResources"], "jobs.batch")
	}
}
