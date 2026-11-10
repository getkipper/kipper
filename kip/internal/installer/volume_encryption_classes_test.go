package installer

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const encryptionRecordOn = `{"data":{"state":"on","fingerprint":"` + testVolumeKeyFP + `","exported":"true","backupsChecked":"true"}}`

// pinnedHost answers the share-manager pin's spec reads and dry runs from pin,
// and every other command from the embedded drainHost.
type pinnedHost struct {
	*drainHost
	pin *pinCluster
}

func (h *pinnedHost) Run(command string) (string, error) {
	if strings.HasSuffix(command, " "+shareManagerPinPolicyName+" --request-timeout=30s -o json") {
		return h.pin.Run(command)
	}
	return h.drainHost.Run(command)
}

func (h *pinnedHost) RunStdin(command string, stdin io.Reader) (string, error) {
	if command == shareManagerPinProbeCmd {
		return h.pin.RunStdin(command, stdin)
	}
	return h.drainHost.RunStdin(command, stdin)
}

// encryptedHost simulates a cluster with encryption enabled and all storage
// class readiness checks passing, including the shipped pin policy. The edit
// callback customizes the replies before the run.
func encryptedHost(t *testing.T, edit func(map[string]string)) *pinnedHost {
	t.Helper()
	secret, err := json.Marshal(keySecret(testVolumeKey))
	require.NoError(t, err)
	replies := map[string]string{
		"get configmap " + VolumeEncryptionConfigMap:                        encryptionRecordOn,
		"get secret " + VolumeKeySecret:                                     string(secret),
		"kubectl get crd":                                                   "customresourcedefinition.apiextensions.k8s.io/settings.longhorn.io\n",
		"get daemonset longhorn-manager":                                    "longhornio/longhorn-manager:v1.12.2",
		"current-longhorn-version":                                          "v1.12.2",
		"get daemonset longhorn-csi-plugin":                                 "7\t7\t2\t2\t2\tlonghornio/longhorn-manager:v1.12.2",
		"get validatingadmissionpolicybinding " + shareManagerPinPolicyName: shareManagerPinPolicyName + "\t[\"Deny\"]",
		"get validatingadmissionpolicy " + shareManagerPinPolicyName:        shareManagerPinPolicyName,
	}
	if edit != nil {
		edit(replies)
	}
	pin := pinFor(t)
	pin.livePolicy, pin.liveBinding = shippedPinSpecs(t)
	return &pinnedHost{drainHost: pinHost(replies), pin: pin}
}

func TestAnEncryptionRecordRendersBothClassesEncrypted(t *testing.T) {
	h := encryptedHost(t, func(r map[string]string) {
		r["get storageclass longhorn-single"] = ""
		r["get storageclass longhorn-replicated"] = ""
	})
	_, err := PinSingleCopiesToServer(h)
	require.NoError(t, err)
	for _, name := range []string{"name: longhorn-single", "name: longhorn-replicated"} {
		created := h.ranWith(name)
		require.Len(t, created, 1, name)
		for _, want := range []string{
			`encrypted: "true"`,
			`csi.storage.k8s.io/provisioner-secret-name: "longhorn-crypto"`,
			`csi.storage.k8s.io/provisioner-secret-namespace: "longhorn-system"`,
			`csi.storage.k8s.io/node-publish-secret-name: "longhorn-crypto"`,
			`csi.storage.k8s.io/node-publish-secret-namespace: "longhorn-system"`,
			`csi.storage.k8s.io/node-stage-secret-name: "longhorn-crypto"`,
			`csi.storage.k8s.io/node-stage-secret-namespace: "longhorn-system"`,
			`csi.storage.k8s.io/node-expand-secret-name: "longhorn-crypto"`,
			`csi.storage.k8s.io/node-expand-secret-namespace: "longhorn-system"`,
			`shareManagerNodeSelector: "node-role.kubernetes.io/control-plane:true"`,
		} {
			assert.Contains(t, created[0], want, name)
		}
		assert.NotContains(t, created[0], testVolumeKey, "a class names the Secret, never the key")
	}
	single := h.ranWith("name: longhorn-single")[0]
	assert.Contains(t, single, `numberOfReplicas: "1"`)
	assert.Contains(t, single, `nodeSelector: "kipper-server"`)
}

