package installer

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunPreflightChecks(t *testing.T) {
	tests := []struct {
		name                string
		system              SystemInfo
		profile             string
		externalBackup      bool
		wantError           string
		wantWarningContains string
	}{
		{
			name: "external backup storage leaves MinIO out of the volume budget",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 8192, DiskMB: 22000, DiskSizeMB: 25000,
			},
			externalBackup: true,
		},
		{
			name: "fails at exactly 25% free, which Longhorn still refuses",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 8192, DiskMB: 19216, DiskSizeMB: 40000,
			},
			wantError: "insufficient disk: 19216 MiB free on the filesystem holding /var/lib/longhorn. After about 9216 MiB of images and system data, Longhorn needs more than 25% of the filesystem (10000 MiB) kept free. Free up space or use a larger disk",
		},
		{
			name: "a re-run charges no image footprint, because the images are already on the disk",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 8192, DiskMB: 12000, DiskSizeMB: 40000, ImagesPresentMB: 9500,
			},
		},
		{
			name: "a resumed install is charged only for the images still missing",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 8192, DiskMB: 12000, DiskSizeMB: 40000, ImagesPresentMB: 3000,
			},
			wantError: "insufficient disk: 12000 MiB free on the filesystem holding /var/lib/longhorn. After about 6216 MiB of images and system data, Longhorn needs more than 25% of the filesystem (10000 MiB) kept free. Free up space or use a larger disk",
		},
		{
			name: "a separate Longhorn disk keeps the image footprint on the filesystem holding k3s's data",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 8192, DiskMB: 30000, DiskSizeMB: 40000, SeparateImageDisk: true, ImageDiskMB: 5000,
			},
			wantError: "insufficient disk: 5000 MiB free on the filesystem holding k3s's data (/var/lib/rancher/k3s). Images and system data still need about 9216 MiB. Free up space or use a larger disk",
		},
		{
			name: "a separate Longhorn disk passes when both filesystems have their room",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 8192, DiskMB: 11000, DiskSizeMB: 40000, SeparateImageDisk: true, ImageDiskMB: 12000,
			},
		},
		{
			name: "warns that a forced profile leaves no room for a default database service",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 8192, DiskMB: 40960, CPUs: 2,
			},
			profile:             ProfileMedium,
			wantWarningContains: "500m",
		},
		{
			name: "warns on a single CPU where even nano leaves no room for a default database service",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 8192, DiskMB: 40960, CPUs: 1,
			},
			wantWarningContains: "1 CPU:",
		},
		{
			name: "says nothing about CPU when the profile fits",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 8192, DiskMB: 40960, CPUs: 2,
			},
			profile: ProfileSmall,
		},
		{
			name: "a forced larger profile on a 4 GB host names the swapping risk",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 3900, DiskMB: 40960, CPUs: 4,
			},
			profile:             ProfileMedium,
			wantWarningContains: "RAM is below recommended 8GB (3900MB available). The 'medium' profile enables monitoring (Prometheus, Loki, Grafana) by default, which can push the host into swapping",
		},
		{
			name: "a forced larger profile on a 4 GB host names the risk without calling it nano",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 3600, DiskMB: 40960, CPUs: 4,
			},
			profile:             ProfileSmall,
			wantWarningContains: "The 'small' profile enables monitoring (Prometheus, Loki, Grafana) by default, which can push the host into swapping, and the install itself can fail at Zot.",
		},
		{
			name: "nano on a 6 GB host does not claim the RAM is below 4 GB",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 6000, DiskMB: 40960, CPUs: 4,
			},
			profile:             ProfileNano,
			wantWarningContains: "RAM is below recommended 8GB (6000MB available): the 'nano' profile keeps monitoring",
		},
		{
			name: "a forced small profile below the nano cutoff names the risk and suggests nano",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 5000, DiskMB: 40960, CPUs: 2,
			},
			profile:             ProfileSmall,
			wantWarningContains: "which can push the host into swapping, and the install itself can fail at Zot. Use --profile nano",
		},
		{
			name: "passes with sufficient resources on ubuntu 22.04",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 8192, DiskMB: 40960,
			},
		},
		{
			name: "passes with sufficient resources on debian 12",
			system: SystemInfo{
				OS: "debian", OSVersion: "12",
				RAMMB: 8192, DiskMB: 40960,
			},
		},
		{
			name: "passes at the exact 3500 MiB floor with a nano warning",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 3500, DiskMB: 40960,
			},
			wantWarningContains: "'nano' profile",
		},
		{
			name: "a 4 GB server reporting 3867 MiB passes with nano",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "24.04",
				RAMMB: 3867, DiskMB: 40960,
			},
			wantWarningContains: "'nano' profile",
		},
		{
			name: "a 4 GB host gets nano and its warning",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "20.04",
				RAMMB: 4096, DiskMB: 40960,
			},
			wantWarningContains: "the 'nano' profile keeps monitoring",
		},
		{
			name: "warns small-style for a 6 GB host",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "20.04",
				RAMMB: 6144, DiskMB: 40960,
			},
			wantWarningContains: "the 'small' profile enables monitoring by default, leaving less memory for apps",
		},
		{
			name: "an 8 GB server that reports less than 8192 MiB passes without a RAM warning",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "24.04",
				RAMMB: 7941, DiskMB: 40960, CPUs: 4,
			},
		},
		{
			name: "a 6 GB server that reports less than 6144 MiB still warns",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "24.04",
				RAMMB: 5921, DiskMB: 40960, CPUs: 4,
			},
			wantWarningContains: "RAM is below recommended 8GB (5921MB available)",
		},
		{
			name: "accepts debian 13",
			system: SystemInfo{
				OS: "debian", OSVersion: "13",
				RAMMB: 8192, DiskMB: 40960,
			},
		},
		{
			name: "accepts debian 11 with a warning that its standard support has ended",
			system: SystemInfo{
				OS: "debian", OSVersion: "11",
				RAMMB: 8192, DiskMB: 40960,
			},
			wantWarningContains: "Debian 11 is past the end of its standard support",
		},
		{
			name: "accepts ubuntu 20.04 with a warning that its standard support has ended",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "20.04",
				RAMMB: 8192, DiskMB: 40960,
			},
			wantWarningContains: "Ubuntu 20.04 is past the end of its standard support",
		},
		{
			name: "fails with unsupported OS",
			system: SystemInfo{
				OS: "fedora", OSVersion: "44",
				RAMMB: 8192, DiskMB: 40960,
			},
			wantError: "unsupported OS: fedora (supported: ubuntu, debian, rocky, almalinux, centos)",
		},
		{
			name: "fails with unsupported OS version",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "18.04",
				RAMMB: 8192, DiskMB: 40960,
			},
			wantError: "unsupported ubuntu version: 18.04 (supported: 20.04, 22.04, 24.04, 26.04)",
		},
		{
			name: "accepts ubuntu 26.04",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "26.04",
				RAMMB: 8192, DiskMB: 40960,
			},
		},
		{
			name: "a 2 GB server reporting 1905 MiB is refused",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "24.04",
				RAMMB: 1905, DiskMB: 40960,
			},
			wantError: "insufficient RAM: 1905MB available, 3500MB required. Use a server with at least 4 GB RAM",
		},
		{
			name: "fails when RAM is below the 3500 MiB floor",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 3499, DiskMB: 40960,
			},
			wantError: "insufficient RAM: 3499MB available, 3500MB required. Use a server with at least 4 GB RAM",
		},
		{
			name: "fails when 70% of the filesystem cannot hold the system volumes",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 8192, DiskMB: 22000, DiskSizeMB: 25000,
			},
			wantError: "insufficient disk: the filesystem holding /var/lib/longhorn is 25000 MiB. Longhorn places Kipper's system volumes (20480 MiB on the 'medium' profile) in 70% of it, so it must be at least 29258 MiB. Use a server with a larger disk",
		},
		{
			name: "a 40 GB disk passes on the small profile",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 8192, DiskMB: 36000, DiskSizeMB: 40000,
			},
		},
		{
			name: "a 25 GB disk passes on nano, whose system volumes are smaller",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 8192, DiskMB: 22000, DiskSizeMB: 25000,
			},
			profile: ProfileNano,
		},
		{
			name: "fails when a large but full filesystem would drop below Longhorn's 25% free",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 8192, DiskMB: 30000, DiskSizeMB: 200000,
			},
			wantError: "insufficient disk: 30000 MiB free on the filesystem holding /var/lib/longhorn. After about 9216 MiB of images and system data, Longhorn needs more than 25% of the filesystem (50000 MiB) kept free. Free up space or use a larger disk",
		},
		{
			name: "fails when another service holds a port",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 8192, DiskMB: 40960,
				PortListeners: map[int][]string{443: {"nginx"}},
			},
			wantError: "required ports already in use: 443 (nginx). Stop the service holding them, or install on a clean server",
		},
		{
			name: "names every held port and its process",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 8192, DiskMB: 40960,
				PortListeners: map[int][]string{80: {"nginx"}, 443: {"nginx"}, 6443: {""}},
			},
			wantError: "required ports already in use: 80 (nginx), 443 (nginx), 6443 (an unidentified process). Stop the service holding them, or install on a clean server",
		},
		{
			name: "passes when k3s already holds the API port",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 8192, DiskMB: 40960,
				PortListeners: map[int][]string{6443: {"k3s-server"}},
			},
		},
		{
			name: "passes when an older k3s holds the API port",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 8192, DiskMB: 40960,
				PortListeners: map[int][]string{6443: {"k3s"}},
			},
		},
		{
			name: "fails when a process only resembles k3s",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 8192, DiskMB: 40960,
				PortListeners: map[int][]string{443: {"k3s-proxy"}},
			},
			wantError: "required ports already in use: 443 (k3s-proxy). Stop the service holding them, or install on a clean server",
		},
		{
			name: "fails when k3s shares a port with another process",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 8192, DiskMB: 40960,
				PortListeners: map[int][]string{6443: {"k3s-server", "haproxy"}},
			},
			wantError: "required ports already in use: 6443 (haproxy). Stop the service holding them, or install on a clean server",
		},
		{
			name: "no warning at exactly the recommended floor",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 8192, DiskMB: 40960,
			},
		},
		{
			name: "no warning on a 64 GB cluster node",
			system: SystemInfo{
				OS: "ubuntu", OSVersion: "22.04",
				RAMMB: 64253, DiskMB: 1024000,
			},
		},
		{
			name: "reports first failing check when multiple fail",
			system: SystemInfo{
				OS: "windows", OSVersion: "11",
				RAMMB: 512, DiskMB: 1024,
			},
			wantError: "unsupported OS: windows (supported: ubuntu, debian, rocky, almalinux, centos)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sys := tt.system
			if sys.CPUs == 0 {
				sys.CPUs = 4
			}
			if sys.DiskSizeMB == 0 {
				sys.DiskSizeMB = sys.DiskMB + 4096
			}
			profile := tt.profile
			if profile == "" {
				profile = pickProfile(sys.RAMMB, sys.CPUs)
			}
			result, err := RunPreflightChecks(sys, PlatformState{Profile: profile}, !tt.externalBackup, false)
			if tt.wantError != "" {
				assert.EqualError(t, err, tt.wantError)
				return
			}
			assert.NoError(t, err)
			if tt.wantWarningContains == "" {
				assert.Empty(t, result.Warnings, "expected no warnings")
				return
			}
			found := false
			for _, w := range result.Warnings {
				if strings.Contains(w, tt.wantWarningContains) {
					found = true
					break
				}
			}
			assert.Truef(t, found, "expected warning containing %q, got %v",
				tt.wantWarningContains, result.Warnings)
		})
	}
}

