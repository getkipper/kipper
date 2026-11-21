package installer

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
)

const longhornSettingsFuncName = "add_kipper_longhorn_settings"

// longhornSettingsFunc copies the manifest from $1 to $2 with kip's Longhorn
// settings: upgrade checks and usage metrics off, drains waiting for eviction of
// a volume's last healthy replica, fast replica rebuild off (Longhorn issue
// 14096), node-down pod deletion and fast RWX failover off to leave pod
// recovery to the fence, and the storage defaults Kipper relies on written out
// so they stay consistent across Longhorn upgrades. It also marks Longhorn's
// stock class as non-default, leaving k3s's local-path as the default class.
// Requiring exactly one settings header and one line containing the default
// annotation catches format changes before installation.
var longhornSettingsFunc = longhornSettingsFuncName + `() {
  header='  default-setting.yaml: |-'
  annotation='storageclass.kubernetes.io/is-default-class: "true"'
  [ "$(grep -cxF "$header" "$1")" = 1 ] || { echo "expected exactly one default-setting block in the Longhorn manifest" >&2; return 1; }
  [ "$(grep -cF "$annotation" "$1")" = 1 ] || { echo "expected exactly one default StorageClass annotation in the Longhorn manifest" >&2; return 1; }
  awk -v header="$header" -v annotation="$annotation" 'index($0, annotation) { sub(/"true"/, "\"false\"") } { print } $0 == header { ` + longhornSettingsAwk + ` }' "$1" > "$2"
}`

// longhornSettings are written into the manifest's default settings, which
// longhorn-manager copies onto the Setting objects whenever they change.
// Longhorn v1.7.3 to v1.9.2 drop the whole block when one key is unknown or
// invalid, so every key must exist on the oldest release of longhornPath.
var longhornSettings = []string{
	"upgrade-checker: false",
	"allow-collecting-longhorn-usage-metrics: false",
	"node-drain-policy: block-for-eviction-if-contains-last-replica",
	"fast-replica-rebuild-enabled: false",
	"default-data-locality: disabled",
	"replica-auto-balance: disabled",
	"rwx-volume-fast-failover: false",
	"node-down-pod-deletion-policy: do-nothing",
	"allow-volume-creation-with-degraded-availability: true",
}

var longhornSettingsAwk = func() string {
	var prints []string
	for _, s := range longhornSettings {
		prints = append(prints, `print "    `+s+`"`)
	}
	return strings.Join(prints, "; ")
}()

// InstallLonghorn installs Longhorn for distributed persistent storage.
// It detects the OS so kip upgrade can run without gathering system info.
// New clusters receive the pinned release. Existing clusters keep their
// detected release or resume applying a recorded upgrade target once a version
// marker shows that the step started. It also
// installs host dependencies, applies Kipper settings and storage classes,
// and waits for the driver deployer. Read, apply and readiness failures return
// an error and may leave completed changes in place.
func InstallLonghorn(client CommandRunner) error {
	return InstallLonghornThen(client, nil, nil)
}

// InstallLonghornThen installs Longhorn, calling afterPackages when non-nil
// after ensuring host packages are installed and starting required services, before
// configuring multipath or deploying Longhorn. beforeClasses, when non-nil, runs
// after the driver deployer rolls out and the server is tagged, before kip
// renders its storage classes. A callback error stops installation and leaves
// completed changes in place.
func InstallLonghornThen(client CommandRunner, afterPackages, beforeClasses func() error) error {
	host, err := DetectHostOS(client)
	if err != nil {
		return fmt.Errorf("installing longhorn dependencies: %w", err)
	}
	return installLonghorn(client, host, afterPackages, beforeClasses)
}

