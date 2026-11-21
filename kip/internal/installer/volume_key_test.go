package installer

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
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
	// race simulates a concurrent Secret edit between the read and write.
	race        map[string]any
	volumes     string
	failVolumes bool
	generate    string
	failRecord  bool

	failPatchWith string
	// overwrite replaces the Secret right after a successful write.
	overwrite    map[string]any
	recordLabels any
	applied      []string
	commands     []string
}

var generatedRV = regexp.MustCompile(`awk -v rv=([0-9]+) `)

// generateKey models generateVolumeKeyCmd: create when the command creates,
// replace at the injected resource version otherwise.
func (s *volumeKeyServer) generateKey(command string) (string, error) {
	if s.race != nil {
		s.secret, s.race = s.race, nil
	}
	rv := ""
	if m := generatedRV.FindStringSubmatch(command); m != nil {
		rv = m[1]
	}
	switch {
	case strings.Contains(command, "| kubectl create -f -") && rv == "":
		if s.secret != nil {
			return "", errors.New("AlreadyExists")
		}
	case strings.Contains(command, "| kubectl replace -f -") && rv != "":
		if s.secret == nil || rv != resourceVersion(s.secret) {
			return "", errors.New("Conflict")
		}
	default:
		return "", errors.New("unexpected command: " + command)
	}
	next := keySecret(s.generate)
	next["metadata"].(map[string]any)["resourceVersion"] = resourceVersion(s.secret) + "1"
	s.secret = next
	return "", nil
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
	case strings.Contains(command, "get volumes.longhorn.io"):
		if s.failVolumes {
			return "", errors.New("connection refused")
		}
		return s.volumes, nil
	case strings.Contains(command, "/dev/urandom"):
		return s.generateKey(command)
	case strings.Contains(command, "patch configmap "+VolumeEncryptionConfigMap):
		if s.failPatch || (s.failPatchWith != "" && strings.Contains(command, s.failPatchWith)) {
			return "", errors.New("patch failed")
		}
		var patch struct {
			Data map[string]string `json:"data"`
		}
		start := strings.Index(command, "-p '") + len("-p '")
		end := strings.LastIndex(command, "'")
		if err := json.Unmarshal([]byte(command[start:end]), &patch); err != nil {
			return "", err
		}
		maps.Copy(s.record, patch.Data)
		return "", nil
	}
	return "", errors.New("unexpected command: " + command)
}

func (s *volumeKeyServer) RunStdin(command string, stdin io.Reader) (string, error) {
	s.commands = append(s.commands, command)
	body, _ := io.ReadAll(stdin)
	s.applied = append(s.applied, string(body))
	if s.failApply {
		return "", errors.New("write failed")
	}
	if s.race != nil {
		s.secret, s.race = s.race, nil
	}
	var obj map[string]any
	_ = json.Unmarshal(body, &obj)
	if obj["kind"] == "ConfigMap" {
		if s.failRecord || s.record != nil || command != "kubectl create -f - >/dev/null" {
			return "", errors.New("AlreadyExists")
		}
		s.record = map[string]string{}
		for k, v := range obj["data"].(map[string]any) {
			s.record[k] = v.(string)
		}
		s.recordLabels = obj["metadata"].(map[string]any)["labels"]
		return "", nil
	}
	switch {
	case strings.Contains(command, "kubectl create -f -"):
		if s.secret != nil {
			return "", errors.New("AlreadyExists")
		}
	case strings.Contains(command, "kubectl replace -f -"):
		if s.secret == nil {
			return "", errors.New("NotFound")
		}
		if resourceVersion(obj) == "" || resourceVersion(obj) != resourceVersion(s.secret) {
			return "", errors.New("Conflict")
		}
	default:
		return "", errors.New("unexpected command: " + command)
	}
	if !s.keepSecret {
		obj["metadata"].(map[string]any)["resourceVersion"] = resourceVersion(s.secret) + "1"
		s.secret = obj
	}
	if s.overwrite != nil {
		s.secret, s.overwrite = s.overwrite, nil
	}
	return "", nil
}

func resourceVersion(obj map[string]any) string {
	if obj == nil {
		return ""
	}
	rv, _ := obj["metadata"].(map[string]any)["resourceVersion"].(string)
	return rv
}

