package serving

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getkipper/kipper/controller/pkg/dexcfg"
)

func TestTwoFactorSignInRoutesCodesThroughConsoleAPI(t *testing.T) {
	s := specFor(PhaseCuttingOver)
	s.RequireTwoFactor = true
	objs, err := Render(s, Carry{ExistingDexConfig: dexFixture})
	require.NoError(t, err)

	cfg, err := dexcfg.Load(objs.DexConfigYAML)
	require.NoError(t, err)
	assert.True(t, cfg.RequiresTwoFactor())

	require.Len(t, objs.Ingresses, 4)
	codes := objs.Ingresses[0]
	assert.Equal(t, SignInCodesIngressName, codes.Name)
	assert.Equal(t, ruleHosts(&objs.Ingresses[3]), ruleHosts(&codes), "a Dex host without this route would take codes without a limit")
	assert.Equal(t, ruleHosts(&codes), tlsHosts(&codes))
	assert.Empty(t, codes.Spec.TLS[0].SecretName)
	assert.NotContains(t, codes.Annotations, clusterIssuerAnnotation)
	var paths []string
	for _, path := range codes.Spec.Rules[0].HTTP.Paths {
		paths = append(paths, path.Path)
		assert.Equal(t, "console-api", path.Backend.Service.Name)
	}
	assert.Equal(t, []string{"/dex/mfa", "/dex/auth/local/login"}, paths)

	s.RequireTwoFactor = false
	off, err := Render(s, Carry{ExistingDexConfig: objs.DexConfigYAML})
	require.NoError(t, err)
	assert.Len(t, off.Ingresses, 3)
	assert.NotContains(t, off.DexConfigYAML, "mfa")
}
