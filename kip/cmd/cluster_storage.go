package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/getkipper/kipper/controller/pkg/platform"
	"github.com/getkipper/kipper/kip/internal/installer"
	"github.com/getkipper/kipper/kip/internal/k8s"
	"github.com/getkipper/kipper/kip/internal/service"
)

var clusterStorageCmd = &cobra.Command{
	Use:   "storage",
	Short: "Show the cluster's storage and set how many copies it offers",
	Long: `Shows the storage mode, the most copies of a volume the cluster offers,
how many nodes can hold copies and, on Longhorn, the estimated capacity of
the server's roomiest disk for new single-copy volumes. --max-copies sets
the offer. At 2, deployers may create services and volumes with two copies.
Existing volumes keep their copies when the offer changes. Two copies need
Longhorn storage.

Longhorn counts each volume at its full size, regardless of how much data it holds.
--over-provisioning sets how much it may schedule, as a percentage of each
disk's space after its reserve. At 200, the volumes on a disk may add up
to twice that space. Writes fail once the volumes together fill the physical
disk, so raise the percentage only while the volumes hold much less data
than their configured sizes.
kip upgrade keeps the value.

Examples:
  kip cluster storage
  kip cluster storage --max-copies 2
  kip cluster storage --over-provisioning 200`,
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	RunE:         runClusterStorage,
}

var clusterStorageLonghornCmd = &cobra.Command{
	Use:   "longhorn",
	Short: "Switch a local-storage cluster to Longhorn in place",
	Long: `Installs Longhorn on a cluster that uses local storage and records Longhorn as
its storage mode. Existing components stay installed and services keep running.
k3s restarts if needed to load settings that start unused image cleanup at 70%
disk use, before Longhorn stops placing replicas at 75%. Running pods keep
running, and the Kubernetes API pauses briefly during the restart.

New services and volumes then get one Longhorn copy. The data of existing
services stays where it is until you move each one with
'kip service storage longhorn <name>'. The platform's own volumes (registry,
backup store, logs) stay on local storage.

The server needs at least 6000 MiB of RAM. Each node needs 12% of its allocatable
CPU available for Longhorn's storage engine after accounting for requests from
its pods and pending pods that could run there. If CPU is short,
the command suggests service CPU reductions that would make room when possible.
You apply those changes yourself. Run 'kip upgrade' first if the cluster runs
an older platform. Running the command again after an
interruption finishes the install.

New Longhorn volumes are encrypted with a key kip creates, as on a cluster
installed with Longhorn. Pass --volume-encryption=false to keep them
plaintext. If k3s stores the cluster's Secrets unencrypted, volume encryption
stays off. Volumes created while encryption is off stay plaintext after you run
'kip cluster volume-encryption enable'. Once a key is recorded, encryption
cannot be turned off.`,
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	RunE:         runClusterStorageLonghorn,
}

var clusterStoragePruneCmd = &cobra.Command{
	Use:   "prune [service]",
	Short: "Delete the old copies that services left behind when their data moved",
	Long: `Lists the old copies kept after moving a service's data: the local directories
of 'kip service storage longhorn' and the unencrypted volumes of 'kip service
storage encrypt'. It deletes the copies that are no longer needed. A copy is deleted
when its service still uses the verified Longhorn volume, its pod has been
Ready on that volume for at least an hour, and either a backup made after the
move holds the service's data or a day has passed since the move. A Postgres
service with consistent backups always waits the day, because Velero records
hook results for the whole backup rather than for each pod.
A copy whose service and data claim are both gone is deleted too. Copies from
unfinished moves are kept. A copy also stays while the copy count of the
service's Longhorn volume is changing, even with --now or --delete-unproven.
Each copy is checked again right before it is deleted.

An unencrypted copy also stays while the cluster does not hold the key the
service's data was encrypted with, or while anything still uses the volume.
No flag waives these two checks.

--now skips the wait for a backup or a day, giving up the old copy as the
fallback early. The health check still applies.

A service that has not been Ready on Longhorn for an hour, such as one you
stopped, keeps its copy. To delete it sooner, name the service and pass
--delete-unproven. That waives only the health check: the wait for a backup
or a day still applies unless --now is also passed.

Examples:
  kip cluster storage prune
  kip cluster storage prune --now
  kip cluster storage prune db --project shop --delete-unproven`,
	Args:         cobra.MaximumNArgs(1),
	SilenceUsage: true,
	RunE:         runClusterStoragePrune,
}