// installStorageDependencies prepares a host for Longhorn. afterPackages runs
// after package and service setup, before multipath configuration.
func installStorageDependencies(client CommandRunner, host HostOS, afterPackages func() error) error {
	if err := installStoragePackages(client, host, os.Stdout); err != nil {
		return err
	}
	for _, svc := range host.StorageServices() {
		if _, err := client.Run("systemctl enable --now " + svc); err != nil {
			return fmt.Errorf("starting %s for longhorn: %w", svc, err)
		}
	}
	if afterPackages != nil {
		if err := afterPackages(); err != nil {
			return err
		}
	}

	// Exclude Longhorn devices from multipathd so kubelet can format them.
	if err := configureMultipathForLonghorn(client); err != nil {
		return fmt.Errorf("configuring multipathd for longhorn: %w", err)
	}
	return nil
}

// installStoragePackages installs missing storage packages. Restricting the
// install command to missing packages avoids upgrading installed ones. If the
// check reports neither "present" nor a recognized missing package, it falls
// back to installing the full list.
func installStoragePackages(client CommandRunner, host HostOS, out io.Writer) error {
	pkgs := host.StoragePackages()
	if host.InstallPackagesCommand(true, pkgs...) == "" {
		return fmt.Errorf("installing longhorn dependencies: kip cannot install packages on %s", host.ID)
	}
	check, err := client.Run(host.MissingPackagesCommand(pkgs...))
	if err != nil {
		return fmt.Errorf("checking longhorn dependencies: %w", err)
	}
	if strings.TrimSpace(check) == "present" {
		return nil
	}
	var missing []string
	for _, line := range strings.Split(check, "\n") {
		if p, ok := strings.CutPrefix(strings.TrimSpace(line), "MISSING:"); ok && slices.Contains(pkgs, p) {
			missing = append(missing, p)
		}
	}
	if len(missing) > 0 {
		pkgs = missing
	}
	install := host.InstallPackagesCommand(true, pkgs...)
	_, _ = fmt.Fprint(out, packageInstallNotice(pkgs))
	if _, err := client.Run(install); err != nil {
		return fmt.Errorf("installing longhorn dependencies: %w", err)
	}
	return nil
}

func installLonghorn(client CommandRunner, host HostOS, afterPackages, beforeClasses func() error) error {
	if err := installStorageDependencies(client, host, afterPackages); err != nil {
		return err
	}
	markers, err := ReadLonghornMarkers(client)
	if err != nil {
		return err
	}
	version, _, err := LonghornVersionToApply(markers)
	if err != nil {
		return err
	}
	if markers.Record != nil {
		fmt.Printf("  ⚠  A Longhorn upgrade from %s to %s is unfinished. kip applies %s again. Run 'kip upgrade --longhorn' to finish it\n", markers.Record.From, markers.Record.To, version)
	}
	if err := applyLonghornManifest(client, version); err != nil {
		return err
	}

	waitCmd := "kubectl -n longhorn-system rollout status deployment/longhorn-driver-deployer --timeout=180s"
	if _, err := client.Run(waitCmd); err != nil {
		return fmt.Errorf("waiting for longhorn: %w", err)
	}

	// Use one replica on the server for databases, the registry and backup storage.
	if _, err := tagServerStorage(client, serverStorageWait); err != nil {
		return err
	}
	if beforeClasses != nil {
		if err := beforeClasses(); err != nil {
			return err
		}
	}
	if err := ensureStorageClasses(client, serverStorageWait); err != nil {
		return err
	}

	return nil
}

// applyLonghornManifest applies the given release's manifest with kip's settings.
func applyLonghornManifest(client CommandRunner, version string) error {
	url := fmt.Sprintf("https://raw.githubusercontent.com/longhorn/longhorn/%s/deploy/longhorn.yaml", version)
	applyCmd := fmt.Sprintf(`set -e
%s
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
curl -fsSL %s -o "$dir/stock.yaml"
%s "$dir/stock.yaml" "$dir/longhorn.yaml"
kubectl apply -f "$dir/longhorn.yaml"`, longhornSettingsFunc, url, longhornSettingsFuncName)
	if _, err := client.Run(applyCmd); err != nil {
		return fmt.Errorf("applying the Longhorn %s manifest: %w", version, err)
	}
	return nil
}

