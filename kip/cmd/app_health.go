package cmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/getkipper/kipper/controller/pkg/healthcheck"
	"github.com/getkipper/kipper/kip/internal/deployer"
)

func addHealthFlags(cmd *cobra.Command) {
	cmd.Flags().String("health", "", `readiness check: http, tcp, none (disable readiness checks), or auto to let Kipper decide`)
	cmd.Flags().String("health-path", "", "HTTP readiness path, e.g. /actuator/health/readiness. Implies --health http")
	cmd.Flags().Int32("health-port", 0, "port to check, when it is not the app port (e.g. a management port)")
	cmd.Flags().Int32("health-startup-timeout", 0, "seconds from pod creation before Kipper reports an unready pod as stuck, including image pulls (default 300). With --liveness-path, each container gets this long from startup to pass its first check, with a minimum of 300 seconds")
	cmd.Flags().Int32("health-timeout", 0, "timeout for each readiness check in seconds (default 2)")
	cmd.Flags().String("liveness-path", "", "restart the app container if HTTP checks on this path (e.g. /livez) repeatedly fail on the app port. Off by default. Pass an empty string to disable it. Check only the app process because a database or service outage could otherwise restart a healthy app")
}

// readHealthFlags preserves which settings were supplied so partial edits
// can be merged into the existing check.
func readHealthFlags(cmd *cobra.Command) (deployer.HealthEdit, error) {
	var edit deployer.HealthEdit
	edit.Type, _ = cmd.Flags().GetString("health")
	switch edit.Type {
	case "", "http", "tcp", "none", healthcheck.Auto:
	default:
		return edit, fmt.Errorf("--health takes http, tcp, none or auto, not %q", edit.Type)
	}
	if cmd.Flags().Changed("health-path") {
		path, _ := cmd.Flags().GetString("health-path")
		edit.Path = &path
	}
	if cmd.Flags().Changed("liveness-path") {
		path, _ := cmd.Flags().GetString("liveness-path")
		edit.LivenessPath = &path
	}
	for flag, to := range map[string]**int32{
		"health-port": &edit.Port, "health-startup-timeout": &edit.StartupTimeoutSeconds, "health-timeout": &edit.TimeoutSeconds,
	} {
		if cmd.Flags().Changed(flag) {
			v, _ := cmd.Flags().GetInt32(flag)
			*to = &v
		}
	}
	if edit.Type == healthcheck.Auto && (edit.Path != nil || edit.Port != nil || edit.StartupTimeoutSeconds != nil || edit.TimeoutSeconds != nil) {
		return edit, fmt.Errorf("--health auto removes the declared readiness check, so it takes no other readiness settings")
	}
	return edit, nil
}

// describeHealthEdit returns one line for each check the edit changes.
func describeHealthEdit(edit deployer.HealthEdit) []string {
	var lines []string
	switch {
	case edit.Type == healthcheck.Auto:
		lines = append(lines, "Health check set to automatic: Kipper uses connection checks on running pods")
	case edit.ChangesReadiness():
		lines = append(lines, "Health check settings updated")
	}
	switch {
	case edit.LivenessPath == nil:
	case *edit.LivenessPath == "":
		lines = append(lines, "Liveness check removed")
	default:
		lines = append(lines, fmt.Sprintf("Liveness check set to %s: Kipper restarts the container after about a minute of failed checks", *edit.LivenessPath))
	}
	return lines
}

// droppedStartupTimeoutNote explains the shorter startup window for liveness.
// Zero means no warning is needed.
func droppedStartupTimeoutNote(seconds int32) string {
	if seconds == 0 {
		return ""
	}
	return fmt.Sprintf("Switching to automatic readiness removed the declared check and its %d-second startup timeout. Each container now has %d seconds to pass the liveness check before Kipper restarts it.",
		seconds, healthcheck.DefaultStartupTimeoutSeconds)
}
