package doctor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"text/template"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/getkipper/kipper/kip/internal/installer"
)

func encryptedSnapshot(edit func(*VolumeEncryptionState)) Snapshot {
	state := VolumeEncryptionState{
		Record: &installer.VolumeEncryptionRecord{State: "on", Fingerprint: "25134bdc72c5e564", Exported: true, BackupsChecked: true},
		Key:    installer.VolumeKeyMetadata{Exists: true, HoldsKey: true, Labeled: true},
	}
	if edit != nil {
		edit(&state)
	}
	return Snapshot{Storage: installer.StorageLonghorn, VolumeEncryption: state, Missing: map[Part]error{}}
}

func checkEncryption(t *testing.T, snap Snapshot) Result {
	t.Helper()
	r, ok := CheckVolumeEncryption(snap)
	require.True(t, ok)
	assert.Equal(t, "volume-encryption", r.ID)
	return r
}

func TestCheckVolumeEncryptionPassesWhenTheKeyAndPinAreInPlace(t *testing.T) {
	r := checkEncryption(t, encryptedSnapshot(nil))
	assert.Equal(t, Pass, r.Status, r.Message)
	assert.Contains(t, r.Message, "on")
}

func TestCheckVolumeEncryptionIsLeftOutOnLocalStorage(t *testing.T) {
	snap := encryptedSnapshot(nil)
	snap.Storage = installer.StorageLocal
	_, ok := CheckVolumeEncryption(snap)
	assert.False(t, ok)
}

func TestCheckVolumeEncryptionPassesWhenEncryptionIsOff(t *testing.T) {
	r := checkEncryption(t, encryptedSnapshot(func(s *VolumeEncryptionState) { *s = VolumeEncryptionState{} }))
	assert.Equal(t, Pass, r.Status)
	assert.Contains(t, r.Message, "off")
}

func TestCheckVolumeEncryptionIsNotCheckedWithoutItsReads(t *testing.T) {
	snap := encryptedSnapshot(nil)
	snap.Missing[PartVolumeEncryption] = errors.New("reading ConfigMap kipper-system/volume-encryption failed")
	r := checkEncryption(t, snap)
	assert.Equal(t, Skip, r.Status)
	assert.Contains(t, r.Message, string(PartVolumeEncryption))

	snap = encryptedSnapshot(nil)
	snap.Missing[PartStorage] = errors.New("refused")
	assert.Equal(t, Skip, checkEncryption(t, snap).Status)
}

func TestCheckVolumeEncryptionFails(t *testing.T) {
	cases := map[string]struct {
		edit func(*VolumeEncryptionState)
		want []string
	}{
		"record not in kip's form": {func(s *VolumeEncryptionState) { s.Record.Fingerprint = "" }, []string{"ConfigMap kipper-system/volume-encryption", "not in the form kip writes"}},
		"key Secret missing":       {func(s *VolumeEncryptionState) { s.Key = installer.VolumeKeyMetadata{} }, []string{"Secret longhorn-system/longhorn-crypto", "is missing"}},
		"key Secret without a key": {func(s *VolumeEncryptionState) { s.Key.HoldsKey = false }, []string{"Secret longhorn-system/longhorn-crypto", "holds no key"}},
		"pin policy missing":       {func(s *VolumeEncryptionState) { s.PinMissing = []string{"ValidatingAdmissionPolicy"} }, []string{"ValidatingAdmissionPolicy " + installer.ShareManagerPinPolicyName + " is missing"}},
		"pin binding changed":      {func(s *VolumeEncryptionState) { s.PinDrift = "ValidatingAdmissionPolicyBinding" }, []string{"ValidatingAdmissionPolicyBinding " + installer.ShareManagerPinPolicyName + " differs from the one kip ships"}},
		"share manager off the servers": {func(s *VolumeEncryptionState) {
			s.OffServer = []installer.OffServerShareManager{{Pod: "share-manager-pvc-a", Node: "worker-1", Volume: "pvc-a"}, {Pod: "share-manager-pvc-b", Node: "worker-2", Volume: "pvc-b"}}
		}, []string{"2 encrypted share managers run outside the server nodes", "share-manager-pvc-a on worker-1", "share-manager-pvc-b on worker-2"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := checkEncryption(t, encryptedSnapshot(c.edit))
			assert.Equal(t, Fail, r.Status, r.Message)
			for _, want := range c.want {
				assert.Contains(t, r.Message, want)
			}
			assert.Contains(t, r.Message, "kip status")
		})
	}
}

func TestCheckVolumeEncryptionWarns(t *testing.T) {
	cases := map[string]struct {
		edit func(*VolumeEncryptionState)
		want string
	}{
		"key Secret unlabeled":    {func(s *VolumeEncryptionState) { s.Key.Labeled = false }, "lacks its backup exclusion label"},
		"key Secret last-applied": {func(s *VolumeEncryptionState) { s.Key.LastApplied = true }, "last-applied annotation"},
		"enable not finished":     {func(s *VolumeEncryptionState) { s.Record.State = "enabling" }, "has not finished"},
		"key being replaced":      {func(s *VolumeEncryptionState) { s.Record.ReplacingKey = true }, "replacing the volume encryption key"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := checkEncryption(t, encryptedSnapshot(c.edit))
			assert.Equal(t, Warn, r.Status, r.Message)
			assert.Contains(t, r.Message, c.want)
		})
	}
}

