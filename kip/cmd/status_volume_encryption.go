package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/getkipper/kipper/controller/pkg/platform"
	"github.com/getkipper/kipper/kip/internal/installer"
	"github.com/getkipper/kipper/kip/internal/manifest"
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
	if rec.State == "on" && reportShareManagerPin(ctx, &classes, client, dyn) {
		classesBroken = true
	}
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
		if names := servicesOnVolumes(ctx, dyn, volumes.plaintext); rec.State == "on" && len(names) > 0 {
			say(out, "       Encrypt a service's data with 'kip service storage encrypt <name>', which stops the service while its data is copied: %s\n", strings.Join(names, ", "))
		}
	}
	reportUnencryptedLocalVolumes(ctx, out, client)
	say(out, "%s", classes.String())
	say(out, "%s", key.String())
}

// servicesOnVolumes returns the sorted namespace/name pairs of the services
// whose data claim is among claims, or nil if services cannot be read.
func servicesOnVolumes(ctx context.Context, dyn dynamic.Interface, claims []string) []string {
	services, err := dyn.Resource(manifest.ServiceGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil
	}
	var names []string
	for _, s := range services.Items {
		if slices.Contains(claims, s.GetNamespace()+"/"+installer.ServiceDataClaim(s.GetName())) {
			names = append(names, s.GetNamespace()+"/"+s.GetName())
		}
	}
	sort.Strings(names)
	return names
}

// reportUnencryptedLocalVolumes reports bound local and host-path volumes,
// which are outside the scope of volume encryption. It prints nothing when
// none exist and reports an error if the volumes cannot be read.
func reportUnencryptedLocalVolumes(ctx context.Context, out io.Writer, client kubernetes.Interface) {
	pvs, err := client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		say(out, "    ⚠  Could not read the persistent volumes, so kip cannot count the volumes on local storage: %v\n", err)
		return
	}
	n := 0
	for _, pv := range pvs.Items {
		if pv.Status.Phase == corev1.VolumeBound && (pv.Spec.Local != nil || pv.Spec.HostPath != nil) {
			n++
		}
	}
	if n > 0 {
		say(out, "    ·  %d %s on local storage %s not encrypted, because volume encryption covers Longhorn volumes only\n", n, plural(n, "volume", "volumes"), plural(n, "is", "are"))
	}
}

const longhornProvisioner = "driver.longhorn.io"

// shareManagerClassEffect says what a missing class or share-manager selector
// does to the encrypted shared volumes of that class.
const shareManagerClassEffect = "the share-manager pin refuses new share managers for its encrypted shared volumes. Apps that mount those volumes cannot restart once their share manager stops"

var (
	admissionPolicyGVR        = schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicies"}
	admissionPolicyBindingGVR = schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicybindings"}
)

// shareManagerClasses maps each Longhorn volume to its persistent volume's class and
// names the classes that select server nodes for share managers.
func shareManagerClasses(ctx context.Context, client kubernetes.Interface) (installer.ShareManagerClasses, error) {
	c := installer.NewShareManagerClasses()
	pvs, err := client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return c, err
	}
	for _, pv := range pvs.Items {
		if pv.Spec.CSI != nil {
			c.AddVolume(pv.Spec.CSI.Driver, pv.Spec.CSI.VolumeHandle, pv.Spec.StorageClassName)
		}
	}
	classes, err := client.StorageV1().StorageClasses().List(ctx, metav1.ListOptions{})
	if err != nil {
		return c, err
	}
	for _, sc := range classes.Items {
		if sc.Parameters["shareManagerNodeSelector"] == installer.ServerShareManagerSelector {
			c.Pinned[sc.Name] = true
		}
	}
	return c, nil
}

