package installer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/getkipper/kipper/controller/pkg/backupscope"
	"github.com/getkipper/kipper/controller/pkg/platform"
)

const unfinishedBackupsQuery = `kubectl get backups.velero.io -A --request-timeout=30s -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}{"\t"}{.status.phase}{"\n"}{end}'`

var resourceVersionPattern = regexp.MustCompile(`^[0-9]+$`)

type enableKeyOptions struct {
	Displaced string
	Confirm   func(note string) error
	Now       time.Time
}

// enablePreconditions checks readiness, Pending claims on kip's Longhorn
// classes, PlatformConfig support for volume encryption, share-manager exclusions
// in Velero schedules, and unfinished backups. Failed checks and read failures
// return errors. Missing Velero resources pass their checks.
func enablePreconditions(client CommandRunner) error {
	if err := refuseEncryptionBlockers(client); err != nil {
		return err
	}
	pending, err := pendingClaimsOn(client, singleCopyClass, platform.LonghornReplicatedClass)
	if err != nil {
		return err
	}
	if len(pending) > 0 {
		return fmt.Errorf("%s %s on a Longhorn StorageClass that kip replaces with an encrypted one. Wait until %s bound, or delete %s, then run this command again", strings.Join(pending, ", "), plural(len(pending), "is Pending", "are Pending"), plural(len(pending), "it is", "they are"), plural(len(pending), "it", "them"))
	}
	if err := refuseOutdatedPlatformConfig(client); err != nil {
		return err
	}
	missing, err := schedulesWithoutShareManagerExclusion(client)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("the Velero %s %s not exclude Longhorn share-manager pods: %s. Run 'kip upgrade', which rewrites the schedules kip installed, and add the label selector requirement longhorn.io/component NotIn (share-manager) to the template of any schedule kip did not create. Then run this command again. Nothing was changed", plural(len(missing), "schedule", "schedules"), plural(len(missing), "does", "do"), strings.Join(missing, ", "))
	}
	return refuseUnfinishedBackups(client)
}

// refuseEncryptionBlockers returns nil when the cluster is ready for encryption.
// Otherwise, it returns all readiness blockers or the error from reading them.
func refuseEncryptionBlockers(client CommandRunner) error {
	blockers, err := VolumeEncryptionBlockers(client)
	if err != nil {
		return err
	}
	if len(blockers) > 0 {
		return fmt.Errorf("this cluster is not ready for volume encryption:\n  - %s", strings.Join(blockers, "\n  - "))
	}
	return nil
}

// refuseOutdatedPlatformConfig uses a server-side dry run to verify that
// PlatformConfig platform retains spec.volumeEncryption set to on. It leaves
// cluster state unchanged and returns an error if the resource is missing,
// the returned value differs from on, or the dry run fails.
func refuseOutdatedPlatformConfig(client CommandRunner) error {
	out, err := client.Run(volumeEncryptionSettingProbeCmd)
	if err != nil {
		if missingPlatformConfig(out) {
			return errNoPlatformConfig
		}
		return fmt.Errorf("checking spec.volumeEncryption with a dry run failed: %s. Nothing was changed", kubectlWriteFailure(out, err))
	}
	value := ""
	for _, line := range strings.Split(out, "\n") {
		if v, found := strings.CutPrefix(strings.TrimSpace(line), settingPrefix); found {
			value = v
		}
	}
	if value != "on" {
		return errors.New("the PlatformConfig definition on this cluster has no spec.volumeEncryption field yet, so the setting would be dropped. Run 'kip upgrade' to update the definition, then run this command again. Nothing was changed")
	}
	return nil
}

