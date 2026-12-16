package installer

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/getkipper/kipper/controller/pkg/platform"
)

const encSourceClaim = "kipper-move-src-db"

// fakeEncryptedCluster adds Longhorn volumes and an encryption key to the fake
// cluster. A volume's handle is the name of its persistent volume.
type fakeEncryptedCluster struct {
	*fakeMoveCluster
	volumes  map[string]*MoveVolume
	key      string
	keyErr   error
	blockers []string
	usage    [2]int64
	// plaintextTargets makes new volumes plaintext, as a class that stopped
	// encrypting would.
	plaintextTargets bool
	// unhealthyTarget leaves new volumes one healthy copy short.
	unhealthyTarget bool
	// convertAtStop starts a copy change as the move stops the service.
	convertAtStop bool
	// attachedReads keeps the source volume attached for that many reads.
	attachedReads int
	// reservedAttached and sharedHandles catch a source handed over while it
	// was attached, and two persistent volumes on one Longhorn volume.
	reservedAttached bool
	sharedHandles    bool
	keyChecks        int
	keyChecksBefore  int
	keptCopies       []string
	onKeyCheck       func(n int)
}

func newFakeEncryptedCluster() *fakeEncryptedCluster {
	f := newFakeMoveCluster()
	for name, claim := range map[string]string{moveOldPV: "data-db-0", "pvc-dump": "db-dump"} {
		f.claims[claim].Class = platform.LonghornSingleClass
		pv := f.pvs[name]
		pv.Class, pv.Path, pv.Node, pv.Driver, pv.Handle = platform.LonghornSingleClass, "", "", longhornDriver, name
	}
	return &fakeEncryptedCluster{
		fakeMoveCluster: f,
		volumes: map[string]*MoveVolume{
			moveOldPV:  {Replicas: 1, HealthyReplicas: 1, ActualBytes: 1 << 30},
			"pvc-dump": {Replicas: 1, HealthyReplicas: 1},
		},
		key:   "aaaa",
		usage: [2]int64{512 << 20, 1300},
	}
}

func (e *fakeEncryptedCluster) CreateClaim(c MoveClaim) error {
	if err := e.fakeMoveCluster.CreateClaim(c); err != nil {
		return err
	}
	pv := e.pvs[e.claims[c.Name].VolumeName]
	if pv != nil && pv.Handle == "" && pv.Path == "" {
		pv.Driver, pv.Handle = longhornDriver, pv.Name
		copies := 1
		if c.Class == platform.LonghornReplicatedClass {
			copies = 2
		}
		healthy := copies
		if e.unhealthyTarget {
			healthy--
		}
		e.volumes[pv.Handle] = &MoveVolume{Encrypted: !e.plaintextTargets, Replicas: copies, HealthyReplicas: healthy}
	}
	handles := map[string]bool{}
	for _, pv := range e.pvs {
		e.sharedHandles = e.sharedHandles || (pv.Handle != "" && handles[pv.Handle])
		handles[pv.Handle] = true
	}
	return nil
}

func (e *fakeEncryptedCluster) StopStatefulSet(namespace, name, mark string, save int32) (int32, error) {
	if e.convertAtStop {
		e.convertAtStop = false
		e.volumes[moveOldPV].Replicas = 2
	}
	return e.fakeMoveCluster.StopStatefulSet(namespace, name, mark, save)
}

func (e *fakeEncryptedCluster) VolumeDetached(name string) (bool, error) {
	if name == moveOldPV && e.attachedReads > 0 {
		e.attachedReads--
		return false, nil
	}
	return e.fakeMoveCluster.VolumeDetached(name)
}

func (e *fakeEncryptedCluster) PatchPV(name string, p PVPatch) error {
	if p.RebindTo != nil && e.attachedReads > 0 {
		e.reservedAttached = true
	}
	return e.fakeMoveCluster.PatchPV(name, p)
}

func (e *fakeEncryptedCluster) ReadVolume(handle string) (*MoveVolume, error) {
	v, ok := e.volumes[handle]
	if !ok || e.pvs[handle] == nil {
		return nil, nil
	}
	cp := *v
	return &cp, nil
}