func TestPlaintextClassesAreReplacedByEncryptedOnes(t *testing.T) {
	h := encryptedHost(t, nil)
	_, err := PinSingleCopiesToServer(h)
	require.NoError(t, err)
	assert.Len(t, h.ranWith("delete storageclass longhorn-single"), 1)
	assert.Len(t, h.ranWith("delete storageclass longhorn-replicated"), 1)
}

func TestWithoutARecordTheClassesStayAsTheyAre(t *testing.T) {
	h := pinHost(map[string]string{"get storageclass longhorn-single": "", "get storageclass longhorn-replicated": ""})
	_, err := PinSingleCopiesToServer(h)
	require.NoError(t, err)
	for _, c := range h.ranWith("kind: StorageClass") {
		assert.NotContains(t, c, "encrypted")
		assert.NotContains(t, c, "secret")
		assert.NotContains(t, c, "shareManagerNodeSelector")
	}
}

func TestClassesAreNotRenderedWhileAnEncryptionGateFails(t *testing.T) {
	cases := map[string]struct {
		edit func(map[string]string)
		want string
	}{
		"key being replaced": {func(r map[string]string) {
			r["get configmap "+VolumeEncryptionConfigMap] = `{"data":{"state":"enabling","fingerprint":"` + testVolumeKeyFP + `","replacingKey":"true","backupsChecked":"true"}}`
		}, "kip is replacing the volume encryption key. Run 'kip cluster volume-encryption enable' to finish"},
		"backups not checked": {func(r map[string]string) {
			r["get configmap "+VolumeEncryptionConfigMap] = `{"data":{"state":"enabling","fingerprint":"` + testVolumeKeyFP + `"}}`
		}, "has not checked the backup schedules"},
		"record in an unknown state": {func(r map[string]string) {
			r["get configmap "+VolumeEncryptionConfigMap] = `{"data":{"state":"off","fingerprint":"` + testVolumeKeyFP + `","backupsChecked":"true"}}`
		}, "is not in the form kip writes"},
		"Secret malformed": {func(r map[string]string) {
			b, _ := json.Marshal(keySecret("not-a-key"))
			r["get secret "+VolumeKeySecret] = string(b)
		}, "does not hold the recorded key. Save what it holds with 'kip cluster volume-encryption key export --to <saved>', then restore the recorded key with 'kip cluster volume-encryption key import --from <file> --displaced <saved>'"},
		"unfinished Longhorn upgrade": {func(r map[string]string) {
			r["get configmap "+LonghornHopRecordName] = "v1.12.2\tv1.13.0\t2026-11-09T10:00:00Z\t\t"
		}, "A Longhorn upgrade is unfinished"},
		"pin policy missing": {func(r map[string]string) {
			r["get validatingadmissionpolicy "+shareManagerPinPolicyName] = ""
		}, "ValidatingAdmissionPolicy kipper-longhorn-share-manager-pin is missing"},
		"Secret without its backup label": {func(r map[string]string) {
			secret := keySecret(testVolumeKey)
			delete(secret["metadata"].(map[string]any), "labels")
			b, _ := json.Marshal(secret)
			r["get secret "+VolumeKeySecret] = string(b)
		}, "lacks its backup exclusion label or keeps a copy of the key in its last-applied annotation"},
		"Secret with a last-applied copy": {func(r map[string]string) {
			b, _ := json.Marshal(withLastApplied(keySecret(testVolumeKey)))
			r["get secret "+VolumeKeySecret] = string(b)
		}, "lacks its backup exclusion label or keeps a copy of the key in its last-applied annotation"},
		"record without a key": {func(r map[string]string) {
			r["get configmap "+VolumeEncryptionConfigMap] = `{"data":{"state":"on","backupsChecked":"true"}}`
		}, "is not in the form kip writes"},
		"Secret missing": {func(r map[string]string) { r["get secret "+VolumeKeySecret] = "" }, "is missing. Restore it with 'kip cluster volume-encryption key import"},
		"Secret holds another key": {func(r map[string]string) {
			b, _ := json.Marshal(keySecret(otherVolumeKey))
			r["get secret "+VolumeKeySecret] = string(b)
		}, "--displaced <saved>'"},
		"Secret holds the recorded key with other settings": {func(r map[string]string) {
			secret := keySecret(testVolumeKey)
			secret["data"].(map[string]any)["CRYPTO_KEY_SIZE"] = b64("256")
			b, _ := json.Marshal(secret)
			r["get secret "+VolumeKeySecret] = string(b)
		}, "holds the recorded key with settings other than kip writes. Rewrite it with 'kip cluster volume-encryption key import --from <file>', then run this command again"},
		"Secret holds no key": {func(r map[string]string) {
			b, _ := json.Marshal(keySecret(""))
			r["get secret "+VolumeKeySecret] = string(b)
		}, "the key Secret longhorn-system/longhorn-crypto holds no key. Restore it with 'kip cluster volume-encryption key import --from <file>'. Then run this command again"},
		"Secret holds the recorded key with other settings, never exported": {func(r map[string]string) {
			r["get configmap "+VolumeEncryptionConfigMap] = `{"data":{"state":"on","fingerprint":"` + testVolumeKeyFP + `","backupsChecked":"true"}}`
			secret := keySecret(testVolumeKey)
			secret["data"].(map[string]any)["CRYPTO_KEY_SIZE"] = b64("256")
			b, _ := json.Marshal(secret)
			r["get secret "+VolumeKeySecret] = string(b)
		}, "Save the key with 'kip cluster volume-encryption key export --to <file>' first, then rewrite the Secret"},
		"old Longhorn": {func(r map[string]string) {
			r["current-longhorn-version"] = "v1.12.1"
			r["get daemonset longhorn-manager"] = "longhornio/longhorn-manager:v1.12.1"
		}, "needs Longhorn v1.12.2 or later"},
		"CSI plugin rolling out": {func(r map[string]string) {
			r["get daemonset longhorn-csi-plugin"] = "8\t7\t2\t1\t1\tlonghornio/longhorn-manager:v1.12.2"
		}, "has not finished rolling out"},
		"pin binding missing": {func(r map[string]string) {
			r["get validatingadmissionpolicybinding "+shareManagerPinPolicyName] = ""
		}, "kipper-longhorn-share-manager-pin"},
		"pin binding names another policy": {func(r map[string]string) {
			r["get validatingadmissionpolicybinding "+shareManagerPinPolicyName] = "some-other-policy\t[\"Deny\"]"
		}, "kipper-longhorn-share-manager-pin"},
		"pin binding only warns": {func(r map[string]string) {
			r["get validatingadmissionpolicybinding "+shareManagerPinPolicyName] = shareManagerPinPolicyName + "\t[\"Warn\"]"
		}, "kipper-longhorn-share-manager-pin"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h := encryptedHost(t, c.edit)
			_, err := PinSingleCopiesToServer(h)
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.want)
			assert.NotContains(t, err.Error(), testVolumeKey)
			assert.NotContains(t, err.Error(), otherVolumeKey)
			assert.Empty(t, h.ranWith("kind: StorageClass"), "no class is rendered")
			assert.Empty(t, h.ranWith("delete storageclass"), "no class is removed")
		})
	}
}

