package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/getkipper/kipper/kip/internal/installer"
	"github.com/getkipper/kipper/kip/internal/manifest"
	"github.com/getkipper/kipper/kip/internal/service"
)

const (
	statusVolumeKey   = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8gISIjJCUmJygpKissLS4vMDEyMzQ1Njc4OTo7PD0+Pw=="
	statusVolumeKeyFP = "25134bdc72c5e564"
	statusOtherKey    = "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyAhIiMkJSYnKCkqKywtLi8wMTIzNDU2Nzg5Ojs8PT4/QA=="
)

func encryptionRecord(data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: installer.VolumeEncryptionConfigMap, Namespace: installer.NodeRecordsNamespace},
		Data:       data,
	}
}

func recordOn(extra ...string) *corev1.ConfigMap {
	data := map[string]string{"state": "on", "fingerprint": statusVolumeKeyFP, "exported": "true", "backupsChecked": "true"}
	for i := 0; i+1 < len(extra); i += 2 {
		data[extra[i]] = extra[i+1]
	}
	return encryptionRecord(data)
}

// encryptedClass builds a Kipper Longhorn class with all expected encryption
// parameters, then applies each edit to the parameters in order.
func encryptedClass(name string, edit ...func(map[string]string)) *storagev1.StorageClass {
	params := map[string]string{
		"numberOfReplicas":         "1",
		"encrypted":                "true",
		"shareManagerNodeSelector": "node-role.kubernetes.io/control-plane:true",
	}
	for _, op := range []string{"provisioner", "node-publish", "node-stage", "node-expand"} {
		params["csi.storage.k8s.io/"+op+"-secret-name"] = "longhorn-crypto"
		params["csi.storage.k8s.io/"+op+"-secret-namespace"] = "longhorn-system"
	}
	for _, e := range edit {
		e(params)
	}
	return &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Provisioner: "driver.longhorn.io", Parameters: params}
}

func withEncryptedClasses(objects ...runtime.Object) []runtime.Object {
	return append(objects, encryptedClass("longhorn-single"), encryptedClass("longhorn-replicated"))
}

func volumeKeySecret(key string, edit ...func(*corev1.Secret)) *corev1.Secret {
	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: installer.VolumeKeySecret, Namespace: installer.VolumeKeyNamespace,
			Labels: map[string]string{"velero.io/exclude-from-backup": "true"}},
		Data: installer.VolumeKeySecretData([]byte(key)),
	}
	for _, e := range edit {
		e(s)
	}
	return s
}

func longhornVolume(name string, encrypted bool, namespace, claim string) *unstructured.Unstructured {
	v := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "longhorn.io/v1beta2", "kind": "Volume",
		"metadata": map[string]any{"name": name, "namespace": "longhorn-system"},
		"spec":     map[string]any{"encrypted": encrypted},
	}}
	if claim != "" {
		v.Object["status"] = map[string]any{"kubernetesStatus": map[string]any{"namespace": namespace, "pvcName": claim}}
	}
	return v
}

// platformSetting is the cluster's PlatformConfig with spec.volumeEncryption set
// to value. It goes into the dynamic client next to the Longhorn volumes.
func platformSetting(value string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kipper.run/v1alpha1", "kind": "PlatformConfig",
		"metadata": map[string]any{"name": "platform"},
		"spec":     map[string]any{"volumeEncryption": value},
	}}
}

// shippedPin returns kip's share-manager pin policy and binding as the API
// server serves them, including its defaults, then applies edit if provided.
func shippedPin(t *testing.T, edit func(policy, binding map[string]any)) []*unstructured.Unstructured {
	t.Helper()
	data, err := os.ReadFile("../internal/installer/policies/kipper-longhorn-share-manager-pin.yaml")
	require.NoError(t, err)
	var objects []*unstructured.Unstructured
	for _, doc := range strings.Split(string(data), "\n---\n") {
		var obj map[string]any
		require.NoError(t, yaml.Unmarshal([]byte(doc), &obj))
		objects = append(objects, &unstructured.Unstructured{Object: obj})
	}
	constraints := objects[0].Object["spec"].(map[string]any)["matchConstraints"].(map[string]any)
	constraints["matchPolicy"] = "Equivalent"
	for _, r := range constraints["resourceRules"].([]any) {
		r.(map[string]any)["scope"] = "*"
	}
	if edit != nil {
		edit(objects[0].Object["spec"].(map[string]any), objects[1].Object["spec"].(map[string]any))
	}
	return objects
}

// longhornVolumes returns a dynamic client holding volumes. Unless volumes
// include a pin policy, it also holds the shipped share-manager pin.
func longhornVolumes(volumes ...*unstructured.Unstructured) *dynamicfake.FakeDynamicClient {
	objects := make([]runtime.Object, 0, len(volumes)+2)
	pinned := false
	for _, v := range volumes {
		objects = append(objects, v)
		pinned = pinned || strings.HasPrefix(v.GetKind(), "ValidatingAdmissionPolicy")
	}
	if !pinned {
		for _, o := range shippedPin(&testing.T{}, nil) {
			objects = append(objects, o)
		}
	}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		service.LonghornVolumeGVR: "VolumeList",
		manifest.ServiceGVR:       "ServiceList",
		admissionPolicyGVR:        "ValidatingAdmissionPolicyList",
		admissionPolicyBindingGVR: "ValidatingAdmissionPolicyBindingList",
	}, objects...)
}

