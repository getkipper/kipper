package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/getkipper/kipper/controller/pkg/platform"
	"github.com/getkipper/kipper/kip/internal/installer"
	"github.com/getkipper/kipper/kip/internal/service"
)

var serviceStorageCmd = &cobra.Command{
	Use:   "storage",
	Short: "Move a service's data onto Longhorn or an encrypted volume",
}

var serviceStorageLonghornCmd = &cobra.Command{
	Use:   "longhorn <name>",
	Short: "Move a service's data volume from local storage onto Longhorn",
	Long: `Moves a service's data volume from local storage onto a single-copy Longhorn
volume, on a cluster that 'kip cluster storage longhorn' switched to Longhorn.

The service is stopped for the whole copy, and the prompt estimates the
downtime. kip keeps other pods off the volume, copies the data into a new
Longhorn volume, and once Longhorn has detached the volume, a separate pod
compares every file of the copy, read from a fresh mount, with the original.
The service then starts again on the new volume. The old local directory is
kept and listed by 'kip status' until 'kip cluster storage prune' deletes it.

Before stopping the service, kip checks that the server has room for the move's
pods and the service after the service's pods stop, and that the namespace's
ResourceQuota admits the move's pods. The node check reads requests at that
moment and reserves nothing. A copy that runs out of room grows the new volume
once and copies again.

A completed backup of the service's project is required when the cluster has
backups. On a cluster without backups, pass --no-backup to move anyway.

An interrupted move continues where it stopped when you run the command again,
after checking that the service is still stopped and other pods are still kept
off its volume. A finished copy is kept unless another pod mounted the new
volume or its protection was lifted in the meantime, in which case kip copies
the data again. A move that resumes after verifying its copy verifies it again
before it commits. While a move runs, its namespace cannot be deleted. Before
the move commits, --rollback undoes it and starts the service on its local
volume again. If the move record is missing, --rollback rebuilds it from the
remaining volumes.`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE:         runServiceStorageLonghorn,
}

var serviceStorageEncryptCmd = &cobra.Command{
	Use:   "encrypt <name>",
	Short: "Move a service's data from an unencrypted Longhorn volume onto an encrypted one",
	Long: `Moves a service's data from an unencrypted Longhorn volume onto a new encrypted
volume of the same size with the same number of copies, at most two. Volumes
created before 'kip cluster volume-encryption enable' stay unencrypted until you
run this.

Volume encryption must be on and its key exported, because the service's data
cannot be read without the key once the unencrypted copy is deleted. A change to
the service's copies must have finished.

The service is stopped for the whole copy, and the prompt estimates the
downtime. kip keeps other pods off both volumes, mounts the original read-only
and copies the data. Once Longhorn detaches the new volume, a separate pod
reads the copy from a fresh mount and compares every file with the original.
kip then checks the key, the encryption and the copies of the new volume again
and starts the service on it. The dump volume of a Postgres service with
consistent backups is recreated encrypted. It holds no dump until the next
backup, so take one with 'kip backup create' afterward.

The unencrypted volume is kept and listed by 'kip status'. Its data stays
readable on the servers' disks until 'kip cluster storage prune' deletes it.

A completed backup of the service's project is required when the cluster has
backups. On a cluster without backups, pass --no-backup to move anyway.

An interrupted move continues where it stopped when you run the command again.
It stops if the encryption key changed in the meantime. Until the move commits,
just before the service starts on the encrypted volume, --rollback undoes it and
starts the service on the unencrypted volume again. After that it is permanent.`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE:         runServiceStorageEncrypt,
}

func init() {
	for cmd, volume := range map[*cobra.Command]string{serviceStorageLonghornCmd: "local", serviceStorageEncryptCmd: "unencrypted"} {
		cmd.Flags().String("project", "default", "project namespace")
		cmd.Flags().String("environment", "", "target environment")
		cmd.Flags().Bool("no-backup", false, "move the service on a cluster without backups")
		cmd.Flags().Bool("rollback", false, "undo an unfinished move and start the service on its "+volume+" volume")
		cmd.Flags().BoolP("yes", "y", false, "skip the confirmation prompt")
		cmd.Flags().String("ssh-key", "", "path to SSH private key")
		serviceStorageCmd.AddCommand(cmd)
	}
	serviceCmd.AddCommand(serviceStorageCmd)
}

func runServiceStorageLonghorn(cmd *cobra.Command, args []string) error {
	return runServiceMove(cmd, args[0], false)
}

func runServiceStorageEncrypt(cmd *cobra.Command, args []string) error {
	return runServiceMove(cmd, args[0], true)
}

