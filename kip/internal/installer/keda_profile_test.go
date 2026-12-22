package installer

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstallKEDASizesTheInterceptorsByProfile(t *testing.T) {
	for profile, want := range map[string]string{ProfileNano: "min: 1", ProfileSmall: "min: 3"} {
		t.Run(profile, func(t *testing.T) {
			host := kedaHost("v1.36.8+k3s1")
			require.NoError(t, InstallKEDA(host, profile))
			all := strings.Join(host.commands, "\n")
			assert.Contains(t, all, "    interceptor:\n      replicas:\n        "+want+"\n")
		})
	}
}

func TestInstallKEDAKeepsItsCRDsOnAReinstall(t *testing.T) {
	// Deleting KEDA's CRDs would delete every ScaledObject in the cluster.
	host := kedaHost("v1.36.8+k3s1")
	require.NoError(t, InstallKEDA(host, ProfileSmall))
	chart := host.commands[1]
	assert.Contains(t, chart, "name: keda\n")
	assert.Contains(t, chart, "    crds:\n      additionalAnnotations:\n        helm.sh/resource-policy: keep\n")
}

// kedaHost answers the Kubernetes version query with gitVersion.
func kedaHost(gitVersion string) *hostScript {
	return &hostScript{reply: func(cmd string) (string, error) {
		if cmd == kubernetesVersionQuery {
			return versionDocument(gitVersion), nil
		}
		return "", nil
	}}
}

// Chart 0.16 lets the interceptor read every ConfigMap in the cluster, and
// Dex keeps console password hashes in one, so the add-on stays on 0.14.
func TestInstallKEDAKeepsTheHTTPAddonOn014(t *testing.T) {
	host := kedaHost("v1.36.8+k3s1")
	require.NoError(t, InstallKEDA(host, ProfileSmall))
	var addon string
	for _, c := range host.commands {
		if strings.Contains(c, "chart: keda-add-ons-http") {
			addon = c
		}
	}
	require.NotEmpty(t, addon, "the HTTP add-on chart was never applied")
	assert.Contains(t, addon, "  version: 0.14.1\n")
	assert.NotContains(t, addon, "images:")
}

func TestInstallKEDASkipsAKubernetesBelowItsFloor(t *testing.T) {
	host := kedaHost("v1.33.7+k3s1")
	err := InstallKEDA(host, ProfileSmall)
	reason, isSkip := skipReasonOf(err)
	require.True(t, isSkip, "got %v", err)
	assert.Contains(t, reason, "KEDA "+kedaVersion+" needs Kubernetes 1.34 or later")
	assert.False(t, host.sent("kubectl apply"), "nothing may be applied below the floor")
}

func TestInstallKEDARunsOnItsKubernetesFloor(t *testing.T) {
	host := kedaHost("v1.34.0+k3s1")
	require.NoError(t, InstallKEDA(host, ProfileSmall))
	assert.True(t, host.sent("chart: keda\n"))
}

func TestInstallKEDAStopsWhenTheKubernetesVersionIsUnreadable(t *testing.T) {
	host := &hostScript{}
	err := InstallKEDA(host, ProfileSmall)
	require.Error(t, err)
	_, isSkip := skipReasonOf(err)
	assert.False(t, isSkip)
	assert.False(t, host.sent("kubectl apply"))
}
