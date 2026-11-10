package installer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/getkipper/kipper/controller/pkg/backupscope"
	"github.com/getkipper/kipper/controller/pkg/platform"
)

const unfinishedBackupsQuery = `kubectl -n velero get backups.velero.io --request-timeout=30s -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.status.phase}{"\n"}{end}'`

var resourceVersionPattern = regexp.MustCompile(`^[0-9]+$`)

type enableKeyOptions struct {
	Displaced string
	Confirm   func(note string) error
	Now       time.Time
}

// enablePreconditions returns an error for readiness blockers, Pending claims
// on kip's Longhorn classes, unfinished Velero backups, or read failures.
// A cluster without the Velero backup resource has no backups to wait for.
func enablePreconditions(client CommandRunner) error {
	blockers, err := VolumeEncryptionBlockers(client)
	if err != nil {
		return err
	}
	if len(blockers) > 0 {
		return fmt.Errorf("this cluster is not ready for volume encryption:\n  - %s", strings.Join(blockers, "\n  - "))
	}
	pending, err := pendingClaimsOn(client, singleCopyClass, platform.LonghornReplicatedClass)
	if err != nil {
		return err
	}
	if len(pending) > 0 {
		return fmt.Errorf("%s %s on a Longhorn StorageClass that kip replaces with an encrypted one. Wait until %s bound, or delete %s, then run this command again", strings.Join(pending, ", "), plural(len(pending), "is Pending", "are Pending"), plural(len(pending), "it is", "they are"), plural(len(pending), "it", "them"))
	}
	out, err := client.Run(unfinishedBackupsQuery)
	if err != nil {
		if strings.Contains(out, "doesn't have a resource type") {
			return nil
		}
		return failedRead("reading the Velero backups", out, err)
	}
	var unfinished []string
	for _, f := range encryptionRows(out) {
		if backupscope.Unfinished(f[1]) {
			unfinished = append(unfinished, f[0])
		}
	}
	if len(unfinished) > 0 {
		return fmt.Errorf("%s not finished: %s. A backup taken while kip turns on encryption may copy a volume before its class changes. Wait until %s, then run this command again", plural(len(unfinished), "a Velero backup has", "Velero backups have"), strings.Join(unfinished, ", "), plural(len(unfinished), "it completes or fails", "they complete or fail"))
	}
	return nil
}

// generateVolumeKeyCmd builds a command to create the key Secret from 64 random
// bytes on the server, keeping key generation off the client. The length check
// rejects a short encoded key. A nonempty resource version selects replacement
// at that version, so concurrent changes cause a failure. The final kubectl
// command's output is discarded to keep the manifest out of diagnostics.
// A nonempty resource version must contain only digits because it enters the shell.
func generateVolumeKeyCmd(resourceVersion string) (string, error) {
	if resourceVersion != "" && !resourceVersionPattern.MatchString(resourceVersion) {
		return "", errors.New("the resource version is not a number")
	}
	fields := make([]string, 0, len(volumeKeySettings))
	for field := range volumeKeySettings {
		fields = append(fields, field)
	}
	slices.Sort(fields)
	var create strings.Builder
	create.WriteString("kubectl -n " + VolumeKeyNamespace + " create secret generic " + VolumeKeySecret + " --from-file=" + volumeKeyField + "=/dev/stdin")
	for _, field := range fields {
		create.WriteString(" --from-literal=" + field + "=" + volumeKeySettings[field])
	}
	create.WriteString(" --dry-run=client -o yaml | kubectl label --local -f - velero.io/exclude-from-backup=true -o yaml")
	write := " | kubectl create -f -"
	if resourceVersion != "" {
		write = ` | awk -v rv=` + resourceVersion + ` '{print} /^metadata:$/ && !done {print "  resourceVersion: \"" rv "\""; done=1}' | kubectl replace -f -`
	}
	return `k=$(head -c 64 /dev/urandom | base64 | tr -d '\n') && [ ${#k} -eq 88 ] && printf '%s' "$k" | ` + create.String() + write + " >/dev/null 2>&1", nil
}

