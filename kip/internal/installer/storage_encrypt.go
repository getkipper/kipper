package installer

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/getkipper/kipper/controller/pkg/datavolume"
	"github.com/getkipper/kipper/controller/pkg/platform"
)

const (
	// MoveSourceLonghorn marks an unencrypted Longhorn source to encrypt. An empty source kind means local-path.
	MoveSourceLonghorn = "longhorn"
	// moveCommittedAnnotation on the encrypted claim proves that its copy was
	// verified and committed, should the move's record be lost. Its value names
	// the record.
	moveCommittedAnnotation = "kipper.run/storage-move-committed"
)

// MoveVolume is a Longhorn volume as an encrypting move sees it. Replicas is
// the number of copies the volume asks for and HealthyReplicas how many
// complete ones it has.
type MoveVolume struct {
	Encrypted       bool
	Replicas        int
	HealthyReplicas int
	ActualBytes     int64
}

// EncryptionCluster provides the cluster operations only an encrypting move
// needs. No method reveals the key.
type EncryptionCluster interface {
	// ReadVolume returns nil with no error when the Longhorn volume is absent.
	ReadVolume(handle string) (*MoveVolume, error)
	// EncryptionKey returns the fingerprint of the key new volumes of class are
	// encrypted with. It returns an error that says what to do unless encryption
	// is on, the key was exported, the key Secret holds the recorded key and the
	// class encrypts with it.
	EncryptionKey(class string) (string, error)
	// EncryptionBlockers lists what keeps the cluster's nodes and Longhorn from
	// holding encrypted volumes.
	EncryptionBlockers() ([]string, error)
	// VolumeUsage returns the used bytes and entries of the service's data
	// volume as its node reports them. found is false without a readable report,
	// as for a stopped service or one that has just started.
	VolumeUsage(namespace, service string) (bytes, entries int64, found bool)
	// KeptCopies names the volumes that earlier moves of the service with
	// serviceUID still keep.
	KeptCopies(serviceUID string) ([]string, error)
	// AnnotateClaim sets annotations on the claim while its UID is uid. A nil
	// value removes one.
	AnnotateClaim(namespace, name, uid string, annotations map[string]*string) error
}

func (rec *MoveRecord) encrypts() bool { return rec.SourceKind == MoveSourceLonghorn }

// destinationClass is the StorageClass of the claim the move creates.
func (rec *MoveRecord) destinationClass() string {
	if rec.TargetClass != "" {
		return rec.TargetClass
	}
	return platform.LonghornSingleClass
}

// mark is the move annotation's value on the service, its StatefulSet and the
// claim the move creates. The claim of a service that moved from local-path
// earlier still carries that move's mark, which is a different one.
func (rec *MoveRecord) mark() string {
	return platform.StorageMoveMark(StorageMoveRecordName(rec.ServiceUID), rec.encrypts())
}

// keptState is the state of the old volume once the move has committed.
func (rec *MoveRecord) keptState() string {
	if rec.encrypts() {
		return platform.RetainedCopyEncrypted
	}
	return platform.RetainedLocalCopyMoved
}

// command is the kip command that runs, resumes and rolls back this move.
func (m *StorageMove) command() string {
	return platform.StorageMoveCommand(platform.StorageMoveMark("", m.Encryption != nil), m.Service)
}

// oldKind describes the volume the move leaves behind, for messages.
func (m *StorageMove) oldKind() string {
	if m.Encryption != nil {
		return "unencrypted"
	}
	return "local"
}

// checkRoom checks Longhorn's room for the claims of class the move adds.
func (m *StorageMove) checkRoom(class string, data, dump int64) error {
	switch {
	case m.Encryption != nil && m.CheckCopiesRoom != nil:
		return m.CheckCopiesRoom(copiesOfClass(class), data, dump)
	case m.Encryption == nil && m.CheckRoom != nil:
		return m.CheckRoom(data, dump)
	}
	return nil
}

func copiesOfClass(class string) int32 {
	if class == platform.LonghornReplicatedClass {
		return 2
	}
	return 1
}