func TestClassesAreNotRenderedUnlessThePinIsEnforced(t *testing.T) {
	cases := map[string]struct {
		edit func(c *pinCluster)
		want string
	}{
		"policy gained a match condition": {func(c *pinCluster) {
			c.livePolicy["matchConditions"] = append(c.livePolicy["matchConditions"].([]any), map[string]any{"name": "skip", "expression": "false"})
		}, "ValidatingAdmissionPolicy kipper-longhorn-share-manager-pin differs from the one kip ships"},
		"binding gained a selector": {func(c *pinCluster) {
			c.liveBinding["matchResources"] = map[string]any{"objectSelector": map[string]any{"matchLabels": map[string]any{"never": "true"}}}
		}, "ValidatingAdmissionPolicyBinding kipper-longhorn-share-manager-pin differs from the one kip ships"},
		"unpinned pod admitted": {func(c *pinCluster) { c.unpinnedAdmitted = true }, "is not enforcing the server node requirement"},
		"pinned pod refused":    {func(c *pinCluster) { c.pinnedRefused = "denied" }, "refused a share-manager pod that selects a server node"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h := encryptedHost(t, nil)
			c.edit(h.pin)
			_, err := PinSingleCopiesToServer(h)
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.want)
			assert.Empty(t, h.ranWith("kind: StorageClass"), "no class is rendered")
			assert.Empty(t, h.ranWith("delete storageclass"), "no class is removed")
		})
	}
}