// refuseUnfinishedBackups returns an error naming every Velero Backup that may
// still write data, across all namespaces. A missing Velero backup resource
// passes the check. Other read failures return an error.
func refuseUnfinishedBackups(client CommandRunner) error {
	out, err := client.Run(unfinishedBackupsQuery)
	if err != nil {
		if strings.Contains(out, "doesn't have a resource type") {
			return nil
		}
		return failedRead("reading the Velero backups", out, err)
	}
	var unfinished, running, unstarted []string
	for _, f := range encryptionRows(out) {
		if !backupscope.Unfinished(f[1]) {
			continue
		}
		unfinished = append(unfinished, f[0])
		if f[1] == "" || f[1] == "New" {
			unstarted = append(unstarted, f[0])
		} else {
			running = append(running, f[0])
		}
	}
	if len(unfinished) == 0 {
		return nil
	}
	msg := fmt.Sprintf("%s not finished: %s. A backup taken while kip turns on encryption may copy a volume before its class changes.", plural(len(unfinished), "a Velero backup has", "Velero backups have"), strings.Join(unfinished, ", "))
	if len(unstarted) == 0 {
		return fmt.Errorf("%s Wait until %s, then run this command again", msg, plural(len(unfinished), "it completes or fails", "they complete or fail"))
	}
	which := plural(len(unstarted), "it", "them")
	if len(running) > 0 {
		which = strings.Join(unstarted, ", ")
	}
	var deletes []string
	for _, b := range unstarted {
		if name, ok := strings.CutPrefix(b, "velero/"); ok {
			deletes = append(deletes, "'kip backup delete "+name+"'")
		}
	}
	orDelete := ""
	if len(deletes) > 0 {
		orDelete = fmt.Sprintf(", or delete %s with %s", plural(len(deletes), "the backup", "the backups"), strings.Join(deletes, ", "))
	}
	msg += fmt.Sprintf(" Velero has not started %s, which can happen while kip keeps Velero stopped for a backup storage move or a repository key reset. Finish the move or reset by running the same 'kip backup storage set' command or 'kip backup repository-key reset' again%s.", which, orDelete)
	if len(running) > 0 {
		return fmt.Errorf("%s Wait until %s %s, then run this command again", msg, strings.Join(running, ", "), plural(len(running), "completes or fails", "complete or fail"))
	}
	return fmt.Errorf("%s Then run this command again", msg)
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
			return VolumeEncryptionRecord{}, fmt.Errorf("the Secret %s holds no key, but encrypted volumes exist: %s. They need a key this cluster no longer holds, so kip leaves the Secret unchanged. Nothing was changed. Import the key with 'kip cluster volume-encryption key import --from <file>'. Use a saved key file or recover the key from a copy of the server's disk taken while the key was live. Then run this command again", name, volumeNames(volumes))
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
	return confirm(fmt.Sprintf("ConfigMap %s/%s, kip's record of the key, is missing. The Secret %s/%s holds a key with fingerprint %s. %d encrypted Longhorn %s (%d attached). kip cannot tell whether every one of them was created with this key. Recording it makes kip trust it for new volumes and for key import and export, and import then refuses any other key. A volume created with another key will fail to attach, and the Secret no longer holds that key. A copy of the server's disk taken before the Secret changed may still hold it.",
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
	case !holdsRecordedValue(rec, live):
		return VolumeEncryptionRecord{}, fmt.Errorf("the Secret %s does not hold the recorded key (fingerprint %s). %s", name, rec.Fingerprint, RestoreKeyAdvice(rec, live))
	case live.Key == nil || !live.safe():
		return VolumeEncryptionRecord{}, fmt.Errorf("the Secret %s holds the recorded key, but not as kip writes it. Nothing was changed. %s", name, RewriteKeyAdvice(rec))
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
		return VolumeEncryptionRecord{}, fmt.Errorf("the Secret %s holds no key, and encrypted volumes exist: %s. They need the recorded key (fingerprint %s), so kip creates no new one. Nothing was changed. Restore it with 'kip cluster volume-encryption key import --from <file>' if it was saved, or import it from a copy of the server's disk taken while it was live", name, volumeNames(volumes), rec.Fingerprint)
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

const (
	shareManagerPinProbeName = "kipper-share-manager-pin-probe"
	backupSchedulesQuery     = `kubectl get schedules.velero.io -A --request-timeout=30s -o json`
	shareManagerPinProbeCmd  = "kubectl create --dry-run=server --request-timeout=30s -f - 2>&1"
)

// shareManagerPinProbe returns JSON for a pod that matches the encrypted Longhorn
// share-manager policy, selecting a server node when pinned. The caller submits
// it as a server-side dry run, so its placeholder image is never pulled.
func shareManagerPinProbe(pinned bool) []byte {
	spec := map[string]any{
		"containers": []any{map[string]any{
			"name":  "probe",
			"image": "registry.invalid/probe",
			"env":   []any{map[string]any{"name": "ENCRYPTED", "value": "True"}},
		}},
	}
	if pinned {
		spec["nodeSelector"] = map[string]string{"node-role.kubernetes.io/control-plane": "true"}
	}
	b, _ := json.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      shareManagerPinProbeName,
			"namespace": "longhorn-system",
			"labels":    map[string]string{"longhorn.io/component": "share-manager"},
		},
		"spec": spec,
	})
	return b
}

