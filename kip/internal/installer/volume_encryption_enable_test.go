package installer

import (
	"encoding/base64"
	"errors"
	"maps"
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
// claims, Velero schedules and backups, and a configurable PlatformConfig definition.
type preconditionCluster struct {
	*readyCluster
	pending, backups string
	failPending      bool
	backupsOut       string
	failBackups      bool
	schedules        string
	schedulesErr     string
	settingProbe     string
	settingProbeErr  bool
	commands         []string
}

func (c *preconditionCluster) Run(command string) (string, error) {
	c.commands = append(c.commands, command)
	switch command {
	case backupSchedulesQuery:
		if c.schedulesErr != "" {
			return c.schedulesErr, errors.New("exit status 1")
		}
		if c.schedules == "" {
			return scheduleList(), nil
		}
		return c.schedules, nil
	case volumeEncryptionSettingProbeCmd:
		if c.settingProbeErr {
			return c.settingProbe, errors.New("exit status 1")
		}
		if c.settingProbe == "" {
			return settingPrefix + "on", nil
		}
		return c.settingProbe, nil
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
			backups: "velero/daily-1\tCompleted\nvelero/daily-2\tPartiallyFailed\nvelero/daily-3\tFailed\nvelero/daily-4\tFailedValidation\nvelero/daily-5\tDeleting\n"},
		"no Velero": {readyCluster: healthyReadyCluster(), failBackups: true,
			backupsOut:   `error: the server doesn't have a resource type "backups"`,
			schedulesErr: `error: the server doesn't have a resource type "schedules"`},
		"excluding schedules":    {readyCluster: healthyReadyCluster(), schedules: scheduleList(scheduleExcluding, scheduleOrBranches)},
		"setting with a warning": {readyCluster: healthyReadyCluster(), settingProbe: "Warning: something unrelated\n" + settingPrefix + "on"},
	} {
		assert.NoError(t, enablePreconditions(c), name)
		assert.Contains(t, c.commands, volumeEncryptionSettingProbeCmd, name)
		assert.Contains(t, c.commands, backupSchedulesQuery, name)
		for _, command := range c.commands {
			if strings.Contains(command, " patch ") {
				assert.Contains(t, command, "--dry-run=server", "%s: precondition checks must leave cluster state unchanged", name)
			}
		}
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
		{"backup running", &preconditionCluster{readyCluster: healthyReadyCluster(), backups: "velero/daily-1\tCompleted\nother/daily-2\tInProgress\n"}, []string{"backup has not finished: other/daily-2"}},
		{"backup not picked up", &preconditionCluster{readyCluster: healthyReadyCluster(), backups: "velero/manual-1\t\n"}, []string{"velero/manual-1"}},
		{"backups unreadable", &preconditionCluster{readyCluster: healthyReadyCluster(), failBackups: true, backupsOut: "connection refused"}, []string{"reading the Velero backups"}},
		{"schedule without the exclusion", &preconditionCluster{readyCluster: healthyReadyCluster(), schedules: scheduleList(scheduleExcluding, scheduleBare, scheduleOneBranch)},
			[]string{"velero/hand-made, other/half", "Run 'kip upgrade', which rewrites the schedules kip installed", "longhorn.io/component NotIn (share-manager)", "Nothing was changed"}},
		{"schedules unreadable", &preconditionCluster{readyCluster: healthyReadyCluster(), schedulesErr: "connection refused"}, []string{"reading the Velero schedules"}},
		{"definition without the setting", &preconditionCluster{readyCluster: healthyReadyCluster(), settingProbe: "Warning: unknown field \"spec.volumeEncryption\"\n" + settingPrefix},
			[]string{"has no spec.volumeEncryption field yet", "Run 'kip upgrade'", "Nothing was changed"}},
		{"no PlatformConfig", &preconditionCluster{readyCluster: healthyReadyCluster(), settingProbeErr: true, settingProbe: `Error from server (NotFound): platformconfigs.kipper.run "platform" not found`},
			[]string{"Run 'kip install' to create it"}},
		{"setting check fails silently", &preconditionCluster{readyCluster: healthyReadyCluster(), settingProbeErr: true, settingProbe: " "},
			[]string{"checking spec.volumeEncryption with a dry run failed: exit status 1"}},
		{"setting check fails", &preconditionCluster{readyCluster: healthyReadyCluster(), settingProbeErr: true, settingProbe: "Unable to connect to the server"},
			[]string{"checking spec.volumeEncryption with a dry run failed: Unable to connect to the server", "Nothing was changed"}},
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
	assert.Contains(t, note, "copy of the server's disk")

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
		if name != "volumes unreadable" {
			assert.Contains(t, err.Error(), "copy of the server's disk taken while the key was live", name)
			assert.Contains(t, err.Error(), "Import the key with 'kip cluster volume-encryption key import --from <file>'", name)
		}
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
		{"missing after an export", ParseVolumeEncryptionRecord(map[string]string{"state": "on", "fingerprint": testVolumeKeyFP, "exported": "true"}), nil, "kip cluster volume-encryption key import"},
		{"other key", enabling, keySecret(otherVolumeKey), "key export --to <saved>"},
		{"unlabeled", on, func() map[string]any {
			s := keySecret(testVolumeKey)
			delete(s["metadata"].(map[string]any), "labels")
			return s
		}(), "holds the recorded key, but not as kip writes it. Nothing was changed. Save the key with 'kip cluster volume-encryption key export --to <file>' first, then rewrite the Secret"},
		{"other settings, exported", ParseVolumeEncryptionRecord(map[string]string{"state": "on", "fingerprint": testVolumeKeyFP, "exported": "true"}), func() map[string]any {
			s := keySecret(testVolumeKey)
			s["data"].(map[string]any)["CRYPTO_KEY_SIZE"] = b64("256")
			return s
		}(), "holds the recorded key, but not as kip writes it. Nothing was changed. Rewrite it with 'kip cluster volume-encryption key import --from <file>'"},
		{"last-applied copy", on, withLastApplied(keySecret(testVolumeKey)), "holds the recorded key, but not as kip writes it"},
		{"malformed other value", on, keySecret("hunter2"), "does not hold the recorded key (fingerprint " + testVolumeKeyFP + "). Save what it holds"},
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

func replacementServer(record map[string]string, secret map[string]any) *volumeKeyServer {
	return &volumeKeyServer{record: record, secret: secret, generate: freshVolumeKey}
}

func replacementRecord(extra map[string]string) map[string]string {
	rec := map[string]string{"state": "enabling", "fingerprint": testVolumeKeyFP, "startedAt": "2026-11-09T22:00:00Z", "exported": "false", "replacingKey": "false", "backupsChecked": "false"}
	maps.Copy(rec, extra)
	return rec
}

func establishFromRecord(t *testing.T, s *volumeKeyServer, opts enableKeyOptions) (VolumeEncryptionRecord, error) {
	t.Helper()
	rec := ParseVolumeEncryptionRecord(maps.Clone(s.record))
	return establishVolumeKey(s, &rec, opts)
}

func TestEstablishVolumeKeyReplacesALostKeyNoVolumeUsesInThreeRecordedWrites(t *testing.T) {
	empty := keySecret(testVolumeKey)
	empty["data"].(map[string]any)["CRYPTO_KEY_VALUE"] = ""
	for name, secret := range map[string]map[string]any{"missing": nil, "empty value": empty} {
		for _, state := range []string{"enabling", "on"} {
			s := replacementServer(replacementRecord(map[string]string{"state": state}), secret)
			got, err := establishFromRecord(t, s, enableKeyOptions{Now: enableNow})
			require.NoError(t, err, name)
			want := replacementRecord(map[string]string{"state": state, "fingerprint": freshVolumeKeyFP})
			assert.Equal(t, want, s.record, name)
			assert.Equal(t, ParseVolumeEncryptionRecord(want), got, name)

			var order []string
			for _, command := range s.commands {
				switch {
				case strings.Contains(command, `"replacingKey":"true"`):
					order = append(order, "flag")
				case strings.Contains(command, "/dev/urandom"):
					order = append(order, "generate")
				case strings.Contains(command, `"fingerprint":"`+freshVolumeKeyFP+`"`) && strings.Contains(command, `"replacingKey":"false"`):
					order = append(order, "record")
				}
			}
			assert.Equal(t, []string{"flag", "generate", "record"}, order, name)
		}
	}
}

func TestEstablishVolumeKeyKeepsALostKeyWhileItMayStillBeNeeded(t *testing.T) {
	cases := []struct {
		name   string
		server *volumeKeyServer
		want   string
	}{
		{"exported", replacementServer(replacementRecord(map[string]string{"exported": "true"}), nil), "key import --from <file>"},
		{"encrypted volumes", func() *volumeKeyServer {
			s := replacementServer(replacementRecord(nil), nil)
			s.volumes = encryptedVolumes
			return s
		}(), "pvc-2 (no claim), shop/data-db-0"},
		{"volumes unreadable", func() *volumeKeyServer {
			s := replacementServer(replacementRecord(nil), nil)
			s.failVolumes = true
			return s
		}(), "could not read the Longhorn volumes"},
	}
	for _, c := range cases {
		before := maps.Clone(c.server.record)
		_, err := establishFromRecord(t, c.server, enableKeyOptions{Now: enableNow})
		require.Error(t, err, c.name)
		assert.Contains(t, err.Error(), c.want, c.name)
		if c.name == "encrypted volumes" {
			assert.Contains(t, err.Error(), "or import it from a copy of the server's disk taken while it was live", c.name)
		}
		assert.Equal(t, before, c.server.record, "%s: the record is unchanged", c.name)
		assert.Nil(t, c.server.secret, c.name)
	}
}

func TestEstablishVolumeKeyLeavesTheReplacementFlaggedWhenGenerationFails(t *testing.T) {
	s := replacementServer(replacementRecord(nil), nil)
	s.race = keySecret(otherVolumeKey)
	_, err := establishFromRecord(t, s, enableKeyOptions{Now: enableNow})
	require.ErrorContains(t, err, "nothing was overwritten")
	assert.Equal(t, replacementRecord(map[string]string{"replacingKey": "true"}), s.record)
	live, err := readVolumeKeySecret(s)
	require.NoError(t, err)
	assert.Equal(t, otherVolumeKey, string(live.Value))
}

func TestEstablishVolumeKeyResumesAReplacementFromWhatTheSecretHolds(t *testing.T) {
	flagged := map[string]string{"replacingKey": "true"}
	wrongCipher := keySecret(freshVolumeKey)
	wrongCipher["data"].(map[string]any)["CRYPTO_KEY_CIPHER"] = b64("aes-cbc")
	cases := []struct {
		name     string
		secret   map[string]any
		volumes  string
		generate bool
		want     string
	}{
		{"the new key", keySecret(freshVolumeKey), encryptedVolumes, false, freshVolumeKeyFP},
		{"the new key with other settings", wrongCipher, encryptedVolumes, false, freshVolumeKeyFP},
		{"the new key with a last-applied copy", withLastApplied(keySecret(freshVolumeKey)), "", false, freshVolumeKeyFP},
		{"the recorded key back", keySecret(testVolumeKey), "", false, testVolumeKeyFP},
		{"still missing", nil, "", true, freshVolumeKeyFP},
	}
	for _, c := range cases {
		s := replacementServer(replacementRecord(flagged), c.secret)
		s.volumes = c.volumes
		got, err := establishFromRecord(t, s, enableKeyOptions{Now: enableNow})
		require.NoError(t, err, c.name)
		want := replacementRecord(map[string]string{"fingerprint": c.want})
		assert.Equal(t, want, s.record, c.name)
		assert.Equal(t, ParseVolumeEncryptionRecord(want), got, c.name)
		assert.Equal(t, c.generate, strings.Contains(strings.Join(s.commands, "\n"), "/dev/urandom"), c.name)
		live, err := readVolumeKeySecret(s)
		require.NoError(t, err, c.name)
		assert.True(t, live.holds(live.Value), "%s: the Secret is as kip writes it", c.name)
	}
}

func TestEstablishVolumeKeyForgetsAnExportOfTheKeyItReplaced(t *testing.T) {
	s := replacementServer(replacementRecord(map[string]string{"replacingKey": "true", "exported": "true"}), keySecret(freshVolumeKey))
	got, err := establishFromRecord(t, s, enableKeyOptions{Now: enableNow})
	require.NoError(t, err)
	assert.False(t, got.Exported)
	assert.Equal(t, "false", s.record["exported"])

	s = replacementServer(replacementRecord(map[string]string{"replacingKey": "true", "exported": "true"}), keySecret(testVolumeKey))
	got, err = establishFromRecord(t, s, enableKeyOptions{Now: enableNow})
	require.NoError(t, err)
	assert.True(t, got.Exported, "the recorded key back keeps its export")
	assert.Equal(t, "true", s.record["exported"])
}

func TestEstablishVolumeKeyResumesAReplacementOnlyWhereNothingCanBeLost(t *testing.T) {
	flagged := map[string]string{"replacingKey": "true"}
	cases := []struct {
		name      string
		server    *volumeKeyServer
		displaced string
		want      string
	}{
		{"missing with encrypted volumes", func() *volumeKeyServer {
			s := replacementServer(replacementRecord(flagged), nil)
			s.volumes = encryptedVolumes
			return s
		}(), "", "encrypted volumes exist"},
		{"missing after an export", replacementServer(replacementRecord(map[string]string{"replacingKey": "true", "exported": "true"}), nil), "", "key import --from <file>"},
		{"another value without a saved copy", replacementServer(replacementRecord(flagged), keySecret("hunter2")), "", "'kip cluster volume-encryption enable --displaced <file>'"},
		{"another value with a wrong copy", replacementServer(replacementRecord(flagged), keySecret("hunter2")), "hunter3", "does not hold what the Secret"},
	}
	for _, c := range cases {
		opts := enableKeyOptions{Now: enableNow}
		if c.displaced != "" {
			opts.Displaced = keyFile(t, c.displaced, 0o600)
		}
		before := maps.Clone(c.server.record)
		secret := c.server.secret
		_, err := establishFromRecord(t, c.server, opts)
		require.Error(t, err, c.name)
		assert.Contains(t, err.Error(), c.want, c.name)
		assert.Equal(t, before, c.server.record, c.name)
		assert.Equal(t, secret, c.server.secret, c.name)
	}

	s := replacementServer(replacementRecord(flagged), keySecret("hunter2"))
	s.volumes = encryptedVolumes
	before, secret := maps.Clone(s.record), s.secret
	_, err := establishFromRecord(t, s, enableKeyOptions{Now: enableNow, Displaced: keyFile(t, "hunter2", 0o600)})
	require.Error(t, err, "a volume created during the replacement may need that value")
	assert.Contains(t, err.Error(), "encrypted volumes exist")
	assert.Equal(t, before, s.record)
	assert.Equal(t, secret, s.secret)
	assert.NotContains(t, strings.Join(s.commands, "\n"), "/dev/urandom")

	s = replacementServer(replacementRecord(flagged), keySecret("hunter2"))
	got, err := establishFromRecord(t, s, enableKeyOptions{Now: enableNow, Displaced: keyFile(t, "hunter2", 0o600)})
	require.NoError(t, err, "with no encrypted volume, a saved copy lets kip replace another value")
	assert.Equal(t, freshVolumeKeyFP, got.Fingerprint)
	assert.False(t, got.ReplacingKey)
}

func TestEstablishVolumeKeyGeneratesNothingWhenTheReplacementCannotBeRecorded(t *testing.T) {
	s := replacementServer(replacementRecord(nil), nil)
	s.failPatchWith = `"replacingKey":"true"`
	_, err := establishFromRecord(t, s, enableKeyOptions{Now: enableNow})
	require.ErrorContains(t, err, "Nothing else was changed")
	assert.Equal(t, replacementRecord(nil), s.record)
	assert.Nil(t, s.secret)
	assert.NotContains(t, strings.Join(s.commands, "\n"), "/dev/urandom")
}

func TestEstablishVolumeKeyFinishesAReplacementInterruptedAfterTheKeyWasWritten(t *testing.T) {
	s := replacementServer(replacementRecord(nil), nil)
	s.failPatchWith = `"fingerprint":"` + freshVolumeKeyFP + `"`
	_, err := establishFromRecord(t, s, enableKeyOptions{Now: enableNow})
	require.ErrorContains(t, err, "Run the command again to record it")
	assert.Equal(t, replacementRecord(map[string]string{"replacingKey": "true"}), s.record, "the old fingerprint stays flagged")
	live, err := readVolumeKeySecret(s)
	require.NoError(t, err)
	assert.Equal(t, freshVolumeKey, string(live.Value))

	lost := &volumeKeyServer{record: maps.Clone(s.record), volumes: encryptedVolumes, generate: otherVolumeKey}
	_, err = establishFromRecord(t, lost, enableKeyOptions{Now: enableNow})
	require.ErrorContains(t, err, "encrypted volumes exist", "a volume may need the lost replacement key")
	require.ErrorContains(t, err, "import a copy of the replacement key with 'kip cluster volume-encryption key import --from <file>', which asks for confirmation in a terminal")
	assert.Equal(t, s.record, lost.record)
	assert.NotContains(t, strings.Join(lost.commands, "\n"), "/dev/urandom")

	s.failPatchWith = ""
	s.volumes = encryptedVolumes
	s.commands = nil
	got, err := establishFromRecord(t, s, enableKeyOptions{Now: enableNow, Confirm: refuseConfirm(t)})
	require.NoError(t, err)
	assert.Equal(t, freshVolumeKeyFP, got.Fingerprint)
	assert.Equal(t, replacementRecord(map[string]string{"fingerprint": freshVolumeKeyFP}), s.record)
	assert.NotContains(t, strings.Join(s.commands, "\n"), "/dev/urandom", "the written key is adopted")

	s.commands, s.applied = nil, nil
	again, err := establishFromRecord(t, s, enableKeyOptions{Now: enableNow})
	require.NoError(t, err)
	assert.Equal(t, got, again)
	assert.NotContains(t, strings.Join(s.commands, "\n"), "patch configmap", "a finished replacement writes nothing")
	assert.Empty(t, s.applied)
}

func TestEstablishVolumeKeyResumesOverAnEmptyValueAtTheVersionItRead(t *testing.T) {
	empty := keySecret(testVolumeKey)
	empty["data"].(map[string]any)["CRYPTO_KEY_VALUE"] = ""
	s := replacementServer(replacementRecord(map[string]string{"replacingKey": "true"}), empty)
	got, err := establishFromRecord(t, s, enableKeyOptions{Now: enableNow})
	require.NoError(t, err)
	assert.Equal(t, freshVolumeKeyFP, got.Fingerprint)
	assert.Contains(t, strings.Join(s.commands, "\n"), "awk -v rv=1 ")

	s = replacementServer(replacementRecord(map[string]string{"replacingKey": "true"}), nil)
	s.race = keySecret(otherVolumeKey)
	_, err = establishFromRecord(t, s, enableKeyOptions{Now: enableNow})
	require.ErrorContains(t, err, "nothing was overwritten")
	assert.Equal(t, replacementRecord(map[string]string{"replacingKey": "true"}), s.record)
	live, err := readVolumeKeySecret(s)
	require.NoError(t, err)
	assert.Equal(t, otherVolumeKey, string(live.Value))
}