func TestCheckVolumeEncryptionLeavesThePinAloneUntilEnableFinishes(t *testing.T) {
	r := checkEncryption(t, encryptedSnapshot(func(s *VolumeEncryptionState) {
		s.Record.State = "enabling"
		s.PinMissing = []string{"ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"}
		s.OffServer = []installer.OffServerShareManager{{Pod: "share-manager-pvc-a", Node: "worker-1"}}
	}))
	assert.Equal(t, Warn, r.Status, r.Message)
	assert.NotContains(t, r.Message, "missing")
	assert.NotContains(t, r.Message, "outside the server nodes")
}

func TestCheckVolumeEncryptionReportsEveryProblemAtTheWorstStatus(t *testing.T) {
	r := checkEncryption(t, encryptedSnapshot(func(s *VolumeEncryptionState) {
		s.Key.Labeled = false
		s.PinDrift = "ValidatingAdmissionPolicy"
	}))
	assert.Equal(t, Fail, r.Status)
	assert.Contains(t, r.Message, "lacks its backup exclusion label")
	assert.Contains(t, r.Message, "differs from the one kip ships")
}

// shippedPinJSON returns kip's share-manager pin policy and binding as the API
// server serves them, with its defaults filled in.
func shippedPinJSON(t *testing.T) (string, string) {
	t.Helper()
	data, err := os.ReadFile("../installer/policies/" + installer.ShareManagerPinPolicyName + ".yaml")
	require.NoError(t, err)
	docs := strings.Split(string(data), "\n---\n")
	var policy, binding map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(docs[0]), &policy))
	require.NoError(t, yaml.Unmarshal([]byte(docs[1]), &binding))
	constraints := policy["spec"].(map[string]any)["matchConstraints"].(map[string]any)
	constraints["matchPolicy"] = "Equivalent"
	for _, r := range constraints["resourceRules"].([]any) {
		r.(map[string]any)["scope"] = "*"
	}
	p, _ := json.Marshal(policy)
	b, _ := json.Marshal(binding)
	return string(p), string(b)
}

const shareManagerEnvValue = "unrelated-setting-value"

const shareManagerPodsJSON = `{"items":[{"metadata":{"name":"share-manager-pvc-a","uid":"uid-a"},"spec":{"nodeName":"worker-1",
	"containers":[{"name":"s","env":[{"name":"EXAMPLE_SETTING","value":"` + shareManagerEnvValue + `"},{"name":"ENCRYPTED","value":"True"}]}]},
	"status":{"phase":"Running"}}]}`

// kubectlPrinter renders obj with the command's Go template, or returns its
// JSON if no template is present. It appends each result to printed.
func kubectlPrinter(t *testing.T, obj string, printed *[]string) func(string) string {
	return func(cmd string) string {
		out := obj
		if _, tmpl, ok := strings.Cut(cmd, "-o go-template='"); ok {
			var data map[string]any
			require.NoError(t, json.Unmarshal([]byte(obj), &data))
			parsed, err := template.New("output").Parse(strings.TrimSuffix(tmpl, "'"))
			require.NoError(t, err)
			var b bytes.Buffer
			require.NoError(t, parsed.Execute(&b, data))
			out = b.String()
		}
		*printed = append(*printed, out)
		return out
	}
}

// encryptedRunnerPrinting extends healthyRunner with volume encryption, the
// shipped pin and one encrypted share manager on a worker. It appends each
// share-manager query result to printed.
func encryptedRunnerPrinting(t *testing.T, printed *[]string) *routedRunner {
	policy, binding := shippedPinJSON(t)
	runner := healthyRunner()
	runner.routes = append([][3]any{
		{"get configmap volume-encryption", `{"data":{"state":"on","fingerprint":"25134bdc72c5e564","exported":"true","backupsChecked":"true"}}`, nil},
		{"get secret longhorn-crypto", "secret\nlabeled\nkey\n", nil},
		{"validatingadmissionpolicybindings", binding, nil},
		{"validatingadmissionpolicies", policy, nil},
		{"get pods -l longhorn.io/component=share-manager", kubectlPrinter(t, shareManagerPodsJSON, printed), nil},
		{"get nodes -l", "node/server-1\n", nil},
	}, runner.routes...)
	return runner
}

func encryptedRunner(t *testing.T) *routedRunner {
	return encryptedRunnerPrinting(t, &[]string{})
}

