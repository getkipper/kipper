# Authentication

Kipper uses browser-based authentication for both the web console and the CLI. The identity provider is [Dex](https://dexidp.io/), deployed automatically during installation.

## CLI authentication

After installing or importing a cluster, sign in to use its Kubernetes and console APIs:

```bash
kip auth login
```

```
  Logging in to example...

  Opening browser for authentication...
```

Your browser opens the Dex login page. After signing in, you'll see a confirmation page and the terminal shows:

```
  ✔  Authenticated as admin@203-0-113-10.kipper.run
```

### How it works

1. The CLI starts a temporary local HTTP server on `localhost:18741`
2. Your browser opens the cluster's Dex authorization page (for example, `https://dex--mycluster.kipper.run/dex`)
3. You sign in with your Kipper credentials (the same ones you use for the web console)
4. Dex redirects back to the local server with an authorization code
5. The CLI exchanges the code directly with Dex for an ID token and refresh token
6. Tokens are stored in `~/.kip/auth.json` (per cluster)

::: tip
When you set a custom domain with `kip cluster domain`, the Dex URL moves with it (e.g. `dex.kipper.example.com` after moving to `kipper.example.com`). No manual configuration needed.
:::

### Token lifetime

A default Kipper installation configures:

- **ID tokens:** 15 minutes. The CLI refreshes them automatically while its refresh session remains valid.
- **Refresh sessions:** expire after 7 days of inactivity or 30 days in total. Sign in again after expiry.

Administrators can change these values in Kipper's Dex configuration. With [two-factor sign-in](#two-factor-sign-in) on, a refresh session ends after 12 hours. Turning two-factor sign-in on or off replaces any custom refresh limits. `kip 2fa sign-in on` shows your current custom limits before making the change.

Run `kip auth login` again whenever you want a fresh session.

### Check your auth status

```bash
kip auth status
```

```
  Cluster: example
  Email:   admin@203-0-113-10.kipper.run
  Status:  authenticated
```

### Log out

```bash
kip auth logout
```

This removes stored tokens for the current cluster. Other clusters are not affected.

## Console authentication

The web console authenticates through the same Dex instance. When you visit the console URL, you're redirected to the Dex login page. After signing in, a session token is stored in your browser.

## Two-factor sign-in {#two-factor-sign-in}

By default, two-factor sign-in is off. You can require everyone who uses a Kipper password to enter an authenticator app code in both the console and `kip`. Use the same app entry for sign-in and [cluster migrations](/en/migration#two-factor-authentication).

### Turn it on

1. Set up your own device first. Run `kip 2fa bootstrap <your email>` and enter the code in **Console → Settings → Two-factor authentication**.
2. Enable two-factor sign-in with the following command.

```bash
kip 2fa sign-in on
```

The command lists the accounts that have no device yet and asks for confirmation. Everyone who uses a Kipper password must sign in again. Sessions then last 12 hours. Requests that are already authenticated keep working for up to 15 minutes, the lifetime of an ID token. All open Grafana and service UI sessions end.

Only `kip` can change the setting, so a stolen console login cannot switch it off. Because Kipper trusts the email addresses a sign-in provider supplies, you also need a code from your app to add, change, or disable a provider in the console.

### Set up a user

Users without an enrolled device see the setup page after entering their password. An operator issues the code for that page with the following command.

```bash
kip 2fa bootstrap dev@example.com
```

Send the user the setup code and URL printed by the command. The code is valid for 15 minutes and works once.

### Lost device

On the login page, choose **First sign-in or lost device?** and then **I lost my device**. Use a recovery code to set up a replacement device. Replacing or removing a device ends the account's sessions. A console that is still open keeps working for up to 15 minutes.

If you have no recovery codes left, ask an operator to remove the device and issue a new setup code.

```bash
kip 2fa remove dev@example.com
kip 2fa bootstrap dev@example.com
```

If you’re an admin and lose your device, you may also lose access to `kip`. Without a local session, `kip 2fa` commands connect to the server over SSH using the same key selection as [`kip auth reset-password`](#reset-the-admin-password). Pass `--ssh-key <key>` to choose a key or force SSH when a stored session stops working.

### Wrong codes

After 5 incorrect codes in 5 minutes, you must wait until the oldest failure leaves that window. After 20 incorrect codes in 24 hours, you must also wait until the oldest of those failures is 24 hours old. A successful code clears only the 5-minute count. Each sign-in lockout alerts all admins because anyone who reaches the code prompt already knows the password. Confirming a new device clears the lockout immediately. Restarting console-api, for example during an upgrade, also clears it. `kip auth reset-password` preserves the admin's user ID, so the lockout stays in effect.

Codes are checked against the server's clock. If the clock drifts by more than about a minute, even valid codes can fail and repeated attempts can lock accounts. Check the server's time, then restart console-api or wait for the first failure to age out.

Each code works once. If you have just used one to confirm a device or to start a migration, wait for the next one before you sign in. If you sign in to the console and then reuse the same code in `kip` during its 30-second window, the second sign-in fails.

### Single sign-on

Kipper requires a code only for accounts with a Kipper password. If you sign in through GitHub, Google, or another provider, that provider sets the requirements. Enable two-factor authentication there.

While two-factor sign-in is on, Dex renews these sessions itself. If you remove a user at the provider, their existing session can remain active for up to 12 hours.

### Turn it off

```bash
kip 2fa sign-in off
```

Devices remain enrolled, and migrations still require a code. The command also works while console-api is down, when nobody can sign in with a code. If console-api has not completed the change after 90 seconds, `kip` changes the Dex configuration itself. Without a working session, add `--ssh-key <key>`.

If Dex does not start, the command says so and stops. Run it again once Dex is up. Run `kip 2fa sign-in status` to check whether two-factor sign-in is fully disabled.

Wait for any cluster domain change to finish before enabling or disabling two-factor sign-in. If console-api is down, you can still disable it during the change.

Turn sign-in codes off before you roll the cluster back to a release without this feature. An older console-api does not serve the code page, so nobody could sign in. If you forget, run `kip 2fa sign-in off` with the newer version of `kip` to restore access.

## Admin credentials

During `kip install`, an admin account is created automatically. The credentials are displayed once. Save them securely.

### Reset the admin password

If you lose the admin password:

```bash
kip auth reset-password
```

```
  Admin password reset.
  Email:    admin@203-0-113-10.kipper.run
  Password: 5b2bf14ef6525...
```

If your kubeconfig requires a local session and none is available, kip retrieves the server's admin credentials over SSH and keeps them in memory. Pass `--ssh-key <key>` to use SSH explicitly, for example if your session lacks admin rights. SSH recovery logs in as root or as the cluster's SSH user, which needs passwordless sudo.

The SSH key is selected from `--ssh-key`, then `KIP_SSH_KEY`, then the key saved for the cluster. If none is set, kip uses OpenSSH's normal key selection with `~/.ssh/id_ed25519` as a fallback.

The command generates a new password, updates the Dex configuration, prints the credentials, and requests a Dex restart. You can sign in with the new password once Dex restarts.

Credentials are printed before Dex restarts. If the restart fails, the command reports the error, and the new password takes effect the next time Dex starts.
