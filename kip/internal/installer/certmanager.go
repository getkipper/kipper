package installer

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/getkipper/kipper/controller/pkg/platform"
)

// certManagerPath starts at the oldest release a Kipper cluster runs and holds
// the latest patch of every later cert-manager minor up to the one kip
// installs. cert-manager asks for upgrades one minor at a time, so moving the
// pin to a later minor needs an entry for every minor in between.
var certManagerPath = []string{"v1.17.2", "v1.18.6", "v1.19.6", "v1.20.5", "v1.21.4"}

// certManagerVersion is the release new clusters get and upgrades end on.
var certManagerVersion = certManagerPath[len(certManagerPath)-1]

// certManagerManifestSHA256 pins the SHA-256 of each applied release's
// cert-manager.yaml, as the GitHub release lists it for that asset. Verified
// 2026-12-22 against a download of each file.
var certManagerManifestSHA256 = map[string]string{
	"v1.18.6": "cb5088f8c9324fd5d934722f8ad411be03d04f55a887f85b7849ab423b80b28e",
	"v1.19.6": "bbd1ed197d2fb863db2865c1364a1ef35ba8be8908bc948f750d183ffd248fcc",
	"v1.20.5": "f015cc08b45072695fd63ea4e0382953cd87f95fc4a837c7c8a9810c0bd7366e",
	"v1.21.4": "f991562a22be0eebbcc6d77da3cb12ae600648774a193f36233ecbeeff230e41",
}

// certManagerKubernetesFloor: cert-manager 1.21 supports Kubernetes 1.33 to
// 1.36. The releases before it on the path support 1.33 too.
var certManagerKubernetesFloor = kubernetesFloor{component: "cert-manager " + certManagerVersion, major: 1, minor: 33}

// certManagerDeployments are the static manifest's Deployments, waited on in
// this order after each release is applied.
var certManagerDeployments = []string{"cert-manager-cainjector", "cert-manager", "cert-manager-webhook"}

// certManagerContainers names the cert-manager container of each Deployment.
// The release is read from that container, never from whichever comes first.
var certManagerContainers = map[string]string{
	"cert-manager-cainjector": "cert-manager-cainjector",
	"cert-manager":            "cert-manager-controller",
	"cert-manager-webhook":    "cert-manager-webhook",
}

// kipperCACertificates are the CA Certificates Kipper creates, as namespace and
// name. Nodes and Prometheus hold copies of their certificates, which verify
// only while each CA keeps its key.
var kipperCACertificates = [][2]string{
	{"cert-manager", ServiceCAName},
	{zotNamespace, "zot-ca"},
	{platform.MonitoringNamespace, "node-exporter-ca"},
}

// tokenRequestDroppedRelease is the first cert-manager release whose manifest
// no longer lets the controller request tokens for its own ServiceAccount.
// kubectl apply prunes nothing, so clusters that came from older releases keep
// the grant until it is deleted.
const tokenRequestDroppedRelease = "v1.21.0"

// dropTokenRequestGrant deletes that grant under both names older manifests used.
const dropTokenRequestGrant = "kubectl -n cert-manager delete role cert-manager-tokenrequest --ignore-not-found && " +
	"kubectl -n cert-manager delete rolebinding cert-manager-tokenrequest cert-manager-cert-manager-tokenrequest --ignore-not-found"

// keepCAKeysRelease is the first cert-manager release that rotates a
// Certificate's key on renewal unless its rotationPolicy says Never.
const keepCAKeysRelease = "v1.18.0"

const certManagerStateDone = "cert-manager-state-done"

// certManagerStateQuery prints the release label of the Certificate CRD and
// every container image of the three Deployments, each between markers, then
// a completion line. Missing objects print nothing, so only the completion
// line tells an empty cluster from a cut-off answer.
var certManagerStateQuery = `kubectl get crd certificates.cert-manager.io --ignore-not-found ` +
	`-o jsonpath='{"cm-crd["}{.metadata.labels.app\.kubernetes\.io/version}{"]"}' && ` +
	`kubectl -n cert-manager get deployment ` + strings.Join(certManagerDeployments, " ") + ` --ignore-not-found ` +
	`-o jsonpath='{range .items[*]}{"cm-dep["}{.metadata.name}{"]"}{range .spec.template.spec.containers[*]}{"cm-img["}{.name}{"="}{.image}{"]"}{end}{end}' && ` +
	`echo ` + certManagerStateDone

