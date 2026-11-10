package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/getkipper/kipper/controller/pkg/platform"
	"github.com/getkipper/kipper/kip/internal/installer"
	"github.com/getkipper/kipper/kip/internal/service"
)

// longhornEncryption summarizes spec.encrypted across Longhorn volumes.
// Plaintext volume names are sorted and use the claim when it still exists.
type longhornEncryption struct {
	total, encrypted int
	plaintext        []string
}

func readLonghornEncryption(ctx context.Context, dyn dynamic.Interface) (longhornEncryption, error) {
	list, err := dyn.Resource(service.LonghornVolumeGVR).Namespace("longhorn-system").List(ctx, metav1.ListOptions{})
	if err != nil {
		return longhornEncryption{}, err
	}
	var e longhornEncryption
	for _, v := range list.Items {
		e.total++
		if on, _, _ := unstructured.NestedBool(v.Object, "spec", "encrypted"); on {
			e.encrypted++
			continue
		}
		ns, _, _ := unstructured.NestedString(v.Object, "status", "kubernetesStatus", "namespace")
		claim, _, _ := unstructured.NestedString(v.Object, "status", "kubernetesStatus", "pvcName")
		// A retained claim name can refer to a deleted claim, so check lastPVCRefAt.
		gone, _, _ := unstructured.NestedString(v.Object, "status", "kubernetesStatus", "lastPVCRefAt")
		e.plaintext = append(e.plaintext, installer.EncryptedVolume{Name: v.GetName(), Namespace: ns, Claim: claim, ClaimDeleted: gone != ""}.String())
	}
	sort.Strings(e.plaintext)
	return e, nil
}

// readVolumeEncryptionSetting reads PlatformConfig.spec.volumeEncryption. A
// missing PlatformConfig, an unset or non-string field, or a kind the API server
// does not serve returns an empty string. Other read failures return an error.
func readVolumeEncryptionSetting(ctx context.Context, dyn dynamic.Interface) (string, error) {
	pc, err := dyn.Resource(platformConfigGVR).Get(ctx, "platform", metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		return "", nil
	case err != nil:
		return "", err
	}
	value, _, _ := unstructured.NestedString(pc.Object, "spec", "volumeEncryption")
	return value, nil
}

// encryptedClasses returns the names of Kipper's Longhorn storage classes
// treated as encrypted by installer.EncryptsVolumes. Missing classes are skipped.
func encryptedClasses(ctx context.Context, client kubernetes.Interface) ([]string, error) {
	var names []string
	for _, name := range []string{platform.LonghornSingleClass, platform.LonghornReplicatedClass} {
		class, err := client.StorageV1().StorageClasses().Get(ctx, name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			continue
		case err != nil:
			return nil, err
		case installer.EncryptsVolumes(class.Parameters["encrypted"]):
			names = append(names, name)
		}
	}
	return names, nil
}

// reportVolumeEncryption prints whether new Longhorn volumes are encrypted,
// how many volumes are, which ones are plaintext, and whether the key is
// exported and matches the cluster's record. The key itself is never printed.
// On a local-path cluster it only says that encryption covers Longhorn.
func reportVolumeEncryption(ctx context.Context, out io.Writer, client kubernetes.Interface, dyn dynamic.Interface, local bool) {
	say(out, "  Volume encryption:\n")
	defer say(out, "\n")
	if local {
		say(out, "    ·  Covers Longhorn storage only, so this cluster's local-path volumes are not encrypted\n")
		return
	}
	record := installer.NodeRecordsNamespace + "/" + installer.VolumeEncryptionConfigMap

	cm, err := client.CoreV1().ConfigMaps(installer.NodeRecordsNamespace).Get(ctx, installer.VolumeEncryptionConfigMap, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		say(out, "    ⚠  Could not read ConfigMap %s: %v\n", record, err)
		return
	}
	volumes, volErr := readLonghornEncryption(ctx, dyn)
	setting, settingErr := readVolumeEncryptionSetting(ctx, dyn)
	if err != nil {
		reportNoVolumeEncryptionRecord(ctx, out, client, record, volumes, volErr, setting, settingErr)
		return
	}
	rec := installer.ParseVolumeEncryptionRecord(cm.Data)
	if !rec.WellFormed() {
		say(out, "    ⚠  ConfigMap %s is not in the form kip writes, so kip cannot check the volume encryption key\n", record)
		return
	}

	counts := ""
	if volErr == nil {
		counts = fmt.Sprintf(", %d of %d Longhorn volumes encrypted", volumes.encrypted, volumes.total)
	}
	// Buffer diagnostics so their results determine the summary indicator printed first.
	var key bytes.Buffer
	keyBroken := reportVolumeKey(ctx, &key, client, rec, volumes.encrypted > 0, volErr != nil)
	var classes bytes.Buffer
	classesBroken := rec.State == "on" && reportOnRecordClasses(ctx, &classes, client, rec)
	if rec.State == "on" {
		switch {
		case settingErr != nil:
			say(&classes, "    ⚠  Could not read spec.volumeEncryption: %v\n", settingErr)
			classesBroken = true
		case setting != "on":
			say(&classes, "    ⚠  The cluster setting spec.volumeEncryption does not say on yet. Run 'kip cluster volume-encryption enable' to finish\n")
			classesBroken = true
		}
	}
	switch {
	case rec.State == "enabling":
		say(out, "    ⚠  Being turned on%s. Enabling encryption has not finished. Run 'kip cluster volume-encryption enable' to finish\n", counts)
	case rec.ReplacingKey || keyBroken || classesBroken:
		say(out, "    ⚠  On for new volumes%s\n", counts)
	default:
		say(out, "    ✔  On for new volumes%s\n", counts)
	}
	switch {
	case volErr != nil:
		say(out, "    ⚠  Could not read the Longhorn volumes, so the plaintext ones are not listed: %v\n", volErr)
	case len(volumes.plaintext) > 0:
		say(out, "    ·  Plaintext volumes:\n")
		for _, name := range volumes.plaintext {
			say(out, "         %s\n", name)
		}
	}
	say(out, "%s", classes.String())
	say(out, "%s", key.String())
}

