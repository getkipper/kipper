package installer

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
)

const (
	// VolumeKeySecret names the Secret in longhorn-system that holds the key
	// for encrypted Longhorn volumes and the settings Longhorn passes to
	// cryptsetup.
	VolumeKeySecret = "longhorn-crypto" //nolint:gosec // G101: Kubernetes Secret object name, not a credential value

	volumeKeyNamespace         = "longhorn-system"
	volumeKeyField             = "CRYPTO_KEY_VALUE"
	volumeKeyRawBytes          = 64
	volumeEncryptionRecordName = "volume-encryption"
	maxVolumeKeyFileBytes      = 1024
	lastAppliedAnnotation      = "kubectl.kubernetes.io/last-applied-configuration"
)

// volumeKeySettings are the Secret's fields besides the key, as Longhorn
// reads them.
var volumeKeySettings = map[string]string{
	"CRYPTO_KEY_PROVIDER": "secret",
	"CRYPTO_KEY_CIPHER":   "aes-xts-plain64",
	"CRYPTO_KEY_HASH":     "sha256",
	"CRYPTO_KEY_SIZE":     "512",
	"CRYPTO_PBKDF":        "pbkdf2",
}

// VolumeEncryptionRecord is the state of volume encryption on a cluster, kept
// in a ConfigMap in kipper-system. Fingerprint identifies the key without
// revealing it, and Exported records that the key was saved to a file.
type VolumeEncryptionRecord struct {
	State          string
	StartedAt      string
	Fingerprint    string
	Exported       bool
	ReplacingKey   bool
	BackupsChecked bool
}

// VolumeKeyFingerprint returns the first 16 lowercase hexadecimal characters
// of the SHA-256 hash of key, using its base64 text rather than its decoded bytes.
func VolumeKeyFingerprint(key []byte) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])[:16]
}

// CheckVolumeKey returns an error unless key is the padded standard base64 of
// 64 bytes, with no whitespace.
func CheckVolumeKey(key []byte) error {
	raw, err := base64.StdEncoding.Strict().DecodeString(string(key))
	if err != nil || len(raw) != volumeKeyRawBytes || len(key) != base64.StdEncoding.EncodedLen(volumeKeyRawBytes) {
		return errors.New("not a volume encryption key")
	}
	return nil
}

// ReadVolumeEncryptionRecord returns the cluster's volume encryption record,
// or nil when there is none. Errors never include the command's output.
func ReadVolumeEncryptionRecord(client CommandRunner) (*VolumeEncryptionRecord, error) {
	out, err := client.Run("kubectl -n " + NodeRecordsNamespace + " get configmap " + volumeEncryptionRecordName + " --ignore-not-found -o json 2>/dev/null")
	if err != nil {
		return nil, fmt.Errorf("reading ConfigMap %s/%s failed", NodeRecordsNamespace, volumeEncryptionRecordName)
	}
	if strings.TrimSpace(out) == "" {
		return nil, nil
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &cm); err != nil {
		return nil, fmt.Errorf("ConfigMap %s/%s is not valid JSON", NodeRecordsNamespace, volumeEncryptionRecordName)
	}
	d := cm.Data
	return &VolumeEncryptionRecord{
		State:          d["state"],
		StartedAt:      d["startedAt"],
		Fingerprint:    d["fingerprint"],
		Exported:       d["exported"] == "true",
		ReplacingKey:   d["replacingKey"] == "true",
		BackupsChecked: d["backupsChecked"] == "true",
	}, nil
}

// liveVolumeKey is what the cluster's key Secret holds. Key is set only when
// the Secret is well formed: every setting as kip writes it and a valid key.
// Value is the stored key value whatever its form. LastApplied reports the
// annotation client-side kubectl apply leaves, which holds a copy of the
// Secret's data.
type liveVolumeKey struct {
	Exists      bool
	Key         []byte
	Value       []byte
	Labeled     bool
	LastApplied bool
}

// holds reports whether the Secret holds key in the form kip writes, with no
// other copy of it in an annotation.
func (l liveVolumeKey) holds(key []byte) bool {
	return l.Labeled && !l.LastApplied && l.Key != nil && subtle.ConstantTimeCompare(l.Key, key) == 1
}