var (
	certManagerCRDPayload = regexp.MustCompile(`cm-crd\[([^\]]*)\]`)
	certManagerDepPayload = regexp.MustCompile(`cm-dep\[([^\]]*)\]((?:cm-img\[[^\]]*\])*)`)
	certManagerImgPayload = regexp.MustCompile(`cm-img\[([^=\]]*)=([^\]]*)\]`)
)

const clusterIssuerManifest = `apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata:
  name: letsencrypt-prod
spec:
  acme:
    server: https://acme-v02.api.letsencrypt.org/directory
    email: "%s"
    privateKeySecretRef:
      name: letsencrypt-prod
    solvers:
      - http01:
          ingress:
            class: traefik
`

// InstallCertManager installs or upgrades the controller through ApplyCertManager
// and adds a Let's Encrypt ClusterIssuer. It gives cert-manager the configured
// DNS resolvers directly so HTTP-01 self-checks bypass CoreDNS's negative cache
// during new-record propagation. A cert-manager newer than this kip's release
// is left in place with a warning.
func InstallCertManager(client CommandRunner, email string, dnsResolvers []string) error {
	if err := certManagerKubernetesFloor.require(client); err != nil {
		return err
	}
	err := ApplyCertManager(client)
	var skipped *componentSkipped
	if errors.As(err, &skipped) {
		fmt.Printf("  !  cert-manager keeps its release: %s\n", skipped.reason)
	} else if err != nil {
		return err
	}

	if err := patchCertManagerDNSConfig(client, dnsResolvers); err != nil {
		return fmt.Errorf("configuring cert-manager DNS: %w", err)
	}

	issuer := fmt.Sprintf(clusterIssuerManifest, email)
	issuerCmd := fmt.Sprintf("cat <<'KIPEOF' | kubectl apply -f -\n%sKIPEOF", issuer)
	if _, err := client.Run(issuerCmd); err != nil {
		return fmt.Errorf("creating ClusterIssuer: %w", err)
	}

	return nil
}

// ApplyCertManager moves cert-manager to certManagerVersion one minor at a
// time, applying each release's static manifest, CRDs included, and waiting for
// its Deployments before the next. It starts from the oldest release found on
// the Certificate CRD and the three Deployments, so a step that stopped half
// way is applied again, and it first waits for an installed release to finish
// rolling out. A cluster without cert-manager gets certManagerVersion directly,
// and one already on it gets the same manifest again. Before the first move
// into 1.18 it sets Kipper's CA Certificates to keep their keys, and once the
// target runs it removes the token-request grant 1.21 dropped. A release that
// is not on the path, newer or older, returns componentSkipped and changes
// nothing. Its callers check the Kubernetes floor first. Each manifest is
// applied only after its download matches its pinned checksum.
func ApplyCertManager(client CommandRunner) error {
	out, err := client.Run(certManagerStateQuery)
	if err != nil {
		return fmt.Errorf("reading the cert-manager version: %w", err)
	}
	crdPresent, crd, deployments, err := parseCertManagerState(out)
	if err != nil {
		return err
	}
	installed, err := CertManagerInstalled(crdPresent, crd, deployments)
	if err != nil {
		return err
	}
	steps, err := CertManagerSteps(installed)
	if err != nil {
		return err
	}
	var present []string
	for _, name := range certManagerDeployments {
		if _, ok := deployments[name]; ok {
			present = append(present, name)
		}
	}
	if err := waitForCertManager(client, present); err != nil {
		return fmt.Errorf("cert-manager %s has not finished rolling out, so kip applies no later release: %w", installed, err)
	}
	if CrossesKeepCAKeys(installed) {
		if err := keepCAKeys(client); err != nil {
			return err
		}
	}
	if len(steps) > 1 {
		fmt.Printf("     cert-manager %s to %s, one minor at a time: %s\n", installed, certManagerVersion, strings.Join(steps, ", "))
	}
	for _, version := range steps {
		if err := applyCertManagerManifest(client, version); err != nil {
			return err
		}
		if err := waitForCertManager(client, certManagerDeployments); err != nil {
			return fmt.Errorf("cert-manager %s: %w", version, err)
		}
	}
	// Run on every pass, not only on the move into 1.21, so a retry after a
	// failed rollout or a failed delete still removes the grant.
	if _, err := client.Run(dropTokenRequestGrant); err != nil {
		return fmt.Errorf("removing the token-request grant cert-manager %s no longer ships: %w", tokenRequestDroppedRelease, err)
	}
	return nil
}