func b64(v string) string { return base64.StdEncoding.EncodeToString([]byte(v)) }

// keySecret returns kubectl-style JSON data with kip's settings and the supplied key.
func keySecret(key string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"resourceVersion": "1", "labels": map[string]any{"velero.io/exclude-from-backup": "true"}},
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

// withLastApplied adds a client-side kubectl apply annotation containing a copy
// of testVolumeKey.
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
	recorded, err := ExportVolumeKey(s, path, func(note string) error { confirmed = true; assert.Empty(t, note); return nil })
	require.NoError(t, err)
	assert.True(t, confirmed)
	assert.True(t, recorded)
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
	empty := keySecret(testVolumeKey)
	delete(empty["data"].(map[string]any), "CRYPTO_KEY_VALUE")
	existing := keyFile(t, "", 0o600)
	cases := []struct {
		name    string
		server  *volumeKeyServer
		path    string
		confirm error
		want    string
	}{
		{"no record", &volumeKeyServer{}, "", nil, "no volume encryption key"},
		{"no record, no key value", &volumeKeyServer{secret: empty}, "", nil, "no volume encryption key"},
		{"no fingerprint", &volumeKeyServer{record: map[string]string{"state": "enabling"}}, "", nil, "no volume encryption key"},
		{"secret missing", &volumeKeyServer{record: onRecord()}, "", nil, "is missing"},
		{"record in an unknown state", &volumeKeyServer{record: map[string]string{"state": "off", "fingerprint": testVolumeKeyFP}, secret: keySecret(testVolumeKey)}, "", nil, "is not in the form kip writes"},
		{"no key value", &volumeKeyServer{record: onRecord(), secret: empty}, "", nil, "holds no key value"},
		{"not confirmed", &volumeKeyServer{record: onRecord(), secret: keySecret(testVolumeKey)}, "", errors.New("export canceled"), "export canceled"},
		{"file exists", &volumeKeyServer{record: onRecord(), secret: keySecret(testVolumeKey)}, existing, nil, "exists"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := c.path
			if path == "" {
				path = filepath.Join(t.TempDir(), "volume.key")
			}
			_, err := ExportVolumeKey(c.server, path, func(string) error { return c.confirm })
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

func TestExportVolumeKeySavesTheValueOfASecretKipHasNoRecordOf(t *testing.T) {
	for name, s := range map[string]*volumeKeyServer{
		"no record":      {secret: keySecret("hunter2")},
		"no fingerprint": {record: map[string]string{"state": "enabling"}, secret: keySecret("hunter2")},
	} {
		path := filepath.Join(t.TempDir(), "saved")
		var note string
		recorded, err := ExportVolumeKey(s, path, func(n string) error {
			note = n
			return nil
		})
		require.NoError(t, err, name)
		assert.False(t, recorded, name)
		saved, err := os.ReadFile(path)
		require.NoError(t, err, name)
		assert.Equal(t, "hunter2", string(saved), name)
		assert.Contains(t, note, "kip has no record of a volume encryption key", name)
		assert.NotContains(t, strings.Join(s.commands, "\n"), "patch configmap", name)
	}
}

func TestExportVolumeKeySaysTheFileWasWrittenWhenRecordingFails(t *testing.T) {
	s := &volumeKeyServer{record: onRecord(), secret: keySecret(testVolumeKey), failPatch: true}
	path := filepath.Join(t.TempDir(), "volume.key")
	_, err := ExportVolumeKey(s, path, func(string) error { return nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "saved to "+path)
	_, statErr := os.Stat(path)
	assert.NoError(t, statErr)
}

func TestImportVolumeKeyRestoresAMissingSecretWithItsLabelAndSettings(t *testing.T) {
	s := &volumeKeyServer{record: onRecord()}
	changed, _, err := importKey(s, keyFile(t, testVolumeKey+"\n", 0o600), "")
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
	assert.Contains(t, s.commands[len(s.commands)-2], "kubectl create -f -", "a missing Secret is created, never applied over one created meanwhile")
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
	unlabeled := keySecret(testVolumeKey)
	unlabeled["metadata"] = map[string]any{"resourceVersion": "1"}
	short := keySecret(testVolumeKey)
	short["data"].(map[string]any)["CRYPTO_KEY_SIZE"] = b64("256")
	for name, secret := range map[string]map[string]any{"unlabeled": unlabeled, "short key size": short} {
		t.Run(name, func(t *testing.T) {
			s := &volumeKeyServer{record: onRecord(), secret: secret}
			changed, _, err := importKey(s, keyFile(t, testVolumeKey, 0o600), "")
			require.NoError(t, err)
			assert.True(t, changed)
			assert.Len(t, s.applied, 1)
		})
	}
}

func TestImportVolumeKeyChangesNothingWhenTheSecretAlreadyMatches(t *testing.T) {
	s := &volumeKeyServer{record: onRecord(), secret: keySecret(testVolumeKey)}
	changed, _, err := importKey(s, keyFile(t, testVolumeKey+"\r\n", 0o600), "")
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
			_, _, err := importKey(c.server, keyFile(t, c.file, c.mode), "")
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
	_, _, err := importKey(s, keyFile(t, testVolumeKey, 0o600), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "after writing it")

	s = &volumeKeyServer{record: onRecord(), failApply: true}
	_, _, err = importKey(s, keyFile(t, testVolumeKey, 0o600), "")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), testVolumeKey)
}

func TestImportVolumeKeyRemovesAKeyCopyLeftInTheLastAppliedAnnotation(t *testing.T) {
	for name, secret := range map[string]map[string]any{
		"matching key": withLastApplied(keySecret(testVolumeKey)),
		"short key size": withLastApplied(func() map[string]any {
			secret := keySecret(testVolumeKey)
			secret["data"].(map[string]any)["CRYPTO_KEY_SIZE"] = b64("256")
			return secret
		}()),
	} {
		t.Run(name, func(t *testing.T) {
			s := &volumeKeyServer{record: onRecord(), secret: secret}
			changed, _, err := importKey(s, keyFile(t, testVolumeKey, 0o600), "")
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

func replacingRecord() map[string]string {
	// Key replacement stopped before recording the new fingerprint, so the
	// record still names the old key that the import file holds.
	return map[string]string{"state": "enabling", "fingerprint": testVolumeKeyFP, "replacingKey": "true"}
}

func TestImportVolumeKeyReplacesAnotherValueOnlyWithItsSavedCopy(t *testing.T) {
	settingRemoved := keySecret(otherVolumeKey)
	delete(settingRemoved["data"].(map[string]any), "CRYPTO_KEY_SIZE")
	large := strings.Repeat("x", 2048)
	otherFP := "fingerprint " + VolumeKeyFingerprint([]byte(otherVolumeKey))
	cases := map[string]struct {
		record map[string]string
		secret map[string]any
		value  string
		want   string
		held   string
	}{
		"another key":                    {onRecord(), keySecret(otherVolumeKey), otherVolumeKey, "Save it first with 'kip cluster volume-encryption key export --to <file>', then run this command again with --displaced <file>", "a key kip did not record (" + otherFP + ")"},
		"not a kip key":                  {onRecord(), keySecret("hunter2"), "hunter2", "holds a value that is not a key kip writes", "a value that is not a key kip writes"},
		"a value larger than a key file": {onRecord(), keySecret(large), large, "Save it first", "a value that is not a key kip writes"},
		"replacement key":                {replacingRecord(), keySecret(otherVolumeKey), otherVolumeKey, "Run 'kip cluster volume-encryption enable' to finish recording it. Nothing was changed. To put the recorded key back instead", "a key kip did not record (" + otherFP + ")"},
		"replacement key, setting gone":  {replacingRecord(), settingRemoved, otherVolumeKey, "restores the settings around that key and records it. Nothing was changed. To put the recorded key back instead", "a key kip did not record (" + otherFP + ")"},
		"replacement value not a key":    {replacingRecord(), keySecret("broken-value"), "broken-value", "Save it first", "a value that is not a key kip writes"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := &volumeKeyServer{record: c.record, secret: c.secret}
			_, _, err := importKey(s, keyFile(t, testVolumeKey, 0o600), "")
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.want)
			assert.Contains(t, err.Error(), "--displaced <file>")
			assert.NotContains(t, err.Error(), c.value)
			if CheckVolumeKey([]byte(c.value)) != nil {
				assert.NotContains(t, err.Error(), VolumeKeyFingerprint([]byte(c.value)), "a value set by hand gets no fingerprint")
			}
			assert.Empty(t, s.applied, "nothing is written without a saved copy")

			_, _, err = importKey(s, keyFile(t, testVolumeKey, 0o600), keyFile(t, c.value+"\n", 0o600))
			require.Error(t, err, "a copy with a trailing newline is not the same value")
			assert.Contains(t, err.Error(), "does not hold what the Secret")
			assert.NotContains(t, err.Error(), c.value)
			assert.Empty(t, s.applied)

			changed, replaced, err := importKey(s, keyFile(t, testVolumeKey, 0o600), keyFile(t, c.value, 0o600))
			require.NoError(t, err)
			assert.True(t, changed)
			assert.Equal(t, c.held, replaced)
			assert.Equal(t, b64(testVolumeKey), s.secret["data"].(map[string]any)["CRYPTO_KEY_VALUE"])
		})
	}
}

func TestImportVolumeKeyRefusesASecretReadWithoutAResourceVersion(t *testing.T) {
	secret := keySecret(testVolumeKey)
	secret["metadata"] = map[string]any{}
	s := &volumeKeyServer{record: onRecord(), secret: secret}
	_, _, err := importKey(s, keyFile(t, testVolumeKey, 0o600), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "without a resource version")
	assert.Empty(t, s.applied)
}

func TestImportVolumeKeyChecksTheDisplacedFileLikeAKeyFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no group permissions")
	}
	s := &volumeKeyServer{record: onRecord(), secret: keySecret(otherVolumeKey)}
	_, _, err := importKey(s, keyFile(t, testVolumeKey, 0o600), keyFile(t, otherVolumeKey, 0o640))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--displaced")
	assert.Contains(t, err.Error(), "chmod 600")
	_, _, err = importKey(s, keyFile(t, testVolumeKey, 0o600), keyFile(t, strings.Repeat("x", 1<<20+1), 0o600))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "larger than a Secret can hold")
	assert.Empty(t, s.applied)
}

