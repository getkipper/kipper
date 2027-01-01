package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
	"golang.org/x/term"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/getkipper/kipper/controller/pkg/basicauth"

	"github.com/getkipper/kipper/kip/internal/deployer"
)

var appRouteBasicAuthCmd = &cobra.Command{
	Use:   "basic-auth",
	Short: "List, add or remove the users that can sign in to an app's route",
}

var appRouteBasicAuthListCmd = &cobra.Command{
	Use:   "list [app-name]",
	Short: "Show whether basic auth is on and list its users",
	Args:  cobra.ExactArgs(1),
	RunE:  runAppRouteBasicAuthList,
}

var appRouteBasicAuthAddCmd = &cobra.Command{
	Use:   "add [app-name] [username]",
	Short: "Add a user, or change an existing user's password, and turn basic auth on",
	Long: `Adds a user to the app's basic auth, or changes the password of an existing
user, and turns basic auth on for the route. The app needs a route.

The password is read from a hidden prompt and asked for twice. Without a
terminal, the first line of standard input is the password.`,
	Args: cobra.ExactArgs(2),
	RunE: runAppRouteBasicAuthAdd,
}

var appRouteBasicAuthRemoveCmd = &cobra.Command{
	Use:   "remove [app-name] [username]",
	Short: "Remove a user, or turn basic auth off with --all",
	Long: `Removes one user from the app's basic auth. Basic auth stays on, so when the
last user is removed the route refuses every visitor until a user is added.

--all turns basic auth off and deletes every user, which makes the route
public. While basic auth is on it asks for confirmation. Pass --yes to
confirm in scripts.`,
	Args: cobra.RangeArgs(1, 2),
	RunE: runAppRouteBasicAuthRemove,
}

func init() {
	for _, c := range []*cobra.Command{appRouteBasicAuthListCmd, appRouteBasicAuthAddCmd, appRouteBasicAuthRemoveCmd} {
		c.Flags().String("project", "", "project name")
		c.Flags().String("environment", "", "target environment")
		appRouteBasicAuthCmd.AddCommand(c)
	}
	appRouteBasicAuthRemoveCmd.Flags().Bool("all", false, "turn basic auth off and delete every user")
	appRouteBasicAuthRemoveCmd.Flags().BoolP("yes", "y", false, "turn basic auth off without asking")
	appRouteCmd.AddCommand(appRouteBasicAuthCmd)
}

// These hooks let tests replace clients and simulate changes during prompts.
var (
	newRouteDeployer           = routeDeployer
	promptBasicAuthPassword    = promptHidden
	confirmTurningBasicAuthOff = confirmBasicAuthOff
)

func routeDeployer(cmd *cobra.Command, app string) (string, *deployer.Deployer, error) {
	ns, k8sClient, err := resolveAppNamespace(cmd, app)
	if err != nil {
		return "", nil, err
	}
	cluster, err := loadCurrentClusterConfig()
	if err != nil {
		return "", nil, err
	}
	derived := derivedRouteHost(app, namespaceEnvironment(context.Background(), k8sClient.Clientset(), ns), cluster.Domain)
	return ns, &deployer.Deployer{Client: k8sClient.Clientset(), Dynamic: k8sClient.Dynamic(), DerivedHost: derived}, nil
}

func runAppRouteBasicAuthList(cmd *cobra.Command, args []string) error {
	ns, d, err := newRouteDeployer(cmd, args[0])
	if err != nil {
		return err
	}
	enabled, users, err := d.BasicAuthUsers(context.Background(), ns, args[0])
	if errors.Is(err, basicauth.ErrUnmanagedShape) {
		state := "off"
		if enabled {
			state = "on"
		}
		fmt.Printf("\n  Basic auth for %s: %s. Its users are in %v\n\n", args[0], state, err)
		return nil
	}
	if err != nil {
		return err
	}
	writeBasicAuthUsers(os.Stdout, args[0], enabled, users)
	return nil
}

func writeBasicAuthUsers(out io.Writer, app string, enabled bool, users []string) {
	switch {
	case !enabled && len(users) == 0:
		say(out, "\n  Basic auth for %s: off\n\n", app)
		return
	case !enabled:
		say(out, "\n  Basic auth for %s: off. These stored users can sign in again once it is turned on:\n", app)
		for _, u := range users {
			say(out, "    %s\n", basicauth.Printable(u))
		}
		say(out, "\n")
		return
	case len(users) == 0:
		say(out, "\n  Basic auth for %s: on, no users, so the route refuses every visitor\n\n", app)
		return
	}
	noun := "users"
	if len(users) == 1 {
		noun = "user"
	}
	say(out, "\n  Basic auth for %s: on, %d %s\n", app, len(users), noun)
	for _, u := range users {
		say(out, "    %s\n", basicauth.Printable(u))
	}
	say(out, "\n")
}