// applyCertManagerManifest downloads a release's static manifest and applies
// it once its SHA-256 matches the pinned one. Each download attempt gets two
// minutes, and no retry starts once six minutes have passed.
func applyCertManagerManifest(client CommandRunner, version string) error {
	sum, ok := certManagerManifestSHA256[version]
	if !ok {
		return fmt.Errorf("this kip has no checksum for cert-manager %s, so it applies nothing", version)
	}
	url := fmt.Sprintf("https://github.com/cert-manager/cert-manager/releases/download/%s/cert-manager.yaml", version)
	cmd := fmt.Sprintf(`set -e
f=$(mktemp)
trap 'rm -f "$f"' EXIT
curl -fsSL --connect-timeout 30 --max-time 120 --retry 3 --retry-max-time 360 %s -o "$f"
echo "%s  $f" | sha256sum -c --quiet - || { echo "the downloaded cert-manager %s manifest does not match its pinned checksum"; exit 1; }
kubectl apply -f "$f"`, url, sum, version)
	if _, err := client.Run(cmd); err != nil {
		return fmt.Errorf("applying cert-manager %s: %w", version, err)
	}
	return nil
}

// CrossesKeepCAKeys reports whether moving from installed to the target starts
// a release that rotates keys by default, so the upgrade first updates Kipper's
// CA Certificates, which goes through cert-manager's webhook.
func CrossesKeepCAKeys(installed string) bool { return before(installed, keepCAKeysRelease) }

// before reports whether installed is a release older than release. An empty
// or unreadable installed version is not.
func before(installed, release string) bool {
	have, err := parseReleaseVersion(installed)
	if err != nil {
		return false
	}
	r, _ := parseReleaseVersion(release)
	return have.less(r)
}

// keepCAKeys sets rotationPolicy Never on each Kipper CA Certificate that
// exists, before a release that would otherwise rotate its key on the next
// renewal starts. The components that own them set the same policy later, but
// an upgrade that stops in between would leave the CAs exposed until then.
func keepCAKeys(client CommandRunner) error {
	for _, ca := range kipperCACertificates {
		cmd := fmt.Sprintf(`found=$(kubectl -n %[1]s get certificate %[2]s --ignore-not-found -o name) && `+
			`{ [ -z "$found" ] || kubectl -n %[1]s patch certificate %[2]s --type=merge -p '{"spec":{"privateKey":{"rotationPolicy":"Never"}}}'; }`,
			ca[0], ca[1])
		if _, err := client.Run(cmd); err != nil {
			return fmt.Errorf("keeping the key of CA %s/%s on renewal, which needs the cert-manager-webhook Deployment running: %w", ca[0], ca[1], err)
		}
	}
	return nil
}

// waitForCertManager waits for the rollout of each named cert-manager Deployment.
func waitForCertManager(client CommandRunner, names []string) error {
	for _, name := range names {
		wait := fmt.Sprintf("kubectl -n cert-manager rollout status deployment/%s --timeout=180s", name)
		if _, err := client.Run(wait); err != nil {
			return fmt.Errorf("waiting for %s: %w", name, err)
		}
	}
	return nil
}