// Worker preflight budgets free space without reserving server system volumes.
func TestWorkerPreflightSkipsTheSystemVolumeRule(t *testing.T) {
	sys := SystemInfo{OS: "rocky", OSVersion: "10.2", RAMMB: 4096, DiskMB: 22000, DiskSizeMB: 25000, CPUs: 2}
	_, err := runPreflightChecks(sys, PlatformState{}, false, false, RoleWorker)
	assert.NoError(t, err)

	sys = SystemInfo{OS: "rocky", OSVersion: "10.2", RAMMB: 4096, DiskMB: 9000, DiskSizeMB: 40000, CPUs: 2}
	_, err = runPreflightChecks(sys, PlatformState{}, false, false, RoleWorker)
	assert.ErrorContains(t, err, "25% of the filesystem")
}

func TestSystemVolumesFollowTheManifestConstants(t *testing.T) {
	assert.Equal(t, 15360, systemVolumesMB(PlatformState{Profile: ProfileNano}, true), "MinIO 10Gi + Zot 5Gi")
	assert.Equal(t, 20480, systemVolumesMB(PlatformState{Profile: ProfileSmall}, true), "plus Loki 5Gi")
	assert.Equal(t, 20480, systemVolumesMB(PlatformState{Profile: ProfileXLarge}, true))
	assert.Equal(t, 10240, systemVolumesMB(PlatformState{Profile: ProfileSmall}, false), "external backup storage installs no MinIO")
}

