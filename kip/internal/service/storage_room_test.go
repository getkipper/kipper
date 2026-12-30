package service

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/getkipper/kipper/kip/internal/manifest"
)

// A server disk observed in a live cluster: 40424828928 bytes, 30% reserved for
// the default disk and 27917287424 bytes already promised to volumes. Longhorn
// accepts (max - reserved) * 100% - scheduled = 380092826 bytes, about 362Mi.
const (
	liveMaximum   int64 = 40424828928
	liveReserved  int64 = 12127448678
	liveScheduled int64 = 27917287424
)

type testDisk struct {
	name                                    string
	maximum, reserved, scheduled, available int64
	schedulable, reason                     string
	allowScheduling, evictionRequested      bool
	diskType                                string
	replicas                                map[string]int64
}

func roomyDisk(name string, maximum, reserved, scheduled int64) testDisk {
	return testDisk{name: name, maximum: maximum, reserved: reserved, scheduled: scheduled, available: maximum / 2,
		schedulable: "True", allowScheduling: true}
}

type testNode struct {
	name            string
	tags            []string
	ready           string
	schedulable     string
	allowScheduling bool
	disks           []testDisk
}

func longhornNodeObject(n testNode) *unstructured.Unstructured {
	specDisks := map[string]interface{}{}
	statusDisks := map[string]interface{}{}
	for _, d := range n.disks {
		diskType := d.diskType
		if diskType == "" {
			diskType = "filesystem"
		}
		specDisks[d.name] = map[string]interface{}{
			"allowScheduling":   d.allowScheduling,
			"evictionRequested": d.evictionRequested,
			"storageReserved":   d.reserved,
			"diskType":          diskType,
			"path":              "/var/lib/longhorn/",
		}
		statusDisks[d.name] = map[string]interface{}{
			"storageMaximum":   d.maximum,
			"storageScheduled": d.scheduled,
			"storageAvailable": d.available,
			"scheduledReplica": scheduledReplicas(d.replicas),
			"conditions": []interface{}{
				map[string]interface{}{"type": "Ready", "status": "True"},
				map[string]interface{}{"type": "Schedulable", "status": d.schedulable, "reason": d.reason},
			},
		}
	}
	tags := make([]interface{}, len(n.tags))
	for i, t := range n.tags {
		tags[i] = t
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "longhorn.io/v1beta2",
		"kind":       "Node",
		"metadata":   map[string]interface{}{"name": n.name, "namespace": "longhorn-system"},
		"spec":       map[string]interface{}{"allowScheduling": n.allowScheduling, "tags": tags, "disks": specDisks},
		"status": map[string]interface{}{
			"conditions": []interface{}{
				map[string]interface{}{"type": "Ready", "status": n.ready},
				map[string]interface{}{"type": "Schedulable", "status": n.schedulable},
			},
			"diskStatus": statusDisks,
		},
	}}
}

func healthyNode(name string, tags []string, disks ...testDisk) testNode {
	return testNode{name: name, tags: tags, ready: "True", schedulable: "True", allowScheduling: true, disks: disks}
}

func longhornSetting(name, value string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "longhorn.io/v1beta2",
		"kind":       "Setting",
		"metadata":   map[string]interface{}{"name": name, "namespace": "longhorn-system"},
		"value":      value,
	}}
}

func localPlatformConfig() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "kipper.run/v1alpha1",
		"kind":       "PlatformConfig",
		"metadata":   map[string]interface{}{"name": "platform"},
		"spec":       map[string]interface{}{"storage": "local"},
	}}
}

func storageClass(name, provisioner string, params map[string]string) *storagev1.StorageClass {
	return &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Provisioner: provisioner, Parameters: params}
}

// kipperClasses are the classes a Longhorn cluster has: single copies pinned to
// the server and the shared class with three copies on any node.
func kipperClasses() *fake.Clientset {
	return fake.NewSimpleClientset( //nolint:staticcheck
		storageClass("longhorn-single", "driver.longhorn.io", map[string]string{"numberOfReplicas": "1", "nodeSelector": "kipper-server"}),
		storageClass("longhorn", "driver.longhorn.io", map[string]string{"numberOfReplicas": "3"}),
		storageClass("local-path", "rancher.io/local-path", nil),
	)
}

func storageManager(clientset *fake.Clientset, objects ...runtime.Object) *Manager {
	return &Manager{Client: clientset, Dynamic: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{longhornNodeGVR: "NodeList", kubeNodeGVR: "NodeList", manifest.ServiceGVR: "ServiceList", manifest.VolumeGVR: "VolumeList"}, objects...)}
}

func defaultSettings() []runtime.Object {
	return []runtime.Object{
		longhornSetting("storage-over-provisioning-percentage", "100"),
		longhornSetting("storage-minimal-available-percentage", "25"),
	}
}

func longhornCluster(nodes ...testNode) *Manager {
	objects := defaultSettings()
	for _, n := range nodes {
		objects = append(objects, longhornNodeObject(n))
	}
	return storageManager(kipperClasses(), objects...)
}

func postgresVolumes(t *testing.T, storage string) []NewVolume {
	t.Helper()
	volumes, err := ServiceVolumes("default", "db", "postgres", storage, true)
	require.NoError(t, err)
	return volumes
}

func TestStorageRoomRefusesAServiceTheServerDiskCannotSchedule(t *testing.T) {
	mgr := longhornCluster(healthyNode("server-1", []string{"kipper-server"}, roomyDisk("default-disk", liveMaximum, liveReserved, liveScheduled)))

	warning, err := mgr.CheckStorageRoom(context.Background(), postgresVolumes(t, "1Gi"), "--storage")

	require.Error(t, err)
	assert.Empty(t, warning)
	for _, want := range []string{"server-1", "362Mi", "2Gi", "data 1Gi", "dump 1Gi", "kip service delete", "--delete-data", "grow", "--storage"} {
		assert.Contains(t, err.Error(), want)
	}
}

