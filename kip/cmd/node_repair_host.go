package cmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/getkipper/kipper/kip/internal/config"
	"github.com/getkipper/kipper/kip/internal/infra"
	"github.com/getkipper/kipper/kip/internal/installer"
	"github.com/getkipper/kipper/kip/internal/ssh"
	"github.com/getkipper/kipper/kip/internal/transport"
)

var nodeRepairHostCmd = &cobra.Command{
	Use:          "repair-host",
	Short:        "Apply host configuration to nodes that predate it",
	SilenceUsage: true,
	Long: `Turns off NFS directory delegations to keep Longhorn's shared volumes
accessible on Linux 7.0 and later. Longhorn 1.7.3's shared volume server rejects
these requests.

It then sets the kubelet's image garbage collection to start at 70% disk use and
stop at 60%. Longhorn stops placing new replicas on a disk that is 75%
full, while the kubelet's own default waits until 85%. The command also
configures the kubelet to stop apps and services before Longhorn so it can
unmount their volumes during shutdown.

The kubelet loads these settings when k3s starts. The command compares the
start time of k3s (k3s-agent on workers) with the modification times of the
kubelet configuration files. It restarts the service if it started at or
before the last change or if its start time is unreadable. A service that
started later keeps running. Existing pods continue to run during a restart.
On the server, the Kubernetes API pauses until k3s is ready.
If a restart fails, the command stops and reports the error. Run it again to
retry if the active unit's start time still requires a restart.

On Ubuntu or Debian, it then configures needrestart to defer storage-service
restarts, protecting Longhorn volumes from disruptions after library updates.
On other OS families, the command prints storage package update guidance.
It then installs missing Longhorn host packages, including cryptsetup,
loads the dm_crypt kernel module needed for encrypted volumes, and configures
it to load at boot. The command stops if a node cannot load dm_crypt.
On every distribution, it records the applied host configuration on each
Kubernetes node object.

Use this for nodes added by older kip versions. It applies the same configuration
as kip install and kip node add, using the same connection details, and is safe
to repeat. Without --host it repairs every recorded node: the server first, then
each worker one at a time, stopping at the first node it cannot reach or repair.
Run it again to finish, starting from the server. With --host only that node
is updated.

This command repairs Longhorn hosts and leaves local-storage nodes unchanged.
For orderly shutdown on a cluster with local storage, rerun kip install.

Examples:
  kip node repair-host
  kip node repair-host --host 203.0.113.11`,
	RunE: runNodeRepairHost,
}

func init() {
	nodeRepairHostCmd.Flags().String("host", "", "IP address or hostname of a single node to repair (default: every recorded node)")
	nodeRepairHostCmd.Flags().String("ssh-key", "", "path to SSH private key")

	nodeCmd.AddCommand(nodeRepairHostCmd)
}

func runNodeRepairHost(cmd *cobra.Command, _ []string) error {
	nodeHost, _ := cmd.Flags().GetString("host")
	sshKey, _ := cmd.Flags().GetString("ssh-key")

	cluster, _, err := loadCurrentCluster()
	if err != nil {
		return err
	}

	// The control plane's kubectl reads cluster settings and records the repair.
	leased, err := leaseCluster(cluster, sshKey, "kip node repair-host")
	if err != nil {
		return err
	}
	defer leased.close()
	master := leased.server
	if done, err := repairHostNotNeeded(master); err != nil || done {
		return err
	}

	if nodeHost != "" {
		recorded, err := withRecordedNodes(master, cluster)
		if err != nil {
			fmt.Printf("  ⚠  Could not read the cluster's node records. kip selects the SSH user for %s from locally saved settings: %v\n", nodeHost, err)
		}
		cluster = recorded
		fmt.Printf("\n  Connecting to %s...\n", nodeHost)
		nodeConn, err := dialNodeSSH(nodeHost, sshKey, cluster)
		if err != nil {
			return fmt.Errorf("connecting to %s: %w", nodeHost, err)
		}
		defer func() { _ = nodeConn.Close() }()
		if err := repairNodeHost(master, leased.lease.Host(nodeConn), nodeHost, ""); err != nil {
			return err
		}
		fmt.Println()
		return nil
	}

	records, err := recordNodes(master, cluster)
	if err != nil {
		return err
	}
	if err := nodesSettled(records); err != nil {
		return err
	}
	if err := repairHostOnNodes(records, master, leased.dialer(cluster, sshKey)); err != nil {
		return err
	}
	fmt.Println()
	return nil
}

