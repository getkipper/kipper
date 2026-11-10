package cmd

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/getkipper/kipper/kip/internal/installer"
)

var clusterVolumeEncryptionCmd = &cobra.Command{
	Use:   "volume-encryption",
	Short: "Manage encryption of Longhorn volumes",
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
only a file whose key matches the key it recorded for this cluster. On Linux
and macOS it also rejects a file that grants any permissions to other users.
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

While 'kip cluster volume-encryption enable' is replacing the key and the
Secret is missing, kip refuses when an encrypted volume exists or the volumes
cannot be read, because such a volume may need the replacement key.`,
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
	clusterVolumeEncryptionCmd.AddCommand(clusterVolumeEncryptionKeyCmd)
	clusterCmd.AddCommand(clusterVolumeEncryptionCmd)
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
	changed, replaced, err := installer.ImportVolumeKey(lc.server, path, displaced)
	if err != nil {
		return err
	}
	switch {
	case replaced != "":
		fmt.Printf("\n  ✔  Volume encryption key restored from %s. It replaced %s, saved in %s\n\n", path, replaced, displaced)
		return nil
	case changed:
		fmt.Printf("\n  ✔  Volume encryption key restored from %s\n\n", path)
	default:
		fmt.Printf("\n  ✔  The cluster already holds the key saved in %s. Nothing was changed\n\n", path)
	}
	if displaced != "" {
		fmt.Printf("  ·  The Secret held no other value, so kip did not need or check %s\n\n", displaced)
	}
	return nil
}