func init() {
	clusterStorageCmd.Flags().Int32("max-copies", 0, "the most copies of a volume deployers may ask for: 1 or 2")
	clusterStorageCmd.Flags().Int32("over-provisioning", 0, "how much Longhorn may schedule, as a percentage of each disk's space after its reserve: at least 100")
	clusterStorageLonghornCmd.Flags().String("ssh-key", "", "path to SSH private key")
	addSkipMemoryFloorFlag(clusterStorageLonghornCmd)
	clusterStorageLonghornCmd.Flags().Bool("volume-encryption", true, "encrypt new Longhorn volumes with a key kip creates. Use --volume-encryption=false to keep them plaintext. Once a key is recorded, encryption cannot be turned off")
	clusterStoragePruneCmd.Flags().BoolP("yes", "y", false, "skip the confirmation prompt")
	clusterStoragePruneCmd.Flags().String("ssh-key", "", "path to SSH private key")
	clusterStoragePruneCmd.Flags().String("project", "default", "project namespace of the named service")
	clusterStoragePruneCmd.Flags().String("environment", "", "target environment of the named service")
	clusterStoragePruneCmd.Flags().Bool("now", false, "delete copies of healthy services without waiting for a backup or a day after the move")
	clusterStoragePruneCmd.Flags().Bool("delete-unproven", false, "delete the named copy before its service passes the health check on Longhorn")
	clusterStorageCmd.AddCommand(clusterStorageLonghornCmd, clusterStoragePruneCmd)
	clusterCmd.AddCommand(clusterStorageCmd)
}

// leaseClusterServer takes the node lifecycle lease on the current cluster's server
// and confirms the host is the cluster's recorded server.
func leaseClusterServer(cmd *cobra.Command, purpose string) (*leasedCluster, error) {
	cluster, _, err := loadCurrentCluster()
	if err != nil {
		return nil, err
	}
	if cluster.Host == "" {
		return nil, fmt.Errorf("no host recorded for cluster %s. This command needs SSH access to the server", cluster.Name)
	}
	sshKey, _ := cmd.Flags().GetString("ssh-key")
	lc, err := leaseCluster(cluster, sshKey, purpose)
	if err != nil {
		return nil, err
	}
	serverID, err := installer.ReadMachineID(lc.server)
	if err == nil {
		var records []installer.NodeRecord
		if records, err = installer.ReadNodeRecords(lc.server); err == nil {
			err = serverIsTheCluster(serverID, cluster.MachineID, records)
		}
	}
	if err != nil {
		lc.close()
		return nil, fmt.Errorf("%s: %w. Check the cluster's host. Nothing was changed", cluster.Host, err)
	}
	return lc, nil
}

func runClusterStorageLonghorn(cmd *cobra.Command, _ []string) error {
	lc, err := leaseClusterServer(cmd, "kip cluster storage longhorn")
	if err != nil {
		return err
	}
	defer lc.close()
	encrypt, _ := cmd.Flags().GetBool("volume-encryption")
	return installer.StorageGrowth{Server: lc.server, Out: os.Stdout, SkipMemoryFloor: skipMemoryFloor(cmd), NoVolumeEncryption: !encrypt}.Run()
}