// readVolumeKeySecret reads the key Secret. Errors name only the Secret, so
// the key never reaches a diagnostic.
func readVolumeKeySecret(client CommandRunner) (liveVolumeKey, error) {
	name := volumeKeyNamespace + "/" + VolumeKeySecret
	out, err := client.Run("kubectl -n " + volumeKeyNamespace + " get secret " + VolumeKeySecret + " --ignore-not-found -o json 2>/dev/null")
	if err != nil {
		return liveVolumeKey{}, fmt.Errorf("reading Secret %s failed", name)
	}
	if strings.TrimSpace(out) == "" {
		return liveVolumeKey{}, nil
	}
	var secret struct {
		Metadata struct {
			Labels      map[string]string `json:"labels"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &secret); err != nil {
		return liveVolumeKey{}, fmt.Errorf("the Secret %s is not valid JSON", name)
	}
	_, lastApplied := secret.Metadata.Annotations[lastAppliedAnnotation]
	return liveVolumeKey{
		Exists:      true,
		Key:         wellFormedVolumeKey(secret.Data),
		Value:       decodedField(secret.Data, volumeKeyField),
		Labeled:     secret.Metadata.Labels["velero.io/exclude-from-backup"] == "true",
		LastApplied: lastApplied,
	}, nil
}

// wellFormedVolumeKey returns the key from a Secret's base64 data when every
// setting is as kip writes it and the key is valid, and nil otherwise.
func wellFormedVolumeKey(data map[string]string) []byte {
	for field, want := range volumeKeySettings {
		if string(decodedField(data, field)) != want {
			return nil
		}
	}
	key := decodedField(data, volumeKeyField)
	if CheckVolumeKey(key) != nil {
		return nil
	}
	return key
}

// decodedField decodes a Secret data field. A missing or empty field returns
// an empty slice, and invalid base64 returns nil.
func decodedField(data map[string]string, field string) []byte {
	v, err := base64.StdEncoding.DecodeString(data[field])
	if err != nil {
		return nil
	}
	return v
}

// replacementAtRisk reports whether enable is replacing the key and the
// Secret holds something other than key, which may be the new key that a
// volume already uses even when the Secret is malformed.
func replacementAtRisk(rec *VolumeEncryptionRecord, live liveVolumeKey, key []byte) bool {
	return rec.ReplacingKey && live.Exists && subtle.ConstantTimeCompare(live.Value, key) != 1
}

// unrecordedKeyError explains why kip leaves the Secret alone while enable is
// replacing the key, and what enable does with what the Secret holds.
func unrecordedKeyError(live liveVolumeKey) string {
	name := volumeKeyNamespace + "/" + VolumeKeySecret
	switch {
	case live.Key != nil:
		return fmt.Sprintf("the Secret %s holds a new key that kip has not recorded yet. Run 'kip cluster volume-encryption enable' to finish recording it", name)
	case CheckVolumeKey(live.Value) == nil:
		return fmt.Sprintf("the Secret %s holds a key that kip has not recorded yet, and its settings are not the ones kip writes. Run 'kip cluster volume-encryption enable', which restores the settings around that key and records it", name)
	default:
		return fmt.Sprintf("the Secret %s holds a value kip cannot read as a key while kip is replacing the key. A volume created since may depend on it, so kip leaves it as it is. Run 'kip cluster volume-encryption enable', which replaces it only when no encrypted volume exists", name)
	}
}

// writeVolumeKeySecret sends the key through stdin to keep it out of command
// lines. It uses server-side apply and, when lastApplied is true, removes the
// annotation left by an earlier client-side apply to remove that copy of the key.
func writeVolumeKeySecret(client CommandRunner, key []byte, lastApplied bool) error {
	data := map[string]string{volumeKeyField: base64.StdEncoding.EncodeToString(key)}
	for field, value := range volumeKeySettings {
		data[field] = base64.StdEncoding.EncodeToString([]byte(value))
	}
	manifest, err := json.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"type":       "Opaque",
		"metadata": map[string]any{
			"name":      VolumeKeySecret,
			"namespace": volumeKeyNamespace,
			"labels":    map[string]string{"velero.io/exclude-from-backup": "true"},
		},
		"data": data,
	})
	if err != nil {
		return err
	}
	if _, err := client.RunStdin("kubectl apply --server-side --force-conflicts --field-manager=kip -f - >/dev/null 2>&1", bytes.NewReader(manifest)); err != nil {
		return fmt.Errorf("writing Secret %s/%s failed", volumeKeyNamespace, VolumeKeySecret)
	}
	if lastApplied {
		if _, err := client.Run("kubectl -n " + volumeKeyNamespace + " annotate secret " + VolumeKeySecret + " " + lastAppliedAnnotation + "- >/dev/null 2>&1"); err != nil {
			return fmt.Errorf("removing the annotation %s from Secret %s/%s failed", lastAppliedAnnotation, volumeKeyNamespace, VolumeKeySecret)
		}
	}
	return nil
}

// recordedVolumeKey returns the cluster's record when it names a key.
func recordedVolumeKey(client CommandRunner) (*VolumeEncryptionRecord, error) {
	rec, err := ReadVolumeEncryptionRecord(client)
	if err != nil {
		return nil, err
	}
	if rec == nil || rec.Fingerprint == "" {
		return nil, nil
	}
	return rec, nil
}

// ExportVolumeKey saves the cluster's volume encryption key to a new file at
// path, then records the export in the cluster's ConfigMap. The file contains
// only the key, with no newline. Its mode is 0600 on Unix, and it inherits its
// folder's permissions on Windows. An existing file or symlink causes an error.
// The Secret must hold a valid key matching the recorded fingerprint.
// ExportVolumeKey calls confirm after validating the Secret and before writing
// the file. The callback must be non-nil, and its error cancels the export.
// If recording the export fails, the saved file remains and an error is returned.
func ExportVolumeKey(client CommandRunner, path string, confirm func() error) error {
	rec, err := recordedVolumeKey(client)
	if err != nil {
		return err
	}
	if rec == nil {
		return errors.New("this cluster has no volume encryption key, so there is nothing to export")
	}
	live, err := readVolumeKeySecret(client)
	if err != nil {
		return err
	}
	name := volumeKeyNamespace + "/" + VolumeKeySecret
	switch {
	case rec.ReplacingKey && live.Exists && VolumeKeyFingerprint(live.Value) != rec.Fingerprint:
		return errors.New(unrecordedKeyError(live) + ", then export the key")
	case !live.Exists:
		return fmt.Errorf("the Secret %s is missing. Restore it from an earlier export with 'kip cluster volume-encryption key import --from <file>'", name)
	case live.Key == nil:
		return fmt.Errorf("the Secret %s is malformed. Restore it from an earlier export with 'kip cluster volume-encryption key import --from <file>'", name)
	case VolumeKeyFingerprint(live.Key) != rec.Fingerprint:
		return fmt.Errorf("the Secret %s does not match the recorded key (fingerprint %s). Restore it from an earlier export with 'kip cluster volume-encryption key import --from <file>'", name, rec.Fingerprint)
	}
	if err := confirm(); err != nil {
		return err
	}
	if err := writeNewKeyFile("--to", path, live.Key); err != nil {
		return err
	}
	if _, err := client.Run("kubectl -n " + NodeRecordsNamespace + " patch configmap " + volumeEncryptionRecordName + ` --type merge -p '{"data":{"exported":"true"}}' >/dev/null`); err != nil {
		return fmt.Errorf("the key was saved to %s, but recording the export failed: %w. Export it again to a new file so the cluster records it", path, err)
	}
	return nil
}

// ReadVolumeKeyFile reads an exported volume encryption key from a regular
// file of at most 1 KiB, removing one trailing LF or CRLF and validating the
// key with CheckVolumeKey. On systems other than Windows, it rejects any group
// or other permissions. On Windows, the caller is responsible for checking
// the file's ACL.
func ReadVolumeKeyFile(path string) ([]byte, error) {
	const flag = "--from"
	f, err := openWithoutBlocking(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", flag, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", flag, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s %s is not a regular file", flag, path)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s %s grants permissions to other users. Run chmod 600 %s", flag, path, path)
	}
	content, err := io.ReadAll(io.LimitReader(f, maxVolumeKeyFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", flag, err)
	}
	key := content
	if trimmed, ok := bytes.CutSuffix(content, []byte("\n")); ok {
		key = bytes.TrimSuffix(trimmed, []byte("\r"))
	}
	if len(content) > maxVolumeKeyFileBytes || CheckVolumeKey(key) != nil {
		return nil, fmt.Errorf("%s %s is not a volume encryption key exported by kip", flag, path)
	}
	return key, nil
}

// ImportVolumeKey restores the cluster's key Secret from a file validated by
// ReadVolumeKeyFile. The key must match the recorded fingerprint. It writes the
// Secret when it is missing, malformed, lacks its backup exclusion label, holds
// another key or carries a last-applied annotation, which it removes. While
// key replacement is in progress, it refuses to overwrite a Secret holding any
// other value, even a malformed one, because a volume may already depend on it.
// It reads the Secret back to verify the write. It returns false and nil when
// the Secret already matches. A true result means the write and any annotation
// removal succeeded, even if verification then fails. A false result with an
// error can still mean the Secret was written if annotation removal failed.
func ImportVolumeKey(client CommandRunner, path string) (bool, error) {
	key, err := ReadVolumeKeyFile(path)
	if err != nil {
		return false, err
	}
	rec, err := recordedVolumeKey(client)
	if err != nil {
		return false, err
	}
	if rec == nil {
		return false, errors.New("this cluster has no record of a volume encryption key, so kip cannot check the file against it. Nothing was changed")
	}
	if fp := VolumeKeyFingerprint(key); fp != rec.Fingerprint {
		return false, fmt.Errorf("%s holds a different key (fingerprint %s) from this cluster's (fingerprint %s). Nothing was changed", path, fp, rec.Fingerprint)
	}
	live, err := readVolumeKeySecret(client)
	if err != nil {
		return false, err
	}
	if live.holds(key) {
		return false, nil
	}
	if replacementAtRisk(rec, live, key) {
		return false, errors.New(unrecordedKeyError(live) + ". Nothing was changed")
	}
	if err := writeVolumeKeySecret(client, key, live.LastApplied); err != nil {
		return false, err
	}
	live, err = readVolumeKeySecret(client)
	if err != nil {
		return true, fmt.Errorf("the Secret %s/%s was written, but reading it back failed. Run the import again", volumeKeyNamespace, VolumeKeySecret)
	}
	if !live.holds(key) {
		return true, fmt.Errorf("the Secret %s/%s does not hold the imported key after writing it. Run the import again", volumeKeyNamespace, VolumeKeySecret)
	}
	return true, nil
}