func TestFetchOverSSH_ReadsVolumeEncryptionWithoutTheKey(t *testing.T) {
	var printed []string
	runner := encryptedRunnerPrinting(t, &printed)

	snap := FetchOverSSH(runner)

	require.Empty(t, snap.Missing)
	state := snap.VolumeEncryption
	require.NotNil(t, state.Record)
	assert.Equal(t, "on", state.Record.State)
	assert.Equal(t, installer.VolumeKeyMetadata{Exists: true, HoldsKey: true, Labeled: true}, state.Key)
	assert.Empty(t, state.PinMissing)
	assert.Empty(t, state.PinDrift)
	require.Len(t, state.OffServer, 1)
	assert.Equal(t, "worker-1", state.OffServer[0].Node)
	for _, cmd := range runner.commands {
		if strings.Contains(cmd, "longhorn-crypto") {
			assert.Equal(t, installer.VolumeKeyMetadataQuery, cmd)
		}
	}
	require.NotEmpty(t, printed)
	for _, out := range printed {
		assert.NotContains(t, out, shareManagerEnvValue, "the share-manager read keeps to the fields it needs")
	}
}

func TestFetchOverSSH_ReportsAMissingPin(t *testing.T) {
	runner := encryptedRunner(t)
	runner.routes = append([][3]any{{"validatingadmissionpolicies", "", nil}}, runner.routes...)

	snap := FetchOverSSH(runner)

	require.Empty(t, snap.Missing)
	assert.Equal(t, []string{"ValidatingAdmissionPolicy"}, snap.VolumeEncryption.PinMissing)
}

func TestFetchOverSSH_ReportsAChangedPin(t *testing.T) {
	runner := encryptedRunner(t)
	runner.routes = append([][3]any{{"validatingadmissionpolicybindings", `{"spec":{"policyName":"kipper-longhorn-share-manager-pin","validationActions":["Warn"]}}`, nil}}, runner.routes...)

	snap := FetchOverSSH(runner)

	assert.Equal(t, "ValidatingAdmissionPolicyBinding", snap.VolumeEncryption.PinDrift)
}

func TestFetchOverSSH_ReadsNoMoreWithoutARecord(t *testing.T) {
	runner := healthyRunner()

	snap := FetchOverSSH(runner)

	require.Empty(t, snap.Missing)
	assert.Nil(t, snap.VolumeEncryption.Record)
	for _, cmd := range runner.commands {
		assert.NotContains(t, cmd, "longhorn-crypto")
		assert.NotContains(t, cmd, "share-manager")
	}
}

func TestFetchOverSSH_SkipsVolumeEncryptionOnLocalStorage(t *testing.T) {
	runner := encryptedRunner(t)
	runner.routes = append([][3]any{{"{.spec.storage}", installer.StorageLocal, nil}}, runner.routes...)

	FetchOverSSH(runner)

	for _, cmd := range runner.commands {
		assert.NotContains(t, cmd, "volume-encryption")
	}
}

func TestFetchOverSSH_RecordsAFailedVolumeEncryptionRead(t *testing.T) {
	runner := encryptedRunner(t)
	runner.routes = append([][3]any{{"get pods -l longhorn.io/component=share-manager", "", errors.New("exit status 1")}}, runner.routes...)

	snap := FetchOverSSH(runner)

	require.Contains(t, snap.Missing, PartVolumeEncryption)
	assert.Equal(t, "small", snap.Profile, "a failed part must not stop the others")
}

func TestFetchViaAPI_LeavesVolumeEncryptionToSSH(t *testing.T) {
	cs, dyn := apiClients(t)

	snap := FetchViaAPI(context.Background(), cs, dyn)

	require.Contains(t, snap.Missing, PartVolumeEncryption)
	assert.Contains(t, snap.Missing[PartVolumeEncryption].Error(), "SSH")
}

func TestFetchOverSSH_ReadsOnlyTheRecordWhenItIsMalformed(t *testing.T) {
	runner := encryptedRunner(t)
	runner.routes = append([][3]any{
		{"get configmap volume-encryption", `{"data":{"state":"on"}}`, nil},
		{"longhorn-crypto", "", errors.New("exit status 1")},
	}, runner.routes...)

	snap := FetchOverSSH(runner)

	require.NotContains(t, snap.Missing, PartVolumeEncryption)
	r, _ := CheckVolumeEncryption(snap)
	assert.Equal(t, Fail, r.Status)
	assert.Contains(t, r.Message, "not in the form kip writes")
	for _, cmd := range runner.commands {
		assert.NotContains(t, cmd, "longhorn-crypto")
	}
}

func TestFetchOverSSH_LeavesThePinAloneUntilEnableFinishes(t *testing.T) {
	runner := encryptedRunner(t)
	runner.routes = append([][3]any{
		{"get configmap volume-encryption", `{"data":{"state":"enabling","fingerprint":"25134bdc72c5e564"}}`, nil},
		{"validatingadmissionpolic", "", errors.New("exit status 1")},
		{"share-manager", "", errors.New("exit status 1")},
	}, runner.routes...)

	snap := FetchOverSSH(runner)

	require.NotContains(t, snap.Missing, PartVolumeEncryption)
	r, _ := CheckVolumeEncryption(snap)
	assert.Equal(t, Warn, r.Status, r.Message)
	assert.Contains(t, r.Message, "has not finished")
	for _, cmd := range runner.commands {
		assert.NotContains(t, cmd, "validatingadmissionpolic")
		assert.NotContains(t, cmd, "share-manager")
	}
}
