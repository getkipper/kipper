package installer

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/getkipper/kipper/controller/pkg/platform"
)

// Versions of kip that read only the "record" key stop before moving or
// rolling back a volume when they encounter an encryption move's record.
func TestMoveRecordIsStoredUnderItsKindsKey(t *testing.T) {
	for kind, key := range map[string]string{"": "record", MoveSourceLonghorn: "encryptionRecord"} {
		host := &routedRunner{}
		rec := MoveRecord{ServiceUID: moveUID, Namespace: moveNS, Service: moveSvc, Step: MoveStopped, SourceKind: kind}
		require.NoError(t, KubectlMoveCluster{Server: host}.SaveRecord("r", rec))
		require.Len(t, host.stdins, 1)
		var cm corev1.ConfigMap
		require.NoError(t, json.Unmarshal([]byte(host.stdins[0]), &cm))
		require.Len(t, cm.Data, 1)
		require.Contains(t, cm.Data, key)

		stored, err := json.Marshal(cm)
		require.NoError(t, err)
		got, err := KubectlMoveCluster{Server: &routedRunner{routes: []route{{contains: "get configmap", out: string(stored)}}}}.ReadRecord("r")
		require.NoError(t, err)
		assert.Equal(t, rec, *got)
	}
}

func TestMoveRecordUnderTheWrongKeyIsRefused(t *testing.T) {
	plain, encrypting := `{"serviceUID":"u"}`, `{"serviceUID":"u","sourceKind":"longhorn"}`
	for name, data := range map[string]map[string]string{
		"encrypting under the plain key": {"record": encrypting},
		"plain under the encrypting key": {"encryptionRecord": plain},
		"both":                           {"record": plain, "encryptionRecord": encrypting},
		"neither":                        {},
	} {
		t.Run(name, func(t *testing.T) {
			stored, err := json.Marshal(corev1.ConfigMap{Data: data, ObjectMeta: metav1.ObjectMeta{Name: "r"}})
			require.NoError(t, err)
			got, err := KubectlMoveCluster{Server: &routedRunner{routes: []route{{contains: "get configmap", out: string(stored)}}}}.ReadRecord("r")
			require.Error(t, err)
			assert.Nil(t, got)
		})
	}
}

func TestKubectlMoveClusterReadsALonghornVolume(t *testing.T) {
	volume := `{"spec":{"encrypted":true,"numberOfReplicas":2},"status":{"state":"detached","actualSize":1234}}`
	replicas := `{"items":[
		{"spec":{"healthyAt":"2026-12-15T10:00:00Z"}},
		{"spec":{"healthyAt":"2026-12-15T10:00:00Z","failedAt":"2026-12-15T11:00:00Z","lastFailedAt":"2026-12-15T11:00:00Z"}},
		{"spec":{}}]}`
	host := &routedRunner{routes: []route{
		{contains: "get volumes.longhorn.io 'pvc-1'", out: volume},
		{contains: "get replicas.longhorn.io -l 'longhornvolume=pvc-1'", out: replicas},
	}}
	got, err := KubectlMoveCluster{Server: host}.ReadVolume("pvc-1")
	require.NoError(t, err)
	assert.Equal(t, &MoveVolume{Encrypted: true, Replicas: 2, HealthyReplicas: 1, ActualBytes: 1234}, got, "a failed and a rebuilding copy do not count")

	missing := &routedRunner{routes: []route{{contains: "volumes.longhorn.io", out: "Error from server (NotFound): not found", err: errors.New("exit 1")}}}
	got, err = KubectlMoveCluster{Server: missing}.ReadVolume("pvc-1")
	require.NoError(t, err)
	assert.Nil(t, got)

	unreadable := &routedRunner{routes: []route{{contains: "volumes.longhorn.io", out: volume}, {contains: "replicas.longhorn.io", err: errors.New("exit 1")}}}
	_, err = KubectlMoveCluster{Server: unreadable}.ReadVolume("pvc-1")
	assert.Error(t, err)
}

func TestKubectlMoveClusterReadsALonghornPersistentVolume(t *testing.T) {
	pv := `{"metadata":{"name":"pvc-1","uid":"u1"},"spec":{"csi":{"driver":"driver.longhorn.io","volumeHandle":"handle-1"},"storageClassName":"longhorn-single"}}`
	got, err := KubectlMoveCluster{Server: &routedRunner{routes: []route{{contains: "get pv", out: pv}}}}.ReadPV("pvc-1")
	require.NoError(t, err)
	assert.Equal(t, "driver.longhorn.io", got.Driver)
	assert.Equal(t, "handle-1", got.Handle)
	assert.Empty(t, got.Path)
}

func TestKubectlMoveClusterReadsTheServicesCopies(t *testing.T) {
	host := &routedRunner{routes: []route{{contains: "services.kipper.run", out: `{"metadata":{"uid":"u"},"spec":{"copies":2}}`}}}
	svc, err := KubectlMoveCluster{Server: host}.ReadService("shop", "db")
	require.NoError(t, err)
	require.NotNil(t, svc.Copies)
	assert.Equal(t, int32(2), *svc.Copies)
}