func shareManagerPod(volume, node string, encrypted bool) *corev1.Pod {
	value := "False"
	if encrypted {
		value = "True"
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "share-manager-" + volume, Namespace: "longhorn-system",
			Labels: map[string]string{"longhorn.io/component": "share-manager"}},
		Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "share-manager",
			Env: []corev1.EnvVar{{Name: "ENCRYPTED", Value: value}}}}},
	}
}

func statusNode(name string, server bool) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{}}}
	if server {
		n.Labels[installer.ServerNodeLabel] = "true"
	}
	return n
}

func volumeEncryptionStatus(t *testing.T, local bool, objects []runtime.Object, volumes ...*unstructured.Unstructured) string {
	t.Helper()
	var out bytes.Buffer
	reportVolumeEncryption(context.Background(), &out, fake.NewSimpleClientset(objects...), longhornVolumes(volumes...), local)
	got := out.String()
	assert.NotContains(t, got, statusVolumeKey)
	assert.NotContains(t, got, statusOtherKey)
	return got
}

func TestStatusSaysVolumeEncryptionIsOffWithoutARecordOrEncryptedVolume(t *testing.T) {
	got := volumeEncryptionStatus(t, false, nil, longhornVolume("pvc-1", false, "shop", "data-db-0"))
	assert.Contains(t, got, "Off. Turn it on with 'kip cluster volume-encryption enable'")
}

func TestStatusSaysVolumeEncryptionCoversLonghornOnly(t *testing.T) {
	got := volumeEncryptionStatus(t, true, nil)
	assert.Contains(t, got, "Longhorn storage only")
	assert.NotContains(t, got, "enable")
}

func TestStatusReportsEncryptedVolumesWithoutARecordAsAnError(t *testing.T) {
	got := volumeEncryptionStatus(t, false, []runtime.Object{volumeKeySecret(statusVolumeKey)}, longhornVolume("pvc-1", true, "shop", "data-db-0"))
	assert.Contains(t, got, "✗  1 of 1 Longhorn volumes are encrypted, but ConfigMap kipper-system/volume-encryption")
	assert.Contains(t, got, "Run 'kip cluster volume-encryption enable' to record the key it holds")
	assert.NotContains(t, got, "Off")
}

func TestStatusCountsEncryptedVolumesAndListsThePlaintextOnes(t *testing.T) {
	got := volumeEncryptionStatus(t, false, withEncryptedClasses(recordOn(), volumeKeySecret(statusVolumeKey)),
		longhornVolume("pvc-1", true, "shop", "data-db-0"),
		longhornVolume("pvc-2", false, "shop", "data-cache-0"),
		longhornVolume("pvc-3", false, "", ""), platformSetting("on"))
	assert.Contains(t, got, "✔  On for new volumes, 1 of 3 Longhorn volumes encrypted")
	assert.Contains(t, got, "Plaintext volumes:\n         pvc-3 (no claim)\n         shop/data-cache-0\n")
	assert.NotContains(t, got, "data-db-0")
	assert.NotContains(t, got, "⚠")
	assert.NotContains(t, got, "✗")
}

func TestStatusPointsAtEnableWhileEncryptionIsBeingTurnedOn(t *testing.T) {
	got := volumeEncryptionStatus(t, false, []runtime.Object{
		encryptionRecord(map[string]string{"state": "enabling", "fingerprint": statusVolumeKeyFP, "exported": "true"}),
		volumeKeySecret(statusVolumeKey)})
	assert.Contains(t, got, "⚠  Being turned on, 0 of 0 Longhorn volumes encrypted. Enabling encryption has not finished")
	assert.Contains(t, got, "'kip cluster volume-encryption enable' to finish")
}

func TestStatusWarnsUntilTheKeyIsExported(t *testing.T) {
	got := volumeEncryptionStatus(t, false, []runtime.Object{recordOn("exported", "false"), volumeKeySecret(statusVolumeKey)})
	assert.Contains(t, got, "⚠  "+installer.UnexportedKeyWarning)
}

func TestStatusWarnsInTheHeaderWhenTheKeySecretCanLeakIntoABackup(t *testing.T) {
	for name, edit := range map[string]func(*corev1.Secret){
		"no backup exclusion label": func(s *corev1.Secret) { s.Labels = nil },
		"last-applied copy": func(s *corev1.Secret) {
			s.Annotations = map[string]string{"kubectl.kubernetes.io/last-applied-configuration": "{}"}
		},
	} {
		got := volumeEncryptionStatus(t, false, withEncryptedClasses(recordOn(), volumeKeySecret(statusVolumeKey, edit)), platformSetting("on"))
		assert.Contains(t, got, "⚠  On for new volumes", name)
		assert.NotContains(t, got, "✔", name)
	}
}

