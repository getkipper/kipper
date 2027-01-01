package internalpath

import (
	"slices"
	"strings"
)

// These states describe how a configured path compares with the live Ingress.
const (
	NoAuthOpen    = "open"
	NoAuthPending = "pending"
	NoAuthClosing = "closing"
	NoAuthUnknown = "unknown"
)

// NoAuthPath reports whether a path bypasses route authentication.
// Open paths appear in both the configuration and the live Ingress.
// Pending paths appear only in the configuration, and closing paths appear
// only in the Ingress. The state is unknown if the Ingress read failed.
type NoAuthPath struct {
	Path  string `json:"path"`
	State string `json:"state"`
}

// RouteBase removes one trailing slash from routePath, so "/" becomes "".
func RouteBase(routePath string) string {
	return strings.TrimSuffix(routePath, "/")
}

// UsableNoAuth returns Clean(paths) if the route base is empty or canonical.
// Otherwise it returns nil because Traefik could match one spelling of the
// base and strip another, exposing a different path to the app.
func UsableNoAuth(routePath string, paths []string) []string {
	base := RouteBase(routePath)
	if base != "" && !slices.Equal(Clean([]string{base}), []string{base}) {
		return nil
	}
	return Clean(paths)
}

// NoAuthStates compares route-relative paths with full paths in the live Ingress.
// It prepends the route base to Clean(paths), even when the base prevents
// publication. Configured paths come first in input order, followed by closing
// paths in lexical order. A trailing slash makes no difference to the match.
func NoAuthStates(routePath string, paths, live []string) []NoAuthPath {
	open := map[string]bool{}
	for _, p := range live {
		open[strings.TrimSuffix(p, "/")] = true
	}
	var out []NoAuthPath
	for _, p := range Clean(paths) {
		state := NoAuthPending
		p = RouteBase(routePath) + p
		if open[p] {
			state = NoAuthOpen
		}
		out = append(out, NoAuthPath{Path: p, State: state})
		delete(open, p)
	}
	var closing []string
	for p := range open {
		closing = append(closing, p)
	}
	slices.Sort(closing)
	for _, p := range closing {
		out = append(out, NoAuthPath{Path: p, State: NoAuthClosing})
	}
	return out
}
