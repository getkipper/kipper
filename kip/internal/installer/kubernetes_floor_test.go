package installer

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// skipReasonOf returns the reason of a componentSkipped error, and false for any
// other error.
func skipReasonOf(err error) (string, bool) {
	var s *componentSkipped
	if errors.As(err, &s) {
		return s.reason, true
	}
	return "", false
}

func versionDocument(gitVersion string) string {
	return `{"major": "1", "minor": "36", "gitVersion": "` + gitVersion + `", "platform": "linux/amd64"}`
}

func TestKubernetesFloorAllowsItsMinorAndLater(t *testing.T) {
	floor := kubernetesFloor{component: "KEDA 2.21.2", major: 1, minor: 34}
	for _, v := range []string{"v1.34.0+k3s1", "v1.34.9", "v1.36.8+k3s1", "v2.0.0", "v1.34.0-rc.1+k3s1", "v1.35.0-beta.0", "v1.34.2-gke.1014001", "v1.34.1-eks-a737599", "v1.35.0-alpha.0.881+3a2b1c-dirty"} {
		assert.NoError(t, floor.check(versionDocument(v)), v)
	}
	assert.NoError(t, floor.check("sudo: unable to resolve host node1\n"+versionDocument("v1.36.8+k3s1")+"\n"), "a stderr line next to the document")
}

func TestKubernetesFloorSkipsOlderMinors(t *testing.T) {
	floor := kubernetesFloor{component: "KEDA 2.21.2", major: 1, minor: 34}
	err := floor.check(versionDocument("v1.33.7+k3s1"))
	reason, isSkip := skipReasonOf(err)
	require.True(t, isSkip, "an older Kubernetes must skip, not fail: %v", err)
	assert.Contains(t, reason, "v1.33.7+k3s1")
	assert.Contains(t, reason, "KEDA 2.21.2 needs Kubernetes 1.34 or later")
	assert.Contains(t, reason, "one minor at a time")

	_, isSkip = skipReasonOf(floor.check(versionDocument("v1.33.0-rc.1+k3s1")))
	assert.True(t, isSkip, "a release candidate counts as its minor")
}

func TestKubernetesFloorRefusesAnUnreadableVersion(t *testing.T) {
	floor := kubernetesFloor{component: "KEDA 2.21.2", major: 1, minor: 34}
	for _, out := range []string{"", "error: the server could not find the requested resource", versionDocument("1.36.8"),
		`{"gitVersion":"v1.34.0"`, versionDocument("v1.34."), versionDocument("v1.99999999999999999999.0"),
		versionDocument("v1.34.0-rc..1+k3s1"), versionDocument("v1.34.0-."), versionDocument("v1.34.0-rc.01"), versionDocument("v1.34.0+k3s1."),
		versionDocument("v01.34.0"), versionDocument("v1.034.0"), versionDocument("v1.34.00")} {
		err := floor.check(out)
		require.Error(t, err, out)
		_, isSkip := skipReasonOf(err)
		assert.False(t, isSkip, "an unreadable version must stop, not pass as a skip: %q", out)
	}
}

func TestKubernetesFloorReadsTheAPIServerVersion(t *testing.T) {
	host := &hostScript{reply: func(cmd string) (string, error) {
		if cmd == kubernetesVersionQuery {
			return versionDocument("v1.33.1+k3s1"), nil
		}
		return "", nil
	}}
	floor := kubernetesFloor{component: "KEDA 2.21.2", major: 1, minor: 34}
	_, isSkip := skipReasonOf(floor.require(host))
	assert.True(t, isSkip)
	assert.Equal(t, []string{kubernetesVersionQuery}, host.commands)
}