func localVolume(name string, phase corev1.PersistentVolumePhase, source corev1.PersistentVolumeSource) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: source},
		Status: corev1.PersistentVolumeStatus{Phase: phase}}
}

func TestStatusCountsTheBoundLocalVolumesEncryptionDoesNotCover(t *testing.T) {
	local := corev1.PersistentVolumeSource{Local: &corev1.LocalVolumeSource{Path: "/var/lib/data"}}
	hostPath := corev1.PersistentVolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/opt/local-path"}}
	longhorn := corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "driver.longhorn.io", VolumeHandle: "pvc-1"}}
	got := volumeEncryptionStatus(t, false, withEncryptedClasses(recordOn(), volumeKeySecret(statusVolumeKey),
		localVolume("pv-a", corev1.VolumeBound, local), localVolume("pv-b", corev1.VolumeBound, hostPath),
		localVolume("pv-c", corev1.VolumeReleased, hostPath), localVolume("pv-d", corev1.VolumeBound, longhorn)), platformSetting("on"))
	assert.Contains(t, got, "·  2 volumes on local storage are not encrypted, because volume encryption covers Longhorn volumes only")
	assert.Contains(t, got, "✔  On for new volumes", "local volumes are expected, so they never turn the header into a warning")

	got = volumeEncryptionStatus(t, false, withEncryptedClasses(recordOn(), volumeKeySecret(statusVolumeKey),
		localVolume("pv-b", corev1.VolumeBound, hostPath)), platformSetting("on"))
	assert.Contains(t, got, "·  1 volume on local storage is not encrypted")

	got = volumeEncryptionStatus(t, false, withEncryptedClasses(recordOn(), volumeKeySecret(statusVolumeKey)), platformSetting("on"))
	assert.NotContains(t, got, "local storage")
}

func TestStatusPointsAtImportWhenTheRecordAndTheKeyAreBothGone(t *testing.T) {
	for name, objects := range map[string][]runtime.Object{
		"no Secret":    nil,
		"empty Secret": {volumeKeySecret("")},
	} {
		got := volumeEncryptionStatus(t, false, objects, longhornVolume("pvc-1", true, "shop", "data-db-0"))
		assert.Contains(t, got, "✗  1 of 1 Longhorn volumes are encrypted, but ConfigMap kipper-system/volume-encryption, the record of their key, is missing, and Secret longhorn-system/longhorn-crypto holds no key.", name)
		assert.Contains(t, got, "Restore the key with 'kip cluster volume-encryption key import --from <file>', then run 'kip cluster volume-encryption enable' to record it", name)
		assert.NotContains(t, got, "Leave Secret", name)
	}
}