func (e *fakeEncryptedCluster) EncryptionKey(string) (string, error) {
	e.keyChecks++
	if e.onKeyCheck != nil {
		e.onKeyCheck(e.keyChecks)
	}
	return e.key, e.keyErr
}

func (e *fakeEncryptedCluster) KeptCopies(string) ([]string, error) { return e.keptCopies, nil }

func (e *fakeEncryptedCluster) EncryptionBlockers() ([]string, error) { return e.blockers, nil }

func (e *fakeEncryptedCluster) VolumeUsage(string, string) (int64, int64, bool) {
	return e.usage[0], e.usage[1], e.usage[0] > 0
}

func (e *fakeEncryptedCluster) AnnotateClaim(_, name, uid string, annotations map[string]*string) error {
	c, ok := e.claims[name]
	if !ok || c.UID != uid {
		return errors.New("Conflict: UID precondition failed")
	}
	next := map[string]string{}
	for k, v := range c.Annotations {
		next[k] = v
	}
	for k, v := range annotations {
		if v == nil {
			delete(next, k)
		} else {
			next[k] = *v
		}
	}
	c.Annotations = next
	return nil
}

func newEncryption(e *fakeEncryptedCluster) (*StorageMove, *bytes.Buffer) {
	m, out := newMove(e.fakeMoveCluster)
	m.Cluster, m.Encryption = e, e
	return m, out
}

func (e *fakeEncryptedCluster) record() MoveRecord { return e.records[StorageMoveRecordName(moveUID)] }

func requireEncrypted(t *testing.T, e *fakeEncryptedCluster) {
	t.Helper()
	data := e.claims["data-db-0"]
	require.NotNil(t, data)
	assert.Equal(t, "Bound", data.Phase)
	assert.Equal(t, "the data", e.contents[data.VolumeName])
	assert.True(t, e.volumes[e.pvs[data.VolumeName].Handle].Encrypted)
	assert.Equal(t, "2Gi", data.Size, "the new volume has the old one's size")
	assert.Equal(t, "2Gi", e.service.Storage)
	old := e.pvs[moveOldPV]
	require.NotNil(t, old, "the unencrypted volume is kept")
	assert.Equal(t, "Retain", old.Reclaim)
	assert.Equal(t, "true", old.Labels[platform.RetainedLocalCopyLabel])
	assert.Equal(t, platform.RetainedCopyEncrypted, old.Annotations[platform.RetainedLocalCopyStateAnnotation], "a kip that knows no keys leaves the copy alone")
	assert.Equal(t, data.UID, old.Annotations[retainedDestinationAnnotation])
	assert.Equal(t, moveOldPV, old.Annotations[retainedHandleAnnotation])
	assert.Equal(t, "the data", e.contents[moveOldPV])
	requireNoMoveLeft(t, e)
	assert.NotContains(t, e.claims, "db-dump", "the controller recreates the dump encrypted")
	assert.Empty(t, e.verifiedAttached)
}

func requireStillUnencrypted(t *testing.T, e *fakeEncryptedCluster) {
	t.Helper()
	data := e.claims["data-db-0"]
	require.NotNil(t, data)
	assert.Equal(t, moveOldPV, data.VolumeName)
	assert.Equal(t, platform.LonghornSingleClass, data.Class)
	assert.Equal(t, "Bound", data.Phase)
	assert.NotContains(t, data.Annotations, platform.StorageMoveAnnotation, "copy changes are possible again")
	old := e.pvs[moveOldPV]
	require.NotNil(t, old)
	assert.Equal(t, data.UID, old.ClaimUID)
	assert.Equal(t, "Delete", old.Reclaim)
	assert.NotContains(t, old.Labels, platform.RetainedLocalCopyLabel)
	assert.NotContains(t, old.Annotations, retainedHandleAnnotation)
	assert.Equal(t, "the data", e.contents[moveOldPV])
	requireNoMoveLeft(t, e)
	for name, pv := range e.pvs {
		assert.False(t, e.volumes[pv.Handle].Encrypted, "the encrypted volume %s is left over", name)
	}
}

