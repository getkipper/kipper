package installer

import (
	"errors"
	"fmt"

	"github.com/getkipper/kipper/controller/pkg/platform"
)

// SystemComponent reconciles a component at the version pinned by this kip build.
// Apply must be safe to repeat while preserving secrets and data.
type SystemComponent struct {
	Name  string
	Apply func(client CommandRunner) error
}

// SystemComponents returns components reconciled by kip upgrade, honoring
// profile overrides and explicit enable/disable choices. It reuses saved DNS
// settings and refreshes gateway addresses for trusted-proxy configuration.
// BackupNone omits Velero. Otherwise, BackupStorage selects its destination,
// with nil selecting in-cluster MinIO. The Velero action requires an Uploader
// that also implements LeaseServer and FirewallRunner.
// cert-manager moves to this kip's release without its ClusterIssuer, which
// needs the admin email. Dex gets only its image, because its full manifest
// would overwrite users. Console and k3s upgrades have separate paths.
func SystemComponents(domain string, dnsResolvers, trustedProxies []string, state PlatformState) []SystemComponent {
	components := []SystemComponent{
		{Name: "traefik", Apply: func(c CommandRunner) error {
			if err := InstallTraefik(c, ResolveTrustedProxies(domain, trustedProxies)); err != nil {
				return err
			}
			return RestartTraefikOntoCopy(c)
		}},
		{Name: "cert-manager", Apply: func(c CommandRunner) error { return upgradeCertManager(c, dnsResolvers) }},
		{Name: "service-ca", Apply: InstallServiceCA},
		{Name: "security-middleware", Apply: InstallSecurityHardening},
	}
	// k3s manages the local-path provisioner used for local storage.
	if platform.StorageMode(state.Storage) == StorageLonghorn {
		components = append(components, SystemComponent{Name: "longhorn", Apply: InstallLonghorn})
	}
	components = append(components,
		SystemComponent{Name: "keda", Apply: func(c CommandRunner) error { return InstallKEDA(c, state.Profile) }},
		SystemComponent{Name: "authz", Apply: InstallAuthz},
		SystemComponent{Name: "node-exporter-tls", Apply: InstallNodeExporterTLS},
	)
	if state.LokiEnabled() {
		res := state.EffectiveResources()
		components = append(components,
			SystemComponent{Name: "loki", Apply: func(c CommandRunner) error { return InstallLokiWithResources(c, res, state.Storage) }},
		)
	}
	if state.PrometheusEnabled() {
		res := state.EffectiveResources()
		components = append(components,
			SystemComponent{Name: "kube-prometheus-stack", Apply: func(c CommandRunner) error { return InstallPrometheusGrafanaWithResources(c, res) }},
		)
	}
	// Reuse the saved backup destination and its credential Secret so upgrades
	// preserve external backups. Credentials are replaced only when supplied.
	bs := state.BackupStorage
	storage := platform.StorageMode(state.Storage)
	if platform.BackupsConfigured(state.Backup) {
		components = append(components, SystemComponent{Name: "velero", Apply: func(c CommandRunner) error {
			return upgradeVelero(c, bs, storage)
		}})
	}
	components = append(components,
		SystemComponent{Name: "zot", Apply: func(c CommandRunner) error { return InstallZot(c, storage) }},
		// Build isolation must be (re)applied on upgrade: a cluster installed
		// before it existed has no kipper-builds namespace/RBAC/policy, so the
		// new builder code would fail every build. Reapplying also refreshes the
		// egress policy's node-IP except-list for nodes added since install.
		SystemComponent{Name: "build-isolation", Apply: InstallBuildIsolation},
		// Nothing above needs the new Dex, so a Dex that fails to roll out
		// holds up only placement.
		SystemComponent{Name: "dex", Apply: UpgradeDex},
		// Apply placement after the components above create their workloads.
		SystemComponent{Name: "placement", Apply: PinPlatformToServer},
	)
	return components
}

// PlatformState holds the settings used during upgrades and reinstalls.
// Empty storage represents legacy Longhorn. Missing enablement overrides use
// the profile default. Empty backup mode enables Velero for legacy clusters.
// When backups are enabled, nil backup storage selects in-cluster MinIO.
type PlatformState struct {
	Profile          string
	Storage          string
	Backup           string
	MemoryOverrides  map[string]string
	EnabledOverrides map[string]bool
	BackupStorage    *BackupStorageConfig
}