// generateVolumeKey writes a new key to the Secret described by live, creating
// it when it is missing and replacing it at the version kip read otherwise. It
// then reads the Secret back and returns its fingerprint.
func generateVolumeKey(client CommandRunner, live LiveVolumeKey) (string, error) {
	name := VolumeKeyNamespace + "/" + VolumeKeySecret
	rv := ""
	if live.Exists {
		rv = live.ResourceVersion
	}
	command, err := generateVolumeKeyCmd(rv)
	if err != nil || (live.Exists && rv == "") {
		return "", fmt.Errorf("kip read Secret %s without a resource version it can use, so it cannot replace it safely. Nothing was written", name)
	}
	if _, err := client.Run(command); err != nil {
		return "", fmt.Errorf("creating a new key in Secret %s failed, possibly because the Secret changed after kip read it, in which case nothing was overwritten. Run the command again to reread the Secret. If this repeats, the Secret may be one kip cannot replace, such as one of another type", name)
	}
	return readBackVolumeKey(client)
}

// readBackVolumeKey reads the key Secret after a write and returns the
// fingerprint of the key it holds, or an error unless it holds a key with kip's
// settings, its backup exclusion label and no last-applied copy.
func readBackVolumeKey(client CommandRunner) (string, error) {
	live, err := readVolumeKeySecret(client)
	if err != nil {
		return "", err
	}
	if live.Key == nil || !live.safe() {
		return "", fmt.Errorf("after the write, the Secret %s/%s does not hold a key with kip's required format, settings, and backup protections. Nothing was recorded. Run the command again", VolumeKeyNamespace, VolumeKeySecret)
	}
	return VolumeKeyFingerprint(live.Key), nil
}

// createVolumeEncryptionRecord creates the record ConfigMap and fails when it
// already exists, so a record written by another run is never overwritten. The
// ConfigMap is excluded from backups, since a restored cluster keeps its own key.
func createVolumeEncryptionRecord(client CommandRunner, rec VolumeEncryptionRecord) error {
	manifest, err := json.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      VolumeEncryptionConfigMap,
			"namespace": NodeRecordsNamespace,
			"labels":    map[string]string{"velero.io/exclude-from-backup": "true"},
		},
		"data": rec.data(),
	})
	if err != nil {
		return err
	}
	if _, err := client.RunStdin("kubectl create -f - >/dev/null", bytes.NewReader(manifest)); err != nil {
		return fmt.Errorf("creating ConfigMap %s/%s failed: %w", NodeRecordsNamespace, VolumeEncryptionConfigMap, err)
	}
	return nil
}

// patchVolumeEncryptionRecord merges fields into the record ConfigMap's data.
// Values must not contain a single quote, since the patch travels on the
// command line.
func patchVolumeEncryptionRecord(client CommandRunner, fields map[string]string) error {
	for _, v := range fields {
		if strings.Contains(v, "'") {
			return errors.New("a record value contains a single quote")
		}
	}
	patch, err := json.Marshal(map[string]any{"data": fields})
	if err != nil {
		return err
	}
	_, err = client.Run("kubectl -n " + NodeRecordsNamespace + " patch configmap " + VolumeEncryptionConfigMap + " --type merge -p '" + string(patch) + "' >/dev/null")
	return err
}

func (r VolumeEncryptionRecord) data() map[string]string {
	return map[string]string{
		"state":          r.State,
		"startedAt":      r.StartedAt,
		"fingerprint":    r.Fingerprint,
		"exported":       fmt.Sprint(r.Exported),
		"replacingKey":   fmt.Sprint(r.ReplacingKey),
		"backupsChecked": fmt.Sprint(r.BackupsChecked),
	}
}