// preflightEncryption checks the source, key, backups, capacity and quotas
// before stopping the service. It plans a target at least as large as the source
// and its claim, preserving the copy count up to platform.MaxCopies.
func (m *StorageMove) preflightEncryption(svc *MoveService, claim *MoveClaim) (*MoveRecord, MovePlan, error) {
	none := MovePlan{}
	if claim.Class == platform.LocalPathClass {
		return nil, none, fmt.Errorf("the data volume of %s is on local storage, which Kipper does not encrypt. Move it with 'kip service storage longhorn %s', which creates an encrypted volume while volume encryption is on", m.Service, m.Service)
	}
	pv, volume, err := m.longhornVolume(claim)
	if err != nil {
		return nil, none, err
	}
	switch {
	case pv == nil:
		return nil, none, fmt.Errorf("the data claim of %s is not bound to a volume of its own (%s)", m.Service, strings.ToLower(claim.Phase))
	case pv.Driver != longhornDriver || pv.Handle == "":
		return nil, none, fmt.Errorf("the volume %s of %s is not a Longhorn volume, so kip cannot encrypt it", pv.Name, m.Service)
	case volume == nil:
		return nil, none, fmt.Errorf("the Longhorn volume %s of %s is gone. Restore %s from a backup", pv.Handle, m.Service, m.Service)
	case volume.Encrypted:
		return nil, none, fmt.Errorf("the data volume of %s is already encrypted", m.Service)
	}
	if err := settledCopies(svc, claim, volume); err != nil {
		return nil, none, fmt.Errorf("%w. Wait until they have settled, then run the command again", err)
	}
	kept, err := m.Encryption.KeptCopies(svc.UID)
	if err != nil {
		return nil, none, err
	}
	if len(kept) > 0 {
		return nil, none, fmt.Errorf("an earlier move kept an old copy of %s's data (%s). After another move, kip could no longer determine whether that copy is safe to delete. Delete it with 'kip cluster storage prune %s', then run the command again", m.Service, strings.Join(kept, ", "), m.Service)
	}
	blockers, err := m.Encryption.EncryptionBlockers()
	if err != nil {
		return nil, none, err
	}
	if len(blockers) > 0 {
		return nil, none, fmt.Errorf("this cluster cannot hold encrypted volumes yet. %s", strings.Join(blockers, ". "))
	}
	copies := int32(min(volume.Replicas, platform.MaxCopies)) //nolint:gosec // G115: at most MaxCopies
	class := platform.ClaimClassForCopies(string(platform.StorageLonghorn), &copies)
	fingerprint, err := m.Encryption.EncryptionKey(class)
	if err != nil {
		return nil, none, err
	}

	plan, err := m.backupPlan()
	if err != nil {
		return nil, none, err
	}
	used, entries, found := m.Encryption.VolumeUsage(m.Namespace, m.Service)
	if !found {
		used, entries = volume.ActualBytes, 0
	}
	dump, err := m.unencryptedDump()
	if err != nil {
		return nil, none, err
	}
	// The claim can ask for less than its volume holds after a resize.
	size := pv.Capacity
	if smaller, err := smallerThan(size, claim.Size); err != nil {
		return nil, none, err
	} else if smaller {
		size = claim.Size
	}
	bytes, err := resource.ParseQuantity(size)
	if err != nil {
		return nil, none, fmt.Errorf("reading the size of volume %s: %w", pv.Name, err)
	}
	var dumpBytes int64
	if svc.ConsistentBackups {
		dumpBytes = bytes.Value()
	}
	if err := m.checkRoom(class, bytes.Value(), dumpBytes); err != nil {
		return nil, none, err
	}
	res, err := m.Cluster.ResourceState(m.Namespace)
	if err != nil {
		return nil, none, err
	}
	if err := moveFitsSomewhere(res, m.Namespace, m.Service); err != nil {
		return nil, none, err
	}
	if err := moveQuotaRefusal(res, m.Namespace, m.Service); err != nil {
		return nil, none, err
	}
	if err := encryptedClaimQuotaRefusal(res, class, bytes.Value()); err != nil {
		return nil, none, err
	}

	rec := &MoveRecord{
		ServiceUID:      svc.UID,
		Namespace:       m.Namespace,
		Service:         m.Service,
		Direction:       MoveForward,
		OriginalStorage: svc.Storage,
		OldClaimUID:     claim.UID,
		OldClaimLabels:  claim.Labels,
		OldPV:           pv.Name,
		OldPVUID:        pv.UID,
		SourceKind:      MoveSourceLonghorn,
		SourceHandle:    pv.Handle,
		SourceClass:     claim.Class,
		SourceReclaim:   pv.Reclaim,
		TargetClass:     class,
		KeyFingerprint:  fingerprint,
		UsedBytes:       used,
		TargetSize:      size,
		StartedAt:       m.now().UTC().Format(time.RFC3339),
		Operator:        m.Operator,
	}
	if dump != nil {
		rec.DumpClaim, rec.DumpClaimUID = dump.Name, dump.UID
	}
	plan.UsedBytes, plan.Entries, plan.TargetSize, plan.DumpClaim, plan.Downtime, plan.Copies = used, entries, size, rec.DumpClaim, moveDowntime(used, entries), copies
	return rec, plan, nil
}

