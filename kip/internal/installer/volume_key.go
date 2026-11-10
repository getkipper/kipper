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
	maxSecretBytes        = 1 << 20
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

// RestoreKeyAdvice returns instructions for restoring the recorded key. It
// includes exporting any other nonempty value first so import can verify that
// a copy exists before replacing it.
func RestoreKeyAdvice(rec VolumeEncryptionRecord, live LiveVolumeKey) string {
	if len(live.Value) == 0 || (CheckVolumeKey(live.Value) == nil && VolumeKeyFingerprint(live.Value) == rec.Fingerprint) {
		return "Restore it with 'kip cluster volume-encryption key import --from <file>'"
	}
	return "Save what it holds with 'kip cluster volume-encryption key export --to <saved>', then restore the recorded key with 'kip cluster volume-encryption key import --from <file> --displaced <saved>'"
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
// which can contain a copy of the Secret's data. ResourceVersion is the version
// kip read, which a write must match.
type LiveVolumeKey struct {
	Exists          bool
	Key             []byte
	Value           []byte
	Labeled         bool
	LastApplied     bool
	ResourceVersion string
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
			ResourceVersion string            `json:"resourceVersion"`
			Labels          map[string]string `json:"labels"`
			Annotations     map[string]string `json:"annotations"`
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
	live := VolumeKeyFromSecret(secret.Metadata.Labels, secret.Metadata.Annotations, data)
	live.ResourceVersion = secret.Metadata.ResourceVersion
	return live, nil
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

// UnrecordedKeyAdvice explains why kip leaves an existing Secret alone while
// enable is replacing the key, and how enable handles its contents. Callers must
// first establish that replacement is in progress and the Secret holds an
// unrecorded value. The text starts with a lowercase letter for use in errors.
func UnrecordedKeyAdvice(live LiveVolumeKey) string {
	name := VolumeKeyNamespace + "/" + VolumeKeySecret
	switch {
	case len(live.Value) == 0:
		return fmt.Sprintf("the Secret %s holds no key value while kip is replacing the key. No volume can use an empty value, so 'kip cluster volume-encryption enable' replaces it", name)
	case live.Key != nil:
		return fmt.Sprintf("the Secret %s holds a new key that kip has not recorded yet. Run 'kip cluster volume-encryption enable' to finish recording it", name)
	case CheckVolumeKey(live.Value) == nil:
		return fmt.Sprintf("the Secret %s holds a key that kip has not recorded yet, and its settings are not the ones kip writes. Run 'kip cluster volume-encryption enable', which restores the settings around that key and records it", name)
	default:
		return fmt.Sprintf("the Secret %s holds a value kip cannot read as a key while kip is replacing the key. A volume created during replacement may depend on it, so kip leaves it unchanged. Save it with 'kip cluster volume-encryption key export --to <file>'. If no encrypted volume exists, run 'kip cluster volume-encryption enable --displaced <file>' to replace it", name)
	}
}

// writeVolumeKeySecret sends the key through stdin to keep it out of command
// lines. It creates a missing Secret or replaces one at live's resource version,
// failing on concurrent changes to preserve them. The replacement omits all
// annotations to remove any last-applied copy of the key.
func writeVolumeKeySecret(client CommandRunner, key []byte, live LiveVolumeKey) error {
	name := VolumeKeyNamespace + "/" + VolumeKeySecret
	metadata := map[string]any{
		"name":      VolumeKeySecret,
		"namespace": VolumeKeyNamespace,
		"labels":    map[string]string{"velero.io/exclude-from-backup": "true"},
	}
	command := "kubectl create -f - >/dev/null 2>&1"
	if live.Exists {
		if live.ResourceVersion == "" {
			return fmt.Errorf("kip read Secret %s without a resource version, so it cannot replace it safely. Nothing was written", name)
		}
		metadata["resourceVersion"] = live.ResourceVersion
		command = "kubectl replace -f - >/dev/null 2>&1"
	}
	// JSON marshaling supplies the base64 encoding required by Secret data.
	manifest, err := json.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"type":       "Opaque",
		"metadata":   metadata,
		"data":       VolumeKeySecretData(key),
	})
	if err != nil {
		return err
	}
	if _, err := client.RunStdin(command, bytes.NewReader(manifest)); err != nil {
		return fmt.Errorf("writing Secret %s failed, possibly because it changed after kip read it, in which case nothing was overwritten. Run the command again, which reads the Secret again. If this repeats, the Secret may be one kip cannot replace, such as one of another type", name)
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

// ExportVolumeKey saves the value in the cluster's key Secret to a new file at
// path, exactly as stored, without adding a newline. Its mode is 0600 on Unix,
// and it inherits its folder's permissions on Windows. An existing file or
// symlink causes an error. It returns true when the saved value is the recorded
// key and only then records the export in the cluster's ConfigMap. Other values,
// including unrecorded keys and values outside kip's key format, are saved so
// import or enable can verify that a copy exists before replacement. The
// record's export flag stays unchanged. Values are saved the same way when no
// key is recorded. A missing or empty key value is an error.
//
// Before writing, ExportVolumeKey calls confirm with an empty note for the
// recorded key. For another value, the note gives the recorded fingerprint or
// says that no key is recorded. It describes the stored value and includes its
// fingerprint only if it passes CheckVolumeKey. The callback must be non-nil,
// and its error cancels the export. If recording the export fails, the saved
// file remains, and the function returns true and an error.
func ExportVolumeKey(client CommandRunner, path string, confirm func(note string) error) (bool, error) {
	rec, err := recordedVolumeKey(client)
	if err != nil {
		return false, err
	}
	live, err := readVolumeKeySecret(client)
	if err != nil {
		return false, err
	}
	name := VolumeKeyNamespace + "/" + VolumeKeySecret
	switch {
	case rec == nil && len(live.Value) == 0:
		return false, errors.New("this cluster has no volume encryption key, so there is nothing to export")
	case !live.Exists:
		return false, fmt.Errorf("the Secret %s is missing. %s", name, MissingKeyAdvice(*rec))
	case len(live.Value) == 0:
		return false, fmt.Errorf("the Secret %s holds no key value, so there is nothing to export. %s", name, MissingKeyAdvice(*rec))
	}
	recorded := rec != nil && CheckVolumeKey(live.Value) == nil && VolumeKeyFingerprint(live.Value) == rec.Fingerprint
	note := ""
	switch {
	case rec == nil:
		note = fmt.Sprintf("kip has no record of a volume encryption key, and the Secret %s holds %s. kip saves a copy so a later replacement can verify that the value was preserved.", name, describeVolumeKeyValue(live.Value))
	case !recorded:
		note = fmt.Sprintf("The Secret %s holds %s, not the key kip recorded (fingerprint %s). kip saves a copy so a later replacement can verify that the value was preserved. Saving it does not change whether the recorded key counts as exported.", name, describeVolumeKeyValue(live.Value), rec.Fingerprint)
		if rec.ReplacingKey && CheckVolumeKey(live.Value) == nil {
			note += " kip is replacing the key: 'kip cluster volume-encryption enable' records this one, and --displaced puts the recorded key back instead."
		}
	}
	if err := confirm(note); err != nil {
		return false, err
	}
	if err := writeNewKeyFile("--to", path, live.Value); err != nil {
		return false, err
	}
	if !recorded {
		return false, nil
	}
	if err := patchVolumeEncryptionRecord(client, map[string]string{"exported": "true"}); err != nil {
		return true, fmt.Errorf("the key was saved to %s, but recording the export failed: %w. Export it again to a new file so the cluster records it", path, err)
	}
	return true, nil
}

// readPrivateFile reads at most limit+1 bytes from the regular file at path,
// opened without blocking so a FIFO cannot stall kip. On systems other than
// Windows, it rejects any group or other permissions. Errors name flag and
// path, never the content.
func readPrivateFile(flag, path string, limit int64) ([]byte, error) {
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
	content, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", flag, err)
	}
	return content, nil
}

// ReadVolumeKeyFile reads an exported volume encryption key from a regular
// file of at most 1 KiB, removing one trailing LF or CRLF and validating the
// key with CheckVolumeKey. On systems other than Windows, it rejects any group
// or other permissions. On Windows, the caller is responsible for checking
// the file's ACL.
func ReadVolumeKeyFile(path string) ([]byte, error) {
	const flag = "--from"
	content, err := readPrivateFile(flag, path, maxVolumeKeyFileBytes)
	if err != nil {
		return nil, err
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

// readDisplacedFile reads a value saved by key export from a regular file of
// at most 1 MiB, preserving its bytes exactly. It requires the same file type
// and permissions as ReadVolumeKeyFile but accepts any content because a
// manually set value may need to be preserved.
func readDisplacedFile(path string) ([]byte, error) {
	const flag = "--displaced"
	content, err := readPrivateFile(flag, path, maxSecretBytes)
	if err != nil {
		return nil, err
	}
	if len(content) > maxSecretBytes {
		return nil, fmt.Errorf("%s %s is larger than a Secret can hold, so it cannot hold the value the Secret holds", flag, path)
	}
	return content, nil
}

// describeVolumeKeyValue says what a Secret holds that is not the recorded
// key. It gives the fingerprint only of a kip-format key: a short value set by
// hand could be recovered from its fingerprint by guessing.
func describeVolumeKeyValue(value []byte) string {
	if CheckVolumeKey(value) != nil {
		return "a value that is not a key kip writes"
	}
	return fmt.Sprintf("a key kip did not record (fingerprint %s)", VolumeKeyFingerprint(value))
}

// checkDisplaced allows replacing live's non-empty value only when the file
// at displaced holds exactly that value, so its only copy is not lost. A
// volume may have been created with it, and kip cannot rule that out.
func checkDisplaced(live LiveVolumeKey, displaced, path string) error {
	name := VolumeKeyNamespace + "/" + VolumeKeySecret
	if displaced == "" {
		return fmt.Errorf("the Secret %s holds %s, not the key in %s. A volume may have been created with this value and still need it, so kip requires a saved copy before replacing it. Nothing was changed. Save it first with 'kip cluster volume-encryption key export --to <file>', then run this command again with --displaced <file>", name, describeVolumeKeyValue(live.Value), path)
	}
	saved, err := readDisplacedFile(displaced)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare(saved, live.Value) != 1 {
		return fmt.Errorf("--displaced %s does not hold what the Secret %s holds (%s). Nothing was changed. Save it with 'kip cluster volume-encryption key export --to <file>'", displaced, name, describeVolumeKeyValue(live.Value))
	}
	return nil
}

// refuseWhileReplacementKeyMissing stops a write of the recorded key while
// enable is replacing the key, the Secret is missing, and an encrypted volume
// exists or the volumes cannot be read. Such a volume may need the replacement
// key, which only the missing Secret held.
func refuseWhileReplacementKeyMissing(client CommandRunner) error {
	name := VolumeKeyNamespace + "/" + VolumeKeySecret
	volumes, err := encryptedLonghornVolumes(client)
	if err != nil {
		return fmt.Errorf("the Secret %s is missing while kip is replacing the volume encryption key, and kip could not read the Longhorn volumes to tell whether one needs the replacement key (%w). Nothing was changed", name, err)
	}
	if len(volumes) == 0 {
		return nil
	}
	names := make([]string, 0, len(volumes))
	for _, v := range volumes {
		names = append(names, v.String())
	}
	return fmt.Errorf("the Secret %s is missing while kip is replacing the volume encryption key, and encrypted volumes exist: %s. kip cannot tell which key they need, and one created during the replacement may need the replacement key, which only that Secret held. Writing the recorded key would make the cluster look healthy while such a volume cannot attach, so nothing was changed. kip leaves the volumes alone. A copy of the replacement key, for example in a k3s etcd snapshot taken while it was live, can restore them: put it back in the Secret and run 'kip cluster volume-encryption enable', which records it", name, strings.Join(names, ", "))
}

// ImportVolumeKey restores the cluster's key Secret from a file validated by
// ReadVolumeKeyFile. The key must match the recorded fingerprint. It writes the
// Secret when it is missing, malformed, lacks its backup exclusion label, holds
// another value or carries a last-applied annotation, which the write removes.
// It replaces another nonempty value only when displaced names a regular file
// of at most 1 MiB containing exactly that value. On systems other than Windows,
// that file must grant no group or other permissions. When there is no other
// nonempty value, displaced is ignored. While enable is replacing the key and
// the Secret is missing, it refuses when an encrypted
// volume exists or the volumes cannot be read. The write is conditional on the
// Secret it read, so a concurrent change makes it fail. It reads the Secret
// back to verify the write. It returns false, an empty description and nil when
// the Secret already matches. A true result means the write succeeded, even if
// verification then fails. The description identifies any other nonempty value
// replaced by a successful write and is empty otherwise.
func ImportVolumeKey(client CommandRunner, path, displaced string) (bool, string, error) {
	key, err := ReadVolumeKeyFile(path)
	if err != nil {
		return false, "", err
	}
	rec, err := recordedVolumeKey(client)
	if err != nil {
		return false, "", err
	}
	if rec == nil {
		return false, "", errors.New("this cluster has no record of a volume encryption key, so kip cannot check the file against it. Nothing was changed")
	}
	if fp := VolumeKeyFingerprint(key); fp != rec.Fingerprint {
		return false, "", fmt.Errorf("%s holds a different key (fingerprint %s) from this cluster's (fingerprint %s). Nothing was changed", path, fp, rec.Fingerprint)
	}
	live, err := readVolumeKeySecret(client)
	if err != nil {
		return false, "", err
	}
	if live.holds(key) {
		return false, "", nil
	}
	replaced := ""
	switch {
	case rec.ReplacingKey && !live.Exists:
		if err := refuseWhileReplacementKeyMissing(client); err != nil {
			return false, "", err
		}
	case len(live.Value) > 0 && subtle.ConstantTimeCompare(live.Value, key) != 1:
		if displaced == "" && rec.ReplacingKey && CheckVolumeKey(live.Value) == nil {
			return false, "", fmt.Errorf("%s. Nothing was changed. To put the recorded key back instead, save what the Secret holds with 'kip cluster volume-encryption key export --to <file>', then run this command again with --displaced <file>", UnrecordedKeyAdvice(live))
		}
		if err := checkDisplaced(live, displaced, path); err != nil {
			return false, "", err
		}
		replaced = describeVolumeKeyValue(live.Value)
	}
	if err := writeVolumeKeySecret(client, key, live); err != nil {
		return false, "", err
	}
	live, err = readVolumeKeySecret(client)
	if err != nil {
		return true, replaced, fmt.Errorf("the Secret %s/%s was written, but reading it back failed. Run the import again", VolumeKeyNamespace, VolumeKeySecret)
	}
	if !live.holds(key) {
		return true, replaced, fmt.Errorf("the Secret %s/%s does not hold the imported key after writing it. Run the import again", VolumeKeyNamespace, VolumeKeySecret)
	}
	return true, replaced, nil
}
