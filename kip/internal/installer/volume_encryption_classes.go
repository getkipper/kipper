package installer

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/getkipper/kipper/controller/pkg/platform"
)

// ShareManagerPinPolicyName names the ValidatingAdmissionPolicy and binding
// that require encrypted share managers to select server nodes.
const ShareManagerPinPolicyName = "kipper-longhorn-share-manager-pin"

const shareManagerPinPolicyName = ShareManagerPinPolicyName

const (
	kipperClassEncryptionQuery    = `kubectl get storageclasses --request-timeout=30s -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.parameters.encrypted}{"\n"}{end}'`
	longhornVolumeEncryptionQuery = `kubectl -n longhorn-system get volumes.longhorn.io --ignore-not-found --request-timeout=30s -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.spec.encrypted}{"\t"}{.status.kubernetesStatus.namespace}{"\t"}{.status.kubernetesStatus.pvcName}{"\t"}{.status.kubernetesStatus.lastPVCRefAt}{"\t"}{.status.state}{"\n"}{end}'`
	shareManagerPinPolicyQuery    = `kubectl get validatingadmissionpolicy ` + shareManagerPinPolicyName + ` --ignore-not-found --request-timeout=30s -o jsonpath='{.metadata.name}'`
	pendingClaimsQuery            = `kubectl get pvc -A --request-timeout=30s -o jsonpath='{range .items[?(@.status.phase=="Pending")]}{.metadata.namespace}/{.metadata.name}{"\t"}{.spec.storageClassName}{"\n"}{end}'`
	shareManagerPinBindingQuery   = `kubectl get validatingadmissionpolicybinding ` + shareManagerPinPolicyName + ` --ignore-not-found --request-timeout=30s -o jsonpath='{.spec.policyName}{"\t"}{.spec.validationActions}'`
)

// encryptedClassParameters configure encryption for new volumes using
// VolumeKeySecret and restrict share managers to control-plane nodes.
var encryptedClassParameters = func() map[string]string {
	params := map[string]string{
		"encrypted":                "true",
		"shareManagerNodeSelector": ServerShareManagerSelector,
	}
	for _, op := range []string{"provisioner", "node-publish", "node-stage", "node-expand"} {
		params["csi.storage.k8s.io/"+op+"-secret-name"] = VolumeKeySecret
		params["csi.storage.k8s.io/"+op+"-secret-namespace"] = VolumeKeyNamespace
	}
	return params
}()

// withEncryption returns a copy of params with encryption parameters added
// when encrypted is true.
func withEncryption(params map[string]string, encrypted bool) map[string]string {
	out := maps.Clone(params)
	if encrypted {
		maps.Copy(out, encryptedClassParameters)
	}
	return out
}

// classCurrent requires base to pass and all encryption parameters to match
// for an encrypted class or to be absent for a plaintext class.
func classCurrent(base func(map[string]interface{}) bool, encrypted bool) func(map[string]interface{}) bool {
	return func(params map[string]interface{}) bool {
		if !base(params) {
			return false
		}
		for k, v := range encryptedClassParameters {
			value, set := params[k]
			if (encrypted && value != v) || (!encrypted && set) {
				return false
			}
		}
		return true
	}
}

// EncryptsVolumes reports whether to treat a StorageClass as encrypted.
// It uses strconv.ParseBool, which accepts values such as "1" and "True".
// An empty value or one that parses as false means plaintext. Invalid values
// are treated as encrypted to prevent replacing potentially encrypted classes
// with plaintext ones.
func EncryptsVolumes(encrypted string) bool {
	if encrypted == "" {
		return false
	}
	on, err := strconv.ParseBool(encrypted)
	return on || err != nil
}

// classEncrypts applies EncryptsVolumes to a StorageClass in kubectl's JSON
// output and returns an error if the JSON cannot be decoded.
func classEncrypts(raw string) (bool, error) {
	var class struct {
		Parameters map[string]string `json:"parameters"`
	}
	if err := json.Unmarshal([]byte(raw), &class); err != nil {
		return false, err
	}
	return EncryptsVolumes(class.Parameters["encrypted"]), nil
}

