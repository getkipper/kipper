package installer

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const encryptedVolumes = "pvc-1\ttrue\tshop\tdata-db-0\t\tattached\npvc-2\ttrue\t\t\t\tdetached\n"

var (
	freshVolumeKey   = base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", volumeKeyRawBytes)))
	freshVolumeKeyFP = VolumeKeyFingerprint([]byte(freshVolumeKey))
	enableNow        = time.Date(2026, 11, 10, 8, 30, 0, 0, time.FixedZone("EET", 2*3600))
)

// preconditionCluster simulates a ready cluster with configurable Pending
// claims and Velero backups.
type preconditionCluster struct {
	*readyCluster
	pending, backups string
	failPending      bool
	backupsOut       string
	failBackups      bool
}

func (c *preconditionCluster) Run(command string) (string, error) {
	switch command {
	case pendingClaimsQuery:
		if c.failPending {
			return "", errors.New("connection refused")
		}
		return c.pending, nil
	case unfinishedBackupsQuery:
		if c.failBackups {
			return c.backupsOut, errors.New("exit status 1")
		}
		return c.backups, nil
	}
	return c.readyCluster.Run(command)
}

func TestEnablePreconditionsPassOnAReadyClusterWithNothingInFlight(t *testing.T) {
	for name, c := range map[string]*preconditionCluster{
		"nothing pending": {readyCluster: healthyReadyCluster()},
		"other classes and finished backups": {readyCluster: healthyReadyCluster(),
			pending: "shop/cache-0\tlocal-path\n",
			backups: "daily-1\tCompleted\ndaily-2\tPartiallyFailed\ndaily-3\tFailed\ndaily-4\tFailedValidation\ndaily-5\tDeleting\n"},
		"no Velero": {readyCluster: healthyReadyCluster(), failBackups: true,
			backupsOut: `error: the server doesn't have a resource type "backups"`},
	} {
		assert.NoError(t, enablePreconditions(c), name)
	}
}

func TestEnablePreconditionsRefuseWhatEnableCannotRunPast(t *testing.T) {
	notReady := healthyReadyCluster()
	notReady.secrets = "Encryption Status: Disabled\n"
	cases := []struct {
		name    string
		cluster *preconditionCluster
		want    []string
	}{
		{"not ready", &preconditionCluster{readyCluster: notReady}, []string{"not ready for volume encryption"}},
		{"pending single", &preconditionCluster{readyCluster: healthyReadyCluster(), pending: "shop/data-0\tlonghorn-single\n"}, []string{"shop/data-0 is Pending"}},
		{"pending replicated", &preconditionCluster{readyCluster: healthyReadyCluster(), pending: "shop/data-0\tlonghorn-replicated\nshop/data-1\tlonghorn-single\n"}, []string{"shop/data-0, shop/data-1 are Pending"}},
		{"pending unreadable", &preconditionCluster{readyCluster: healthyReadyCluster(), failPending: true}, []string{"reading the Pending volume claims"}},
		{"backup running", &preconditionCluster{readyCluster: healthyReadyCluster(), backups: "daily-1\tCompleted\ndaily-2\tInProgress\n"}, []string{"backup has not finished: daily-2"}},
		{"backup not picked up", &preconditionCluster{readyCluster: healthyReadyCluster(), backups: "manual-1\t\n"}, []string{"manual-1"}},
		{"backups unreadable", &preconditionCluster{readyCluster: healthyReadyCluster(), failBackups: true, backupsOut: "connection refused"}, []string{"reading the Velero backups"}},
	}
	for _, c := range cases {
		err := enablePreconditions(c.cluster)
		require.Error(t, err, c.name)
		for _, want := range c.want {
			assert.Contains(t, err.Error(), want, c.name)
		}
	}
}

func refuseConfirm(t *testing.T) func(string) error {
	return func(string) error {
		t.Fatal("no confirmation is needed")
		return nil
	}
}