func runAppRouteBasicAuthAdd(cmd *cobra.Command, args []string) error {
	app, username := args[0], args[1]
	ns, d, err := newRouteDeployer(cmd, app)
	if err != nil {
		return err
	}
	if err := basicauth.ValidateUsername(username); err != nil {
		return err
	}
	ctx := context.Background()
	current, err := d.Dynamic.Resource(deployer.AppGVR).Namespace(ns).Get(ctx, app, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading app %q: %w", app, err)
	}
	if _, found, _ := unstructured.NestedMap(current.Object, "spec", "route"); !found {
		return fmt.Errorf("app %q has no route to protect. Add one with kip app route set", app)
	}
	if _, _, err := d.BasicAuthUsers(ctx, ns, app); err != nil {
		return err
	}
	password, err := readBasicAuthPassword(promptBasicAuthPassword, term.IsTerminal(int(os.Stdin.Fd())), username) //nolint:gosec // The file descriptor fits in int for the terminal check.
	if err != nil {
		return err
	}
	// The App read before the prompt is the one the operator meant to change.
	replaced, err := d.PutBasicAuthUser(ctx, ns, app, username, password, current.GetUID())
	if err != nil {
		return err
	}
	if replaced {
		fmt.Printf("\n  ✔  Password for %s changed on %s\n", username, app)
	} else {
		fmt.Printf("\n  ✔  %s added to %s\n", username, app)
	}
	enabled, users, err := d.BasicAuthUsers(ctx, ns, app)
	if err != nil {
		fmt.Printf("  !  The change is saved, but listing the users failed: %v\n\n", err)
		return nil
	}
	writeBasicAuthUsers(os.Stdout, app, enabled, users)
	return nil
}

// readBasicAuthPassword asks twice on a terminal to catch password typos.
func readBasicAuthPassword(read func(prompt string) (string, error), interactive bool, username string) (string, error) {
	password, err := read(fmt.Sprintf("  Password for %s: ", username))
	if err != nil {
		return "", fmt.Errorf("reading the password: %w", err)
	}
	if password == "" {
		return "", fmt.Errorf("the password is empty")
	}
	if !interactive {
		return password, nil
	}
	again, err := read("  Repeat the password: ")
	if err != nil {
		return "", fmt.Errorf("reading the password: %w", err)
	}
	if again != password {
		return "", fmt.Errorf("the passwords differ. Nothing was changed")
	}
	return password, nil
}

func runAppRouteBasicAuthRemove(cmd *cobra.Command, args []string) error {
	app := args[0]
	all, _ := cmd.Flags().GetBool("all")
	switch {
	case all && len(args) == 2:
		return fmt.Errorf("pass a username or --all, not both")
	case !all && len(args) == 1:
		return fmt.Errorf("name the user to remove, or pass --all to turn basic auth off")
	}
	ns, d, err := newRouteDeployer(cmd, app)
	if err != nil {
		return err
	}
	ctx := context.Background()
	enabled, users, err := d.BasicAuthUsers(ctx, ns, app)
	unmanaged := errors.Is(err, basicauth.ErrUnmanagedShape)
	if err != nil && (!all || !unmanaged) {
		return err
	}

	if all {
		// The App read before the confirmation is the one the operator meant to change.
		current, err := d.Dynamic.Resource(deployer.AppGVR).Namespace(ns).Get(ctx, app, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("reading app %q: %w", app, err)
		}
		confirmed, _ := cmd.Flags().GetBool("yes")
		if enabled {
			fmt.Printf("\n  Turning basic auth off for %s deletes every user and makes its route public.\n", app)
			if err := confirmTurningBasicAuthOff(os.Stdin, term.IsTerminal(int(os.Stdin.Fd())), confirmed); err != nil { //nolint:gosec // The file descriptor fits in int for the terminal check.
				return err
			}
			confirmed = true
		}
		wasOn, err := d.DisableBasicAuth(ctx, ns, app, confirmed, current.GetUID())
		if errors.Is(err, deployer.ErrBasicAuthTurnedOn) {
			return fmt.Errorf("basic auth for %s was turned on while this command ran, so nothing was changed. Run it again", app)
		}
		if err != nil {
			return err
		}
		switch {
		case wasOn:
			fmt.Printf("  ✔  Basic auth is off for %s\n\n", app)
		case len(users) > 0 || unmanaged:
			fmt.Printf("\n  ✔  Basic auth was already off for %s. Its stored users are deleted\n\n", app)
		default:
			fmt.Printf("\n  Basic auth is already off for %s\n\n", app)
		}
		return nil
	}

	if _, err := d.RemoveBasicAuthUser(ctx, ns, app, args[1]); err != nil {
		return err
	}
	fmt.Printf("\n  ✔  %s removed from %s\n", args[1], app)
	// Read again because basic auth may have changed since the first read.
	enabled, remaining, err := d.BasicAuthUsers(ctx, ns, app)
	if err != nil {
		fmt.Printf("  !  The user is removed, but reading the current state failed: %v\n\n", err)
		return nil
	}
	switch {
	case len(remaining) > 0:
		writeBasicAuthUsers(os.Stdout, app, enabled, remaining)
		return nil
	case enabled:
		fmt.Printf("  !  No users remain, so the route refuses every visitor. Add one with kip app route basic-auth add, or turn basic auth off with --all\n")
	default:
		fmt.Printf("  No users remain. Basic auth is off for %s\n", app)
	}
	fmt.Println()
	return nil
}

func confirmBasicAuthOff(in io.Reader, interactive, yes bool) error {
	if yes {
		return nil
	}
	if !interactive {
		return fmt.Errorf("turning basic auth off makes the route public. Pass --yes to confirm")
	}
	fmt.Print("  Turn it off? [y/N]: ")
	answer, _ := bufio.NewReader(in).ReadString('\n')
	if isYes(answer) {
		return nil
	}
	return fmt.Errorf("basic auth left on")
}
