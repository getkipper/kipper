package installer

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/getkipper/kipper/controller/pkg/platform"
)

const (
	turnOnVolumeEncryptionCmd       = `kubectl patch platformconfig platform --type merge --request-timeout=30s -p '{"spec":{"volumeEncryption":"on"}}' 2>&1`
	volumeEncryptionSettingProbeCmd = `kubectl patch platformconfig platform --type merge --dry-run=server --request-timeout=30s -p '{"spec":{"volumeEncryption":"on"}}' -o jsonpath='{"` + settingPrefix + `"}{.spec.volumeEncryption}' 2>&1`
)

var errNoPlatformConfig = errors.New("this cluster has no PlatformConfig to record that volume encryption is on. Run 'kip install' to create it, then run this command again")

// kubectlWriteFailure preserves kubectl's API status message, such as an
// admission refusal, for writes and dry runs. It trims the output and falls
// back to err's text when the output is blank, so err must then be non-nil.
// Reads use failedRead to keep object data out of errors.
func kubectlWriteFailure(out string, err error) string {
	if detail := strings.TrimSpace(out); detail != "" {
		return detail
	}
	return err.Error()
}

// missingPlatformConfig checks a PlatformConfig command's output for a NotFound
// error or an unavailable resource type.
func missingPlatformConfig(out string) bool {
	return strings.Contains(out, "NotFound") || strings.Contains(out, "doesn't have a resource type")
}

var encryptedClaimsPollInterval = 5 * time.Second

// waitForEncryptedClaims waits until no claim on kip's Longhorn classes is
// Pending, then returns every plaintext Longhorn volume sorted by its display
// name. Names use namespace/claim for existing claims and the volume name with
// a description for missing or deleted claims. The list includes volumes
// provisioned from plaintext classes during enable because the start time is
// recorded on the client, not the server. These volumes need migration and are
// returned without an error. A timeout returns an error naming the Pending
// claims. This function only reads cluster state, so a rerun can resume polling.
func waitForEncryptedClaims(client CommandRunner, timeout time.Duration) ([]string, error) {
	deadline := time.Now().Add(timeout)
	for {
		pending, err := pendingClaimsOn(client, singleCopyClass, platform.LonghornReplicatedClass)
		if err != nil {
			return nil, err
		}
		if len(pending) == 0 {
			break
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%s %s still Pending after %s, so kip cannot yet check that %s encrypted. Encryption stays in progress, and new volumes on kip's Longhorn classes are already encrypted. Find out why %s not bound, then run this command again", strings.Join(pending, ", "), plural(len(pending), "is", "are"), timeout, plural(len(pending), "its volume is", "their volumes are"), plural(len(pending), "it is", "they are"))
		}
		time.Sleep(encryptedClaimsPollInterval)
	}
	return plaintextVolumes(client)
}

// plaintextVolumes returns the Longhorn volumes whose spec.encrypted is not
// true, named and sorted as kip status lists them.
func plaintextVolumes(client CommandRunner) ([]string, error) {
	volumes, err := longhornVolumesByEncryption(client, false)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(volumes))
	for i, v := range volumes {
		names[i] = v.String()
	}
	return names, nil
}

// turnOnVolumeEncryption sets PlatformConfig.spec.volumeEncryption to on and
// verifies it before setting the record ConfigMap's state and rec.State to on.
// A record already marked on skips the ConfigMap write. Both writes are
// idempotent, so rerunning completes an interrupted update. Failures return an
// error and leave rec unchanged.
func turnOnVolumeEncryption(client CommandRunner, rec *VolumeEncryptionRecord) error {
	if out, err := client.Run(turnOnVolumeEncryptionCmd); err != nil {
		if missingPlatformConfig(out) {
			return errNoPlatformConfig
		}
		return fmt.Errorf("setting spec.volumeEncryption to on failed: %s. Encryption stays in progress. Resolve this error, then run this command again", kubectlWriteFailure(out, err))
	}
	setting, err := volumeEncryptionSetting(client)
	if err != nil {
		return err
	}
	if setting == "" {
		return errors.New("the PlatformConfig definition on this cluster has no spec.volumeEncryption field yet, so the API server dropped the setting. Encryption stays in progress. Run 'kip upgrade' to update the definition, then run this command again")
	}
	if setting != "on" {
		return fmt.Errorf("spec.volumeEncryption reads %q after kip set it to on. Encryption stays in progress. Check what is changing the PlatformConfig, then run this command again", setting)
	}
	if rec.State == "on" {
		return nil
	}
	if err := patchVolumeEncryptionRecord(client, map[string]string{"state": "on"}); err != nil {
		return fmt.Errorf("spec.volumeEncryption is on, but recording that encryption finished failed: %w. Run this command again", err)
	}
	rec.State = "on"
	return nil
}