// establishVolumeKey creates or adopts a key when rec is nil and records it
// with state enabling and opts.Now as startedAt. With a record, it checks that
// the Secret holds the recorded key, replacing a lost one or finishing a
// replacement as checkRecordedVolumeKey describes. It returns the record for
// enabling encryption. Without a record, a nonempty value that is not adopted
// is replaced only when no encrypted volume was found and opts.Displaced names
// a file holding a saved copy of that value. Adoption without a record while
// encrypted volumes exist requires opts.Confirm to succeed. A nil callback
// indicates that no terminal is available and prevents adoption in that case.
func establishVolumeKey(client CommandRunner, rec *VolumeEncryptionRecord, opts enableKeyOptions) (VolumeEncryptionRecord, error) {
	if rec != nil {
		return checkRecordedVolumeKey(client, *rec, opts)
	}
	name := VolumeKeyNamespace + "/" + VolumeKeySecret
	live, err := readVolumeKeySecret(client)
	if err != nil {
		return VolumeEncryptionRecord{}, err
	}
	volumes, err := encryptedLonghornVolumes(client)
	if err != nil {
		return VolumeEncryptionRecord{}, fmt.Errorf("kip could not read the Longhorn volumes to tell whether one is encrypted (%w). Nothing was changed", err)
	}
	var fingerprint string
	switch {
	case !live.Exists || len(live.Value) == 0:
		if len(volumes) > 0 {
			return VolumeEncryptionRecord{}, fmt.Errorf("the Secret %s holds no key, but encrypted volumes exist: %s. They need a key this cluster no longer holds, so kip leaves the Secret unchanged. Nothing was changed. Put the key back in the Secret, for example from a k3s etcd snapshot, and run this command again", name, volumeNames(volumes))
		}
		fingerprint, err = generateVolumeKey(client, live)
	case CheckVolumeKey(live.Value) == nil:
		if len(volumes) > 0 {
			if err := confirmAdoption(live, volumes, opts.Confirm); err != nil {
				return VolumeEncryptionRecord{}, err
			}
		}
		fingerprint, err = adoptVolumeKey(client, live)
	case len(volumes) > 0:
		return VolumeEncryptionRecord{}, fmt.Errorf("the Secret %s holds a value that is not a key kip writes, and encrypted volumes exist: %s. They may need that value, so kip leaves it in place. Nothing was changed. kip records only keys in the form it writes, and it replaces another value only while no encrypted volume exists. Save a copy with 'kip cluster volume-encryption key export --to <file>'", name, volumeNames(volumes))
	case opts.Displaced == "":
		return VolumeEncryptionRecord{}, fmt.Errorf("the Secret %s holds a value that is not a key kip writes. A volume may have been created with it since kip listed the volumes, so kip replaces it with a new key only once a copy is saved. Nothing was changed. Save it with 'kip cluster volume-encryption key export --to <file>', then run this command again with --displaced <file>", name)
	default:
		if err := checkDisplaced(live, opts.Displaced, ""); err != nil {
			return VolumeEncryptionRecord{}, err
		}
		fingerprint, err = generateVolumeKey(client, live)
	}
	if err != nil {
		return VolumeEncryptionRecord{}, err
	}
	created := VolumeEncryptionRecord{State: "enabling", StartedAt: opts.Now.UTC().Format(time.RFC3339), Fingerprint: fingerprint}
	if err := createVolumeEncryptionRecord(client, created); err != nil {
		return VolumeEncryptionRecord{}, fmt.Errorf("%w. The Secret %s holds the key (fingerprint %s), which kip has not recorded yet. Run the command again, which records it", err, name, fingerprint)
	}
	return created, nil
}

// adoptVolumeKey preserves the key while restoring kip's settings and backup
// exclusion label and removing annotations if the Secret needs repair. It reads
// the Secret back and returns the fingerprint only if it still holds that key.
// A Secret that needs no repair must still have the resource version kip read,
// so changes made during confirmation prevent adoption.
func adoptVolumeKey(client CommandRunner, live LiveVolumeKey) (string, error) {
	if live.holds(live.Value) {
		again, err := readVolumeKeySecret(client)
		if err != nil {
			return "", err
		}
		if !again.Exists || again.ResourceVersion != live.ResourceVersion {
			return "", fmt.Errorf("the Secret %s/%s changed after kip read it. Nothing was recorded. Run the command again to reread it", VolumeKeyNamespace, VolumeKeySecret)
		}
		return VolumeKeyFingerprint(live.Value), nil
	}
	if err := writeVolumeKeySecret(client, live.Value, live); err != nil {
		return "", err
	}
	fingerprint, err := readBackVolumeKey(client)
	if err != nil {
		return "", err
	}
	if fingerprint != VolumeKeyFingerprint(live.Value) {
		return "", fmt.Errorf("the Secret %s/%s changed while kip rewrote it. Nothing was recorded. Run the command again", VolumeKeyNamespace, VolumeKeySecret)
	}
	return fingerprint, nil
}