const longhornProvisioner = "driver.longhorn.io"

// reportOnRecordClasses checks that both Kipper storage classes use Longhorn
// with the expected encryption parameters and that the record marks backup
// schedules as checked. It reports each problem, including read failures, and
// returns true if any occur. Call it when the record's state is "on".
func reportOnRecordClasses(ctx context.Context, out io.Writer, client kubernetes.Interface, rec installer.VolumeEncryptionRecord) bool {
	broken := false
	if !rec.BackupsChecked {
		say(out, "    ⚠  kip has not checked the backup schedules for volume encryption. Run 'kip cluster volume-encryption enable' to finish\n")
		broken = true
	}
	for _, name := range []string{platform.LonghornSingleClass, platform.LonghornReplicatedClass} {
		class, err := client.StorageV1().StorageClasses().Get(ctx, name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			say(out, "    ✗  Storage class %s is missing, so new volumes using it stay Pending. Run 'kip upgrade' to create it again\n", name)
			broken = true
		case err != nil:
			say(out, "    ⚠  Could not read storage class %s, so kip cannot say whether it encrypts new volumes: %v\n", name, err)
			broken = true
		case class.Provisioner != longhornProvisioner:
			say(out, "    ✗  Storage class %s uses the provisioner %q, so Longhorn does not create its volumes. Delete it, then run 'kip upgrade' to create it again\n", name, class.Provisioner)
			broken = true
		default:
			if drift := installer.EncryptedClassDrift(class.Parameters); len(drift) > 0 {
				say(out, "    ✗  Storage class %s has missing or mismatched encryption parameters (%s). Run 'kip upgrade' to restore the expected settings\n", name, strings.Join(drift, ", "))
				broken = true
			}
		}
	}
	return broken
}

// reportNoVolumeEncryptionRecord reports encryption as off only after checking
// volumes, Kipper's storage classes and spec.volumeEncryption. Encryption
// without a record is an error.
func reportNoVolumeEncryptionRecord(ctx context.Context, out io.Writer, client kubernetes.Interface, record string, volumes longhornEncryption, volErr error, setting string, settingErr error) {
	secret := installer.VolumeKeyNamespace + "/" + installer.VolumeKeySecret
	classes, classErr := encryptedClasses(ctx, client)
	switch {
	case volErr == nil && volumes.encrypted > 0:
		say(out, "    ✗  %d of %d Longhorn volumes are encrypted, but ConfigMap %s, the record of their key, is missing. Leave Secret %s in place: those volumes need the key it holds\n",
			volumes.encrypted, volumes.total, record, secret)
	case classErr == nil && len(classes) > 0:
		say(out, "    ✗  Storage class %s encrypts new volumes, but ConfigMap %s, the record of their key, is missing. Leave Secret %s in place: new volumes use the key it holds\n",
			strings.Join(classes, " and "), record, secret)
	case volErr != nil:
		say(out, "    ⚠  ConfigMap %s does not exist, and the Longhorn volumes could not be read: %v\n", record, volErr)
	case classErr != nil:
		say(out, "    ⚠  ConfigMap %s does not exist, and the storage classes could not be read: %v\n", record, classErr)
	case settingErr != nil:
		say(out, "    ⚠  ConfigMap %s does not exist, and spec.volumeEncryption could not be read: %v\n", record, settingErr)
	case setting == "on":
		say(out, "    ✗  spec.volumeEncryption is on, but ConfigMap %s, kip's record of the key, is missing. Run 'kip cluster volume-encryption enable' to turn encryption on or to record the key the cluster already uses\n", record)
	default:
		say(out, "    ·  Off. Turn it on with 'kip cluster volume-encryption enable'\n")
	}
}