func TestStorageRoomAcceptsAServiceThatFits(t *testing.T) {
	mgr := longhornCluster(healthyNode("server-1", []string{"kipper-server"}, roomyDisk("default-disk", liveMaximum, liveReserved, 0)))

	warning, err := mgr.CheckStorageRoom(context.Background(), postgresVolumes(t, "5Gi"), "--storage")

	require.NoError(t, err)
	assert.Empty(t, warning)
}

// Each volume alone fits in 1.5Gi, both together do not, and Longhorn places
// both on the one server disk.
func TestStorageRoomCountsEveryVolumeTheCommandCreates(t *testing.T) {
	maximum, reserved := gi(10), gi(3)
	scheduled := maximum - reserved - gi(1.5)
	mgr := longhornCluster(healthyNode("server-1", []string{"kipper-server"}, roomyDisk("default-disk", maximum, reserved, scheduled)))

	_, err := mgr.CheckStorageRoom(context.Background(), postgresVolumes(t, "1Gi"), "--storage")
	require.Error(t, err)

	redis, err := ServiceVolumes("default", "cache", "redis", "1Gi", false)
	require.NoError(t, err)
	_, err = mgr.CheckStorageRoom(context.Background(), redis, "--storage")
	require.NoError(t, err)
}

func TestStorageRoomPlacesSingleCopiesOnTheServerOnly(t *testing.T) {
	mgr := longhornCluster(
		healthyNode("server-1", []string{"kipper-server"}, roomyDisk("default-disk", liveMaximum, liveReserved, liveScheduled)),
		healthyNode("worker-1", nil, roomyDisk("default-disk", gi(500), gi(150), 0)),
	)

	_, err := mgr.CheckStorageRoom(context.Background(), postgresVolumes(t, "1Gi"), "--storage")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "server-1")
	assert.NotContains(t, err.Error(), "worker-1")
}

// New shared volumes keep one copy on the server, like every other volume
// whose copies are unset or 1.
func TestStorageRoomPlacesASharedVolumeOnTheServer(t *testing.T) {
	mgr := longhornCluster(
		healthyNode("server-1", []string{"kipper-server"}, roomyDisk("default-disk", gi(40), gi(12), gi(27))),
		healthyNode("worker-1", nil, roomyDisk("default-disk", gi(500), gi(150), 0)),
	)

	_, err := mgr.CheckStorageRoom(context.Background(), []NewVolume{{Name: "uploads", Shared: true, Bytes: gi(5)}}, "--size")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "server-1", "a roomy worker does not take a single copy")
	assert.Contains(t, err.Error(), "--size")
}

// A volume with two copies needs room on a node that can hold copies.
func TestStorageRoomPlacesTwoCopiesOnReplicaNodes(t *testing.T) {
	mgr := storageManager(fake.NewSimpleClientset( //nolint:staticcheck
		storageClass("longhorn-single", "driver.longhorn.io", map[string]string{"numberOfReplicas": "1", "nodeSelector": "kipper-server"}),
		storageClass("longhorn-replicated", "driver.longhorn.io", map[string]string{"numberOfReplicas": "2", "nodeSelector": "kipper-replica"}),
	), append(defaultSettings(),
		longhornNodeObject(healthyNode("server-1", []string{"kipper-server", "kipper-replica"}, roomyDisk("default-disk", gi(40), gi(12), gi(27)))),
		longhornNodeObject(healthyNode("worker-1", []string{"kipper-replica"}, roomyDisk("default-disk", gi(40), gi(12), gi(26)))),
		longhornNodeObject(healthyNode("worker-2", nil, roomyDisk("default-disk", gi(500), gi(150), 0))),
	)...)

	_, err := mgr.CheckStorageRoom(context.Background(), []NewVolume{{Name: "data", Bytes: gi(5), Copies: 2}}, "--storage")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "nodes that can hold copies")
	assert.Contains(t, err.Error(), "worker-1", "names the replica node with the most room")
}

// Each of the two copies needs room on its own node.
func TestStorageRoomNeedsRoomForTheSecondCopyOnAnotherNode(t *testing.T) {
	mgr := storageManager(fake.NewSimpleClientset( //nolint:staticcheck
		storageClass("longhorn-single", "driver.longhorn.io", map[string]string{"numberOfReplicas": "1", "nodeSelector": "kipper-server"}),
		storageClass("longhorn-replicated", "driver.longhorn.io", map[string]string{"numberOfReplicas": "2", "nodeSelector": "kipper-replica"}),
	), append(defaultSettings(),
		longhornNodeObject(healthyNode("server-1", []string{"kipper-server", "kipper-replica"}, roomyDisk("default-disk", gi(200), gi(12), 0))),
		longhornNodeObject(healthyNode("worker-1", []string{"kipper-replica"}, roomyDisk("default-disk", gi(40), gi(12), gi(20)))),
	)...)

	_, err := mgr.CheckStorageRoom(context.Background(), []NewVolume{{Name: "data", Bytes: gi(20), Copies: 2}}, "--storage")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "second copy")
	assert.Contains(t, err.Error(), "worker-1")
	assert.Contains(t, err.Error(), "--storage")

	_, err = mgr.CheckStorageRoom(context.Background(), []NewVolume{{Name: "data", Bytes: gi(5), Copies: 2}}, "--storage")
	require.NoError(t, err, "both nodes have room for a 5Gi copy")
}