// EffectiveResources returns memory limits that respect both the profile and
// any overrides. Used by the upgrade Apply funcs so a manually-bumped
// Prometheus does not get downsized back to the profile default.
func (s PlatformState) EffectiveResources() platform.Resources {
	return platform.EffectiveResources(s.Profile, s.MemoryOverrides)
}

// PrometheusEnabled reports whether upgrades should include Prometheus.
// Explicit overrides take precedence over the profile default.
func (s PlatformState) PrometheusEnabled() bool { return s.enabled("prometheus") }

// LokiEnabled reports whether upgrades should include Loki.
// Explicit overrides take precedence over the profile default.
func (s PlatformState) LokiEnabled() bool { return s.enabled("loki") }

func (s PlatformState) enabled(name string) bool {
	if v, ok := s.EnabledOverrides[name]; ok {
		return v
	}
	return s.Profile != ProfileNano
}

// componentSkipped is returned by a component that leaves itself unchanged
// and lets the upgrade go on with the next one.
type componentSkipped struct{ reason string }

func (e *componentSkipped) Error() string { return e.reason }

// SkipReason returns why a component leaves itself unchanged, and false when
// err is not such a skip.
func SkipReason(err error) (string, bool) {
	var skipped *componentSkipped
	if errors.As(err, &skipped) {
		return skipped.reason, true
	}
	return "", false
}

// RunSystemUpgrade reapplies each system component in order and prints its
// status. It reports componentSkipped results and continues with the next
// component. Any other error stops the upgrade and is wrapped with the
// component name.
func RunSystemUpgrade(client CommandRunner, components []SystemComponent) error {
	for _, c := range components {
		fmt.Printf("  ...  %s\n", c.Name)
		err := c.Apply(client)
		var skipped *componentSkipped
		if errors.As(err, &skipped) {
			fmt.Printf("  !  %s skipped: %s\n", c.Name, skipped.reason)
			continue
		}
		if err != nil {
			return fmt.Errorf("%s: %w", c.Name, err)
		}
		fmt.Printf("  ✔  %s\n", c.Name)
	}
	return nil
}

// upgradeCertManager moves cert-manager to this kip's release and reapplies its
// DNS settings. A cert-manager left as it is still gets the DNS settings where
// it can, and is reported as skipped either way, so the upgrade goes on.
func upgradeCertManager(c CommandRunner, dnsResolvers []string) error {
	// Below the floor nothing is written, the DNS settings included, because
	// patching them restarts the controller.
	if err := certManagerKubernetesFloor.require(c); err != nil {
		return err
	}
	applyErr := ApplyCertManager(c)
	var skipped *componentSkipped
	if applyErr != nil && !errors.As(applyErr, &skipped) {
		return applyErr
	}
	dnsErr := patchCertManagerDNSConfig(c, dnsResolvers)
	switch {
	case skipped != nil && dnsErr != nil:
		return &componentSkipped{reason: fmt.Sprintf("%s; its DNS settings could not be applied either: %v", skipped.reason, dnsErr)}
	case skipped != nil:
		return &componentSkipped{reason: skipped.reason + "; its DNS settings were applied"}
	}
	return dnsErr
}

// upgradeVelero reapplies the backup setup. If an unfinished repository key
// reset keeps Velero stopped on the same destination, it returns componentSkipped
// and leaves Velero unchanged so the remaining components can be upgraded.
func upgradeVelero(c CommandRunner, bs *BackupStorageConfig, storage string) error {
	u, ok := c.(Uploader)
	if !ok {
		return fmt.Errorf("this runner cannot upload the Velero credentials")
	}
	err := InstallBackup(u, bs, storage, nil)
	var unfinished *unfinishedResetError
	if errors.As(err, &unfinished) {
		return &componentSkipped{reason: fmt.Sprintf("an unfinished repository key reset stopped it on bucket %s. Run kip backup repository-key reset to finish it, then kip upgrade again.", unfinished.bucket)}
	}
	return err
}
