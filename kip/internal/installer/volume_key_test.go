package installer

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testVolumeKey   = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8gISIjJCUmJygpKissLS4vMDEyMzQ1Njc4OTo7PD0+Pw=="
	testVolumeKeyFP = "25134bdc72c5e564"
	otherVolumeKey  = "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyAhIiMkJSYnKCkqKywtLi8wMTIzNDU2Nzg5Ojs8PT4/QA=="
)

// volumeKeyServer answers the record and Secret reads and records the writes.
type volumeKeyServer struct {
	record     map[string]string
	secret     map[string]any
	failPatch  bool
	failApply  bool
	keepSecret bool
	applied    []string
	commands   []string
}

func (s *volumeKeyServer) Run(command string) (string, error) {
	s.commands = append(s.commands, command)
	switch {
	case strings.Contains(command, "get configmap "+VolumeEncryptionConfigMap):
		if s.record == nil {
			return "", nil
		}
		b, _ := json.Marshal(map[string]any{"data": s.record})
		return string(b), nil
	case strings.Contains(command, "get secret "+VolumeKeySecret):
		if s.secret == nil {
			return "", nil
		}
		b, _ := json.Marshal(s.secret)
		return string(b), nil
	case strings.Contains(command, "annotate secret "+VolumeKeySecret+" kubectl.kubernetes.io/last-applied-configuration-"):
		if s.secret != nil {
			delete(s.secret["metadata"].(map[string]any), "annotations")
		}
		return "", nil
	case strings.Contains(command, "patch configmap "+VolumeEncryptionConfigMap):
		if s.failPatch {
			return "", errors.New("patch failed")
		}
		s.record["exported"] = "true"
		return "", nil
	}
	return "", errors.New("unexpected command: " + command)
}

func (s *volumeKeyServer) RunStdin(command string, stdin io.Reader) (string, error) {
	s.commands = append(s.commands, command)
	body, _ := io.ReadAll(stdin)
	if !strings.Contains(command, "apply --server-side") {
		return "", errors.New("unexpected command: " + command)
	}
	s.applied = append(s.applied, string(body))
	if s.failApply {
		return "", errors.New("apply failed")
	}
	if !s.keepSecret {
		var obj map[string]any
		_ = json.Unmarshal(body, &obj)
		// Preserve unmanaged annotations to model server-side apply.
		if s.secret != nil {
			if old, ok := s.secret["metadata"].(map[string]any)["annotations"]; ok {
				obj["metadata"].(map[string]any)["annotations"] = old
			}
		}
		s.secret = obj
	}
	return "", nil
}

func b64(v string) string { return base64.StdEncoding.EncodeToString([]byte(v)) }

// keySecret returns a well-formed Secret holding key, as kubectl prints it.
func keySecret(key string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"labels": map[string]any{"velero.io/exclude-from-backup": "true"}},
		"data": map[string]any{
			"CRYPTO_KEY_VALUE":    b64(key),
			"CRYPTO_KEY_PROVIDER": b64("secret"),
			"CRYPTO_KEY_CIPHER":   b64("aes-xts-plain64"),
			"CRYPTO_KEY_HASH":     b64("sha256"),
			"CRYPTO_KEY_SIZE":     b64("512"),
			"CRYPTO_PBKDF":        b64("pbkdf2"),
		},
	}
}

// withLastApplied adds the annotation that client-side kubectl apply leaves,
// which holds a copy of the Secret's data.
func withLastApplied(secret map[string]any) map[string]any {
	secret["metadata"].(map[string]any)["annotations"] = map[string]any{
		"kubectl.kubernetes.io/last-applied-configuration": `{"data":{"CRYPTO_KEY_VALUE":"` + b64(testVolumeKey) + `"}}`,
	}
	return secret
}

func onRecord() map[string]string {
	return map[string]string{"state": "on", "fingerprint": testVolumeKeyFP}
}

func keyFile(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "volume.key")
	require.NoError(t, os.WriteFile(path, []byte(content), mode))
	return path
}

func TestVolumeKeyFingerprintIsTheStartOfTheKeyValuesSHA256(t *testing.T) {
	assert.Equal(t, testVolumeKeyFP, VolumeKeyFingerprint([]byte(testVolumeKey)))
}