// A second node that can hold copies but has no disk that takes one leaves the
// second copy nowhere to go.
func TestStorageRoomNeedsADiskForTheSecondCopy(t *testing.T) {
	closed := roomyDisk("default-disk", gi(40), gi(12), 0)
	closed.allowScheduling = false
	mgr := storageManager(fake.NewSimpleClientset( //nolint:staticcheck
		storageClass("longhorn-single", "driver.longhorn.io", map[string]string{"numberOfReplicas": "1", "nodeSelector": "kipper-server"}),
		storageClass("longhorn-replicated", "driver.longhorn.io", map[string]string{"numberOfReplicas": "2", "nodeSelector": "kipper-replica"}),
	), append(defaultSettings(),
		longhornNodeObject(healthyNode("server-1", []string{"kipper-server", "kipper-replica"}, roomyDisk("default-disk", gi(200), gi(12), 0))),
		longhornNodeObject(healthyNode("worker-1", []string{"kipper-replica"}, closed)),
	)...)

	_, err := mgr.CheckStorageRoom(context.Background(), []NewVolume{{Name: "data", Bytes: gi(5), Copies: 2}}, "--storage")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "second copy")
	assert.Contains(t, err.Error(), "no other node that can hold copies has a disk")
}

// A disk at or under the minimal-available share takes nothing, however little
// is scheduled on it.
func TestStorageRoomHonorsTheMinimalAvailableSetting(t *testing.T) {
	disk := roomyDisk("default-disk", gi(40), gi(12), 0)
	disk.available = gi(10)
	disk.schedulable, disk.reason = "False", "DiskPressure"
	mgr := longhornCluster(healthyNode("server-1", []string{"kipper-server"}, disk))

	_, err := mgr.CheckStorageRoom(context.Background(), postgresVolumes(t, "1Gi"), "--storage")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "0Mi")
}

func TestStorageRoomHonorsOverProvisioning(t *testing.T) {
	objects := []runtime.Object{
		longhornSetting("storage-over-provisioning-percentage", "200"),
		longhornSetting("storage-minimal-available-percentage", "25"),
		longhornNodeObject(healthyNode("server-1", []string{"kipper-server"}, roomyDisk("default-disk", liveMaximum, liveReserved, liveScheduled))),
	}
	mgr := storageManager(kipperClasses(), objects...)

	_, err := mgr.CheckStorageRoom(context.Background(), postgresVolumes(t, "5Gi"), "--storage")

	require.NoError(t, err, "twice the 26.3Gi left after the reserve, minus what is scheduled, leaves room for two 5Gi volumes")
}

func TestStorageRoomUsesAnyDiskOnTheServer(t *testing.T) {
	mgr := longhornCluster(healthyNode("server-1", []string{"kipper-server"},
		roomyDisk("default-disk", liveMaximum, liveReserved, liveScheduled),
		roomyDisk("extra-disk", gi(100), 0, 0),
	))

	_, err := mgr.CheckStorageRoom(context.Background(), postgresVolumes(t, "5Gi"), "--storage")

	require.NoError(t, err)
}

func TestStorageRoomSkipsClustersOnLocalStorage(t *testing.T) {
	mgr := storageManager(kipperClasses(), localPlatformConfig())

	warning, err := mgr.CheckStorageRoom(context.Background(), postgresVolumes(t, "1Gi"), "--storage")

	require.NoError(t, err)
	assert.Empty(t, warning)
}

func TestStorageRoomWarnsWhenLonghornCannotBeRead(t *testing.T) {
	mgr := longhornCluster(healthyNode("server-1", []string{"kipper-server"}, roomyDisk("default-disk", liveMaximum, liveReserved, liveScheduled)))
	mgr.Dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("nodes.longhorn.io is forbidden")
	})

	warning, err := mgr.CheckStorageRoom(context.Background(), postgresVolumes(t, "1Gi"), "--storage")

	require.NoError(t, err)
	assert.Contains(t, warning, "forbidden")
}

func TestStorageRoomSaysNothingToAUserWhoMayNotReadLonghorn(t *testing.T) {
	forbidden := func(resource string) k8stesting.ReactionFunc {
		return func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: resource}, "", fmt.Errorf("user cannot read it"))
		}
	}
	t.Run("storage classes", func(t *testing.T) {
		clientset := kipperClasses()
		clientset.PrependReactor("get", "storageclasses", forbidden("storageclasses"))
		mgr := storageManager(clientset, defaultSettings()...)

		warning, err := mgr.CheckStorageRoom(context.Background(), postgresVolumes(t, "1Gi"), "--storage")

		require.NoError(t, err)
		assert.Empty(t, warning)
	})
	t.Run("longhorn nodes", func(t *testing.T) {
		mgr := longhornCluster(healthyNode("server-1", []string{"kipper-server"}, roomyDisk("default-disk", liveMaximum, liveReserved, liveScheduled)))
		mgr.Dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("list", "nodes", forbidden("nodes"))

		warning, err := mgr.CheckStorageRoom(context.Background(), postgresVolumes(t, "1Gi"), "--storage")

		require.NoError(t, err)
		assert.Empty(t, warning)
	})
	t.Run("longhorn settings", func(t *testing.T) {
		mgr := longhornCluster(healthyNode("server-1", []string{"kipper-server"}, roomyDisk("default-disk", liveMaximum, liveReserved, liveScheduled)))
		mgr.Dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("get", "settings", forbidden("settings"))

		warning, err := mgr.CheckStorageRoom(context.Background(), postgresVolumes(t, "1Gi"), "--storage")

		require.NoError(t, err)
		assert.Empty(t, warning)
	})
}

func TestStorageRoomWarnsWhenASettingIsMissing(t *testing.T) {
	mgr := storageManager(kipperClasses(), longhornNodeObject(healthyNode("server-1", []string{"kipper-server"}, roomyDisk("default-disk", liveMaximum, liveReserved, liveScheduled))))

	warning, err := mgr.CheckStorageRoom(context.Background(), postgresVolumes(t, "1Gi"), "--storage")

	require.NoError(t, err)
	assert.Contains(t, warning, "storage-over-provisioning-percentage")
}

