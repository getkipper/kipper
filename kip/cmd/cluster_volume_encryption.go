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
kip records that the key was exported.

You need the file to recover volume data from replica files or disk images
after the server is lost, and to restore the key if it is deleted from the
cluster. Restoring a backup onto another cluster does not need it. Keep the
file off the cluster, separate from copies of the server's disk, and protect
it with the same care as the cluster's admin credentials.

kip refuses when the cluster has no volume encryption key, when the key's
Secret is missing, malformed or does not match the key kip recorded, and
while 'kip cluster volume-encryption enable' has written a new key without
recording it yet. It never overwrites an existing file.`,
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
holds another key or carries a copy of the key in a last-applied annotation,
which it removes. It leaves the Secret unchanged when its key, settings,
backup exclusion label and annotations already meet these requirements.

While 'kip cluster volume-encryption enable' is replacing the key and has
not recorded the new one yet, kip refuses to overwrite a Secret that holds
anything else, even a malformed one.`,
	Args: cobra.NoArgs,
	RunE: runClusterVolumeEncryptionKeyImport,
}

func init() {
	clusterVolumeEncryptionKeyExportCmd.Flags().String("to", "", "new file to save the key to (required)")
	clusterVolumeEncryptionKeyExportCmd.Flags().Bool("yes", false, "export without asking for confirmation")
	clusterVolumeEncryptionKeyExportCmd.Flags().String("ssh-key", "", "path to SSH private key")
	_ = clusterVolumeEncryptionKeyExportCmd.MarkFlagRequired("to")
	clusterVolumeEncryptionKeyImportCmd.Flags().String("from", "", "file saved by key export (required)")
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
	confirm := func() error {
		return confirmKeyExport(os.Stdin, os.Stdout, term.IsTerminal(int(os.Stdin.Fd())), yes, "volume encryption key",
			"Anyone with this key and a copy of a volume's replica files or disk can read its data.")
	}
	if err := installer.ExportVolumeKey(lc.server, path, confirm); err != nil {
		return err
	}
	fmt.Printf("\n  ✔  Volume encryption key saved to %s\n\n", path)
	return nil
}

func runClusterVolumeEncryptionKeyImport(cmd *cobra.Command, _ []string) error {
	path, _ := cmd.Flags().GetString("from")
	lc, err := leaseClusterServer(cmd, "kip cluster volume-encryption key import")
	if err != nil {
		return err
	}
	defer lc.close()
	changed, err := installer.ImportVolumeKey(lc.server, path)
	if err != nil {
		return err
	}
	if changed {
		fmt.Printf("\n  ✔  Volume encryption key restored from %s\n\n", path)
	} else {
		fmt.Printf("\n  ✔  The cluster already holds the key saved in %s. Nothing was changed\n\n", path)
	}
	return nil
}
