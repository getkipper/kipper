package cmd

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/getkipper/kipper/controller/pkg/internalpath"

	"github.com/getkipper/kipper/kip/internal/deployer"
)

var appRouteNoAuthCmd = &cobra.Command{
	Use:   "no-auth",
	Short: "List, add or remove paths that skip a route's authentication",
	Long: `Listed paths skip basic auth and the API key check. All other paths keep the
route's authentication requirements. Use this list for senders that can't sign
in but can prove their identity another way, such as by signing a webhook.`,
}

var appRouteNoAuthListCmd = &cobra.Command{
	Use:   "list [app-name]",
	Short: "Show which paths skip the route's authentication",
	Args:  cobra.ExactArgs(1),
	RunE:  runAppRouteNoAuthList,
}

var appRouteNoAuthAddCmd = &cobra.Command{
	Use:   "add [app-name] [path...]",
	Short: "Let paths skip the route's authentication",
	Long: `Adds paths to the existing list so callers can reach them without basic auth
or an API key. Your app must verify the sender of each request, for example
by checking the webhook's signature.

Each path is relative to the route's base path and matches exactly, with or
without a trailing slash. Adding /billing/webhook opens that endpoint even if
the route otherwise blocks it. It doesn't open /billing/webhook/test.`,
	Example: "  kip app route no-auth add api /billing/webhook",
	Args:    cobra.MinimumNArgs(1),
	RunE:    runAppRouteNoAuthAdd,
}

var appRouteNoAuthRemoveCmd = &cobra.Command{
	Use:   "remove [app-name] [path...]",
	Short: "Restore the route's access rules for specific paths",
	Long: `Removes only the paths you specify. The route's usual rules apply again,
including any basic auth or API key requirements. Use --all to clear the list.`,
	Example: "  kip app route no-auth remove api /billing/webhook\n  kip app route no-auth remove api --all",
	Args:    cobra.MinimumNArgs(1),
	RunE:    runAppRouteNoAuthRemove,
}

func init() {
	for _, c := range []*cobra.Command{appRouteNoAuthListCmd, appRouteNoAuthAddCmd, appRouteNoAuthRemoveCmd} {
		c.Flags().String("project", "", "project name")
		c.Flags().String("environment", "", "target environment")
		appRouteNoAuthCmd.AddCommand(c)
	}
	appRouteNoAuthRemoveCmd.Flags().Bool("all", false, "remove every path from the list")
	appRouteCmd.AddCommand(appRouteNoAuthCmd)
}

func runAppRouteNoAuthList(cmd *cobra.Command, args []string) error {
	ns, d, err := newRouteDeployer(cmd, args[0])
	if err != nil {
		return err
	}
	ctx := context.Background()
	app, err := d.Dynamic.Resource(deployer.AppGVR).Namespace(ns).Get(ctx, args[0], metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading app %q: %w", args[0], err)
	}
	paths, err := d.NoAuthPathStates(ctx, app)
	if err != nil {
		return err
	}
	writeNoAuthList(cmd.OutOrStdout(), app, paths)
	return nil
}

func writeNoAuthList(out io.Writer, app *unstructured.Unstructured, paths []internalpath.NoAuthPath) {
	if len(paths) == 0 {
		say(out, "\n  No path on %s skips authentication\n\n", app.GetName())
		return
	}
	base := noAuthBase(app)
	// Entries from an earlier base path make short paths ambiguous.
	if slices.ContainsFunc(paths, func(p internalpath.NoAuthPath) bool { return !strings.HasPrefix(p.Path, base+"/") }) {
		base = ""
	}
	under := ""
	if base != "" {
		under = ", under " + base
	}
	say(out, "\n  Paths without authentication on %s%s:\n", app.GetName(), under)
	unsettled := false
	for _, p := range paths {
		line := strings.TrimPrefix(p.Path, base)
		if p.State != internalpath.NoAuthOpen {
			line += " (" + noAuthStateLabel(p.State) + ")"
		}
		say(out, "    %s\n", line)
		unsettled = unsettled || p.State != internalpath.NoAuthOpen
	}
	if ready := condition(app, "RouteReady"); ready != nil && (unsettled || ready["status"] == "False") {
		say(out, "  !  %s\n", str(ready["message"]))
	}
	say(out, "  %s\n\n", noAuthRemainder(app))
}