func requireNoMoveLeft(t *testing.T, e *fakeEncryptedCluster) {
	t.Helper()
	assert.Empty(t, e.service.Mark)
	assert.Empty(t, e.sts.mark)
	assert.Equal(t, int32(1), e.sts.replicas)
	assert.Empty(t, e.nsClaims)
	assert.Empty(t, e.records)
	assert.NotContains(t, e.claims, encSourceClaim)
	assert.NotContains(t, e.pods, "kipper-move-copy-db")
	assert.NotContains(t, e.pods, "kipper-move-verify-db")
	assert.Empty(t, e.unfenced)
	assert.False(t, e.sharedHandles, "two persistent volumes named one Longhorn volume")
	assert.False(t, e.reservedAttached, "the source was handed over while attached")
}

func TestStorageEncryptMovesTheDataOntoAnEncryptedVolume(t *testing.T) {
	e := newFakeEncryptedCluster()
	e.attachedReads = 3
	m, out := newEncryption(e)
	var asked MovePlan
	m.Consent = func(p MovePlan) (bool, error) { asked = p; return true, nil }
	var room [3]int64
	m.CheckCopiesRoom = func(copies int32, data, dump int64) error { room = [3]int64{int64(copies), data, dump}; return nil }
	m.CheckRoom = func(int64, int64) error { return errors.New("the local-path room check ran") }

	require.NoError(t, m.Run())
	requireEncrypted(t, e)
	assert.Equal(t, "2Gi", asked.TargetSize)
	assert.Equal(t, int64(512<<20), asked.UsedBytes)
	assert.Equal(t, "db-dump", asked.DumpClaim)
	assert.Equal(t, 4*time.Minute, asked.Downtime)
	assert.Equal(t, [3]int64{1, 2 << 30, 2 << 30}, room)
	assert.Contains(t, out.String(), "kip cluster storage prune")
	assert.NotContains(t, out.String(), "local")
}

func TestStorageEncryptEstimatesFromLonghornWithoutUsage(t *testing.T) {
	e := newFakeEncryptedCluster()
	e.usage = [2]int64{}
	m, _ := newEncryption(e)
	var asked MovePlan
	m.Consent = func(p MovePlan) (bool, error) { asked = p; return false, nil }
	require.ErrorIs(t, m.Run(), ErrMoveCanceled)
	assert.Equal(t, int64(1<<30), asked.UsedBytes)
	assert.Equal(t, "2Gi", asked.TargetSize, "usage never sets the size")
}