func runClusterStoragePrune(cmd *cobra.Command, args []string) error {
	var opts pruneOptions
	if len(args) == 1 {
		opts.service = args[0]
		if cmd.Flags().Changed("project") || cmd.Flags().Changed("environment") {
			opts.namespace = resolveServiceNamespace(cmd)
		}
	}
	opts.skipSoak, _ = cmd.Flags().GetBool("now")
	opts.deleteUnproven, _ = cmd.Flags().GetBool("delete-unproven")
	if err := opts.check(); err != nil {
		return err
	}
	lc, err := leaseClusterServer(cmd, "kip cluster storage prune")
	if err != nil {
		return err
	}
	defer lc.close()
	yes, _ := cmd.Flags().GetBool("yes")
	return pruneRetainedCopies(os.Stdout, lc.server, confirmInteractive, term.IsTerminal(int(os.Stdin.Fd())), yes, time.Now(), opts)
}

// pruneOptions names the copy to prune, with an empty namespace matching any
// project, and the operator's waivers of the prune gates.
type pruneOptions struct {
	namespace      string
	service        string
	skipSoak       bool
	deleteUnproven bool
}

func (o pruneOptions) check() error {
	if o.deleteUnproven && o.service == "" {
		return fmt.Errorf("--delete-unproven deletes only a copy you name: kip cluster storage prune <service> --project <project> --delete-unproven")
	}
	return nil
}

// namedCopies filters by service and optional namespace. An empty service
// returns all copies. Missing or ambiguous matches return errors.
func (o pruneOptions) namedCopies(copies []installer.RetainedCopy) ([]installer.RetainedCopy, error) {
	if o.service == "" {
		return copies, nil
	}
	var named []installer.RetainedCopy
	projects := map[string]bool{}
	for _, c := range copies {
		if c.Service == o.service && (o.namespace == "" || c.Namespace == o.namespace) {
			named = append(named, c)
			projects[c.Namespace] = true
		}
	}
	switch {
	case len(named) == 0 && o.namespace != "":
		return nil, fmt.Errorf("no old copy of %s/%s is kept", o.namespace, o.service)
	case len(named) == 0:
		return nil, fmt.Errorf("no old copy of %s is kept", o.service)
	case len(projects) > 1:
		return nil, fmt.Errorf("old copies of %s are kept in more than one project. Name its project with --project", o.service)
	}
	return named, nil
}