func TestStatusReportsAMissingMalformedOrMismatchedKeySecret(t *testing.T) {
	malformed := volumeKeySecret(statusVolumeKey, func(s *corev1.Secret) { s.Data["CRYPTO_KEY_CIPHER"] = []byte("aes-cbc") })
	unlabeled := func(s *corev1.Secret) { s.Labels = nil }
	importAdvice := "Restore it with 'kip cluster volume-encryption key import"
	restoreAdvice := "until it is restored. Rewrite it with 'kip cluster volume-encryption key import --from <file>'"
	displaceAdvice := "until it is restored. Save what it holds with 'kip cluster volume-encryption key export --to <saved>', then restore the recorded key with 'kip cluster volume-encryption key import --from <file> --displaced <saved>'"
	cases := map[string]struct {
		objects []runtime.Object
		inUse   bool
		want    string
	}{
		"missing, in use":           {[]runtime.Object{recordOn("exported", "false")}, true, "is missing. Encrypted volumes cannot attach without it. " + importAdvice + " --from <file>' if the key was saved"},
		"missing, exported":         {[]runtime.Object{recordOn()}, false, "is missing. Encrypted volumes cannot attach without it. " + importAdvice},
		"missing, never used":       {[]runtime.Object{recordOn("exported", "false")}, false, "is missing. No volume uses the key and it was never exported, so 'kip cluster volume-encryption enable' creates a new one"},
		"malformed":                 {[]runtime.Object{recordOn(), malformed}, true, "is malformed. Encrypted volumes cannot attach " + restoreAdvice},
		"malformed, never exported": {[]runtime.Object{recordOn("exported", "false"), malformed}, false, "is malformed. Encrypted volumes cannot attach until it is restored. Save the key with 'kip cluster volume-encryption key export --to <file>' first, then rewrite the Secret"},
		"empty, in use":             {[]runtime.Object{recordOn("exported", "false"), volumeKeySecret("")}, true, "holds no key. Encrypted volumes cannot attach without it. " + importAdvice},
		"empty, never used":         {[]runtime.Object{recordOn("exported", "false"), volumeKeySecret("")}, false, "holds no key. No volume uses the key and it was never exported, so 'kip cluster volume-encryption enable' creates a new one"},
		"another key":               {[]runtime.Object{recordOn(), volumeKeySecret(statusOtherKey)}, true, "does not hold the recorded key (fingerprint 25134bdc72c5e564). Encrypted volumes cannot attach " + displaceAdvice},
		"another key, never used":   {[]runtime.Object{recordOn("exported", "false"), volumeKeySecret(statusOtherKey)}, false, displaceAdvice},
		"malformed, another value":  {[]runtime.Object{recordOn(), volumeKeySecret("hunter2")}, true, "is malformed. Encrypted volumes cannot attach " + displaceAdvice},
		"unlabeled":                 {[]runtime.Object{recordOn(), volumeKeySecret(statusVolumeKey, unlabeled)}, true, "⚠  The Secret longhorn-system/longhorn-crypto lacks its backup exclusion label, so a backup can copy the key. Rewrite it with 'kip cluster volume-encryption key import --from <file>'"},
		"unlabeled, not exported":   {[]runtime.Object{recordOn("exported", "false"), volumeKeySecret(statusVolumeKey, unlabeled)}, true, "Save the key with 'kip cluster volume-encryption key export --to <file>' first, then rewrite the Secret"},
		"last-applied annotation": {[]runtime.Object{recordOn(), volumeKeySecret(statusVolumeKey, func(s *corev1.Secret) {
			s.Annotations = map[string]string{"kubectl.kubernetes.io/last-applied-configuration": "{}"}
		})}, true, "keeps a second copy of the key in its last-applied annotation"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var volumes []*unstructured.Unstructured
			if c.inUse {
				volumes = append(volumes, longhornVolume("pvc-1", true, "shop", "data-db-0"))
			}
			got := volumeEncryptionStatus(t, false, withEncryptedClasses(c.objects...), volumes...)
			assert.Contains(t, got, c.want)
			assert.NotContains(t, got, "Storage class", "the classes are healthy, so only the key explains the state line")
			if !strings.Contains(c.want, "creates a new one") {
				assert.NotContains(t, got, "creates a new one")
			}
			if strings.Contains(c.want, "cannot attach") {
				assert.Contains(t, got, "⚠  On for new volumes", "a broken key is never under a ✔")
			}
		})
	}
}

func TestStatusReportsTheSecretWhileTheKeyIsBeingReplaced(t *testing.T) {
	replacing := func() *corev1.ConfigMap { return recordOn("replacingKey", "true", "exported", "false") }
	brokenSettings := volumeKeySecret(statusOtherKey, func(s *corev1.Secret) { delete(s.Data, "CRYPTO_KEY_SIZE") })
	cases := map[string]struct {
		objects []runtime.Object
		inUse   bool
		want    string
	}{
		"new key":             {[]runtime.Object{replacing(), volumeKeySecret(statusOtherKey)}, true, "⚠  kip is replacing the volume encryption key: the Secret longhorn-system/longhorn-crypto holds a new key that kip has not recorded yet"},
		"new key, broken":     {[]runtime.Object{replacing(), brokenSettings}, true, "restores the settings around that key and records it"},
		"recorded key":        {[]runtime.Object{replacing(), volumeKeySecret(statusVolumeKey)}, true, "holds the recorded key. Run 'kip cluster volume-encryption enable' to finish"},
		"missing, in use":     {[]runtime.Object{replacing()}, true, "✗  The Secret longhorn-system/longhorn-crypto holds no key while kip is replacing the volume encryption key, and encrypted volumes exist. kip cannot tell which key they need"},
		"missing, never used": {[]runtime.Object{replacing()}, false, "No volume uses it, so 'kip cluster volume-encryption enable' creates a new one"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var volumes []*unstructured.Unstructured
			if c.inUse {
				volumes = append(volumes, longhornVolume("pvc-1", true, "shop", "data-db-0"))
			}
			got := volumeEncryptionStatus(t, false, withEncryptedClasses(c.objects...), volumes...)
			assert.Contains(t, got, c.want)
			assert.NotContains(t, got, "Storage class")
			assert.NotContains(t, got, "✔", "a replacement is never reported as settled")
			assert.NotContains(t, got, "never exported", "export refuses during a replacement")
		})
	}
}