func TestStorageEncryptPreflightRefusals(t *testing.T) {
	two := int32(2)
	for name, tc := range map[string]struct {
		setup func(e *fakeEncryptedCluster, m *StorageMove)
		want  string
	}{
		"local-path volume": {func(e *fakeEncryptedCluster, _ *StorageMove) { e.claims["data-db-0"].Class = platform.LocalPathClass },
			"kip service storage longhorn db"},
		"already encrypted":    {func(e *fakeEncryptedCluster, _ *StorageMove) { e.volumes[moveOldPV].Encrypted = true }, "already encrypted"},
		"another CSI driver":   {func(e *fakeEncryptedCluster, _ *StorageMove) { e.pvs[moveOldPV].Driver = "csi.example.com" }, "not a Longhorn volume"},
		"Longhorn volume gone": {func(e *fakeEncryptedCluster, _ *StorageMove) { delete(e.volumes, moveOldPV) }, "is gone"},
		"unhealthy copy":       {func(e *fakeEncryptedCluster, _ *StorageMove) { e.volumes[moveOldPV].HealthyReplicas = 0 }, "0 of 1"},
		"no usable key":        {func(e *fakeEncryptedCluster, _ *StorageMove) { e.keyErr = errors.New("the key was never exported") }, "never exported"},
		"cluster not ready":    {func(e *fakeEncryptedCluster, _ *StorageMove) { e.blockers = []string{"Node a is not prepared"} }, "Node a is not prepared"},
		"copy change pending":  {func(e *fakeEncryptedCluster, _ *StorageMove) { e.service.CopiesChange = "ConversionPending" }, "ConversionPending"},
		"copy change begun": {func(e *fakeEncryptedCluster, _ *StorageMove) {
			e.claims["data-db-0"].Annotations = map[string]string{platform.CopyChangeStopAnnotation: "{}"}
		}, "copies"},
		"copies not reached": {func(e *fakeEncryptedCluster, _ *StorageMove) { e.service.Copies = &two }, "copies"},
		"no completed backup": {func(e *fakeEncryptedCluster, _ *StorageMove) { e.backups.LatestCompleted = time.Time{} },
			"kip backup create"},
		"no room": {func(_ *fakeEncryptedCluster, m *StorageMove) {
			m.CheckCopiesRoom = func(int32, int64, int64) error { return errors.New("not enough Longhorn room") }
		}, "not enough Longhorn room"},
		"old copy of an earlier move": {func(e *fakeEncryptedCluster, _ *StorageMove) { e.keptCopies = []string{"pvc-local"} }, "kip cluster storage prune db"},
		"storage quota": {func(e *fakeEncryptedCluster, _ *StorageMove) {
			e.resources.Quotas = []corev1.ResourceQuota{moveQuota("storage", list("requests.storage", "5Gi"), list("requests.storage", "4Gi"))}
		}, "ResourceQuota storage"},
		"claim count quota": {func(e *fakeEncryptedCluster, _ *StorageMove) {
			e.resources.Quotas = []corev1.ResourceQuota{moveQuota("claims", list("persistentvolumeclaims", "2"), list("persistentvolumeclaims", "2"))}
		}, "ResourceQuota claims"},
		"source claim name taken": {func(e *fakeEncryptedCluster, _ *StorageMove) {
			e.claims[encSourceClaim] = &MoveClaim{Namespace: moveNS, Name: encSourceClaim, UID: "foreign"}
		}, encSourceClaim},
	} {
		t.Run(name, func(t *testing.T) {
			e := newFakeEncryptedCluster()
			m, _ := newEncryption(e)
			tc.setup(e, m)
			err := m.Run()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Empty(t, e.records)
			assert.Empty(t, e.service.Mark)
			assert.Contains(t, e.pods, "db-0")
		})
	}
}

// A single-copy move with a replacement volume can run on any node, so one
// node with room is enough.
func TestStorageEncryptFitsOnAnyNode(t *testing.T) {
	e := newFakeEncryptedCluster()
	e.resources.Pods = append(e.resources.Pods, requestPod("kube-system", "platform", "server-1", "3600m", "1Gi"))
	m, _ := newEncryption(e)
	require.Error(t, m.Run(), "the only node is full")
	e.resources.Nodes = append(e.resources.Nodes, moveNode("worker-1", "4", "8Gi"))
	require.NoError(t, m.Run())
	requireEncrypted(t, e)
}

func TestStorageEncryptResumesAfterALostCheckpoint(t *testing.T) {
	for _, step := range []string{MoveRecorded, MoveStopped, MoveRetained, MoveReleased, MoveClaimed, MoveCopied, MoveDumpReleased, MoveCommitted} {
		t.Run(step, func(t *testing.T) {
			e := newFakeEncryptedCluster()
			e.loseCheckpoint = step
			m, _ := newEncryption(e)
			require.Error(t, m.Run())
			require.NoError(t, m.Run())
			requireEncrypted(t, e)
		})
	}
}

func TestStorageEncryptRollsBackFromEveryStepBeforeTheCommit(t *testing.T) {
	for _, step := range []string{MoveRecorded, MoveStopped, MoveRetained, MoveReleased, MoveClaimed, MoveCopied, MoveDumpReleased} {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s lost=%v", step, lost), func(t *testing.T) {
				e := newFakeEncryptedCluster()
				m, _ := newEncryption(e)
				stopAfter(t, e.fakeMoveCluster, m, step, lost)
				if step == MoveRecorded && lost {
					require.Error(t, m.Rollback())
					assert.Contains(t, e.pods, "db-0")
					return
				}
				e.keyErr = errors.New("the key is gone")
				require.NoError(t, m.Rollback(), "a rollback needs no key")
				requireStillUnencrypted(t, e)
			})
		}
	}
}