// reportShareManagerPin checks that kip's share-manager pin policy and its
// binding match the shipped manifest and that every scheduled, nonterminating
// encrypted share manager is on a server node. It reports each problem, including read
// failures, and returns true if any occur. It only reads cluster state.
func reportShareManagerPin(ctx context.Context, out io.Writer, client kubernetes.Interface, dyn dynamic.Interface) bool {
	broken := false
	specs := map[string]map[string]any{}
	for _, pin := range []struct {
		kind string
		gvr  schema.GroupVersionResource
	}{{"ValidatingAdmissionPolicy", admissionPolicyGVR}, {"ValidatingAdmissionPolicyBinding", admissionPolicyBindingGVR}} {
		kind := pin.kind
		obj, err := dyn.Resource(pin.gvr).Get(ctx, installer.ShareManagerPinPolicyName, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			say(out, "    ✗  %s %s is missing, so encrypted share managers could run outside the server nodes. Run 'kip cluster volume-encryption enable' to restore it\n", kind, installer.ShareManagerPinPolicyName)
			broken = true
		case err != nil:
			say(out, "    ⚠  Could not read %s %s, so kip cannot say whether encrypted share managers stay on the server nodes: %v\n", kind, installer.ShareManagerPinPolicyName, err)
			broken = true
		default:
			specs[kind], _, _ = unstructured.NestedMap(obj.Object, "spec")
		}
	}
	if len(specs) == 2 {
		drifted, err := installer.ShareManagerPinDrift(specs["ValidatingAdmissionPolicy"], specs["ValidatingAdmissionPolicyBinding"])
		switch {
		case err != nil:
			say(out, "    ⚠  Could not compare the share-manager pin with the one kip ships: %v\n", err)
			broken = true
		case drifted != "":
			say(out, "    ✗  %s %s differs from the one kip ships, so encrypted share managers could run outside the server nodes. Run 'kip cluster volume-encryption enable' to restore it\n", drifted, installer.ShareManagerPinPolicyName)
			broken = true
		}
	}

	pods, err := client.CoreV1().Pods("longhorn-system").List(ctx, metav1.ListOptions{LabelSelector: "longhorn.io/component=share-manager"})
	if err != nil {
		say(out, "    ⚠  Could not read the Longhorn share-manager pods, so kip cannot say where encrypted shared volumes run: %v\n", err)
		return true
	}
	nodes, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: installer.ServerNodeLabel})
	if err != nil {
		say(out, "    ⚠  Could not read the server nodes, so kip cannot say where encrypted shared volumes run: %v\n", err)
		return true
	}
	servers := make([]string, 0, len(nodes.Items))
	for _, n := range nodes.Items {
		servers = append(servers, n.Name)
	}
	classes, err := shareManagerClasses(ctx, client)
	if err != nil {
		say(out, "    ⚠  Could not read the storage classes of the volumes, so kip cannot say how to move encrypted share managers: %v\n", err)
		return true
	}
	for _, off := range installer.OffServerShareManagers(pods.Items, servers, classes) {
		say(out, "    ✗  %s\n", off)
		broken = true
	}
	return broken
}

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
			say(out, "    ✗  Storage class %s is missing, so new volumes using it stay Pending, and %s. Run 'kip cluster volume-encryption enable' to create it again\n", name, shareManagerClassEffect)
			broken = true
		case err != nil:
			say(out, "    ⚠  Could not read storage class %s, so kip cannot say whether it encrypts new volumes: %v\n", name, err)
			broken = true
		case class.Provisioner != longhornProvisioner:
			say(out, "    ✗  Storage class %s uses the provisioner %q, so Longhorn does not create its volumes. Delete it, then run 'kip cluster volume-encryption enable' to create it again\n", name, class.Provisioner)
			broken = true
		default:
			if drift := installer.EncryptedClassDrift(class.Parameters); len(drift) > 0 {
				effect := ""
				if slices.Contains(drift, "shareManagerNodeSelector") {
					effect = ", so " + shareManagerClassEffect
				}
				say(out, "    ✗  Storage class %s has missing or mismatched encryption parameters (%s)%s. Run 'kip cluster volume-encryption enable' to restore the expected settings\n", name, strings.Join(drift, ", "), effect)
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
	case volErr == nil && volumes.encrypted > 0 && keySecretEmpty(ctx, client):
		say(out, "    ✗  %d of %d Longhorn volumes are encrypted, but ConfigMap %s, the record of their key, is missing, and Secret %s holds no key. Restore the key with 'kip cluster volume-encryption key import --from <file>', then run 'kip cluster volume-encryption enable' to record it\n",
			volumes.encrypted, volumes.total, record, secret)
	case volErr == nil && volumes.encrypted > 0:
		say(out, "    ✗  %d of %d Longhorn volumes are encrypted, but ConfigMap %s, the record of their key, is missing. Leave Secret %s in place: those volumes need the key it holds. Run 'kip cluster volume-encryption enable' to record the key it holds\n",
			volumes.encrypted, volumes.total, record, secret)
	case classErr == nil && len(classes) > 0:
		say(out, "    ✗  Storage class %s encrypts new volumes, but ConfigMap %s, the record of their key, is missing. Leave Secret %s in place: new volumes use the key it holds. Run 'kip cluster volume-encryption enable' to record the key it holds\n",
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

// keySecretEmpty reports whether the key Secret is missing or holds no key
// value. A failed read reports false.
func keySecretEmpty(ctx context.Context, client kubernetes.Interface) bool {
	secret, err := client.CoreV1().Secrets(installer.VolumeKeyNamespace).Get(ctx, installer.VolumeKeySecret, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return true
	case err != nil:
		return false
	}
	return len(installer.VolumeKeyFromSecret(secret.Labels, secret.Annotations, secret.Data).Value) == 0
}

// reportVolumeKey checks the key Secret against the record and reports problems,
// including backup exposure and read failures. It returns whether key checks
// fail. For a missing Secret, it suggests creating a key only when
// no volume uses it and it was never exported.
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
	case len(live.Value) == 0 && !inUse && !rec.Exported:
		say(out, "    ✗  The Secret %s %s. No volume uses the key and it was never exported, so 'kip cluster volume-encryption enable' creates a new one\n", name, live.MissingKey())
		return true
	case len(live.Value) == 0:
		saved := ""
		if !rec.Exported {
			saved = " if the key was saved"
		}
		say(out, "    ✗  The Secret %s %s. Encrypted volumes cannot attach without it. Restore it with 'kip cluster volume-encryption key import --from <file>'%s\n", name, live.MissingKey(), saved)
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
	return !live.Labeled || live.LastApplied
}

func reportUnexportedKey(out io.Writer, rec installer.VolumeEncryptionRecord) {
	if !rec.Exported {
		say(out, "    ⚠  %s\n", installer.UnexportedKeyWarning)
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
		say(out, "    ✗  The Secret %s holds no key while kip is replacing the volume encryption key, and encrypted volumes exist. kip cannot tell which key they need. A volume created during replacement may need the replacement key, which was stored only in that Secret. kip leaves the volumes unchanged. To restore them, import a copy of the replacement key with 'kip cluster volume-encryption key import --from <file>', which asks for confirmation in a terminal because kip cannot check it. Then run 'kip cluster volume-encryption enable' to record it. Until the key is restored, enable stops in this state\n", name)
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