// Saved component overrides determine which volumes installation needs.
func TestSystemVolumesFollowTheSavedLokiOverride(t *testing.T) {
	off := PlatformState{Profile: ProfileSmall, EnabledOverrides: map[string]bool{"loki": false}}
	assert.Equal(t, 15360, systemVolumesMB(off, true), "small with Loki disabled creates no Loki volume")
	on := PlatformState{Profile: ProfileNano, EnabledOverrides: map[string]bool{"loki": true}}
	assert.Equal(t, 20480, systemVolumesMB(on, true), "nano with Loki enabled creates one")

	sys := SystemInfo{OS: "ubuntu", OSVersion: "22.04", RAMMB: 8192, DiskMB: 22000, DiskSizeMB: 25000, CPUs: 4}
	_, err := RunPreflightChecks(sys, off, true, false)
	assert.NoError(t, err, "a 25 GB disk carries small without Loki")
	_, err = RunPreflightChecks(sys, PlatformState{Profile: ProfileSmall}, true, false)
	assert.ErrorContains(t, err, "20480 MiB")
}

func TestDiskShortageOnAnExistingClusterIsAWarning(t *testing.T) {
	sys := SystemInfo{OS: "ubuntu", OSVersion: "22.04", RAMMB: 8192, DiskMB: 8000, DiskSizeMB: 40000,
		CPUs: 4, ImagesPresentMB: 9216}
	state := PlatformState{Profile: ProfileSmall}

	_, err := RunPreflightChecks(sys, state, true, false)
	assert.ErrorContains(t, err, "insufficient disk", "a fresh install on this disk is refused")

	result, err := RunPreflightChecks(sys, state, true, true)
	if assert.NoError(t, err) && assert.NotEmpty(t, result.Warnings) {
		assert.True(t, strings.HasPrefix(result.Warnings[0], "Insufficient disk: "), "a warning reads as a sentence")
		assert.Contains(t, result.Warnings[0], "new volumes")
	}
}