// longhornVolume returns the persistent volume bound to claim and its Longhorn
// volume. Both are nil if the claim is unbound or its persistent volume is
// missing or bound to another claim. Only the Longhorn volume is nil if another
// driver provides the persistent volume, its handle is empty, or the Longhorn
// volume is missing.
func (m *StorageMove) longhornVolume(claim *MoveClaim) (*MovePV, *MoveVolume, error) {
	if claim.Phase != string(corev1.ClaimBound) || claim.VolumeName == "" {
		return nil, nil, nil
	}
	pv, err := m.Cluster.ReadPV(claim.VolumeName)
	if err != nil || pv == nil || pv.ClaimUID != claim.UID {
		return nil, nil, err
	}
	if pv.Driver != longhornDriver || pv.Handle == "" {
		return pv, nil, nil
	}
	volume, err := m.Encryption.ReadVolume(pv.Handle)
	return pv, volume, err
}

// settledCopies returns an error while the volume's copies are incomplete or
// a change to their number is under way.
func settledCopies(svc *MoveService, claim *MoveClaim, volume *MoveVolume) error {
	_, stopped := claim.Annotations[platform.CopyChangeStopAnnotation]
	switch {
	case svc.CopiesChange != "":
		return fmt.Errorf("the copies of the data volume are changing (%s)", svc.CopiesChange)
	case stopped, svc.Copies != nil && int(*svc.Copies) != volume.Replicas:
		return errors.New("the copies of the data volume are changing")
	case volume.Replicas < 1 || volume.HealthyReplicas < volume.Replicas:
		return fmt.Errorf("the data volume has %d of %d healthy copies", volume.HealthyReplicas, volume.Replicas)
	}
	return nil
}

// unencryptedDump returns the service's dump claim unless its volume is
// encrypted, or nil when there is nothing to replace.
func (m *StorageMove) unencryptedDump() (*MoveClaim, error) {
	dump, err := m.Cluster.ReadClaim(m.Namespace, moveDumpClaim(m.Service))
	if err != nil || dump == nil || dump.Labels[dumpForLabel] != m.Service {
		return nil, err
	}
	_, volume, err := m.longhornVolume(dump)
	if err != nil || (volume != nil && volume.Encrypted) {
		return nil, err
	}
	return dump, nil
}

// moveFitsSomewhere checks that a schedulable node has room for the move's pods.
// Longhorn allows the move to use a node other than the source service's node.
// If all eligible nodes lack room, it returns the first capacity refusal.
// If no node accepts the pods, it returns an error explaining that.
func moveFitsSomewhere(res MoveResources, namespace, svc string) error {
	var refusal error
	for i := range res.Nodes {
		n := &res.Nodes[i]
		if n.Spec.Unschedulable || !mayRunOn(&corev1.Pod{}, n) {
			continue
		}
		err := moveFitRefusal(res, n.Name, namespace, svc)
		if err == nil {
			return nil
		}
		if refusal == nil {
			refusal = err
		}
	}
	if refusal == nil {
		return errors.New("no node accepts new pods, so the move's pods have nowhere to run")
	}
	return refusal
}