// pruneRetainedCopies lists the retained copies and, after consent,
// deletes the copies installer.DecideRetainedCopy releases under opts. Each
// copy is checked again right before it is deleted.
func pruneRetainedCopies(out io.Writer, server installer.CommandRunner, confirm func(string) (bool, error), interactive, yes bool, now time.Time, opts pruneOptions) error {
	if err := opts.check(); err != nil {
		return err
	}
	mode, err := installer.ReadStorageMode(server)
	if err != nil {
		return err
	}
	if platform.StorageMode(mode) == platform.StorageLocal {
		return fmt.Errorf("this cluster uses local storage, so no service has moved off it yet")
	}
	waivers := installer.PruneWaivers{SkipSoak: opts.skipSoak, DeleteUnproven: opts.deleteUnproven}
	copies, err := installer.RetainedCopies(server, now, waivers)
	if err != nil {
		return err
	}
	if copies, err = opts.namedCopies(copies); err != nil {
		return err
	}
	var prunable []installer.RetainedCopy
	var bytes int64
	unprovenKept := false
	say(out, "\n  Old copies kept after a move:\n")
	for _, c := range copies {
		note := "moved, can be deleted"
		switch {
		case !platform.RetainedCopyCommitted(c.State):
			note = fmt.Sprintf("kept: its move is unfinished. Finish it with '%s --project %s'", platform.StorageMoveCommand(platform.StorageMoveMark("", c.Unencrypted), c.Service), c.Namespace)
		case !c.Prunable:
			note = c.Note
			unprovenKept = unprovenKept || (c.Unproven && !opts.deleteUnproven)
		default:
			if c.Note != "" {
				note = "moved, can be deleted: " + c.Note
			}
			prunable = append(prunable, c)
			bytes += c.UsedBytes
		}
		age := ""
		if !c.MovedAt.IsZero() {
			age = ", moved " + humanAge(now, c.MovedAt) + " ago"
		}
		plain := ""
		if c.Unencrypted {
			plain = "unencrypted, "
		}
		say(out, "    %s/%s (%s%s%s): %s\n", c.Namespace, c.Service, plain, humanVolumeSize(c.UsedBytes), age, note)
	}
	if len(copies) == 0 {
		say(out, "    none\n\n")
		return nil
	}
	if unprovenKept {
		say(out, "\n  A service keeps its copy until its pod has been Ready on Longhorn for an hour, so a stopped service keeps it. To delete one sooner, name it:\n")
		if opts.skipSoak {
			say(out, "    kip cluster storage prune <service> --project <project> --delete-unproven --now\n")
		} else {
			say(out, "    kip cluster storage prune <service> --project <project> --delete-unproven\n")
			say(out, "  Add --now as well to skip the wait for a backup or a day.\n")
		}
	}
	if len(prunable) == 0 {
		say(out, "\n  Nothing to delete.\n\n")
		return nil
	}
	sayPruneSections(out, prunable)
	if !yes {
		if !interactive {
			return fmt.Errorf("deleting the copies cannot be undone. Pass --yes to delete them without a prompt")
		}
		ok, err := confirm(fmt.Sprintf("\n  Delete %d %s copies (%s)? This cannot be undone. [y/N] ", len(prunable), copyKind(prunable...), humanVolumeSize(bytes)))
		if err != nil {
			return err
		}
		if !ok {
			say(out, "  Nothing was deleted.\n\n")
			return nil
		}
	}
	for _, c := range prunable {
		gone, err := installer.PruneRetainedCopy(server, c.PV, now, waivers, 60, 2*time.Second, time.Sleep)
		switch {
		case err != nil:
			return fmt.Errorf("deleting the %s copy of %s/%s: %w", copyKind(c), c.Namespace, c.Service, err)
		case gone:
			say(out, "  ✔  Deleted the %s copy of %s/%s\n", copyKind(c), c.Namespace, c.Service)
		default:
			say(out, "  ⚠  The %s copy of %s/%s (volume %s) is still being deleted. Check it later with 'kip cluster storage prune'\n", copyKind(c), c.Namespace, c.Service, c.PV)
		}
	}
	say(out, "\n")
	return nil
}

// copyKind names what the copies are: local, unencrypted, or old for a mix.
func copyKind(copies ...installer.RetainedCopy) string {
	kind := ""
	for _, c := range copies {
		k := "local"
		if c.Unencrypted {
			k = "unencrypted"
		}
		if kind != "" && kind != k {
			return "old"
		}
		kind = k
	}
	return kind
}

// sayPruneSections groups the copies about to be deleted by what released
// them, with a warning for each waiver used.
func sayPruneSections(out io.Writer, prunable []installer.RetainedCopy) {
	sections := []struct {
		title, warning string
		match          func(installer.RetainedCopy) bool
	}{
		{"Services healthy on Longhorn:", "", func(c installer.RetainedCopy) bool { return !c.Gone && !c.Unproven && !c.FallbackWaived }},
		{"Given up early with --now:", "", func(c installer.RetainedCopy) bool { return c.FallbackWaived && !c.Unproven }},
		{"Health check waived (--delete-unproven):", "", func(c installer.RetainedCopy) bool { return c.Unproven }},
		{"Services and data claims both deleted:", "", func(c installer.RetainedCopy) bool { return c.Gone }},
	}
	say(out, "\n  To delete:\n")
	for _, s := range sections {
		var names []string
		var matched []installer.RetainedCopy
		unbacked := false
		for _, c := range prunable {
			if s.match(c) {
				matched = append(matched, c)
				names = append(names, fmt.Sprintf("%s/%s (%s)", c.Namespace, c.Service, humanVolumeSize(c.UsedBytes)))
				switch {
				case c.Unproven:
					s.warning += fmt.Sprintf("%s has not passed the health check on Longhorn yet, so its %s copy is the fallback if its Longhorn data turns out to be bad. ", c.Service, copyKind(c))
				case c.FallbackWaived && c.ConsistentBackups:
					s.warning += fmt.Sprintf("%s takes consistent backups, which the prune check cannot use as proof that its data was backed up. Its move is less than a day old, so deleting its %s copy gives up that fallback. ", c.Service, copyKind(c))
				case c.FallbackWaived:
					unbacked = true
				}
			}
		}
		if unbacked {
			s.warning = fmt.Sprintf("No backup holds their data from Longhorn yet and the move is less than a day old, so the %s copy is the fallback being given up. ", copyKind(matched...)) + s.warning
		}
		if len(names) == 0 {
			continue
		}
		say(out, "    %s\n      %s\n", s.title, strings.Join(names, "\n      "))
		if s.warning != "" {
			say(out, "      ⚠  %s\n", strings.TrimSpace(s.warning))
		}
	}
}