func TestWorkerPreflightChecksTheKubeletPortOnly(t *testing.T) {
	sys := SystemInfo{OS: "rocky", OSVersion: "10.2", RAMMB: 4096, DiskMB: 40960, DiskSizeMB: 45000,
		PortListeners: map[int][]string{80: {"nginx"}, 10250: {"k3s-agent"}}}
	result, err := runPreflightChecks(sys, PlatformState{}, false, false, RoleWorker)
	assert.NoError(t, err)
	assert.Empty(t, result.Warnings)

	sys.PortListeners = map[int][]string{10250: {"kubelet"}}
	_, err = runPreflightChecks(sys, PlatformState{}, false, false, RoleWorker)
	assert.ErrorContains(t, err, "10250 (kubelet)")

	sys.PortListeners = map[int][]string{80: {"nginx"}}
	_, err = runPreflightChecks(sys, PlatformState{Profile: ProfileNano}, true, false, RoleServer)
	assert.ErrorContains(t, err, "80 (nginx)")
}

// Local storage places volumes on the node's own disk with no Longhorn reserve,
// so a fixed free-space floor replaces the Longhorn rule.
func TestLocalStorageDiskFloor(t *testing.T) {
	local := PlatformState{Profile: ProfileNano, Storage: StorageLocal}
	sys := func(freeMB, sizeMB int) SystemInfo {
		return SystemInfo{OS: "ubuntu", OSVersion: "24.04", RAMMB: 4096, CPUs: 2, DiskMB: freeMB, DiskSizeMB: sizeMB}
	}

	_, err := RunPreflightChecks(sys(9000, 20000), local, false, false)
	assert.ErrorContains(t, err, "10240 MiB")

	result, err := RunPreflightChecks(sys(15000, 20000), local, false, false)
	require.NoError(t, err, "a 20 GB disk carries a local nano that the Longhorn rule would refuse")
	assert.True(t, slices.ContainsFunc(result.Warnings, func(w string) bool { return strings.Contains(w, "20480 MiB") }),
		"below 20 GiB free the install warns: %v", result.Warnings)

	result, err = RunPreflightChecks(sys(30000, 40000), local, false, false)
	require.NoError(t, err)
	assert.False(t, slices.ContainsFunc(result.Warnings, func(w string) bool { return strings.Contains(w, "MiB free") }))

	_, err = RunPreflightChecks(sys(15000, 20000), PlatformState{Profile: ProfileNano, Storage: StorageLonghorn}, true, false)
	assert.Error(t, err, "the same disk is too small for Longhorn")
}

// Retrying a failed first install credits images already on disk towards the
// minimum space because those images can be reused.
func TestLocalStorageDiskFloorCreditsImagesAlreadyPresent(t *testing.T) {
	local := PlatformState{Profile: ProfileNano, Storage: StorageLocal}
	sys := SystemInfo{OS: "ubuntu", OSVersion: "24.04", RAMMB: 4096, CPUs: 2, DiskMB: 5000, DiskSizeMB: 20000, ImagesPresentMB: 6500}
	_, err := RunPreflightChecks(sys, local, false, false)
	assert.NoError(t, err, "5000 MiB free plus 6500 MiB of images already pulled clears the 10240 MiB floor")

	sys.ImagesPresentMB = 0
	_, err = RunPreflightChecks(sys, local, false, false)
	assert.Error(t, err)
}
