package installer

import (
	"fmt"
	"strings"
)

// firewallChangePendingMarker signals that cleanup preserved firewall state.
const firewallChangePendingMarker = "kipper-firewall-change-pending"

// clearKipperStateCommand builds a script to clear /etc/kipper beneath root
// while holding the firewall rollback locks. A reservation or an active or
// activating rollback unit preserves all state and prints firewallChangePendingMarker.
// Firewall ownership and fail-open records stay with the retained firewall rules, and
// lock files stay so all waiters keep using the same inodes. Lock, unit lookup
// and removal failures make the script exit non-zero.
func clearKipperStateCommand(root string) string {
	dir := root + firewalldStateDir
	keep := ""
	for _, name := range []string{"firewall-managed", "firewalld-managed", "ufw.lock", "firewalld.lock", "access.lock", ufwFailOpenFile} {
		keep += " ! -name " + name
	}
	return `if [ -d ` + dir + ` ]; then ` +
		`exec 9>>` + dir + `/ufw.lock 8>>` + root + firewalldLock + ` && flock -w 120 9 && flock -w 120 8 || exit 1; ` +
		`units=$(systemctl list-units --state=active,activating --plain --no-legend '` + ufwRollbackUnit + `*' '` + firewalldRollbackUnit + `*') || exit 1; ` +
		`if [ -e ` + dir + `/ufw-run ] || [ -e ` + dir + `/firewalld-run ] || [ -n "$units" ]; then ` +
		`echo ` + firewallChangePendingMarker + `; ` +
		`else find ` + dir + ` -mindepth 1 -maxdepth 1` + keep + ` -exec rm -rf {} + || exit 1; fi; fi`
}

// cryptClosedMarker identifies the counts of closed, still-open and diskless
// mappings in the cleanup script's output.
const cryptClosedMarker = "kipper-crypt-closed"

// closeLonghornCryptCommand builds a script that attempts to close each dm-crypt
// mapping with an underlying disk in a Longhorn iSCSI session using cryptsetup.
// Other host storage is left intact. Mappings without an underlying disk are
// counted and kept open because their ownership cannot be verified.
// root prefixes the sysfs paths. Close failures are counted rather than returned
// as exit errors. The script ends by printing
// "<cryptClosedMarker> <closed> <still open> <without a disk>".
func closeLonghornCryptCommand(root string) string {
	return `closed=0; open=0; orphaned=0
for dm in ` + root + `/sys/block/dm-*; do
  [ -r "$dm/dm/uuid" ] || continue
  case "$(cat "$dm/dm/uuid")" in CRYPT-*) ;; *) continue ;; esac
  onLonghorn=0; slaves=0
  for slave in "$dm"/slaves/*; do
    [ -e "$slave" ] || continue
    slaves=$((slaves+1))
    session=$(readlink -f "` + root + `/sys/class/block/${slave##*/}" | tr / '\n' | grep -m1 '^session[0-9][0-9]*$')
    [ -n "$session" ] || continue
    case "$(cat "` + root + `/sys/class/iscsi_session/$session/targetname" 2>/dev/null)" in iqn.2019-10.io.longhorn:*) onLonghorn=1 ;; esac
  done
  if [ "$slaves" = 0 ]; then orphaned=$((orphaned+1)); continue; fi
  [ "$onLonghorn" = 1 ] || continue
  if cryptsetup close "$(cat "$dm/dm/name")" 2>/dev/null; then closed=$((closed+1)); else open=$((open+1)); fi
done
echo "` + cryptClosedMarker + ` $closed $open $orphaned"`
}

// cryptCloseReport formats cleanup counts and reboot advice for display.
// It returns nil if no count is positive, the marker is missing or a marked
// line's counts cannot be parsed.
func cryptCloseReport(out string) []string {
	var closed, open, orphaned int
	for _, line := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), cryptClosedMarker+" "); ok {
			if _, err := fmt.Sscanf(rest, "%d %d %d", &closed, &open, &orphaned); err != nil {
				return nil
			}
		}
	}
	var lines []string
	if closed > 0 {
		lines = append(lines, fmt.Sprintf("Closed %d encrypted Longhorn %s", closed, plural(closed, "volume", "volumes")))
	}
	if open > 0 {
		lines = append(lines, fmt.Sprintf("%d encrypted Longhorn %s still open and %s in kernel memory. A reboot of this host closes %s",
			open, plural(open, "volume is", "volumes are"), plural(open, "keeps its key", "keep their keys"), plural(open, "it", "them")))
	}
	if orphaned > 0 {
		lines = append(lines, fmt.Sprintf("%d encrypted %s whose disk is gone %s still open and %s in kernel memory. A reboot of this host closes %s",
			orphaned, plural(orphaned, "mapping", "mappings"), plural(orphaned, "is", "are"), plural(orphaned, "keeps its key", "keep their keys"), plural(orphaned, "it", "them")))
	}
	return lines
}