func assertEnablingRecord(t *testing.T, s *volumeKeyServer, got VolumeEncryptionRecord, fingerprint string) {
	t.Helper()
	want := VolumeEncryptionRecord{State: "enabling", StartedAt: "2026-11-10T06:30:00Z", Fingerprint: fingerprint}
	assert.Equal(t, want, got)
	assert.Equal(t, map[string]string{
		"state": "enabling", "startedAt": "2026-11-10T06:30:00Z", "fingerprint": fingerprint,
		"exported": "false", "replacingKey": "false", "backupsChecked": "false",
	}, s.record)
	assert.Equal(t, map[string]any{"velero.io/exclude-from-backup": "true"}, s.recordLabels)
}

func TestEstablishVolumeKeyCreatesAKeyOnAClusterWithoutOne(t *testing.T) {
	s := &volumeKeyServer{generate: freshVolumeKey}
	rec, err := establishVolumeKey(s, nil, enableKeyOptions{Confirm: refuseConfirm(t), Now: enableNow})
	require.NoError(t, err)
	assertEnablingRecord(t, s, rec, freshVolumeKeyFP)
	assert.Len(t, s.applied, 1, "only the record goes through stdin")
}

func TestEstablishVolumeKeyReplacesAnEmptyValueAtTheVersionItRead(t *testing.T) {
	empty := keySecret(testVolumeKey)
	empty["data"].(map[string]any)["CRYPTO_KEY_VALUE"] = ""
	s := &volumeKeyServer{secret: empty, generate: freshVolumeKey}
	rec, err := establishVolumeKey(s, nil, enableKeyOptions{Now: enableNow})
	require.NoError(t, err)
	assertEnablingRecord(t, s, rec, freshVolumeKeyFP)
	assert.Contains(t, strings.Join(s.commands, "\n"), "awk -v rv=1 ")
}

func TestEstablishVolumeKeyReusesAKeyWhenNoEncryptedVolumeExists(t *testing.T) {
	s := &volumeKeyServer{secret: keySecret(testVolumeKey)}
	rec, err := establishVolumeKey(s, nil, enableKeyOptions{Confirm: refuseConfirm(t), Now: enableNow})
	require.NoError(t, err)
	assertEnablingRecord(t, s, rec, testVolumeKeyFP)
	assert.NotContains(t, strings.Join(s.commands, "\n"), "/dev/urandom")
	assert.Len(t, s.applied, 1, "only the record is written")
}

func TestEstablishVolumeKeyRewritesTheSettingsAroundTheKeyItAdopts(t *testing.T) {
	wrongCipher := keySecret(testVolumeKey)
	wrongCipher["data"].(map[string]any)["CRYPTO_KEY_CIPHER"] = b64("aes-cbc")
	unlabeled := keySecret(testVolumeKey)
	delete(unlabeled["metadata"].(map[string]any), "labels")
	for name, secret := range map[string]map[string]any{
		"wrong cipher":  wrongCipher,
		"unlabeled":     unlabeled,
		"last applied":  withLastApplied(keySecret(testVolumeKey)),
		"settings gone": {"metadata": map[string]any{"resourceVersion": "1"}, "data": map[string]any{"CRYPTO_KEY_VALUE": b64(testVolumeKey)}},
	} {
		t.Run(name, func(t *testing.T) {
			s := &volumeKeyServer{secret: secret}
			rec, err := establishVolumeKey(s, nil, enableKeyOptions{Now: enableNow})
			require.NoError(t, err)
			assertEnablingRecord(t, s, rec, testVolumeKeyFP)
			assert.Contains(t, s.commands, "kubectl replace -f - >/dev/null 2>&1")
			live, err := readVolumeKeySecret(s)
			require.NoError(t, err)
			assert.True(t, live.holds([]byte(testVolumeKey)))
		})
	}
}