// encryptedClaimQuotaRefusal checks the namespace's quotas for the one claim
// an encrypting move adds. The source keeps its claim's share throughout,
// under a temporary name, and a replaced dump claim is deleted first.
func encryptedClaimQuotaRefusal(res MoveResources, class string, bytes int64) error {
	size, one := *resource.NewQuantity(bytes, resource.BinarySI), resource.MustParse("1")
	add := corev1.ResourceList{
		corev1.ResourceRequestsStorage: size,
		corev1.ResourceName(class + ".storageclass.storage.k8s.io/requests.storage"):       size,
		corev1.ResourcePersistentVolumeClaims:                                              one,
		"count/persistentvolumeclaims":                                                     one,
		corev1.ResourceName(class + ".storageclass.storage.k8s.io/persistentvolumeclaims"): one,
	}
	return quotaRefusal(res.Quotas, "the encrypted volume", func(q corev1.ResourceQuota) (corev1.ResourceList, corev1.ResourceList, error) {
		covered, err := quotaCovers(q, func(r corev1.ScopedResourceSelectorRequirement) (bool, error) { return claimInScope(r, "") })
		if err != nil || !covered {
			return nil, nil, err
		}
		return add, nil, nil
	})
}

// requireKey checks that new volumes are still encrypted with the key the
// move started with.
func (m *StorageMove) requireKey(rec *MoveRecord) error {
	fingerprint, err := m.Encryption.EncryptionKey(rec.TargetClass)
	if err != nil {
		return fmt.Errorf("the move of %s cannot continue. Use --rollback to return to the unencrypted volume: %w", rec.Service, err)
	}
	if fingerprint != rec.KeyFingerprint {
		return fmt.Errorf("the volume encryption key is not the one the move of %s started with (fingerprint %s, and the move recorded %s). "+
			"Restore that key with 'kip cluster volume-encryption key import --from <file>' and run the command again, or add --rollback to return to the unencrypted volume",
			rec.Service, fingerprint, rec.KeyFingerprint)
	}
	return nil
}

// holdCopies puts the move annotation on the source claim, which keeps
// Kipper's copy changes off its volume while the StatefulSet carries the mark.
func (m *StorageMove) holdCopies(rec *MoveRecord) error {
	claim, err := m.Cluster.ReadClaim(rec.Namespace, ServiceDataClaim(rec.Service))
	if err != nil || claim == nil || claim.UID != rec.OldClaimUID || claim.Annotations[platform.StorageMoveAnnotation] != "" {
		return err
	}
	if err := m.Encryption.AnnotateClaim(rec.Namespace, claim.Name, claim.UID, map[string]*string{
		platform.StorageMoveAnnotation: strPtr(StorageMoveRecordName(rec.ServiceUID)),
	}); err != nil {
		return fmt.Errorf("holding copy changes of %s: %w", rec.Service, err)
	}
	return nil
}

// requireSettledCopies rechecks the stopped source for a copy change that
// began before holdCopies blocked changes. Once released, the original claim
// can no longer trigger a copy change.
func (m *StorageMove) requireSettledCopies(rec *MoveRecord) error {
	claim, err := m.Cluster.ReadClaim(rec.Namespace, ServiceDataClaim(rec.Service))
	if err != nil || claim == nil || claim.UID != rec.OldClaimUID {
		return err
	}
	svc, err := m.Cluster.ReadService(rec.Namespace, rec.Service)
	if err != nil {
		return err
	}
	_, volume, err := m.longhornVolume(claim)
	if err != nil {
		return err
	}
	if svc == nil || volume == nil {
		return fmt.Errorf("the service %s or its volume %s is gone, so kip stops before releasing the claim", rec.Service, rec.OldPV)
	}
	if err := settledCopies(svc, claim, volume); err != nil {
		return fmt.Errorf("%w, so kip stops before releasing the claim of %s. Run '%s --rollback' to start it again, and encrypt it once its copies have settled", err, rec.Service, m.command())
	}
	return nil
}

// waitHandover returns the source volume after its claim releases it and
// Longhorn detaches it, so another claim can take it over.
func (m *StorageMove) waitHandover(rec *MoveRecord) (*MovePV, error) {
	var pv *MovePV
	if err := m.waitFor("the volume "+rec.OldPV+" to be released and detached", verifyDetachWait, func() (bool, error) {
		p, err := m.keptSource(rec)
		if err != nil {
			return false, err
		}
		pv = p
		if p.Phase != string(corev1.VolumeReleased) && p.Phase != string(corev1.VolumeAvailable) {
			return false, nil
		}
		return m.Cluster.VolumeDetached(rec.SourceHandle)
	}); err != nil {
		return nil, fmt.Errorf("%w. Run the command again to continue", err)
	}
	return pv, nil
}