// verifyShareManagerPin applies kip's admission policies and checks the live
// share-manager pin policy and binding against the shipped manifest. Apply can
// preserve added fields, such as a match condition, so a mismatch triggers
// replacement of both resources and another check. probeShareManagerPin then
// checks enforcement.
func verifyShareManagerPin(client CommandRunner) error {
	if err := InstallAdmissionPolicies(client); err != nil {
		return err
	}
	drifted, err := shareManagerPinDrift(client)
	if err != nil {
		return err
	}
	if drifted != "" {
		data, err := admissionPolicies.ReadFile("policies/" + shareManagerPinPolicyName + ".yaml")
		if err != nil {
			return fmt.Errorf("reading the embedded share-manager pin policy: %w", err)
		}
		if out, err := client.RunStdin("kubectl replace --save-config --request-timeout=30s -f - 2>&1", bytes.NewReader(data)); err != nil {
			return fmt.Errorf("replacing ValidatingAdmissionPolicy %s with the one kip ships failed: %s", shareManagerPinPolicyName, kubectlWriteFailure(out, err))
		}
		if drifted, err = shareManagerPinDrift(client); err != nil {
			return err
		}
		if drifted != "" {
			return fmt.Errorf("the live %s %s differs from the one kip ships, so it may allow encrypted share managers to run outside the server nodes. Check whether something is changing it before running this command again", drifted, shareManagerPinPolicyName)
		}
	}
	return probeShareManagerPin(client)
}

// shareManagerPinEnforced checks that the policy and its Deny binding exist,
// match the shipped manifest, and pass enforcement probes. It reads cluster
// state and runs server-side dry runs without changing the policy or binding.
func shareManagerPinEnforced(client CommandRunner) error {
	if err := shareManagerPinBound(client); err != nil {
		return err
	}
	drifted, err := shareManagerPinDrift(client)
	if err != nil {
		return err
	}
	if drifted != "" {
		return fmt.Errorf("%s %s differs from the one kip ships, so it may allow encrypted share managers to run outside the server nodes. Run 'kip cluster volume-encryption enable' to restore it, then run this command again", drifted, shareManagerPinPolicyName)
	}
	return probeShareManagerPin(client)
}

// pinProbeWait bounds how long an admitted unpinned probe is retried, since the
// API server enforces a new or replaced policy shortly after it is written.
var pinProbeWait = joinTimeouts{ready: 15 * time.Second, interval: time.Second}

// probeShareManagerPin runs two server-side dry runs: the pin must deny an
// encrypted share manager without a server node selector and admit one with
// it. Requiring admission of the pinned pod also catches policies that deny
// every pod. An admitted unpinned probe is retried for up to pinProbeWait.ready.
func probeShareManagerPin(client CommandRunner) error {
	var out string
	var err error
	_ = pollUntil(pinProbeWait.ready, pinProbeWait.interval, func() (bool, error) {
		out, err = client.RunStdin(shareManagerPinProbeCmd, bytes.NewReader(shareManagerPinProbe(false)))
		return err != nil, nil
	})
	switch {
	case err == nil:
		return fmt.Errorf("the API server admitted an encrypted share-manager pod that selects no server node, so ValidatingAdmissionPolicy %s is not enforcing the server node requirement. The policy matches the one kip ships. Check that the API server serves ValidatingAdmissionPolicy and that the policy and its binding remain unchanged, then run this command again", shareManagerPinPolicyName)
	case !policyDenial(shareManagerPinPolicyName).MatchString(out):
		return fmt.Errorf("checking ValidatingAdmissionPolicy %s with a dry run failed for another reason: %s", shareManagerPinPolicyName, kubectlWriteFailure(out, err))
	}
	if out, err := client.RunStdin(shareManagerPinProbeCmd, bytes.NewReader(shareManagerPinProbe(true))); err != nil {
		return fmt.Errorf("the API server refused a share-manager pod that selects a server node, so encrypted shared volumes could not start: %s", kubectlWriteFailure(out, err))
	}
	return nil
}