// refuseWhileClaimsPending returns an error naming every Pending claim on the
// class, because a provisioning request may already hold its old parameters.
// Read failures also return an error.
func refuseWhileClaimsPending(client CommandRunner, class string) error {
	pending, err := pendingClaimsOn(client, class)
	if err != nil {
		return fmt.Errorf("before replacing the %s StorageClass, %w", class, err)
	}
	if len(pending) > 0 {
		return fmt.Errorf("kip can replace the %s StorageClass with an encrypted one only when no claim on it is Pending. %s %s. Wait until %s bound, or delete %s, then run this command again", class, strings.Join(pending, ", "), plural(len(pending), "is Pending", "are Pending"), plural(len(pending), "it is", "they are"), plural(len(pending), "it", "them"))
	}
	return nil
}

// pendingClaimsOn returns the Pending claims, as namespace/name, whose
// StorageClass is one of classes.
func pendingClaimsOn(client CommandRunner, classes ...string) ([]string, error) {
	out, err := client.Run(pendingClaimsQuery)
	if err != nil {
		return nil, failedRead("reading the Pending volume claims", out, err)
	}
	var pending []string
	for _, f := range encryptionRows(out) {
		if slices.Contains(classes, f[1]) {
			pending = append(pending, f[0])
		}
	}
	return pending, nil
}

// storageClassEncryption reads the record for encryption in progress or enabled.
// It returns nil when the record is absent, neither Kipper's Longhorn classes
// nor any Longhorn volume indicates encryption, and spec.volumeEncryption is not
// "on". A missing fingerprint, an unsupported record state or a read failure
// returns an error, as does encryption indicated by storage or the setting
// without a record. It only reads cluster state.
func storageClassEncryption(client CommandRunner) (*VolumeEncryptionRecord, error) {
	rec, err := ReadVolumeEncryptionRecord(client)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		if err := encryptedStorageWithoutRecord(client); err != nil {
			return nil, err
		}
		setting, err := volumeEncryptionSetting(client)
		if err != nil {
			return nil, err
		}
		if setting == "on" {
			return nil, fmt.Errorf("spec.volumeEncryption is on, but ConfigMap %s/%s, kip's record of the key, is missing, so kip does not know whether new volumes should be encrypted and leaves the Longhorn storage classes unchanged. Run 'kip cluster volume-encryption enable' to turn encryption on or to record the key the cluster already uses", NodeRecordsNamespace, VolumeEncryptionConfigMap)
		}
		return nil, nil
	}
	if !rec.WellFormed() {
		return nil, fmt.Errorf("ConfigMap %s/%s is not in the form kip writes, so kip leaves the Longhorn storage classes as they are. Leave Secret %s/%s in place", NodeRecordsNamespace, VolumeEncryptionConfigMap, VolumeKeyNamespace, VolumeKeySecret)
	}
	return rec, nil
}

// encryptedRenderGates checks readiness before creating or replacing an encrypted
// class. It requires completed key replacement and backup checks, the recorded key
// in a backup-excluded Secret without a last-applied annotation, Longhorn readiness,
// and an enforced share-manager pin. It only reads cluster state and runs
// server-side dry runs, and returns errors without exposing the key.
func encryptedRenderGates(client CommandRunner, rec *VolumeEncryptionRecord) error {
	switch {
	case rec.ReplacingKey:
		return errors.New("kip is replacing the volume encryption key. Run 'kip cluster volume-encryption enable' to finish, then run this command again")
	case !rec.BackupsChecked:
		return errors.New("kip has not checked the backup schedules for volume encryption yet. Run 'kip cluster volume-encryption enable' to finish, then run this command again")
	}

	if err := requireRecordedKey(client, rec); err != nil {
		return err
	}

	blockers, err := longhornEncryptionBlockers(client)
	if err != nil {
		return err
	}
	if len(blockers) > 0 {
		return fmt.Errorf("creating or updating the encrypted Longhorn storage classes is blocked. %s", strings.Join(blockers, ". "))
	}

	return shareManagerPinEnforced(client)
}

