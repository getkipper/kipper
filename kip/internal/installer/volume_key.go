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
	// VolumeKeyNamespace is the namespace of VolumeKeySecret.
	VolumeKeyNamespace = "longhorn-system"
	// VolumeEncryptionConfigMap names the ConfigMap in kipper-system that
	// records the state of volume encryption.
	VolumeEncryptionConfigMap = "volume-encryption"

	volumeKeyField        = "CRYPTO_KEY_VALUE"
	volumeKeyRawBytes     = 64
	maxVolumeKeyFileBytes = 1024
	lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"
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

// WellFormed reports whether the fingerprint is nonempty and the state is
// "enabling" or "on".
func (r VolumeEncryptionRecord) WellFormed() bool {
	return r.Fingerprint != "" && (r.State == "enabling" || r.State == "on")
}

// MissingKeyAdvice returns recovery instructions for a missing key Secret.
// If the key was never exported, it may have no saved file to import, so the
// instructions also explain how enable creates a new key when no encrypted
// volume exists.
func MissingKeyAdvice(rec VolumeEncryptionRecord) string {
	if rec.Exported {
		return "Restore it with 'kip cluster volume-encryption key import --from <file>'"
	}
	return "Restore it with 'kip cluster volume-encryption key import --from <file>' if the key was saved. If no encrypted volume exists, 'kip cluster volume-encryption enable' creates a new key instead"
}

// RewriteKeyAdvice returns instructions for restoring backup exclusion and
// removing a last-applied copy from a Secret holding the recorded key. It
// includes exporting the key first if the record shows it was never exported.
func RewriteKeyAdvice(rec VolumeEncryptionRecord) string {
	if rec.Exported {
		return "Rewrite it with 'kip cluster volume-encryption key import --from <file>'"
	}
	return "Save the key with 'kip cluster volume-encryption key export --to <file>' first, then rewrite the Secret with 'kip cluster volume-encryption key import --from <file>'"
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
	out, err := client.Run("kubectl -n " + NodeRecordsNamespace + " get configmap " + VolumeEncryptionConfigMap + " --ignore-not-found --request-timeout=30s -o json 2>/dev/null")
	if err != nil {
		return nil, fmt.Errorf("reading ConfigMap %s/%s failed", NodeRecordsNamespace, VolumeEncryptionConfigMap)
	}
	if strings.TrimSpace(out) == "" {
		return nil, nil
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &cm); err != nil {
		return nil, fmt.Errorf("ConfigMap %s/%s is not valid JSON", NodeRecordsNamespace, VolumeEncryptionConfigMap)
	}
	rec := ParseVolumeEncryptionRecord(cm.Data)
	return &rec, nil
}

// ParseVolumeEncryptionRecord reads the record from its ConfigMap's data without
// validation. Missing fields have zero values. Boolean fields are true only
// when their stored value is exactly "true".
func ParseVolumeEncryptionRecord(d map[string]string) VolumeEncryptionRecord {
	return VolumeEncryptionRecord{
		State:          d["state"],
		StartedAt:      d["startedAt"],
		Fingerprint:    d["fingerprint"],
		Exported:       d["exported"] == "true",
		ReplacingKey:   d["replacingKey"] == "true",
		BackupsChecked: d["backupsChecked"] == "true",
	}
}

// LiveVolumeKey describes the cluster's key Secret. Its zero value represents
// a missing Secret. Key is set only when the key is valid and every required
// cryptsetup setting matches kip's settings. Value holds the stored key even
// when validation fails. Labeled reports the backup exclusion label, and
// LastApplied reports the presence of the client-side kubectl apply annotation,
// which can contain a copy of the Secret's data.
type LiveVolumeKey struct {
	Exists      bool
	Key         []byte
	Value       []byte
	Labeled     bool
	LastApplied bool
}