func TestEstablishVolumeKeyAsksBeforeAdoptingAKeyEncryptedVolumesMayUse(t *testing.T) {
	var note string
	s := &volumeKeyServer{secret: keySecret(testVolumeKey), volumes: encryptedVolumes}
	rec, err := establishVolumeKey(s, nil, enableKeyOptions{Now: enableNow, Confirm: func(n string) error {
		note = n
		return nil
	}})
	require.NoError(t, err)
	assertEnablingRecord(t, s, rec, testVolumeKeyFP)
	assert.Contains(t, note, "fingerprint "+testVolumeKeyFP)
	assert.Contains(t, note, "2 encrypted Longhorn volumes exist (1 attached)")
	assert.Contains(t, note, "cannot tell whether every one of them was created with this key")
	assert.Contains(t, note, "k3s etcd snapshot")

	s = &volumeKeyServer{secret: withLastApplied(keySecret(testVolumeKey)), volumes: encryptedVolumes}
	rec, err = establishVolumeKey(s, nil, enableKeyOptions{Now: enableNow, Confirm: func(string) error { return nil }})
	require.NoError(t, err, "a confirmed key is rewritten as kip writes it")
	assertEnablingRecord(t, s, rec, testVolumeKeyFP)
	live, err := readVolumeKeySecret(s)
	require.NoError(t, err)
	assert.True(t, live.holds([]byte(testVolumeKey)))

	for name, confirm := range map[string]func(string) error{
		"declined":    func(string) error { return errors.New("canceled") },
		"no terminal": nil,
	} {
		s := &volumeKeyServer{secret: withLastApplied(keySecret(testVolumeKey)), volumes: encryptedVolumes}
		_, err := establishVolumeKey(s, nil, enableKeyOptions{Now: enableNow, Confirm: confirm})
		require.Error(t, err, name)
		assert.Nil(t, s.record, name)
		assert.Empty(t, s.applied, "%s: the Secret is left as it was", name)
	}
}

func TestEstablishVolumeKeyReplacesAnotherValueOnlyWithItsSavedCopyAndNoVolumes(t *testing.T) {
	short := keySecret("hunter2")
	saved := keyFile(t, "hunter2", 0o600)

	s := &volumeKeyServer{secret: short, generate: freshVolumeKey}
	_, err := establishVolumeKey(s, nil, enableKeyOptions{Now: enableNow})
	require.ErrorContains(t, err, "--displaced <file>")
	assert.Nil(t, s.record)
	assert.NotContains(t, strings.Join(s.commands, "\n"), "/dev/urandom")

	s = &volumeKeyServer{secret: keySecret("hunter2"), generate: freshVolumeKey}
	_, err = establishVolumeKey(s, nil, enableKeyOptions{Now: enableNow, Displaced: keyFile(t, "hunter3", 0o600)})
	require.ErrorContains(t, err, "does not hold what the Secret")
	assert.Nil(t, s.record)

	s = &volumeKeyServer{secret: keySecret("hunter2"), generate: freshVolumeKey, volumes: encryptedVolumes}
	_, err = establishVolumeKey(s, nil, enableKeyOptions{Now: enableNow, Displaced: saved})
	require.ErrorContains(t, err, "pvc-2 (no claim), shop/data-db-0")
	assert.Nil(t, s.record)

	s = &volumeKeyServer{secret: keySecret("hunter2"), generate: freshVolumeKey}
	rec, err := establishVolumeKey(s, nil, enableKeyOptions{Now: enableNow, Displaced: saved})
	require.NoError(t, err)
	assertEnablingRecord(t, s, rec, freshVolumeKeyFP)
}

func TestEstablishVolumeKeyMintsNothingWhileEncryptedVolumesNeedAMissingKey(t *testing.T) {
	empty := keySecret(testVolumeKey)
	delete(empty["data"].(map[string]any), "CRYPTO_KEY_VALUE")
	for name, s := range map[string]*volumeKeyServer{
		"no Secret":          {volumes: encryptedVolumes, generate: freshVolumeKey},
		"empty value":        {secret: empty, volumes: encryptedVolumes, generate: freshVolumeKey},
		"volumes unreadable": {failVolumes: true, generate: freshVolumeKey},
	} {
		_, err := establishVolumeKey(s, nil, enableKeyOptions{Now: enableNow})
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "Nothing was changed", name)
		assert.Nil(t, s.record, name)
		assert.NotContains(t, strings.Join(s.commands, "\n"), "/dev/urandom", name)
	}
}