// requireRecordedKey returns an error that says what to do unless the key
// Secret holds the recorded key in the form kip writes, excluded from backups.
func requireRecordedKey(client CommandRunner, rec *VolumeEncryptionRecord) error {
	live, err := readVolumeKeySecret(client)
	if err != nil {
		return err
	}
	secret := VolumeKeyNamespace + "/" + VolumeKeySecret
	switch {
	case len(live.Value) == 0:
		return fmt.Errorf("the key Secret %s %s. %s. Then run this command again", secret, live.MissingKey(), MissingKeyAdvice(*rec))
	case !holdsRecordedValue(*rec, live):
		return fmt.Errorf("the key Secret %s does not hold the recorded key. %s, then run this command again", secret, RestoreKeyAdvice(*rec, live))
	case live.Key == nil:
		return fmt.Errorf("the key Secret %s holds the recorded key with settings other than kip writes. %s, then run this command again", secret, RewriteKeyAdvice(*rec))
	case !live.safe():
		return fmt.Errorf("the key Secret %s lacks its backup exclusion label or keeps a copy of the key in its last-applied annotation, so a backup could copy the key. %s, then run this command again", secret, RewriteKeyAdvice(*rec))
	}
	return nil
}

// shareManagerPinBound returns an error unless the share-manager pin policy
// exists and its binding names it with the Deny action.
func shareManagerPinBound(client CommandRunner) error {
	out, err := client.Run(shareManagerPinPolicyQuery)
	if err != nil {
		return failedRead("reading ValidatingAdmissionPolicy "+shareManagerPinPolicyName, out, err)
	}
	if kubectlLine(out) != shareManagerPinPolicyName {
		return fmt.Errorf("ValidatingAdmissionPolicy %s is missing, so encrypted share managers could run outside the server nodes. Run 'kip upgrade' to restore it, then run this command again", shareManagerPinPolicyName)
	}
	out, err = client.Run(shareManagerPinBindingQuery)
	if err != nil {
		return failedRead("reading ValidatingAdmissionPolicyBinding "+shareManagerPinPolicyName, out, err)
	}
	f := strings.SplitN(kubectlLine(out), "\t", 2)
	if len(f) != 2 || f[0] != shareManagerPinPolicyName || !strings.Contains(f[1], `"Deny"`) {
		return fmt.Errorf("ValidatingAdmissionPolicyBinding %s is missing, references another policy, or lacks the Deny action, so encrypted share managers could run outside the server nodes. Run 'kip upgrade' to restore it, then run this command again", shareManagerPinPolicyName)
	}
	return nil
}

// EncryptedClassDrift returns sorted names of missing or mismatched encryption
// parameters. The encrypted parameter accepts any value strconv.ParseBool reads
// as true. Invalid values count as drift. A nil result means the parameters
// match kip's configuration for encryption with the key Secret and share managers
// restricted to control-plane nodes. The caller must check the provisioner.
func EncryptedClassDrift(params map[string]string) []string {
	var drift []string
	for k, v := range encryptedClassParameters {
		if k == "encrypted" {
			if on, err := strconv.ParseBool(params[k]); err == nil && on {
				continue
			}
		} else if params[k] == v {
			continue
		}
		drift = append(drift, k)
	}
	slices.Sort(drift)
	return drift
}

// encryptedStorageWithoutRecord checks for encryption when the cluster has no
// record. It returns an error if a Kipper Longhorn class is treated as encrypted,
// any Longhorn volume is encrypted, or either read fails.
func encryptedStorageWithoutRecord(client CommandRunner) error {
	var found []string
	out, err := client.Run(kipperClassEncryptionQuery)
	if err != nil {
		return failedRead("reading the StorageClasses", out, err)
	}
	for _, f := range encryptionRows(out) {
		if (f[0] == singleCopyClass || f[0] == platform.LonghornReplicatedClass) && EncryptsVolumes(f[1]) {
			found = append(found, "StorageClass "+f[0])
		}
	}
	encrypted, err := encryptedLonghornVolumes(client)
	if err != nil {
		return err
	}
	switch volumes := len(encrypted); volumes {
	case 0:
	case 1:
		found = append(found, "1 Longhorn volume")
	default:
		found = append(found, fmt.Sprintf("%d Longhorn volumes", volumes))
	}
	if len(found) == 0 {
		return nil
	}
	return fmt.Errorf("kip found encrypted storage (%s). ConfigMap %s/%s, its volume encryption record, is missing, so kip leaves the Longhorn storage classes unchanged. Leave Secret %s/%s in place, and run 'kip cluster volume-encryption enable' to record the key it holds", strings.Join(found, ", "), NodeRecordsNamespace, VolumeEncryptionConfigMap, VolumeKeyNamespace, VolumeKeySecret)
}