func runClusterStorage(cmd *cobra.Command, _ []string) error {
	_, k8sClient, err := loadCurrentCluster()
	if err != nil {
		return err
	}
	ctx := context.Background()
	dyn := k8sClient.Dynamic()
	var percent, maxCopies *int32
	if cmd.Flags().Changed("over-provisioning") {
		v, _ := cmd.Flags().GetInt32("over-provisioning")
		percent = &v
	}
	if cmd.Flags().Changed("max-copies") {
		v, _ := cmd.Flags().GetInt32("max-copies")
		maxCopies = &v
	}
	if percent != nil || maxCopies != nil {
		return setStorageFlags(ctx, os.Stdout, dyn, percent, maxCopies)
	}
	c := readCopiesCluster(ctx, dyn)
	say(os.Stdout, "\n  Storage:      %s\n", c.mode)
	if c.mode == platform.StorageLocal {
		say(os.Stdout, "  Copies:       1 (local storage keeps one copy on the node that runs the workload)\n")
		say(os.Stdout, "  Grow:         'kip cluster storage longhorn' switches this cluster to Longhorn in place\n\n")
		return nil
	}
	say(os.Stdout, "  Copies:       up to %d offered\n", recordedCopiesOffer(ctx, dyn))
	if c.replicaNodes == unknownReplicaNodes {
		say(os.Stdout, "  Copy nodes:   unknown (Longhorn's nodes could not be read)\n")
	} else {
		say(os.Stdout, "  Copy nodes:   %d ready to hold copies\n", c.replicaNodes)
	}
	reportLonghornRoom(ctx, os.Stdout, &service.Manager{Client: k8sClient.Clientset(), Dynamic: dyn})
	say(os.Stdout, "\n")
	reportLocalVolumes(ctx, os.Stdout, k8sClient.Clientset(), dyn, time.Now())
	return nil
}

// setCopiesOffer records the admin's copies offer in the PlatformConfig and
// renders it into the admission policy that enforces it. Running it again
// repairs a policy left behind by an interrupted run.
func setCopiesOffer(ctx context.Context, out io.Writer, dyn dynamic.Interface, maxCopies int32) error {
	if err := refuseCopiesOutOfRange(maxCopies); err != nil {
		return fmt.Errorf("--max-copies must be 1 or 2, got %d", maxCopies)
	}
	if maxCopies > 1 && k8s.ReadStorageMode(ctx, dyn) == platform.StorageLocal {
		return fmt.Errorf("two copies need Longhorn storage, and this cluster uses local storage")
	}
	patch := []byte(fmt.Sprintf(`{"spec":{"maxCopies":%d}}`, maxCopies))
	if _, err := dyn.Resource(platformConfigGVR).Patch(ctx, "platform", types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("recording the copies offer: %w", err)
	}
	if err := applyAdmissionPolicies(ctx, dyn); err != nil {
		return fmt.Errorf("applying the copies offer: %w. Run the command again to finish", err)
	}
	if maxCopies == 1 {
		say(out, "\n  ✔  The cluster offers one copy of each volume. Volumes that already have two keep them.\n\n")
		return nil
	}
	say(out, "\n  ✔  The cluster offers two copies. Deployers can choose them with 'kip service add --copies 2'.\n")
	if n, err := (&service.Manager{Dynamic: dyn}).ReplicaNodes(ctx); err == nil && n < 2 {
		say(out, "  ⚠  New volumes with two copies need two ready nodes that can hold copies, and the cluster has %d. %s.\n", n, addCopyNodeHint)
	}
	say(out, "\n")
	return nil
}

