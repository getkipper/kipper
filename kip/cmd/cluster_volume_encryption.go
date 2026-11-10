package cmd

import (
	"fmt"
	"io"
	"os"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/getkipper/kipper/kip/internal/installer"
)

var clusterVolumeEncryptionCmd = &cobra.Command{
	Use:   "volume-encryption",
	Short: "Manage encryption of Longhorn volumes",
}

var clusterVolumeEncryptionEnableCmd = &cobra.Command{
	Use:   "enable",
	Short: "Encrypt new Longhorn volumes on this cluster",
	Long: `Turns on encryption for new volumes on kip's two Longhorn StorageClasses.
kip first checks that the cluster is ready, without changing anything: k3s
secrets encryption is on, Longhorn runs v1.12.2 or later and has finished
rolling out, every node is prepared for encrypted volumes, no claim on kip's
Longhorn classes is Pending, the PlatformConfig definition has
spec.volumeEncryption, every Velero schedule excludes Longhorn share-manager
pods, and no backup is unfinished.

kip then applies its admission policies, replacing a share-manager pin
policy that differs from the one kip ships, and proves with two server-side
dry runs that the pin keeps encrypted share-manager pods on the server. It
creates the key in Secret longhorn-system/longhorn-crypto or records the key
that Secret already holds, replaces both StorageClasses with encrypted ones,
waits up to --claim-timeout for Pending claims on them to bind, and sets
spec.volumeEncryption to on. Once kip has recorded the key, encryption cannot
be turned off again. Existing volumes stay as they are, and kip lists the
ones that are not encrypted.

Once the classes are in place, kip restarts each encrypted share manager
that runs outside the servers and whose class selects server nodes so that
Longhorn starts it on a server. kip reports where it moved. The apps that
mount its volume pause while it moves.

If enable stops partway, run it again to continue where it stopped. On a
cluster where encryption is already on, it repeats the readiness, policy,
key, schedule, StorageClass, and setting checks. Running backups are allowed,
and it skips the wait for claims.

When encrypted volumes exist, recording a key that kip did not create
requires confirmation in a terminal because kip cannot tell whether those
volumes use it. This confirmation is required even with --yes. When the
Secret holds a value that is not a key kip writes and no encrypted volume
exists, save the value with 'key export' and pass the file with --displaced.
This also applies while kip is replacing the key.

Afterward, save the key with 'kip cluster volume-encryption key export'.
Without it, volume data cannot be read from replica files or disks after the
server is lost.`,
	Args: cobra.NoArgs,
	RunE: runClusterVolumeEncryptionEnable,
}

var clusterVolumeEncryptionKeyCmd = &cobra.Command{
	Use:   "key",
	Short: "Save or restore the key that encrypts this cluster's Longhorn volumes",
}

var clusterVolumeEncryptionKeyExportCmd = &cobra.Command{
	Use:   "export --to <file>",
	Short: "Save the volume encryption key to a new local file",
	Long: `Saves the key that encrypts this cluster's Longhorn volumes to a new file
with mode 0600, or with its folder's permissions on Windows. The file holds
the key alone, with no line break, so cryptsetup can read it with --key-file.
kip records the export when the saved value matches its recorded key.

You need the file to recover volume data from replica files or disk images
after the server is lost, and to restore the key if it is deleted from the
cluster. Restoring a backup onto another cluster does not need it. Keep the
file off the cluster, separate from copies of the server's disk, and protect
it with the same care as the cluster's admin credentials.

kip saves exactly what the key's Secret holds. When that is not the key kip
recorded, for example a key changed by hand, kip says so before saving it and
leaves the recorded key's export status unchanged. 'key import --displaced'
and 'enable --displaced' require this saved copy before replacing the value
because a volume may have been created with it. kip saves the value the same
way when it has no record of a key. It refuses when the Secret is missing or
empty, and it never overwrites an existing file.`,
	Args: cobra.NoArgs,
	RunE: runClusterVolumeEncryptionKeyExport,
}