func TestCheckVolumeKeyAcceptsOnlyBase64Of64Bytes(t *testing.T) {
	require.NoError(t, CheckVolumeKey([]byte(testVolumeKey)))
	for _, bad := range []string{
		"",
		base64.StdEncoding.EncodeToString(make([]byte, 32)),
		testVolumeKey + "\n",
		" " + testVolumeKey,
		strings.TrimSuffix(testVolumeKey, "=="),
		strings.Replace(testVolumeKey, "A", "*", 1),
	} {
		assert.Error(t, CheckVolumeKey([]byte(bad)), "%q", bad)
	}
}

func TestExportVolumeKeyWritesTheKeyValueAloneAndRecordsTheExport(t *testing.T) {
	s := &volumeKeyServer{record: onRecord(), secret: keySecret(testVolumeKey)}
	path := filepath.Join(t.TempDir(), "volume.key")
	confirmed := false
	require.NoError(t, ExportVolumeKey(s, path, func() error { confirmed = true; return nil }))
	assert.True(t, confirmed)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, testVolumeKey, string(got), "cryptsetup --key-file reads the whole file, so no newline")
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
	assert.Equal(t, "true", s.record["exported"])
}

func TestExportVolumeKeyRefusesWithoutWritingAnything(t *testing.T) {
	malformed := keySecret(testVolumeKey)
	malformed["data"].(map[string]any)["CRYPTO_KEY_CIPHER"] = b64("aes-cbc-essiv:sha256")
	existing := keyFile(t, "", 0o600)
	cases := []struct {
		name    string
		server  *volumeKeyServer
		path    string
		confirm error
		want    string
	}{
		{"no record", &volumeKeyServer{secret: keySecret(testVolumeKey)}, "", nil, "no volume encryption key"},
		{"no fingerprint", &volumeKeyServer{record: map[string]string{"state": "enabling"}, secret: keySecret(testVolumeKey)}, "", nil, "no volume encryption key"},
		{"secret missing", &volumeKeyServer{record: onRecord()}, "", nil, "is missing"},
		{"record in an unknown state", &volumeKeyServer{record: map[string]string{"state": "off", "fingerprint": testVolumeKeyFP}, secret: keySecret(testVolumeKey)}, "", nil, "is not in the form kip writes"},
		{"secret malformed", &volumeKeyServer{record: onRecord(), secret: malformed}, "", nil, "malformed"},
		{"secret differs", &volumeKeyServer{record: onRecord(), secret: keySecret(otherVolumeKey)}, "", nil, "does not match"},
		{"not confirmed", &volumeKeyServer{record: onRecord(), secret: keySecret(testVolumeKey)}, "", errors.New("export canceled"), "export canceled"},
		{"file exists", &volumeKeyServer{record: onRecord(), secret: keySecret(testVolumeKey)}, existing, nil, "exists"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := c.path
			if path == "" {
				path = filepath.Join(t.TempDir(), "volume.key")
			}
			err := ExportVolumeKey(c.server, path, func() error { return c.confirm })
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.want)
			assert.NotContains(t, err.Error(), testVolumeKey)
			assert.NotContains(t, err.Error(), otherVolumeKey)
			if c.path == "" {
				_, statErr := os.Stat(path)
				assert.True(t, os.IsNotExist(statErr), "no file is left behind")
			}
			if c.server.record != nil {
				assert.Empty(t, c.server.record["exported"])
			}
		})
	}
}

