package installer

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cryptScene provides a fake sysfs and stand-ins for cryptsetup and dmsetup so
// the close script runs against real files. Both tools log calls to detect any
// attempt to remove a mapping through dmsetup instead of cryptsetup.
type cryptScene struct {
	t         *testing.T
	root, bin string
}

func newCryptScene(t *testing.T) cryptScene {
	return cryptScene{t: t, root: t.TempDir(), bin: t.TempDir()}
}

func (s cryptScene) write(path, body string) {
	s.t.Helper()
	full := filepath.Join(s.root, path)
	require.NoError(s.t, os.MkdirAll(filepath.Dir(full), 0o750))
	require.NoError(s.t, os.WriteFile(full, []byte(body), 0o600))
}

// disk adds a block device whose sysfs path sits under devicePath, as the
// kernel links /sys/class/block entries into /sys/devices.
func (s cryptScene) disk(name, devicePath string) {
	s.t.Helper()
	target := filepath.Join(s.root, "sys", "devices", devicePath, "block", name)
	require.NoError(s.t, os.MkdirAll(target, 0o750))
	link := filepath.Join(s.root, "sys", "class", "block", name)
	require.NoError(s.t, os.MkdirAll(filepath.Dir(link), 0o750))
	require.NoError(s.t, os.Symlink(target, link))
}

func (s cryptScene) session(session, target string) {
	s.write(filepath.Join("sys", "class", "iscsi_session", session, "targetname"), target+"\n")
}

// mapping adds a device-mapper device with the given uuid on top of slaves.
func (s cryptScene) mapping(dm, name, uuid string, slaves ...string) {
	s.t.Helper()
	s.write(filepath.Join("sys", "block", dm, "dm", "name"), name+"\n")
	s.write(filepath.Join("sys", "block", dm, "dm", "uuid"), uuid+"\n")
	require.NoError(s.t, os.MkdirAll(filepath.Join(s.root, "sys", "block", dm, "slaves"), 0o750))
	for _, slave := range slaves {
		s.write(filepath.Join("sys", "block", dm, "slaves", slave), "")
	}
}

