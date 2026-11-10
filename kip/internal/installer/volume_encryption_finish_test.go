package installer

import (
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type finishCluster struct {
	pending     []string
	pendingErr  bool
	settingErr  bool
	pendingFor  int
	claimPolls  int
	volumes     string
	volumesErr  string
	setting     string
	patchOut    string
	patchErr    bool
	keepSetting bool
	recordState string
	recordErr   bool
	commands    []string
}

func (c *finishCluster) Run(command string) (string, error) {
	c.commands = append(c.commands, command)
	switch {
	case command == pendingClaimsQuery:
		c.claimPolls++
		if c.pendingErr {
			return "", errors.New("exit status 1")
		}
		if c.pendingFor >= 0 && c.claimPolls > c.pendingFor {
			return "", nil
		}
		return strings.Join(c.pending, "\n"), nil
	case command == longhornVolumeEncryptionQuery:
		if c.volumesErr != "" {
			return c.volumesErr, errors.New("exit status 1")
		}
		return c.volumes, nil
	case command == turnOnVolumeEncryptionCmd:
		if c.patchErr {
			return c.patchOut, errors.New("exit status 1")
		}
		if !c.keepSetting {
			c.setting = "on"
		}
		return "platformconfig.platform.kipper.run/platform patched", nil
	case strings.HasPrefix(command, "kubectl get platformconfig platform"):
		if c.settingErr {
			return "connection refused", errors.New("exit status 1")
		}
		return settingPrefix + c.setting, nil
	case strings.Contains(command, "patch configmap "+VolumeEncryptionConfigMap):
		if c.recordErr {
			return "", errors.New("exit status 1")
		}
		if strings.Contains(command, `"state":"on"`) {
			c.recordState = "on"
		}
		return "", nil
	}
	return "", errors.New("unexpected command: " + command)
}

func (c *finishCluster) RunStdin(command string, _ io.Reader) (string, error) {
	return "", errors.New("unexpected command: " + command)
}

func volumeLine(name, encrypted, namespace, claim, lastPVCRefAt string) string {
	return strings.Join([]string{name, encrypted, namespace, claim, lastPVCRefAt, "detached"}, "\t")
}

func fastClaimPolls(t *testing.T) {
	t.Helper()
	saved := encryptedClaimsPollInterval
	encryptedClaimsPollInterval = time.Millisecond
	t.Cleanup(func() { encryptedClaimsPollInterval = saved })
}

func enablingRecord() *VolumeEncryptionRecord {
	return &VolumeEncryptionRecord{State: "enabling", StartedAt: "2026-11-10T08:00:00Z", Fingerprint: testVolumeKeyFP}
}

func TestWaitForEncryptedClaimsReportsEveryPlaintextVolume(t *testing.T) {
	fastClaimPolls(t)
	c := &finishCluster{
		pending:    []string{"shop/data-db-0\tlonghorn-single", "other/cache\tlocal-path"},
		pendingFor: 2,
		volumes: strings.Join([]string{
			"Warning: longhorn.io/v1beta1 is deprecated",
			`E1110 08:00:00.000000   12345 memcache.go:265] couldn't get resource list for metrics.k8s.io/v1beta1: the server is currently unable to handle the request`,
			volumeLine("pvc-old", "false", "shop", "old", ""),
			volumeLine("pvc-enc", "true", "shop", "data-db-0", ""),
			volumeLine("pvc-loose", "", "", "", ""),
			volumeLine("pvc-gone", "false", "shop", "uploads", "2026-11-10T08:00:00Z"),
		}, "\n") + "\n",
	}
	plaintext, err := waitForEncryptedClaims(c, time.Second)
	require.NoError(t, err)
	assert.Equal(t, []string{"pvc-gone (claim shop/uploads deleted)", "pvc-loose (no claim)", "shop/old"}, plaintext, "named and sorted as kip status lists them")
	assert.Equal(t, 3, c.claimPolls, "polls until no claim on a Longhorn class is Pending")
}

func TestWaitForEncryptedClaimsIgnoresPendingClaimsOnOtherClasses(t *testing.T) {
	fastClaimPolls(t)
	c := &finishCluster{pending: []string{"other/cache\tlocal-path"}, pendingFor: -1}
	plaintext, err := waitForEncryptedClaims(c, time.Second)
	require.NoError(t, err)
	assert.Empty(t, plaintext)
	assert.Equal(t, 1, c.claimPolls)
}

func TestWaitForEncryptedClaimsTimesOutNamingThePendingClaims(t *testing.T) {
	fastClaimPolls(t)
	c := &finishCluster{pending: []string{"shop/data-db-0\tlonghorn-single", "shop/files\tlonghorn-replicated"}, pendingFor: -1}
	_, err := waitForEncryptedClaims(c, 20*time.Millisecond)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "shop/data-db-0, shop/files are still Pending after 20ms")
	assert.Contains(t, err.Error(), "Encryption stays in progress")
	for _, command := range c.commands {
		assert.NotContains(t, command, "patch", "a timeout changes nothing")
		assert.NotEqual(t, longhornVolumeEncryptionQuery, command)
	}
}

