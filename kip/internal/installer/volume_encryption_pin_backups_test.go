package installer

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

const pinDenied = `The pods "kipper-share-manager-pin-probe" is invalid: : ValidatingAdmissionPolicy 'kipper-longhorn-share-manager-pin' with binding 'kipper-longhorn-share-manager-pin' denied request: An encrypted shared volume runs only on a server node`

// pinCluster answers the share-manager pin checks and the backup checks.
// Applying kip's policies installs the shipped pin specs with API server
// defaults. The drift callback then simulates changes to those specs.
type pinCluster struct {
	t                       *testing.T
	livePolicy, liveBinding map[string]any
	drift                   func(c *pinCluster)
	stubborn                bool
	replaceErr              string
	installs                int
	replaced                int
	unpinnedOut             string
	unpinnedAdmitted        bool
	admitUnpinnedFor        int
	pinnedRefused           string
	probes                  []string
	schedules               string
	schedulesErr            string
	backups                 string
	backupsErr              string
	record                  map[string]string
	commands                []string
}

func pinFor(t *testing.T) *pinCluster {
	return &pinCluster{t: t, unpinnedOut: pinDenied, record: map[string]string{"backupsChecked": "false"}}
}

// shippedPinSpecs returns the embedded policy and binding specs with the
// fields the API server adds by default.
func shippedPinSpecs(t *testing.T) (map[string]any, map[string]any) {
	data, err := admissionPolicies.ReadFile("policies/" + shareManagerPinPolicyName + ".yaml")
	require.NoError(t, err)
	docs := strings.Split(string(data), "\n---\n")
	var policy, binding map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(docs[0]), &policy))
	require.NoError(t, yaml.Unmarshal([]byte(docs[1]), &binding))
	spec := policy["spec"].(map[string]any)
	constraints := spec["matchConstraints"].(map[string]any)
	constraints["matchPolicy"] = "Equivalent"
	for _, r := range constraints["resourceRules"].([]any) {
		r.(map[string]any)["scope"] = "*"
	}
	return spec, binding["spec"].(map[string]any)
}

func specJSON(spec map[string]any) (string, error) {
	if spec == nil {
		return `Error from server (NotFound): not found`, errors.New("exit status 1")
	}
	b, _ := json.Marshal(map[string]any{"spec": spec})
	return string(b), nil
}

func (c *pinCluster) Run(command string) (string, error) {
	c.commands = append(c.commands, command)
	switch {
	case command == "kubectl get validatingadmissionpolicy "+shareManagerPinPolicyName+" --request-timeout=30s -o json":
		return specJSON(c.livePolicy)
	case command == "kubectl get validatingadmissionpolicybinding "+shareManagerPinPolicyName+" --request-timeout=30s -o json":
		return specJSON(c.liveBinding)
	case strings.Contains(command, "spec.maxCopies"):
		return "offer=1", nil
	case strings.Contains(command, "kubectl get nodes"):
		return "node/server-1\n", nil
	case strings.Contains(command, "kubectl apply -f -"):
		if strings.Contains(command, "name: "+shareManagerPinPolicyName) {
			c.installs++
			c.livePolicy, c.liveBinding = shippedPinSpecs(c.t)
			if c.drift != nil {
				c.drift(c)
			}
		}
		return "", nil
	case command == backupSchedulesQuery:
		if c.schedulesErr != "" {
			return c.schedulesErr, errors.New("exit status 1")
		}
		return c.schedules, nil
	case command == unfinishedBackupsQuery:
		if c.backupsErr != "" {
			return c.backupsErr, errors.New("exit status 1")
		}
		return c.backups, nil
	case strings.Contains(command, "patch configmap "+VolumeEncryptionConfigMap):
		c.record["backupsChecked"] = "true"
		return "", nil
	}
	return "", errors.New("unexpected command: " + command)
}