// holds reports whether the Secret holds key with kip's settings and backup
// exclusion label, and without a last-applied annotation that could copy the key.
func (l LiveVolumeKey) holds(key []byte) bool {
	return l.safe() && l.Key != nil && subtle.ConstantTimeCompare(l.Key, key) == 1
}

// safe reports whether the Secret carries its backup exclusion label and no
// last-applied annotation that could copy the key.
func (l LiveVolumeKey) safe() bool {
	return l.Labeled && !l.LastApplied
}

// readVolumeKeySecret reads the key Secret. Errors name only the Secret, so
// the key never reaches a diagnostic.
func readVolumeKeySecret(client CommandRunner) (LiveVolumeKey, error) {
	name := VolumeKeyNamespace + "/" + VolumeKeySecret
	out, err := client.Run("kubectl -n " + VolumeKeyNamespace + " get secret " + VolumeKeySecret + " --ignore-not-found --request-timeout=30s -o json 2>/dev/null")
	if err != nil {
		return LiveVolumeKey{}, fmt.Errorf("reading Secret %s failed", name)
	}
	if strings.TrimSpace(out) == "" {
		return LiveVolumeKey{}, nil
	}
	var secret struct {
		Metadata struct {
			Labels      map[string]string `json:"labels"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &secret); err != nil {
		return LiveVolumeKey{}, fmt.Errorf("the Secret %s is not valid JSON", name)
	}
	// Skip invalid base64 so malformed required fields can be repaired by import.
	data := map[string][]byte{}
	for field, encoded := range secret.Data {
		if v, err := base64.StdEncoding.DecodeString(encoded); err == nil {
			data[field] = v
		}
	}
	return VolumeKeyFromSecret(secret.Metadata.Labels, secret.Metadata.Annotations, data), nil
}

// VolumeKeyFromSecret describes an existing key Secret from its labels,
// annotations and decoded data. Exists is true even for empty input. Key is nil
// if validation fails. Key and Value share the input data's underlying bytes.
func VolumeKeyFromSecret(labels, annotations map[string]string, data map[string][]byte) LiveVolumeKey {
	_, lastApplied := annotations[lastAppliedAnnotation]
	return LiveVolumeKey{
		Exists:      true,
		Key:         wellFormedVolumeKey(data),
		Value:       data[volumeKeyField],
		Labeled:     labels["velero.io/exclude-from-backup"] == "true",
		LastApplied: lastApplied,
	}
}

// wellFormedVolumeKey returns the key from a Secret's decoded data when every
// setting is as kip writes it and the key is valid, and nil otherwise.
func wellFormedVolumeKey(data map[string][]byte) []byte {
	for field, want := range volumeKeySettings {
		if string(data[field]) != want {
			return nil
		}
	}
	key := data[volumeKeyField]
	if CheckVolumeKey(key) != nil {
		return nil
	}
	return key
}

// VolumeKeySecretData returns the key Secret's data as kip writes it: the
// key value and the settings Longhorn passes to cryptsetup. The returned map
// shares key's underlying bytes. Call CheckVolumeKey first to validate the key.
func VolumeKeySecretData(key []byte) map[string][]byte {
	data := map[string][]byte{volumeKeyField: key}
	for field, value := range volumeKeySettings {
		data[field] = []byte(value)
	}
	return data
}

// replacementAtRisk reports whether enable is replacing the key and the
// Secret holds something other than key, which may be the new key that a
// volume already uses even when the Secret is malformed.
func replacementAtRisk(rec *VolumeEncryptionRecord, live LiveVolumeKey, key []byte) bool {
	return rec.ReplacingKey && live.Exists && subtle.ConstantTimeCompare(live.Value, key) != 1
}

// UnrecordedKeyAdvice explains why kip leaves an existing Secret alone while
// enable is replacing the key, and how enable handles its contents. Callers must
// first establish that replacement is in progress and the Secret holds an
// unrecorded value. The text starts with a lowercase letter for use in errors.
func UnrecordedKeyAdvice(live LiveVolumeKey) string {
	name := VolumeKeyNamespace + "/" + VolumeKeySecret
	switch {
	case live.Key != nil:
		return fmt.Sprintf("the Secret %s holds a new key that kip has not recorded yet. Run 'kip cluster volume-encryption enable' to finish recording it", name)
	case CheckVolumeKey(live.Value) == nil:
		return fmt.Sprintf("the Secret %s holds a key that kip has not recorded yet, and its settings are not the ones kip writes. Run 'kip cluster volume-encryption enable', which restores the settings around that key and records it", name)
	default:
		return fmt.Sprintf("the Secret %s holds a value kip cannot read as a key while kip is replacing the key. A volume created during replacement may depend on it, so kip leaves it unchanged. Run 'kip cluster volume-encryption enable', which replaces it only when no encrypted volume exists", name)
	}
}

// writeVolumeKeySecret sends the key through stdin to keep it out of command
// lines. It uses server-side apply and, when lastApplied is true, removes the
// annotation left by an earlier client-side apply to remove that copy of the key.
func writeVolumeKeySecret(client CommandRunner, key []byte, lastApplied bool) error {
	// JSON marshaling supplies the base64 encoding required by Secret data.
	manifest, err := json.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"type":       "Opaque",
		"metadata": map[string]any{
			"name":      VolumeKeySecret,
			"namespace": VolumeKeyNamespace,
			"labels":    map[string]string{"velero.io/exclude-from-backup": "true"},
		},
		"data": VolumeKeySecretData(key),
	})
	if err != nil {
		return err
	}
	if _, err := client.RunStdin("kubectl apply --server-side --force-conflicts --field-manager=kip -f - >/dev/null 2>&1", bytes.NewReader(manifest)); err != nil {
		return fmt.Errorf("writing Secret %s/%s failed", VolumeKeyNamespace, VolumeKeySecret)
	}
	if lastApplied {
		if _, err := client.Run("kubectl -n " + VolumeKeyNamespace + " annotate secret " + VolumeKeySecret + " " + lastAppliedAnnotation + "- >/dev/null 2>&1"); err != nil {
			return fmt.Errorf("removing the annotation %s from Secret %s/%s failed", lastAppliedAnnotation, VolumeKeyNamespace, VolumeKeySecret)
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
	if !rec.WellFormed() {
		return nil, fmt.Errorf("ConfigMap %s/%s is not in the form kip writes, so kip leaves the volume encryption key as it is", NodeRecordsNamespace, VolumeEncryptionConfigMap)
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
	name := VolumeKeyNamespace + "/" + VolumeKeySecret
	switch {
	case rec.ReplacingKey && live.Exists && VolumeKeyFingerprint(live.Value) != rec.Fingerprint:
		return errors.New(UnrecordedKeyAdvice(live) + ", then export the key")
	case !live.Exists:
		return fmt.Errorf("the Secret %s is missing. %s", name, MissingKeyAdvice(*rec))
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
	if _, err := client.Run("kubectl -n " + NodeRecordsNamespace + " patch configmap " + VolumeEncryptionConfigMap + ` --type merge -p '{"data":{"exported":"true"}}' >/dev/null`); err != nil {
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
		return false, errors.New(UnrecordedKeyAdvice(live) + ". Nothing was changed")
	}
	if err := writeVolumeKeySecret(client, key, live.LastApplied); err != nil {
		return false, err
	}
	live, err = readVolumeKeySecret(client)
	if err != nil {
		return true, fmt.Errorf("the Secret %s/%s was written, but reading it back failed. Run the import again", VolumeKeyNamespace, VolumeKeySecret)
	}
	if !live.holds(key) {
		return true, fmt.Errorf("the Secret %s/%s does not hold the imported key after writing it. Run the import again", VolumeKeyNamespace, VolumeKeySecret)
	}
	return true, nil
}