// confirmAdoption asks before recording a key the Secret holds while encrypted
// volumes exist, since kip cannot tell which key they were created with.
func confirmAdoption(live LiveVolumeKey, volumes []EncryptedVolume, confirm func(string) error) error {
	if confirm == nil {
		return errors.New("recording the key the Secret holds needs confirmation in a terminal. Nothing was changed")
	}
	attached := 0
	for _, v := range volumes {
		if v.Attached {
			attached++
		}
	}
	return confirm(fmt.Sprintf("ConfigMap %s/%s, kip's record of the key, is missing. The Secret %s/%s holds a key with fingerprint %s, and %d encrypted Longhorn %s (%d attached). kip cannot tell whether every one of them was created with this key. Recording it makes kip trust it for new volumes and for key import and export, and import then refuses any other key. A volume created with another key will fail to attach, and the Secret no longer holds that key. A k3s etcd snapshot taken before the Secret changed may still hold it.",
		NodeRecordsNamespace, VolumeEncryptionConfigMap, VolumeKeyNamespace, VolumeKeySecret, VolumeKeyFingerprint(live.Value), len(volumes), plural(len(volumes), "volume exists", "volumes exist"), attached))
}

// checkRecordedVolumeKey returns rec when the Secret holds the recorded key
// with kip's settings and backup protections. It returns an updated record
// after replacing a lost key through replaceLostVolumeKey or finishing an
// ongoing replacement through resumeKeyReplacement. It rejects malformed
// records and returns recovery instructions with errors when available.
func checkRecordedVolumeKey(client CommandRunner, rec VolumeEncryptionRecord, opts enableKeyOptions) (VolumeEncryptionRecord, error) {
	name := VolumeKeyNamespace + "/" + VolumeKeySecret
	if !rec.WellFormed() {
		return VolumeEncryptionRecord{}, fmt.Errorf("ConfigMap %s/%s is not in the form kip writes, so kip leaves volume encryption as it is", NodeRecordsNamespace, VolumeEncryptionConfigMap)
	}
	live, err := readVolumeKeySecret(client)
	if err != nil {
		return VolumeEncryptionRecord{}, err
	}
	switch {
	case rec.ReplacingKey:
		return resumeKeyReplacement(client, rec, live, opts)
	case !live.Exists || len(live.Value) == 0:
		return replaceLostVolumeKey(client, rec, live)
	case live.Key == nil || !live.safe() || VolumeKeyFingerprint(live.Key) != rec.Fingerprint:
		return VolumeEncryptionRecord{}, fmt.Errorf("the Secret %s does not hold the recorded key (fingerprint %s) as kip writes it. %s", name, rec.Fingerprint, RestoreKeyAdvice(rec, live))
	}
	return rec, nil
}

// replaceLostVolumeKey replaces a recorded key when the Secret holds no key,
// the record shows no export, and the volume list shows no encrypted volumes.
// These checks protect volumes that may still need the lost key. It writes
// the replacingKey flag, then the new key, then its fingerprint with the flag
// cleared. Once the flag is written, a later failure leaves it set so
// resumeKeyReplacement can finish the replacement.
func replaceLostVolumeKey(client CommandRunner, rec VolumeEncryptionRecord, live LiveVolumeKey) (VolumeEncryptionRecord, error) {
	name := VolumeKeyNamespace + "/" + VolumeKeySecret
	if rec.Exported {
		return VolumeEncryptionRecord{}, fmt.Errorf("the Secret %s holds no key. Nothing was changed. %s", name, MissingKeyAdvice(rec))
	}
	volumes, err := encryptedLonghornVolumes(client)
	if err != nil {
		return VolumeEncryptionRecord{}, fmt.Errorf("the Secret %s holds no key, and kip could not read the Longhorn volumes to tell whether one needs it (%w). Nothing was changed. Run the command again once the volumes can be read", name, err)
	}
	if len(volumes) > 0 {
		return VolumeEncryptionRecord{}, fmt.Errorf("the Secret %s holds no key, and encrypted volumes exist: %s. They need the recorded key (fingerprint %s), so kip creates no new one. Nothing was changed. Restore it with 'kip cluster volume-encryption key import --from <file>' if it was saved, or put it back from a k3s etcd snapshot taken while it was live", name, volumeNames(volumes), rec.Fingerprint)
	}
	if err := patchVolumeEncryptionRecord(client, map[string]string{"replacingKey": "true"}); err != nil {
		return VolumeEncryptionRecord{}, fmt.Errorf("recording that kip is replacing the volume encryption key failed: %w. Nothing else was changed", err)
	}
	rec.ReplacingKey = true
	fingerprint, err := generateVolumeKey(client, live)
	if err != nil {
		return VolumeEncryptionRecord{}, err
	}
	return finishKeyReplacement(client, rec, fingerprint)
}

