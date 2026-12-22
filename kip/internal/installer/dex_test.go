package installer

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"
)

func TestGenerateSecret(t *testing.T) {
	secret1, err := generateSecret(32)
	require.NoError(t, err)
	assert.Len(t, secret1, 64) // 32 bytes = 64 hex chars

	secret2, err := generateSecret(32)
	require.NoError(t, err)

	assert.NotEqual(t, secret1, secret2, "consecutive secrets should be unique")
}

func TestGenerateSecretLength(t *testing.T) {
	tests := []struct {
		bytes  int
		hexLen int
	}{
		{16, 32},
		{32, 64},
		{64, 128},
	}

	for _, tt := range tests {
		secret, err := generateSecret(tt.bytes)
		require.NoError(t, err)
		assert.Len(t, secret, tt.hexLen)
	}
}

func TestDexManifestSetsExplicitTokenLifetimes(t *testing.T) {
	// The expiry block is the platform's session policy; a Dex default
	// slipping back in silently would change session and token exposure
	// windows without anyone deciding it.
	assert.Contains(t, dexManifestTemplate, "expiry:")
	assert.Contains(t, dexManifestTemplate, `idTokens: "15m"`,
		"ID tokens are cluster credentials once the authenticator lands; their lifetime is the whole revocation story")
	assert.Contains(t, dexManifestTemplate, `authRequests: "10m"`)
	assert.Contains(t, dexManifestTemplate, `reuseInterval: "30s"`)
	assert.Contains(t, dexManifestTemplate, `validIfNotUsedFor: "168h"`)
	assert.Contains(t, dexManifestTemplate, `absoluteLifetime: "720h"`)
	assert.NotContains(t, dexManifestTemplate, "disableRotation",
		"refresh rotation must stay enabled; the CLI's store lock and reuseInterval exist to make rotation safe, not to replace it")
}

func TestDexImageIsDigestPinned(t *testing.T) {
	// Dex signs the identities the platform trusts; a mutable tag would let
	// a re-pushed image replace the identity provider without any change
	// here.
	assert.Regexp(t, `image: ghcr\.io/dexidp/dex:v[0-9.]+@sha256:[0-9a-f]{64}`, dexManifestTemplate)
}

// failingRunner fails commands containing failOn.
type failingRunner struct{ failOn string }

func (f failingRunner) Run(cmd string) (string, error) {
	if strings.Contains(cmd, f.failOn) {
		return "", errors.New("refused")
	}
	return "", nil
}

func (f failingRunner) RunStdin(cmd string, in io.Reader) (string, error) {
	b, _ := io.ReadAll(in)
	return f.Run(cmd + "\n" + string(b))
}

func TestInstallDexKeepsThePasswordHashOutOfCommandsAndErrors(t *testing.T) {
	const hash = "$2a$10$exampleexampleexampleexampleexampleexampleexample12"
	host := &dexApplyFails{failure: fmt.Errorf("running %q: %w: staticPasswords: %s", "kubectl apply -f -", errors.New("exit status 1"), hash)}

	_, err := InstallDex(host, "dex.example.com", "console.example.com", "example.com", hash)

	require.Error(t, err)
	assert.Contains(t, host.stdin, hash, "the manifest still carries the hash")
	for _, c := range host.commands {
		assert.NotContains(t, c, hash)
	}
	assert.NotContains(t, err.Error(), hash)
}

// dexApplyFails fails only "kubectl apply -f -" with staticPasswords in stdin,
// allowing prerequisite Secret writes to succeed.
type dexApplyFails struct {
	failure  error
	commands []string
	stdin    string
}

func (d *dexApplyFails) Run(cmd string) (string, error) {
	d.commands = append(d.commands, cmd)
	return "", nil
}

func (d *dexApplyFails) RunStdin(cmd string, in io.Reader) (string, error) {
	b, _ := io.ReadAll(in)
	d.commands = append(d.commands, cmd)
	if cmd == "kubectl apply -f -" && strings.Contains(string(b), "staticPasswords") {
		d.stdin = string(b)
		return "", d.failure
	}
	return "", nil
}