func runAppRouteNoAuthAdd(cmd *cobra.Command, args []string) error {
	name, paths := args[0], args[1:]
	if len(paths) == 0 {
		return fmt.Errorf("name at least one path, for example: kip app route no-auth add %s /billing/webhook", name)
	}
	ns, d, err := newRouteDeployer(cmd, name)
	if err != nil {
		return err
	}
	ctx := context.Background()
	app, err := d.AddNoAuthPaths(ctx, ns, name, paths)
	if err != nil {
		return err
	}
	wanted := fullNoAuthPaths(app, internalpath.Clean(paths))
	waitCtx, cancel := context.WithTimeout(ctx, routeOutcomeWait)
	defer cancel()
	app, states, _, err := waitForNoAuthPaths(waitCtx, d, app, func(app *unstructured.Unstructured, states []internalpath.NoAuthPath) bool {
		return len(notOpen(wanted, states)) == 0 || specObserved(app)
	}, time.Second)
	if err != nil {
		return fmt.Errorf("the change is saved, but whether the paths are open could not be read: %w", err)
	}
	writeNoAuthAdded(cmd.OutOrStdout(), app, wanted, notOpen(wanted, states))
	return nil
}

func writeNoAuthAdded(out io.Writer, app *unstructured.Unstructured, wanted, missing []string) {
	say(out, "\n")
	for _, p := range wanted {
		if !slices.Contains(missing, p) {
			say(out, "  ✔  %s is open without authentication\n", p)
		}
	}
	for _, p := range missing {
		say(out, "  !  %s is saved but not open yet\n", p)
	}
	if ready := condition(app, "RouteReady"); len(missing) > 0 && ready != nil {
		say(out, "     %s\n", str(ready["message"]))
	}
	if len(missing) > 0 {
		say(out, "     Check again with kip app route no-auth list %s\n", app.GetName())
	}
	say(out, "\n  %s\n", noAuthRemainder(app))
	say(out, "  %s must check who sent a request to an open path, for example by verifying a webhook's signature.\n\n", app.GetName())
}

func runAppRouteNoAuthRemove(cmd *cobra.Command, args []string) error {
	name, paths := args[0], args[1:]
	all, _ := cmd.Flags().GetBool("all")
	switch {
	case all && len(paths) > 0:
		return fmt.Errorf("pass paths or --all, not both")
	case !all && len(paths) == 0:
		return fmt.Errorf("name the path to remove, or pass --all to remove every path")
	}
	ns, d, err := newRouteDeployer(cmd, name)
	if err != nil {
		return err
	}
	ctx := context.Background()
	app, err := d.RemoveNoAuthPaths(ctx, ns, name, paths)
	if err != nil {
		return err
	}
	waitCtx, cancel := context.WithTimeout(ctx, routeOutcomeWait)
	defer cancel()
	served := fullNoAuthPaths(app, paths)
	app, _, closed, _ := waitForNoAuthPaths(waitCtx, d, app, func(app *unstructured.Unstructured, states []internalpath.NoAuthPath) bool {
		return noAuthClosed(app, states, paths, served)
	}, time.Second)
	writeNoAuthRemoved(cmd.OutOrStdout(), app, paths, closed)
	return nil
}

// noAuthClosed requires a successful reconciliation of the current generation.
// A missing Ingress alone is inconclusive because an earlier reconciliation
// could still create it. Check both the base at removal and the current base
// in case the route moved while waiting. An empty list means all paths.
func noAuthClosed(app *unstructured.Unstructured, states []internalpath.NoAuthPath, paths, served []string) bool {
	adopted := condition(app, "ChildrenAdopted")
	if adopted == nil || !observedCurrent(app, adopted) || adopted["status"] != "True" {
		return false
	}
	removed := slices.Concat(served, fullNoAuthPaths(app, paths))
	return !slices.ContainsFunc(states, func(p internalpath.NoAuthPath) bool {
		// A path still served on the previous host also blocks removal confirmation.
		_, path, _ := strings.Cut(p.Path, "/")
		return len(removed) == 0 || slices.Contains(removed, "/"+path)
	})
}

func writeNoAuthRemoved(out io.Writer, app *unstructured.Unstructured, paths []string, closed bool) {
	what := "Every path"
	if len(paths) > 0 {
		what = strings.Join(fullNoAuthPaths(app, paths), ", ")
	}
	if !closed {
		say(out, "\n  !  %s: removed from the list, but may still answer without authentication. Check with kip app route no-auth list %s\n\n", what, app.GetName())
		return
	}
	if auth := storedAuthentication(app); auth != "" {
		say(out, "\n  ✔  %s: behind %s again\n\n", what, auth)
		return
	}
	say(out, "\n  ✔  %s: removed from the list\n", what)
	say(out, "     %s has neither basic auth nor an API key gate, so its public paths need no authentication\n\n", app.GetName())
}