// parseCertManagerState reads certManagerStateQuery output into whether the
// Certificate CRD exists, its release label and, per Deployment found, its
// container images by name. Output without the completion line is refused
// rather than read as absence.
func parseCertManagerState(out string) (bool, string, map[string]map[string]string, error) {
	if !strings.Contains(out, certManagerStateDone) {
		return false, "", nil, fmt.Errorf("unexpected output reading the cert-manager version: %q", strings.TrimSpace(out))
	}
	crdPresent, crd := false, ""
	if m := certManagerCRDPayload.FindStringSubmatch(out); len(m) == 2 {
		crdPresent, crd = true, strings.TrimSpace(m[1])
	} else if strings.Contains(out, "cm-crd[") {
		return false, "", nil, fmt.Errorf("unexpected output reading the cert-manager version: %q", strings.TrimSpace(out))
	}
	records := certManagerDepPayload.FindAllStringSubmatch(out, -1)
	images := 0
	for _, r := range records {
		images += strings.Count(r[2], "cm-img[")
	}
	if strings.Count(out, "cm-dep[") != len(records) || strings.Count(out, "cm-img[") != images {
		return false, "", nil, fmt.Errorf("unexpected output reading the cert-manager version: %q", strings.TrimSpace(out))
	}
	deployments := map[string]map[string]string{}
	for _, d := range records {
		containers := map[string]string{}
		for _, c := range certManagerImgPayload.FindAllStringSubmatch(d[2], -1) {
			containers[c[1]] = strings.TrimSpace(c[2])
		}
		deployments[d[1]] = containers
	}
	return crdPresent, crd, deployments, nil
}

// CertManagerInstalled returns the release kip upgrades cert-manager from: the
// oldest among the Certificate CRD's release label and the cert-manager
// container of each Deployment given, as deployment name to container name to
// image. Empty means nothing of cert-manager exists. It returns componentSkipped,
// so cert-manager is left as it is, when any part runs a release newer than
// the target, when the parts are more than one minor apart or the next step is
// older than the newest part, which no step repairs without moving some part
// back, and when the release cannot be
// read: a tag that is not a release, a Deployment without its cert-manager
// container, or an unlabeled CRD with no Deployment left.
func CertManagerInstalled(crdPresent bool, crdVersion string, deployments map[string]map[string]string) (string, error) {
	var tags []string
	if crdPresent && crdVersion != "" {
		tags = append(tags, crdVersion)
	}
	if crdPresent && crdVersion == "" && len(deployments) == 0 {
		return "", &componentSkipped{reason: "its Certificate CRD carries no release label and no cert-manager Deployment is left to read one from"}
	}
	for _, name := range certManagerDeployments {
		containers, ok := deployments[name]
		if !ok {
			continue
		}
		image, ok := containers[certManagerContainers[name]]
		if !ok {
			return "", &componentSkipped{reason: fmt.Sprintf("the %s Deployment has no %s container", name, certManagerContainers[name])}
		}
		tag, err := CertManagerVersionOf(image)
		if err != nil {
			return "", &componentSkipped{reason: err.Error()}
		}
		tags = append(tags, tag)
	}
	if len(tags) == 0 {
		return "", nil
	}
	oldest, newest := tags[0], tags[0]
	var oldestV, newestV releaseVersion
	for i, tag := range tags {
		v, err := parseReleaseVersion(tag)
		if err != nil {
			return "", &componentSkipped{reason: fmt.Sprintf("kip cannot read a cert-manager release from %q", tag)}
		}
		if i == 0 || v.less(oldestV) {
			oldest, oldestV = tag, v
		}
		if i == 0 || newestV.less(v) {
			newest, newestV = tag, v
		}
	}
	if CertManagerNewer(newest) {
		return "", &componentSkipped{reason: fmt.Sprintf("it runs %s, newer than %s, which this kip installs", newest, certManagerVersion)}
	}
	if newestV.major != oldestV.major || newestV.minor > oldestV.minor+1 {
		return "", &componentSkipped{reason: fmt.Sprintf("its parts run %s to %s, more than one minor apart", oldest, newest)}
	}
	if steps, err := CertManagerSteps(oldest); err == nil && oldest != newest {
		if first, _ := parseReleaseVersion(steps[0]); first.less(newestV) {
			return "", &componentSkipped{reason: fmt.Sprintf("its parts run %s to %s, and the next step, %s, would move %s back", oldest, newest, steps[0], newest)}
		}
	}
	return oldest, nil
}

// CertManagerDeployments returns the cert-manager manifest's Deployments.
func CertManagerDeployments() []string { return slices.Clone(certManagerDeployments) }

// CertManagerTarget returns the cert-manager release this kip installs and upgrades to.
func CertManagerTarget() string { return certManagerVersion }

