package installer

import (
	"fmt"
	"slices"
	"strings"
)

const (
	destinationSet     = "kipper-alert-destination=set"
	destinationMissing = "kipper-alert-destination=missing"
)

// AlertsHaveNoDestination reports whether both the Slack webhook and SMTP host
// appear unset. It checks the compact JSON written by the console. Command
// errors or missing result markers return false. Only markers are printed to
// keep credentials private and distinguish results from SSH, sudo or kubectl
// warnings.
func AlertsHaveNoDestination(client CommandRunner) bool {
	for _, setting := range []struct{ secret, key, filled string }{
		{"kipper-slack", "webhook_url", "."},
		{"kipper-smtp", "config", `"host":"[^"]`},
	} {
		out, err := client.Run(fmt.Sprintf(
			"value=$(kubectl -n kipper-system get secret %s --ignore-not-found --request-timeout=10s -o jsonpath='{.data.%s}') || exit 1; "+
				"if printf %%s \"$value\" | base64 -d | grep -q '%s'; then echo %s; else echo %s; fi",
			setting.secret, setting.key, setting.filled, destinationSet, destinationMissing))
		if err != nil || !slices.Contains(strings.Fields(out), destinationMissing) {
			return false
		}
	}
	return true
}