// waitForNoAuthPaths polls until settled accepts a snapshot or ctx ends.
// It returns the last successful snapshot, whether it settled, and any
// outstanding read error. A timeout alone can leave the error nil.
func waitForNoAuthPaths(ctx context.Context, d *deployer.Deployer, app *unstructured.Unstructured,
	settled func(*unstructured.Unstructured, []internalpath.NoAuthPath) bool, every time.Duration) (*unstructured.Unstructured, []internalpath.NoAuthPath, bool, error) {

	var states []internalpath.NoAuthPath
	var failed error
	for {
		// Read the App first, so the paths are at least as recent as its status.
		current, err := d.Dynamic.Resource(deployer.AppGVR).Namespace(app.GetNamespace()).Get(ctx, app.GetName(), metav1.GetOptions{})
		var read []internalpath.NoAuthPath
		if err == nil {
			read, err = d.NoAuthPathStates(ctx, current)
		}
		if err == nil {
			app, states, failed = current, read, nil
			if settled(app, states) {
				return app, states, true, nil
			}
		} else if ctx.Err() == nil || states == nil {
			// A timeout during a read need not invalidate an earlier snapshot.
			failed = err
		}
		select {
		case <-ctx.Done():
			return app, states, false, failed
		case <-time.After(every):
		}
	}
}

// specObserved reports whether ChildrenAdopted records a result for the
// current generation, including a failure.
func specObserved(app *unstructured.Unstructured) bool {
	adopted := condition(app, "ChildrenAdopted")
	return adopted != nil && observedCurrent(app, adopted)
}

func notOpen(wanted []string, states []internalpath.NoAuthPath) []string {
	var out []string
	for _, p := range wanted {
		if !slices.Contains(states, internalpath.NoAuthPath{Path: p, State: internalpath.NoAuthOpen}) {
			out = append(out, p)
		}
	}
	return out
}

func noAuthBase(app *unstructured.Unstructured) string {
	path, _, _ := unstructured.NestedString(app.Object, "spec", "route", "path")
	return internalpath.RouteBase(path)
}

func fullNoAuthPaths(app *unstructured.Unstructured, paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = noAuthBase(app) + strings.TrimSuffix(p, "/")
	}
	return out
}

func noAuthStateLabel(state string) string {
	switch state {
	case internalpath.NoAuthPending:
		return "not open yet"
	case internalpath.NoAuthClosing:
		return "still open, removal pending"
	}
	return "open"
}

// routeAuthentication lists the route's authentication requirements or returns
// an empty string if neither gate is enabled.
func routeAuthentication(route map[string]interface{}) string {
	var needs []string
	if on, _ := route["basicAuth"].(bool); on {
		needs = append(needs, "basic auth")
	}
	if on, _ := route["requireApiKey"].(bool); on {
		needs = append(needs, "an API key")
	}
	return strings.Join(needs, " and ")
}

func storedAuthentication(app *unstructured.Unstructured) string {
	route, _, _ := unstructured.NestedMap(app.Object, "spec", "route")
	return routeAuthentication(route)
}

// showNoAuthPaths highlights exceptions that take precedence over blocked
// prefixes and the route's authentication requirements.
func showNoAuthPaths(ctx context.Context, out io.Writer, d *deployer.Deployer, namespace, name string) {
	app, err := d.Dynamic.Resource(deployer.AppGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	var paths []internalpath.NoAuthPath
	if err == nil {
		paths, err = d.NoAuthPathStates(ctx, app)
	}
	switch {
	case err != nil:
		say(out, "  !  Could not check whether a path is open without authentication: %v\n", err)
	case len(paths) > 0:
		writeNoAuthPaths(out, paths)
	default:
		return
	}
	say(out, "     See kip app route no-auth list %s\n", name)
}

// noAuthRemainder describes the authentication requirements for unlisted paths.
func noAuthRemainder(app *unstructured.Unstructured) string {
	if auth := storedAuthentication(app); auth != "" {
		return fmt.Sprintf("Every path on %s that is not on the no-auth list stays behind %s.", app.GetName(), auth)
	}
	return fmt.Sprintf("%s has neither basic auth nor an API key gate, so its other public paths need no authentication either.", app.GetName())
}