// settingPrefix marks the value line in volumeEncryptionSetting's output, which
// also carries kubectl's warnings from stderr.
const settingPrefix = "setting="

// volumeEncryptionSetting reads PlatformConfig.spec.volumeEncryption with
// kubectl. A missing PlatformConfig, an unset field or a PlatformConfig kind the
// API server does not serve yet returns an empty string. Other read failures
// return an error.
func volumeEncryptionSetting(client CommandRunner) (string, error) {
	out, err := client.Run(`kubectl get platformconfig platform --ignore-not-found --request-timeout=30s -o jsonpath='{"` + settingPrefix + `"}{.spec.volumeEncryption}'`)
	if err != nil {
		if strings.Contains(out, "doesn't have a resource type") {
			return "", nil
		}
		return "", failedRead("reading spec.volumeEncryption", out, err)
	}
	value := ""
	for _, line := range strings.Split(out, "\n") {
		if v, found := strings.CutPrefix(strings.TrimSpace(line), settingPrefix); found {
			value = v
		}
	}
	return value, nil
}

// EncryptedVolume describes an encrypted or plaintext Longhorn volume for
// encryption status reporting.
type EncryptedVolume struct {
	Name         string
	Namespace    string
	Claim        string
	ClaimDeleted bool
	Attached     bool
}

// String names the volume by its claim, or by the volume name when it has no
// claim or the claim was deleted.
func (v EncryptedVolume) String() string {
	switch {
	case v.Claim == "":
		return v.Name + " (no claim)"
	case v.ClaimDeleted:
		return fmt.Sprintf("%s (claim %s/%s deleted)", v.Name, v.Namespace, v.Claim)
	default:
		return v.Namespace + "/" + v.Claim
	}
}

// encryptedLonghornVolumes returns the Longhorn volumes whose spec.encrypted is
// true, sorted by String. An error means the list could not be read, so callers
// cannot rule out encrypted volumes.
func encryptedLonghornVolumes(client CommandRunner) ([]EncryptedVolume, error) {
	return longhornVolumesByEncryption(client, true)
}

// longhornVolumesByEncryption returns volumes sorted by String. When encrypted
// is true, it selects volumes with spec.encrypted set to true. Otherwise, it
// selects volumes with a false or missing value. Read failures return an error.
func longhornVolumesByEncryption(client CommandRunner, encrypted bool) ([]EncryptedVolume, error) {
	out, err := client.Run(longhornVolumeEncryptionQuery)
	if err != nil {
		return nil, failedRead("reading the Longhorn volumes", out, err)
	}
	var volumes []EncryptedVolume
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "Warning:") {
			continue
		}
		// Volume rows always contain tabs, so skip diagnostics without them.
		if !strings.Contains(line, "\t") {
			continue
		}
		f := append(strings.Split(line, "\t"), make([]string, 6)...)
		// spec.encrypted is a boolean field, which kubectl prints as true or false.
		if (strings.TrimSpace(f[1]) == "true") != encrypted {
			continue
		}
		volumes = append(volumes, EncryptedVolume{
			Name:         strings.TrimSpace(f[0]),
			Namespace:    strings.TrimSpace(f[2]),
			Claim:        strings.TrimSpace(f[3]),
			ClaimDeleted: strings.TrimSpace(f[4]) != "",
			Attached:     strings.TrimSpace(f[5]) == "attached",
		})
	}
	slices.SortFunc(volumes, func(a, b EncryptedVolume) int { return strings.Compare(a.String(), b.String()) })
	return volumes, nil
}

// encryptionRows splits kubectl output into name/value pairs at the first tab,
// skipping blank lines and lines starting with "Warning:". Missing values are empty.
func encryptionRows(out string) [][2]string {
	var rows [][2]string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "Warning:") {
			continue
		}
		name, flag, _ := strings.Cut(line, "\t")
		rows = append(rows, [2]string{strings.TrimSpace(name), strings.TrimSpace(flag)})
	}
	return rows
}
