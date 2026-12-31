package installer

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readyCluster supplies command output for VolumeEncryptionBlockers.
// Setting fail to a route name makes that read fail.
type readyCluster struct {
	secrets, hop, running, csi, nodes string
	fail                              string
}

func healthyReadyCluster() *readyCluster {
	return &readyCluster{
		secrets: "Encryption Status: Enabled\nCurrent Rotation Stage: reencrypt_finished\nServer Encryption Hashes: All hashes match\n",
		running: "v1.12.2",
		csi:     "7\t7\t2\t2\t2\tlonghornio/longhorn-manager:v1.12.2",
		nodes:   nodesOnVersion(StorageRestartConfigVersion, "m-2"),
	}
}

func (c *readyCluster) Run(command string) (string, error) {
	route := map[string]string{
		"k3s secrets-encrypt status":             "secrets",
		"get configmap " + LonghornHopRecordName: "hop",
		"kubectl get crd":                        "crd",
		"get daemonset longhorn-manager":         "manager",
		"current-longhorn-version":               "running",
		"get daemonset longhorn-csi-plugin":      "csi",
		"kubectl get nodes":                      "nodes",
	}
	for needle, name := range route {
		if !strings.Contains(command, needle) {
			continue
		}
		if c.fail == name {
			return "", errors.New(name + " failed")
		}
		switch name {
		case "secrets":
			return c.secrets, nil
		case "hop":
			return c.hop, nil
		case "crd":
			return "customresourcedefinition.apiextensions.k8s.io/settings.longhorn.io\n", nil
		case "manager":
			return "longhornio/longhorn-manager:" + c.running, nil
		case "running":
			return c.running, nil
		case "csi":
			return c.csi, nil
		case "nodes":
			return c.nodes, nil
		}
	}
	return "", errors.New("unexpected command: " + command)
}

// nodesOnVersion pairs a fully configured server with a worker whose
// recorded settings version and machine ID can differ from the current ones.
func nodesOnVersion(worker, recorded string) string {
	return "server-1\t" + StorageRestartConfigVersion + "\tm-1\tm-1\nworker-1\t" + worker + "\tm-2\t" + recorded + "\n"
}

func (c *readyCluster) RunStdin(command string, _ io.Reader) (string, error) {
	return c.Run(command)
}

func TestVolumeEncryptionBlockersFindNothingOnAReadyCluster(t *testing.T) {
	for _, version := range []string{"v1.12.2", "v1.12.10", "v1.13.0"} {
		c := healthyReadyCluster()
		c.running = version
		c.csi = "7\t7\t2\t2\t2\tlonghornio/longhorn-manager:" + version
		blockers, err := VolumeEncryptionBlockers(c)
		require.NoError(t, err, version)
		assert.Empty(t, blockers, version)
	}
}