// Even if the record is lost, the service starts only on its source or on a
// copy whose claim proves that the move committed.
func TestStorageEncryptRollsBackWithoutItsRecord(t *testing.T) {
	for _, step := range []string{MoveStopped, MoveRetained, MoveReleased, MoveClaimed, MoveCopied, MoveDumpReleased} {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s lost=%v", step, lost), func(t *testing.T) {
				e := newFakeEncryptedCluster()
				m, _ := newEncryption(e)
				stopAfter(t, e.fakeMoveCluster, m, step, lost)
				e.records = map[string]MoveRecord{}
				committed := e.claims["data-db-0"] != nil && e.claims["data-db-0"].Annotations[moveCommittedAnnotation] != ""
				if committed {
					err := m.Rollback()
					require.Error(t, err)
					assert.Contains(t, err.Error(), "committed")
					require.NoError(t, m.Run())
					requireEncrypted(t, e)
					return
				}
				require.Error(t, m.Run(), "a plain run does not guess")
				require.NoError(t, m.Rollback())
				requireStillUnencrypted(t, e)
			})
		}
	}
}

func TestStorageEncryptFinishesACommittedMoveWithoutItsRecord(t *testing.T) {
	e := newFakeEncryptedCluster()
	m, _ := newEncryption(e)
	stopAfter(t, e.fakeMoveCluster, m, MoveCommitted, true)
	e.records = map[string]MoveRecord{}
	require.Error(t, m.Rollback())
	require.NoError(t, m.Run())
	requireEncrypted(t, e)
}

func TestStorageEncryptRefusesToStartAnUnprovenCopyWithoutARecord(t *testing.T) {
	e := newFakeEncryptedCluster()
	m, _ := newEncryption(e)
	stopAfter(t, e.fakeMoveCluster, m, MoveClaimed, false)
	e.records = map[string]MoveRecord{}
	delete(e.claims, encSourceClaim)
	delete(e.pvs, moveOldPV)
	err := m.Rollback()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nothing proves")
	assert.Equal(t, int32(0), e.sts.replicas)
	assert.NotEmpty(t, e.service.Mark)
}

// A commit mark from an attempt that copies again must not vouch for the new copy.
func TestStorageEncryptDropsTheCommitMarkWhenItCopiesAgain(t *testing.T) {
	e := newFakeEncryptedCluster()
	m, _ := newEncryption(e)
	stopAfter(t, e.fakeMoveCluster, m, MoveCommitted, true)
	require.NotEmpty(t, e.claims["data-db-0"].Annotations[moveCommittedAnnotation])
	e.contents[e.claims["data-db-0"].VolumeName] = "written while the fence was down"
	e.copyOK = false
	require.Error(t, m.Run())
	assert.Empty(t, e.claims["data-db-0"].Annotations[moveCommittedAnnotation])
	e.copyOK = true
	require.NoError(t, m.Run())
	requireEncrypted(t, e)
}

func TestStorageEncryptRefusesAnotherKeyOnResume(t *testing.T) {
	for _, step := range []string{MoveRecorded, MoveReleased, MoveClaimed, MoveDumpReleased} {
		t.Run(step, func(t *testing.T) {
			e := newFakeEncryptedCluster()
			m, _ := newEncryption(e)
			stopAfter(t, e.fakeMoveCluster, m, step, false)
			copies := e.copies
			e.key = "bbbb"
			err := m.Run()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "key import")
			assert.Equal(t, copies, e.copies)
			e.key = "aaaa"
			require.NoError(t, m.Run())
			requireEncrypted(t, e)
		})
	}
}

// A key replaced while the move runs is caught before the first mount and
// again before the commit.
func TestStorageEncryptChecksTheKeyWhileItRuns(t *testing.T) {
	e := newFakeEncryptedCluster()
	m, _ := newEncryption(e)
	require.NoError(t, m.Run())
	total := e.keyChecks
	require.GreaterOrEqual(t, total, 4)
	for n := 2; n <= total; n++ {
		e := newFakeEncryptedCluster()
		m, _ := newEncryption(e)
		e.onKeyCheck = func(i int) {
			if i == n {
				e.key = "bbbb"
			}
		}
		require.Error(t, m.Run(), "check %d", n)
		assert.NotEqual(t, MoveCommitted, e.record().Step)
		assert.NotContains(t, e.claims["data-db-0"].Annotations, moveCommittedAnnotation)
		require.NoError(t, m.Rollback())
		requireStillUnencrypted(t, e)
	}
}