// reportVolumeKey checks the key Secret against the record and reports
// whether it found an error or could not read the Secret. For a missing Secret,
// it suggests creating a key only when no volume uses it and it was never exported.
// An unreadable volume list counts as in use to protect potentially encrypted data.
func reportVolumeKey(ctx context.Context, out io.Writer, client kubernetes.Interface, rec installer.VolumeEncryptionRecord, encrypted, unknown bool) bool {
	inUse := encrypted || unknown
	name := installer.VolumeKeyNamespace + "/" + installer.VolumeKeySecret
	var live installer.LiveVolumeKey
	secret, err := client.CoreV1().Secrets(installer.VolumeKeyNamespace).Get(ctx, installer.VolumeKeySecret, metav1.GetOptions{})
	switch {
	case err == nil:
		live = installer.VolumeKeyFromSecret(secret.Labels, secret.Annotations, secret.Data)
	case !apierrors.IsNotFound(err):
		say(out, "    ⚠  Could not read Secret %s: %v\n", name, err)
		if !rec.ReplacingKey {
			reportUnexportedKey(out, rec)
		}
		return true
	}
	if rec.ReplacingKey {
		return reportKeyReplacement(out, name, rec, live, encrypted, unknown)
	}

	switch {
	case !live.Exists && !inUse && !rec.Exported:
		say(out, "    ✗  The Secret %s is missing. No volume uses the key and it was never exported, so 'kip cluster volume-encryption enable' creates a new one\n", name)
		return true
	case !live.Exists:
		say(out, "    ✗  The Secret %s is missing. Encrypted volumes cannot attach without it. Restore it with 'kip cluster volume-encryption key import --from <file>'\n", name)
		return true
	case live.Key == nil:
		say(out, "    ✗  The Secret %s is malformed. Encrypted volumes cannot attach until it is restored. %s\n", name, installer.RestoreKeyAdvice(rec, live))
		return true
	case installer.VolumeKeyFingerprint(live.Key) != rec.Fingerprint:
		say(out, "    ✗  The Secret %s does not hold the recorded key (fingerprint %s). Encrypted volumes cannot attach until it is restored. %s\n", name, rec.Fingerprint, installer.RestoreKeyAdvice(rec, live))
		return true
	}
	reportUnexportedKey(out, rec)
	rewrite := installer.RewriteKeyAdvice(rec)
	if !live.Labeled {
		say(out, "    ⚠  The Secret %s lacks its backup exclusion label, so a backup can copy the key. %s\n", name, rewrite)
	}
	if live.LastApplied {
		say(out, "    ⚠  The Secret %s keeps a second copy of the key in its last-applied annotation. %s to remove the annotation\n", name, rewrite)
	}
	return false
}

func reportUnexportedKey(out io.Writer, rec installer.VolumeEncryptionRecord) {
	if !rec.Exported {
		say(out, "    ⚠  The volume encryption key was never exported. Without it, volume data cannot be read from replica files or disks after the server is lost. Save it with 'kip cluster volume-encryption key export --to <file>'\n")
	}
}

// reportKeyReplacement describes the Secret during key replacement and returns
// whether a missing key blocks enable because a volume may need it or the
// recorded key was exported. A missing Secret or an absent or empty key value
// counts as a missing key.
func reportKeyReplacement(out io.Writer, name string, rec installer.VolumeEncryptionRecord, live installer.LiveVolumeKey, encrypted, unknown bool) bool {
	switch {
	case installer.CheckVolumeKey(live.Value) == nil && installer.VolumeKeyFingerprint(live.Value) == rec.Fingerprint:
		say(out, "    ⚠  kip is replacing the volume encryption key, and the Secret %s holds the recorded key. Run 'kip cluster volume-encryption enable' to finish\n", name)
	case len(live.Value) > 0:
		say(out, "    ⚠  kip is replacing the volume encryption key: %s\n", installer.UnrecordedKeyAdvice(live))
	case encrypted:
		say(out, "    ✗  The Secret %s holds no key while kip is replacing the volume encryption key, and encrypted volumes exist. kip cannot tell which key they need. A volume created during replacement may need the replacement key, which was stored only in that Secret. kip leaves the volumes unchanged. To restore them, put a copy of the replacement key back in the Secret, for example from a k3s etcd snapshot taken while the key was live. Then run 'kip cluster volume-encryption enable' to record it. Until the key is restored, enable stops in this state\n", name)
		return true
	case unknown:
		say(out, "    ✗  The Secret %s holds no key while kip is replacing the volume encryption key, and kip could not read the Longhorn volumes to tell whether one used the missing key. 'kip cluster volume-encryption enable' stops until kip can read the volumes\n", name)
		return true
	case rec.Exported:
		say(out, "    ✗  The Secret %s holds no key while kip is replacing the volume encryption key. Restore it with 'kip cluster volume-encryption key import --from <file>'\n", name)
		return true
	default:
		say(out, "    ⚠  The Secret %s holds no key while kip is replacing the volume encryption key. No volume uses it, so 'kip cluster volume-encryption enable' creates a new one\n", name)
	}
	return false
}