// CertManagerSteps returns the releases to apply, oldest first, to bring
// installed to certManagerVersion: the latest patch of every later minor on
// certManagerPath. An empty installed version means a fresh install and
// returns the target alone, as does the target itself. A release newer than
// the target, older than the path's first minor, or not a release at all
// returns componentSkipped, because no step on the path fits it.
func CertManagerSteps(installed string) ([]string, error) {
	if installed == "" {
		return []string{certManagerVersion}, nil
	}
	have, err := parseReleaseVersion(installed)
	if err != nil {
		return nil, &componentSkipped{reason: fmt.Sprintf("kip cannot place release %q on its upgrade path", installed)}
	}
	if CertManagerNewer(installed) {
		return nil, &componentSkipped{reason: fmt.Sprintf("it runs %s, newer than %s, which this kip installs", installed, certManagerVersion)}
	}
	if first, _ := parseReleaseVersion(certManagerPath[0]); have.major != first.major || have.minor < first.minor {
		return nil, &componentSkipped{reason: fmt.Sprintf("it runs %s, older than %s, the oldest release kip upgrades from; upgrade it to %s first",
			installed, certManagerPath[0], certManagerPath[0])}
	}
	var steps []string
	for _, v := range certManagerPath {
		step, _ := parseReleaseVersion(v)
		if step.major > have.major || (step.major == have.major && step.minor > have.minor) {
			steps = append(steps, v)
		}
	}
	if len(steps) == 0 {
		steps = []string{certManagerVersion}
	}
	return steps, nil
}

// CertManagerNewer reports whether installed is a release newer than the one
// kip installs.
func CertManagerNewer(installed string) bool {
	have, err := parseReleaseVersion(installed)
	target, _ := parseReleaseVersion(certManagerVersion)
	return err == nil && target.less(have)
}

// CertManagerVersionOf returns the release tag of a cert-manager controller
// image such as quay.io/jetstack/cert-manager-controller:v1.17.2, with or
// without a digest.
func CertManagerVersionOf(image string) (string, error) {
	tag := imageTag(image)
	if _, err := parseReleaseVersion(tag); err != nil {
		return "", fmt.Errorf("kip cannot read a cert-manager release from image %q", image)
	}
	return tag, nil
}

// patchCertManagerDNSConfig sets `dnsPolicy: None` and a `dnsConfig` on
// the cert-manager controller Deployment so its pod resolves DNS through
// the cluster's configured resolvers directly, bypassing the CoreDNS
// chain. See the InstallCertManager docstring for why. When resolvers is
// empty it falls back to the public defaults.
//
// Idempotent: a strategic merge patch sets the same fields each time.
func patchCertManagerDNSConfig(client CommandRunner, resolvers []string) error {
	patch, err := certManagerDNSPatch(resolvers)
	if err != nil {
		return err
	}
	cmd := fmt.Sprintf(
		`kubectl -n cert-manager patch deploy cert-manager --type=strategic --patch '%s'`,
		patch,
	)
	if _, err := client.Run(cmd); err != nil {
		return fmt.Errorf("patching cert-manager Deployment: %w", err)
	}
	if _, err := client.Run("kubectl -n cert-manager rollout status deployment/cert-manager --timeout=120s"); err != nil {
		return fmt.Errorf("waiting for cert-manager rollout after dnsConfig patch: %w", err)
	}
	return nil
}

// certManagerDNSPatch builds the strategic merge patch that pins the
// cert-manager controller pod to the given resolvers. The list is run
// through resolveDNSResolvers so the upgrade path — which passes the
// persisted config value straight through — cannot render an invalid
// dnsConfig (IPv6, hostnames, over the nameserver limit) from a
// hand-edited config. An empty list falls back to the public defaults.
func certManagerDNSPatch(resolvers []string) (string, error) {
	resolved, err := resolveDNSResolvers(resolvers)
	if err != nil {
		return "", err
	}
	nameservers, err := json.Marshal(resolved)
	if err != nil {
		return "", fmt.Errorf("encoding cert-manager nameservers: %w", err)
	}
	return fmt.Sprintf(`{"spec":{"template":{"spec":{"dnsPolicy":"None","dnsConfig":{"nameservers":%s,"options":[{"name":"ndots","value":"5"}]}}}}}`, nameservers), nil
}