// resumeKeyReplacement finishes a replacement recorded by replaceLostVolumeKey
// using the Secret's current value. It adopts a valid key and repairs the
// Secret's settings and backup protections if needed because volumes created
// during replacement may need that key. A missing or empty value gets a new
// key only when the record shows no export and the volume list shows no
// encrypted volumes. Any other value is replaced only when opts.Displaced
// names a file holding an exact copy and no encrypted volume exists.
func resumeKeyReplacement(client CommandRunner, rec VolumeEncryptionRecord, live LiveVolumeKey, opts enableKeyOptions) (VolumeEncryptionRecord, error) {
	name := VolumeKeyNamespace + "/" + VolumeKeySecret
	var fingerprint string
	var err error
	switch {
	case CheckVolumeKey(live.Value) == nil:
		fingerprint, err = adoptVolumeKey(client, live)
	case !live.Exists || len(live.Value) == 0:
		if err := refuseWhileReplacementKeyMissing(client); err != nil {
			return VolumeEncryptionRecord{}, err
		}
		if rec.Exported {
			return VolumeEncryptionRecord{}, fmt.Errorf("the Secret %s holds no key while kip is replacing it, and the recorded key was exported. Nothing was changed. %s", name, MissingKeyAdvice(rec))
		}
		fingerprint, err = generateVolumeKey(client, live)
	case opts.Displaced == "":
		return VolumeEncryptionRecord{}, fmt.Errorf("%s. Nothing was changed", UnrecordedKeyAdvice(live))
	default:
		volumes, listErr := encryptedLonghornVolumes(client)
		if listErr != nil {
			return VolumeEncryptionRecord{}, fmt.Errorf("kip could not read the Longhorn volumes to tell whether one is encrypted (%w). Nothing was changed", listErr)
		}
		if len(volumes) > 0 {
			return VolumeEncryptionRecord{}, fmt.Errorf("the Secret %s holds a value that is not a key kip writes, and encrypted volumes exist: %s. A volume created during the replacement may need that value, so kip leaves it in place. Nothing was changed. kip replaces such a value only when no encrypted volume exists", name, volumeNames(volumes))
		}
		if err := checkDisplaced(live, opts.Displaced, ""); err != nil {
			return VolumeEncryptionRecord{}, err
		}
		fingerprint, err = generateVolumeKey(client, live)
	}
	if err != nil {
		return VolumeEncryptionRecord{}, err
	}
	return finishKeyReplacement(client, rec, fingerprint)
}

// finishKeyReplacement records fingerprint and clears replacingKey in one
// patch. A new fingerprint also clears exported, which described the old key.
func finishKeyReplacement(client CommandRunner, rec VolumeEncryptionRecord, fingerprint string) (VolumeEncryptionRecord, error) {
	fields := map[string]string{"fingerprint": fingerprint, "replacingKey": "false"}
	if fingerprint != rec.Fingerprint {
		fields["exported"] = "false"
		rec.Exported = false
	}
	if err := patchVolumeEncryptionRecord(client, fields); err != nil {
		return VolumeEncryptionRecord{}, fmt.Errorf("the Secret %s/%s holds the key with fingerprint %s, but recording it failed: %w. Run the command again to record it", VolumeKeyNamespace, VolumeKeySecret, fingerprint, err)
	}
	rec.Fingerprint = fingerprint
	rec.ReplacingKey = false
	return rec, nil
}

func volumeNames(volumes []EncryptedVolume) string {
	names := make([]string, 0, len(volumes))
	for _, v := range volumes {
		names = append(names, v.String())
	}
	return strings.Join(names, ", ")
}