func TestStatusReportsReadsThatFailWithoutGuessing(t *testing.T) {
	forbidden := func(resource string) *fake.Clientset {
		client := fake.NewSimpleClientset(withEncryptedClasses(recordOn("exported", "false"))...)
		client.PrependReactor("get", resource, func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: resource}, "x", errors.New("no access"))
		})
		return client
	}
	var out bytes.Buffer
	reportVolumeEncryption(context.Background(), &out, forbidden("configmaps"), longhornVolumes(), false)
	assert.Contains(t, out.String(), "⚠  Could not read ConfigMap kipper-system/volume-encryption: configmaps \"x\" is forbidden")
	assert.NotContains(t, out.String(), "Off")

	out.Reset()
	reportVolumeEncryption(context.Background(), &out, forbidden("secrets"), longhornVolumes(), false)
	assert.Contains(t, out.String(), "⚠  Could not read Secret longhorn-system/longhorn-crypto: secrets \"x\" is forbidden")
	assert.Contains(t, out.String(), "never exported", "the export warning depends on the record alone")
	assert.NotContains(t, out.String(), "missing")

	// Volumes that cannot be listed count as in use, so a missing Secret is
	// never answered with a new key.
	failing := longhornVolumes()
	failing.PrependReactor("list", "volumes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	out.Reset()
	reportVolumeEncryption(context.Background(), &out, fake.NewSimpleClientset(withEncryptedClasses(recordOn("exported", "false"))...), failing, false)
	assert.Contains(t, out.String(), "Could not read the Longhorn volumes, so the plaintext ones are not listed: connection refused")
	assert.Contains(t, out.String(), "Restore it with 'kip cluster volume-encryption key import")
	assert.NotContains(t, out.String(), "creates a new one")

	// During a replacement kip cannot claim that a volume used the missing
	// key when it could not list the volumes.
	out.Reset()
	reportVolumeEncryption(context.Background(), &out, fake.NewSimpleClientset(withEncryptedClasses(recordOn("exported", "false", "replacingKey", "true"))...), failing, false)
	assert.Contains(t, out.String(), "kip could not read the Longhorn volumes to tell whether one used the missing key")
	assert.NotContains(t, out.String(), "encrypted volumes exist")
	assert.NotContains(t, out.String(), "creates a new one")
}

func TestStatusReportsEncryptedClassesWithoutARecordAsAnError(t *testing.T) {
	for _, value := range []string{"true", "True", "1"} {
		class := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "longhorn-single"}, Parameters: map[string]string{"encrypted": value}}
		got := volumeEncryptionStatus(t, false, []runtime.Object{class})
		assert.Contains(t, got, "✗  Storage class longhorn-single encrypts new volumes, but ConfigMap kipper-system/volume-encryption", value)
		assert.Contains(t, got, "Leave Secret longhorn-system/longhorn-crypto in place", value)
		assert.Contains(t, got, "Run 'kip cluster volume-encryption enable' to record the key it holds", value)
		assert.NotContains(t, got, "Off", value)
	}
}

func TestStatusDoesNotCheckTheKeyAgainstARecordWithoutOne(t *testing.T) {
	for name, data := range map[string]map[string]string{
		"no fingerprint": {"state": "on", "exported": "true"},
		"unknown state":  {"state": "paused", "fingerprint": statusVolumeKeyFP},
	} {
		got := volumeEncryptionStatus(t, false, []runtime.Object{encryptionRecord(data), volumeKeySecret(statusOtherKey)})
		assert.Contains(t, got, "is not in the form kip writes, so kip cannot check the volume encryption key", name)
		assert.NotContains(t, got, "fingerprint", name)
	}
}

func TestStatusNamesARetainedPlaintextVolumeWhoseClaimIsGone(t *testing.T) {
	v := longhornVolume("pvc-9", false, "shop", "data-old-0")
	v.Object["status"].(map[string]any)["kubernetesStatus"].(map[string]any)["lastPVCRefAt"] = "2026-11-01T10:00:00Z"
	got := volumeEncryptionStatus(t, false, []runtime.Object{recordOn(), volumeKeySecret(statusVolumeKey)}, v)
	assert.Contains(t, got, "pvc-9 (claim shop/data-old-0 deleted)")
}