// repairHostOnNodes repairs the server, then each worker in turn, and
// records each one through the server using its recorded machine ID.
// Worker identities are checked before repair.
func repairHostOnNodes(records []installer.NodeRecord, server installer.FirewallRunner, dial nodeDialer) error {
	return forEachNode(records, server, dial, func(rec installer.NodeRecord, client installer.FirewallRunner) error {
		fmt.Printf("\n  Node %s (%s)\n", rec.Name, rec.Host)
		return repairNodeHost(server, client, rec.Host, rec.MachineID)
	})
}

// repairNodeHost disables NFS directory delegations, lowers the kubelet image
// GC thresholds, and configures orderly shutdown. ApplyKubeletSettings checks
// timestamps to decide whether to restart k3s. On hosts with needrestart, the
// repair defers storage service restarts. Elsewhere it prints update guidance.
// It installs missing Longhorn packages and prepares kernel modules, including
// loading dm_crypt for encrypted volumes now and at boot.
//
// The repair records the settings on the Kubernetes node through master.
// If machineID is empty and the node's ID cannot be read, it warns and returns
// nil, leaving the settings in place without recording them.
func repairNodeHost(master, node installer.CommandRunner, nodeHost, machineID string) error {
	if err := installer.DisableNFSDirectoryDelegations(node); err != nil {
		return fmt.Errorf("repairing %s: %w", nodeHost, err)
	}
	fmt.Printf("  ✔  NFS client configured for shared volumes\n")

	restarted, err := installer.ApplyKubeletSettings(node, func(msg string) { fmt.Printf("  ...  %s\n", msg) })
	if err != nil {
		return fmt.Errorf("repairing %s: %w", nodeHost, err)
	}
	fmt.Printf("  ✔  Kubelet image cleanup starts before Longhorn's replica scheduling limit\n")
	fmt.Printf("  ✔  During shutdown, apps and services stop before Longhorn.\n")
	if restarted != "" {
		fmt.Printf("  ✔  %s restarted with the new kubelet settings\n", restarted)
	}

	host, err := installer.DetectHostOS(node)
	if err != nil {
		return fmt.Errorf("reading the OS of %s: %w", nodeHost, err)
	}
	if host.UsesNeedrestart() {
		if err := installer.ConfigureStorageRestarts(node); err != nil {
			return fmt.Errorf("configuring storage restarts on %s: %w", nodeHost, err)
		}
		fmt.Printf("  ✔  Storage-path restarts deferred\n")
	} else {
		fmt.Printf("  ℹ  Kipper skips needrestart configuration on %s. Update storage packages\n", nodeHost)
		fmt.Printf("     during planned downtime: their package scripts may restart iscsid.\n")
	}
	if err := installer.PrepareStorageHost(node, host, os.Stdout); err != nil {
		return fmt.Errorf("preparing storage on %s: %w", nodeHost, err)
	}
	fmt.Printf("  ✔  Encrypted volume support installed and loaded\n")

	if machineID == "" {
		id, err := installer.ReadMachineID(node)
		if err != nil {
			fmt.Printf("  ⚠   %s has no machine id: %v\n      The host is configured. kip status cannot confirm it.\n", nodeHost, err)
			return nil
		}
		machineID = id
	}

	nodeName, err := installer.NodeNameForMachine(master, machineID)
	if err != nil {
		return fmt.Errorf("identifying %s: %w", nodeHost, err)
	}
	if err := installer.StampStorageRestarts(master, nodeName, machineID); err != nil {
		return fmt.Errorf("recording host configuration for %s: %w", nodeName, err)
	}

	fmt.Printf("  ✔  %s recorded as configured\n", nodeName)
	return nil
}

