package installer

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/mod/semver"

	"github.com/getkipper/kipper/controller/pkg/platform"
)

const minEncryptionLonghornVersion = "v1.12.2"

const (
	csiPluginQuery = `kubectl -n longhorn-system get daemonset longhorn-csi-plugin --ignore-not-found --request-timeout=30s -o jsonpath='{.metadata.generation}{"\t"}{.status.observedGeneration}{"\t"}{.status.desiredNumberScheduled}{"\t"}{.status.updatedNumberScheduled}{"\t"}{.status.numberAvailable}{"\t"}{.spec.template.spec.containers[?(@.name=="longhorn-csi-plugin")].image}'`
	nodePrepQuery  = `kubectl get nodes --request-timeout=30s -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.annotations.kipper\.run/storage-restarts-version}{"\t"}{.metadata.annotations.kipper\.run/storage-restarts-machine}{"\t"}{.status.nodeInfo.machineID}{"\n"}{end}'`
)

// VolumeEncryptionBlockers checks cluster readiness for volume encryption and
// returns blockers with instructions for resolving them. It checks k3s Secrets
// encryption, the Longhorn version or unfinished upgrade, the CSI plugin rollout,
// and node preparation, in that order. Node blockers follow kubectl's node order.
// An empty result with no error means these checks found no blockers. A read or
// parsing error returns nil blockers, so readiness remains unknown.
func VolumeEncryptionBlockers(client CommandRunner) ([]string, error) {
	var blockers []string
	encrypted, err := SecretsEncrypted(client)
	if err != nil {
		return nil, err
	}
	if !encrypted {
		blockers = append(blockers, UnencryptedSecretsAdvice)
	}

	longhorn, err := longhornEncryptionBlockers(client)
	if err != nil {
		return nil, err
	}
	blockers = append(blockers, longhorn...)

	out, err := client.Run(nodePrepQuery)
	if err != nil {
		return nil, failedRead("reading the nodes' storage records", out, err)
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "Warning:") {
			continue
		}
		f := strings.Split(line, "\t")
		for len(f) < 4 {
			f = append(f, "")
		}
		if ok, reason := StorageRestartCoverage(f[1], f[2], f[3]); !ok {
			blockers = append(blockers, fmt.Sprintf("Node %s is not prepared for encrypted volumes (%s). Run 'kip node repair-host'", f[0], reason))
		}
	}
	return blockers, nil
}

// longhornEncryptionBlockers reports an unfinished upgrade or, if none is
// recorded, a Longhorn version that is unknown or below the encryption minimum.
// It then checks the CSI plugin's version and rollout. Blockers follow that order.
// Read or parsing errors return nil blockers, so readiness remains unknown.
func longhornEncryptionBlockers(client CommandRunner) ([]string, error) {
	var blockers []string
	markers, err := ReadLonghornMarkers(client)
	if err != nil {
		return nil, err
	}
	switch {
	case markers.Record != nil:
		blockers = append(blockers, "A Longhorn upgrade is unfinished. Finish it with 'kip upgrade --longhorn'")
	case !atLeastEncryptionVersion(markers.Running):
		blockers = append(blockers, fmt.Sprintf("Volume encryption needs Longhorn %s or later, and this cluster runs %s. Upgrade it with 'kip upgrade --longhorn'", minEncryptionLonghornVersion, describeVersion(markers.Running)))
	}

	csi, err := csiPluginBlocker(client)
	if err != nil {
		return nil, err
	}
	if csi != "" {
		blockers = append(blockers, csi)
	}
	return blockers, nil
}

// csiPluginBlocker returns a blocker if the longhorn-csi-plugin DaemonSet is
// missing, has no desired pods, is still rolling out, or is below the minimum
// Longhorn version. It returns an empty string when ready and an error if the
// status cannot be read or parsed.
func csiPluginBlocker(client CommandRunner) (string, error) {
	out, err := client.Run(csiPluginQuery)
	if err != nil {
		return "", failedRead("reading the longhorn-csi-plugin DaemonSet", out, err)
	}
	line := kubectlLine(out)
	if line == "" {
		return "The longhorn-csi-plugin DaemonSet does not exist yet. Wait until Longhorn has started, then run the command again", nil
	}
	f := strings.Split(line, "\t")
	if len(f) != 6 {
		return "", fmt.Errorf("kip cannot read the longhorn-csi-plugin DaemonSet's status %q", line)
	}
	version, err := LonghornManagerVersion(f[5])
	if err != nil {
		return "", err
	}
	n := make([]int, 5)
	for i := range n {
		if f[i] == "" {
			continue
		}
		if n[i], err = strconv.Atoi(f[i]); err != nil {
			return "", fmt.Errorf("kip cannot read the longhorn-csi-plugin DaemonSet's status %q", line)
		}
	}
	generation, observed, desired, updated, available := n[0], n[1], n[2], n[3], n[4]
	switch {
	case !atLeastEncryptionVersion(version):
		return fmt.Sprintf("The longhorn-csi-plugin DaemonSet runs Longhorn %s, and volume encryption needs %s or later. Upgrade it with 'kip upgrade --longhorn'", version, minEncryptionLonghornVersion), nil
	case desired == 0:
		return "The longhorn-csi-plugin DaemonSet has no pods scheduled yet. Wait until Longhorn has started, then run the command again", nil
	case observed < generation || updated != desired || available != desired:
		return fmt.Sprintf("The longhorn-csi-plugin DaemonSet has not finished rolling out (%d of %d pods updated, %d available). Wait for the rollout to finish, then run the command again. A node that is down holds the rollout until it is back or removed with 'kip node remove'", updated, desired, available), nil
	}
	return "", nil
}

func atLeastEncryptionVersion(version string) bool {
	return semver.IsValid(version) && semver.Compare(version, minEncryptionLonghornVersion) >= 0
}

func describeVersion(version string) string {
	if version == "" {
		return "an unknown version"
	}
	return version
}

// RefuseLocalStorageEncryption returns an error directing local-storage clusters
// to switch to Longhorn, which supports volume encryption. It propagates storage
// mode read errors and returns nil for other modes.
func RefuseLocalStorageEncryption(client CommandRunner) error {
	mode, err := ReadStorageMode(client)
	if err != nil {
		return err
	}
	if platform.StorageMode(mode) == platform.StorageLocal {
		return errors.New("volume encryption covers Longhorn storage only, and this cluster uses local storage. Switch it to Longhorn with 'kip cluster storage longhorn', which turns encryption on for new volumes when k3s encrypts the cluster's Secrets")
	}
	return nil
}