func TestStatusChecksTheClassesARecordInStateOnPromises(t *testing.T) {
	cases := map[string]struct {
		objects []runtime.Object
		want    string
	}{
		"class missing": {[]runtime.Object{recordOn(), volumeKeySecret(statusVolumeKey), encryptedClass("longhorn-replicated")},
			"✗  Storage class longhorn-single is missing, so new volumes using it stay Pending, and the share-manager pin refuses new share managers for its encrypted shared volumes. Apps that mount those volumes cannot restart once their share manager stops. Run 'kip cluster volume-encryption enable' to create it again"},
		"share-manager selector drifted": {[]runtime.Object{recordOn(), volumeKeySecret(statusVolumeKey), encryptedClass("longhorn-single"),
			encryptedClass("longhorn-replicated", func(p map[string]string) { delete(p, "shareManagerNodeSelector") })},
			"✗  Storage class longhorn-replicated has missing or mismatched encryption parameters (shareManagerNodeSelector), so the share-manager pin refuses new share managers for its encrypted shared volumes. Apps that mount those volumes cannot restart once their share manager stops. Run 'kip cluster volume-encryption enable' to restore the expected settings"},
		"plaintext class": {[]runtime.Object{recordOn(), volumeKeySecret(statusVolumeKey), encryptedClass("longhorn-replicated"),
			&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "longhorn-single"}, Provisioner: "driver.longhorn.io", Parameters: map[string]string{"numberOfReplicas": "1"}}},
			"✗  Storage class longhorn-single has missing or mismatched encryption parameters (csi.storage.k8s.io/node-expand-secret-name, "},
		"another Secret reference": {[]runtime.Object{recordOn(), volumeKeySecret(statusVolumeKey), encryptedClass("longhorn-single"),
			encryptedClass("longhorn-replicated", func(p map[string]string) { p["csi.storage.k8s.io/node-stage-secret-name"] = "other" })},
			"✗  Storage class longhorn-replicated has missing or mismatched encryption parameters (csi.storage.k8s.io/node-stage-secret-name). Run"},
		"unparsable encrypted value": {[]runtime.Object{recordOn(), volumeKeySecret(statusVolumeKey), encryptedClass("longhorn-replicated"),
			encryptedClass("longhorn-single", func(p map[string]string) { p["encrypted"] = "yes" })},
			"✗  Storage class longhorn-single has missing or mismatched encryption parameters (encrypted)"},
		"another provisioner": {[]runtime.Object{recordOn(), volumeKeySecret(statusVolumeKey), encryptedClass("longhorn-replicated"),
			func() *storagev1.StorageClass {
				c := encryptedClass("longhorn-single")
				c.Provisioner = "driver.longhorn.invalid"
				return c
			}()},
			"✗  Storage class longhorn-single uses the provisioner \"driver.longhorn.invalid\", so Longhorn does not create its volumes. Delete it, then run 'kip cluster volume-encryption enable' to create it again"},
		"backups not checked": {withEncryptedClasses(recordOn("backupsChecked", "false"), volumeKeySecret(statusVolumeKey)),
			"⚠  kip has not checked the backup schedules for volume encryption. Run 'kip cluster volume-encryption enable' to finish"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got := volumeEncryptionStatus(t, false, c.objects)
			assert.Contains(t, got, c.want)
			assert.Contains(t, got, "⚠  On for new volumes")
			assert.NotContains(t, got, "✔")
		})
	}
}

func TestStatusChecksTheShareManagerPin(t *testing.T) {
	cases := map[string]struct {
		pin  []*unstructured.Unstructured
		want string
	}{
		"policy missing": {shippedPin(t, nil)[1:],
			"✗  ValidatingAdmissionPolicy kipper-longhorn-share-manager-pin is missing, so encrypted share managers could run outside the server nodes. Run 'kip cluster volume-encryption enable' to restore it"},
		"binding missing": {shippedPin(t, nil)[:1],
			"✗  ValidatingAdmissionPolicyBinding kipper-longhorn-share-manager-pin is missing, so encrypted share managers could run outside the server nodes. Run 'kip cluster volume-encryption enable' to restore it"},
		"binding only warns": {shippedPin(t, func(_, b map[string]any) { b["validationActions"] = []any{"Warn"} }),
			"✗  ValidatingAdmissionPolicyBinding kipper-longhorn-share-manager-pin differs from the one kip ships, so encrypted share managers could run outside the server nodes. Run 'kip cluster volume-encryption enable' to restore it"},
		"policy fails open": {shippedPin(t, func(p, _ map[string]any) { p["failurePolicy"] = "Ignore" }),
			"✗  ValidatingAdmissionPolicy kipper-longhorn-share-manager-pin differs from the one kip ships"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got := volumeEncryptionStatus(t, false, withEncryptedClasses(recordOn(), volumeKeySecret(statusVolumeKey)), append(c.pin, platformSetting("on"))...)
			assert.Contains(t, got, c.want)
			assert.Contains(t, got, "⚠  On for new volumes")
			assert.NotContains(t, got, "✔")
		})
	}
}

func TestStatusNamesThePinPolicyBeforeItsBinding(t *testing.T) {
	unrelated := shippedPin(t, nil)[0]
	unrelated.SetName("unrelated-policy")
	for range 20 {
		got := volumeEncryptionStatus(t, false, withEncryptedClasses(recordOn(), volumeKeySecret(statusVolumeKey)), unrelated, platformSetting("on"))
		policy := strings.Index(got, "ValidatingAdmissionPolicy kipper-longhorn-share-manager-pin is missing")
		binding := strings.Index(got, "ValidatingAdmissionPolicyBinding kipper-longhorn-share-manager-pin is missing")
		require.True(t, policy >= 0 && binding >= 0, got)
		require.Less(t, policy, binding)
	}
}

func TestStatusListsEncryptedShareManagersOutsideTheServers(t *testing.T) {
	got := volumeEncryptionStatus(t, false, withEncryptedClasses(recordOn(), volumeKeySecret(statusVolumeKey),
		statusNode("server-1", true), statusNode("worker-1", false),
		shareManagerPod("pvc-home", "server-1", true), shareManagerPod("pvc-away", "worker-1", true), shareManagerPod("pvc-plain", "worker-1", false)),
		platformSetting("on"))
	assert.Contains(t, got, "✗  Encrypted share manager share-manager-pvc-away runs on node worker-1, which is not a server.")
	assert.Contains(t, got, "Its volume pvc-away has no storage class that selects server nodes", "a volume kip cannot place is never sent to a restart")
	assert.NotContains(t, got, "pvc-home")
	assert.NotContains(t, got, "pvc-plain")
	assert.Contains(t, got, "⚠  On for new volumes")
}