// repairHostNotNeeded prints a notice and returns true for local storage.
// Storage-mode read errors stop the repair before any host changes.
func repairHostNotNeeded(master installer.CommandRunner) (bool, error) {
	mode, err := installer.ReadStorageMode(master)
	if err != nil {
		return false, err
	}
	if mode == installer.StorageLocal {
		fmt.Printf("\n  ℹ  This command repairs Longhorn hosts. This cluster uses local storage,\n     so rerun 'kip install' to configure orderly shutdown.\n\n")
		return true, nil
	}
	return false, nil
}

// nodeSSH uses the shared SSH key precedence: flag, environment, then cluster
// config. It adds a ProxyCommand when the selected transport uses this
// workstation's device tunnel. Tunnel mode returns an error if host is absent
// from the device's node list or the ProxyCommand cannot be constructed.
func nodeSSH(host, flagValue string, cluster *config.Cluster) (ssh.Config, error) {
	return nodeSSHVia(host, flagValue, cluster, transport.Mode(cluster))
}

// nodeSSHVia is nodeSSH with the transport mode forced.
func nodeSSHVia(host, flagValue string, cluster *config.Cluster, mode string) (ssh.Config, error) {
	explicit, fallback := resolveSSHKey(flagValue, cluster)
	cfg := ssh.Config{
		Host:            host,
		User:            nodeSSHUser(cluster, host),
		KeyPath:         explicit,
		FallbackKeyPath: fallback,
	}
	opts, err := transport.SSHOptionsVia(cluster, host, "", mode)
	if err != nil {
		return ssh.Config{}, err
	}
	cfg.Options = append(cfg.Options, opts...)
	return cfg, nil
}

// retargetSSH returns a copy of cfg for host with that node's login and
// transport options. It replaces the proxy and port options and keeps the rest.
func retargetSSH(cfg ssh.Config, cluster *config.Cluster, host string) (ssh.Config, error) {
	opts, err := transport.SSHOptions(cluster, host, "")
	if err != nil {
		return ssh.Config{}, err
	}
	cfg.Host = host
	cfg.User = nodeSSHUser(cluster, host)
	kept := make([]string, 0, len(cfg.Options)+len(opts))
	for _, o := range cfg.Options {
		if !strings.HasPrefix(o, "ProxyCommand=") && !strings.HasPrefix(o, "Port=") {
			kept = append(kept, o)
		}
	}
	kept = append(kept, opts...)
	cfg.Options = kept
	return cfg, nil
}

// clusterProvider returns the provider for the cluster node at host, reached
// through this workstation's device tunnel when the command uses it.
func clusterProvider(cluster *config.Cluster, host, explicitKey, fallbackKey string) (*infra.BareMetalProvider, error) {
	opts, err := transport.SSHOptions(cluster, host, "")
	if err != nil {
		return nil, err
	}
	return &infra.BareMetalProvider{Host: host, User: nodeSSHUser(cluster, host), SSHKey: explicitKey, FallbackSSHKey: fallbackKey, Options: opts}, nil
}

// dialNodeSSH connects to the cluster node at host, through this
// workstation's device tunnel when the command uses it.
func dialNodeSSH(host, flagValue string, cluster *config.Cluster) (*ssh.Client, error) {
	conn, _, err := dialNode(host, flagValue, cluster)
	return conn, err
}

// dialNode connects to host using the selected transport and reports whether
// the SSH configuration uses the device tunnel, even if the dial fails.
func dialNode(host, flagValue string, cluster *config.Cluster) (*ssh.Client, bool, error) {
	cfg, err := nodeSSH(host, flagValue, cluster)
	if err != nil {
		return nil, false, err
	}
	tunnel := false
	for _, o := range cfg.Options {
		tunnel = tunnel || strings.HasPrefix(o, "ProxyCommand=")
	}
	conn, err := ssh.Dial(cfg)
	return conn, tunnel, err
}
