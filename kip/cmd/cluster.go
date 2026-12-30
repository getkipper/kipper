package cmd

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/getkipper/kipper/kip/internal/config"
	"github.com/getkipper/kipper/kip/internal/k8s"
)

// loadCurrentCluster reads the kip config and returns a k8s client
// for the currently selected cluster. Resolution order:
//  1. --cluster flag (highest priority)
//  2. KIP_CLUSTER env var
//  3. current_cluster in config (lowest priority)
func loadCurrentCluster() (*config.Cluster, *k8s.Client, error) {
	cluster, err := loadCurrentClusterConfig()
	if err != nil {
		return nil, nil, err
	}

	client, err := k8s.NewFromCluster(cluster)
	if err != nil {
		return nil, nil, err
	}

	return cluster, client, nil
}

// noClusterSelected returns instructions to select an existing cluster or
// install one when none is configured.
func noClusterSelected(cfg *config.Config) error {
	if len(cfg.Clusters) > 0 {
		return fmt.Errorf("no current cluster selected. Select one with 'kip cluster use <name>'. Run 'kip cluster list' to see available clusters")
	}
	return fmt.Errorf("no cluster configured. Run 'kip install' first")
}

// loadCurrentClusterConfig returns the cluster config without building a
// k8s client. Used by host-level commands (e.g. `cluster harden`) that
// reach the server over SSH and do not need kubeconfig.
func loadCurrentClusterConfig() (*config.Cluster, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("loading config: %w", err)
	}

	clusterName := resolveClusterName(cfg)
	if clusterName == "" {
		return nil, noClusterSelected(cfg)
	}

	cluster := findCluster(cfg, clusterName)
	if cluster == nil {
		fmt.Fprintf(os.Stderr, "\n  Cluster %q not found. Available clusters:\n\n", clusterName)
		for _, c := range cfg.Clusters {
			fmt.Fprintf(os.Stderr, "    %s\n", c.Name)
		}
		fmt.Fprintln(os.Stderr)
		return nil, fmt.Errorf("cluster %q not found", clusterName)
	}

	return cluster, nil
}

// resolveClusterName determines which cluster to use from flag, env, or config.
func resolveClusterName(cfg *config.Config) string {
	// 1. --cluster flag
	if flag := rootCmd.PersistentFlags().Lookup("cluster"); flag != nil && flag.Changed {
		return flag.Value.String()
	}

	// 2. KIP_CLUSTER env var
	if env := os.Getenv("KIP_CLUSTER"); env != "" {
		return env
	}

	// 3. config default
	return cfg.CurrentCluster
}

// clusterFlag preserves a --cluster or KIP_CLUSTER override in suggested
// commands. It returns an empty string when the saved selection applies.
func clusterFlag() string {
	if name := resolveClusterName(&config.Config{}); name != "" {
		return " --cluster=" + name
	}
	return ""
}

// sayHowToPickACluster prints selection instructions only when the config loads
// successfully and contains clusters but has no current cluster.
func sayHowToPickACluster(out io.Writer) {
	cfg, err := config.Load()
	if err != nil || cfg.CurrentCluster != "" || len(cfg.Clusters) == 0 {
		return
	}
	say(out, "  No current cluster selected. Select one with: kip cluster use <name>\n\n")
}

// resolveSSHKey selects an explicit key from flag, KIP_SSH_KEY, then cluster
// config. It also returns ~/.ssh/id_ed25519 as a fallback hint. An empty explicit
// key lets OpenSSH use its normal agent, config, and identity selection.
func resolveSSHKey(flagValue string, cluster *config.Cluster) (explicit, fallback string) {
	switch {
	case flagValue != "":
		explicit = flagValue
	case os.Getenv("KIP_SSH_KEY") != "":
		explicit = os.Getenv("KIP_SSH_KEY")
	case cluster != nil && cluster.SSHKey != "":
		explicit = cluster.SSHKey
	}
	if home, err := os.UserHomeDir(); err == nil {
		fallback = filepath.Join(home, ".ssh", "id_ed25519")
	}
	return explicit, fallback
}

// findCluster looks up a cluster by exact name or partial match.
func findCluster(cfg *config.Config, name string) *config.Cluster {
	// Exact match first
	if c := cfg.GetCluster(name); c != nil {
		return c
	}

	// Partial match — allows short names like "example" to match
	// "example.kipper.run"
	var match *config.Cluster
	matches := 0
	for i := range cfg.Clusters {
		if strings.Contains(cfg.Clusters[i].Name, name) {
			match = &cfg.Clusters[i]
			matches++
		}
	}
	if matches == 1 {
		return match
	}

	return nil
}