func TestADriftedPinPointsAtEnable(t *testing.T) {
	h := encryptedHost(t, nil)
	h.pin.livePolicy["failurePolicy"] = "Ignore"
	_, err := PinSingleCopiesToServer(h)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Run 'kip cluster volume-encryption enable' to restore it")
}

func TestEncryptedStorageWithoutARecordStopsTheRender(t *testing.T) {
	for name, reply := range map[string][2]string{
		"encrypted class":             {"get storageclasses", "longhorn-single\ttrue\nlonghorn\t\n"},
		"encrypted class, True":       {"get storageclasses", "longhorn-replicated\tTrue\n"},
		"encrypted class, 1":          {"get storageclasses", "longhorn-single\t1\n"},
		"encrypted class, unparsable": {"get storageclasses", "longhorn-single\tyes\n"},
		"encrypted volume":            {"get volumes.longhorn.io", "pvc-1\ttrue\npvc-2\tfalse\n"},
	} {
		t.Run(name, func(t *testing.T) {
			h := pinHost(map[string]string{reply[0]: reply[1]})
			_, err := PinSingleCopiesToServer(h)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "ConfigMap kipper-system/volume-encryption")
			assert.Contains(t, err.Error(), "Leave Secret longhorn-system/longhorn-crypto in place")
			assert.Contains(t, err.Error(), "run 'kip cluster volume-encryption enable' to record the key it holds")
			assert.Empty(t, h.ranWith("kind: StorageClass"))
			assert.Empty(t, h.ranWith("delete storageclass"))
		})
	}
}

func TestAnEncryptedClassIsNeverReplacedByAPlaintextOne(t *testing.T) {
	for _, value := range []string{"true", "True", "1", "t", "yes"} {
		encrypted := `{"kind":"StorageClass","metadata":{"name":"longhorn-single"},"provisioner":"driver.longhorn.io","parameters":{"numberOfReplicas":"1","nodeSelector":"kipper-server","encrypted":"` + value + `"}}`
		h := pinHost(map[string]string{"get storageclass longhorn-single": encrypted})
		err := ensureClass(h, singleCopyClass, classManifest(singleCopyClass, singleCopyClassParameters), classCurrent(singleCopyClassCurrent, false), nil, pinWait)
		require.Error(t, err, value)
		assert.Contains(t, err.Error(), "encrypts new volumes", value)
		assert.Empty(t, h.ranWith("delete storageclass"), value)
		assert.Empty(t, h.ranWith("kind: StorageClass"), value)
	}
}

func TestAClassKipCannotReadIsLeftAlone(t *testing.T) {
	h := pinHost(map[string]string{"get storageclass longhorn-single": "not json"})
	err := ensureClass(h, singleCopyClass, classManifest(singleCopyClass, singleCopyClassParameters), classCurrent(singleCopyClassCurrent, false), nil, pinWait)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading the longhorn-single StorageClass")
	assert.Empty(t, h.ranWith("delete storageclass"))
}