// A failed apply may have committed the password, so the caller must receive it.
func TestInstallDexReportsWhetherThePasswordWasSent(t *testing.T) {
	sent, err := InstallDex(failingRunner{failOn: "create namespace"}, "dex.example.com", "console.example.com", "example.com", "hash")
	require.Error(t, err)
	assert.False(t, sent, "a prerequisite failed before the password manifest")

	sent, err = InstallDex(failingRunner{failOn: "staticPasswords"}, "dex.example.com", "console.example.com", "example.com", "hash")
	require.Error(t, err)
	assert.True(t, sent, "an apply that reports failure may still have committed")
}

// The console stores SSO client secrets in dex-connector-secrets, and the
// connector config refers to them by environment variable.
func TestDexLoadsTheConnectorSecretsIntoItsEnvironment(t *testing.T) {
	manifest := renderDexManifest("dex.example.com", "console.example.com", "example.com", "$2a$10$hash")
	var deploy appsv1.Deployment
	for _, doc := range strings.Split(manifest, "\n---\n") {
		if strings.Contains(doc, "kind: Deployment") {
			require.NoError(t, yaml.Unmarshal([]byte(doc), &deploy))
		}
	}
	require.Len(t, deploy.Spec.Template.Spec.Containers, 1)
	envFrom := deploy.Spec.Template.Spec.Containers[0].EnvFrom
	require.Len(t, envFrom, 1)
	require.NotNil(t, envFrom[0].SecretRef)
	assert.Equal(t, "dex-connector-secrets", envFrom[0].SecretRef.Name)
	require.NotNil(t, envFrom[0].SecretRef.Optional)
	assert.True(t, *envFrom[0].SecretRef.Optional, "Dex starts before the first connector exists")
}

// dexHost answers the Dex image query with the given image.
func dexHost(image string) *hostScript {
	return &hostScript{reply: func(command string) (string, error) {
		if command == dexImageQuery && image != "" {
			return "dex-deployment[dex]dex-image[" + image + "]\n" + dexStateDone + "\n", nil
		}
		if command == dexImageQuery {
			return dexStateDone + "\n", nil
		}
		return "", nil
	}}
}

func TestDexInstallsThePinnedImage(t *testing.T) {
	manifest := renderDexManifest("dex.example.com", "console.example.com", "example.com", "$2a$10$hash")
	assert.Contains(t, manifest, "          image: "+dexImage+"\n")
	assert.Contains(t, dexImage, "ghcr.io/dexidp/dex:"+dexVersion+"@sha256:")
}

// The upgrade must move only the image and its readiness probe: the console
// writes users into the Dex ConfigMap, and the install manifest would replace it.
func TestUpgradeDexChangesOnlyTheImageAndItsReadinessProbe(t *testing.T) {
	host := dexHost("ghcr.io/dexidp/dex:v2.41.1@sha256:bc7cfce7c17f52864e2bb2a4dc1d2f86a41e3019f6d42e81d92a301fad0c8a1d")
	require.NoError(t, UpgradeDex(host))
	require.Len(t, host.commands, 3)
	patch := host.commands[1]
	assert.True(t, strings.HasPrefix(patch, "kubectl -n dex patch deployment dex --type=strategic -p "), patch)
	assert.Contains(t, patch, `"name":"dex","image":"`+dexImage+`"`)
	assert.Contains(t, patch, `"readinessProbe":{"$patch":"replace","httpGet":{"path":"/dex/healthz","port":5556}`)
	assert.Contains(t, host.commands[2], "rollout status deployment/dex")
	assert.Empty(t, host.stdins, "nothing was applied from a manifest")
}

// Without a readiness probe a Dex that starts and then fails still counts as
// rolled out. Dex serves its health check under the issuer path on its web port.
func TestDexManifestWaitsForDexToServe(t *testing.T) {
	manifest := renderDexManifest("dex.example.com", "console.example.com", "example.com", "$2a$10$hash")
	assert.Contains(t, manifest, `          readinessProbe:
            httpGet:
              path: /dex/healthz
              port: 5556
`)
	assert.Contains(t, manifest, "    issuer: https://dex.example.com/dex\n", "the probe path follows the issuer path")
}

// A Dex already on the pin is not restarted, but its rollout is still waited
// for: a retry after a failed rollout finds the image already set.
func TestUpgradeDexWaitsForThePinnedImageWithoutChangingIt(t *testing.T) {
	host := dexHost(dexImage)
	require.NoError(t, UpgradeDex(host))
	require.Len(t, host.commands, 2)
	assert.Contains(t, host.commands[1], "rollout status deployment/dex")

	host = dexHost(dexImage)
	host.reply = func(command string) (string, error) {
		if strings.Contains(command, "rollout status") {
			return "", assert.AnError
		}
		return "dex-deployment[dex]dex-image[" + dexImage + "]\n" + dexStateDone + "\n", nil
	}
	require.Error(t, UpgradeDex(host), "an unfinished rollout on the pin is not a success")
}