func TestEstablishVolumeKeyNeverOverwritesWhatChangedAfterItsRead(t *testing.T) {
	s := &volumeKeyServer{generate: freshVolumeKey, race: keySecret(otherVolumeKey)}
	_, err := establishVolumeKey(s, nil, enableKeyOptions{Now: enableNow})
	require.ErrorContains(t, err, "nothing was overwritten")
	assert.Nil(t, s.record)
	live, err := readVolumeKeySecret(s)
	require.NoError(t, err)
	assert.Equal(t, otherVolumeKey, string(live.Value))

	empty := keySecret(testVolumeKey)
	empty["data"].(map[string]any)["CRYPTO_KEY_VALUE"] = ""
	changed := keySecret(otherVolumeKey)
	changed["metadata"].(map[string]any)["resourceVersion"] = "2"
	s = &volumeKeyServer{secret: empty, generate: freshVolumeKey, race: changed}
	_, err = establishVolumeKey(s, nil, enableKeyOptions{Now: enableNow})
	require.ErrorContains(t, err, "nothing was overwritten")
	assert.Nil(t, s.record)
}

func TestEstablishVolumeKeyRecordsNothingItCannotReadBack(t *testing.T) {
	s := &volumeKeyServer{generate: "not-a-key"}
	_, err := establishVolumeKey(s, nil, enableKeyOptions{Now: enableNow})
	require.ErrorContains(t, err, "Nothing was recorded")
	assert.Nil(t, s.record)

	s = &volumeKeyServer{generate: freshVolumeKey, failRecord: true}
	_, err = establishVolumeKey(s, nil, enableKeyOptions{Now: enableNow})
	require.ErrorContains(t, err, "creating ConfigMap")
}

func TestEstablishVolumeKeyRecordsAnAdoptedKeyOnlyWhenTheRewriteHoldsIt(t *testing.T) {
	unlabeled := keySecret(testVolumeKey)
	delete(unlabeled["metadata"].(map[string]any), "labels")
	s := &volumeKeyServer{secret: unlabeled, keepSecret: true}
	_, err := establishVolumeKey(s, nil, enableKeyOptions{Now: enableNow})
	require.ErrorContains(t, err, "Nothing was recorded")
	assert.Nil(t, s.record)

	unlabeled = keySecret(testVolumeKey)
	delete(unlabeled["metadata"].(map[string]any), "labels")
	s = &volumeKeyServer{secret: unlabeled, overwrite: keySecret(otherVolumeKey)}
	_, err = establishVolumeKey(s, nil, enableKeyOptions{Now: enableNow})
	require.ErrorContains(t, err, "changed while kip rewrote it")
	assert.Nil(t, s.record)
}

func TestEstablishVolumeKeyRecordsNothingThatChangedWhileTheOperatorWasAsked(t *testing.T) {
	changed := keySecret(otherVolumeKey)
	changed["metadata"].(map[string]any)["resourceVersion"] = "2"
	for name, after := range map[string]map[string]any{"another key": changed, "deleted": nil} {
		s := &volumeKeyServer{secret: keySecret(testVolumeKey), volumes: encryptedVolumes}
		_, err := establishVolumeKey(s, nil, enableKeyOptions{Now: enableNow, Confirm: func(string) error {
			s.secret = after
			return nil
		}})
		require.ErrorContains(t, err, "Nothing was recorded", name)
		assert.Nil(t, s.record, name)
		assert.Equal(t, after, s.secret, name)
	}
}

func TestEstablishVolumeKeyNeverOverwritesARecordCreatedMeanwhile(t *testing.T) {
	s := &volumeKeyServer{generate: freshVolumeKey, record: map[string]string{"state": "enabling", "fingerprint": "0123456789abcdef"}}
	_, err := establishVolumeKey(s, nil, enableKeyOptions{Now: enableNow})
	require.ErrorContains(t, err, "Run the command again, which records it")
	assert.Contains(t, err.Error(), "fingerprint "+freshVolumeKeyFP)
	assert.Equal(t, map[string]string{"state": "enabling", "fingerprint": "0123456789abcdef"}, s.record)
}

func TestPatchVolumeEncryptionRecordRefusesAValueThatWouldLeaveTheQuotes(t *testing.T) {
	s := &volumeKeyServer{record: onRecord()}
	require.Error(t, patchVolumeEncryptionRecord(s, map[string]string{"state": "on' -p '{}"}))
	assert.Empty(t, s.commands)
	require.NoError(t, patchVolumeEncryptionRecord(s, map[string]string{"backupsChecked": "true"}))
	assert.Equal(t, "true", s.record["backupsChecked"])
}

