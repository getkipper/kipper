// Package backupscope holds the resource selection that every Kipper backup,
// schedule and restore shares, so kip, the installer and the console select
// the same objects.
package backupscope

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/getkipper/kipper/controller/pkg/labels"
)

// DrillNamespace is where kip backup drill restores a namespace's services and
// kip user import --from-backup restores the accounts it reads.
const DrillNamespace = "kipper-restore-drill"

// ExcludedNamespaces returns the namespaces that backups of user workloads
// skip: system namespaces with regenerable state, Velero's namespace, the
// restore drill namespace, and the build namespace. Excluding Velero prevents
// it from backing up the MinIO PVC that stores its own output, which can leave
// a backup in InProgress.
// Each call returns a fresh slice.
func ExcludedNamespaces() []string {
	return []string{
		"kube-system",
		"kube-public",
		"kube-node-lease",
		"monitoring",
		"keda",
		"longhorn-system",
		"traefik",
		"velero",
		DrillNamespace,
		labels.BuildsNamespace,
	}
}

// TransientResources returns the resource kinds excluded from backups and restores.
// Each call returns a fresh slice.
//
// Excluding cert-manager's issuance objects prevents restored CertificateRequests
// from colliding with request names generated after a Certificate loses revision
// state. Certificates and TLS Secrets remain eligible for backup and restore.
//
// Excluding Dex's signing keys and sessions prevents their reuse from backups
// to create or renew console sessions. Restores also exclude these resources
// from older backups and preserve the target cluster's current keys and sessions.
// Dex passwords, OAuth clients, connectors and user identities remain eligible,
// while browser sessions (authsessions, from Dex 2.46) count as session state.
// Resource names match Dex's Kubernetes storage registrations, including their
// unusual plurals.
func TransientResources() []string {
	return []string{
		"certificaterequests.cert-manager.io",
		"orders.acme.cert-manager.io",
		"challenges.acme.cert-manager.io",
		"authcodes.dex.coreos.com",
		"authrequests.dex.coreos.com",
		"signingkeies.dex.coreos.com",
		"refreshtokens.dex.coreos.com",
		"offlinesessionses.dex.coreos.com",
		"devicerequests.dex.coreos.com",
		"devicetokens.dex.coreos.com",
		"authsessions.dex.coreos.com",
	}
}

func projectResources() []string {
	return []string{"projects.kipper.run", "resourceadjustments.kipper.run"}
}

func clusterIdentityResources() []string {
	return []string{"platformconfigs.kipper.run", "clusteridentities.kipper.run"}
}

// BackedUpClusterResources returns the cluster-scoped Kipper kinds selected by
// Backup. Velero can also include dependencies of namespaced objects, such as
// the PV backing a PVC. Each call returns a fresh slice.
func BackedUpClusterResources() []string {
	return append(projectResources(), clusterIdentityResources()...)
}

// ShareManagerLabel and ShareManagerComponent identify Longhorn's
// share-manager pods for exclusion from backups. Longhorn recreates these
// pods from their volumes.
const (
	ShareManagerLabel     = "longhorn.io/component"
	ShareManagerComponent = "share-manager"
)

// Backup overwrites excludedNamespaceScopedResources and
// includedClusterScopedResources in a non-nil Velero Backup spec with the
// cert-manager issuance and Dex key and session exclusions, plus the Kipper
// cluster resource selection. It also excludes share-manager pods through
// ExcludeShareManagers.
// Callers control namespace selection. Velero's scoped filters cannot be
// combined with includedResources, excludedResources or includeClusterResources.
func Backup(spec map[string]interface{}) {
	spec["excludedNamespaceScopedResources"] = toAnySlice(TransientResources())
	spec["includedClusterScopedResources"] = toAnySlice(BackedUpClusterResources())
	ExcludeShareManagers(spec)
}

// ExcludeShareManagers mutates a non-nil Velero Backup or Schedule template
// spec to exclude ShareManagerComponent with a NotIn requirement on
// ShareManagerLabel. This requirement also matches objects without the label.
// Selectors must use the map[string]interface{} and []interface{} representation
// used by Kubernetes unstructured objects.
//
// The requirement is added to every branch of a non-empty orLabelSelectors.
// Otherwise, orLabelSelectors is removed and labelSelector is updated or created.
// Existing selector criteria are preserved. A selector with the NotIn requirement
// recognized by ExcludesShareManagers is unchanged. Other spec fields are unchanged.
// Callers must supply at most one selector field because Velero rejects both.
func ExcludeShareManagers(spec map[string]interface{}) {
	if branches, ok := spec["orLabelSelectors"].([]interface{}); ok && len(branches) > 0 {
		for i, b := range branches {
			selector, _ := b.(map[string]interface{})
			branches[i] = withShareManagerExclusion(selector)
		}
		return
	}
	delete(spec, "orLabelSelectors")
	selector, _ := spec["labelSelector"].(map[string]interface{})
	spec["labelSelector"] = withShareManagerExclusion(selector)
}