// A Dex Deployment without its dex container is broken, not absent.
func TestUpgradeDexRefusesADeploymentWithoutItsContainer(t *testing.T) {
	host := &hostScript{reply: func(string) (string, error) { return "dex-deployment[dex]dex-image[]\n" + dexStateDone + "\n", nil }}
	err := UpgradeDex(host)
	require.Error(t, err)
	_, skipped := SkipReason(err)
	assert.False(t, skipped)
	assert.Contains(t, err.Error(), "no dex container")
}

func TestUpgradeDexSkipsAMissingOrNewerDex(t *testing.T) {
	for name, image := range map[string]string{
		"missing": "",
		"newer":   "ghcr.io/dexidp/dex:v2.47.0",
	} {
		t.Run(name, func(t *testing.T) {
			host := dexHost(image)
			err := UpgradeDex(host)
			var skipped *componentSkipped
			require.True(t, errors.As(err, &skipped), "want componentSkipped, got %v", err)
			assert.Len(t, host.commands, 1, "nothing was changed")
		})
	}
}

// Only the exact pinned reference counts as up to date: the same tag under
// another digest is moved to the pin.
func TestDexUpgradeNeeded(t *testing.T) {
	for _, tc := range []struct {
		image string
		want  bool
	}{
		{dexImage, false},
		{"ghcr.io/dexidp/dex:" + dexVersion, true},
		{"ghcr.io/dexidp/dex:" + dexVersion + "@sha256:" + strings.Repeat("0", 64), true},
		{"ghcr.io/dexidp/dex:v2.41.1", true},
	} {
		needed, err := DexUpgradeNeeded(tc.image)
		require.NoError(t, err, tc.image)
		assert.Equal(t, tc.want, needed, tc.image)
	}
}

// A release kip cannot read may be newer than the pin, so it is kept rather
// than replaced.
func TestDexUpgradeNeededKeepsAnUnreadableRelease(t *testing.T) {
	for _, image := range []string{
		"registry.example.com/dex:custom",
		"ghcr.io/dexidp/dex:v2.47.0-distroless",
		"ghcr.io/dexidp/dex@sha256:" + strings.Repeat("0", 64),
		"ghcr.io/dexidp/dex",
	} {
		needed, err := DexUpgradeNeeded(image)
		reason, skipped := SkipReason(err)
		require.True(t, skipped, "%s: want a skip, got %v", image, err)
		assert.False(t, needed, image)
		assert.Contains(t, reason, "kip cannot read a Dex release from", image)
	}
}

func TestUpgradeDexKeepsAnUnreadableRelease(t *testing.T) {
	host := dexHost("registry.example.com/dex:custom")
	_, skipped := SkipReason(UpgradeDex(host))
	assert.True(t, skipped)
	assert.Len(t, host.commands, 1, "nothing was changed")
}

func TestUpgradeDexStopsWhenTheRolloutFails(t *testing.T) {
	host := dexHost("ghcr.io/dexidp/dex:v2.41.1")
	inner := host.reply
	host.reply = func(command string) (string, error) {
		if strings.Contains(command, "rollout status") {
			return "", assert.AnError
		}
		return inner(command)
	}
	require.Error(t, UpgradeDex(host))
}

// A cut-off answer must not read as "no Dex", or the upgrade would leave the
// old image running without saying so.
func TestUpgradeDexRefusesAnIncompleteAnswer(t *testing.T) {
	for name, out := range map[string]string{
		"empty":   "",
		"noise":   "Warning: something\n",
		"cut off": "dex-deployment[dex]dex-image[ghcr.io/dexidp",
		"broken":  "dex-deployment[dex]dex-ima\n" + dexStateDone + "\n",
		"orphan":  "dex-image[example/dex:v2.47.0]" + dexStateDone + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			host := &hostScript{reply: func(string) (string, error) { return out, nil }}
			err := UpgradeDex(host)
			require.Error(t, err)
			_, skipped := SkipReason(err)
			assert.False(t, skipped)
			assert.Len(t, host.commands, 1)
		})
	}
}