// checkBackupsForEncryption requires every Velero Schedule across all namespaces
// to exclude share-manager pods through the NotIn requirement recognized by
// backupscope.ExcludesShareManagers, in every branch of a nonempty
// orLabelSelectors or otherwise in labelSelector. It also requires all Backups
// to be finished while encryption is being enabled. Once the record is on,
// running backups are allowed. It repeats these checks on every call, then
// persists backupsChecked and sets rec.BackupsChecked if it was false. Missing
// Velero resources pass the checks.
func checkBackupsForEncryption(client CommandRunner, rec *VolumeEncryptionRecord) error {
	missing, err := schedulesWithoutShareManagerExclusion(client)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		schedules := fmt.Sprintf("the Velero %s %s not exclude Longhorn share-manager pods: %s", plural(len(missing), "schedule", "schedules"), plural(len(missing), "does", "do"), strings.Join(missing, ", "))
		if rec.BackupsChecked {
			return fmt.Errorf("%s. Run 'kip upgrade', which rewrites the schedules kip installed, and add the label selector requirement longhorn.io/component NotIn (share-manager) to the template of any schedule kip did not create. Then run this command again", schedules)
		}
		blocked := "Encryption is in progress. 'kip upgrade' stops at the Longhorn StorageClasses until enable has checked the backups, so the upgrade cannot update the schedules yet"
		if rec.State == "on" {
			blocked = "Encryption is on, but until enable has checked the backups, 'kip upgrade' stops at a Longhorn StorageClass that needs repair and may not reach the schedules"
		}
		return fmt.Errorf("%s. %s. Add the label selector requirement longhorn.io/component NotIn (share-manager) to each listed schedule's template, then run this command again", schedules, blocked)
	}
	if rec.State != "on" {
		if err := refuseUnfinishedBackups(client); err != nil {
			return err
		}
	}
	if !rec.BackupsChecked {
		if err := patchVolumeEncryptionRecord(client, map[string]string{"backupsChecked": "true"}); err != nil {
			return fmt.Errorf("recording the backup check failed: %w", err)
		}
		rec.BackupsChecked = true
	}
	return nil
}

// schedulesWithoutShareManagerExclusion returns namespace/name entries across
// all namespaces for Velero schedules missing the share-manager exclusion
// recognized by scheduleExcludesShareManagers. A missing Schedule resource
// returns nil without an error. Read and JSON decoding failures return errors.
func schedulesWithoutShareManagerExclusion(client CommandRunner) ([]string, error) {
	out, err := client.Run(backupSchedulesQuery)
	if err != nil {
		if strings.Contains(out, "doesn't have a resource type") {
			return nil, nil
		}
		return nil, failedRead("reading the Velero schedules", out, err)
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Namespace string `json:"namespace"`
				Name      string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Template map[string]any `json:"template"`
			} `json:"spec"`
		} `json:"items"`
	}
	if json.Unmarshal([]byte(kubectlPayload(out)), &list) != nil {
		return nil, errors.New("reading the Velero schedules: kubectl did not return a list")
	}
	var missing []string
	for _, item := range list.Items {
		if !scheduleExcludesShareManagers(item.Spec.Template) {
			missing = append(missing, item.Metadata.Namespace+"/"+item.Metadata.Name)
		}
	}
	return missing, nil
}