// UninstallHost runs k3s's uninstall scripts, attempts to close encrypted Longhorn
// volumes, removes the host firewall rules kip added, Kipper's Longhorn
// integration and Dex hosts pin, and deletes cluster data, optional AI data,
// network recovery state and the API server configuration lock. Mappings that
// remain open produce warnings with reboot advice. Missing scripts and
// directories are tolerated. A firewall kip manages stays running or stopped
// with SSH allowed. Failures to remove
// firewall rules produce warnings and cleanup continues. The operator access
// table is removed after k3s is gone, because a reused host must not boot with
// the list of a cluster that no longer exists. Operator-interface removal is
// scheduled for about ten seconds later. OS hardening remains configured.
// State in /etc/kipper is cleared except for firewall ownership records,
// fail-open records and lock files. A firewall reservation or an active or
// activating rollback unit preserves all of that state and prints a notice.
// Failure to lock, inspect or clear that state returns an error.
func UninstallHost(client CommandRunner) error {
	// Stop k3s before removing its data. A failed shutdown aborts the uninstall
	// so cleanup can be retried after the failure is resolved.
	if _, err := client.Run("if [ -x /usr/local/bin/k3s-killall.sh ]; then /usr/local/bin/k3s-killall.sh; fi"); err != nil {
		return fmt.Errorf("running k3s-killall.sh: %w", err)
	}

	// Try both scripts to support server and worker hosts.
	for _, script := range []string{"k3s-uninstall.sh", "k3s-agent-uninstall.sh"} {
		if _, err := client.Run(fmt.Sprintf("if [ -x /usr/local/bin/%[1]s ]; then /usr/local/bin/%[1]s; fi", script)); err != nil {
			return fmt.Errorf("running %s: %w", script, err)
		}
	}

	// The uninstall scripts leave the unit's .d directory behind, so a fenced
	// worker's agent interlock needs separate removal.
	if _, err := client.Run(fmt.Sprintf("rm -f %s && { rmdir %s 2>/dev/null || true; } && { systemctl daemon-reload 2>/dev/null || true; }", FenceDropInPath(), FenceDropInPath()[:strings.LastIndex(FenceDropInPath(), "/")])); err != nil {
		return fmt.Errorf("removing %s: %w", FenceDropInPath(), err)
	}

	if acted, err := removeKipperFirewall(client); err != nil {
		fmt.Printf("  ⚠  kip's firewall rules may still be on this host: %v\n", err)
	} else if acted {
		fmt.Printf("  ✔  kip's firewall rules removed. The firewall's running state is unchanged, with SSH allowed\n")
	}

	// Close mappings to release their keys from kernel memory before iSCSI
	// logout removes the disks needed to identify Longhorn ownership.
	closeOut, err := client.Run(closeLonghornCryptCommand(""))
	if err != nil {
		return fmt.Errorf("closing encrypted longhorn volumes: %w", err)
	}
	for _, line := range cryptCloseReport(closeOut) {
		mark := "✔"
		if strings.Contains(line, "still open") {
			mark = "⚠"
		}
		fmt.Printf("  %s  %s\n", mark, line)
	}

	// Clear stale Longhorn sessions before a future install. Restrict logout
	// to Longhorn target IQNs and preserve multipath maps so unrelated host
	// storage stays connected.
	logoutLonghorn := `for iqn in $(iscsiadm -m session 2>/dev/null | awk '/iqn\.2019-10\.io\.longhorn:/{print $4}'); do
  iscsiadm -m node -T "$iqn" -u 2>/dev/null || true
done`
	if _, err := client.Run(logoutLonghorn); err != nil {
		return fmt.Errorf("logging out longhorn iscsi sessions: %w", err)
	}

	// Remove Kipper's Longhorn blacklist so it no longer affects multipath
	// device discovery on the host.
	stripMultipath := fmt.Sprintf("if [ -f /etc/multipath.conf ]; then %s; fi", stripKipperMultipathBlockAwk)
	if _, err := client.Run(stripMultipath); err != nil {
		return fmt.Errorf("stripping kipper block from /etc/multipath.conf: %w", err)
	}
	if _, err := client.Run("systemctl reload multipathd 2>/dev/null || true"); err != nil {
		return fmt.Errorf("reloading multipathd: %w", err)
	}

	if _, err := client.Run(removeNodeShutdownCommand(hostNodeShutdownPaths)); err != nil {
		return fmt.Errorf("removing the node shutdown settings: %w", err)
	}

	// Clear residual data and device nodes for the next install, and remove
	// the Dex pin so the old hostname can resolve normally. Removing network
	// recovery state in /var/lib/kipper prevents recovery of the deleted cluster.
	// Removing the configuration lock lets the next install proceed immediately
	// after an interrupted run.
	sweep := fmt.Sprintf("sed -i '/# kipper-dex-pin/d' /etc/hosts; rm -rf /var/lib/longhorn /var/lib/rancher /etc/rancher /var/lib/zot /var/lib/kipper-ai /var/lib/kipper %s %s.guard %s /dev/longhorn",
		apiServerLockPath, apiServerLockPath, storageModulesConf)
	if _, err := client.Run(sweep); err != nil {
		return fmt.Errorf("sweeping kipper data directories: %w", err)
	}

	if err := RemoveAccessGuard(client); err != nil {
		return err
	}
	if err := ScheduleOpsRemoval(client); err != nil {
		return err
	}

	// Preserve state needed by pending firewall rollback jobs.
	out, err := client.Run(clearKipperStateCommand(""))
	if err != nil {
		return fmt.Errorf("clearing /etc/kipper: %w", err)
	}
	if strings.Contains(out, firewallChangePendingMarker) {
		fmt.Printf("  ℹ  A firewall change is pending, so state in /etc/kipper was preserved.\n")
	}

	return nil
}
