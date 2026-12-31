package cmd

import (
	"fmt"
	"io"
)

// printAlertDestinationNote explains how to enable external alerts when none
// are configured.
func printAlertDestinationNote(out io.Writer, nowhere bool) {
	if !nowhere {
		return
	}
	_, _ = fmt.Fprintf(out, "  ⚠  Alerts have no destination yet, so they appear only in the console.\n")
	_, _ = fmt.Fprintf(out, "     Add a Slack webhook or an SMTP server under Settings in the console.\n\n")
}
