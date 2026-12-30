// Package consistentdump defines the dump paths, formats, and scripts shared
// by the backup controller and the CLI that verifies and restores dumps.
package consistentdump

const (
	// MountPath is where a service's dump volume is mounted.
	MountPath = "/var/lib/kipper-dump"
	// CurrentDir holds the current backup's dump and manifest.
	CurrentDir = MountPath + "/current"
	// HookAnnotation is the pod annotation key for the dump command Velero
	// runs before copying the pod's volumes.
	HookAnnotation = "pre.hook.backup.velero.io/command"
)

// Supported reports whether backups of a service type can include a consistent dump.
func Supported(serviceType string) bool {
	return serviceType == "postgres" || serviceType == "mysql"
}