func TestImportVolumeKeyNeedsNoSavedCopyOfAnEmptyValue(t *testing.T) {
	secret := keySecret(testVolumeKey)
	delete(secret["data"].(map[string]any), "CRYPTO_KEY_VALUE")
	s := &volumeKeyServer{record: onRecord(), secret: secret}
	changed, replaced, err := importKey(s, keyFile(t, testVolumeKey, 0o600), "")
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Empty(t, replaced)
}

func TestImportVolumeKeyRefusesWhileTheReplacementKeyIsMissing(t *testing.T) {
	s := &volumeKeyServer{record: replacingRecord(), volumes: "pvc-1\ttrue\tshop\tdata-db-0\t\tattached\npvc-2\ttrue\t\t\t\tdetached\n"}
	_, _, err := importKey(s, keyFile(t, testVolumeKey, 0o600), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "encrypted volumes exist: pvc-2 (no claim), shop/data-db-0")
	assert.Contains(t, err.Error(), "confirmation in a terminal")
	assert.Contains(t, err.Error(), "nothing was changed")
	assert.NotContains(t, err.Error(), "elete")
	assert.Nil(t, s.secret)
	assert.Empty(t, s.applied)

	s = &volumeKeyServer{record: replacingRecord(), failVolumes: true}
	_, _, err = importKey(s, keyFile(t, testVolumeKey, 0o600), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not read the Longhorn volumes")
	assert.Empty(t, s.applied)

	// No encrypted volume can need the missing key, so import restores it.
	s = &volumeKeyServer{record: replacingRecord(), volumes: "pvc-1\tfalse\tshop\tcache-0\t\tattached\n"}
	changed, _, err := importKey(s, keyFile(t, testVolumeKey, 0o600), "")
	require.NoError(t, err)
	assert.True(t, changed)
}

func TestImportVolumeKeyRefusesWhileTheReplacementSecretHoldsNoKey(t *testing.T) {
	emptySecret := func() map[string]any { return keySecret("") }
	noField := func() map[string]any {
		secret := keySecret(testVolumeKey)
		delete(secret["data"].(map[string]any), "CRYPTO_KEY_VALUE")
		return secret
	}
	for name, secret := range map[string]func() map[string]any{"empty value": emptySecret, "no value field": noField} {
		s := &volumeKeyServer{record: replacingRecord(), secret: secret(), volumes: "pvc-1\ttrue\tshop\tdata-db-0\t\tattached\n"}
		_, _, err := importKey(s, keyFile(t, testVolumeKey, 0o600), "")
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "encrypted volumes exist: shop/data-db-0", name)
		assert.Empty(t, s.applied, name)

		s = &volumeKeyServer{record: replacingRecord(), secret: secret(), failVolumes: true}
		_, _, err = importKey(s, keyFile(t, testVolumeKey, 0o600), "")
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "could not read the Longhorn volumes", name)
		assert.Empty(t, s.applied, name)

		s = &volumeKeyServer{record: replacingRecord(), secret: secret(), volumes: "pvc-1\tfalse\tshop\tcache-0\t\tattached\n"}
		changed, _, err := importKey(s, keyFile(t, testVolumeKey, 0o600), "")
		require.NoError(t, err, name)
		assert.True(t, changed, name)
	}
}