func TestStatusSendsAShareManagerOfAPinnedClassToARestart(t *testing.T) {
	pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "restored-data"}, Spec: corev1.PersistentVolumeSpec{StorageClassName: "longhorn-replicated",
		PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "driver.longhorn.io", VolumeHandle: "pvc-away"}}}}
	unrelated := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pvc-away"}, Spec: corev1.PersistentVolumeSpec{StorageClassName: "custom",
		PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "driver.longhorn.io", VolumeHandle: "pvc-other"}}}}
	got := volumeEncryptionStatus(t, false, withEncryptedClasses(recordOn(), volumeKeySecret(statusVolumeKey),
		statusNode("server-1", true), statusNode("worker-1", false), pv, unrelated, shareManagerPod("pvc-away", "worker-1", true)),
		platformSetting("on"))
	assert.Contains(t, got, "Run 'kip cluster volume-encryption enable', which moves it to a server. Apps that mount volume pvc-away pause while it moves")
}

func TestStatusSaysOnWhenThePinAndShareManagersCheckOut(t *testing.T) {
	got := volumeEncryptionStatus(t, false, withEncryptedClasses(recordOn(), volumeKeySecret(statusVolumeKey),
		statusNode("server-1", true), shareManagerPod("pvc-home", "server-1", true)), platformSetting("on"))
	assert.Contains(t, got, "✔  On for new volumes")
	assert.NotContains(t, got, "⚠")
	assert.NotContains(t, got, "✗")
}

func TestStatusAcceptsAnyValueLonghornReadsAsEncrypted(t *testing.T) {
	got := volumeEncryptionStatus(t, false, []runtime.Object{recordOn(), volumeKeySecret(statusVolumeKey), encryptedClass("longhorn-replicated"),
		encryptedClass("longhorn-single", func(p map[string]string) { p["encrypted"] = "True" })}, platformSetting("on"))
	assert.Contains(t, got, "✔  On for new volumes")
}

func TestStatusReportsAClassItCannotReadUnderAWarning(t *testing.T) {
	client := fake.NewSimpleClientset(withEncryptedClasses(recordOn(), volumeKeySecret(statusVolumeKey))...)
	client.PrependReactor("get", "storageclasses", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "storageclasses"}, "x", errors.New("no access"))
	})
	var out bytes.Buffer
	reportVolumeEncryption(context.Background(), &out, client, longhornVolumes(), false)
	assert.Contains(t, out.String(), "⚠  Could not read storage class longhorn-single, so kip cannot say whether it encrypts new volumes")
	assert.Contains(t, out.String(), "⚠  On for new volumes")
	assert.NotContains(t, out.String(), "✔")
}

func TestStatusLeavesTheClassesAloneWhileEncryptionIsBeingTurnedOn(t *testing.T) {
	got := volumeEncryptionStatus(t, false, []runtime.Object{
		encryptionRecord(map[string]string{"state": "enabling", "fingerprint": statusVolumeKeyFP, "exported": "true"}),
		volumeKeySecret(statusVolumeKey)})
	assert.NotContains(t, got, "Storage class")
}

func TestStatusSaysTheSettingIsOnWithoutARecord(t *testing.T) {
	got := volumeEncryptionStatus(t, false, nil, platformSetting("on"))
	assert.Contains(t, got, "✗  spec.volumeEncryption is on, but ConfigMap kipper-system/volume-encryption, kip's record of the key, is missing")
	assert.Contains(t, got, "Run 'kip cluster volume-encryption enable'")
	assert.NotContains(t, got, "Off")
}

func TestStatusSaysOffWhenTheSettingIsOff(t *testing.T) {
	got := volumeEncryptionStatus(t, false, nil, platformSetting("off"))
	assert.Contains(t, got, "Off. Turn it on with 'kip cluster volume-encryption enable'")
}

