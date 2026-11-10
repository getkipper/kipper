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

const shareManagerPinPolicyName = "kipper-longhorn-share-manager-pin"

const (
	kipperClassEncryptionQuery    = `kubectl get storageclasses --request-timeout=30s -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.parameters.encrypted}{"\n"}{end}'`
	longhornVolumeEncryptionQuery = `kubectl -n longhorn-system get volumes.longhorn.io --ignore-not-found --request-timeout=30s -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.spec.encrypted}{"\n"}{end}'`
	shareManagerPinPolicyQuery    = `kubectl get validatingadmissionpolicy ` + shareManagerPinPolicyName + ` --ignore-not-found --request-timeout=30s -o jsonpath='{.metadata.name}'`
	pendingClaimsQuery            = `kubectl get pvc -A --request-timeout=30s -o jsonpath='{range .items[?(@.status.phase=="Pending")]}{.metadata.namespace}/{.metadata.name}{"\t"}{.spec.storageClassName}{"\n"}{end}'`
	shareManagerPinBindingQuery   = `kubectl get validatingadmissionpolicybinding ` + shareManagerPinPolicyName + ` --ignore-not-found --request-timeout=30s -o jsonpath='{.spec.policyName}{"\t"}{.spec.validationActions}'`
)

// encryptedClassParameters configure encryption for new volumes using
// VolumeKeySecret and restrict share managers to control-plane nodes.
var encryptedClassParameters = func() map[string]string {
	params := map[string]string{
		"encrypted":                "true",
		"shareManagerNodeSelector": "node-role.kubernetes.io/control-plane:true",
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
	out, err := client.Run(pendingClaimsQuery)
	if err != nil {
		return fmt.Errorf("reading the Pending volume claims before replacing the %s StorageClass: %w", class, err)
	}
	var pending []string
	for _, f := range encryptionRows(out) {
		if f[1] == class {
			pending = append(pending, f[0])
		}
	}
	if len(pending) > 0 {
		return fmt.Errorf("kip can replace the %s StorageClass with an encrypted one only when no claim on it is Pending. %s %s. Wait until %s bound, or delete %s, then run this command again", class, strings.Join(pending, ", "), plural(len(pending), "is Pending", "are Pending"), plural(len(pending), "it is", "they are"), plural(len(pending), "it", "them"))
	}
	return nil
}

// storageClassEncryption reads the record for encryption in progress or enabled.
// It returns nil when the record is absent and neither Kipper's Longhorn classes
// nor any Longhorn volume indicates encryption. A missing fingerprint, an
// unsupported state, encryption without a record, or a read failure is an error.
// It only reads cluster state.
func storageClassEncryption(client CommandRunner) (*VolumeEncryptionRecord, error) {
	rec, err := ReadVolumeEncryptionRecord(client)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, encryptedStorageWithoutRecord(client)
	}
	if !rec.WellFormed() {
		return nil, fmt.Errorf("ConfigMap %s/%s is not in the form kip writes, so kip leaves the Longhorn storage classes as they are. Leave Secret %s/%s in place", NodeRecordsNamespace, VolumeEncryptionConfigMap, VolumeKeyNamespace, VolumeKeySecret)
	}
	return rec, nil
}

// encryptedRenderGates checks readiness before creating or replacing an encrypted
// class. It requires completed key replacement and backup checks, the recorded key
// in a backup-excluded Secret without a last-applied annotation, Longhorn readiness,
// and the share-manager pin policy with its Deny binding. It only reads cluster
// state and returns errors without exposing the key.
func encryptedRenderGates(client CommandRunner, rec *VolumeEncryptionRecord) error {
	switch {
	case rec.ReplacingKey:
		return errors.New("kip is replacing the volume encryption key. Run 'kip cluster volume-encryption enable' to finish, then run this command again")
	case !rec.BackupsChecked:
		return errors.New("kip has not checked the backup schedules for volume encryption yet. Run 'kip cluster volume-encryption enable' to finish, then run this command again")
	}

	live, err := readVolumeKeySecret(client)
	if err != nil {
		return err
	}
	secret := VolumeKeyNamespace + "/" + VolumeKeySecret
	switch {
	case !live.Exists:
		return fmt.Errorf("the key Secret %s is missing. %s. Then run this command again", secret, MissingKeyAdvice(*rec))
	case live.Key == nil || VolumeKeyFingerprint(live.Key) != rec.Fingerprint:
		return fmt.Errorf("the key Secret %s does not hold the recorded key. Restore it with 'kip cluster volume-encryption key import --from <file>', then run this command again", secret)
	case !live.safe():
		return fmt.Errorf("the key Secret %s lacks its backup exclusion label or keeps a copy of the key in its last-applied annotation, so a backup could copy the key. %s, then run this command again", secret, RewriteKeyAdvice(*rec))
	}

	blockers, err := longhornEncryptionBlockers(client)
	if err != nil {
		return err
	}
	if len(blockers) > 0 {
		return fmt.Errorf("creating or updating the encrypted Longhorn storage classes is blocked. %s", strings.Join(blockers, ". "))
	}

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
	out, err = client.Run(longhornVolumeEncryptionQuery)
	if err != nil {
		return fmt.Errorf("reading the Longhorn volumes: %w", err)
	}
	volumes := 0
	for _, f := range encryptionRows(out) {
		// spec.encrypted is a boolean field, which kubectl prints as true or false.
		if f[1] == "true" {
			volumes++
		}
	}
	switch volumes {
	case 0:
	case 1:
		found = append(found, "1 Longhorn volume")
	default:
		found = append(found, fmt.Sprintf("%d Longhorn volumes", volumes))
	}
	if len(found) == 0 {
		return nil
	}
	return fmt.Errorf("kip found encrypted storage (%s). ConfigMap %s/%s, its volume encryption record, is missing, so kip leaves the Longhorn storage classes unchanged. Leave Secret %s/%s in place", strings.Join(found, ", "), NodeRecordsNamespace, VolumeEncryptionConfigMap, VolumeKeyNamespace, VolumeKeySecret)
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