// run executes the close script with simulated close failures for names in stuck.
// It returns the script's output and the mapping names logged by either tool.
func (s cryptScene) run(stuck ...string) (string, []string) {
	s.t.Helper()
	log := filepath.Join(s.bin, "closed.log")
	refuse := ""
	for _, name := range stuck {
		refuse += `[ "$2" = "` + name + `" ] && exit 1; `
	}
	for name, body := range map[string]string{
		"cryptsetup": refuse + `echo "$2" >> ` + log,
		"dmsetup":    `echo "$2" >> ` + log,
	} {
		//nolint:gosec // The command stand-ins must be executable.
		require.NoError(s.t, os.WriteFile(filepath.Join(s.bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755))
	}
	cmd := exec.Command("sh", "-c", closeLonghornCryptCommand(s.root)) //nolint:gosec // The test runs a generated script against temporary files.
	cmd.Env = []string{"PATH=" + s.bin + ":/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	require.NoError(s.t, err, string(out))
	var closed []string
	if data, err := os.ReadFile(log); err == nil {
		closed = strings.Fields(string(data))
	}
	return string(out), closed
}

func TestCloseLonghornCryptClosesOnlyMappingsOnLonghornDisks(t *testing.T) {
	s := newCryptScene(t)
	s.disk("sda", "pci0000:00/0000:00:04.0/virtio1/host0/target0:0:0/0:0:0:0")
	s.disk("sdb", "platform/host3/session1/target3:0:0/3:0:0:1")
	s.disk("sdc", "platform/host4/session2/target4:0:0/4:0:0:1")
	s.session("session1", "iqn.2019-10.io.longhorn:pvc-data")
	s.session("session2", "iqn.2001-04.com.example:storage-array")
	s.mapping("dm-0", "pvc-data", "CRYPT-LUKS2-0a1b-pvc-data", "sdb")
	s.mapping("dm-1", "cryptroot", "CRYPT-LUKS2-9f8e-cryptroot", "sda")
	s.mapping("dm-2", "array-crypt", "CRYPT-LUKS2-7d6c-array-crypt", "sdc")
	s.mapping("dm-3", "vg-data", "LVM-abcdef", "sdb")

	out, closed := s.run()

	assert.Equal(t, []string{"pvc-data"}, closed, "only the encrypted mapping on a Longhorn disk is closed")
	assert.Contains(t, out, cryptClosedMarker+" 1 0 0")
}

func TestCloseLonghornCryptCountsAMappingThatStaysOpen(t *testing.T) {
	s := newCryptScene(t)
	s.disk("sdb", "platform/host3/session1/target3:0:0/3:0:0:1")
	s.disk("sdc", "platform/host3/session2/target3:0:0/3:0:0:2")
	s.session("session1", "iqn.2019-10.io.longhorn:pvc-a")
	s.session("session2", "iqn.2019-10.io.longhorn:pvc-b")
	s.mapping("dm-0", "pvc-a", "CRYPT-LUKS2-1111-pvc-a", "sdb")
	s.mapping("dm-1", "pvc-b", "CRYPT-LUKS2-2222-pvc-b", "sdc")

	out, closed := s.run("pvc-b")

	assert.Equal(t, []string{"pvc-a"}, closed)
	assert.Contains(t, out, cryptClosedMarker+" 1 1 0")
}

func TestCloseLonghornCryptCountsAMappingWhoseDiskIsGoneAndLeavesIt(t *testing.T) {
	s := newCryptScene(t)
	s.disk("sdb", "platform/host3/session1/target3:0:0/3:0:0:1")
	s.session("session1", "iqn.2019-10.io.longhorn:pvc-a")
	s.mapping("dm-0", "pvc-a", "CRYPT-LUKS2-1111-pvc-a", "sdb")
	s.mapping("dm-1", "pvc-gone", "CRYPT-LUKS2-3333-pvc-gone")

	out, closed := s.run()

	assert.Equal(t, []string{"pvc-a"}, closed, "a mapping without a disk has no owner kip can verify, so it stays")
	assert.Contains(t, out, cryptClosedMarker+" 1 0 1")
	report := cryptCloseReport(out)
	require.Len(t, report, 2)
	assert.Contains(t, report[1], "1 encrypted mapping whose disk is gone is still open")
	assert.Contains(t, report[1], "reboot")
}

func TestCloseLonghornCryptNeverFallsBackToDmsetup(t *testing.T) {
	s := newCryptScene(t)
	s.disk("sdb", "platform/host3/session1/target3:0:0/3:0:0:1")
	s.session("session1", "iqn.2019-10.io.longhorn:pvc-a")
	s.mapping("dm-0", "pvc-a", "CRYPT-LUKS2-1111-pvc-a", "sdb")

	out, closed := s.run("pvc-a")

	assert.Empty(t, closed, "dmsetup remove skips cryptsetup's key cleanup, so a refused close stays open")
	assert.Contains(t, out, cryptClosedMarker+" 0 1 0")
}

func TestCloseLonghornCryptToleratesAHostWithoutMappings(t *testing.T) {
	s := newCryptScene(t)

	out, closed := s.run()

	assert.Empty(t, closed)
	assert.Contains(t, out, cryptClosedMarker+" 0 0 0")
}

func TestCryptCloseReportSaysWhatClosedAndWhatARebootClears(t *testing.T) {
	assert.Empty(t, cryptCloseReport(cryptClosedMarker+" 0 0 0\n"), "a host without encrypted volumes prints nothing")
	assert.Equal(t, []string{"Closed 2 encrypted Longhorn volumes"}, cryptCloseReport(cryptClosedMarker+" 2 0 0\n"))
	report := cryptCloseReport(cryptClosedMarker + " 1 1 0\n")
	require.Len(t, report, 2)
	assert.Equal(t, "Closed 1 encrypted Longhorn volume", report[0])
	assert.Contains(t, report[1], "1 encrypted Longhorn volume is still open")
	assert.Contains(t, report[1], "reboot")
}

func TestUninstallHostClosesEncryptedVolumesBeforeTheIscsiLogout(t *testing.T) {
	host := &hostScript{}

	require.NoError(t, UninstallHost(host))

	closeAt, logoutAt, killAt := -1, -1, -1
	for i, c := range host.commands {
		switch {
		case strings.Contains(c, cryptClosedMarker) && closeAt < 0:
			closeAt = i
		case strings.Contains(c, "iscsiadm -m node") && logoutAt < 0:
			logoutAt = i
		case strings.Contains(c, "k3s-killall.sh") && killAt < 0:
			killAt = i
		}
	}
	require.GreaterOrEqual(t, closeAt, 0, "the uninstall must close encrypted Longhorn volumes")
	assert.Less(t, killAt, closeAt, "k3s must be stopped first, so its containers no longer hold the volumes")
	assert.Less(t, closeAt, logoutAt, "a mapping closed after the logout sits on a disk that is already gone")
}