func TestStorageEncryptCopiesNothingOntoAPlaintextVolume(t *testing.T) {
	e := newFakeEncryptedCluster()
	e.plaintextTargets = true
	m, _ := newEncryption(e)
	err := m.Run()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not encrypted")
	assert.Zero(t, e.copies)
	require.NoError(t, m.Rollback())
	requireStillUnencrypted(t, e)
}

func TestStorageEncryptStopsForACopyChangeBeforeReleasingTheSource(t *testing.T) {
	e := newFakeEncryptedCluster()
	e.convertAtStop = true
	m, _ := newEncryption(e)
	err := m.Run()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--rollback")
	assert.Equal(t, "claim-old", e.claims["data-db-0"].UID)
	assert.Equal(t, "Delete", e.pvs[moveOldPV].Reclaim)
	assert.NotEmpty(t, e.claims["data-db-0"].Annotations[platform.StorageMoveAnnotation], "the converter keeps off the claim")
	require.NoError(t, m.Rollback())
	requireStillUnencrypted(t, e)
	assert.Equal(t, "claim-old", e.claims["data-db-0"].UID)
}

func TestStorageEncryptKeepsTwoCopies(t *testing.T) {
	e := newFakeEncryptedCluster()
	two := int32(2)
	e.service.Copies = &two
	e.volumes[moveOldPV].Replicas, e.volumes[moveOldPV].HealthyReplicas = 2, 2
	m, _ := newEncryption(e)
	var copies int32
	m.CheckCopiesRoom = func(c int32, _, _ int64) error { copies = c; return nil }
	e.unhealthyTarget = true
	err := m.Run()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "1 of 2")
	assert.Equal(t, int32(2), copies)
	assert.Equal(t, platform.LonghornReplicatedClass, e.claims["data-db-0"].Class)
	assert.Equal(t, MoveDumpReleased, e.record().Step, "nothing commits on a missing copy")

	e.volumes[e.claims["data-db-0"].VolumeName].HealthyReplicas = 2
	require.NoError(t, m.Run())
	requireEncrypted(t, e)
}

func TestStorageEncryptLeavesAnEncryptedDumpAlone(t *testing.T) {
	e := newFakeEncryptedCluster()
	e.volumes["pvc-dump"].Encrypted = true
	m, _ := newEncryption(e)
	require.NoError(t, m.Run())
	require.Contains(t, e.claims, "db-dump")
	assert.Equal(t, "dump-old", e.claims["db-dump"].UID)
}

// A service that moved from local-path earlier still carries that move's mark
// on its claim, which must not make the source look like the destination.
func TestStorageEncryptAfterAnEarlierMoveFromLocalStorage(t *testing.T) {
	for _, step := range []string{MoveStopped, MoveRetained, MoveReleased} {
		for _, record := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s record=%v", step, record), func(t *testing.T) {
				e := newFakeEncryptedCluster()
				e.claims["data-db-0"].Annotations = map[string]string{platform.StorageMoveAnnotation: StorageMoveRecordName(moveUID)}
				m, _ := newEncryption(e)
				stopAfter(t, e.fakeMoveCluster, m, step, true)
				if !record {
					e.records = map[string]MoveRecord{}
				}
				require.NoError(t, m.Rollback())
				requireStillUnencrypted(t, e)
			})
		}
	}
}

func TestStorageMoveCommandsKeepToTheirOwnRecords(t *testing.T) {
	e := newFakeEncryptedCluster()
	encrypt, _ := newEncryption(e)
	stopAfter(t, e.fakeMoveCluster, encrypt, MoveClaimed, false)
	local, _ := newMove(e.fakeMoveCluster)
	for _, run := range []func() error{local.Run, local.Rollback} {
		err := run()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "kip service storage encrypt db")
	}
	e.records = map[string]MoveRecord{}
	err := local.Rollback()
	require.Error(t, err, "the kept volume says which command owns it")
	assert.Contains(t, err.Error(), "kip service storage encrypt db")
	require.NoError(t, encrypt.Rollback())
	requireStillUnencrypted(t, e)

	f := newFakeMoveCluster()
	local, _ = newMove(f)
	stopAfter(t, f, local, MoveClaimed, false)
	encrypt, _ = newEncryption(&fakeEncryptedCluster{fakeMoveCluster: f, volumes: map[string]*MoveVolume{}})
	err = encrypt.Run()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kip service storage longhorn db")
}

