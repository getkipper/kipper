package installer

import (
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCertManagerStepsGoOneMinorAtATime(t *testing.T) {
	for _, tc := range []struct {
		installed string
		want      []string
	}{
		{"", []string{"v1.21.4"}},
		{"v1.17.2", []string{"v1.18.6", "v1.19.6", "v1.20.5", "v1.21.4"}},
		{"v1.17.4", []string{"v1.18.6", "v1.19.6", "v1.20.5", "v1.21.4"}},
		{"v1.20.1", []string{"v1.21.4"}},
		{"v1.21.2", []string{"v1.21.4"}},
		{"v1.21.4", []string{"v1.21.4"}},
	} {
		t.Run(tc.installed, func(t *testing.T) {
			got, err := CertManagerSteps(tc.installed)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// Applying an older manifest over a newer release would downgrade its CRDs.
func TestCertManagerStepsLeaveANewerReleaseAlone(t *testing.T) {
	for _, installed := range []string{"v1.21.5", "v1.22.0", "v2.0.0"} {
		steps, err := CertManagerSteps(installed)
		var skipped *componentSkipped
		require.True(t, errors.As(err, &skipped), "%s: want componentSkipped, got %v", installed, err)
		assert.Contains(t, skipped.reason, installed)
		assert.Empty(t, steps)
	}
}

// Below the path's first minor, or without a release tag, there is no
// one-minor route to follow, so cert-manager keeps what it runs.
func TestCertManagerStepsLeaveAnUnreadableOrTooOldVersionAlone(t *testing.T) {
	for _, installed := range []string{"v1.21.4-rc.1", "1.21.4", "latest", "v1.16.3", "v1.15.5", "v0.17.0"} {
		steps, err := CertManagerSteps(installed)
		var skipped *componentSkipped
		require.True(t, errors.As(err, &skipped), "%s: want componentSkipped, got %v", installed, err)
		assert.Empty(t, steps, installed)
	}
}

func TestCertManagerVersionOfReadsTheImageTag(t *testing.T) {
	for image, want := range map[string]string{
		"quay.io/jetstack/cert-manager-controller:v1.17.2":                   "v1.17.2",
		"quay.io/jetstack/cert-manager-controller:v1.17.2@sha256:0123456789": "v1.17.2",
		"localhost:5000/jetstack/cert-manager-controller:v1.20.5":            "v1.20.5",
	} {
		got, err := CertManagerVersionOf(image)
		require.NoError(t, err, image)
		assert.Equal(t, want, got, image)
	}
	for _, image := range []string{
		"quay.io/jetstack/cert-manager-controller",
		"localhost:5000/jetstack/cert-manager-controller",
		"quay.io/jetstack/cert-manager-controller@sha256:0123456789",
	} {
		_, err := CertManagerVersionOf(image)
		assert.Error(t, err, image)
	}
}

// certManagerState renders certManagerStateQuery output for a cluster whose
// CRD carries crd and whose Deployments run the given release, all three at
// the same one unless overridden. An empty release leaves the object out.
func certManagerState(crd, release string, override map[string]string) string {
	out := ""
	if crd != "" {
		out += "cm-crd[" + crd + "]"
	}
	for _, name := range certManagerDeployments {
		v := release
		if o, ok := override[name]; ok {
			v = o
		}
		if v == "" {
			continue
		}
		out += "cm-dep[" + name + "]cm-img[" + certManagerContainers[name] + "=quay.io/jetstack/" + certManagerContainers[name] + ":" + v + "]"
	}
	return out + "\n" + certManagerStateDone + "\n"
}

// certManagerHost answers the state query with state, on a Kubernetes that
// cert-manager's target supports.
func certManagerHost(state string) *hostScript {
	return &hostScript{reply: func(command string) (string, error) {
		switch command {
		case certManagerStateQuery:
			return state, nil
		case kubernetesVersionQuery:
			return versionDocument("v1.36.8+k3s1"), nil
		}
		return "", nil
	}}
}

var certManagerManifestURL = regexp.MustCompile(`cert-manager/releases/download/(v[^/]+)/cert-manager\.yaml`)

// commandsOf lists the cert-manager applies and rollout waits in order.
func commandsOf(host *hostScript) []string {
	var got []string
	for _, c := range host.commands {
		switch m := certManagerManifestURL.FindStringSubmatch(c); {
		case m != nil:
			got = append(got, "apply "+m[1])
		case strings.Contains(c, "-n cert-manager rollout status deployment/"):
			got = append(got, "wait "+strings.Fields(strings.SplitAfter(c, "deployment/")[1])[0])
		}
	}
	return got
}

var waitAll = []string{"wait cert-manager-cainjector", "wait cert-manager", "wait cert-manager-webhook"}

// Each release's Deployments must be running before the next manifest lands,
// or the cluster skips the minor in between. The installed release is waited
// for first, so a step that never finished rolling out is not built upon.
func TestApplyCertManagerWaitsForEachReleaseBeforeTheNext(t *testing.T) {
	host := certManagerHost(certManagerState("v1.19.6", "v1.19.6", nil))
	require.NoError(t, ApplyCertManager(host))
	want := append(append([]string{}, waitAll...), "apply v1.20.5")
	want = append(append(append(want, waitAll...), "apply v1.21.4"), waitAll...)
	assert.Equal(t, want, commandsOf(host))
}

// A retry after a step whose new pods never became ready finds the Deployment
// templates already on that step. It must stop there rather than move on.
func TestApplyCertManagerStopsWhileTheInstalledReleaseIsNotRolledOut(t *testing.T) {
	host := certManagerHost(certManagerState("v1.18.6", "v1.18.6", nil))
	inner := host.reply
	host.reply = func(command string) (string, error) {
		if strings.Contains(command, "rollout status deployment/cert-manager-webhook") {
			return "", assert.AnError
		}
		return inner(command)
	}
	err := ApplyCertManager(host)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "v1.18.6 has not finished rolling out")
	for _, c := range commandsOf(host) {
		assert.False(t, strings.HasPrefix(c, "apply"), "a release was applied over an unfinished rollout: %s", c)
	}
}

// A manifest applied part way leaves the Deployments on different releases.
// The oldest one decides, so the interrupted step is applied again.
func TestApplyCertManagerRedoesAHalfAppliedStep(t *testing.T) {
	host := certManagerHost(certManagerState("v1.18.6", "v1.18.6", map[string]string{"cert-manager-webhook": "v1.17.2"}))
	require.NoError(t, ApplyCertManager(host))
	var applies []string
	for _, c := range commandsOf(host) {
		if strings.HasPrefix(c, "apply") {
			applies = append(applies, c)
		}
	}
	assert.Equal(t, []string{"apply v1.18.6", "apply v1.19.6", "apply v1.20.5", "apply v1.21.4"}, applies)
}

func TestApplyCertManagerStopsWhenAReleaseDoesNotRollOut(t *testing.T) {
	host := certManagerHost(certManagerState("v1.17.2", "v1.17.2", nil))
	inner := host.reply
	applied := false
	host.reply = func(command string) (string, error) {
		if certManagerManifestURL.MatchString(command) {
			applied = true
		}
		if applied && strings.Contains(command, "rollout status deployment/cert-manager-webhook") {
			return "", assert.AnError
		}
		return inner(command)
	}
	err := ApplyCertManager(host)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "v1.18.6")
	for _, c := range host.commands {
		assert.NotContains(t, c, "v1.19.6", "a later release was applied after a failed rollout")
	}
}

func TestApplyCertManagerInstallsTheTargetOnAFreshCluster(t *testing.T) {
	host := certManagerHost(certManagerState("", "", nil))
	require.NoError(t, ApplyCertManager(host))
	assert.Equal(t, append([]string{"apply v1.21.4"}, waitAll...), commandsOf(host))
}

// CRDs left behind by a newer release must not be overwritten by older ones,
// even with every Deployment gone.
func TestApplyCertManagerReadsTheReleaseFromTheCRDs(t *testing.T) {
	host := certManagerHost(certManagerState("v1.22.0", "", nil))
	err := ApplyCertManager(host)
	var skipped *componentSkipped
	require.True(t, errors.As(err, &skipped), "want componentSkipped, got %v", err)
	assert.Empty(t, commandsOf(host))

	host = certManagerHost(certManagerState("v1.17.2", "", nil))
	require.NoError(t, ApplyCertManager(host))
	assert.Equal(t, "apply v1.18.6", commandsOf(host)[0], "a partial install is upgraded from the CRDs' release")
}

// Without the completion line the answer may be cut off, so absence cannot be
// concluded from it.
func TestApplyCertManagerRefusesAnIncompleteAnswer(t *testing.T) {
	for name, out := range map[string]string{
		"empty":     "",
		"noise":     "Warning: something\n",
		"cut off":   "cm-crd[v1.17.2]cm-dep[cert-manager]cm-img[cert-manager-controller=quay.io/jet",
		"no marker": "cm-crd[v1.17.2]",
		"open CRD":  "cm-crd[v1.22.0" + certManagerStateDone,
		"open dep":  "cm-dep[cert-manager]cm-img[cert-manager-controller=quay.io/x:v1.22.0" + certManagerStateDone,
		"orphan":    "cm-img[cert-manager-controller=quay.io/x:v1.22.0]" + certManagerStateDone,
	} {
		t.Run(name, func(t *testing.T) {
			host := certManagerHost(out)
			require.Error(t, ApplyCertManager(host))
			assert.Empty(t, commandsOf(host))
		})
	}
}

// A sidecar listed before cert-manager's own container must not decide the release.
func TestCertManagerInstalledReadsTheNamedContainer(t *testing.T) {
	got, err := CertManagerInstalled(false, "", map[string]map[string]string{
		"cert-manager": {"proxy": "example.com/proxy:v9.9.9", "cert-manager-controller": "quay.io/jetstack/cert-manager-controller:v1.17.2"},
	})
	require.NoError(t, err)
	assert.Equal(t, "v1.17.2", got)

	_, err = CertManagerInstalled(false, "", map[string]map[string]string{"cert-manager": {"proxy": "example.com/proxy:v1.17.2"}})
	reason, skipped := SkipReason(err)
	require.True(t, skipped, "want componentSkipped, got %v", err)
	assert.Contains(t, reason, "cert-manager-controller")
}

// Parts more than one minor apart cannot be stepped without moving some part
// back, and a newer part anywhere means a newer kip has been at work.
func TestCertManagerInstalledLeavesSkewedPartsAlone(t *testing.T) {
	for name, state := range map[string]string{
		"newer CRDs over the pin":         certManagerState("v1.22.0", "v1.21.4", nil),
		"stale CRD label two minors back": certManagerState("v1.17.2", "v1.21.4", nil),
		"older webhook two minors back":   certManagerState("v1.19.6", "v1.19.6", map[string]string{"cert-manager-webhook": "v1.17.2"}),
		"newer controller":                certManagerState("v1.21.4", "v1.21.4", map[string]string{"cert-manager": "v1.22.0"}),
		"part ahead of the next step":     certManagerState("v1.20.6", "v1.19.6", nil),
	} {
		t.Run(name, func(t *testing.T) {
			host := certManagerHost(state)
			_, skipped := SkipReason(ApplyCertManager(host))
			assert.True(t, skipped)
			assert.Empty(t, commandsOf(host), "nothing is applied or waited for")
		})
	}
}

// An unlabeled CRD is evidence of an install, so it must not read as a fresh
// cluster. With Deployments present their images name the release.
func TestCertManagerInstalledWithAnUnlabeledCRD(t *testing.T) {
	_, err := CertManagerInstalled(true, "", nil)
	reason, skipped := SkipReason(err)
	require.True(t, skipped, "want componentSkipped, got %v", err)
	assert.Contains(t, reason, "no release label")

	host := certManagerHost("cm-crd[]" + certManagerState("", "v1.20.5", nil))
	require.NoError(t, ApplyCertManager(host))
	assert.Contains(t, commandsOf(host), "apply v1.21.4")
	assert.NotContains(t, commandsOf(host), "apply v1.18.6")
}

// A missing Deployment must not let a present one skip its wait.
func TestApplyCertManagerWaitsForTheDeploymentsThatExist(t *testing.T) {
	host := certManagerHost(certManagerState("v1.18.6", "v1.18.6", map[string]string{"cert-manager-webhook": ""}))
	inner := host.reply
	host.reply = func(command string) (string, error) {
		if strings.Contains(command, "rollout status deployment/cert-manager ") {
			return "", assert.AnError
		}
		return inner(command)
	}
	require.Error(t, ApplyCertManager(host))
	assert.Equal(t, []string{"wait cert-manager-cainjector", "wait cert-manager"}, commandsOf(host))
}

// With only CRDs left there is no controller to patch, and that must not stop
// the rest of the upgrade.
func TestUpgradeCertManagerGoesOnWhenItsDNSCannotBeApplied(t *testing.T) {
	host := certManagerHost(certManagerState("v1.22.0", "", nil))
	inner := host.reply
	host.reply = func(command string) (string, error) {
		if strings.Contains(command, "patch deploy cert-manager") {
			return `Error from server (NotFound): deployments.apps "cert-manager" not found`, assert.AnError
		}
		return inner(command)
	}
	reason, skipped := SkipReason(upgradeCertManager(host, nil))
	require.True(t, skipped)
	assert.Contains(t, reason, "DNS settings could not be applied")
}

// A newer cert-manager keeps its release but still gets the DNS settings the
// HTTP-01 self-check depends on.
func TestUpgradeCertManagerPatchesDNSOnANewerRelease(t *testing.T) {
	host := certManagerHost(certManagerState("v1.22.0", "v1.22.0", nil))
	err := upgradeCertManager(host, []string{"10.0.0.53"})
	var skipped *componentSkipped
	require.True(t, errors.As(err, &skipped), "want componentSkipped, got %v", err)
	assert.Contains(t, skipped.reason, "DNS settings were applied", "the report must not suggest nothing happened")
	assert.True(t, host.sent("kubectl -n cert-manager patch deploy cert-manager"))
	for _, c := range host.commands {
		assert.NotContains(t, c, "cert-manager/releases/download/")
	}
}

func TestInstallCertManagerKeepsTheIssuerStepOnANewerRelease(t *testing.T) {
	host := certManagerHost(certManagerState("v1.22.0", "v1.22.0", nil))
	require.NoError(t, InstallCertManager(host, "ops@example.com", nil))
	assert.True(t, host.sent("kind: ClusterIssuer"))
}

// On the path the upgrade applies every step and then the DNS settings, which a
// manifest apply would not carry.
func TestUpgradeCertManagerStepsThenPatchesDNS(t *testing.T) {
	host := certManagerHost(certManagerState("v1.20.5", "v1.20.5", nil))
	require.NoError(t, upgradeCertManager(host, []string{"10.0.0.53"}))
	lastApply := host.indexOf("cert-manager/releases/download/v1.21.4/")
	patch := host.indexOf("kubectl -n cert-manager patch deploy cert-manager")
	require.GreaterOrEqual(t, lastApply, 0)
	assert.Greater(t, patch, lastApply)
}

// A Deployment with a sidecar lists both containers in the query output.
func TestParseCertManagerStateReadsEveryContainer(t *testing.T) {
	out := "cm-crd[v1.20.5]cm-dep[cert-manager]cm-img[proxy=example.com/proxy:v9.0.0]cm-img[cert-manager-controller=quay.io/jetstack/cert-manager-controller:v1.20.5]\n" + certManagerStateDone + "\n"
	present, crd, deployments, err := parseCertManagerState(out)
	require.NoError(t, err)
	assert.True(t, present)
	assert.Equal(t, "v1.20.5", crd)
	assert.Equal(t, map[string]map[string]string{"cert-manager": {
		"proxy":                   "example.com/proxy:v9.0.0",
		"cert-manager-controller": "quay.io/jetstack/cert-manager-controller:v1.20.5",
	}}, deployments)
}

// The CA Certificates must keep their keys before the first release that
// rotates keys by default runs, not only once their components are re-applied.
func TestApplyCertManagerKeepsCAKeysBeforeCrossingIntoRotation(t *testing.T) {
	host := certManagerHost(certManagerState("v1.17.2", "v1.17.2", nil))
	require.NoError(t, ApplyCertManager(host))
	firstApply := host.indexOf("cert-manager/releases/download/")
	for _, ca := range kipperCACertificates {
		i := host.indexOf("patch certificate " + ca[1] + " ")
		require.GreaterOrEqual(t, i, 0, "%s/%s was not pinned", ca[0], ca[1])
		assert.Less(t, i, firstApply, "%s/%s was pinned after cert-manager moved", ca[0], ca[1])
		assert.Contains(t, host.commands[i], "-n "+ca[0]+" ")
	}

	for _, state := range []string{certManagerState("", "", nil), certManagerState("v1.18.6", "v1.18.6", nil)} {
		host := certManagerHost(state)
		require.NoError(t, ApplyCertManager(host))
		assert.False(t, host.sent("rotationPolicy"), "only a move into 1.18 needs the pin")
	}
}

func TestApplyCertManagerStopsWhenACAKeyCannotBeKept(t *testing.T) {
	host := certManagerHost(certManagerState("v1.17.2", "v1.17.2", nil))
	inner := host.reply
	host.reply = func(command string) (string, error) {
		if strings.Contains(command, "patch certificate zot-ca") {
			return "", assert.AnError
		}
		return inner(command)
	}
	err := ApplyCertManager(host)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "zot-ca")
	assert.Empty(t, func() []string {
		var applies []string
		for _, c := range commandsOf(host) {
			if strings.HasPrefix(c, "apply") {
				applies = append(applies, c)
			}
		}
		return applies
	}(), "no release is applied while a CA could still rotate")
}

// Clusters that came from before 1.21 lose the grant 1.21 dropped, so they end
// up with the same RBAC as a fresh install. A pass already on the pin removes
// it too, because an earlier run may have stopped before the delete.
func TestApplyCertManagerDropsTheTokenRequestGrant(t *testing.T) {
	host := certManagerHost(certManagerState("v1.20.5", "v1.20.5", nil))
	require.NoError(t, ApplyCertManager(host))
	drop := host.indexOf("delete role cert-manager-tokenrequest")
	require.GreaterOrEqual(t, drop, 0)
	assert.Greater(t, drop, host.indexOf("download/v1.21.4/"), "the grant goes only once 1.21 runs")

	host = certManagerHost(certManagerState("v1.21.4", "v1.21.4", nil))
	require.NoError(t, ApplyCertManager(host))
	assert.True(t, host.sent("delete rolebinding cert-manager-tokenrequest cert-manager-cert-manager-tokenrequest --ignore-not-found"))

	host = certManagerHost(certManagerState("v1.22.0", "v1.22.0", nil))
	_, skipped := SkipReason(ApplyCertManager(host))
	require.True(t, skipped)
	assert.False(t, host.sent("tokenrequest"), "a release kip keeps is not touched")
}

// A manifest is applied only after its download matches the checksum pinned
// for that release.
func TestApplyCertManagerChecksEachManifestBeforeApplying(t *testing.T) {
	host := certManagerHost(certManagerState("v1.17.2", "v1.17.2", nil))
	require.NoError(t, ApplyCertManager(host))
	applied := 0
	for _, c := range host.commands {
		m := certManagerManifestURL.FindStringSubmatch(c)
		if m == nil {
			continue
		}
		applied++
		sum := certManagerManifestSHA256[m[1]]
		require.Len(t, sum, 64, m[1])
		check := strings.Index(c, sum+"  ")
		apply := strings.Index(c, "kubectl apply -f \"$f\"")
		require.GreaterOrEqual(t, check, 0, "%s is not checked against its checksum", m[1])
		assert.Contains(t, c, "sha256sum -c")
		assert.Greater(t, apply, check, "%s is applied before its checksum is checked", m[1])
		assert.NotContains(t, c, "kubectl apply -f https://", "a manifest goes from the download to the check, never straight to kubectl")
	}
	assert.Equal(t, 4, applied)
}

// A slow mirror cannot hold the upgrade for each attempt's full limit times
// the retries: the retries stop once the whole download has run six minutes.
func TestApplyCertManagerBoundsTheWholeDownload(t *testing.T) {
	host := certManagerHost(certManagerState("v1.20.5", "v1.20.5", nil))
	require.NoError(t, ApplyCertManager(host))
	downloads := 0
	for _, c := range host.commands {
		if certManagerManifestURL.FindStringSubmatch(c) == nil {
			continue
		}
		downloads++
		assert.Contains(t, c, "--retry 3 ")
		assert.Contains(t, c, "--max-time 120 ")
		assert.Contains(t, c, "--retry-max-time 360 ")
		assert.Contains(t, c, "--connect-timeout 30 ")
	}
	assert.Equal(t, 1, downloads)
}

// Every release the upgrade can apply has a pinned checksum, so moving the
// pin without adding one fails here rather than on a cluster.
func TestCertManagerChecksumsCoverEveryStep(t *testing.T) {
	hex := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for _, v := range certManagerPath[1:] {
		assert.Regexp(t, hex, certManagerManifestSHA256[v], v)
	}
}

func TestCertManagerWritesNothingBelowItsKubernetesFloor(t *testing.T) {
	below := func() *hostScript {
		return &hostScript{reply: func(command string) (string, error) {
			if command == kubernetesVersionQuery {
				return versionDocument("v1.32.4+k3s1"), nil
			}
			return certManagerState("v1.17.2", "v1.17.2", nil), nil
		}}
	}
	host := below()
	reason, skipped := SkipReason(upgradeCertManager(host, []string{"10.0.0.53"}))
	require.True(t, skipped)
	assert.Contains(t, reason, "cert-manager "+certManagerVersion+" needs Kubernetes 1.33 or later")
	assert.Equal(t, []string{kubernetesVersionQuery}, host.commands, "the upgrade reads or changes nothing below the floor")

	host = below()
	err := InstallCertManager(host, "ops@example.com", nil)
	require.Error(t, err)
	assert.Equal(t, []string{kubernetesVersionQuery}, host.commands, "the install applies no issuer below the floor")
}