const overProvisioningSetting = "storage-over-provisioning-percentage"

// setStorageFlags checks every given setting before changing any, then sets
// Longhorn's over-provisioning and the copies offer. Nil arguments preserve
// existing settings. If setting the copies offer fails after over-provisioning
// was set, rerunning the command retries the writes.
func setStorageFlags(ctx context.Context, out io.Writer, dyn dynamic.Interface, percent, maxCopies *int32) error {
	if percent != nil {
		if err := refuseOverProvisioning(ctx, dyn, *percent); err != nil {
			return err
		}
	}
	if maxCopies != nil {
		if err := refuseCopiesOutOfRange(*maxCopies); err != nil {
			return fmt.Errorf("--max-copies must be 1 or 2, got %d", *maxCopies)
		}
	}
	if percent != nil {
		if err := setOverProvisioning(ctx, out, dyn, *percent); err != nil {
			return err
		}
	}
	if maxCopies != nil {
		return setCopiesOffer(ctx, out, dyn, *maxCopies)
	}
	return nil
}

// refuseOverProvisioning rejects values below 100 and clusters on local storage.
func refuseOverProvisioning(ctx context.Context, dyn dynamic.Interface, percent int32) error {
	if percent < 100 {
		return fmt.Errorf("--over-provisioning must be at least 100, got %d", percent)
	}
	if k8s.ReadStorageMode(ctx, dyn) == platform.StorageLocal {
		return fmt.Errorf("over-provisioning is a Longhorn setting, and this cluster uses local storage")
	}
	return nil
}

// setOverProvisioning sets Longhorn's storage-over-provisioning-percentage,
// which caps the volume sizes Longhorn schedules on a disk at that percentage
// of the disk's space after its reserve. Values below 100 and clusters on local
// storage are refused.
func setOverProvisioning(ctx context.Context, out io.Writer, dyn dynamic.Interface, percent int32) error {
	if err := refuseOverProvisioning(ctx, dyn, percent); err != nil {
		return err
	}
	patch := []byte(fmt.Sprintf(`{"value":"%d"}`, percent))
	if _, err := dyn.Resource(longhornSettingGVR).Namespace("longhorn-system").Patch(ctx, overProvisioningSetting, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("setting Longhorn's over-provisioning: %w", err)
	}
	say(out, "\n  ✔  Longhorn may schedule volumes up to %d%% of each disk's space after its reserve.\n\n", percent)
	return nil
}

// reportLonghornRoom prints the estimated capacity of the server's roomiest
// disk for new single-copy volumes and Longhorn's over-provisioning percentage.
// A failed capacity estimate or setting read suppresses the output.
func reportLonghornRoom(ctx context.Context, out io.Writer, mgr *service.Manager) {
	room, err := mgr.ServerStorageRoom(ctx)
	if err != nil {
		return
	}
	setting, err := mgr.Dynamic.Resource(longhornSettingGVR).Namespace("longhorn-system").Get(ctx, overProvisioningSetting, metav1.GetOptions{})
	if err != nil {
		return
	}
	percent, _, _ := unstructured.NestedString(setting.Object, "value")
	say(out, "  Room:         %s's roomiest disk has about %s for new single-copy volumes (over-provisioning %s%%)\n", room.Node, service.FormatSize(room.Bytes), percent)
}