var clusterVolumeEncryptionKeyImportCmd = &cobra.Command{
	Use:   "import --from <file>",
	Short: "Restore the volume encryption key from an exported file",
	Long: `Restores the Secret that holds this cluster's volume encryption key from
a file saved with 'kip cluster volume-encryption key export'. kip accepts
only a file whose key matches the key it recorded for this cluster, apart
from the two recovery cases described below. On Linux and macOS, it also
rejects a file that grants any permissions to other users.
On Windows, you are responsible for the file's permissions. kip writes the
Secret when it is missing, malformed, lacks its backup exclusion label,
holds another value or carries a copy of the key in a last-applied
annotation, which kip removes when writing the Secret. It leaves the Secret
unchanged when its key, settings, backup exclusion label and annotations
already meet these requirements.

When the Secret holds a value other than the recorded key, a volume may have
been created with it, so kip replaces it only with --displaced naming a file
that holds exactly that value. Save it first with 'key export'. As with
--from, the file must be regular and, on Linux and macOS, grant no permissions
to other users. kip verifies its contents before writing the Secret. You are
responsible for keeping the file safe afterward. kip replaces only the
version of the Secret it read, so a concurrent change stops the import.

When the cluster has no record of a key and encrypted volumes exist, kip
imports the key without a recorded fingerprint to compare it with, prints its
fingerprint, and leaves recording it to 'kip cluster volume-encryption enable'.
A record that is not in the form kip writes stops the import.

While 'kip cluster volume-encryption enable' is replacing the key and the
Secret is missing or holds no key, kip has no record of the replacement key.
When an encrypted volume exists, kip writes the file's key only after
confirmation in a terminal, because a volume created during the replacement
may need a different key. kip refuses when the volumes cannot be read. Run
enable afterward to finish the replacement.`,
	Args: cobra.NoArgs,
	RunE: runClusterVolumeEncryptionKeyImport,
}

func init() {
	clusterVolumeEncryptionKeyExportCmd.Flags().String("to", "", "new file to save the key to (required)")
	clusterVolumeEncryptionKeyExportCmd.Flags().Bool("yes", false, "export without asking for confirmation")
	clusterVolumeEncryptionKeyExportCmd.Flags().String("ssh-key", "", "path to SSH private key")
	_ = clusterVolumeEncryptionKeyExportCmd.MarkFlagRequired("to")
	clusterVolumeEncryptionKeyImportCmd.Flags().String("from", "", "file saved by key export (required)")
	clusterVolumeEncryptionKeyImportCmd.Flags().String("displaced", "", "file saved by key export containing the Secret's current value")
	clusterVolumeEncryptionKeyImportCmd.Flags().String("ssh-key", "", "path to SSH private key")
	_ = clusterVolumeEncryptionKeyImportCmd.MarkFlagRequired("from")
	clusterVolumeEncryptionKeyCmd.AddCommand(clusterVolumeEncryptionKeyExportCmd, clusterVolumeEncryptionKeyImportCmd)
	clusterVolumeEncryptionEnableCmd.Flags().String("displaced", "", "file saved by key export containing the Secret's current value")
	clusterVolumeEncryptionEnableCmd.Flags().Bool("yes", false, "turn encryption on without asking")
	clusterVolumeEncryptionEnableCmd.Flags().Duration("claim-timeout", 5*time.Minute, "how long to wait for Pending claims on kip's Longhorn classes to bind")
	clusterVolumeEncryptionEnableCmd.Flags().String("ssh-key", "", "path to SSH private key")
	clusterVolumeEncryptionCmd.AddCommand(clusterVolumeEncryptionEnableCmd, clusterVolumeEncryptionKeyCmd)
	clusterCmd.AddCommand(clusterVolumeEncryptionCmd)
}