func TestCurrentEncryptedClassesAreLeftAlone(t *testing.T) {
	current := func(name string, params map[string]string) string {
		b, err := json.Marshal(map[string]any{"kind": "StorageClass", "metadata": map[string]any{"name": name}, "provisioner": "driver.longhorn.io", "parameters": withEncryption(params, true)})
		require.NoError(t, err)
		return string(b)
	}
	h := encryptedHost(t, func(r map[string]string) {
		r["get storageclass longhorn-single"] = current("longhorn-single", singleCopyClassParameters)
		r["get storageclass longhorn-replicated"] = current("longhorn-replicated", replicatedClassParameters)
	})
	_, err := PinSingleCopiesToServer(h)
	require.NoError(t, err)
	assert.Empty(t, h.ranWith("delete storageclass"))
	assert.Empty(t, h.ranWith("kind: StorageClass"))
}

func TestAPlaintextClassIsNotReplacedWhileAClaimOnItIsPending(t *testing.T) {
	h := encryptedHost(t, func(r map[string]string) {
		r["get pvc -A"] = "shop/db-data\tlonghorn-single\nother/cache\tlocal-path\n"
	})
	_, err := PinSingleCopiesToServer(h)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "shop/db-data is Pending")
	assert.NotContains(t, err.Error(), "other/cache")
	assert.Empty(t, h.ranWith("delete storageclass longhorn-single"))
}

func TestAFailedPendingClaimReadStopsTheReplacement(t *testing.T) {
	h := encryptedHost(t, nil)
	h.failures = map[string]string{"get pvc -A": ""}
	_, err := PinSingleCopiesToServer(h)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading the Pending volume claims")
	assert.Empty(t, h.ranWith("delete storageclass"))
}

func TestAMissingClassIsCreatedEncryptedDespitePendingClaims(t *testing.T) {
	h := encryptedHost(t, func(r map[string]string) {
		r["get storageclass longhorn-single"] = ""
		r["get storageclass longhorn-replicated"] = ""
		r["get pvc -A"] = "shop/db-data\tlonghorn-single\n"
	})
	_, err := PinSingleCopiesToServer(h)
	require.NoError(t, err)
	assert.Len(t, h.ranWith(`encrypted: "true"`), 2)
}

func TestAFailedEncryptedCreateNeverPutsThePlaintextClassBack(t *testing.T) {
	h := encryptedHost(t, nil)
	h.failures = map[string]string{`encrypted: "true"`: "denied"}
	_, err := PinSingleCopiesToServer(h)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "new volumes using it stay Pending")
	assert.NotContains(t, err.Error(), "previous class was restored")
	for _, c := range h.commands {
		assert.False(t, strings.Contains(c, "kubectl apply") && !strings.Contains(c, `encrypted: "true"`), "only the encrypted class is applied: %s", c)
	}
}

func TestAPlaintextClassWithALeftoverEncryptionParameterIsRenderedClean(t *testing.T) {
	leftover := `{"kind":"StorageClass","metadata":{"name":"longhorn-single"},"provisioner":"driver.longhorn.io","parameters":{"numberOfReplicas":"1","nodeSelector":"kipper-server","csi.storage.k8s.io/node-stage-secret-name":"longhorn-crypto"}}`
	h := pinHost(map[string]string{"get storageclass longhorn-single": leftover})
	_, err := PinSingleCopiesToServer(h)
	require.NoError(t, err)
	assert.Len(t, h.ranWith("delete storageclass longhorn-single"), 1)
	created := h.ranWith("name: longhorn-single")
	require.Len(t, created, 1)
	assert.NotContains(t, created[0], "secret")
}