// A down or cordoned server prevents placement, so the check warns and allows
// the command to proceed. Only a definite capacity shortage causes refusal.
func TestStorageRoomWarnsWhenNoNodeIsTakingReplicas(t *testing.T) {
	notReady := healthyNode("server-1", []string{"kipper-server"}, roomyDisk("default-disk", liveMaximum, liveReserved, liveScheduled))
	notReady.ready = "False"
	diskDown := roomyDisk("default-disk", liveMaximum, liveReserved, liveScheduled)
	diskDown.schedulable, diskDown.reason = "False", "DiskNotReady"
	cordoned := healthyNode("server-1", []string{"kipper-server"}, roomyDisk("default-disk", liveMaximum, liveReserved, liveScheduled))
	cordoned.schedulable = "False"
	noScheduling := healthyNode("server-1", []string{"kipper-server"}, roomyDisk("default-disk", liveMaximum, liveReserved, liveScheduled))
	noScheduling.allowScheduling = false
	evicting := roomyDisk("default-disk", liveMaximum, liveReserved, liveScheduled)
	evicting.evictionRequested = true
	blockDisk := roomyDisk("default-disk", liveMaximum, liveReserved, liveScheduled)
	blockDisk.diskType = "block"
	untagged := healthyNode("server-1", nil, roomyDisk("default-disk", liveMaximum, liveReserved, liveScheduled))

	for name, node := range map[string]testNode{
		"node not ready":           notReady,
		"disk not ready":           healthyNode("server-1", []string{"kipper-server"}, diskDown),
		"node cordoned":            cordoned,
		"node scheduling disabled": noScheduling,
		"disk evicting":            healthyNode("server-1", []string{"kipper-server"}, evicting),
		"block disk":               healthyNode("server-1", []string{"kipper-server"}, blockDisk),
		"server not tagged":        untagged,
	} {
		t.Run(name, func(t *testing.T) {
			mgr := longhornCluster(node)

			warning, err := mgr.CheckStorageRoom(context.Background(), postgresVolumes(t, "1Gi"), "--storage")

			require.NoError(t, err)
			assert.Contains(t, warning, "longhorn-single")
		})
	}
}

func TestServiceVolumesListsWhatAServiceCreates(t *testing.T) {
	volumes, err := ServiceVolumes("shop", "db", "postgres", "", true)
	require.NoError(t, err)
	assert.Equal(t, []NewVolume{
		{Name: "data", Bytes: gi(1), Namespace: "shop", Claim: "data-db-0"},
		{Name: "dump", Bytes: gi(1), Namespace: "shop", Claim: "db-dump"},
	}, volumes)

	volumes, err = ServiceVolumes("shop", "db", "postgres", "2Gi", false)
	require.NoError(t, err)
	assert.Equal(t, []NewVolume{{Name: "data", Bytes: gi(2), Namespace: "shop", Claim: "data-db-0"}}, volumes)

	volumes, err = ServiceVolumes("shop", "files", "minio", "", false)
	require.NoError(t, err)
	assert.Equal(t, []NewVolume{{Name: "data", Bytes: gi(1), Namespace: "shop", Claim: "data-files-0"}}, volumes, "the Service CRD's default, whatever the type")

	assert.Equal(t, NewVolume{Name: "uploads", Shared: true, Bytes: gi(2), Namespace: "shop", Claim: "shared-uploads"}, SharedVolume("shop", "uploads", gi(2)))

	_, err = ServiceVolumes("shop", "cache", "redis", "lots", false)
	require.Error(t, err)
}

func TestServerStorageRoomReportsTheServersBestDisk(t *testing.T) {
	mgr := longhornCluster(
		healthyNode("server-1", []string{"kipper-server"}, roomyDisk("default-disk", liveMaximum, liveReserved, liveScheduled)),
		healthyNode("worker-1", nil, roomyDisk("default-disk", gi(500), gi(150), 0)),
	)

	room, err := mgr.ServerStorageRoom(context.Background())

	require.NoError(t, err)
	assert.Equal(t, "server-1", room.Node)
	assert.Equal(t, liveMaximum-liveReserved-liveScheduled, room.Bytes)
}

func TestServerStorageRoomIsAnErrorWithoutLonghorn(t *testing.T) {
	_, err := storageManager(kipperClasses(), localPlatformConfig()).ServerStorageRoom(context.Background())
	require.Error(t, err)
}

func sizedServiceCR(name, serviceType, storage string, consistentBackups bool) *unstructured.Unstructured {
	spec := map[string]interface{}{"type": serviceType}
	if storage != "" {
		spec["storage"] = storage
	}
	if consistentBackups {
		spec["consistentBackups"] = true
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "kipper.run/v1alpha1",
		"kind":       "Service",
		"metadata":   map[string]interface{}{"name": name, "namespace": "default"},
		"spec":       spec,
	}}
}

