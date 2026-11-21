package installer

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const secretsOn = "Encryption Status: Enabled\nCurrent Rotation Stage: start\nServer Encryption Hashes: All hashes match\n"

// newStorageHost answers the reads encryptNewStorage makes on a server whose
// Longhorn storage was just installed: no record, no kip classes, k3s Secrets
// encrypted, the CSI plugin rolled out and one node that can be stamped.
func newStorageHost(edit func(map[string]string)) *drainHost {
	replies := map[string]string{
		"get configmap " + VolumeEncryptionConfigMap: "",
		"get storageclasses":                         "local-path\t\nlonghorn\t\n",
		"k3s secrets-encrypt status":                 secretsOn,
		"get daemonset longhorn-csi-plugin":          "7\t7\t1\t1\t1\tlonghornio/longhorn-manager:v1.12.2",
		machineIDCommand:                             testMachineID,
		"get nodes -o jsonpath":                      "server-1\n",
	}
	if edit != nil {
		edit(replies)
	}
	return &drainHost{replies: replies}
}

// fakeEnable replaces EnableVolumeEncryption for one test and counts its runs.
func fakeEnable(t *testing.T, res EnableResult, err error) *int {
	t.Helper()
	calls := 0
	old := enableVolumeEncryption
	enableVolumeEncryption = func(_ CommandRunner, opts EnableOptions) (EnableResult, error) {
		calls++
		assert.Nil(t, opts.Confirm, "an install has no one to confirm adopting an unrecorded key")
		assert.Empty(t, opts.Displaced)
		return res, err
	}
	t.Cleanup(func() { enableVolumeEncryption = old })
	return &calls
}

func TestNewLonghornStorageTurnsOnVolumeEncryption(t *testing.T) {
	calls := fakeEnable(t, EnableResult{Fingerprint: testVolumeKeyFP}, nil)
	h := newStorageHost(nil)
	var out bytes.Buffer
	require.NoError(t, encryptNewStorage(h, false, &out))
	assert.Equal(t, 1, *calls)
	assert.Contains(t, out.String(), "Volume encryption is on for new Longhorn volumes. Key fingerprint "+testVolumeKeyFP)
	assert.Contains(t, out.String(), "kip cluster volume-encryption key export --to <file>")
	stamps := h.ranWith("kubectl annotate node")
	require.Len(t, stamps, 1, "the server is stamped as prepared before enable checks it")
	assert.Contains(t, stamps[0], "server-1")
}