func TestEncryptionKeyIsUsableOnlyWhenEverythingAgrees(t *testing.T) {
	class := func(provisioner string, params map[string]string) string {
		b, err := json.Marshal(map[string]any{"provisioner": provisioner, "parameters": params})
		require.NoError(t, err)
		return string(b)
	}
	good := class("driver.longhorn.io", encryptedClassParameters)
	exported := func(extra map[string]string) map[string]string {
		rec := onRecord()
		rec["exported"] = "true"
		for k, v := range extra {
			rec[k] = v
		}
		return rec
	}
	for name, tc := range map[string]struct {
		record map[string]string
		secret map[string]any
		class  string
		want   string
	}{
		"encryption off":          {nil, keySecret(testVolumeKey), good, "kip cluster volume-encryption enable"},
		"unfinished enable":       {exported(map[string]string{"state": "enabling"}), keySecret(testVolumeKey), good, "has not finished"},
		"key being replaced":      {exported(map[string]string{"replacingKey": "true"}), keySecret(testVolumeKey), good, "has not finished"},
		"unreadable record":       {map[string]string{"exported": "true"}, keySecret(testVolumeKey), good, "not in the form kip writes"},
		"never exported":          {onRecord(), keySecret(testVolumeKey), good, "never exported"},
		"key missing":             {exported(nil), nil, good, "key import"},
		"another key":             {exported(map[string]string{"fingerprint": "0000000000000000"}), keySecret(testVolumeKey), good, "key import"},
		"key in a backup":         {exported(nil), withLastApplied(keySecret(testVolumeKey)), good, "key import"},
		"class not encrypted":     {exported(nil), keySecret(testVolumeKey), class("driver.longhorn.io", nil), "does not encrypt"},
		"class of another driver": {exported(nil), keySecret(testVolumeKey), class("rancher.io/local-path", encryptedClassParameters), "does not encrypt"},
	} {
		t.Run(name, func(t *testing.T) {
			server := &classAndKeyServer{volumeKeyServer: volumeKeyServer{record: tc.record, secret: tc.secret}, class: tc.class}
			_, err := KubectlMoveCluster{Server: server}.EncryptionKey(platform.LonghornSingleClass)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, err.Error(), testVolumeKey)
		})
	}
	server := &classAndKeyServer{volumeKeyServer: volumeKeyServer{record: exported(nil), secret: keySecret(testVolumeKey)}, class: good}
	fingerprint, err := KubectlMoveCluster{Server: server}.EncryptionKey(platform.LonghornSingleClass)
	require.NoError(t, err)
	assert.Equal(t, testVolumeKeyFP, fingerprint)
	assert.Empty(t, server.applied, "the check writes nothing")
}

// classAndKeyServer adds one StorageClass to volumeKeyServer.
type classAndKeyServer struct {
	volumeKeyServer
	class string
}

func (s *classAndKeyServer) Run(command string) (string, error) {
	if command == "kubectl get storageclass 'longhorn-single' -o json" {
		return s.class, nil
	}
	return s.volumeKeyServer.Run(command)
}

func TestVolumeUsageReadsTheServicesDataClaim(t *testing.T) {
	pod := servicePod("shop", "db", "worker-1", "100m", "128Mi")
	stats := `{"pods":[{"volume":[
		{"usedBytes":1,"inodesUsed":1,"pvcRef":{"namespace":"shop","name":"db-dump"}},
		{"usedBytes":2,"inodesUsed":2,"pvcRef":{"namespace":"other","name":"data-db-0"}},
		{"usedBytes":48021504,"inodesUsed":1304,"pvcRef":{"namespace":"shop","name":"data-db-0"}}]}]}`
	read := func(pod corev1.Pod, stats string, statsErr error) (int64, int64, bool) {
		return KubectlMoveCluster{Server: &routedRunner{routes: []route{
			{contains: "get pods", out: projectedPods(t, pod)},
			{contains: "/api/v1/nodes/worker-1/proxy/stats/summary", out: stats, err: statsErr},
		}}}.VolumeUsage("shop", "db")
	}
	pod.Status.Phase = corev1.PodRunning
	used, entries, found := read(pod, stats, nil)
	assert.True(t, found)
	assert.Equal(t, int64(48021504), used)
	assert.Equal(t, int64(1304), entries)

	_, _, found = read(pod, `{"pods":[{"volume":[{"pvcRef":{"namespace":"shop","name":"data-db-0"}}]}]}`, nil)
	assert.False(t, found, "a pod that just started has no numbers yet")
	_, _, found = read(pod, "", errors.New("exit 1"))
	assert.False(t, found)
	pod.Status.Phase = corev1.PodPending
	_, _, found = read(pod, stats, nil)
	assert.False(t, found)
}

func TestAnnotateClaimNamesTheClaimsUID(t *testing.T) {
	host := &routedRunner{}
	require.NoError(t, KubectlMoveCluster{Server: host}.AnnotateClaim("shop", "data-db-0", "claim-1", map[string]*string{"set": strPtr("v"), "gone": nil}))
	require.Len(t, host.stdins, 1)
	assert.JSONEq(t, `{"metadata":{"uid":"claim-1","annotations":{"set":"v","gone":null}}}`, host.stdins[0])
}

func TestKeptCopiesBelongToTheService(t *testing.T) {
	pv := func(name, uid, state string) string {
		return `{"metadata":{"name":"` + name + `","annotations":{"kipper.run/retained-local-copy-service-uid":"` + uid + `","kipper.run/retained-local-copy-state":"` + state + `"}}}`
	}
	host := &routedRunner{routes: []route{{contains: "kipper.run/retained-local-copy=true", out: `{"items":[` + pv("pvc-a", "u1", "moved") + "," + pv("pvc-b", "u2", "moved") + `]}`}}}
	kept, err := KubectlMoveCluster{Server: host}.KeptCopies("u1")
	require.NoError(t, err)
	assert.Equal(t, []string{"pvc-a"}, kept)
}
