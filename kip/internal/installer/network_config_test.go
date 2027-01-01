package installer

import (
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// k3sInstallHost simulates a fresh or existing Ubuntu installation for InstallK3s.
type k3sInstallHost struct {
	installed     bool
	version       string
	backend       string
	addrs         string
	route         string
	external      string
	configErr     bool
	encryptionKey bool
	resetOpen     bool
	running       string
	commands      []string
	config        string
	locked        []string
}

func (h *k3sInstallHost) Run(cmd string) (string, error) {
	if strings.HasPrefix(cmd, "exec 9>"+apiServerLockPath+".guard") {
		if strings.Contains(cmd, "mkdir "+apiServerLockPath) {
			return lockAcquiredMarker + "\n", nil
		}
		if strings.Contains(cmd, "rm -rf "+apiServerLockPath) {
			return "", nil
		}
		cmd = unfence(cmd)
		h.locked = append(h.locked, cmd)
	}
	h.commands = append(h.commands, cmd)
	switch cmd {
	case "cat /etc/os-release":
		return "ID=ubuntu\nID_LIKE=debian\nVERSION_ID=\"26.04\"\n", nil
	case k3sVersionProbeCmd:
		if h.version != "" {
			return "k3s version " + h.version + " (abc)\n", nil
		}
		if h.installed {
			return "k3s version " + k3sVersion + " (abc)\n", nil
		}
		return "KIP_K3S_ABSENT\n", nil
	case "ip -o -4 addr show":
		return h.addrs, nil
	case "ip -4 -o route get 203.0.113.10":
		if h.route == "" {
			return "", errors.New("exit status 2")
		}
		return h.route, nil
	}
	if strings.Contains(cmd, "get deploy velero") && h.resetOpen {
		return veleroStoppedByReset + "|0", nil
	}
	if cmd == runningK3sVersionCmd {
		return `{"major":"1","gitVersion":"` + h.running + `"}`, nil
	}
	if strings.HasPrefix(cmd, "test ! -f /etc/rancher/k3s/config.yaml") {
		if h.configErr {
			return "Permission denied", errors.New("exit status 1")
		}
		return h.external, nil
	}
	if strings.HasPrefix(cmd, "test -f "+encryptionConfigPath) {
		if h.encryptionKey {
			return "yes\n", nil
		}
		return "no\n", nil
	}
	if strings.Contains(cmd, "backend-type") {
		if h.backend == "" {
			return "wireguard\n", nil
		}
		return h.backend + "\n", nil
	}
	return "", nil
}

func (h *k3sInstallHost) RunStdin(cmd string, in io.Reader) (string, error) {
	if unfence(cmd) == replaceK3sConfigScript {
		body, err := io.ReadAll(in)
		if err != nil {
			return "", err
		}
		h.config = string(body)
	}
	return h.Run(cmd)
}

func (h *k3sInstallHost) index(fragment string) int {
	for i, c := range h.commands {
		if strings.Contains(c, fragment) {
			return i
		}
	}
	return -1
}

// Worker joins use temporary bootstrap tokens, so installation needs no static agent token.
func TestInstallK3sWritesNoAgentToken(t *testing.T) {
	for _, installed := range []bool{false, true} {
		h := &k3sInstallHost{installed: installed}

		require.NoError(t, InstallK3s(h, "203.0.113.10", nil, installed, false, StorageLonghorn))

		for _, c := range h.commands {
			assert.NotContains(t, c, "agent-token", "installed=%v", installed)
		}
		assert.Equal(t, -1, h.index(k3sNetworkConfigPath), "installed=%v", installed)
	}
}

func TestWithoutOutputDropsTheRunnersOutput(t *testing.T) {
	err := withoutOutput(fmt.Errorf("running cat: %w: agent-token: secret-test-value", errors.New("exit status 255")))

	assert.EqualError(t, err, "exit status 255")
}

func (h *k3sInstallHost) k3sConfig(t *testing.T) string {
	t.Helper()
	require.NotEmpty(t, h.config, "the k3s config was never written")
	return h.config
}

const (
	privateAddrs = "1: lo    inet 127.0.0.1/8 scope host lo\n2: ens5    inet 172.31.28.180/20 brd 172.31.31.255 scope global dynamic ens5\n"
	publicAddrs  = "1: lo    inet 127.0.0.1/8 scope host lo\n2: eth0    inet 203.0.113.10/32 scope global dynamic eth0\n"
	privateRoute = "203.0.113.10 via 172.31.16.1 dev ens5 src 172.31.28.180 uid 0 \\    cache \n"
)

// Behind NAT, advertising the external address lets DNS checks use it instead
// of the private address on the node's interface.
func TestInstallK3sAdvertisesANATAddressAsExternal(t *testing.T) {
	h := &k3sInstallHost{addrs: privateAddrs, route: privateRoute}

	require.NoError(t, InstallK3s(h, "203.0.113.10", nil, false, false, StorageLonghorn))

	assert.Contains(t, h.k3sConfig(t), "node-external-ip: 203.0.113.10\n")
}

// k3s advertises the API server on node-external-ip unless advertise-address
// says otherwise. Pods reach the API through that address, and a host behind
// NAT often cannot reach its own public address.
func TestInstallK3sKeepsAdvertisingTheAPIOnThePrivateAddressBehindNAT(t *testing.T) {
	h := &k3sInstallHost{addrs: privateAddrs, route: privateRoute}

	require.NoError(t, InstallK3s(h, "203.0.113.10", nil, false, false, StorageLonghorn))

	assert.Contains(t, h.k3sConfig(t), "advertise-address: 172.31.28.180\n")
}

// Advertising only the external address would also move the API endpoint there,
// so a fresh install leaves both settings unset when the source address is unknown.
func TestInstallK3sSkipsTheExternalAddressWhenThePrivateOneIsUnknown(t *testing.T) {
	for _, route := range []string{"", "203.0.113.10 dev ens5 uid 0\n", "203.0.113.10 via 172.31.16.1 dev ens5 src fe80::1 uid 0\n"} {
		h := &k3sInstallHost{addrs: privateAddrs, route: route}

		require.NoError(t, InstallK3s(h, "203.0.113.10", nil, false, false, StorageLonghorn))

		assert.NotContains(t, h.k3sConfig(t), "node-external-ip", "route %q", route)
		assert.NotContains(t, h.k3sConfig(t), "advertise-address", "route %q", route)
	}
}

func TestInstallK3sLeavesALocalAddressAlone(t *testing.T) {
	h := &k3sInstallHost{addrs: publicAddrs}

	require.NoError(t, InstallK3s(h, "203.0.113.10", nil, false, false, StorageLonghorn))

	assert.NotContains(t, h.k3sConfig(t), "node-external-ip")
}

func TestInstallK3sResolvesAHostName(t *testing.T) {
	lookup := lookupHostIPs
	t.Cleanup(func() { lookupHostIPs = lookup })
	lookupHostIPs = func(string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("2001:db8::1"), net.ParseIP("203.0.113.10")}, nil
	}
	h := &k3sInstallHost{addrs: privateAddrs, route: privateRoute}

	require.NoError(t, InstallK3s(h, "server.example.com", nil, false, false, StorageLonghorn))

	assert.Contains(t, h.k3sConfig(t), "node-external-ip: 203.0.113.10\n")
}