// scheduleExcludesShareManagers reports whether a Schedule template's selector
// contains the NotIn exclusion recognized by backupscope.ExcludesShareManagers.
// Every branch of a nonempty orLabelSelectors must contain it. Otherwise,
// labelSelector must contain it.
func scheduleExcludesShareManagers(template map[string]any) bool {
	if branches, ok := template["orLabelSelectors"].([]any); ok && len(branches) > 0 {
		for _, b := range branches {
			selector, _ := b.(map[string]any)
			if !backupscope.ExcludesShareManagers(selector) {
				return false
			}
		}
		return true
	}
	selector, _ := template["labelSelector"].(map[string]any)
	return backupscope.ExcludesShareManagers(selector)
}

// shareManagerPinDrift reads the live share-manager pin policy and binding and
// returns ShareManagerPinDrift's result for them. Read or decoding failures,
// including a missing policy or binding, return an error.
func shareManagerPinDrift(client CommandRunner) (string, error) {
	live := map[string]map[string]any{}
	for _, kind := range pinKinds {
		out, err := client.Run("kubectl get " + strings.ToLower(kind) + " " + shareManagerPinPolicyName + " --request-timeout=30s -o json")
		if err != nil {
			return "", failedRead("reading "+kind+" "+shareManagerPinPolicyName, out, err)
		}
		var obj struct {
			Spec map[string]any `json:"spec"`
		}
		if json.Unmarshal([]byte(kubectlPayload(out)), &obj) != nil {
			return "", fmt.Errorf("reading %s %s: kip could not compare it with the policy it ships", kind, shareManagerPinPolicyName)
		}
		live[kind] = obj.Spec
	}
	return ShareManagerPinDrift(live["ValidatingAdmissionPolicy"], live["ValidatingAdmissionPolicyBinding"])
}

var pinKinds = []string{"ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"}

// ShareManagerPinDrift compares the live specs of the share-manager pin policy
// and binding with the shipped manifest after filling in the manifest's omitted
// matchPolicy and resource scope with the API server defaults, Equivalent and *.
// It returns the kind of the first one that differs, policy before binding, or
// "" when both match. Every other
// difference, including a nil spec, excluded resources or a narrower selector,
// counts as drift. It returns an error only when the shipped manifest cannot
// be read or decoded.
func ShareManagerPinDrift(policy, binding map[string]any) (string, error) {
	data, err := admissionPolicies.ReadFile("policies/" + shareManagerPinPolicyName + ".yaml")
	if err != nil {
		return "", fmt.Errorf("reading the embedded share-manager pin policy: %w", err)
	}
	expected := map[string]map[string]any{}
	for _, doc := range strings.Split(string(data), "\n---\n") {
		var obj map[string]any
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			return "", fmt.Errorf("reading the embedded share-manager pin policy: %w", err)
		}
		kind, _ := obj["kind"].(string)
		spec, _ := obj["spec"].(map[string]any)
		if kind == "ValidatingAdmissionPolicy" && spec != nil {
			addServerDefaults(spec)
		}
		expected[kind] = spec
	}
	for i, live := range []map[string]any{policy, binding} {
		kind := pinKinds[i]
		if expected[kind] == nil || live == nil || !reflect.DeepEqual(asJSONValue(live), expected[kind]) {
			return kind, nil
		}
	}
	return "", nil
}

// asJSONValue returns v as encoding/json decodes it, so numbers from any
// decoder compare equal to the manifest's float64 values. It returns nil if
// v cannot be encoded or decoded.
func asJSONValue(v map[string]any) map[string]any {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var out map[string]any
	if json.Unmarshal(b, &out) != nil {
		return nil
	}
	return out
}

// addServerDefaults fills in omitted matchConstraints.matchPolicy and resource
// rule scope values in the shipped policy spec with the API server defaults,
// Equivalent and *, so defaulting alone does not count as drift.
func addServerDefaults(spec map[string]any) {
	constraints, ok := spec["matchConstraints"].(map[string]any)
	if !ok {
		return
	}
	if _, set := constraints["matchPolicy"]; !set {
		constraints["matchPolicy"] = "Equivalent"
	}
	rules, _ := constraints["resourceRules"].([]any)
	for _, r := range rules {
		if rule, ok := r.(map[string]any); ok {
			if _, set := rule["scope"]; !set {
				rule["scope"] = "*"
			}
		}
	}
}
