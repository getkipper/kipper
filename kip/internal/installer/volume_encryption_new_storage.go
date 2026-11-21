package installer

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/getkipper/kipper/controller/pkg/platform"
)

// enableVolumeEncryption is replaced in tests.
var enableVolumeEncryption = EnableVolumeEncryption

// csiPluginWait bounds the wait for the longhorn-csi-plugin DaemonSet, which
// the driver deployer creates after its own rollout.
var csiPluginWait = joinTimeouts{ready: 5 * time.Minute, interval: 5 * time.Second}

// encryptNewStorage turns on volume encryption before kip first renders its
// Longhorn classes on new storage, so encrypted classes have a key record.
// It resumes an unfinished enable and returns immediately once the record is on.
// Existing kip classes without a record require an explicit
// 'kip cluster volume-encryption enable'. With no record, a plaintext request
// or disabled k3s Secrets encryption skips setup and reports why. Requesting
// plaintext after a key is recorded returns an error. The caller must hold
// the node lease. Progress is written to out.
func encryptNewStorage(client CommandRunner, plaintext bool, out io.Writer) error {
	rec, err := ReadVolumeEncryptionRecord(client)
	if err != nil {
		return err
	}
	switch {
	case rec != nil && plaintext:
		return errors.New("--volume-encryption=false: this cluster has already recorded a volume encryption key, and encryption cannot be turned off once it is recorded. Run the command again without the flag")
	case rec != nil && rec.State == "on":
		return nil
	case rec == nil:
		if plaintext {
			_, _ = fmt.Fprintf(out, "  ℹ  Volume encryption stays off because you passed --volume-encryption=false. Turn it on later with 'kip cluster volume-encryption enable'\n")
			return nil
		}
		exist, encrypting, err := kipLonghornClassesExist(client)
		if err != nil {
			return err
		}
		if exist {
			if !encrypting {
				_, _ = fmt.Fprintf(out, "  ℹ  Volume encryption stays as it is on the existing Longhorn storage. Turn it on with 'kip cluster volume-encryption enable'\n")
			}
			return nil
		}
		encrypted, err := SecretsEncrypted(client)
		if err != nil {
			return err
		}
		if !encrypted {
			_, _ = fmt.Fprintf(out, "  ℹ  Volume encryption stays off because k3s stores this cluster's Secrets unencrypted. Run 'kip cluster encrypt-secrets', then 'kip cluster volume-encryption enable'. Volumes created before then stay unencrypted\n")
			return nil
		}
	}

	if err := stampThisNode(client); err != nil {
		return err
	}
	if err := waitForCSIPlugin(client); err != nil {
		return err
	}
	res, err := enableVolumeEncryption(client, EnableOptions{})
	if err != nil {
		return fmt.Errorf("turning on volume encryption for the new Longhorn storage: %w", err)
	}
	_, _ = fmt.Fprintf(out, "  ✔  Volume encryption is on for new Longhorn volumes. Key fingerprint %s\n", res.Fingerprint)
	_, _ = fmt.Fprintf(out, "       Save the volume encryption key outside the cluster: kip cluster volume-encryption key export --to <file>\n")
	return nil
}

// kipLonghornClassesExist reports whether kip's Longhorn StorageClasses exist
// and whether any has its encrypted parameter set to the literal value true.
func kipLonghornClassesExist(client CommandRunner) (exist, encrypting bool, err error) {
	out, err := client.Run(kipperClassEncryptionQuery)
	if err != nil {
		return false, false, failedRead("reading the StorageClasses", out, err)
	}
	for _, f := range encryptionRows(out) {
		if f[0] == singleCopyClass || f[0] == platform.LonghornReplicatedClass {
			exist = true
			encrypting = encrypting || f[1] == "true"
		}
	}
	return exist, encrypting, nil
}

// stampThisNode marks the client's host node as having current storage
// preparation, which the encryption readiness check requires.
func stampThisNode(client CommandRunner) error {
	machineID, err := ReadMachineID(client)
	if err != nil {
		return err
	}
	node, err := NodeNameForMachine(client, machineID)
	if err != nil {
		return err
	}
	return StampStorageRestarts(client, node, machineID)
}

// waitForCSIPlugin waits until the longhorn-csi-plugin DaemonSet exists and has
// finished rolling out. On timeout it returns the last blocker.
func waitForCSIPlugin(client CommandRunner) error {
	var blocker string
	err := pollUntil(csiPluginWait.ready, csiPluginWait.interval, func() (bool, error) {
		var err error
		blocker, err = csiPluginBlocker(client)
		return err == nil && blocker == "", err
	})
	if err == nil {
		return nil
	}
	if blocker != "" {
		return errors.New(blocker)
	}
	return err
}