// An empty address list leaves NAT detection inconclusive, so kip avoids
// advertising an unverified external address.
func TestInstallK3sSkipsTheExternalAddressWhenTheListIsUnreadable(t *testing.T) {
	h := &k3sInstallHost{}

	require.NoError(t, InstallK3s(h, "203.0.113.10", nil, false, false, StorageLonghorn))

	assert.NotContains(t, h.k3sConfig(t), "node-external-ip")
}

// Inconclusive detection preserves the last install's external address because
// rewriting the config without that setting would remove it.
func TestInstallK3sKeepsTheExternalAddressWhenTheListIsUnreadable(t *testing.T) {
	for _, host := range []string{"203.0.113.10", "2001:db8::10"} {
		h := &k3sInstallHost{installed: true, external: "disable:\n  - traefik\nnode-external-ip: \"203.0.113.10\" # public NAT address\n"}

		require.NoError(t, InstallK3s(h, host, nil, true, false, StorageLonghorn))

		assert.Contains(t, h.k3sConfig(t), "node-external-ip: 203.0.113.10\n", "host %s", host)
	}
}

func TestInstallK3sKeepsBothAddressesWhenThePrivateOneIsUnknownOnARerun(t *testing.T) {
	h := &k3sInstallHost{installed: true, addrs: privateAddrs, external: "advertise-address: 172.31.28.180\nnode-external-ip: 203.0.113.10\n"}

	require.NoError(t, InstallK3s(h, "203.0.113.10", nil, true, false, StorageLonghorn))

	assert.Contains(t, h.k3sConfig(t), "advertise-address: 172.31.28.180\nnode-external-ip: 203.0.113.10\n")
}

func TestInstallK3sKeepsTheAdvertisedAddressWhenTheListIsUnreadable(t *testing.T) {
	h := &k3sInstallHost{installed: true, external: "advertise-address: 172.31.28.180\nnode-external-ip: 203.0.113.10\n"}

	require.NoError(t, InstallK3s(h, "203.0.113.10", nil, true, false, StorageLonghorn))

	assert.Contains(t, h.k3sConfig(t), "advertise-address: 172.31.28.180\nnode-external-ip: 203.0.113.10\n")
}