func TestImportVolumeKeyRewritesASecretWhoseDataIsNotBase64(t *testing.T) {
	secret := keySecret(testVolumeKey)
	secret["data"].(map[string]any)["CRYPTO_KEY_CIPHER"] = "!"
	s := &volumeKeyServer{record: onRecord(), secret: secret}
	changed, _, err := importKey(s, keyFile(t, testVolumeKey, 0o600), "")
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Len(t, s.applied, 1)
}

func TestExportVolumeKeyNamesEnableForAMissingKeyThatWasNeverExported(t *testing.T) {
	_, err := ExportVolumeKey(&volumeKeyServer{record: onRecord()}, filepath.Join(t.TempDir(), "volume.key"), func(string) error { return nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "if the key was saved. If no encrypted volume exists, 'kip cluster volume-encryption enable' creates a new key instead")

	exported := onRecord()
	exported["exported"] = "true"
	_, err = ExportVolumeKey(&volumeKeyServer{record: exported}, filepath.Join(t.TempDir(), "volume.key"), func(string) error { return nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Restore it with 'kip cluster volume-encryption key import --from <file>'")
	assert.NotContains(t, err.Error(), "creates a new key")
}

func TestImportVolumeKeyRefusesARecordInAnUnknownState(t *testing.T) {
	server := &volumeKeyServer{record: map[string]string{"state": "off", "fingerprint": testVolumeKeyFP}}
	_, _, err := importKey(server, keyFile(t, testVolumeKey, 0o600), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not in the form kip writes")
	assert.Nil(t, server.secret, "nothing was written")
}

func TestImportVolumeKeyNeverOverwritesASecretCreatedAfterItsRead(t *testing.T) {
	s := &volumeKeyServer{record: onRecord(), race: keySecret(otherVolumeKey)}
	_, _, err := importKey(s, keyFile(t, testVolumeKey, 0o600), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Run the command again")
	assert.NotContains(t, err.Error(), testVolumeKey)
	assert.Equal(t, b64(otherVolumeKey), s.secret["data"].(map[string]any)["CRYPTO_KEY_VALUE"], "the Secret created meanwhile is kept")
}

func TestImportVolumeKeyNeverOverwritesASecretThatChangedAfterItsRead(t *testing.T) {
	unlabeled := keySecret(testVolumeKey)
	unlabeled["metadata"] = map[string]any{"resourceVersion": "1"}
	changed := keySecret(otherVolumeKey)
	changed["metadata"].(map[string]any)["resourceVersion"] = "2"
	s := &volumeKeyServer{record: onRecord(), secret: unlabeled, race: changed}
	_, _, err := importKey(s, keyFile(t, testVolumeKey, 0o600), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Run the command again")
	assert.Equal(t, b64(otherVolumeKey), s.secret["data"].(map[string]any)["CRYPTO_KEY_VALUE"], "the changed Secret is kept")
	require.Len(t, s.applied, 1)
	assert.Contains(t, s.applied[0], `"resourceVersion":"1"`, "the write is conditional on the version kip read")
}

func TestExportVolumeKeySavesWhatTheSecretHoldsAndRecordsOnlyTheRecordedKey(t *testing.T) {
	recordedKeyOddSettings := keySecret(testVolumeKey)
	recordedKeyOddSettings["data"].(map[string]any)["CRYPTO_KEY_CIPHER"] = b64("aes-cbc-essiv:sha256")
	notAKey := keySecret("hunter2")
	replacing := map[string]string{"state": "enabling", "fingerprint": testVolumeKeyFP, "replacingKey": "true"}
	cases := map[string]struct {
		record   map[string]string
		secret   map[string]any
		saved    string
		recorded bool
		note     string
	}{
		"recorded key, other settings":       {onRecord(), recordedKeyOddSettings, testVolumeKey, true, ""},
		"another key":                        {onRecord(), keySecret(otherVolumeKey), otherVolumeKey, false, "a key kip did not record (fingerprint " + VolumeKeyFingerprint([]byte(otherVolumeKey)) + ")"},
		"not a kip key":                      {onRecord(), notAKey, "hunter2", false, "a value that is not a key kip writes, not the key"},
		"replacement key":                    {replacing, keySecret(otherVolumeKey), otherVolumeKey, false, "'kip cluster volume-encryption enable' records this one, and --displaced puts the recorded key back instead"},
		"another key, recorded key exported": {map[string]string{"state": "on", "fingerprint": testVolumeKeyFP, "exported": "true"}, keySecret(otherVolumeKey), otherVolumeKey, false, "Saving it does not change whether the recorded key counts as exported"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := &volumeKeyServer{record: c.record, secret: c.secret}
			exportedBefore, flagSet := c.record["exported"]
			path := filepath.Join(t.TempDir(), "volume.key")
			var note string
			recorded, err := ExportVolumeKey(s, path, func(n string) error { note = n; return nil })
			require.NoError(t, err)
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, c.saved, string(got), "the file holds exactly what the Secret holds")
			assert.Equal(t, c.recorded, recorded)
			if c.recorded {
				assert.Equal(t, "true", s.record["exported"])
				assert.Empty(t, note)
				return
			}
			exportedAfter, stillSet := s.record["exported"]
			assert.Equal(t, flagSet, stillSet, "saving another value leaves the record's export flag as it was")
			assert.Equal(t, exportedBefore, exportedAfter, "saving another value leaves the record's export flag as it was")
			for _, command := range s.commands {
				assert.NotContains(t, command, "patch configmap", "nothing is recorded for another value")
			}
			assert.NotContains(t, note, "not exported")
			assert.Contains(t, note, c.note)
			assert.Contains(t, note, "fingerprint "+testVolumeKeyFP)
			assert.NotContains(t, note, c.saved)
		})
	}
}

func TestRestoreKeyAdviceFollowsWhatTheSecretHoldsAndTheExport(t *testing.T) {
	exported := ParseVolumeEncryptionRecord(map[string]string{"state": "on", "fingerprint": testVolumeKeyFP, "exported": "true"})
	unexported := ParseVolumeEncryptionRecord(onRecord())
	recorded := LiveVolumeKey{Exists: true, Value: []byte(testVolumeKey)}
	other := LiveVolumeKey{Exists: true, Value: []byte(otherVolumeKey)}
	empty := LiveVolumeKey{Exists: true}
	displace := "Save what it holds with 'kip cluster volume-encryption key export --to <saved>', then restore the recorded key with 'kip cluster volume-encryption key import --from <file> --displaced <saved>'"

	assert.Equal(t, MissingKeyAdvice(unexported), RestoreKeyAdvice(unexported, empty))
	assert.Equal(t, MissingKeyAdvice(exported), RestoreKeyAdvice(exported, empty))
	assert.Equal(t, RewriteKeyAdvice(unexported), RestoreKeyAdvice(unexported, recorded))
	assert.Equal(t, RewriteKeyAdvice(exported), RestoreKeyAdvice(exported, recorded))
	assert.Equal(t, displace, RestoreKeyAdvice(exported, other))
	assert.Equal(t, displace+" if the recorded key was saved, or import it from a copy of the server's disk taken while it was live", RestoreKeyAdvice(unexported, other))
}

func TestMissingKeyDescribesAnAbsentAndAnEmptySecret(t *testing.T) {
	assert.Equal(t, "is missing", LiveVolumeKey{}.MissingKey())
	assert.Equal(t, "holds no key", LiveVolumeKey{Exists: true}.MissingKey())
}