// Deleting a claim on a volume that is not on Retain would delete the only
// complete copy of the data.
func TestStorageEncryptReleasesOnlyAVolumeKeptOnRetain(t *testing.T) {
	for _, step := range []string{MoveReleased, MoveClaimed} {
		t.Run(step, func(t *testing.T) {
			e := newFakeEncryptedCluster()
			m, _ := newEncryption(e)
			stopAfter(t, e.fakeMoveCluster, m, step, false)
			e.pvs[moveOldPV].Reclaim = "Delete"
			for _, run := range []func() error{m.Run, m.Rollback} {
				err := run()
				require.Error(t, err)
				assert.Contains(t, err.Error(), "Retain")
				require.Contains(t, e.pvs, moveOldPV)
				assert.Equal(t, "the data", e.contents[moveOldPV])
			}
			e.pvs[moveOldPV].Reclaim = "Retain"
			require.NoError(t, m.Rollback())
			requireStillUnencrypted(t, e)
		})
	}
}

func TestStorageEncryptRefusesAReplacedLonghornVolume(t *testing.T) {
	for _, step := range []string{MoveRecorded, MoveStopped, MoveReleased, MoveClaimed} {
		t.Run(step, func(t *testing.T) {
			e := newFakeEncryptedCluster()
			m, _ := newEncryption(e)
			stopAfter(t, e.fakeMoveCluster, m, step, false)
			copies := e.copies
			e.pvs[moveOldPV].Handle = "pvc-dump"
			require.Error(t, m.Run())
			assert.Equal(t, copies, e.copies)
			assert.Contains(t, e.pvs, moveOldPV)
			if step == MoveRecorded || step == MoveStopped {
				assert.Equal(t, "claim-old", e.claims["data-db-0"].UID, "the claim is not released")
			}
			e.pvs[moveOldPV].Handle = moveOldPV
			require.NoError(t, m.Run())
			requireEncrypted(t, e)
		})
	}

	e := newFakeEncryptedCluster()
	m, _ := newEncryption(e)
	stopAfter(t, e.fakeMoveCluster, m, MoveClaimed, true)
	e.records = map[string]MoveRecord{}
	e.pvs[moveOldPV].Handle = "pvc-dump"
	err := m.Rollback()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not the one the move recorded")
}

func TestStorageEncryptLeavesAForeignSourceClaimAlone(t *testing.T) {
	e := newFakeEncryptedCluster()
	m, _ := newEncryption(e)
	stopAfter(t, e.fakeMoveCluster, m, MoveReleased, false)
	delete(e.claims, encSourceClaim)
	e.claims[encSourceClaim] = &MoveClaim{Namespace: moveNS, Name: encSourceClaim, UID: "foreign", Phase: "Bound", VolumeName: "pvc-x"}
	err := m.Run()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not create")
	require.NoError(t, m.Rollback())
	require.Contains(t, e.claims, encSourceClaim)
	assert.Equal(t, "foreign", e.claims[encSourceClaim].UID)
	delete(e.claims, encSourceClaim)
	requireStillUnencrypted(t, e)
}

