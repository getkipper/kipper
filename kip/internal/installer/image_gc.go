package installer

import (
	"fmt"
	"strings"
)

const k3sConfigDropInDir = "/etc/rancher/k3s/config.yaml.d"

const (
	imageGCDropIn      = "kipper-image-gc.yaml"
	agentKubeletDropIn = "kipper-kubelet.yaml"
)

// Longhorn's default storage-minimal-available-percentage of 25 blocks new
// replicas at 75% disk use. Lower image GC thresholds let the kubelet reclaim
// unused images before disk space prevents replica placement.
const (
	imageGCHighThreshold = 70
	imageGCLowThreshold  = 60
)

// imageGCConfig appends image GC thresholds to the kubelet arguments from
// earlier k3s configuration files, preserving those arguments.
var imageGCConfig = fmt.Sprintf(`# Managed by Kipper. The kubelet removes unused images from %[1]d%% disk use,
# before Longhorn stops placing replicas on a disk that is 75%% full.
kubelet-arg+:
  - "image-gc-high-threshold=%[1]d"
  - "image-gc-low-threshold=%[2]d"
`, imageGCHighThreshold, imageGCLowThreshold)

// agentKubeletConfig sorts after kipper-image-gc.yaml, so it must also use
// kubelet-arg+ to preserve the image GC thresholds.
const agentKubeletConfig = "kubelet-arg+:\n  - \"protect-kernel-defaults=true\"\n"

// imageGCCommand writes the image GC drop-in in dir and rewrites an existing
// worker kubelet drop-in to append its arguments. Unchanged files retain their
// modification times so the restart check can compare them with the k3s start
// time. dir must be safe to use unquoted in a shell.
func imageGCCommand(dir string) string {
	return fmt.Sprintf(`set -e
mkdir -p %[1]s
%[6]s
put %[1]s/%[2]s '%[3]s' 600
if [ -e %[1]s/%[4]s ]; then put %[1]s/%[4]s '%[5]s' 600; fi`,
		dir, imageGCDropIn, imageGCConfig, agentKubeletDropIn, agentKubeletConfig, putFileFunction)
}

// putFileFunction defines put <file> <content> <mode> for atomic updates.
// The shell comparison ignores trailing newlines. Matching files keep their
// mode and modification time so reruns avoid unnecessary k3s restarts.
const putFileFunction = `put() {
  [ "$(cat "$1" 2>/dev/null)" != "$(printf '%s' "$2")" ] || return 0
  staged=$(mktemp "$(dirname "$1")/.kipper-XXXXXX")
  printf '%s' "$2" > "$staged"
  chmod "$3" "$staged"
  mv -f "$staged" "$1"
}`

// kubeletStaleUnitCommand checks the first active unit, preferring k3s over
// k3s-agent. The command prints its name if any existing file changed at or
// after startup or the start time is unreadable. Otherwise it prints nothing.
// Paths must be safe to use unquoted in a shell.
//
// The comparison uses nanoseconds. systemd 248 and later report microseconds.
// Older versions report whole seconds, so a write and a start in the same
// second count as stale even if the write came first.
func kubeletStaleUnitCommand(files ...string) string {
	return fmt.Sprintf(`for unit in k3s k3s-agent; do
  systemctl is-active --quiet "$unit" || continue
  ts=$(systemctl show --timestamp=us+utc -p ExecMainStartTimestamp --value "$unit" 2>/dev/null) ||
    ts=$(systemctl show -p ExecMainStartTimestamp --value "$unit")
  [ -n "$ts" ] && started=$(date -d "$ts" +%%s%%N 2>/dev/null) || started=0
  for f in %s; do
    if [ -e "$f" ] && [ "$(date -r "$f" +%%s%%N)" -ge "$started" ]; then echo "$unit"; exit 0; fi
  done
  exit 0
done`, strings.Join(files, " "))
}

// configureImageGC writes the image GC drop-in for the next k3s start.
func configureImageGC(client CommandRunner) error {
	if _, err := client.Run(imageGCCommand(k3sConfigDropInDir)); err != nil {
		return fmt.Errorf("writing the kubelet image cleanup settings: %w", err)
	}
	return nil
}

// ApplyKubeletSettings configures image cleanup and orderly node shutdown.
// It updates any existing worker kubelet drop-in to preserve the image GC
// thresholds, signals a running logind, and enables and starts the logout unit.
//
// The kubelet loads settings at startup. If the active k3s or k3s-agent unit
// started at or before the last change to a kubelet drop-in, or its start time
// is unreadable, ApplyKubeletSettings calls the required notify callback and
// restarts the unit. Running pods stay up, but a server restart pauses the API.
// If both units are inactive, the settings take effect at the next start.
//
// It returns the restarted unit's name after success, including the API
// readiness check on servers, or "" if no restart was needed or an error
// occurred. Errors leave written settings in place. A later call retries a
// failed restart if the active unit still meets the restart criteria.
func ApplyKubeletSettings(client CommandRunner, notify func(string)) (string, error) {
	if err := configureImageGC(client); err != nil {
		return "", err
	}
	if err := configureNodeShutdown(client); err != nil {
		return "", err
	}
	out, err := client.Run(kubeletStaleUnitCommand(
		k3sConfigDropInDir+"/"+imageGCDropIn,
		k3sConfigDropInDir+"/"+agentKubeletDropIn,
		kubeletConfigDir+"/"+nodeShutdownKubeletDropIn,
	))
	if err != nil {
		return "", fmt.Errorf("checking whether k3s loaded the kubelet settings: %w", err)
	}
	unit := strings.TrimSpace(out)
	var restart func(CommandRunner) error
	switch unit {
	case "":
		return "", nil
	case RoleServer.k3sUnit():
		restart = restartK3s
	case RoleWorker.k3sUnit():
		restart = restartK3sAgent
	default:
		return "", fmt.Errorf("checking whether k3s loaded the kubelet settings: unexpected output %q", unit)
	}
	notify(fmt.Sprintf("Restarting %s so the kubelet loads its new settings. Existing pods continue to run.", unit))
	// systemd before 248 reports start times in whole seconds, so a restart in
	// the second of the write would still read as stale on the next check.
	if _, err := client.Run("sleep 1"); err != nil {
		return "", fmt.Errorf("waiting before restarting %s: %w", unit, err)
	}
	if err := restart(client); err != nil {
		return "", fmt.Errorf("%w. The new kubelet settings are in place. Check 'journalctl -u %s' on the node, then run the command again", err, unit)
	}
	return unit, nil
}

// restartK3sAgent waits up to 300 seconds for systemctl to restart k3s-agent.
// The agent reports started after connecting to the API server. Its systemd
// unit has no start timeout, so the caller's wait is bounded here.
func restartK3sAgent(client CommandRunner) error {
	if _, err := client.Run("timeout 300 systemctl restart k3s-agent"); err != nil {
		return fmt.Errorf("restarting k3s-agent: %w", err)
	}
	return nil
}