func TestAnOutdatedEncryptedClassIsReplacedDespitePendingClaims(t *testing.T) {
	outdated := `{"kind":"StorageClass","metadata":{"name":"longhorn-single"},"provisioner":"driver.longhorn.io","parameters":{"numberOfReplicas":"1","nodeSelector":"kipper-server","encrypted":"true"}}`
	h := encryptedHost(t, func(r map[string]string) {
		r["get storageclass longhorn-single"] = outdated
		r["get pvc -A"] = "shop/db-data\tlonghorn-single\n"
	})
	_, err := PinSingleCopiesToServer(h)
	require.NoError(t, err)
	assert.Len(t, h.ranWith("delete storageclass longhorn-single"), 1)
}

func TestEncryptsVolumesReadsTheParameterAsLonghornDoes(t *testing.T) {
	for value, want := range map[string]bool{
		"": false, "false": false, "0": false, "False": false, "f": false,
		"true": true, "True": true, "1": true, "t": true, "yes": true, "on": true,
	} {
		assert.Equal(t, want, EncryptsVolumes(value), value)
	}
}

func TestAPlaintextReplicatedClassIsNotReplacedWhileAClaimOnItIsPending(t *testing.T) {
	h := encryptedHost(t, func(r map[string]string) {
		r["get storageclass longhorn-single"] = ""
		r["get pvc -A"] = "shop/files\tlonghorn-replicated\n"
	})
	_, err := PinSingleCopiesToServer(h)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the longhorn-replicated StorageClass")
	assert.Contains(t, err.Error(), "shop/files is Pending")
	assert.Empty(t, h.ranWith("delete storageclass longhorn-replicated"))
}

func TestCurrentEncryptedClassesNeedNoGate(t *testing.T) {
	current := func(name string, params map[string]string) string {
		b, err := json.Marshal(map[string]any{"kind": "StorageClass", "metadata": map[string]any{"name": name}, "provisioner": "driver.longhorn.io", "parameters": withEncryption(params, true)})
		require.NoError(t, err)
		return string(b)
	}
	// A worker that is down leaves the CSI plugin short of available pods.
	h := encryptedHost(t, func(r map[string]string) {
		r["get storageclass longhorn-single"] = current("longhorn-single", singleCopyClassParameters)
		r["get storageclass longhorn-replicated"] = current("longhorn-replicated", replicatedClassParameters)
		r["get daemonset longhorn-csi-plugin"] = "7\t7\t2\t2\t1\tlonghornio/longhorn-manager:v1.12.2"
		r["get configmap "+VolumeEncryptionConfigMap] = `{"data":{"state":"on","fingerprint":"` + testVolumeKeyFP + `","replacingKey":"true"}}`
	})
	_, err := PinSingleCopiesToServer(h)
	require.NoError(t, err)
	assert.Empty(t, h.ranWith("get secret "+VolumeKeySecret), "no gate ran")
	assert.Empty(t, h.ranWith("get daemonset longhorn-csi-plugin"), "no gate ran")
}

func TestTheGatesRunOnceForBothClasses(t *testing.T) {
	h := encryptedHost(t, nil)
	_, err := PinSingleCopiesToServer(h)
	require.NoError(t, err)
	assert.Len(t, h.ranWith("get secret "+VolumeKeySecret), 1)
}

func TestAMissingKeyThatWasNeverExportedNamesEnable(t *testing.T) {
	h := encryptedHost(t, func(r map[string]string) {
		r["get secret "+VolumeKeySecret] = ""
		r["get configmap "+VolumeEncryptionConfigMap] = `{"data":{"state":"on","fingerprint":"` + testVolumeKeyFP + `","backupsChecked":"true"}}`
	})
	_, err := PinSingleCopiesToServer(h)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "If no encrypted volume exists, 'kip cluster volume-encryption enable' creates a new key instead. Then run this command again")
}

func TestAMissingClassIsNotCreatedWhileAGateFails(t *testing.T) {
	h := encryptedHost(t, func(r map[string]string) {
		r["get storageclass longhorn-single"] = ""
		r["get storageclass longhorn-replicated"] = ""
		r["get validatingadmissionpolicybinding "+shareManagerPinPolicyName] = ""
	})
	_, err := PinSingleCopiesToServer(h)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kipper-longhorn-share-manager-pin")
	assert.Empty(t, h.ranWith("kind: StorageClass"))
}