func runClusterVolumeEncryptionEnable(cmd *cobra.Command, _ []string) error {
	displaced, _ := cmd.Flags().GetString("displaced")
	yes, _ := cmd.Flags().GetBool("yes")
	timeout, _ := cmd.Flags().GetDuration("claim-timeout")
	interactive := term.IsTerminal(int(os.Stdin.Fd()))
	if err := confirmEnable(os.Stdin, os.Stdout, interactive, yes); err != nil {
		return err
	}
	lc, err := leaseClusterServer(cmd, "kip cluster volume-encryption enable")
	if err != nil {
		return err
	}
	defer lc.close()
	if err := installer.RefuseLocalStorageEncryption(lc.server); err != nil {
		return err
	}
	res, err := installer.EnableVolumeEncryption(lc.server, installer.EnableOptions{
		Displaced:         displaced,
		Confirm:           adoptionPrompt(os.Stdin, os.Stdout, interactive),
		ClaimTimeout:      timeout,
		MoveShareManagers: true,
	})
	if err != nil {
		return err
	}
	reportEnable(os.Stdout, res)
	return nil
}

func confirmEnable(in io.Reader, out io.Writer, interactive, yes bool) error {
	summary := []string{
		"kip turns on encryption for new Longhorn volumes:",
		"  - creates a key in Secret " + installer.VolumeKeyNamespace + "/" + installer.VolumeKeySecret + ", or records the key it already holds",
		"  - applies kip's admission policies, which keep encrypted share-manager pods on the server",
		"  - replaces kip's two Longhorn StorageClasses with encrypted ones. New claims wait while a class is replaced",
		"  - sets spec.volumeEncryption to on",
		"  - moves encrypted share managers that run outside the servers to a server. Apps on those shared volumes pause while each share manager moves",
		"Once kip has recorded the key, encryption cannot be turned off again. If this command stops partway, run it again to finish.",
		"Existing volumes stay as they are.",
	}
	return confirmSummary(in, out, interactive, yes, summary, "Turn on volume encryption?", "turning on volume encryption")
}

// replacementImportPrompt returns a callback that always asks before importing
// an unverifiable replacement key, or nil when no terminal is available.
func replacementImportPrompt(in io.Reader, out io.Writer, interactive bool) func(note string) error {
	if !interactive {
		return nil
	}
	return func(note string) error {
		return confirmSummary(in, out, true, false, []string{note}, "Write this key to the Secret?", "writing the key")
	}
}

// adoptionPrompt returns a confirmation callback for recording an unrecognized
// key while encrypted volumes exist, or nil without a terminal. The callback
// always asks for confirmation, including when the command received --yes.
func adoptionPrompt(in io.Reader, out io.Writer, interactive bool) func(note string) error {
	if !interactive {
		return nil
	}
	return func(note string) error {
		return confirmSummary(in, out, true, false, []string{note}, "Record this key?", "recording the key")
	}
}

func reportEnable(out io.Writer, res installer.EnableResult) {
	settled := res.Exported && !res.KeyReplaced && len(res.OffServer) == 0
	for _, m := range res.Moved {
		settled = settled && m.To != ""
	}
	switch {
	case res.WasOn && settled:
		say(out, "\n  ✔  Volume encryption was already on for new Longhorn volumes, and every step checks out. Key fingerprint %s\n", res.Fingerprint)
	case res.WasOn:
		say(out, "\n  ⚠  Volume encryption was already on for new Longhorn volumes. Key fingerprint %s\n", res.Fingerprint)
	case settled:
		say(out, "\n  ✔  Volume encryption is on for new Longhorn volumes. Key fingerprint %s\n", res.Fingerprint)
	default:
		say(out, "\n  ⚠  Volume encryption is on for new Longhorn volumes. Key fingerprint %s\n", res.Fingerprint)
	}
	if res.KeyReplaced {
		say(out, "  ·  kip recorded a new key because the key Secret held no usable key and no encrypted volume needed the old one. Copies of the old key no longer match\n")
	}
	for _, m := range res.Moved {
		if m.To != "" {
			say(out, "  ✔  Moved encrypted share manager %s of volume %s from %s to server %s\n", m.Pod, m.Volume, m.From, m.To)
		} else {
			say(out, "  ⚠  kip requested a restart of encrypted share manager %s of volume %s on %s. It could not confirm a running replacement on a server. Run 'kip status' to see where it runs\n", m.Pod, m.Volume, m.From)
		}
	}
	for _, s := range res.OffServer {
		say(out, "  ✗  %s\n", s)
	}
	if !res.Exported {
		say(out, "  ⚠  %s\n", installer.UnexportedKeyWarning)
	}
	if len(res.Plaintext) > 0 {
		say(out, "  ·  %d Longhorn %s not encrypted. Encryption covers new volumes only, and 'kip status' keeps listing these:\n", len(res.Plaintext), plural(len(res.Plaintext), "volume is", "volumes are"))
		for _, name := range res.Plaintext {
			say(out, "       %s\n", name)
		}
	}
	say(out, "\n")
}