func TestDumpVolumeIsWhatTurningOnConsistentBackupsCreates(t *testing.T) {
	mgr := storageManager(kipperClasses(),
		sizedServiceCR("db", "postgres", "2Gi", false),
		sizedServiceCR("defaulted", "postgres", "", false),
		sizedServiceCR("dumping", "postgres", "2Gi", true),
		sizedServiceCR("cache", "redis", "1Gi", false),
		sizedServiceCR("orders", "mysql", "3Gi", false),
	)
	ctx := context.Background()

	orders, err := mgr.DumpVolume(ctx, "default", "orders", "")
	require.NoError(t, err)
	assert.Equal(t, []NewVolume{{Name: "dump", Bytes: gi(3), Namespace: "default", Claim: "orders-dump"}}, orders)

	volumes, err := mgr.DumpVolume(ctx, "default", "db", "")
	require.NoError(t, err)
	assert.Equal(t, []NewVolume{{Name: "dump", Bytes: gi(2), Namespace: "default", Claim: "db-dump"}}, volumes)

	volumes, err = mgr.DumpVolume(ctx, "default", "db", "8Gi")
	require.NoError(t, err)
	assert.Equal(t, []NewVolume{{Name: "dump", Bytes: gi(8), Namespace: "default", Claim: "db-dump"}}, volumes, "a storage change in the same command sizes the dump volume")

	volumes, err = mgr.DumpVolume(ctx, "default", "defaulted", "")
	require.NoError(t, err)
	assert.Equal(t, []NewVolume{{Name: "dump", Bytes: gi(1), Namespace: "default", Claim: "defaulted-dump"}}, volumes)

	for _, name := range []string{"dumping", "cache", "missing"} {
		volumes, err = mgr.DumpVolume(ctx, "default", name, "")
		require.NoError(t, err)
		assert.Empty(t, volumes, name)
	}
}

// Both classes draw on the same disks, so a single-copy volume and a shared one
// on a single-node cluster share the server's room.
func TestStorageRoomCountsSharedAndServiceVolumesAgainstTheServer(t *testing.T) {
	maximum, reserved := gi(20), gi(4)
	server := roomyDisk("default-disk", maximum, reserved, maximum-reserved-gi(6))
	mgr := longhornCluster(healthyNode("server-1", []string{"kipper-server"}, server))
	volumes := append(postgresVolumes(t, "2Gi"), NewVolume{Name: "uploads", Shared: true, Bytes: gi(4)})

	_, err := mgr.CheckStorageRoom(context.Background(), volumes, "--storage")
	require.Error(t, err, "8Gi do not fit in 6Gi")

	withWorker := longhornCluster(
		healthyNode("server-1", []string{"kipper-server"}, server),
		healthyNode("worker-1", nil, roomyDisk("default-disk", gi(20), gi(4), 0)),
	)
	_, err = withWorker.CheckStorageRoom(context.Background(), volumes, "--storage")
	require.Error(t, err, "a new shared volume keeps its one copy on the server too")
}

// 6Gi and 10Gi fit on disks with 10Gi and 6Gi left in either order.
func TestStorageRoomFindsAPlacementWhateverTheOrder(t *testing.T) {
	maximum, reserved := gi(40), gi(4)
	mgr := longhornCluster(healthyNode("server-1", []string{"kipper-server"},
		roomyDisk("disk-a", maximum, reserved, maximum-reserved-gi(10)),
		roomyDisk("disk-b", maximum, reserved, maximum-reserved-gi(6)),
	))
	small, large := NewVolume{Name: "small", Bytes: gi(6)}, NewVolume{Name: "large", Bytes: gi(10)}

	for _, volumes := range [][]NewVolume{{small, large}, {large, small}} {
		warning, err := mgr.CheckStorageRoom(context.Background(), volumes, "--storage")
		require.NoError(t, err)
		assert.Empty(t, warning)
	}
}

// 3Gi, 3Gi, 2Gi, 2Gi and 2Gi fit on two disks with 6Gi left each, but placing
// the largest first on the roomiest disk misses that placement. Since a valid
// placement exists, the check must warn rather than refuse the volumes.
func TestStorageRoomWarnsWhenItCannotProveAShortage(t *testing.T) {
	maximum, reserved := gi(40), gi(4)
	mgr := longhornCluster(healthyNode("server-1", []string{"kipper-server"},
		roomyDisk("disk-a", maximum, reserved, maximum-reserved-gi(6)),
		roomyDisk("disk-b", maximum, reserved, maximum-reserved-gi(6)),
	))
	volumes := []NewVolume{{Name: "a", Bytes: gi(3)}, {Name: "b", Bytes: gi(3)}, {Name: "c", Bytes: gi(2)}, {Name: "d", Bytes: gi(2)}, {Name: "e", Bytes: gi(2)}}

	warning, err := mgr.CheckStorageRoom(context.Background(), volumes, "--storage")

	require.NoError(t, err)
	assert.NotEmpty(t, warning)
}