func (c *pinCluster) RunStdin(command string, stdin io.Reader) (string, error) {
	c.commands = append(c.commands, command)
	body, _ := io.ReadAll(stdin)
	if command == "kubectl replace --save-config --request-timeout=30s -f - 2>&1" && strings.Contains(string(body), "name: "+shareManagerPinPolicyName) {
		c.replaced++
		if c.replaceErr != "" {
			return c.replaceErr, errors.New("exit status 1")
		}
		c.livePolicy, c.liveBinding = shippedPinSpecs(c.t)
		if c.stubborn {
			c.drift(c)
		}
		return "", nil
	}
	if command != shareManagerPinProbeCmd {
		return "", errors.New("unexpected command: " + command)
	}
	c.probes = append(c.probes, string(body))
	if strings.Contains(string(body), "node-role.kubernetes.io/control-plane") {
		if c.pinnedRefused != "" {
			return c.pinnedRefused, errors.New("exit status 1")
		}
		return `pod/kipper-share-manager-pin-probe created (server dry run)`, nil
	}
	if c.admitUnpinnedFor > 0 {
		c.admitUnpinnedFor--
		return `pod/kipper-share-manager-pin-probe created (server dry run)`, nil
	}
	if c.unpinnedAdmitted {
		return `pod/kipper-share-manager-pin-probe created (server dry run)`, nil
	}
	return c.unpinnedOut, errors.New("exit status 1")
}

func TestVerifyShareManagerPinWaitsForANewPolicyToTakeEffect(t *testing.T) {
	c := pinFor(t)
	c.admitUnpinnedFor = 2
	require.NoError(t, verifyShareManagerPin(c), "the API server activates a policy shortly after it is written")
	assert.Equal(t, 0, c.admitUnpinnedFor)
}

func TestVerifyShareManagerPinProvesThePolicyDeniesOnlyUnpinnedPods(t *testing.T) {
	c := pinFor(t)
	require.NoError(t, verifyShareManagerPin(c))
	assert.Equal(t, 1, c.installs, "kip's policies are applied every time")
	assert.Zero(t, c.replaced, "a pin that matches is left as applied")
	require.Len(t, c.probes, 2)
	assert.NotContains(t, c.probes[0], "nodeSelector", "the first probe selects no node")
	assert.Contains(t, c.probes[1], `"node-role.kubernetes.io/control-plane":"true"`)
	for _, probe := range c.probes {
		assert.Contains(t, probe, `"namespace":"longhorn-system"`)
		assert.Contains(t, probe, `"longhorn.io/component":"share-manager"`)
		assert.Contains(t, probe, `{"name":"ENCRYPTED","value":"True"}`)
	}
}

func TestVerifyShareManagerPinRefusesALivePinThatDiffersFromTheShippedOne(t *testing.T) {
	drifts := map[string]func(c *pinCluster){
		"looser validation": func(c *pinCluster) {
			c.livePolicy["validations"].([]any)[0].(map[string]any)["expression"] = "has(object.spec.nodeSelector)"
		},
		"extra match condition": func(c *pinCluster) {
			c.livePolicy["matchConditions"] = append(c.livePolicy["matchConditions"].([]any), map[string]any{"name": "dry", "expression": "request.dryRun"})
		},
		"excluded resources": func(c *pinCluster) {
			c.livePolicy["matchConstraints"].(map[string]any)["excludeResourceRules"] = []any{map[string]any{"resources": []any{"pods"}}}
		},
		"narrower object selector": func(c *pinCluster) {
			c.livePolicy["matchConstraints"].(map[string]any)["objectSelector"].(map[string]any)["matchExpressions"] = []any{map[string]any{"key": "x", "operator": "Exists"}}
		},
		"selector label named scope": func(c *pinCluster) {
			c.livePolicy["matchConstraints"].(map[string]any)["namespaceSelector"].(map[string]any)["matchLabels"].(map[string]any)["scope"] = "storage"
		},
		"selector label named matchPolicy": func(c *pinCluster) {
			c.livePolicy["matchConstraints"].(map[string]any)["objectSelector"].(map[string]any)["matchLabels"].(map[string]any)["matchPolicy"] = "x"
		},
		"rule scope narrowed": func(c *pinCluster) {
			c.livePolicy["matchConstraints"].(map[string]any)["resourceRules"].([]any)[0].(map[string]any)["scope"] = "Cluster"
		},
		"exact match policy": func(c *pinCluster) {
			c.livePolicy["matchConstraints"].(map[string]any)["matchPolicy"] = "Exact"
		},
		"failure ignored": func(c *pinCluster) { c.livePolicy["failurePolicy"] = "Ignore" },
		"binding warns":   func(c *pinCluster) { c.liveBinding["validationActions"] = []any{"Warn"} },
		"binding narrowed": func(c *pinCluster) {
			c.liveBinding["matchResources"] = map[string]any{"namespaceSelector": map[string]any{"matchLabels": map[string]any{"x": "y"}}}
		},
		"binding names another policy": func(c *pinCluster) { c.liveBinding["policyName"] = "other" },
	}
	for name, drift := range drifts {
		c := pinFor(t)
		c.drift = drift
		require.NoError(t, verifyShareManagerPin(c), name)
		assert.Equal(t, 1, c.replaced, "%s: the drifted pin is replaced with the shipped one", name)
		assert.Len(t, c.probes, 2, name)

		c = pinFor(t)
		c.drift, c.stubborn = drift, true
		err := verifyShareManagerPin(c)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "differs from the one kip ships", name)
		assert.Empty(t, c.probes, name)
	}
}

