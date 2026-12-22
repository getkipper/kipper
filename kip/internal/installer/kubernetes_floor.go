package installer

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// kubernetesVersionQuery prints the API server's version document.
const kubernetesVersionQuery = "kubectl get --raw /version"

// kubernetesGitVersion is a semantic version with a leading v. A pre-release
// such as v1.34.0-rc.1+k3s1 counts as its minor, which is what the support
// tables count.
var kubernetesGitVersion = regexp.MustCompile(`^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(?:0|[1-9]\d*)` +
	`(-(0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*)(\.(0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*))*)?` +
	`(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)

// kubernetesFloor is the oldest Kubernetes minor a component release
// supports, as its project's own support table states.
type kubernetesFloor struct {
	component    string
	major, minor int
}

// kedaKubernetesFloor: KEDA 2.21 supports Kubernetes 1.34 to 1.36.
var kedaKubernetesFloor = kubernetesFloor{component: "KEDA " + kedaVersion, major: 1, minor: 34}

// require reads the API server's version and returns componentSkipped when it
// is below the floor, so the component keeps its release.
func (f kubernetesFloor) require(client CommandRunner) error {
	out, err := client.Run(kubernetesVersionQuery)
	if err != nil {
		return fmt.Errorf("reading the Kubernetes version: %w", err)
	}
	return f.check(out)
}

// check reads a version document. A version it cannot read is an error, never
// a pass.
func (f kubernetesFloor) check(versionDocument string) error {
	var doc struct {
		GitVersion string `json:"gitVersion"`
	}
	// The runner returns stderr with stdout, so a warning line may surround
	// the document.
	start, end := strings.Index(versionDocument, "{"), strings.LastIndex(versionDocument, "}")
	if start < 0 || end <= start || json.Unmarshal([]byte(versionDocument[start:end+1]), &doc) != nil || !kubernetesGitVersion.MatchString(doc.GitVersion) {
		return fmt.Errorf("unexpected output reading the Kubernetes version: %q", strings.TrimSpace(versionDocument))
	}
	return f.checkGitVersion(doc.GitVersion)
}

// checkGitVersion compares a gitVersion such as v1.36.8+k3s1 with the floor.
func (f kubernetesFloor) checkGitVersion(gitVersion string) error {
	m := kubernetesGitVersion.FindStringSubmatch(gitVersion)
	if m == nil {
		return fmt.Errorf("unexpected Kubernetes version %q", gitVersion)
	}
	major, errMajor := strconv.Atoi(m[1])
	minor, errMinor := strconv.Atoi(m[2])
	if errMajor != nil || errMinor != nil {
		return fmt.Errorf("unexpected Kubernetes version %q", gitVersion)
	}
	if major > f.major || (major == f.major && minor >= f.minor) {
		return nil
	}
	return &componentSkipped{reason: fmt.Sprintf("this cluster runs Kubernetes %s, and %s needs Kubernetes %d.%d or later; move k3s there one minor at a time first, with the kip releases that install each minor",
		gitVersion, f.component, f.major, f.minor)}
}

// CertManagerKubernetesFloor returns a skip (see SkipReason) when a cluster on
// Kubernetes gitVersion is below the oldest minor this kip's cert-manager
// supports, and an error when gitVersion cannot be read.
func CertManagerKubernetesFloor(gitVersion string) error {
	return certManagerKubernetesFloor.checkGitVersion(gitVersion)
}

// KEDAKubernetesFloor is CertManagerKubernetesFloor for KEDA.
func KEDAKubernetesFloor(gitVersion string) error {
	return kedaKubernetesFloor.checkGitVersion(gitVersion)
}