// The API server fills in spec.storage from the Service CRD when a command
// leaves it out, so that default is the size the volumes get.
func TestDefaultStorageIsTheServiceCRDsDefault(t *testing.T) {
	raw, err := os.ReadFile("../installer/crds/kipper.run_services.yaml")
	require.NoError(t, err)
	var crd struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema struct {
						Properties struct {
							Spec struct {
								Properties struct {
									Storage struct {
										Default string `json:"default"`
									} `json:"storage"`
								} `json:"properties"`
							} `json:"spec"`
						} `json:"properties"`
					} `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &crd))
	require.NotEmpty(t, crd.Spec.Versions)
	for _, v := range crd.Spec.Versions {
		assert.Equal(t, DefaultStorage, v.Schema.OpenAPIV3Schema.Properties.Spec.Properties.Storage.Default)
	}
}

// The first volume the placement cannot find a place for is a shared one that
// might still fit, but the database volume cannot fit on the server at all.
func TestStorageRoomRefusesACertainShortageBehindAnUncertainOne(t *testing.T) {
	maximum, reserved := gi(40), gi(4)
	mgr := longhornCluster(
		healthyNode("server-1", []string{"kipper-server"}, roomyDisk("default-disk", maximum, reserved, maximum-reserved-gi(1))),
		healthyNode("worker-a", nil, roomyDisk("default-disk", maximum, reserved, maximum-reserved-gi(6))),
		healthyNode("worker-b", nil, roomyDisk("default-disk", maximum, reserved, maximum-reserved-gi(6))),
	)
	volumes := []NewVolume{
		{Name: "a", Shared: true, Bytes: gi(4)}, {Name: "b", Shared: true, Bytes: gi(4)}, {Name: "c", Shared: true, Bytes: gi(3)},
		{Name: "db data", Bytes: gi(1.5)},
	}

	_, err := mgr.CheckStorageRoom(context.Background(), volumes, "--storage")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "on the server")
	assert.Contains(t, err.Error(), "server-1")
}

// A service deleted without its data leaves its claim behind, and a service of
// the same name takes that claim over instead of a new volume.
func TestStorageRoomSkipsClaimsThatAlreadyExist(t *testing.T) {
	clientset := kipperClasses()
	_, err := clientset.CoreV1().PersistentVolumeClaims("default").Create(context.Background(),
		&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data-db-0", Namespace: "default"}}, metav1.CreateOptions{})
	require.NoError(t, err)
	objects := append(defaultSettings(), longhornNodeObject(healthyNode("server-1", []string{"kipper-server"},
		roomyDisk("default-disk", gi(40), gi(12), gi(27)))))
	mgr := storageManager(clientset, objects...)

	warning, err := mgr.CheckStorageRoom(context.Background(), postgresVolumes(t, "1Gi"), "--storage")
	require.NoError(t, err, "only the 1Gi dump volume is new, and 1Gi is left")
	assert.Empty(t, warning)

	_, err = mgr.CheckStorageRoom(context.Background(), postgresVolumes(t, "2Gi"), "--storage")
	require.Error(t, err, "the 2Gi dump volume is new and does not fit")
	assert.Contains(t, err.Error(), "dump 2Gi")
	assert.NotContains(t, err.Error(), "data 2Gi")
}

func TestStorageRoomWarnsWhenAClaimCannotBeRead(t *testing.T) {
	clientset := kipperClasses()
	clientset.PrependReactor("get", "persistentvolumeclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("persistentvolumeclaims is forbidden")
	})
	objects := append(defaultSettings(), longhornNodeObject(healthyNode("server-1", []string{"kipper-server"},
		roomyDisk("default-disk", liveMaximum, liveReserved, liveScheduled))))

	warning, err := storageManager(clientset, objects...).CheckStorageRoom(context.Background(), postgresVolumes(t, "1Gi"), "--storage")

	require.NoError(t, err)
	assert.Contains(t, warning, "forbidden")
}

func scheduledReplicas(replicas map[string]int64) map[string]interface{} {
	out := map[string]interface{}{}
	for name, size := range replicas {
		out[name] = size
	}
	return out
}

// claim creates a claim in the shop namespace with the given class and size.
// A non-empty volume names the persistent volume it is bound to.
func claim(name, class, size, volume string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "shop"},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &class,
			VolumeName:       volume,
			Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)}},
		},
	}
}

func longhornPV(name, handle string) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
			CSI: &corev1.CSIPersistentVolumeSource{Driver: "driver.longhorn.io", VolumeHandle: handle},
		}},
	}
}

func serverWithRoomFor(t *testing.T, room int64, replicas map[string]int64, objects ...runtime.Object) *Manager {
	t.Helper()
	clientset := kipperClasses()
	for _, o := range objects {
		require.NoError(t, clientset.Tracker().Add(o))
	}
	disk := roomyDisk("default-disk", gi(40), gi(12), gi(28)-room)
	disk.replicas = replicas
	return storageManager(clientset, append(defaultSettings(), longhornNodeObject(healthyNode("server-1", []string{"kipper-server"}, disk)))...)
}

// A service requests a 2Gi data volume, then the next command enables dumps
// before Longhorn schedules it. The server still reports 3.1Gi free because
// its scheduled total has yet to include the data volume.
func TestStorageRoomCountsAClaimLonghornHasNotScheduledYet(t *testing.T) {
	mgr := serverWithRoomFor(t, gi(3.1), nil,
		claim("data-db-0", "longhorn-single", "2Gi", "pvc-data"), longhornPV("pvc-data", "pvc-data"))

	_, err := mgr.CheckStorageRoom(context.Background(), []NewVolume{{Name: "dump", Bytes: gi(2), Namespace: "shop", Claim: "db-dump"}}, "--storage")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "shop/data-db-0")
}

func TestStorageRoomCountsAClaimWithoutAVolumeYet(t *testing.T) {
	mgr := serverWithRoomFor(t, gi(3.1), nil, claim("data-db-0", "longhorn-single", "2Gi", ""))

	_, err := mgr.CheckStorageRoom(context.Background(), []NewVolume{{Name: "dump", Bytes: gi(2), Namespace: "shop", Claim: "db-dump"}}, "--storage")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "shop/data-db-0")
}

// Once a replica appears in a disk's scheduled total, counting its size again
// would reject a volume that fits.
func TestStorageRoomDoesNotCountAScheduledClaimTwice(t *testing.T) {
	mgr := serverWithRoomFor(t, gi(3.1), map[string]int64{"pvc-data-r-1a2b3c4d": gi(2)},
		claim("data-db-0", "longhorn-single", "2Gi", "pvc-data"), longhornPV("pvc-data", "pvc-data"))

	warning, err := mgr.CheckStorageRoom(context.Background(), []NewVolume{{Name: "dump", Bytes: gi(2), Namespace: "shop", Claim: "db-dump"}}, "--storage")

	require.NoError(t, err)
	assert.Empty(t, warning)
}

// A pending volume too large for every disk consumes no scheduling capacity,
// so smaller volumes can still fit.
func TestStorageRoomIgnoresAPendingClaimThatCannotFit(t *testing.T) {
	mgr := serverWithRoomFor(t, gi(3.1), nil,
		claim("data-huge-0", "longhorn-single", "50Gi", "pvc-huge"), longhornPV("pvc-huge", "pvc-huge"))

	warning, err := mgr.CheckStorageRoom(context.Background(), []NewVolume{{Name: "dump", Bytes: gi(2), Namespace: "shop", Claim: "db-dump"}}, "--storage")

	require.NoError(t, err)
	assert.Empty(t, warning)
}

func TestStorageRoomIgnoresClaimsOutsideLonghorn(t *testing.T) {
	deleting := claim("data-old-0", "longhorn-single", "2Gi", "")
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{"kubernetes.io/pvc-protection"}
	mgr := serverWithRoomFor(t, gi(3.1), nil, claim("data-local-0", "local-path", "2Gi", ""), deleting)

	warning, err := mgr.CheckStorageRoom(context.Background(), []NewVolume{{Name: "dump", Bytes: gi(2), Namespace: "shop", Claim: "db-dump"}}, "--storage")

	require.NoError(t, err)
	assert.Empty(t, warning)
}

func TestStorageRoomWarnsWhenClaimsCannotBeListed(t *testing.T) {
	mgr := serverWithRoomFor(t, gi(3.1), nil)
	mgr.Client.(*fake.Clientset).PrependReactor("list", "persistentvolumeclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("persistentvolumeclaims is forbidden")
	})

	warning, err := mgr.CheckStorageRoom(context.Background(), []NewVolume{{Name: "dump", Bytes: gi(2), Namespace: "shop", Claim: "db-dump"}}, "--storage")

	require.NoError(t, err)
	assert.Contains(t, warning, "forbidden")
}

func TestServerStorageRoomLeavesOutPendingClaims(t *testing.T) {
	mgr := serverWithRoomFor(t, gi(3), nil, claim("data-db-0", "longhorn-single", "2Gi", ""))

	room, err := mgr.ServerStorageRoom(context.Background())

	require.NoError(t, err)
	assert.Equal(t, gi(1), room.Bytes)
}

// kip service add waits for credentials, which the reconciler writes before
// the StatefulSet, so the next command can run before the claim exists.
func TestStorageRoomCountsAServiceWhoseClaimDoesNotExistYet(t *testing.T) {
	mgr := serverWithRoomFor(t, gi(3.1), nil)
	db := sizedServiceCR("db", "postgres", "2Gi", false)
	db.SetNamespace("shop")
	_, err := mgr.Dynamic.Resource(manifest.ServiceGVR).Namespace("shop").Create(context.Background(), db, metav1.CreateOptions{})
	require.NoError(t, err)

	_, err = mgr.CheckStorageRoom(context.Background(), []NewVolume{{Name: "dump", Bytes: gi(2), Namespace: "shop", Claim: "db-dump"}}, "--storage")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "shop/data-db-0")
}

func TestStorageRoomCountsASharedVolumeWhoseClaimDoesNotExistYet(t *testing.T) {
	mgr := serverWithRoomFor(t, gi(3.1), nil)
	_, err := mgr.Dynamic.Resource(manifest.VolumeGVR).Namespace("shop").Create(context.Background(), &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "kipper.run/v1alpha1", "kind": "Volume",
		"metadata": map[string]interface{}{"name": "uploads", "namespace": "shop"},
		"spec":     map[string]interface{}{"size": "2Gi"},
	}}, metav1.CreateOptions{})
	require.NoError(t, err)

	_, err = mgr.CheckStorageRoom(context.Background(), []NewVolume{{Name: "dump", Bytes: gi(2), Namespace: "shop", Claim: "db-dump"}}, "--storage")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "shop/shared-uploads")
}

// Once the claim exists, it accounts for the service's volume, avoiding
// double counting.
func TestStorageRoomCountsAServiceWithItsClaimOnce(t *testing.T) {
	mgr := serverWithRoomFor(t, gi(5), nil, claim("data-db-0", "longhorn-single", "2Gi", ""))
	db := sizedServiceCR("db", "postgres", "2Gi", false)
	db.SetNamespace("shop")
	_, err := mgr.Dynamic.Resource(manifest.ServiceGVR).Namespace("shop").Create(context.Background(), db, metav1.CreateOptions{})
	require.NoError(t, err)

	warning, err := mgr.CheckStorageRoom(context.Background(), []NewVolume{{Name: "cache", Bytes: gi(1.5), Namespace: "shop", Claim: "data-cache-0"}}, "--storage")

	require.NoError(t, err, "2Gi counted once plus 1.5Gi of new storage fits in 5Gi. Counting the 2Gi twice would exceed 5Gi.")
	assert.Empty(t, warning)
}

// An estimated placement of pending volumes cannot prove a shortage because
// Longhorn may choose differently. The 3Gi claim can fit on disk-b, leaving
// disk-a free for the new 5Gi volume.
func TestStorageRoomDoesNotRefuseOnAGuessedPlacementOfPendingClaims(t *testing.T) {
	clientset := kipperClasses()
	require.NoError(t, clientset.Tracker().Add(claim("data-db-0", "longhorn-single", "3Gi", "")))
	maximum, reserved := gi(40), gi(4)
	mgr := storageManager(clientset, append(defaultSettings(), longhornNodeObject(healthyNode("server-1", []string{"kipper-server"},
		roomyDisk("disk-a", maximum, reserved, maximum-reserved-gi(5)),
		roomyDisk("disk-b", maximum, reserved, maximum-reserved-gi(4)),
	)))...)

	_, err := mgr.CheckStorageRoom(context.Background(), []NewVolume{{Name: "data", Bytes: gi(5), Namespace: "shop", Claim: "data-new-0"}}, "--storage")

	require.NoError(t, err)
}

// A shared volume Longhorn has not scheduled yet can go to the worker, so it
// leaves the server's room to the new single-copy volume.
func TestStorageRoomLetsPendingSharedVolumesUseOtherNodes(t *testing.T) {
	clientset := kipperClasses()
	require.NoError(t, clientset.Tracker().Add(claim("shared-uploads", "longhorn", "3Gi", "")))
	maximum, reserved := gi(40), gi(4)
	mgr := storageManager(clientset, append(defaultSettings(),
		longhornNodeObject(healthyNode("server-1", []string{"kipper-server"}, roomyDisk("default-disk", maximum, reserved, maximum-reserved-gi(3)))),
		longhornNodeObject(healthyNode("worker-1", nil, roomyDisk("default-disk", maximum, reserved, maximum-reserved-gi(3)))),
	)...)

	_, err := mgr.CheckStorageRoom(context.Background(), []NewVolume{{Name: "data", Bytes: gi(3), Namespace: "shop", Claim: "data-new-0"}}, "--storage")

	require.NoError(t, err)
}

// copiesCluster is a server and one worker that both hold copies, with the
// server's disk figures from a live cluster: 80.3 GB, 24.1 GB reserved and
// 49.4 GB scheduled leave 6.8 GB for new replicas.
func copiesCluster(t *testing.T, objects ...runtime.Object) *Manager {
	t.Helper()
	clientset := fake.NewSimpleClientset( //nolint:staticcheck
		storageClass("longhorn-single", "driver.longhorn.io", map[string]string{"numberOfReplicas": "1", "nodeSelector": "kipper-server"}),
		storageClass("longhorn-replicated", "driver.longhorn.io", map[string]string{"numberOfReplicas": "2", "nodeSelector": "kipper-replica"}),
	)
	for _, o := range objects {
		require.NoError(t, clientset.Tracker().Add(o))
	}
	return storageManager(clientset, append(defaultSettings(),
		longhornNodeObject(healthyNode("server-1", []string{"kipper-server", "kipper-replica"}, roomyDisk("default-disk", 80_300_000_000, 24_100_000_000, 49_400_000_000))),
		longhornNodeObject(healthyNode("worker-1", []string{"kipper-replica"}, roomyDisk("default-disk", gi(500), gi(150), 0))),
	)...)
}

func twoCopyPostgres(t *testing.T, storage string) []NewVolume {
	t.Helper()
	volumes, err := ServiceVolumes("default", "px", "postgres", storage, true)
	require.NoError(t, err)
	volumes[0].Copies = 2
	return volumes
}

// With two nodes, a volume with two copies keeps one on the server, next to
// the single-copy dump pinned there: 4Gi each make 8Gi, more than the 6.8 GB
// the server has left.
func TestStorageRoomRefusesTwoCopiesWhenTheServerCannotHoldItsCopyAndTheDump(t *testing.T) {
	mgr := copiesCluster(t)

	warning, err := mgr.CheckStorageRoom(context.Background(), twoCopyPostgres(t, "4Gi"), "--storage")

	require.Error(t, err)
	assert.Empty(t, warning)
	for _, want := range []string{"server-1", "6.3Gi", "8Gi", "data 4Gi", "dump 4Gi", "--storage"} {
		assert.Contains(t, err.Error(), want)
	}
	assert.NotContains(t, err.Error(), "worker-1")

	warning, err = mgr.CheckStorageRoom(context.Background(), twoCopyPostgres(t, "3Gi"), "--storage")
	require.NoError(t, err, "3Gi each make 6Gi, which fits in 6.8 GB")
	assert.Empty(t, warning)
}

// A volume with two copies whose claim exists but that Longhorn has not
// scheduled yet still puts a copy on the server.
func TestStorageRoomCountsTheServerCopyOfAPendingTwoCopyVolume(t *testing.T) {
	mgr := copiesCluster(t, claim("data-other-0", "longhorn-replicated", "4Gi", ""))

	_, err := mgr.CheckStorageRoom(context.Background(), []NewVolume{{Name: "uploads", Shared: true, Bytes: gi(4), Namespace: "shop", Claim: "shared-uploads"}}, "--size")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "data-other-0")
}

// Three nodes hold copies, so no single node must take a copy of either volume,
// but the two copies of each need 2 × (6 + 6) = 24Gi and the nodes have 21Gi.
func TestStorageRoomCountsEveryCopyAgainstTheNodesThatHoldCopies(t *testing.T) {
	maximum, reserved := gi(40), gi(4)
	mgr := storageManager(fake.NewSimpleClientset( //nolint:staticcheck
		storageClass("longhorn-single", "driver.longhorn.io", map[string]string{"numberOfReplicas": "1", "nodeSelector": "kipper-server"}),
		storageClass("longhorn-replicated", "driver.longhorn.io", map[string]string{"numberOfReplicas": "2", "nodeSelector": "kipper-replica"}),
	), append(defaultSettings(),
		longhornNodeObject(healthyNode("server-1", []string{"kipper-server", "kipper-replica"}, roomyDisk("default-disk", maximum, reserved, maximum-reserved-gi(7)))),
		longhornNodeObject(healthyNode("worker-1", []string{"kipper-replica"}, roomyDisk("default-disk", maximum, reserved, maximum-reserved-gi(7)))),
		longhornNodeObject(healthyNode("worker-2", []string{"kipper-replica"}, roomyDisk("default-disk", maximum, reserved, maximum-reserved-gi(7)))),
	)...)
	volumes := []NewVolume{{Name: "a", Bytes: gi(6), Copies: 2}, {Name: "b", Bytes: gi(6), Copies: 2}}

	_, err := mgr.CheckStorageRoom(context.Background(), volumes, "--storage")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "24Gi")

	_, err = mgr.CheckStorageRoom(context.Background(), volumes[:1], "--storage")
	require.NoError(t, err)
}