// keptSource returns the source volume once it is certain that releasing its
// claim keeps the data: the recorded volume, on Retain.
func (m *StorageMove) keptSource(rec *MoveRecord) (*MovePV, error) {
	pv, err := m.retainedSource(rec)
	if err != nil {
		return nil, err
	}
	if pv.Reclaim != string(corev1.PersistentVolumeReclaimRetain) {
		return nil, fmt.Errorf("the unencrypted volume %s of %s is no longer kept on Retain, so kip stops before releasing it", rec.OldPV, rec.Service)
	}
	return pv, nil
}

// bindSource binds the temporary source claim to the original persistent
// volume for the copy and verify pods to mount read-only. Reusing that volume
// avoids a second persistent volume referencing the same Longhorn volume.
// A source claim from an earlier run is reused.
func (m *StorageMove) bindSource(rec *MoveRecord) error {
	name := moveSourceClaim(rec.Service)
	claim, err := m.Cluster.ReadClaim(rec.Namespace, name)
	if err != nil {
		return err
	}
	if claim != nil && !ownSourceClaim(rec, claim) {
		return fmt.Errorf("a claim %s that the move did not create exists in %s. Remove it, then run the command again, or add --rollback", name, rec.Namespace)
	}
	if claim != nil && claim.Deleting {
		if err := m.waitGone(rec.Namespace, name, claim.UID); err != nil {
			return err
		}
		claim = nil
	}
	if claim == nil {
		pv, err := m.waitHandover(rec)
		if err != nil {
			return err
		}
		if err := m.Cluster.PatchPV(rec.OldPV, PVPatch{ResourceVersion: pv.ResourceVersion, RebindTo: &ClaimRef{Namespace: rec.Namespace, Name: name}}); err != nil {
			return fmt.Errorf("reserving %s for the copy: %w", rec.OldPV, err)
		}
		if err := m.Cluster.CreateClaim(MoveClaim{
			Namespace:   rec.Namespace,
			Name:        name,
			Class:       rec.SourceClass,
			VolumeName:  rec.OldPV,
			Size:        pv.Capacity,
			Labels:      moveClaimLabels(moveObjectLabels(), rec.Service),
			Annotations: map[string]string{platform.StorageMoveAnnotation: StorageMoveRecordName(rec.ServiceUID)},
		}); err != nil {
			return fmt.Errorf("creating the source claim %s: %w", name, err)
		}
	}
	return m.waitFor("the source claim "+name+" to bind", 60, func() (bool, error) {
		c, err := m.Cluster.ReadClaim(rec.Namespace, name)
		if err != nil || c == nil || c.Phase != string(corev1.ClaimBound) {
			return false, err
		}
		pv, err := m.keptSource(rec)
		if err != nil {
			return false, err
		}
		if pv.ClaimUID != c.UID {
			return false, nil
		}
		if rec.SourceClaimUID == c.UID {
			return true, nil
		}
		rec.SourceClaimUID = c.UID
		return true, m.save(rec)
	})
}

// ownSourceClaim reports whether claim is the move's temporary claim on its
// source, by the recorded UID or, before that was recorded, by its annotation.
func ownSourceClaim(rec *MoveRecord, claim *MoveClaim) bool {
	if claim.VolumeName != rec.OldPV {
		return false
	}
	return claim.UID == rec.SourceClaimUID || claim.Annotations[platform.StorageMoveAnnotation] == StorageMoveRecordName(rec.ServiceUID)
}

// releaseSource deletes only the move's temporary source claim and keeps its
// volume. A different claim with the same name is left intact.
func (m *StorageMove) releaseSource(rec *MoveRecord) error {
	name := moveSourceClaim(rec.Service)
	claim, err := m.Cluster.ReadClaim(rec.Namespace, name)
	if err != nil || claim == nil || !ownSourceClaim(rec, claim) {
		return err
	}
	if _, err := m.keptSource(rec); err != nil {
		return err
	}
	if err := m.Cluster.DeleteClaim(rec.Namespace, name, claim.UID); err != nil {
		return fmt.Errorf("deleting the source claim %s: %w", name, err)
	}
	return m.waitGone(rec.Namespace, name, claim.UID)
}

