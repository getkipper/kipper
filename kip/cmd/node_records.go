package cmd

import (
	"fmt"
	"io"
	"os"

	"github.com/getkipper/kipper/kip/internal/config"
	"github.com/getkipper/kipper/kip/internal/installer"
)

// checkNodesAndStorage validates and mirrors node records over SSH when the
// cluster has a host address, then pins single-copy volumes to the server.
func checkNodesAndStorage(cluster *config.Cluster, sshKey string) error {
	if cluster.Host == "" {
		return nil
	}
	explicitKey, fallbackKey := resolveSSHKey(sshKey, cluster)
	provider, err := clusterProvider(cluster, cluster.Host, explicitKey, fallbackKey)
	if err != nil {
		return err
	}
	if err := provider.Connect(); err != nil {
		return fmt.Errorf("connecting to %s: %w", cluster.Host, err)
	}
	defer func() { _ = provider.Close() }()
	if _, err := recordNodes(provider.Client(), cluster); err != nil {
		return err
	}
	pinForUpgrade(os.Stdout, provider.Client())
	return nil
}

// pinForUpgrade attempts server-only scheduling inside the node lifecycle
// lease. Failures, including a lease held by another run, produce warnings so
// the upgrade can continue. Local-storage clusters skip Longhorn volume pinning.
func pinForUpgrade(out io.Writer, client installer.CommandRunner) {
	mode, err := installer.ReadStorageMode(client)
	if err != nil {
		say(out, "  ⚠  could not keep single-copy volumes on the server (%v). The upgrade continues. Run 'kip upgrade' again to retry\n", err)
		return
	}
	if mode == installer.StorageLocal {
		return
	}
	err = installer.WithNodeLease(client, "kip upgrade", "Longhorn storage", func(c installer.CommandRunner) error {
		placement, err := installer.PinSingleCopiesToServer(c)
		if err != nil {
			return err
		}
		reportSingleCopyPlacement(out, placement)
		reportCopiesForUpgrade(out, c)
		return nil
	})
	if err != nil {
		say(out, "  ⚠  could not keep single-copy volumes on the server (%v). The upgrade continues. Run 'kip upgrade' again to retry\n", err)
	}
}

// recordNodes ensures every node is recorded, creating the server record if
// needed, then copies the records into the local cluster config.
func recordNodes(client installer.CommandRunner, cluster *config.Cluster) ([]installer.NodeRecord, error) {
	records, err := installer.RequireRecordedNodes(client, cluster.Host)
	if err != nil {
		return nil, err
	}
	mirrorNodes(cluster, records)
	return records, nil
}

// mirrorNodes updates cluster's records for later connections and saves them
// to the local config. Save failures are warnings because the cluster keeps
// the authoritative records.
func mirrorNodes(cluster *config.Cluster, records []installer.NodeRecord) {
	cluster.Nodes = append([]installer.NodeRecord(nil), records...)
	if err := config.MirrorNodes(cluster.Name, records); err != nil {
		fmt.Printf("  ⚠  could not update the local copy of the node records: %v\n", err)
	}
}