func TestVerifyShareManagerPinReportsAReadFailureWithoutReplacing(t *testing.T) {
	c := pinFor(t)
	c.drift = func(c *pinCluster) { c.livePolicy = nil }
	err := verifyShareManagerPin(c)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading ValidatingAdmissionPolicy "+shareManagerPinPolicyName)
	assert.Zero(t, c.replaced)
	assert.Empty(t, c.probes)
}

func TestVerifyShareManagerPinRefusesWhenTheReplaceFails(t *testing.T) {
	c := pinFor(t)
	c.drift = func(c *pinCluster) { c.livePolicy["failurePolicy"] = "Ignore" }
	c.replaceErr = `Error from server (Conflict): the object has been modified`
	err := verifyShareManagerPin(c)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "with the one kip ships failed: Error from server (Conflict)")
	assert.Equal(t, 1, c.replaced)
	assert.Empty(t, c.probes)
}

func TestCheckBackupsForEncryptionPointsAtUpgradeOnceBackupsWereChecked(t *testing.T) {
	c := pinFor(t)
	c.schedules = scheduleList(scheduleBare)
	c.record["backupsChecked"] = "true"
	rec := VolumeEncryptionRecord{State: "enabling", Fingerprint: testVolumeKeyFP, BackupsChecked: true}
	err := checkBackupsForEncryption(c, &rec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "velero/hand-made")
	assert.Contains(t, err.Error(), "Run 'kip upgrade', which rewrites the schedules kip installed")
	assert.NotContains(t, err.Error(), "stops at")
}

func TestVerifyShareManagerPinNeverPointsAtUpgradeForAPolicyItJustApplied(t *testing.T) {
	c := pinFor(t)
	c.unpinnedAdmitted = true
	err := verifyShareManagerPin(c)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "admitted")
	assert.NotContains(t, err.Error(), "kip upgrade")
	assert.Contains(t, err.Error(), "run this command again")
}

func TestVerifyShareManagerPinKeepsTheErrorWhenKubectlPrintsNothing(t *testing.T) {
	c := pinFor(t)
	c.drift = func(c *pinCluster) { c.livePolicy["failurePolicy"] = "Ignore" }
	c.replaceErr = " "
	err := verifyShareManagerPin(c)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "with the one kip ships failed: exit status 1")

	c = pinFor(t)
	c.unpinnedOut = ""
	err = verifyShareManagerPin(c)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed for another reason: exit status 1")

	c = pinFor(t)
	c.pinnedRefused = " "
	err = verifyShareManagerPin(c)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not start: exit status 1")
}

func TestVerifyShareManagerPinRefusesAPolicyThatDoesNotWork(t *testing.T) {
	cases := []struct {
		name    string
		cluster *pinCluster
		want    string
	}{
		{"admits an unpinned pod", func() *pinCluster { c := pinFor(t); c.unpinnedAdmitted = true; return c }(), "admitted"},
		{"refused by something else", func() *pinCluster {
			c := pinFor(t)
			c.unpinnedOut = `Error from server (Forbidden): pods "x" is forbidden: violates PodSecurity "restricted:latest"`
			return c
		}(), "violates PodSecurity"},
		{"denied by another policy", func() *pinCluster {
			c := pinFor(t)
			c.unpinnedOut = strings.ReplaceAll(pinDenied, "'kipper-longhorn-share-manager-pin'", "'other'")
			return c
		}(), "failed for another reason"},
		{"refuses a pinned pod", func() *pinCluster { c := pinFor(t); c.pinnedRefused = pinDenied; return c }(), "refused a share-manager pod that selects a server node"},
		{"policy gone after apply", func() *pinCluster {
			c := pinFor(t)
			c.drift, c.stubborn = func(c *pinCluster) { c.livePolicy = nil }, true
			return c
		}(), "reading ValidatingAdmissionPolicy " + shareManagerPinPolicyName},
	}
	for _, c := range cases {
		err := verifyShareManagerPin(c.cluster)
		require.Error(t, err, c.name)
		assert.Contains(t, err.Error(), c.want, c.name)
	}
}

