package installer

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestNodeShutdownStopsWorkloadsBeforeLonghorn(t *testing.T) {
	var kubelet struct {
		Kind   string `yaml:"kind"`
		Groups []struct {
			Priority int64 `yaml:"priority"`
			Seconds  int   `yaml:"shutdownGracePeriodSeconds"`
		} `yaml:"shutdownGracePeriodByPodPriority"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(nodeShutdownKubeletConfig), &kubelet))
	assert.Equal(t, "KubeletConfiguration", kubelet.Kind)
	require.Len(t, kubelet.Groups, 3)
	assert.True(t, sort.SliceIsSorted(kubelet.Groups, func(i, j int) bool { return kubelet.Groups[i].Priority < kubelet.Groups[j].Priority }))
	assert.Zero(t, kubelet.Groups[0].Priority)

	total := 0
	for _, g := range kubelet.Groups {
		total += g.Seconds
	}
	assert.Equal(t, nodeShutdownSeconds, total)
	assert.Contains(t, nodeShutdownLogindConfig, "InhibitDelayMaxSec=80\n", "the logind delay must cover all three shutdown periods")
}

func TestNodeShutdownLogindDropInOverridesUbuntus(t *testing.T) {
	assert.Greater(t, nodeShutdownLogindDropIn, "unattended-upgrades-logind-maxdelay.conf", "the last drop-in by name wins")
	assert.Greater(t, nodeShutdownLogindDropIn, "99-kubelet.conf")
}

func TestNodeShutdownCommandWritesItsFilesOnce(t *testing.T) {
	dir := t.TempDir()
	paths := nodeShutdownPaths{
		agent:   filepath.Join(dir, "k3s", "agent"),
		kubelet: filepath.Join(dir, "k3s", "agent", "etc", "50-kipper-shutdown.conf"),
		logind:  filepath.Join(dir, "logind", "zz-kipper-shutdown.conf"),
		unit:    filepath.Join(dir, "system", storageLogoutUnit),
		script:  filepath.Join(dir, "kipper", "storage-logout.sh"),
	}
	run := func() string {
		stub := "systemctl() { echo \"systemctl $*\"; }\n"
		out, err := exec.Command("sh", "-c", stub+nodeShutdownCommand(paths)).CombinedOutput()
		require.NoError(t, err, string(out))
		return string(out)
	}
	out := run()
	assert.Contains(t, out, "systemctl kill -s HUP systemd-logind")
	assert.NotContains(t, out, "reload systemd-logind", "it fails before systemd 253 and stops the install")
	agent, err := os.Stat(paths.agent)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), agent.Mode().Perm(), "the agent directory holds the node's keys")
	assert.Contains(t, out, "systemctl enable --now "+storageLogoutUnit)

	for path, want := range map[string]struct {
		content string
		mode    os.FileMode
	}{
		paths.kubelet: {nodeShutdownKubeletConfig, 0o600},
		paths.logind:  {nodeShutdownLogindConfig, 0o644},
		paths.unit:    {storageLogoutUnitText, 0o644},
		paths.script:  {storageLogoutScript("/sys/class/iscsi_session"), 0o644},
	} {
		saved, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, want.content, string(saved))
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, want.mode, info.Mode().Perm(), path)
	}

	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(paths.kubelet, old, old))
	run()
	info, err := os.Stat(paths.kubelet)
	require.NoError(t, err)
	assert.True(t, info.ModTime().Equal(old), "a rewritten file would restart k3s on every run")
}

func TestStorageLogoutLeavesWorkingAndForeignSessions(t *testing.T) {
	sessions := t.TempDir()
	for name, s := range map[string][2]string{
		"session3": {"FAILED", "iqn.2019-10.io.longhorn:pvc-1"},
		"session4": {"LOGGED_IN", "iqn.2019-10.io.longhorn:pvc-2"},
		"session5": {"FAILED", "iqn.2005-10.org.example:storage"},
	} {
		require.NoError(t, os.Mkdir(filepath.Join(sessions, name), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(sessions, name, "state"), []byte(s[0]+"\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(sessions, name, "targetname"), []byte(s[1]+"\n"), 0o600))
	}
	run := func(dir string) string {
		out, err := exec.Command("sh", "-c", "iscsiadm() { echo \"iscsiadm $*\"; return 1; }\n"+storageLogoutScript(dir)).CombinedOutput()
		require.NoError(t, err, string(out))
		return string(out)
	}
	assert.Equal(t, "iscsiadm -m session -r 3 -u\n", run(sessions))
	assert.Empty(t, run(filepath.Join(sessions, "none")), "a host without iSCSI sessions")
}

func TestPrepareNodeOSSetsUpOrderlyShutdownForEveryStorageMode(t *testing.T) {
	for _, longhorn := range []bool{true, false} {
		host := &routedRunner{routes: []route{{contains: "cat /etc/os-release", out: "ID=debian\nVERSION_ID=\"13\"\n"}}}
		require.NoError(t, prepareNodeOS(host, false, longhorn))
		assert.True(t, host.ran(nodeShutdownKubeletDropIn), strings.Join(host.commands, "\n"))
	}
}

func TestApplyKubeletSettingsChecksTheShutdownDropIn(t *testing.T) {
	host := &routedRunner{}
	_, err := ApplyKubeletSettings(host, func(string) {})
	require.NoError(t, err)
	written, checked := -1, -1
	for i, c := range host.commands {
		if strings.Contains(c, "InhibitDelayMaxSec") {
			written = i
		}
		if strings.Contains(c, "ExecMainStartTimestamp") && strings.Contains(c, nodeShutdownKubeletDropIn) {
			checked = i
		}
	}
	assert.True(t, written >= 0 && written < checked, "k3s must restart after logind has the new limit\n%s", strings.Join(host.commands, "\n"))
}

func TestOnlyKippersDropInLeavesAHostFresh(t *testing.T) {
	root := filepath.Join(t.TempDir(), "k3s")
	sample := func() string {
		out, err := exec.Command("sh", "-c", k3sFreshnessCommand(root)).CombinedOutput()
		require.NoError(t, err)
		return strings.TrimSpace(string(out))
	}
	assert.Equal(t, "fresh", sample(), "no k3s directory")

	dropIn := filepath.Join(root, "agent", "etc", "kubelet.conf.d", nodeShutdownKubeletDropIn)
	require.NoError(t, os.MkdirAll(filepath.Dir(dropIn), 0o750))
	require.NoError(t, os.WriteFile(dropIn, []byte("x"), 0o600))
	assert.Equal(t, "fresh", sample(), "an install that failed before k3s started can run again")

	require.NoError(t, os.WriteFile(filepath.Join(root, "agent", "client-ca.crt"), []byte("x"), 0o600))
	assert.Equal(t, "existing", sample())

	moved := root + "-moved"
	require.NoError(t, os.Rename(root, moved))
	require.NoError(t, os.Symlink(moved, root))
	assert.Equal(t, "existing", sample(), "the data directory was moved to another disk")
}
