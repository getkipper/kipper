package installer

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"text/template"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// renderKeyMetadata mirrors kubectl by decoding the Secret as JSON and allowing
// missing template keys.
func renderKeyMetadata(t *testing.T, secret string) string {
	t.Helper()
	var obj map[string]any
	require.NoError(t, json.Unmarshal([]byte(secret), &obj))
	tmpl, err := template.New("output").Parse(volumeKeyMetadataTemplate)
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, tmpl.Execute(&out, obj))
	return out.String()
}

func TestVolumeKeyMetadataQueryNeverPrintsTheKey(t *testing.T) {
	secret := `{"metadata":{"labels":{"velero.io/exclude-from-backup":"true"},
		"annotations":{"kubectl.kubernetes.io/last-applied-configuration":"{\"data\":{\"CRYPTO_KEY_VALUE\":\"` + testVolumeKey + `\"}}"}},
		"data":{"CRYPTO_KEY_VALUE":"` + testVolumeKey + `","CRYPTO_KEY_CIPHER":"` + b64("aes-xts-plain64") + `"}}`

	out := renderKeyMetadata(t, secret)

	assert.NotContains(t, out, testVolumeKey)
	assert.NotContains(t, out, "YWVz")
	assert.Equal(t, VolumeKeyMetadata{Exists: true, HoldsKey: true, Labeled: true, LastApplied: true}, ParseVolumeKeyMetadata(out))
}

func TestVolumeKeyMetadataReadsWhatTheSecretLacks(t *testing.T) {
	cases := map[string]struct {
		secret string
		want   VolumeKeyMetadata
	}{
		"no labels, annotations or data": {`{"metadata":{"name":"longhorn-crypto"}}`, VolumeKeyMetadata{Exists: true}},
		"label not true": {`{"metadata":{"labels":{"velero.io/exclude-from-backup":"false"}},"data":{"CRYPTO_KEY_VALUE":"eA=="}}`,
			VolumeKeyMetadata{Exists: true, HoldsKey: true}},
		"empty key": {`{"metadata":{"labels":{"velero.io/exclude-from-backup":"true"}},"data":{"CRYPTO_KEY_VALUE":""}}`,
			VolumeKeyMetadata{Exists: true, Labeled: true}},
		"empty last-applied annotation still counts": {`{"metadata":{"annotations":{"kubectl.kubernetes.io/last-applied-configuration":""}}}`,
			VolumeKeyMetadata{Exists: true, LastApplied: true}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, c.want, ParseVolumeKeyMetadata(renderKeyMetadata(t, c.secret)))
		})
	}
}

func TestVolumeKeyMetadataOfAMissingSecret(t *testing.T) {
	assert.Equal(t, VolumeKeyMetadata{}, ParseVolumeKeyMetadata(""))
	assert.Equal(t, VolumeKeyMetadata{}, ParseVolumeKeyMetadata("Warning: something\n"))
}

func TestVolumeKeyMetadataQueryReadsTheKeySecret(t *testing.T) {
	assert.Contains(t, VolumeKeyMetadataQuery, "-n "+VolumeKeyNamespace+" get secret "+VolumeKeySecret+" ")
	assert.Contains(t, VolumeKeyMetadataQuery, "--ignore-not-found")
	assert.Contains(t, VolumeKeyMetadataQuery, "--request-timeout=")
	assert.NotContains(t, volumeKeyMetadataTemplate, "'", "the template is single-quoted in the shell")
	assert.True(t, strings.HasSuffix(VolumeKeyMetadataQuery, "-o go-template='"+volumeKeyMetadataTemplate+"'"))
}