// encryptedDestination returns the Longhorn volume behind the target claim
// once it is proven encrypted and different from the source.
func (m *StorageMove) encryptedDestination(rec *MoveRecord) (*MoveVolume, error) {
	pv, err := m.Cluster.ReadPV(rec.NewPV)
	if err != nil {
		return nil, err
	}
	if pv == nil || pv.ClaimUID != rec.NewClaimUID || pv.Driver != longhornDriver || pv.Handle == "" || pv.Handle == rec.SourceHandle {
		return nil, fmt.Errorf("the volume %s is not a new Longhorn volume of the move's claim, so kip stops before using it. Run the command with --rollback to return to the unencrypted volume", rec.NewPV)
	}
	volume, err := m.Encryption.ReadVolume(pv.Handle)
	if err != nil {
		return nil, err
	}
	if volume == nil || !volume.Encrypted {
		return nil, fmt.Errorf("the new Longhorn volume %s is not encrypted, so kip stops before using it. Run the command with --rollback to return to the unencrypted volume", pv.Handle)
	}
	return volume, nil
}

// commitEncryption makes the last checks before the service starts on the
// encrypted volume, and records the commit on its claim.
func (m *StorageMove) commitEncryption(rec *MoveRecord) error {
	if err := m.requireKey(rec); err != nil {
		return err
	}
	var volume *MoveVolume
	if err := m.waitFor("the copies of the encrypted volume", 150, func() (bool, error) {
		v, err := m.encryptedDestination(rec)
		volume = v
		return err == nil && v.Replicas > 0 && v.HealthyReplicas >= v.Replicas, err
	}); err != nil {
		if volume == nil || !errors.Is(err, errTimedOut) {
			return err
		}
		return fmt.Errorf("the encrypted volume of %s has %d of %d healthy copies, so kip does not start the service on it yet. Add --rollback to return to the unencrypted volume, and encrypt it once every node that holds its copies is healthy. Running the command again without it helps only if Longhorn rebuilds the copy while the volume is detached, which it does not do by default", rec.Service, volume.HealthyReplicas, volume.Replicas)
	}
	if err := m.Encryption.AnnotateClaim(rec.Namespace, ServiceDataClaim(rec.Service), rec.NewClaimUID, map[string]*string{
		moveCommittedAnnotation: strPtr(StorageMoveRecordName(rec.ServiceUID)),
	}); err != nil {
		return fmt.Errorf("recording the commit on the claim: %w", err)
	}
	return nil
}

// dropCommitMark removes a claim's commit mark if the run stopped before saving
// its committed checkpoint. Resume and rollback clear the mark before changing
// the copy, so losing the record cannot make a changed copy appear verified.
func (m *StorageMove) dropCommitMark(rec *MoveRecord) error {
	claim, err := m.Cluster.ReadClaim(rec.Namespace, ServiceDataClaim(rec.Service))
	if err != nil || claim == nil || claim.Annotations[moveCommittedAnnotation] == "" {
		return err
	}
	if err := m.Encryption.AnnotateClaim(rec.Namespace, claim.Name, claim.UID, map[string]*string{moveCommittedAnnotation: nil}); err != nil {
		return fmt.Errorf("removing the commit mark of the interrupted run: %w", err)
	}
	return nil
}

// committedWithoutRecord rebuilds the record of an encrypting move that
// committed, as the mark on its claim proves, and whose record is gone. It
// returns nil for any other move.
func (m *StorageMove) committedWithoutRecord(svc *MoveService) (*MoveRecord, error) {
	if m.Encryption == nil {
		return nil, nil
	}
	claim, err := m.Cluster.ReadClaim(m.Namespace, ServiceDataClaim(m.Service))
	if err != nil || claim == nil || claim.Annotations[moveCommittedAnnotation] != StorageMoveRecordName(svc.UID) {
		return nil, err
	}
	rec, err := m.rebuildRecord(svc)
	if err != nil {
		return nil, err
	}
	rec.Direction, rec.Step = MoveForward, MoveCommitted
	rec.TargetClass, rec.TargetSize, rec.NewClaimUID, rec.NewPV = claim.Class, claim.Size, claim.UID, claim.VolumeName
	if _, err := m.encryptedDestination(rec); err != nil {
		return nil, err
	}
	pv, err := m.Cluster.RetainedVolume(svc.UID)
	if err != nil {
		return nil, err
	}
	if pv != nil {
		rec.OldPV, rec.OldPVUID, rec.SourceHandle = pv.Name, pv.UID, pv.Handle
	}
	return rec, nil
}