// Fenced markers tag the block kip writes into multipath.conf so a
// future kip run can find and replace it cleanly without trampling
// rules the user added by hand. Both markers are also recognised by
// the strip awk used in the install and uninstall paths, which lets
// the install heal from a broken previous write that left a mangled
// single-line variant of the block in the file.
const (
	multipathConfStart = "# kipper-longhorn-blacklist:start"
	multipathConfEnd   = "# kipper-longhorn-blacklist:end"
)

// stripKipperMultipathBlockAwk removes any prior kipper-managed block
// from /etc/multipath.conf. Handles three cases: a well-formed
// :start/:end fence (range delete), a stray marker line from an old
// broken write (single-line literal-\n variant — delete the one
// matching line), and the absence of any prior block (no-op). Output
// is written to /tmp and atomically replaced.
const stripKipperMultipathBlockAwk = `awk '
  BEGIN { skip = 0 }
  /^# kipper-longhorn-blacklist:start/ { skip = 1; next }
  /^# kipper-longhorn-blacklist:end/   { skip = 0; next }
  /kipper-longhorn-blacklist/          { next }
  !skip                                { print }
' /etc/multipath.conf > /tmp/multipath.conf.kipper && mv /tmp/multipath.conf.kipper /etc/multipath.conf`

// configureMultipathForLonghorn blacklists IET VIRTUAL-DISK devices so
// kubelet can format Longhorn volumes without multipathd claiming them.
// It replaces the previous Kipper block and reloads multipathd when installed.
func configureMultipathForLonghorn(client CommandRunner) error {
	out, err := client.Run("command -v multipathd >/dev/null 2>&1 && echo present || echo absent")
	if err != nil {
		return fmt.Errorf("checking for multipathd: %w", err)
	}
	if strings.TrimSpace(out) != "present" {
		return nil
	}

	// Always strip any prior kip-managed block before writing a fresh
	// one. This heals from earlier kip versions that wrote a mangled
	// single-line variant (newlines escaped as literal \n by a bad
	// printf %q), and it keeps the operation idempotent — re-running
	// install never accumulates duplicate blocks.
	stripCmd := fmt.Sprintf("touch /etc/multipath.conf && %s", stripKipperMultipathBlockAwk)
	if _, err := client.Run(stripCmd); err != nil {
		return fmt.Errorf("stripping prior kipper block from /etc/multipath.conf: %w", err)
	}

	block := fmt.Sprintf(`
%s
blacklist {
    device {
        vendor "IET"
        product "VIRTUAL-DISK"
    }
}
%s
`, multipathConfStart, multipathConfEnd)
	// Heredoc, not printf %q: %q escapes newlines to literal \n which
	// the shell printf then writes as backslash-n into the file. The
	// 'KIPEOF' delimiter (quoted) prevents shell substitution inside
	// the block so the contents go through unchanged.
	appendCmd := fmt.Sprintf("cat >> /etc/multipath.conf <<'KIPEOF'\n%sKIPEOF", block)
	if _, err := client.Run(appendCmd); err != nil {
		return fmt.Errorf("appending blacklist to /etc/multipath.conf: %w", err)
	}

	// Reload multipathd so the blacklist takes effect. We do not flush
	// existing mpath maps host-wide because doing so would tear down
	// unrelated multipath devices (real SAN volumes, etc.) that have
	// nothing to do with Longhorn. The blacklist alone prevents new
	// IET-vendor (Longhorn) devices from being captured; any stale
	// pre-blacklist mappings can be flushed surgically by the caller
	// or wait for a node reboot.
	if _, err := client.Run("systemctl reload multipathd 2>/dev/null || systemctl restart multipathd"); err != nil {
		return fmt.Errorf("reloading multipathd: %w", err)
	}
	return nil
}
