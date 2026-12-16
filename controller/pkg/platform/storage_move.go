package platform

import "strings"

// The keys below mark a service whose data volume `kip service storage` is
// moving, from local-path onto Longhorn or onto an encrypted Longhorn volume.
// Admission policies, the service controller, console-api and kip all read them.
const (
	// StorageMoveAnnotation marks the Service CR and its StatefulSet while the
	// move runs. Its value names the move record in kipper-system, followed by
	// storageMoveEncrypts for a move onto an encrypted volume.
	StorageMoveAnnotation = "kipper.run/storage-move"
	// StorageMoveReplicasAnnotation on the StatefulSet holds the replica count
	// the move restores once it finishes or rolls back.
	StorageMoveReplicasAnnotation = "kipper.run/storage-move-replicas"
	// StorageMoveNamespaceLabel, set to "true", puts a namespace under the
	// admission policies that protect its claims and prevent namespace deletion.
	StorageMoveNamespaceLabel = "kipper.run/storage-move"
	// StorageMoveClaimsAnnotation on the namespace lists the claims being
	// moved, comma-separated. Only admin-created copy and verify pods may mount them.
	StorageMoveClaimsAnnotation = "kipper.run/storage-move-claims"
	// StorageMoveServiceLabel names the service on every claim a move creates
	// or binds again, so a rollback that lost its record can find them.
	StorageMoveServiceLabel = "kipper.run/storage-move-service"
	// StorageMoveCopyPodPrefix identifies copy pods that admission allows to
	// mount claims being moved when an admin creates them.
	StorageMoveCopyPodPrefix = "kipper-move-copy-"
	// StorageMoveVerifyPodPrefix starts the name of the pod that compares the
	// copy with its source. Admission protects it like the copy pod.
	StorageMoveVerifyPodPrefix = "kipper-move-verify-"
	// StorageMovePodsPolicy is the admission policy that keeps pods off the
	// claims under move. A refused dry-run names it, which proves the policy
	// sees the namespace's label and annotation.
	StorageMovePodsPolicy = "kipper-storage-move-pods"
	// StorageMoveNamespacesPolicy is the admission policy that refuses to
	// delete a namespace with StorageMoveNamespaceLabel set to "true".
	StorageMoveNamespacesPolicy = "kipper-storage-move-namespaces"

	// RetainedLocalCopyLabel, set to "true", marks the old volume of a service
	// kept during and after a move, for rollback before commit or later pruning.
	// It is a local-path volume, or an unencrypted Longhorn volume after a move
	// onto an encrypted one.
	RetainedLocalCopyLabel = "kipper.run/retained-local-copy"
	// RetainedLocalCopyStateAnnotation is "moving" while the move runs, and
	// "moved" or "encrypted" once it committed. Only then can it be pruned.
	RetainedLocalCopyStateAnnotation = "kipper.run/retained-local-copy-state"
	// RetainedLocalCopyServiceAnnotation names the service as namespace/name.
	RetainedLocalCopyServiceAnnotation = "kipper.run/retained-local-copy-service"
	// RetainedLocalCopyMovedAtAnnotation holds the RFC 3339 time the committed
	// move marked the old volume as moved.
	RetainedLocalCopyMovedAtAnnotation = "kipper.run/retained-local-copy-moved-at"
	// RetainedLocalCopyUsedBytesAnnotation holds the larger of allocated and
	// apparent bytes, measured when the move started.
	RetainedLocalCopyUsedBytesAnnotation = "kipper.run/retained-local-copy-used-bytes"

	RetainedLocalCopyMoving = "moving"
	RetainedLocalCopyMoved  = "moved"
	// RetainedCopyEncrypted marks a committed encryption move. kip v0.46.0 and older treat it as unfinished and keep the unencrypted copy because their prune checks no key.
	RetainedCopyEncrypted = "encrypted"
)

// RetainedCopyCommitted reports whether a retained copy in state belongs to a
// committed move, so it can be pruned once the other checks pass.
func RetainedCopyCommitted(state string) bool {
	return state == RetainedLocalCopyMoved || state == RetainedCopyEncrypted
}

const storageMoveEncrypts = "-encrypted"

// StorageMoveMark returns the StorageMoveAnnotation value for the named record.
// Encryption moves append a suffix so callers can select the recovery command
// even if the record is lost.
func StorageMoveMark(record string, encrypts bool) string {
	if encrypts {
		return record + storageMoveEncrypts
	}
	return record
}

// StorageMoveEncrypts reports whether mark belongs to a move onto an encrypted volume.
func StorageMoveEncrypts(mark string) bool { return strings.HasSuffix(mark, storageMoveEncrypts) }

// StorageMoveCommand returns the kip command that finishes the marked move.
// Add --rollback to undo an unfinished move. Marks without the encryption
// suffix select the Longhorn move command.
func StorageMoveCommand(mark, service string) string {
	if StorageMoveEncrypts(mark) {
		return "kip service storage encrypt " + service
	}
	return "kip service storage longhorn " + service
}

// StorageMoveDestination returns the marked move's destination as text that
// follows "moving to". Marks without the encryption suffix select Longhorn.
func StorageMoveDestination(mark string) string {
	if StorageMoveEncrypts(mark) {
		return "an encrypted volume"
	}
	return "Longhorn"
}