// recoverUnencryptedVolume fills in the source of an encrypting move whose
// record is gone: the data claim's own volume while it is unencrypted, or else
// the volume the move kept. Without either it returns an error, because the
// claim may hold an unfinished copy.
func (m *StorageMove) recoverUnencryptedVolume(rec *MoveRecord, claim *MoveClaim) error {
	if claim != nil && !claim.Deleting {
		pv, volume, err := m.longhornVolume(claim)
		if err != nil {
			return err
		}
		if volume != nil && !volume.Encrypted && claim.Annotations[platform.StorageMoveAnnotation] != rec.mark() {
			rec.OldClaimUID, rec.OldClaimLabels = claim.UID, claim.Labels
			rec.OldPV, rec.OldPVUID, rec.SourceHandle, rec.SourceClass, rec.SourceReclaim = pv.Name, pv.UID, pv.Handle, claim.Class, originalReclaim(pv)
			return nil
		}
	}
	pv, err := m.Cluster.RetainedVolume(rec.ServiceUID)
	if err != nil {
		return err
	}
	if pv == nil {
		return fmt.Errorf("no unencrypted copy of the data of %s was found and nothing proves that the encrypted copy is complete, so kip leaves the service stopped. Restore it from a backup", rec.Service)
	}
	if pv.Handle == "" || pv.Handle != pv.Annotations[retainedHandleAnnotation] {
		return fmt.Errorf("the kept volume %s of %s names Longhorn volume %q, not the one the move recorded, so kip stops", pv.Name, rec.Service, pv.Handle)
	}
	rec.Step = MoveClaimed
	rec.OldClaimUID = pv.Annotations[retainedClaimUIDAnnotation]
	rec.OldPV, rec.OldPVUID, rec.SourceHandle, rec.SourceClass, rec.SourceReclaim = pv.Name, pv.UID, pv.Handle, pv.Class, originalReclaim(pv)
	rec.UsedBytes, _ = strconv.ParseInt(pv.Annotations[platform.RetainedLocalCopyUsedBytesAnnotation], 10, 64)
	rec.OldClaimLabels = map[string]string{}
	if claim != nil && claim.Annotations[platform.StorageMoveAnnotation] == rec.mark() {
		rec.TargetClass, rec.TargetSize = claim.Class, claim.Size
		for k, v := range claim.Labels {
			rec.OldClaimLabels[k] = v
		}
	}
	rec.OldClaimLabels[datavolume.LabelKey] = rec.Service
	return nil
}

// originalReclaim is the reclaim policy pv had before the move.
func originalReclaim(pv *MovePV) string {
	if original := pv.Annotations[retainedReclaimAnnotation]; original != "" {
		return original
	}
	return pv.Reclaim
}

// reportEncrypted tells the operator how the move ended, and warns when the
// dump volume the controller recreated is not encrypted.
func (m *StorageMove) reportEncrypted(rec *MoveRecord, kept bool) error {
	m.printf("The data volume of %s is encrypted.\n", rec.Service)
	if kept {
		m.printf("Its unencrypted copy stays until 'kip cluster storage prune' deletes it.\n")
	}
	if rec.DumpClaim == "" {
		return nil
	}
	dump, err := m.unencryptedDump()
	if err != nil {
		m.printf("Warning: kip could not check whether the new dump volume is encrypted: %v\n", err)
		return nil
	}
	if dump != nil && dump.Phase == string(corev1.ClaimBound) {
		m.printf("Warning: the dump volume %s is not encrypted. 'kip status' lists it under plaintext volumes.\n", dump.Name)
	}
	return nil
}