func runClusterVolumeEncryptionKeyExport(cmd *cobra.Command, _ []string) error {
	path, _ := cmd.Flags().GetString("to")
	yes, _ := cmd.Flags().GetBool("yes")
	lc, err := leaseClusterServer(cmd, "kip cluster volume-encryption key export")
	if err != nil {
		return err
	}
	defer lc.close()
	var saved string
	confirm := func(note string) error {
		saved = note
		risk := "Anyone with this key and a copy of a volume's replica files or disk can read its data."
		if note != "" {
			risk = note + "\n  " + risk
		}
		return confirmKeyExport(os.Stdin, os.Stdout, term.IsTerminal(int(os.Stdin.Fd())), yes, "volume encryption key", risk)
	}
	recorded, err := installer.ExportVolumeKey(lc.server, path, confirm)
	if err != nil {
		return err
	}
	if recorded {
		fmt.Printf("\n  ✔  Volume encryption key saved to %s\n\n", path)
	} else {
		fmt.Printf("\n  ✔  Saved to %s. %s Pass this file with --displaced to replace that value\n\n", path, saved)
	}
	return nil
}

func runClusterVolumeEncryptionKeyImport(cmd *cobra.Command, _ []string) error {
	path, _ := cmd.Flags().GetString("from")
	displaced, _ := cmd.Flags().GetString("displaced")
	lc, err := leaseClusterServer(cmd, "kip cluster volume-encryption key import")
	if err != nil {
		return err
	}
	defer lc.close()
	interactive := term.IsTerminal(int(os.Stdin.Fd()))
	res, err := installer.ImportVolumeKey(lc.server, path, displaced, replacementImportPrompt(os.Stdin, os.Stdout, interactive))
	if err != nil {
		return err
	}
	reportImport(os.Stdout, path, displaced, res)
	return nil
}

func reportImport(out io.Writer, path, displaced string, res installer.ImportResult) {
	switch {
	case res.Unchecked != "" && res.Changed:
		say(out, "\n  ⚠  Wrote the key from %s (fingerprint %s) to the Secret. kip had no recorded fingerprint to check it against. Run 'kip cluster volume-encryption enable' to record it\n", path, res.Unchecked)
	case res.Unchecked != "":
		say(out, "\n  ⚠  The Secret already holds the key saved in %s (fingerprint %s), which kip has not recorded. Run 'kip cluster volume-encryption enable' to record it\n", path, res.Unchecked)
	case res.Changed:
		say(out, "\n  ✔  Volume encryption key restored from %s\n", path)
	default:
		say(out, "\n  ✔  The cluster already holds the key saved in %s. Nothing was changed\n", path)
	}
	switch {
	case res.Replaced != "":
		say(out, "  ·  It replaced %s, saved in %s\n", res.Replaced, displaced)
	case displaced != "":
		say(out, "  ·  The Secret held no other value, so kip did not need or check %s\n", displaced)
	}
	say(out, "\n")
}
