package doctor

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/getkipper/kipper/kip/internal/installer"
)

// VolumeEncryptionState holds volume encryption observations for kip doctor.
// Key records Secret metadata and key presence without storing the key. Record
// is nil when no record exists. The remaining fields are read only for a
// well-formed record, and pin and placement checks require its state to be on.
// PinMissing lists absent resource kinds. PinDrift names the first kind that
// differs from kip's manifest, checking the policy before its binding.
type VolumeEncryptionState struct {
	Record     *installer.VolumeEncryptionRecord
	Key        installer.VolumeKeyMetadata
	PinMissing []string
	PinDrift   string
	OffServer  []installer.OffServerShareManager
}

var errVolumeKeyNeedsSSH = errors.New("the volume encryption key Secret requires SSH so kip can check its labels, annotations and key presence without returning the key")

var pinResources = []struct{ kind, resource string }{
	{"ValidatingAdmissionPolicy", "validatingadmissionpolicies.admissionregistration.k8s.io"},
	{"ValidatingAdmissionPolicyBinding", "validatingadmissionpolicybindings.admissionregistration.k8s.io"},
}

// fetchVolumeEncryptionOverSSH reads the volume encryption record. For a
// well-formed record it reads the key Secret's metadata, and once the record
// is on, the share-manager pin and the encrypted share managers outside the
// server nodes. VolumeKeyMetadataQuery keeps the key out of command output,
// and Secret read errors omit command output.
func fetchVolumeEncryptionOverSSH(r Runner) (VolumeEncryptionState, error) {
	client := readOnlyRunner{r}
	rec, err := installer.ReadVolumeEncryptionRecord(client)
	state := VolumeEncryptionState{Record: rec}
	if err != nil || rec == nil || !rec.WellFormed() {
		return state, err
	}

	out, err := r.Run(installer.VolumeKeyMetadataQuery)
	if err != nil {
		return state, fmt.Errorf("reading the metadata of Secret %s/%s failed", installer.VolumeKeyNamespace, installer.VolumeKeySecret)
	}
	state.Key = installer.ParseVolumeKeyMetadata(out)
	if rec.State != "on" {
		return state, nil
	}

	specs := make([]map[string]any, len(pinResources))
	for i, p := range pinResources {
		out, err := r.Run(fmt.Sprintf("kubectl get %s %s --ignore-not-found -o json %s", p.resource, installer.ShareManagerPinPolicyName, requestTimeout))
		if err != nil {
			return state, fmt.Errorf("reading %s %s: %w", p.kind, installer.ShareManagerPinPolicyName, commandError(out, err))
		}
		if out = withoutWarnings(out); out == "" {
			state.PinMissing = append(state.PinMissing, p.kind)
			continue
		}
		var obj struct {
			Spec map[string]any `json:"spec"`
		}
		if err := json.Unmarshal([]byte(out), &obj); err != nil {
			return state, fmt.Errorf("reading %s %s: %w", p.kind, installer.ShareManagerPinPolicyName, err)
		}
		specs[i] = obj.Spec
	}
	if len(state.PinMissing) == 0 {
		if state.PinDrift, err = installer.ShareManagerPinDrift(specs[0], specs[1]); err != nil {
			return state, err
		}
	}

	state.OffServer, err = installer.ReadOffServerShareManagers(client)
	return state, err
}

// readOnlyRunner lets the installer's cluster reads run on a Runner, which
// cannot send input to a command.
type readOnlyRunner struct{ Runner }

func (readOnlyRunner) RunStdin(string, io.Reader) (string, error) {
	return "", errors.New("kip doctor only reads the cluster")
}

// CheckVolumeEncryption evaluates the recorded key Secret, backup exclusion and
// last-applied annotation without reading the key. Once encryption is on, it
// also checks the share-manager pin against kip's manifest and verifies that
// encrypted share managers run on servers. A missing key, malformed record,
// missing or changed pin, or off-server share manager fails the check. A missing
// backup exclusion label, a last-applied annotation, an unfinished enable, or
// a key replacement in progress produces a warning. Failures take precedence.
// Missing reads skip the check. An absent record passes as off. The boolean is
// false when a successfully read storage mode is nonempty and not Longhorn.
func CheckVolumeEncryption(snap Snapshot) (Result, bool) {
	const id, label = "volume-encryption", "Volume encryption"
	if err, ok := snap.Missing[PartStorage]; ok {
		return notChecked(id, label, PartStorage, err), true
	}
	if snap.Storage != "" && snap.Storage != installer.StorageLonghorn {
		return Result{}, false
	}
	if err, ok := snap.Missing[PartVolumeEncryption]; ok {
		return notChecked(id, label, PartVolumeEncryption, err), true
	}
	state := snap.VolumeEncryption
	if state.Record == nil {
		return Result{ID: id, Label: label, Status: Pass, Message: "off"}, true
	}
	rec := *state.Record
	if !rec.WellFormed() {
		return Result{ID: id, Label: label, Status: Fail, Message: fmt.Sprintf("ConfigMap %s/%s is not in the form kip writes. Run 'kip status' for details",
			installer.NodeRecordsNamespace, installer.VolumeEncryptionConfigMap)}, true
	}

	var fails, warns []string
	secret := "Secret " + installer.VolumeKeyNamespace + "/" + installer.VolumeKeySecret
	switch {
	case !state.Key.Exists:
		fails = append(fails, secret+" is missing")
	case !state.Key.HoldsKey:
		fails = append(fails, secret+" holds no key")
	}
	if state.Key.Exists && !state.Key.Labeled {
		warns = append(warns, secret+" lacks its backup exclusion label, so a backup can copy the key")
	}
	if state.Key.LastApplied {
		warns = append(warns, secret+" has a last-applied annotation that may contain a copy of its data")
	}
	if rec.ReplacingKey {
		warns = append(warns, "kip is replacing the volume encryption key")
	}
	if rec.State == "on" {
		for _, kind := range state.PinMissing {
			fails = append(fails, fmt.Sprintf("%s %s is missing", kind, installer.ShareManagerPinPolicyName))
		}
		if state.PinDrift != "" {
			fails = append(fails, fmt.Sprintf("%s %s differs from the one kip ships", state.PinDrift, installer.ShareManagerPinPolicyName))
		}
		if n := len(state.OffServer); n > 0 {
			pods := make([]string, n)
			for i, s := range state.OffServer {
				pods[i] = s.Pod + " on " + s.Node
			}
			fails = append(fails, fmt.Sprintf("%d encrypted %s outside the server nodes: %s", n, plural(n, "share manager runs", "share managers run"), strings.Join(pods, ", ")))
		}
	} else {
		warns = append(warns, "enabling volume encryption has not finished")
	}

	if len(fails)+len(warns) == 0 {
		return Result{ID: id, Label: label, Status: Pass, Message: "on, with the key Secret in place and encrypted share managers on the server nodes"}, true
	}
	status := Warn
	if len(fails) > 0 {
		status = Fail
	}
	return Result{ID: id, Label: label, Status: status, Message: strings.Join(append(fails, warns...), ". ") + ". Run 'kip status' for the steps to fix this"}, true
}
