package installer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseReleaseVersionOrdersNumerically(t *testing.T) {
	a, err := parseReleaseVersion("v1.9.6")
	require.NoError(t, err)
	b, err := parseReleaseVersion("v1.10.0")
	require.NoError(t, err)
	assert.True(t, a.less(b))
	assert.False(t, b.less(a))
	assert.False(t, a.less(a))

	for _, bad := range []string{"", "1.2.3", "v1.2", "v1.2.3-rc.1", "v1.2.3+k3s1", "latest"} {
		_, err := parseReleaseVersion(bad)
		assert.Error(t, err, bad)
	}
}

func TestImageTag(t *testing.T) {
	for image, want := range map[string]string{
		"quay.io/jetstack/cert-manager-controller:v1.17.2": "v1.17.2",
		"ghcr.io/dexidp/dex:v2.46.1@sha256:0123":           "v2.46.1",
		"localhost:5000/dex:v2.46.1":                       "v2.46.1",
		"localhost:5000/dex":                               "",
		"ghcr.io/dexidp/dex@sha256:0123":                   "",
		"dex":                                              "",
	} {
		assert.Equal(t, want, imageTag(image), image)
	}
}