const (
	scheduleExcluding  = `{"metadata":{"namespace":"velero","name":"daily"},"spec":{"template":{"labelSelector":{"matchExpressions":[{"key":"longhorn.io/component","operator":"NotIn","values":["share-manager"]}]}}}}`
	scheduleOrBranches = `{"metadata":{"namespace":"velero","name":"split"},"spec":{"template":{"orLabelSelectors":[{"matchExpressions":[{"key":"longhorn.io/component","operator":"NotIn","values":["share-manager"]}]},{"matchLabels":{"app":"db"},"matchExpressions":[{"key":"longhorn.io/component","operator":"NotIn","values":["share-manager"]}]}]}}}`
	scheduleEmptyOr    = `{"metadata":{"namespace":"velero","name":"empty-or"},"spec":{"template":{"orLabelSelectors":[],"labelSelector":{"matchExpressions":[{"key":"longhorn.io/component","operator":"NotIn","values":["share-manager"]}]}}}}`
	scheduleBare       = `{"metadata":{"namespace":"velero","name":"hand-made"},"spec":{"template":{"includedNamespaces":["shop"]}}}`
	scheduleOneBranch  = `{"metadata":{"namespace":"other","name":"half"},"spec":{"template":{"orLabelSelectors":[{"matchExpressions":[{"key":"longhorn.io/component","operator":"NotIn","values":["share-manager"]}]},{"matchLabels":{"app":"db"}}]}}}`
)

func scheduleList(items ...string) string {
	return `{"apiVersion":"v1","items":[` + strings.Join(items, ",") + `]}`
}

func TestCheckBackupsForEncryptionRecordsSchedulesThatExcludeShareManagers(t *testing.T) {
	for name, c := range map[string]*pinCluster{
		"excluding schedules": func() *pinCluster {
			c := pinFor(t)
			c.schedules = "Warning: something deprecated\n" + scheduleList(scheduleExcluding, scheduleOrBranches, scheduleEmptyOr)
			c.backups = "velero/daily-1\tCompleted\n"
			return c
		}(),
		"no schedules": func() *pinCluster { c := pinFor(t); c.schedules = scheduleList(); return c }(),
		"no Velero": func() *pinCluster {
			c := pinFor(t)
			c.schedulesErr = `error: the server doesn't have a resource type "schedules"`
			c.backupsErr = `error: the server doesn't have a resource type "backups"`
			return c
		}(),
	} {
		rec := VolumeEncryptionRecord{State: "enabling", Fingerprint: testVolumeKeyFP}
		require.NoError(t, checkBackupsForEncryption(c, &rec), name)
		assert.True(t, rec.BackupsChecked, name)
		assert.Equal(t, "true", c.record["backupsChecked"], name)
	}

	c := pinFor(t)
	c.schedules = scheduleList(scheduleExcluding)
	rec := VolumeEncryptionRecord{State: "enabling", Fingerprint: testVolumeKeyFP, BackupsChecked: true}
	require.NoError(t, checkBackupsForEncryption(c, &rec))
	assert.NotContains(t, strings.Join(c.commands, "\n"), "patch configmap", "an earlier check is not written again")
	assert.Contains(t, c.commands, backupSchedulesQuery, "a resume checks again")
}