// k3s accepts lists and dual-stack values, so kip preserves the existing form.
func TestInstallK3sKeepsAnyExistingExternalAddressForm(t *testing.T) {
	for existing, want := range map[string]string{
		"node-external-ip:\n  - 203.0.113.10\n":         "node-external-ip:\n- 203.0.113.10\n",
		"node-external-ip: 2001:db8::20\n":              "node-external-ip: 2001:db8::20\n",
		"node-external-ip: 203.0.113.10,2001:db8::20\n": "node-external-ip: 203.0.113.10,2001:db8::20\n",
	} {
		h := &k3sInstallHost{installed: true, external: existing}

		require.NoError(t, InstallK3s(h, "2001:db8::20", nil, true, false, StorageLonghorn))

		assert.Contains(t, h.k3sConfig(t), want, "existing %q", existing)
	}
}

// The installer checks the binary, service, and environment files for changes.
// An interrupted run can leave the new configuration on disk while k3s still
// uses the old settings, so kip forces a restart on every rerun.
func TestInstallK3sRestartsK3sOnARerun(t *testing.T) {
	unchanged := renderK3sConfig("203.0.113.10", wireguardBackend, "", true)
	for _, tc := range []struct {
		name, existing     string
		installed, restart bool
	}{
		{name: "changed", installed: true, existing: "tls-san:\n  - \"203.0.113.10\"\n", restart: true},
		{name: "unchanged", installed: true, existing: unchanged, restart: true},
		{name: "fresh", installed: false},
	} {
		h := &k3sInstallHost{installed: tc.installed, addrs: publicAddrs, external: tc.existing}

		require.NoError(t, InstallK3s(h, "203.0.113.10", nil, tc.installed, false, StorageLonghorn))

		i := h.index("get.k3s.io")
		require.NotEqual(t, -1, i, tc.name)
		assert.Equal(t, tc.restart, strings.HasSuffix(h.commands[i], "&& systemctl restart k3s"), tc.name)
		assert.Equal(t, tc.restart, strings.Contains(h.commands[i], "INSTALL_K3S_SKIP_START=true"), tc.name)
	}
}

func TestInstallK3sWaitsForAnUnfinishedRepositoryKeyResetBeforeMovingK3s(t *testing.T) {
	h := &k3sInstallHost{installed: true, version: "v1.36.2+k3s1", running: "v1.36.2+k3s1", addrs: publicAddrs, resetOpen: true}

	err := InstallK3s(h, "203.0.113.10", nil, true, false, StorageLonghorn)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "kip backup repository-key reset")
	assert.Equal(t, -1, h.index("get.k3s.io"))
	assert.Empty(t, h.config, "nothing is written before the check")

	replaced := &k3sInstallHost{installed: true, running: "v1.36.2+k3s1", addrs: publicAddrs, resetOpen: true}
	err = InstallK3s(replaced, "203.0.113.10", nil, true, false, StorageLonghorn)
	require.Error(t, err, "an interrupted update replaced the binary, and the restart would load it")
	assert.Equal(t, -1, replaced.index("get.k3s.io"))

	same := &k3sInstallHost{installed: true, running: k3sVersion, addrs: publicAddrs, resetOpen: true}
	require.NoError(t, InstallK3s(same, "203.0.113.10", nil, true, false, StorageLonghorn), "a restart on the same k3s applies no chart")
}

func TestInstallK3sRestartsK3sItLeavesAtItsVersionOnARerun(t *testing.T) {
	newer := "v1.99.0+k3s1"
	h := &k3sInstallHost{installed: true, version: newer, addrs: publicAddrs, external: "tls-san:\n  - \"203.0.113.10\"\n"}

	require.NoError(t, InstallK3s(h, "203.0.113.10", nil, true, false, StorageLonghorn))

	assert.Equal(t, -1, h.index("get.k3s.io"))
	assert.NotEqual(t, -1, h.index("systemctl restart k3s"))
}

func TestInstallK3sStopsWhenTheExistingConfigIsUnreadable(t *testing.T) {
	h := &k3sInstallHost{installed: true, configErr: true}

	err := InstallK3s(h, "203.0.113.10", nil, true, false, StorageLonghorn)

	require.Error(t, err)
	assert.Empty(t, h.config, "an unreadable config must not be overwritten")
}

// With several IPv4 addresses, kip cannot tell which one SSH reached.
func TestInstallK3sSkipsAnAmbiguousHostName(t *testing.T) {
	lookup := lookupHostIPs
	t.Cleanup(func() { lookupHostIPs = lookup })
	lookupHostIPs = func(string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("203.0.113.10"), net.ParseIP("203.0.113.11")}, nil
	}
	h := &k3sInstallHost{addrs: privateAddrs}

	require.NoError(t, InstallK3s(h, "server.example.com", nil, false, false, StorageLonghorn))

	assert.NotContains(t, h.k3sConfig(t), "node-external-ip")
}
