package installer

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// importKey imports without a terminal, as a script would.
func importKey(client CommandRunner, path, displaced string) (bool, string, error) {
	res, err := ImportVolumeKey(client, path, displaced, nil)
	return res.Changed, res.Replaced, err
}

const encryptedVolumeRows = "pvc-1\ttrue\tshop\tdata-db-0\t\tattached\npvc-2\ttrue\t\t\t\tdetached\n"

func TestImportVolumeKeyWithoutARecordRestoresTheKeyEncryptedVolumesNeed(t *testing.T) {
	s := &volumeKeyServer{volumes: encryptedVolumeRows}
	res, err := ImportVolumeKey(s, keyFile(t, otherVolumeKey, 0o600), "", nil)
	require.NoError(t, err, "no prompt: enable asks before it records the key")
	assert.True(t, res.Changed)
	assert.Equal(t, VolumeKeyFingerprint([]byte(otherVolumeKey)), res.Unchecked)
	assert.Equal(t, b64(otherVolumeKey), s.secret["data"].(map[string]any)["CRYPTO_KEY_VALUE"])
	assert.Equal(t, map[string]any{"velero.io/exclude-from-backup": "true"}, s.secret["metadata"].(map[string]any)["labels"])
	assert.Nil(t, s.record, "the record is left to enable")
}

func TestImportVolumeKeyWithoutARecordKeepsASecretThatAlreadyHoldsTheKey(t *testing.T) {
	s := &volumeKeyServer{volumes: encryptedVolumeRows, secret: keySecret(otherVolumeKey)}
	res, err := ImportVolumeKey(s, keyFile(t, otherVolumeKey, 0o600), "", nil)
	require.NoError(t, err)
	assert.False(t, res.Changed)
	assert.Equal(t, VolumeKeyFingerprint([]byte(otherVolumeKey)), res.Unchecked)
	assert.Empty(t, s.applied)
}

func TestImportVolumeKeyWithoutARecordReplacesAnotherValueOnlyWithItsSavedCopy(t *testing.T) {
	s := &volumeKeyServer{volumes: encryptedVolumeRows, secret: keySecret(testVolumeKey)}
	_, err := ImportVolumeKey(s, keyFile(t, otherVolumeKey, 0o600), "", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--displaced")
	assert.Empty(t, s.applied)

	res, err := ImportVolumeKey(s, keyFile(t, otherVolumeKey, 0o600), keyFile(t, testVolumeKey, 0o600), nil)
	require.NoError(t, err)
	assert.True(t, res.Changed)
	assert.NotEmpty(t, res.Replaced)
}

func TestImportVolumeKeyWithoutARecordOrEncryptedVolumePointsAtEnable(t *testing.T) {
	s := &volumeKeyServer{volumes: "pvc-1\tfalse\tshop\tcache-0\t\tattached\n"}
	_, err := ImportVolumeKey(s, keyFile(t, testVolumeKey, 0o600), "", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no record of a volume encryption key and no encrypted volume")
	assert.Contains(t, err.Error(), "'kip cluster volume-encryption enable'")
	assert.Nil(t, s.secret)
}

func TestImportVolumeKeyWithoutARecordRefusesWhenTheVolumesCannotBeRead(t *testing.T) {
	s := &volumeKeyServer{failVolumes: true}
	_, err := ImportVolumeKey(s, keyFile(t, testVolumeKey, 0o600), "", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not read the Longhorn volumes")
	assert.Nil(t, s.secret)
}

func TestImportVolumeKeyRefusesARecordWithoutAFingerprint(t *testing.T) {
	s := &volumeKeyServer{record: map[string]string{"state": "on"}, volumes: encryptedVolumeRows}
	_, err := ImportVolumeKey(s, keyFile(t, testVolumeKey, 0o600), "", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not in the form kip writes")
	assert.Nil(t, s.secret, "a damaged record is not a missing one")
}

func TestImportVolumeKeyDuringAReplacementAsksInATerminalForEitherKey(t *testing.T) {
	for name, key := range map[string]string{"the recorded key": testVolumeKey, "another key": otherVolumeKey} {
		s := &volumeKeyServer{record: replacingRecord(), volumes: encryptedVolumeRows}
		var note string
		res, err := ImportVolumeKey(s, keyFile(t, key, 0o600), "", func(n string) error { note = n; return nil })
		require.NoError(t, err, name)
		assert.True(t, res.Changed, name)
		assert.Equal(t, VolumeKeyFingerprint([]byte(key)), res.Unchecked, name)
		assert.Contains(t, note, "pvc-2 (no claim), shop/data-db-0", name)
		assert.Contains(t, note, "fingerprint "+VolumeKeyFingerprint([]byte(key)), name)
		assert.Contains(t, note, "cannot check", name)
		assert.Contains(t, note, "'kip cluster volume-encryption enable'", name)
		assert.Equal(t, b64(key), s.secret["data"].(map[string]any)["CRYPTO_KEY_VALUE"], name)
		assert.Equal(t, "true", s.record["replacingKey"], "enable finishes the replacement, %s", name)
	}
}

func TestImportVolumeKeyDuringAReplacementRefusesWithoutATerminal(t *testing.T) {
	s := &volumeKeyServer{record: replacingRecord(), volumes: encryptedVolumeRows}
	_, err := ImportVolumeKey(s, keyFile(t, testVolumeKey, 0o600), "", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "encrypted volumes exist: pvc-2 (no claim), shop/data-db-0")
	assert.Nil(t, s.secret)

	s = &volumeKeyServer{record: replacingRecord(), volumes: encryptedVolumeRows}
	_, err = ImportVolumeKey(s, keyFile(t, testVolumeKey, 0o600), "", func(string) error { return errors.New("canceled") })
	require.EqualError(t, err, "canceled")
	assert.Nil(t, s.secret)
}

func TestImportVolumeKeyDuringAReplacementNeverOverwritesASecretFilledMeanwhile(t *testing.T) {
	s := &volumeKeyServer{record: replacingRecord(), volumes: encryptedVolumeRows, race: keySecret(otherVolumeKey)}
	_, err := ImportVolumeKey(s, keyFile(t, testVolumeKey, 0o600), "", func(string) error { return nil })
	require.Error(t, err)
	assert.Equal(t, b64(otherVolumeKey), s.secret["data"].(map[string]any)["CRYPTO_KEY_VALUE"])
}