func TestExportVolumeKeySaysTheFileWasWrittenWhenRecordingFails(t *testing.T) {
	s := &volumeKeyServer{record: onRecord(), secret: keySecret(testVolumeKey), failPatch: true}
	path := filepath.Join(t.TempDir(), "volume.key")
	err := ExportVolumeKey(s, path, func() error { return nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "saved to "+path)
	_, statErr := os.Stat(path)
	assert.NoError(t, statErr)
}

func TestImportVolumeKeyRestoresAMissingSecretWithItsLabelAndSettings(t *testing.T) {
	s := &volumeKeyServer{record: onRecord()}
	changed, err := ImportVolumeKey(s, keyFile(t, testVolumeKey+"\n", 0o600))
	require.NoError(t, err)
	assert.True(t, changed)
	require.Len(t, s.applied, 1)
	var obj struct {
		Metadata struct {
			Name      string            `json:"name"`
			Namespace string            `json:"namespace"`
			Labels    map[string]string `json:"labels"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(s.applied[0]), &obj))
	assert.Equal(t, VolumeKeySecret, obj.Metadata.Name)
	assert.Equal(t, "longhorn-system", obj.Metadata.Namespace)
	assert.Equal(t, "true", obj.Metadata.Labels["velero.io/exclude-from-backup"])
	assert.Equal(t, b64(testVolumeKey), obj.Data["CRYPTO_KEY_VALUE"])
	assert.Equal(t, b64("aes-xts-plain64"), obj.Data["CRYPTO_KEY_CIPHER"])
	assert.Equal(t, b64("512"), obj.Data["CRYPTO_KEY_SIZE"])
	assert.Equal(t, b64("pbkdf2"), obj.Data["CRYPTO_PBKDF"])
	for _, c := range s.commands {
		assert.NotContains(t, c, testVolumeKey, "the key travels on stdin only")
		assert.NotContains(t, c, b64(testVolumeKey))
	}
}

func TestImportVolumeKeyRewritesAMalformedOrUnlabeledSecret(t *testing.T) {
	wrongKey := keySecret(otherVolumeKey)
	unlabeled := keySecret(testVolumeKey)
	unlabeled["metadata"] = map[string]any{}
	short := keySecret(testVolumeKey)
	short["data"].(map[string]any)["CRYPTO_KEY_SIZE"] = b64("256")
	for name, secret := range map[string]map[string]any{"other key": wrongKey, "unlabeled": unlabeled, "short key size": short} {
		t.Run(name, func(t *testing.T) {
			s := &volumeKeyServer{record: onRecord(), secret: secret}
			changed, err := ImportVolumeKey(s, keyFile(t, testVolumeKey, 0o600))
			require.NoError(t, err)
			assert.True(t, changed)
			assert.Len(t, s.applied, 1)
		})
	}
}

func TestImportVolumeKeyChangesNothingWhenTheSecretAlreadyMatches(t *testing.T) {
	s := &volumeKeyServer{record: onRecord(), secret: keySecret(testVolumeKey)}
	changed, err := ImportVolumeKey(s, keyFile(t, testVolumeKey+"\r\n", 0o600))
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Empty(t, s.applied)
}

func TestImportVolumeKeyRefusesAFileThatDoesNotMatchTheRecord(t *testing.T) {
	cases := map[string]struct {
		server *volumeKeyServer
		file   string
		mode   os.FileMode
		want   string
	}{
		"other key":      {&volumeKeyServer{record: onRecord()}, otherVolumeKey, 0o600, "different key"},
		"no record":      {&volumeKeyServer{}, testVolumeKey, 0o600, "no record"},
		"not a key":      {&volumeKeyServer{record: onRecord()}, "hunter2", 0o600, "not a volume encryption key"},
		"lone CR":        {&volumeKeyServer{record: onRecord()}, testVolumeKey + "\r", 0o600, "not a volume encryption key"},
		"two newlines":   {&volumeKeyServer{record: onRecord()}, testVolumeKey + "\n\n", 0o600, "not a volume encryption key"},
		"group-readable": {&volumeKeyServer{record: onRecord()}, testVolumeKey, 0o640, "chmod 600"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if runtime.GOOS == "windows" && c.mode != 0o600 {
				t.Skip("Windows has no group permissions")
			}
			_, err := ImportVolumeKey(c.server, keyFile(t, c.file, c.mode))
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.want)
			assert.NotContains(t, err.Error(), testVolumeKey)
			assert.NotContains(t, err.Error(), otherVolumeKey)
			assert.Empty(t, c.server.applied, "nothing is written")
		})
	}
}

func TestImportVolumeKeyChecksTheSecretAfterWritingIt(t *testing.T) {
	s := &volumeKeyServer{record: onRecord(), keepSecret: true}
	_, err := ImportVolumeKey(s, keyFile(t, testVolumeKey, 0o600))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "after writing it")

	s = &volumeKeyServer{record: onRecord(), failApply: true}
	_, err = ImportVolumeKey(s, keyFile(t, testVolumeKey, 0o600))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), testVolumeKey)
}

func TestImportVolumeKeyRemovesAKeyCopyLeftInTheLastAppliedAnnotation(t *testing.T) {
	for name, secret := range map[string]map[string]any{
		"matching key": withLastApplied(keySecret(testVolumeKey)),
		"other key":    withLastApplied(keySecret(otherVolumeKey)),
	} {
		t.Run(name, func(t *testing.T) {
			s := &volumeKeyServer{record: onRecord(), secret: secret}
			changed, err := ImportVolumeKey(s, keyFile(t, testVolumeKey, 0o600))
			require.NoError(t, err)
			assert.True(t, changed)
			_, still := s.secret["metadata"].(map[string]any)["annotations"]
			assert.False(t, still, "%q", s.commands)
			for _, c := range s.commands {
				assert.NotContains(t, c, testVolumeKey)
			}
		})
	}
}

func TestImportVolumeKeyNeverOverwritesAReplacementKeyWhileOneIsBeingRecorded(t *testing.T) {
	// Key replacement stopped before recording the new fingerprint, so
	// the record still names the old key that the file holds.
	replacing := map[string]string{"state": "enabling", "fingerprint": testVolumeKeyFP, "replacingKey": "true"}
	s := &volumeKeyServer{record: replacing, secret: keySecret(otherVolumeKey)}
	_, err := ImportVolumeKey(s, keyFile(t, testVolumeKey, 0o600))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kip cluster volume-encryption enable")
	assert.Empty(t, s.applied)

	err = ExportVolumeKey(&volumeKeyServer{record: replacing, secret: keySecret(otherVolumeKey)}, filepath.Join(t.TempDir(), "k"), func() error { return nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kip cluster volume-encryption enable")
	assert.NotContains(t, err.Error(), "key import")

	// Volumes may depend on the unrecorded key even if a setting is broken
	// or kip cannot parse the stored key value.
	for name, c := range map[string]struct {
		edit func(map[string]any)
		want string
	}{
		"setting removed":  {func(data map[string]any) { delete(data, "CRYPTO_KEY_SIZE") }, "restores the settings around that key"},
		"key value broken": {func(data map[string]any) { data[volumeKeyField] = b64("not a key") }, "replaces it only when no encrypted volume exists"},
	} {
		secret := keySecret(otherVolumeKey)
		c.edit(secret["data"].(map[string]any))
		s = &volumeKeyServer{record: replacing, secret: secret}
		_, err = ImportVolumeKey(s, keyFile(t, testVolumeKey, 0o600))
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), c.want, name)
		assert.Empty(t, s.applied, name)

		err = ExportVolumeKey(&volumeKeyServer{record: replacing, secret: secret}, filepath.Join(t.TempDir(), "k"), func() error { return nil })
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), c.want, name)
		assert.NotContains(t, err.Error(), "key import", name)
	}

	// Without a Secret there is nothing to protect, so import restores it.
	s = &volumeKeyServer{record: replacing}
	changed, err := ImportVolumeKey(s, keyFile(t, testVolumeKey, 0o600))
	require.NoError(t, err)
	assert.True(t, changed)
}

func TestImportVolumeKeyRewritesASecretWhoseDataIsNotBase64(t *testing.T) {
	secret := keySecret(testVolumeKey)
	secret["data"].(map[string]any)["CRYPTO_KEY_CIPHER"] = "!"
	s := &volumeKeyServer{record: onRecord(), secret: secret}
	changed, err := ImportVolumeKey(s, keyFile(t, testVolumeKey, 0o600))
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Len(t, s.applied, 1)
}

func TestExportVolumeKeyNamesEnableForAMissingKeyThatWasNeverExported(t *testing.T) {
	err := ExportVolumeKey(&volumeKeyServer{record: onRecord()}, filepath.Join(t.TempDir(), "volume.key"), func() error { return nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "if the key was saved. If no encrypted volume exists, 'kip cluster volume-encryption enable' creates a new key instead")

	exported := onRecord()
	exported["exported"] = "true"
	err = ExportVolumeKey(&volumeKeyServer{record: exported}, filepath.Join(t.TempDir(), "volume.key"), func() error { return nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Restore it with 'kip cluster volume-encryption key import --from <file>'")
	assert.NotContains(t, err.Error(), "creates a new key")
}

func TestImportVolumeKeyRefusesARecordInAnUnknownState(t *testing.T) {
	server := &volumeKeyServer{record: map[string]string{"state": "off", "fingerprint": testVolumeKeyFP}}
	_, err := ImportVolumeKey(server, keyFile(t, testVolumeKey, 0o600))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not in the form kip writes")
	assert.Nil(t, server.secret, "nothing was written")
}