func TestEncryptedLonghornVolumesNameEachEncryptedVolumeByItsClaim(t *testing.T) {
	h := pinHost(map[string]string{"get volumes.longhorn.io": "Warning: a deprecated field\n" +
		"pvc-1\ttrue\tshop\tdata-db-0\t\tattached\n" +
		"pvc-2\tfalse\tshop\tcache\t\tattached\n" +
		"pvc-3\ttrue\t\t\t\tdetached\n" +
		"pvc-4\ttrue\tshop\told-0\t2026-11-01T00:00:00Z\tdetached\n"})
	volumes, err := encryptedLonghornVolumes(h)
	require.NoError(t, err)
	assert.Equal(t, []EncryptedVolume{
		{Name: "pvc-3"},
		{Name: "pvc-4", Namespace: "shop", Claim: "old-0", ClaimDeleted: true},
		{Name: "pvc-1", Namespace: "shop", Claim: "data-db-0", Attached: true},
	}, volumes)
	assert.Equal(t, "pvc-3 (no claim)", volumes[0].String())
	assert.Equal(t, "pvc-4 (claim shop/old-0 deleted)", volumes[1].String())
	assert.Equal(t, "shop/data-db-0", volumes[2].String())
	require.Len(t, h.ranWith("get volumes.longhorn.io"), 1)
	assert.Contains(t, h.ranWith("get volumes.longhorn.io")[0], "--request-timeout=30s")
}

func TestEncryptedLonghornVolumesReportAFailedRead(t *testing.T) {
	h := pinHost(nil)
	h.failures = map[string]string{"get volumes.longhorn.io": "the server is unavailable"}
	volumes, err := encryptedLonghornVolumes(h)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading the Longhorn volumes")
	assert.Nil(t, volumes)
}

func TestTheSettingOnWithoutARecordStopsTheRender(t *testing.T) {
	h := pinHost(map[string]string{"get platformconfig platform": "Warning: a deprecated field\nsetting=on"})
	_, err := PinSingleCopiesToServer(h)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "spec.volumeEncryption is on, but ConfigMap kipper-system/volume-encryption")
	assert.Contains(t, err.Error(), "kip cluster volume-encryption enable")
	assert.Empty(t, h.ranWith("kind: StorageClass"), "no class is rendered")
	assert.Empty(t, h.ranWith("delete storageclass"), "no class is removed")
	require.NotEmpty(t, h.ranWith("get platformconfig platform"))
	assert.Contains(t, h.ranWith("get platformconfig platform")[0], "--request-timeout=30s")
}

func TestASettingThatIsNotOnLeavesThePlaintextRenderAlone(t *testing.T) {
	for name, reply := range map[string]string{
		"off":               "setting=off",
		"unset":             "setting=",
		"no PlatformConfig": "",
	} {
		t.Run(name, func(t *testing.T) {
			h := pinHost(map[string]string{"get platformconfig platform": reply})
			_, err := PinSingleCopiesToServer(h)
			require.NoError(t, err)
		})
	}
}

func TestAnUnservedPlatformConfigCountsAsUnset(t *testing.T) {
	h := pinHost(nil)
	h.failures = map[string]string{"get platformconfig platform": `error: the server doesn't have a resource type "platformconfig"`}
	_, err := PinSingleCopiesToServer(h)
	require.NoError(t, err)
}

func TestAFailedSettingReadStopsTheRender(t *testing.T) {
	h := pinHost(nil)
	h.failures = map[string]string{"get platformconfig platform": "the server is unavailable"}
	_, err := PinSingleCopiesToServer(h)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading spec.volumeEncryption")
	assert.Empty(t, h.ranWith("kind: StorageClass"))
	assert.Empty(t, h.ranWith("delete storageclass"))
}