// ExcludesShareManagers reports whether a label selector contains a NotIn
// requirement on ShareManagerLabel whose values include ShareManagerComponent.
// It expects Kubernetes unstructured maps and slices, as in ExcludeShareManagers.
// A nil selector returns false. Other ways to exclude the component are not recognized.
func ExcludesShareManagers(selector map[string]interface{}) bool {
	requirements, _ := selector["matchExpressions"].([]interface{})
	for _, r := range requirements {
		m, _ := r.(map[string]interface{})
		if m["key"] != ShareManagerLabel || m["operator"] != "NotIn" {
			continue
		}
		values, _ := m["values"].([]interface{})
		for _, v := range values {
			if v == ShareManagerComponent {
				return true
			}
		}
	}
	return false
}

// SelectorsExcludeShareManagers reports whether a Backup or Schedule template
// spec contains the exclusion recognized by ExcludesShareManagers. Every branch
// of a nonempty orLabelSelectors must contain it. Otherwise, labelSelector must
// contain it. The spec must use Kubernetes unstructured maps and slices.
// A nil spec or a missing selector returns false.
func SelectorsExcludeShareManagers(spec map[string]interface{}) bool {
	if branches, ok := spec["orLabelSelectors"].([]interface{}); ok && len(branches) > 0 {
		for _, b := range branches {
			selector, _ := b.(map[string]interface{})
			if !ExcludesShareManagers(selector) {
				return false
			}
		}
		return true
	}
	selector, _ := spec["labelSelector"].(map[string]interface{})
	return ExcludesShareManagers(selector)
}

// literalNamespace matches a namespace name with no pattern characters.
var literalNamespace = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// LacksShareManagerExclusion reports whether a Backup or Schedule template spec
// needs the share-manager exclusion under kip's backup admission policy and
// lacks it. The exclusion is required unless excludedNamespaces contains the
// exact name longhorn-system or includedNamespaces is a nonempty list of literal
// namespace names other than longhorn-system. SelectorsExcludeShareManagers
// checks the selectors. The spec must use Kubernetes unstructured maps and slices.
// A nil spec returns true.
func LacksShareManagerExclusion(spec map[string]interface{}) bool {
	included, _ := spec["includedNamespaces"].([]interface{})
	excluded, _ := spec["excludedNamespaces"].([]interface{})
	if slices.Contains(excluded, interface{}("longhorn-system")) {
		return false
	}
	outside := len(included) > 0
	for _, n := range included {
		name, _ := n.(string)
		outside = outside && name != "longhorn-system" && literalNamespace.MatchString(name)
	}
	return !outside && !SelectorsExcludeShareManagers(spec)
}

// ShareManagerSelector returns a label selector holding only the
// share-manager exclusion. Each call returns a fresh map.
func ShareManagerSelector() map[string]interface{} {
	return withShareManagerExclusion(nil)
}

func withShareManagerExclusion(selector map[string]interface{}) map[string]interface{} {
	if selector == nil {
		selector = map[string]interface{}{}
	}
	if ExcludesShareManagers(selector) {
		return selector
	}
	requirements, _ := selector["matchExpressions"].([]interface{})
	selector["matchExpressions"] = append(requirements, map[string]interface{}{
		"key": ShareManagerLabel, "operator": "NotIn", "values": []interface{}{ShareManagerComponent},
	})
	return selector
}

// BackupWholeCluster applies Backup to a non-nil spec, then selects every
// cluster-scoped kind. Callers must leave namespace selection unrestricted
// to back up every namespace.
func BackupWholeCluster(spec map[string]interface{}) {
	Backup(spec)
	spec["includedClusterScopedResources"] = []interface{}{"*"}
}

// Restore overwrites excludedResources in a non-nil Velero Restore spec with
// TransientResources, platform configuration and cluster identity. Projects and
// resource adjustments are also excluded unless clusterResources is true.
// When true, clusterResources sets includeClusterResources to true. Otherwise,
// that field is unchanged so a fresh spec uses Velero's automatic selection,
// which allows PVs behind restored PVCs to be restored with them. Setting the
// field to false would leave those PVCs bound to missing volumes.
func Restore(spec map[string]interface{}, clusterResources bool) {
	excluded := TransientResources()
	if !clusterResources {
		excluded = append(excluded, projectResources()...)
	}
	excluded = append(excluded, clusterIdentityResources()...)
	spec["excludedResources"] = toAnySlice(excluded)
	if clusterResources {
		spec["includeClusterResources"] = true
	}
}