// runServiceMove runs, resumes or rolls back a storage move of the service:
// onto an encrypted volume with encrypt set, from local storage otherwise.
func runServiceMove(cmd *cobra.Command, name string, encrypt bool) error {
	cluster, k8sClient, err := loadCurrentCluster()
	if err != nil {
		return err
	}
	if cluster.Host == "" {
		return fmt.Errorf("no host recorded for cluster %s. Moving a service's storage needs SSH access to the server", cluster.Name)
	}
	ctx := context.Background()
	namespace := resolveServiceNamespace(cmd)
	if !cmd.Flags().Changed("project") && !cmd.Flags().Changed("environment") {
		if namespace, err = findServiceNamespace(ctx, k8sClient.Dynamic(), name); err != nil {
			return err
		}
	}
	sshKey, _ := cmd.Flags().GetString("ssh-key")
	noBackup, _ := cmd.Flags().GetBool("no-backup")
	rollback, _ := cmd.Flags().GetBool("rollback")
	yes, _ := cmd.Flags().GetBool("yes")

	lc, err := leaseCluster(cluster, sshKey, platform.StorageMoveCommand(platform.StorageMoveMark("", encrypt), name))
	if err != nil {
		return err
	}
	defer lc.close()
	master := lc.server
	serverID, err := installer.ReadMachineID(master)
	if err != nil {
		return fmt.Errorf("checking the server's identity: %w", err)
	}
	records, err := installer.ReadNodeRecords(master)
	if err != nil {
		return err
	}
	if err := serverIsTheCluster(serverID, cluster.MachineID, records); err != nil {
		return fmt.Errorf("%s: %w. Check the cluster's host. Nothing was changed", cluster.Host, err)
	}
	operator := ""
	if u, err := user.Current(); err == nil {
		operator = u.Username
	}
	mgr := &service.Manager{Client: k8sClient.Clientset(), Dynamic: k8sClient.Dynamic()}
	room := func(copies int32, data, dump int64) error {
		return refuseMoveWithoutRoom(func(volumes []service.NewVolume) (string, error) {
			return mgr.CheckStorageRoom(ctx, volumes, "the service's storage")
		}, namespace, name, copies, data, dump)
	}
	interactive := term.IsTerminal(int(os.Stdin.Fd()))
	move := &installer.StorageMove{
		Cluster:   installer.KubectlMoveCluster{Server: master},
		Namespace: namespace,
		Service:   name,
		Operator:  operator,
		NoBackup:  noBackup,
		Out:       os.Stdout,
		Now:       time.Now,
		Sleep:     time.Sleep,
		Consent:   moveConsent(os.Stdout, confirmInteractive, interactive, yes),
		CheckRoom: func(data, dump int64) error { return room(1, data, dump) },
	}
	if encrypt {
		move.Encryption = installer.KubectlMoveCluster{Server: master}
		move.Consent = encryptConsent(os.Stdout, confirmInteractive, interactive, yes)
		move.CheckCopiesRoom = room
	}
	if rollback {
		return move.Rollback()
	}
	err = move.Run()
	if errors.Is(err, installer.ErrMoveCanceled) {
		say(os.Stdout, "  Nothing was changed.\n")
		return nil
	}
	return err
}

// refuseMoveWithoutRoom checks capacity for the new data volume at the requested
// copy count and for a single-copy dump volume. An inconclusive check also
// blocks the move because the move deletes the old claim.
func refuseMoveWithoutRoom(check func([]service.NewVolume) (string, error), namespace, name string, copies int32, data, dump int64) error {
	volumes := []service.NewVolume{{Name: name + " data", Bytes: data, Namespace: namespace, Copies: copies}}
	if dump > 0 {
		volumes = append(volumes, service.NewVolume{Name: name + " dump", Bytes: dump, Namespace: namespace, Copies: 1})
	}
	warning, err := check(volumes)
	if err != nil {
		return err
	}
	if warning != "" {
		return fmt.Errorf("%s. The move needs a confirmed answer, so it stops here", warning)
	}
	return nil
}

// moveConsent asks before a move stops the service. --yes skips the
// question. Without a terminal, --yes is required.
func moveConsent(out io.Writer, confirm func(string) (bool, error), interactive, yes bool) func(installer.MovePlan) (bool, error) {
	return func(p installer.MovePlan) (bool, error) {
		say(out, "  Moving %s (%s) onto Longhorn:\n", p.Service, p.Namespace)
		say(out, "    %s of data in %d files and directories is copied into a new %s volume, then read back from a fresh mount and compared file by file.\n", service.FormatSize(p.UsedBytes), p.Entries, p.TargetSize)
		if p.DumpClaim != "" {
			say(out, "    Its dump volume %s is recreated on Longhorn after the move.\n", p.DumpClaim)
		}
		sayMoveBackup(out, p)
		say(out, "    The service stays stopped until the copy is verified. Its local directory is kept.\n")
		return confirmMove(out, confirm, interactive, yes, p)
	}
}

// encryptConsent asks before an encrypting move stops the service, as
// moveConsent does.
func encryptConsent(out io.Writer, confirm func(string) (bool, error), interactive, yes bool) func(installer.MovePlan) (bool, error) {
	return func(p installer.MovePlan) (bool, error) {
		copies := ""
		if p.Copies > 1 {
			copies = fmt.Sprintf(" with %d copies", p.Copies)
		}
		say(out, "  Moving %s (%s) onto an encrypted volume:\n", p.Service, p.Namespace)
		say(out, "    About %s of data is copied into a new %s volume%s, then read back from a fresh mount and compared file by file.\n", service.FormatSize(p.UsedBytes), p.TargetSize, copies)
		if p.DumpClaim != "" {
			say(out, "    Its dump volume %s is recreated encrypted after the move. It stays empty until the next backup.\n", p.DumpClaim)
		}
		sayMoveBackup(out, p)
		say(out, "    The service stays stopped until the copy is verified. Its unencrypted volume is kept until 'kip cluster storage prune' deletes it.\n")
		return confirmMove(out, confirm, interactive, yes, p)
	}
}

func sayMoveBackup(out io.Writer, p installer.MovePlan) {
	if p.NoBackup {
		say(out, "    ⚠  The cluster has no backups.\n")
		return
	}
	say(out, "    The latest backup of %s finished %s ago.\n", p.Namespace, p.BackupAge.Round(time.Minute))
}

func confirmMove(out io.Writer, confirm func(string) (bool, error), interactive, yes bool, p installer.MovePlan) (bool, error) {
	say(out, "    %s will be stopped for about %d minutes. The estimate is conservative, and a slow disk takes longer.\n", p.Service, int(p.Downtime.Minutes()))
	if yes {
		return true, nil
	}
	if !interactive {
		return false, fmt.Errorf("the move stops %s. Pass --yes to move it without a prompt", p.Service)
	}
	return confirm(fmt.Sprintf("  Stop %s and move it? [y/N] ", p.Service))
}