func TestEstablishVolumeKeyRefusesAResourceVersionItCannotPutOnTheCommandLine(t *testing.T) {
	empty := keySecret(testVolumeKey)
	empty["data"].(map[string]any)["CRYPTO_KEY_VALUE"] = ""
	empty["metadata"].(map[string]any)["resourceVersion"] = "1' ; rm -rf /"
	s := &volumeKeyServer{secret: empty, generate: freshVolumeKey}
	_, err := establishVolumeKey(s, nil, enableKeyOptions{Now: enableNow})
	require.ErrorContains(t, err, "without a resource version it can use")
	assert.NotContains(t, strings.Join(s.commands, "\n"), "/dev/urandom")
}

func TestEstablishVolumeKeyChecksTheSecretAgainstAnExistingRecord(t *testing.T) {
	enabling := ParseVolumeEncryptionRecord(map[string]string{"state": "enabling", "fingerprint": testVolumeKeyFP, "startedAt": "2026-11-09T22:00:00Z"})
	on := ParseVolumeEncryptionRecord(onRecord())
	for name, rec := range map[string]VolumeEncryptionRecord{"enabling": enabling, "on": on} {
		s := &volumeKeyServer{secret: keySecret(testVolumeKey)}
		got, err := establishVolumeKey(s, &rec, enableKeyOptions{Now: enableNow})
		require.NoError(t, err, name)
		assert.Equal(t, rec, got, name)
		assert.Empty(t, s.applied, name)
	}

	cases := []struct {
		name   string
		rec    VolumeEncryptionRecord
		secret map[string]any
		want   string
	}{
		{"missing", enabling, nil, "kip cluster volume-encryption key import"},
		{"other key", enabling, keySecret(otherVolumeKey), "key export --to <saved>"},
		{"unlabeled", on, func() map[string]any {
			s := keySecret(testVolumeKey)
			delete(s["metadata"].(map[string]any), "labels")
			return s
		}(), "does not hold the recorded key"},
		{"replacing", ParseVolumeEncryptionRecord(map[string]string{"state": "enabling", "fingerprint": testVolumeKeyFP, "replacingKey": "true"}), keySecret(testVolumeKey), "replacing the volume encryption key"},
		{"unknown state", ParseVolumeEncryptionRecord(map[string]string{"state": "off", "fingerprint": testVolumeKeyFP}), keySecret(testVolumeKey), "not in the form kip writes"},
	}
	for _, c := range cases {
		s := &volumeKeyServer{secret: c.secret, generate: freshVolumeKey}
		_, err := establishVolumeKey(s, &c.rec, enableKeyOptions{Now: enableNow})
		require.Error(t, err, c.name)
		assert.Contains(t, err.Error(), c.want, c.name)
		assert.Empty(t, s.applied, c.name)
		assert.NotContains(t, strings.Join(s.commands, "\n"), "/dev/urandom", c.name)
	}
}

func TestGenerateVolumeKeyCmdWritesTheKeyWithKipsSettings(t *testing.T) {
	create, err := generateVolumeKeyCmd("")
	require.NoError(t, err)
	assert.Contains(t, create, "head -c 64 /dev/urandom")
	assert.Contains(t, create, "[ ${#k} -eq 88 ]")
	for field, value := range volumeKeySettings {
		assert.Contains(t, create, " --from-literal="+field+"="+value)
	}
	assert.Contains(t, create, "--from-file=CRYPTO_KEY_VALUE=/dev/stdin")
	assert.Contains(t, create, "velero.io/exclude-from-backup=true")
	assert.True(t, strings.HasSuffix(create, "| kubectl create -f - >/dev/null 2>&1"), create)
	assert.NotContains(t, create, "replace")

	replace, err := generateVolumeKeyCmd("42")
	require.NoError(t, err)
	assert.Contains(t, replace, `awk -v rv=42 `)
	assert.True(t, strings.HasSuffix(replace, "| kubectl replace -f - >/dev/null 2>&1"), replace)
	again, _ := generateVolumeKeyCmd("")
	assert.Equal(t, create, again, "the command is the same on every call")
	_, err = generateVolumeKeyCmd("42; reboot")
	assert.Error(t, err)
}