func TestCheckBackupsForEncryptionRefusesBackupsThatCouldCopyShareManagers(t *testing.T) {
	cases := []struct {
		name    string
		cluster *pinCluster
		want    []string
	}{
		{"schedules without the exclusion", func() *pinCluster {
			c := pinFor(t)
			c.schedules = scheduleList(scheduleExcluding, scheduleBare, scheduleOneBranch)
			return c
		}(), []string{"velero/hand-made, other/half", "longhorn.io/component NotIn (share-manager)", "Encryption is in progress", "'kip upgrade' stops at the Longhorn StorageClasses until enable has checked the backups"}},
		{"schedules unreadable", func() *pinCluster { c := pinFor(t); c.schedulesErr = "connection refused"; return c }(), []string{"reading the Velero schedules"}},
		{"schedules not JSON", func() *pinCluster { c := pinFor(t); c.schedules = "<html>"; return c }(), []string{"reading the Velero schedules"}},
		{"backup running in another namespace", func() *pinCluster {
			c := pinFor(t)
			c.schedules = scheduleList(scheduleExcluding)
			c.backups = "other-velero/daily-2\tInProgress\n"
			return c
		}(), []string{"other-velero/daily-2"}},
	}
	for _, c := range cases {
		rec := VolumeEncryptionRecord{State: "enabling", Fingerprint: testVolumeKeyFP}
		err := checkBackupsForEncryption(c.cluster, &rec)
		require.Error(t, err, c.name)
		for _, want := range c.want {
			assert.Contains(t, err.Error(), want, c.name)
		}
		assert.False(t, rec.BackupsChecked, c.name)
		assert.Equal(t, "false", c.cluster.record["backupsChecked"], c.name)
	}
}

func TestBackupQueriesListEveryNamespace(t *testing.T) {
	assert.Contains(t, backupSchedulesQuery, " -A ")
	assert.Contains(t, unfinishedBackupsQuery, " -A ")
	assert.Contains(t, unfinishedBackupsQuery, "{.metadata.namespace}/{.metadata.name}")
}

func TestCheckBackupsForEncryptionOnAClusterThatIsOnScansSchedulesButNotRunningBackups(t *testing.T) {
	c := pinFor(t)
	c.schedules = scheduleList(scheduleExcluding)
	c.backups = "velero/daily-1\tInProgress\n"
	rec := VolumeEncryptionRecord{State: "on", Fingerprint: testVolumeKeyFP}
	require.NoError(t, checkBackupsForEncryption(c, &rec), "a scheduled backup on a cluster that is on is no reason to refuse")
	assert.True(t, rec.BackupsChecked)
	assert.Equal(t, "true", c.record["backupsChecked"])

	c = pinFor(t)
	c.schedules = scheduleList(scheduleBare)
	rec = VolumeEncryptionRecord{State: "on", Fingerprint: testVolumeKeyFP}
	err := checkBackupsForEncryption(c, &rec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "velero/hand-made")
	assert.Contains(t, err.Error(), "Encryption is on, but until enable has checked the backups, 'kip upgrade' stops at a Longhorn StorageClass that needs repair and may not reach the schedules. Add the label selector requirement")
	assert.NotContains(t, err.Error(), "in progress")
}

func TestRefuseUnfinishedBackupsExplainsABackupVeleroHasNotStarted(t *testing.T) {
	c := pinFor(t)
	c.backups = "velero/manual-1\t\nvelero/nightly-2\tNew\n"
	err := refuseUnfinishedBackups(c)
	require.Error(t, err)
	for _, want := range []string{
		"velero/manual-1, velero/nightly-2",
		"Velero has not started them",
		"backup storage move or a repository key reset",
		"'kip backup storage set'", "'kip backup repository-key reset'",
		"delete the backups with 'kip backup delete manual-1', 'kip backup delete nightly-2'",
	} {
		assert.Contains(t, err.Error(), want)
	}
	assert.NotContains(t, err.Error(), "Wait until", "waiting cannot finish a backup Velero never starts")

	c = pinFor(t)
	c.backups = "velero/manual-1\tNew\nvelero/daily-3\tInProgress\n"
	err = refuseUnfinishedBackups(c)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Velero has not started velero/manual-1")
	assert.Contains(t, err.Error(), "delete the backup with 'kip backup delete manual-1'")
	assert.Contains(t, err.Error(), "Wait until velero/daily-3 completes or fails")

	c = pinFor(t)
	c.backups = "other/half\tNew\n"
	err = refuseUnfinishedBackups(c)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "kip backup delete", "kip backup delete only reaches the velero namespace")

	c = pinFor(t)
	c.backups = "velero/daily-3\tInProgress\n"
	err = refuseUnfinishedBackups(c)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Wait until it completes or fails")
	assert.NotContains(t, err.Error(), "not started")
}
