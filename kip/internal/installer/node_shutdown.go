package installer

import "fmt"

const (
	k3sAgentDir      = "/var/lib/rancher/k3s/agent"
	kubeletConfigDir = k3sAgentDir + "/etc/kubelet.conf.d"
	logindConfigDir  = "/etc/systemd/logind.conf.d"

	nodeShutdownKubeletDropIn = "50-kipper-shutdown.conf"

	// nodeShutdownLogindDropIn sorts after Ubuntu's unattended-upgrades
	// drop-in so its 30-second limit cannot override the longer delay the
	// kubelet needs for graceful shutdown.
	nodeShutdownLogindDropIn = "zz-kipper-shutdown.conf"

	systemdUnitDir     = "/etc/systemd/system"
	storageLogoutUnit  = "kipper-storage-logout.service"
	longhornIQNPattern = "iqn.2019-10.io.longhorn:*"
)

// Each priority group shares a shutdown grace period in seconds. Stopping
// workloads first lets the kubelet unmount volumes while Longhorn still serves
// them. Otherwise, shutdown can stall for the kernel's two-minute iSCSI timeout.
const (
	workloadShutdownSeconds = 60
	longhornShutdownSeconds = 10
	systemShutdownSeconds   = 10
	nodeShutdownSeconds     = workloadShutdownSeconds + longhornShutdownSeconds + systemShutdownSeconds
)

// nodeShutdownKubeletConfig uses the priorities for pods with no priority
// class, longhorn-critical, and system-cluster-critical, in that order.
var nodeShutdownKubeletConfig = fmt.Sprintf(`# Managed by Kipper. During shutdown, the kubelet stops apps and services first,
# then Longhorn, then system pods.
apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
shutdownGracePeriodByPodPriority:
- priority: 0
  shutdownGracePeriodSeconds: %d
- priority: 1000000000
  shutdownGracePeriodSeconds: %d
- priority: 2000000000
  shutdownGracePeriodSeconds: %d
`, workloadShutdownSeconds, longhornShutdownSeconds, systemShutdownSeconds)

var nodeShutdownLogindConfig = fmt.Sprintf(`# Managed by Kipper. This delay gives the kubelet time to stop pods during shutdown.
[Login]
InhibitDelayMaxSec=%d
`, nodeShutdownSeconds)

// storageLogoutScript builds a best-effort logout script for failed Longhorn
// sessions only. The sessions path must point to the kernel's iSCSI session
// directory and be safe to use unquoted in a shell.
func storageLogoutScript(sessions string) string {
	return `for s in ` + sessions + `/session*; do
  [ "$(cat "$s/state" 2>/dev/null)" = FAILED ] || continue
  case "$(cat "$s/targetname" 2>/dev/null)" in
    ` + longhornIQNPattern + `) iscsiadm -m session -r "${s##*/session}" -u ;;
  esac
done
exit 0
`
}

// storageLogoutUnitText schedules logout during shutdown because Longhorn
// can disconnect its remaining volumes when it stops. Services that scan disks,
// such as lvm2-monitor, could then wait for the two-minute iSCSI timeout.
// systemd reverses the After ordering on shutdown so logout runs before those
// services stop and while iscsid is still available.
const storageLogoutUnitText = `# Managed by Kipper.
[Unit]
Description=Log out of failed Longhorn iSCSI sessions during shutdown
After=iscsid.service lvm2-monitor.service blk-availability.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/true
ExecStop=/bin/sh ` + storageLogoutScriptPath + `
TimeoutStopSec=30

[Install]
WantedBy=multi-user.target
`

const storageLogoutScriptPath = "/etc/kipper/storage-logout.sh"

// nodeShutdownPaths identifies the k3s agent directory and shutdown files.
type nodeShutdownPaths struct {
	agent, kubelet, logind, unit, script string
}

var hostNodeShutdownPaths = nodeShutdownPaths{
	agent:   k3sAgentDir,
	kubelet: kubeletConfigDir + "/" + nodeShutdownKubeletDropIn,
	logind:  logindConfigDir + "/" + nodeShutdownLogindDropIn,
	unit:    systemdUnitDir + "/" + storageLogoutUnit,
	script:  storageLogoutScriptPath,
}

// nodeShutdownCommand installs the shutdown settings and enables and starts
// the logout unit. All paths must be safe to use unquoted in a shell.
// A new agent directory matches k3s's root-only permissions to protect node
// keys. Unchanged files keep their timestamps for the k3s restart check.
//
// The kubelet reads the delay at startup, so configure logind before starting
// k3s. The command signals a running logind with SIGHUP because systemctl
// reload fails for logind before systemd 253. An inactive logind picks up
// the settings on its next start.
func nodeShutdownCommand(p nodeShutdownPaths) string {
	return fmt.Sprintf(`set -e
[ -d %[11]s ] || { mkdir -p "$(dirname %[11]s)"; mkdir -m 700 %[11]s; }
for f in %[1]s %[2]s %[3]s %[4]s; do mkdir -p "$(dirname "$f")"; done
%[5]s
put %[1]s '%[6]s' 600
put %[2]s '%[7]s' 644
put %[3]s '%[8]s' 644
put %[4]s %[9]s 644
if systemctl is-active --quiet systemd-logind; then systemctl kill -s HUP systemd-logind; fi
systemctl daemon-reload
systemctl enable --now %[10]s`,
		p.kubelet, p.logind, p.unit, p.script, putFileFunction,
		nodeShutdownKubeletConfig, nodeShutdownLogindConfig, storageLogoutUnitText,
		shellQuote(storageLogoutScript("/sys/class/iscsi_session")), storageLogoutUnit, p.agent)
}

// configureNodeShutdown sets the pod shutdown order for the next k3s start.
// It applies to graceful reboots initiated by kip, the OS, or the provider's
// control panel. A power loss bypasses the shutdown sequence.
func configureNodeShutdown(client CommandRunner) error {
	if _, err := client.Run(nodeShutdownCommand(hostNodeShutdownPaths)); err != nil {
		return fmt.Errorf("configuring orderly node shutdown: %w", err)
	}
	return nil
}

// removeNodeShutdownCommand removes the logind drop-in and logout unit.
// Uninstall removes the kubelet drop-in with the k3s data and the script
// when it clears /etc/kipper. A pending firewall change preserves that directory.
func removeNodeShutdownCommand(p nodeShutdownPaths) string {
	return fmt.Sprintf("systemctl disable --now %s 2>/dev/null || true; rm -f %s %s && { systemctl daemon-reload 2>/dev/null || true; }",
		storageLogoutUnit, p.unit, p.logind)
}