func TestVolumeEncryptionBlockersNameEachUnmetCondition(t *testing.T) {
	cases := map[string]struct {
		edit func(*readyCluster)
		want string
	}{
		"plaintext Secrets": {func(c *readyCluster) {
			c.secrets = "Encryption Status: Disabled, no configuration file found\n"
		}, "Run 'kip cluster encrypt-secrets'"},
		"unfinished hop": {func(c *readyCluster) {
			c.hop = "v1.11.3\tv1.12.2\t2026-11-09T10:00:00Z\t\t"
		}, "A Longhorn upgrade is unfinished. Finish it with 'kip upgrade --longhorn'"},
		"old Longhorn": {func(c *readyCluster) {
			c.running = "v1.12.1"
			c.csi = "7\t7\t2\t2\t2\tlonghornio/longhorn-manager:v1.12.1"
		}, "Volume encryption needs Longhorn v1.12.2 or later, and this cluster runs v1.12.1. Upgrade it with 'kip upgrade --longhorn'"},
		"older minor": {func(c *readyCluster) {
			c.running = "v1.11.3"
			c.csi = "7\t7\t2\t2\t2\tlonghornio/longhorn-manager:v1.11.3"
		}, "this cluster runs v1.11.3"},
		"no CSI plugin": {func(c *readyCluster) { c.csi = "" }, "The longhorn-csi-plugin DaemonSet does not exist"},
		"no CSI pods scheduled": {func(c *readyCluster) {
			c.csi = "1\t1\t0\t0\t0\tlonghornio/longhorn-manager:v1.12.2"
		}, "The longhorn-csi-plugin DaemonSet has no pods scheduled yet"},
		"rollout pending": {func(c *readyCluster) {
			c.csi = "8\t7\t2\t1\t1\tlonghornio/longhorn-manager:v1.12.2"
		}, "The longhorn-csi-plugin DaemonSet has not finished rolling out (1 of 2 pods updated, 1 available). Wait for the rollout to finish, then run the command again. A node that is down holds the rollout until it is back or removed with 'kip node remove'"},
		"new generation not observed": {func(c *readyCluster) {
			c.csi = "8\t7\t2\t2\t2\tlonghornio/longhorn-manager:v1.12.2"
		}, "has not finished rolling out (2 of 2 pods updated, 2 available)"},
		"pod not updated": {func(c *readyCluster) {
			c.csi = "7\t7\t2\t1\t2\tlonghornio/longhorn-manager:v1.12.2"
		}, "has not finished rolling out (1 of 2 pods updated, 2 available)"},
		"old CSI image": {func(c *readyCluster) {
			c.csi = "7\t7\t2\t2\t2\tlonghornio/longhorn-manager:v1.12.1"
		}, "The longhorn-csi-plugin DaemonSet runs Longhorn v1.12.1"},
		"unprepared node": {func(c *readyCluster) {
			c.nodes = nodesOnVersion("2", "m-2")
		}, "Node worker-1 is not prepared for encrypted volumes (configured with an older version). Run 'kip node repair-host'"},
		"reimaged node": {func(c *readyCluster) {
			c.nodes = nodesOnVersion(StorageRestartConfigVersion, "m-9")
		}, "Node worker-1 is not prepared for encrypted volumes (reimaged since it was configured)"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			cluster := healthyReadyCluster()
			c.edit(cluster)
			blockers, err := VolumeEncryptionBlockers(cluster)
			require.NoError(t, err)
			require.NotEmpty(t, blockers)
			assert.Contains(t, strings.Join(blockers, "\n"), c.want)
		})
	}
}

func TestVolumeEncryptionBlockersListEveryBlockerInAFixedOrder(t *testing.T) {
	c := healthyReadyCluster()
	c.secrets = "Encryption Status: Disabled, no configuration file found\n"
	c.running = "v1.11.3"
	c.csi = "7\t7\t2\t2\t2\tlonghornio/longhorn-manager:v1.11.3"
	c.nodes = "server-1\t\t\tm-1\nworker-1\t2\tm-2\tm-2\n"
	blockers, err := VolumeEncryptionBlockers(c)
	require.NoError(t, err)
	require.Len(t, blockers, 5)
	assert.Contains(t, blockers[0], "encrypt-secrets")
	assert.Contains(t, blockers[1], "v1.11.3")
	assert.Contains(t, blockers[2], "longhorn-csi-plugin")
	assert.Contains(t, blockers[3], "Node server-1")
	assert.Contains(t, blockers[4], "Node worker-1")
}

func TestVolumeEncryptionBlockersReturnAnErrorWhenAReadFails(t *testing.T) {
	for _, read := range []string{"secrets", "hop", "running", "csi", "nodes"} {
		c := healthyReadyCluster()
		c.fail = read
		_, err := VolumeEncryptionBlockers(c)
		assert.Error(t, err, read)
	}
	c := healthyReadyCluster()
	c.csi = "7\t7\t2\t2\t2\tsomewhere/else:latest"
	_, err := VolumeEncryptionBlockers(c)
	assert.Error(t, err, "an image kip cannot read a version from")
}

func TestEnableRefusesALocalStorageClusterWithOneRemedy(t *testing.T) {
	h := &drainHost{replies: map[string]string{"get platformconfig platform": "local"}}
	err := RefuseLocalStorageEncryption(h)
	require.Error(t, err)
	assert.Equal(t, "volume encryption covers Longhorn storage only, and this cluster uses local storage. Switch it to Longhorn with 'kip cluster storage longhorn', which turns encryption on for new volumes when k3s encrypts the cluster's Secrets", err.Error())

	h = &drainHost{replies: map[string]string{"get platformconfig platform": "longhorn"}}
	require.NoError(t, RefuseLocalStorageEncryption(h))
}