func failingSetting(volumes ...*unstructured.Unstructured) *dynamicfake.FakeDynamicClient {
	dyn := longhornVolumes(volumes...)
	dyn.PrependReactor("get", "platformconfigs", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	return dyn
}

func TestStatusWarnsWhenTheSettingCannotBeReadWithoutARecord(t *testing.T) {
	var out bytes.Buffer
	reportVolumeEncryption(context.Background(), &out, fake.NewSimpleClientset(), failingSetting(), false)
	assert.Contains(t, out.String(), "⚠  ConfigMap kipper-system/volume-encryption does not exist, and spec.volumeEncryption could not be read: connection refused")
	assert.NotContains(t, out.String(), "Off")
}

func TestStatusWarnsWhileTheSettingDoesNotSayOnYet(t *testing.T) {
	for name, setting := range map[string][]*unstructured.Unstructured{
		"no PlatformConfig": nil,
		"setting off":       {platformSetting("off")},
	} {
		t.Run(name, func(t *testing.T) {
			got := volumeEncryptionStatus(t, false, withEncryptedClasses(recordOn(), volumeKeySecret(statusVolumeKey)), setting...)
			assert.Contains(t, got, "⚠  On for new volumes")
			assert.Contains(t, got, "⚠  The cluster setting spec.volumeEncryption does not say on yet. Run 'kip cluster volume-encryption enable' to finish")
			assert.NotContains(t, got, "✔")
		})
	}
}

func TestStatusWarnsWhenTheSettingCannotBeReadWithARecord(t *testing.T) {
	var out bytes.Buffer
	reportVolumeEncryption(context.Background(), &out, fake.NewSimpleClientset(withEncryptedClasses(recordOn(), volumeKeySecret(statusVolumeKey))...), failingSetting(), false)
	assert.Contains(t, out.String(), "⚠  Could not read spec.volumeEncryption: connection refused")
	assert.Contains(t, out.String(), "⚠  On for new volumes")
	assert.NotContains(t, out.String(), "✔")
}

func TestStatusNeverCallsVolumesOnAMissingReplacementKeyLost(t *testing.T) {
	got := volumeEncryptionStatus(t, false, withEncryptedClasses(recordOn("replacingKey", "true")), longhornVolume("pvc-1", true, "shop", "data-db-0"))
	assert.Contains(t, got, "import a copy of the replacement key with 'kip cluster volume-encryption key import --from <file>', which asks for confirmation in a terminal")
	assert.NotContains(t, got, "cannot be unlocked")
	assert.NotContains(t, got, "Delete")
}

func TestStatusNamesTheSavedCopyForAReplacementValueThatIsNotAKey(t *testing.T) {
	got := volumeEncryptionStatus(t, false, withEncryptedClasses(recordOn("replacingKey", "true"), volumeKeySecret("broken-value")))
	assert.Contains(t, got, "Save it with 'kip cluster volume-encryption key export --to <file>'. If no encrypted volume exists, run 'kip cluster volume-encryption enable --displaced <file>' to replace it")
}

func TestStatusTreatsAnEmptyReplacementValueLikeAMissingSecret(t *testing.T) {
	for name, edit := range map[string]func(*corev1.Secret){
		"key field missing": func(s *corev1.Secret) { delete(s.Data, "CRYPTO_KEY_VALUE") },
		"key field empty":   func(s *corev1.Secret) { s.Data["CRYPTO_KEY_VALUE"] = []byte{} },
	} {
		t.Run(name, func(t *testing.T) {
			got := volumeEncryptionStatus(t, false, withEncryptedClasses(recordOn("replacingKey", "true", "exported", "false"), volumeKeySecret(statusOtherKey, edit)))
			assert.Contains(t, got, "holds no key while kip is replacing the volume encryption key. No volume uses it, so 'kip cluster volume-encryption enable' creates a new one")
			assert.NotContains(t, got, "key export")

			got = volumeEncryptionStatus(t, false, withEncryptedClasses(recordOn("replacingKey", "true"), volumeKeySecret(statusOtherKey, edit)), longhornVolume("pvc-1", true, "shop", "data-db-0"))
			assert.Contains(t, got, "✗  The Secret longhorn-system/longhorn-crypto holds no key while kip is replacing the volume encryption key, and encrypted volumes exist")
			assert.Contains(t, got, "'kip cluster volume-encryption key import --from <file>'")
		})
	}
}

func TestStatusCallsTheRecordedKeyWithOtherSettingsRecordedDuringAReplacement(t *testing.T) {
	got := volumeEncryptionStatus(t, false, withEncryptedClasses(recordOn("replacingKey", "true"),
		volumeKeySecret(statusVolumeKey, func(s *corev1.Secret) { s.Data["CRYPTO_KEY_SIZE"] = []byte("256") })))
	assert.Contains(t, got, "holds the recorded key. Run 'kip cluster volume-encryption enable' to finish")
	assert.NotContains(t, got, "has not recorded yet")
}

// Only services have a command that encrypts existing data, and only once
// encryption is on.
func TestStatusNamesTheServicesToEncrypt(t *testing.T) {
	serviceObject := func(name string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"namespace": "shop", "name": name}}}
		u.SetGroupVersionKind(schema.GroupVersionKind{Group: "kipper.run", Version: "v1alpha1", Kind: "Service"})
		return u
	}
	objects := []*unstructured.Unstructured{
		longhornVolume("pvc-1", true, "shop", "data-db-0"), longhornVolume("pvc-2", false, "shop", "data-cache-0"),
		longhornVolume("pvc-3", false, "shop", "uploads"), serviceObject("db"), serviceObject("cache"), platformSetting("on"),
	}
	got := volumeEncryptionStatus(t, false, withEncryptedClasses(recordOn(), volumeKeySecret(statusVolumeKey)), objects...)
	assert.Contains(t, got, "'kip service storage encrypt <name>', which stops the service while its data is copied: shop/cache\n")

	got = volumeEncryptionStatus(t, false, nil, objects...)
	assert.NotContains(t, got, "kip service storage encrypt")
}