func toAnySlice(items []string) []interface{} {
	out := make([]interface{}, len(items))
	for i, item := range items {
		out[i] = item
	}
	return out
}

// Covers reports whether a Backup's spec.includedNamespaces and
// spec.excludedNamespaces definitely select namespace. Exclusions take precedence,
// and an empty inclusion list includes every namespace. Patterns support literal
// names and the * and ? wildcards. Patterns containing brackets, braces,
// backslashes or !, and malformed patterns, are treated as uncertain.
// An uncertain inclusion is ignored. Any uncertain exclusion makes Covers return
// false because coverage cannot be confirmed.
func Covers(included, excluded []string, namespace string) bool {
	return coverage(included, excluded, namespace, false)
}

// MayCover reports whether a Backup's namespace selection could include namespace,
// so guards can block operations when coverage is uncertain. It uses the same
// patterns, exclusion precedence and empty-list behavior as Covers, but treats
// uncertain inclusions as matches and ignores uncertain exclusions.
func MayCover(included, excluded []string, namespace string) bool {
	return coverage(included, excluded, namespace, true)
}

func coverage(included, excluded []string, namespace string, mayCover bool) bool {
	for _, pattern := range excluded {
		matched, certain := matchNamespace(pattern, namespace)
		if (certain && matched) || (!certain && !mayCover) {
			return false
		}
	}
	if len(included) == 0 {
		return true
	}
	for _, pattern := range included {
		matched, certain := matchNamespace(pattern, namespace)
		if (certain && matched) || (!certain && mayCover) {
			return true
		}
	}
	return false
}

// matchNamespace evaluates the subset of Velero's gobwas/glob patterns that
// path.Match handles equivalently for namespace names, which contain no slash.
// Bracket sets and {a,b} alternatives differ between the matchers, so these
// constructs and escapes are conservatively reported as uncertain.
func matchNamespace(pattern, namespace string) (matched, certain bool) {
	if strings.ContainsAny(pattern, `[]{}\!`) {
		return false, false
	}
	matched, err := path.Match(pattern, namespace)
	return matched, err == nil
}

// PodReplacedAnnotation marks a cancellation request for a volume restore
// whose original pod disappeared or was replaced.
const PodReplacedAnnotation = "kipper.run/pod-replaced"

// jobRunLabel identifies pods created by the Kubernetes Job controller.
const jobRunLabel = "batch.kubernetes.io/job-name"

// RestoreJobsWithoutRunning sets restoreStatus on a non-nil Velero Restore
// spec to preserve Kipper Job outcomes. By default, Velero drops custom
// resource status and can rerun failed or unfinished batch Jobs.
//
// Pass the restore's resource filter as requested, or an empty slice for all
// resources. Explicitly requesting "jobs" or "jobs.batch" leaves the resource
// exclusions and selector unchanged. Otherwise, the function excludes batch
// Jobs and, if pods are in scope, replaces labelSelector to exclude objects
// with the Job pod label. Velero applies this selector to every resource kind
// and rejects it in combination with orLabelSelectors.
func RestoreJobsWithoutRunning(spec map[string]interface{}, requested []string) {
	spec["restoreStatus"] = map[string]interface{}{"includedResources": []interface{}{"jobs.kipper.run"}}
	pods := len(requested) == 0
	for _, r := range requested {
		switch strings.TrimSpace(r) {
		case "jobs", "jobs.batch":
			return
		case "pods", "*":
			pods = true
		}
	}
	excluded, _ := spec["excludedResources"].([]interface{})
	spec["excludedResources"] = append(excluded, "jobs.batch")
	if !pods {
		return
	}
	spec["labelSelector"] = map[string]interface{}{"matchExpressions": []interface{}{
		map[string]interface{}{"key": jobRunLabel, "operator": "DoesNotExist"},
	}}
}

// Unfinished reports whether a Backup in phase may still write data. Completed,
// PartiallyFailed, Failed, FailedValidation and Deleting return false. All other
// phases return true, including unknown phases and an empty phase before Velero
// picks up the Backup.
func Unfinished(phase string) bool {
	switch phase {
	case "Completed", "PartiallyFailed", "Failed", "FailedValidation", "Deleting":
		return false
	}
	return true
}