func TestNewLonghornStorageWaitsForTheCSIPlugin(t *testing.T) {
	calls := fakeEnable(t, EnableResult{Fingerprint: testVolumeKeyFP}, nil)
	old := csiPluginWait
	csiPluginWait = joinTimeouts{ready: 20 * time.Millisecond, interval: time.Millisecond}
	t.Cleanup(func() { csiPluginWait = old })

	h := newStorageHost(func(r map[string]string) { r["get daemonset longhorn-csi-plugin"] = "" })
	err := encryptNewStorage(h, false, &bytes.Buffer{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "longhorn-csi-plugin")
	assert.Zero(t, *calls, "enable is not attempted before the CSI plugin runs")
}

func TestNewLonghornStorageStaysPlaintextWhenAskedTo(t *testing.T) {
	calls := fakeEnable(t, EnableResult{}, nil)
	var out bytes.Buffer
	require.NoError(t, encryptNewStorage(newStorageHost(nil), true, &out))
	assert.Zero(t, *calls)
	assert.Equal(t, "  ℹ  Volume encryption stays off because you passed --volume-encryption=false. Turn it on later with 'kip cluster volume-encryption enable'\n", out.String())
}

func TestNewLonghornStorageStaysPlaintextWithoutSecretsEncryption(t *testing.T) {
	calls := fakeEnable(t, EnableResult{}, nil)
	h := newStorageHost(func(r map[string]string) {
		r["k3s secrets-encrypt status"] = "Encryption Status: Disabled\n"
	})
	var out bytes.Buffer
	require.NoError(t, encryptNewStorage(h, false, &out))
	assert.Zero(t, *calls)
	assert.Contains(t, out.String(), "Volume encryption stays off because k3s stores this cluster's Secrets unencrypted")
	assert.Contains(t, out.String(), "kip cluster encrypt-secrets")
	assert.Contains(t, out.String(), "kip cluster volume-encryption enable")
	assert.Contains(t, out.String(), "Volumes created before then stay unencrypted")
}

func TestExistingLonghornClassesKeepTheirEncryptionSetting(t *testing.T) {
	for _, class := range []string{"longhorn-single", "longhorn-replicated"} {
		calls := fakeEnable(t, EnableResult{}, nil)
		h := newStorageHost(func(r map[string]string) { r["get storageclasses"] = class + "\t\nlonghorn\t\n" })
		var out bytes.Buffer
		require.NoError(t, encryptNewStorage(h, false, &out), class)
		assert.Zero(t, *calls, "an existing cluster stays as it is until enable runs: %s", class)
		assert.Contains(t, out.String(), "Volume encryption stays as it is on the existing Longhorn storage", class)
		assert.Contains(t, out.String(), "kip cluster volume-encryption enable", class)
		assert.NotContains(t, out.String(), "kip install", "growth reaches the same line: %s", class)
	}
}

// The class renderer reports the missing record for an encrypted kip class.
// Saying encryption stays off here would misrepresent the existing storage.
func TestAnEncryptingClassWithoutARecordPrintsNothing(t *testing.T) {
	calls := fakeEnable(t, EnableResult{}, nil)
	h := newStorageHost(func(r map[string]string) { r["get storageclasses"] = "longhorn-single\ttrue\nlonghorn\t\n" })
	var out bytes.Buffer
	require.NoError(t, encryptNewStorage(h, false, &out))
	assert.Zero(t, *calls)
	assert.Empty(t, out.String())
}

func TestAnUnfinishedEnableIsResumedOnNewStorage(t *testing.T) {
	calls := fakeEnable(t, EnableResult{Fingerprint: testVolumeKeyFP}, nil)
	h := newStorageHost(func(r map[string]string) {
		r["get configmap "+VolumeEncryptionConfigMap] = `{"data":{"state":"enabling","fingerprint":"` + testVolumeKeyFP + `"}}`
		r["get storageclasses"] = "longhorn-single\ttrue\n"
	})
	require.NoError(t, encryptNewStorage(h, false, &bytes.Buffer{}))
	assert.Equal(t, 1, *calls)
}

func TestAnEnabledClusterNeedsNoEnableRun(t *testing.T) {
	calls := fakeEnable(t, EnableResult{}, nil)
	h := newStorageHost(func(r map[string]string) { r["get configmap "+VolumeEncryptionConfigMap] = encryptionRecordOn })
	var out bytes.Buffer
	require.NoError(t, encryptNewStorage(h, false, &out))
	assert.Zero(t, *calls)
	assert.Empty(t, out.String())
}

func TestPlaintextIsRefusedOnceAKeyIsRecorded(t *testing.T) {
	for _, record := range []string{encryptionRecordOn, `{"data":{"state":"enabling","fingerprint":"` + testVolumeKeyFP + `"}}`} {
		calls := fakeEnable(t, EnableResult{}, nil)
		h := newStorageHost(func(r map[string]string) { r["get configmap "+VolumeEncryptionConfigMap] = record })
		err := encryptNewStorage(h, true, &bytes.Buffer{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--volume-encryption=false")
		assert.Contains(t, err.Error(), "cannot be turned off")
		assert.Zero(t, *calls)
	}
}

func TestAFailedEnableStopsTheStorageSetup(t *testing.T) {
	fakeEnable(t, EnableResult{}, errors.New("this cluster is not ready for volume encryption"))
	err := encryptNewStorage(newStorageHost(nil), false, &bytes.Buffer{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "turning on volume encryption for the new Longhorn storage: this cluster is not ready")
}
