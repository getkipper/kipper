// Package healthcheck shares health check normalization and validation
// between the CLI and console.
package healthcheck

import (
	"fmt"
	"strings"
)

// Auto clears the declared readiness check so Kipper can infer one.
const Auto = "auto"

// DefaultStartupTimeoutSeconds is the default readiness deadline in seconds
// and the minimum time a container gets to pass its startup probe.
const DefaultStartupTimeoutSeconds = 300

// Check holds an App's declared readiness settings (spec.health).
type Check struct {
	Type                  string
	Path                  string
	Port                  *int32
	StartupTimeoutSeconds *int32
	TimeoutSeconds        *int32
}

// Normalize clears fields unsupported by the selected type so switching
// types preserves only applicable settings.
func (c *Check) Normalize() {
	if c.Type != "http" {
		c.Path = ""
	}
	if c.Type == "none" {
		c.Port = nil
		c.TimeoutSeconds = nil
	}
}

// Validate checks the declared health settings against the app port.
// Call Normalize first when merging an edit into an existing check.
func (c Check) Validate(appPort int32) error {
	switch c.Type {
	case "http":
		if c.Path == "" {
			return fmt.Errorf("an HTTP check needs a path, such as /healthz")
		}
		if err := validatePath("check", c.Path); err != nil {
			return err
		}
	case "tcp", "none":
		if c.Path != "" {
			return fmt.Errorf("only an HTTP check supports a path")
		}
		if c.Type == "none" && (c.Port != nil || c.TimeoutSeconds != nil) {
			return fmt.Errorf("a check of type none accepts no port or timeout")
		}
	default:
		return fmt.Errorf("the check type must be http, tcp or none, not %q", c.Type)
	}
	if c.Port != nil {
		if *c.Port < 1 || *c.Port > 65535 {
			return fmt.Errorf("the check port must be between 1 and 65535")
		}
		if *c.Port == appPort+10000 {
			return fmt.Errorf("port %d belongs to the instance proxy. Check the app on its own port", *c.Port)
		}
	}
	if s := c.StartupTimeoutSeconds; s != nil && (*s < 10 || *s > 3600) {
		return fmt.Errorf("the startup timeout must be between 10 and 3600 seconds")
	}
	if s := c.TimeoutSeconds; s != nil && (*s < 1 || *s > 60) {
		return fmt.Errorf("the check timeout must be between 1 and 60 seconds")
	}
	return nil
}

// ValidateLivenessPath requires a leading slash and at most 1024 bytes.
// It rejects spaces, tabs, carriage returns, and newlines.
func ValidateLivenessPath(path string) error {
	if path == "" {
		return fmt.Errorf("a liveness check needs a path, such as /livez")
	}
	return validatePath("liveness", path)
}

func validatePath(kind, path string) error {
	switch {
	case !strings.HasPrefix(path, "/"):
		return fmt.Errorf("the %s path must start with /", kind)
	case strings.ContainsAny(path, " \t\r\n"):
		return fmt.Errorf("the %s path must contain no spaces, tabs, or line breaks", kind)
	case len(path) > 1024:
		return fmt.Errorf("the %s path is longer than 1024 bytes", kind)
	}
	return nil
}