func TestWaitForEncryptedClaimsRefusesUnreadableState(t *testing.T) {
	fastClaimPolls(t)
	_, err := waitForEncryptedClaims(&finishCluster{pendingErr: true}, time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading the Pending volume claims")

	_, err = waitForEncryptedClaims(&finishCluster{pendingFor: 0, volumesErr: "connection refused"}, time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading the Longhorn volumes")
}

func TestTurnOnVolumeEncryptionSetsTheSettingBeforeTheState(t *testing.T) {
	c := &finishCluster{recordState: "enabling"}
	rec := enablingRecord()
	require.NoError(t, turnOnVolumeEncryption(c, rec))
	assert.Equal(t, "on", rec.State)
	assert.Equal(t, "on", c.recordState)
	assert.Equal(t, "on", c.setting)
	setting, record := slices.Index(c.commands, turnOnVolumeEncryptionCmd), slices.IndexFunc(c.commands, func(command string) bool {
		return strings.Contains(command, "patch configmap")
	})
	require.GreaterOrEqual(t, setting, 0)
	assert.Greater(t, record, setting, "the state is recorded only after the setting")

	c = &finishCluster{setting: "on", recordState: "on"}
	rec = enablingRecord()
	rec.State = "on"
	require.NoError(t, turnOnVolumeEncryption(c, rec))
	for _, command := range c.commands {
		assert.NotContains(t, command, "patch configmap", "a record already on is left alone")
	}
}

func TestTurnOnVolumeEncryptionLeavesTheStateWhenTheSettingFails(t *testing.T) {
	cases := []struct {
		name    string
		cluster *finishCluster
		want    string
	}{
		{"no PlatformConfig", &finishCluster{patchErr: true, patchOut: `Error from server (NotFound): platformconfigs.kipper.run "platform" not found`}, "Run 'kip install' to create it"},
		{"kind not served", &finishCluster{patchErr: true, patchOut: `error: the server doesn't have a resource type "platformconfig"`}, "Run 'kip install' to create it"},
		{"fails silently", &finishCluster{patchErr: true, patchOut: ""}, "setting spec.volumeEncryption to on failed: exit status 1"},
		{"rejected", &finishCluster{patchErr: true, patchOut: `The PlatformConfig "platform" is invalid: spec: Invalid value`}, "setting spec.volumeEncryption to on failed: The PlatformConfig \"platform\" is invalid: spec: Invalid value. Encryption stays in progress"},
		{"reads back off", &finishCluster{keepSetting: true, setting: "off"}, `spec.volumeEncryption reads "off" after kip set it to on`},
		{"field dropped by an older definition", &finishCluster{keepSetting: true}, "Run 'kip upgrade' to update the definition"},
		{"read back fails", &finishCluster{settingErr: true}, "reading spec.volumeEncryption"},
	}
	for _, c := range cases {
		rec := enablingRecord()
		err := turnOnVolumeEncryption(c.cluster, rec)
		require.Error(t, err, c.name)
		assert.Contains(t, err.Error(), c.want, c.name)
		assert.Equal(t, "enabling", rec.State, c.name)
		assert.Empty(t, c.cluster.recordState, c.name)
	}
}

func TestTurnOnVolumeEncryptionFinishesOnARerunAfterTheRecordWriteFails(t *testing.T) {
	c := &finishCluster{recordErr: true}
	rec := enablingRecord()
	err := turnOnVolumeEncryption(c, rec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "spec.volumeEncryption is on, but recording that encryption finished failed")
	assert.Equal(t, "enabling", rec.State)
	assert.Equal(t, "on", c.setting)

	c.recordErr = false
	require.NoError(t, turnOnVolumeEncryption(c, rec))
	assert.Equal(t, "on", rec.State)
	assert.Equal(t, "on", c.recordState)
}
