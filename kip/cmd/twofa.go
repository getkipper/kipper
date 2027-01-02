package cmd

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/getkipper/kipper/controller/pkg/signinfactor"
	"github.com/getkipper/kipper/controller/pkg/twofa"
	"github.com/getkipper/kipper/controller/pkg/uisessions"
	"github.com/getkipper/kipper/kip/internal/clusteridentity"
)

var twofaCmd = &cobra.Command{
	Use:   "2fa",
	Short: "Manage two-factor authentication for console users",
}

var twofaBootstrapCmd = &cobra.Command{
	Use:   "bootstrap [email]",
	Short: "Issue a one-time 2FA enrollment code for a console user",
	Long: `Issue a one-time code so a console user can set up two-factor authentication.
If two-factor sign-in is on, the user enters the code on the setup page
linked from the login page. Otherwise, they enter it in Console → Settings
→ Two-factor authentication. They then scan the QR code and confirm.

Only operators with kubeconfig access to the cluster can issue the required code.
A stolen console login alone cannot authorize an attacker's device.

The code is valid for 15 minutes and single-use. Issuing a new code for
the same email replaces any unused one.

If a user loses their phone and has no recovery codes, a host operator can
restore access with these commands.
  kip 2fa remove admin@example.com
  kip 2fa bootstrap admin@example.com
The user can then enroll a replacement device with the new code.

Example:
  kip 2fa bootstrap admin@example.com`,
	Args: cobra.ExactArgs(1),
	RunE: runTwofaBootstrap,
}

var twofaRemoveCmd = &cobra.Command{
	Use:   "remove [email]",
	Short: "Remove a console user's 2FA factor",
	Long: `Deletes the user's enrolled 2FA factor, leaving the account unenrolled.
Re-enrollment requires a fresh bootstrap code, and the new factor waits
out the full eligibility period before it can authorize a migration. If the
cluster asks for a code at sign-in, the user's sessions end as well.

This is the host-level recovery path for a lost phone when no recovery
codes are left. Without a working session of your own, the command connects
to the server over SSH.

Example:
  kip 2fa remove admin@example.com`,
	Args: cobra.ExactArgs(1),
	RunE: runTwofaRemove,
}

func init() {
	twofaCmd.AddCommand(twofaBootstrapCmd)
	twofaCmd.AddCommand(twofaRemoveCmd)
	twofaSignInOnCmd.Flags().BoolVar(&twofaSignInAssumeYes, "yes", false, "skip the confirmation prompt")
	twofaSignInCmd.AddCommand(twofaSignInOnCmd, twofaSignInOffCmd, twofaSignInStatusCmd)
	twofaCmd.AddCommand(twofaSignInCmd)
	twofaCmd.PersistentFlags().String("ssh-key", "", "private key for connecting over SSH instead of with your session")
	rootCmd.AddCommand(twofaCmd)
}

func runTwofaBootstrap(cmd *cobra.Command, args []string) error {
	email := args[0]

	cs, dyn, err := twofaClients(cmd)
	if err != nil {
		return err
	}

	code, err := twofa.NewCode()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	secret := twofa.BuildSecret(email, code, time.Now())
	secrets := cs.CoreV1().Secrets(twofa.Namespace)
	if _, err := secrets.Create(ctx, secret, metav1.CreateOptions{}); err != nil {
		if !errors.IsAlreadyExists(err) {
			return fmt.Errorf("storing enrollment code: %w", err)
		}
		existing, getErr := secrets.Get(ctx, secret.Name, metav1.GetOptions{})
		if getErr != nil {
			return fmt.Errorf("replacing enrollment code: %w", getErr)
		}
		existing.Data = secret.Data
		existing.Labels = secret.Labels
		if _, updateErr := secrets.Update(ctx, existing, metav1.UpdateOptions{}); updateErr != nil {
			return fmt.Errorf("replacing enrollment code: %w", updateErr)
		}
	}

	fmt.Printf("  ✔  Enrollment code for %s\n\n", email)
	fmt.Printf("     %s\n\n", code)
	fmt.Printf("  Valid for %d minutes, single-use.\n", int(twofa.BootstrapTTL.Minutes()))
	setupPage, err := signInSetupPage(ctx, clusteridentity.New(dyn))
	if err != nil {
		return err
	}
	if setupPage != "" {
		fmt.Printf("  Enter the code at %s along with the account's password.\n", setupPage)
		return nil
	}
	fmt.Println("  Enter it in Console → Settings → Two-factor authentication to enroll.")
	return nil
}

func runTwofaRemove(cmd *cobra.Command, args []string) error {
	email := args[0]

	cs, dyn, err := twofaClients(cmd)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return removeDevice(ctx, cmd.OutOrStdout(), cs, dyn, email)
}

// removeDevice also revokes local Dex and service UI sessions when two-factor
// sign-in is enabled so the old device holder cannot keep a session.
func removeDevice(ctx context.Context, out io.Writer, cs kubernetes.Interface, dyn dynamic.Interface, email string) error {
	subject, err := localSubject(ctx, cs, email)
	if err != nil {
		return err
	}
	removed, err := twofa.RemoveFactors(ctx, cs, email, subject)
	if err != nil {
		return err
	}
	signInAsks := subject != "" && asksForCodes(ctx, cs)
	if signInAsks {
		err := (&signinfactor.Store{Client: dyn}).EndSessionsOf(ctx, subject)
		if err == nil {
			err = uisessions.DeleteFor(ctx, cs, uisessions.Namespace, subject)
		}
		if err != nil {
			return fmt.Errorf("%w\n\n  The device was removed. Some sessions for %s may still be open. Run the command again", err, email)
		}
	}
	if removed == 0 && signInAsks {
		return fmt.Errorf("no 2FA factor found for %s. Sessions that were still open are ended", email)
	}
	if removed == 0 {
		return fmt.Errorf("no 2FA factor found for %s", email)
	}
	_, _ = fmt.Fprintf(out, "  ✔  Removed the 2FA factor of %s\n", email)
	if signInAsks {
		_, _ = fmt.Fprintln(out, "  The user's sessions have ended. An open console may keep working for up to 15 minutes.")
	}
	_, _ = fmt.Fprintln(out, "  Re-enrollment needs a fresh code: kip 2fa bootstrap "+email)
	return nil
}