// Without a record, the service's mark decides which command may recover the
// move. The other one would take the unfinished copy for the source.
func TestStorageMoveCommandsKeepToTheirOwnMarks(t *testing.T) {
	f := newFakeMoveCluster()
	local, _ := newMove(f)
	stopAfter(t, f, local, MoveClaimed, false)
	f.records = map[string]MoveRecord{}
	target := f.claims["data-db-0"].VolumeName
	f.pvs[target].Driver, f.pvs[target].Handle = longhornDriver, target
	encrypt, _ := newEncryption(&fakeEncryptedCluster{fakeMoveCluster: f, key: "aaaa", volumes: map[string]*MoveVolume{target: {Replicas: 1, HealthyReplicas: 1}}})
	for _, run := range []func() error{encrypt.Run, encrypt.Rollback} {
		err := run()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "kip service storage longhorn db")
		assert.Equal(t, int32(0), f.sts.replicas)
		assert.NotEmpty(t, f.service.Mark)
	}

	e := newFakeEncryptedCluster()
	encrypt, _ = newEncryption(e)
	stopAfter(t, e.fakeMoveCluster, encrypt, MoveClaimed, false)
	e.records = map[string]MoveRecord{}
	delete(e.claims, encSourceClaim)
	delete(e.pvs, moveOldPV)
	local, _ = newMove(e.fakeMoveCluster)
	for _, run := range []func() error{local.Run, local.Rollback} {
		err := run()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "kip service storage encrypt db")
		assert.Equal(t, int32(0), e.sts.replicas, "the unproven copy is not started")
		assert.NotEmpty(t, e.service.Mark)
	}
}

// Once a resumed move doubts its copy, losing the record must not let an
// earlier commit mark vouch for it, however early the resume is interrupted.
func TestStorageEncryptDropsTheCommitMarkBeforeItDoubtsTheCopy(t *testing.T) {
	for name, interrupt := range map[string]func(e *fakeEncryptedCluster){
		"the copy cannot start": func(e *fakeEncryptedCluster) { e.failCopyStart = true },
		"the key check fails later": func(e *fakeEncryptedCluster) {
			e.onKeyCheck = func(n int) { e.key = map[bool]string{true: "bbbb", false: "aaaa"}[n > e.keyChecksBefore+1] }
		},
		"the verification is lost": func(e *fakeEncryptedCluster) { e.verifyLost = errors.New("connection lost") },
	} {
		t.Run(name, func(t *testing.T) {
			e := newFakeEncryptedCluster()
			m, _ := newEncryption(e)
			stopAfter(t, e.fakeMoveCluster, m, MoveCommitted, true)
			e.contents[e.claims["data-db-0"].VolumeName] = "written while the fence was down"
			e.nsUnenforced = true
			e.keyChecksBefore = e.keyChecks
			interrupt(e)
			require.Error(t, m.Run())
			assert.Empty(t, e.claims["data-db-0"].Annotations[moveCommittedAnnotation])
			e.records = map[string]MoveRecord{}
			require.Error(t, m.Run(), "nothing vouches for the copy any more")
			assert.Equal(t, int32(0), e.sts.replicas)
			e.verifyLost = nil
			require.NoError(t, m.Rollback())
			e.unfenced = nil
			requireStillUnencrypted(t, e)
		})
	}
}

func TestStorageEncryptRollbackDropsTheCommitMarkFirst(t *testing.T) {
	e := newFakeEncryptedCluster()
	m, _ := newEncryption(e)
	stopAfter(t, e.fakeMoveCluster, m, MoveCommitted, true)
	e.policy = false
	require.Error(t, m.Rollback(), "the rollback is interrupted as it stops the service again")
	assert.Empty(t, e.claims["data-db-0"].Annotations[moveCommittedAnnotation])
	e.policy = true
	e.records = map[string]MoveRecord{}
	require.NoError(t, m.Rollback())
	requireStillUnencrypted(t, e)
}

func TestStorageEncryptRollbackRestoresTheReclaimPolicy(t *testing.T) {
	for _, step := range []string{MoveStopped, MoveRetained, MoveClaimed} {
		for _, record := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s record=%v", step, record), func(t *testing.T) {
				e := newFakeEncryptedCluster()
				e.pvs[moveOldPV].Reclaim = "Retain"
				m, _ := newEncryption(e)
				stopAfter(t, e.fakeMoveCluster, m, step, false)
				if !record {
					e.records = map[string]MoveRecord{}
				}
				require.NoError(t, m.Rollback())
				assert.Equal(t, "Retain", e.pvs[moveOldPV].Reclaim, "an admin's Retain survives the rollback")
				assert.NotContains(t, e.pvs[moveOldPV].Annotations, retainedReclaimAnnotation)
			})
		}
	}
}
