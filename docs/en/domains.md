---
title: 'Custom domains and automatic Let''s Encrypt SSL'
description: 'Point your own domain at an app, have a Let''s Encrypt certificate issued and renewed for you, and diagnose the DNS that usually holds it up.'
---

# Domains & SSL

Every Kipper cluster gets automatic HTTPS, both on free kipper.run subdomains and custom domains.

## Free kipper.run subdomains

When you run `kip install`, Kipper registers a free subdomain based on your server's IP address:

```
203-0-113-10.kipper.run
```

Apps deployed to the cluster get subdomains automatically:

```
hello--203-0-113-10.kipper.run
api--203-0-113-10.kipper.run
console--203-0-113-10.kipper.run
```

All subdomains are single-level to work with the wildcard TLS certificate. App and service names are joined to the cluster name with a double dash, and cluster names themselves can never contain a double dash, so every URL maps to exactly one cluster.

### Choosing your own name

The address-derived name puts your server's IP in every URL the cluster serves, so anyone you send a link to can read it. Pick your own name instead by passing it to `--domain` at install time:

```bash
kip install --host 203.0.113.10 --domain lab.kipper.run
```

```
  Registering subdomain...
  ✔  Subdomain assigned: lab.kipper.run
```

`--domain` takes either kind of name. Anything ending in `.kipper.run` is a name Kipper registers for you on the shared gateway; anything else is a domain whose DNS you run yourself, and you point it at your server (see [custom domains](#custom-console-domain) below).

The name has to be one DNS label, 1 to 63 characters, lowercase letters, digits and hyphens. Names that read as Kipper's own (`console`, `login`, `status`, `docs` and similar) are reserved, and a name spelling an IP address can only be registered by that address. Anything already taken is refused before the install touches your server, so you can try another name straight away.

Your apps still hang off the cluster name with a double dash:

```
todo-app--lab.kipper.run
console--lab.kipper.run
```

The cluster name `lab` forms the shared suffix for these app URLs. For a hostname such as `todo-app.example.com`, configure a custom app domain.

### Changing the name later

`kip cluster domain` moves an existing cluster to a different name, kipper.run or custom:

```bash
kip cluster domain lab.kipper.run
```

The old hosts keep serving until the cutover, and everyone signs in again once it completes, because the move takes the login issuer with it.

After you move to a custom domain, Kipper keeps renewing the old kipper.run name while any Ingress host still uses it, including app routes. Once checks have found no matching hosts for at least a day, renewal pauses and the name follows the [expiry timetable](#subdomain-expiry). This check uses configured hosts, regardless of traffic. Restarting the console API or failing to read the cluster state resets the one-day grace period. While renewal is paused, Kipper checks hourly and resumes renewal if a matching host returns.

### How it works

```mermaid
sequenceDiagram
    participant Browser
    participant DNS
    participant Gateway
    participant Cluster

    Browser->>DNS: hello--203-0-113-10.kipper.run?
    DNS->>Browser: 203.0.113.20 (gateway)
    Browser->>Gateway: HTTPS request
    Gateway->>Gateway: Lookup "203-0-113-10" in registry
    Gateway->>Cluster: Proxy to 203.0.113.10
    Cluster->>Gateway: Response from nginx pod
    Gateway->>Browser: Response
```

A wildcard DNS record (`*.kipper.run`) points all subdomains to the Kipper Gateway. The gateway looks up the cluster IP from its registry and reverse-proxies the request. TLS is terminated at the gateway using a Let's Encrypt wildcard certificate.

### When the gateway can't reach your cluster

If the gateway can't get a response from your cluster, it returns a short error page when the request's `Accept` header includes `text/html`, as it typically does in a browser. Otherwise, it returns one line of text, as it typically does for a command-line client. The page explains the failure so you know where to look:

| Status | Page says | Usual cause |
|---|---|---|
| 504 | This site isn't answering | The server is off, or a firewall drops connections to port 443, so the connection or its TLS handshake timed out. |
| 502 | This site can't be reached right now | The server refused the connection, often while it restarts or before Traefik is listening. |
| 502 | This site isn't ready yet | The cluster presented a certificate the gateway doesn't accept. This usually clears within a few minutes of a restart, once Traefik has loaded the cluster's certificate. |
| 502 | Something went wrong reaching this site | Anything else, such as the cluster closing the connection before it answered. |

Start with `kip doctor` in each case. It reads cluster diagnostics over SSH, so it can still diagnose problems when the Kubernetes API rejects your login, which can happen while Traefik serves a fallback certificate. The page also links to a GitHub issue form, prefilled with the error status, kind, time, and a fixed explanation and reproduction step. The link keeps the site's address and the visitor's address private. With proof enforcement enabled, a name that has not proven control, or whose proof has lapsed, still returns 404 without this error page, so the gateway never confirms that an unproven name is registered.

### What the gateway records

The gateway stores what it needs to route and to check who holds a name: each registered name, the address of its cluster, the name's management token, its certificate fingerprints, and the state of its proof of control. It logs each registration with the name and address, each release with the name, and a refused registration with the name once that name has passed validation. An unknown name sent in a proof request is logged quoted and cut to 63 characters.

It keeps no access log, so it does not record which pages are requested, who visits them, or what your apps send back. Error logs are the exception. A request that fails at the gateway can leave an error line, and that line can include the visitor's address and browser, the requested URL and headers, or part of what your cluster sent back.

The kipper.run gateway keeps all of these logs in its host's journal, which deletes entries once they are about 30 days old. The [gateway operating guide](https://github.com/getkipper/kipper/blob/main/gateway/OPERATING.md#logs-and-retention) shows the configuration, so you can set up the same limit if you run a gateway of your own.

TLS for `*.kipper.run` ends at the gateway, which decrypts each request and forwards it over a separate HTTPS connection to your cluster. Apart from the error lines above, the gateway keeps no copy of that traffic. To route traffic straight to your server instead, install with a domain of your own, `kip install --domain yourdomain.com`, and point its DNS records at the server. Your cluster then serves its own certificates.

### Subdomain expiry

A free subdomain keeps its place on the gateway for as long as its cluster keeps proving it holds it, and a live cluster does that without being asked: the console API heartbeats once a day, and each beat renews a proof of control good for seven days. A few missed beats during an outage therefore change nothing. Once the proof lapses the gateway stops routing the name at all and answers 404, which is about a week after a cluster is switched off. Its apps stop answering the moment the server does, of course; what changes at the week is that the name itself goes dark. The registration lasts longer again, and lapses after 30 days without contact.

The name is not handed to anyone else at that point. It stays reserved for you for a further 90 days, and only your cluster's own gateway credential can bring it back, so a cluster that was off for a season finds its name waiting. Re-registering means re-running `kip install`, which is heavier than it sounds: see [re-running install](/en/installation#re-running-install) for what it costs on a cluster with console-created users.

After those 90 days the name is free for anyone to register. This matters most if you chose your own name and published it, because links, bookmarks and sign-in URLs pointing at `lab.kipper.run` will reach whoever registers it next, over a valid certificate, with nothing for a visitor to notice. Keeping the cluster in normal use is what avoids all of this. If you are retiring a cluster whose name you published, move the links before the reservation runs out.

`kip cluster uninstall` is different: it frees the name straight away. The hold exists for the cluster that went quiet without anyone deciding to stop, where a name disappearing would be an accident. An uninstall is a decision, and the command deletes the credential that would reclaim the name anyway, so holding it would lock the name away from you as well as from everyone else. It also means you can rebuild a server under the same name whenever you like. If you published links under a name you are giving up, move them before you uninstall rather than after.

Reimaging the server from your provider's control panel is the case to think about, because it never runs that command. Two copies of the credential exist: one on the cluster, which the wipe destroys, and one in the `~/.kip/config.yaml` of the machine that ran the install, written when the name was first claimed. Keep that machine's config and a fresh install on the same server renews the same name. Lose both, by installing from a different machine or by clearing the local entry, and the name stays registered to a cluster that no longer exists, with nothing able to release it until the timetable above runs out. Running `kip cluster uninstall <name>` before you rebuild avoids the question entirely.

## Custom console domain

Replace the auto-generated console URL with your own domain:

```bash
kip cluster domain kipper.example.com --yes
```

```
  Domain change to kipper.example.com

    From:  console--203-0-113-10.kipper.run
           console-api--203-0-113-10.kipper.run
           dex--203-0-113-10.kipper.run
    To:    console.kipper.example.com
           console-api.kipper.example.com
           dex.kipper.example.com

  The old hosts keep serving until the cutover. The cutover moves the OIDC
  issuer, so every open session has to sign in again once it completes.
  Point DNS for the new hosts at this server before continuing.

  ...  Requested kipper.example.com; bringing up the new hosts alongside the old ones
  ...  Serving old and new hosts
  ...  New hosts up; ready to cut over
  ...  Verifying the new hosts answer with a valid certificate
  ✔  New hosts reachable
  ...  Approved; cutting over
  ...  Moving the login issuer to the new hosts
  ...  Verifying the new issuer in-cluster
  ...  Removing the old hosts

  ✔  Cutover complete. Serving kipper.example.com
      Anyone with an open session signs in again on the new hosts.

  Repaired local config for production:
    Domain           = kipper.example.com
    ConsoleDomain    = console.kipper.example.com (default)
    ConsoleAPIDomain = console-api.kipper.example.com (default)
    DexDomain        = dex.kipper.example.com (default)
```

Without `--yes`, the command shows the same plan and asks `Proceed? [y/N]:` before changing anything. The final block is kip refreshing `~/.kip/config.yaml` to match the cluster's new identity.

The change runs as a no-lockout transition driven by the cluster. The new hosts come up alongside the old ones, kip verifies from outside that they answer with a valid certificate, and only then does it approve the single cutover that moves the login issuer. If anything fails to verify, the cluster reverts to the previous identity on its own and the old hosts keep serving.

Point DNS for the new hosts (`console.`, `console-api.`, `dex.` under your domain) at the server before running the command. Any per-service host overrides from an earlier change are cleared by a new move; the hosts kip prints in the plan are exactly what the cluster will serve.

### If your cluster uses SSO

The cutover moves the Dex issuer, so each SSO provider's allowed callback URL must be updated first. kip stops, prints the new callback URL, and waits. Update every provider, then re-run with `--ack-sso-callbacks`. The acknowledgment is recorded for that specific move: a later domain change asks again.

### Recovering and rolling back

```bash
kip cluster domain --sync       # finish an interrupted change
kip cluster domain --rollback   # return to the previous domain
kip cluster domain --repair     # rewrite ~/.kip/config.yaml from the cluster
```

- `--sync` resumes whatever change is in flight, or, on a cluster that already converged, finishes anything an interrupted run left behind: releasing the old kipper.run subdomain and refreshing your local config.
- `--rollback` returns to the previous serving identity recorded at the last change. It runs as a normal cutover in the opposite direction, with the same checks, so sessions sign in again on the old hosts once it completes.
- `--repair` refreshes the local cluster entry and kubeconfig from the cluster's identity record. Use it after switching machines or when local connection settings have drifted.

See [Configuration: Custom console domain](/en/configuration#custom-console-domain) for more details.

## Custom app domains

Apps can use custom domains instead of kipper.run subdomains. Set a route with a custom host in the web console's **Route** panel, or via the API.

With a custom domain, traffic goes directly to your server (bypassing the gateway) and cert-manager issues a Let's Encrypt certificate automatically.

::: tip
Point your domain's A record to the server's IP before configuring it. cert-manager needs DNS to resolve to issue the TLS certificate. If the hostname was covered by another record before, for example a wildcard pointing at an old server, expect issuance to start only after the old record's TTL has expired from resolver caches.
:::

### Redirect domains

A route can carry extra hostnames that answer with a permanent redirect (301) to its main hostname, preserving the path and query string. This covers `www.example.com` redirecting to `example.com`, the other direction if you prefer the `www` form as your main hostname, and old domains after a rename.

Add them in the web console's **Route** panel under **Redirect domains**, or in `kipper.yaml`:

```yaml
apiVersion: kipper.run/v1alpha1
kind: App
metadata:
  name: shop
spec:
  image: registry.example.com/shop:1.4.0
  port: 3000
  route:
    host: example.com
    redirectFrom:
      - www.example.com
```

Or from the CLI. On an app that already exists this is a configuration change, not a deployment, and
nothing restarts. The route's Ingress and middlewares are rebuilt in place:

```bash
kip app update shop --redirect-from www.example.com
```

The flag replaces the list rather than adding to it, so a second redirect domain means passing both
hostnames. Pass the flag with no value to remove them all.

::: warning If you apply this project from a manifest, add the redirects to it
`kip apply` replaces an app's whole spec, so the next apply of a `kipper.yaml` that does not mention
`redirectFrom` removes the redirect domains, the same as for any other field you leave out. Either
add them to the manifest, or run `kip export --project <project> --environment <env> -o <file>`
afterwards, which captures the live state including the redirects.
:::

You can also set the list when creating the app:

```bash
kip app deploy --name shop --image registry.git.example.com/shop:latest --port 3000 \
  --redirect-from www.example.com
```

A request to `https://www.example.com/checkout?step=2` then answers `301 Moved Permanently` with `Location: https://example.com/checkout?step=2`.

Each redirect domain needs its own DNS record: create an A record for it at your DNS provider, pointing at the same server IP as the main hostname. cert-manager then issues a separate certificate for it, so a redirect domain whose DNS is still missing delays only its own certificate and never the main hostname's.

Redirect domains follow the same ownership rules as route hostnames: the first project to use a hostname owns it, and a hostname another project already uses is skipped and reported in the app's status. The same applies within a project, because a hostname one of your other apps serves would have its traffic captured by the redirect. kipper.run subdomains cannot be used as redirect domains, and a route supports up to 10 redirect domains.

### DNS verification

After saving a route, the console reports one of these states next to the URL:

- **Green tick, "resolves to this cluster".** Every address the hostname resolves to is an IPv4 address of one of the cluster's ingress nodes. DNS setup is complete, and the certificate will follow.
- **Amber warning, "resolves to this cluster and also to X".** At least one record points at the cluster, and another A or AAAA record points elsewhere, often to a registrar's parking page. Browsers and Let's Encrypt may connect to that address instead. Kipper serves IPv4 only, so every AAAA record is treated as an extra address. The panel lists every address the hostname resolves to. Delete the records pointing to the extra addresses named in the warning.
- **Amber warning, "does not resolve".** There's no DNS record for the hostname yet. The panel shows the IP your A record needs to point at, with a copy button.
- **Red warning, "resolves to X".** There is a DNS record but it points elsewhere. The panel shows the current IP and the IP it should point to.
- **Green tick, "Free kipper.run subdomain".** The route is on `*.kipper.run`, served by the shared kipper.run gateway. No DNS to set up.
- **Green tick, "Covered by your wildcard A record".** The route is a subdomain of your cluster's domain (the value you passed to `kip install --domain`). The wildcard A record you set at install time covers every new app subdomain automatically. A "Verify wildcard anyway" link runs the lookup if you want to sanity-check.

After you change your DNS at the registrar, click the refresh icon to re-check. There's no background polling, so the indicator only updates when you ask it to.

## SSL certificates

All SSL certificates are managed automatically:

- **kipper.run subdomains:** wildcard certificate on the gateway, renewed by Caddy
- **Custom domains:** per-domain certificate on the cluster, issued and renewed by cert-manager
- **No manual certificate management required**

## Troubleshooting certificates

### Browser shows "insecure" or "TRAEFIK DEFAULT CERT"

If you see a certificate warning with `TRAEFIK DEFAULT CERT` as the common name, it means cert-manager hasn't issued a proper Let's Encrypt certificate yet. The most common cause is an invalid ACME registration email.

**Check if this is the problem:**

```bash
kip cert email
```

If the email shows something like `admin@kipper.local`, that's the issue. Let's Encrypt rejects emails on non-public domains.

**Fix it:**

```bash
kip cert email you@yourdomain.com
```

This updates the email, re-registers with Let's Encrypt, and triggers renewal for any stuck certificates. Give it a minute or two, then reload the page.

::: tip
When you install with `kip install --domain yourdomain.com`, the email defaults to `admin@yourdomain.com`. If you install without `--domain`, it falls back to `admin@kipper.local` which Let's Encrypt will reject. Always set a real email.
:::

### Certificates stuck in "Issuing" state

If the email is valid but certificates are still not ready, check the certificate status:

```bash
kip cert list
```

The table covers both platform hosts and app routes. A certificate that is not
ready includes cert-manager's reason and message, so you can see what is holding
up issuance without dropping to kubectl.

Common causes:

- **DNS not pointing to the server yet.** cert-manager uses HTTP-01 challenges, so the domain must resolve to your server's IP. Check with `dig yourdomain.com`.
- **An extra DNS record still points elsewhere.** A registrar's parking or forwarding service often leaves its own A record next to yours, or an AAAA record. Visitors may connect to any of the returned addresses, and Let's Encrypt tries IPv6 first when an AAAA record exists. The console's DNS check names the extra addresses. Because Kipper serves IPv4 only, `dig yourdomain.com A` must return only your server's IPv4 addresses, and `dig yourdomain.com AAAA` must return no addresses.
- **Stale DNS caches after a recent record change.** If you created or changed the A record within the last hour, public resolvers can keep serving the previous answer until the record's TTL expires. This bites hardest when a wildcard record (`*.example.com`) already points at another server: resolvers keep synthesizing the wildcard's IP for your new hostname until their cache expires. cert-manager's pre-flight self-check then reaches the wrong server, and the challenge status shows a misleading `wrong status code '404', expected '200'` or a connection error against an IP that is not your cluster. Your own machine may already see the new record while the resolvers cert-manager uses do not. Compare `dig yourdomain.com @1.1.1.1` and `dig yourdomain.com @8.8.8.8` with what you expect. Nothing is broken. Issuance retries automatically and completes once the caches expire.
- **Ports 80/443 blocked.** Let's Encrypt needs to reach your server on port 80 to verify ownership.
- **An order that never finishes.** If a challenge failed because DNS pointed to the wrong server, the certificate can sit in "Issuing" long after DNS is fixed. Once `dig` shows the right addresses, run `kip cert retry yourdomain.com` to start a new order.
- **Rate limiting.** Let's Encrypt has rate limits. If you've issued too many certificates for the same domain recently, you'll need to wait. Check the cert-manager logs: `kubectl logs -n cert-manager -l app=cert-manager`.

A plain-HTTP request to any app on the cluster always answers `301 Moved Permanently`, including requests for `/.well-known/acme-challenge/` paths. That redirect comes from Traefik's HTTP entrypoint, which sends everything to HTTPS before any route is matched. It does not interfere with issuance: Let's Encrypt and cert-manager's self-check both follow the redirect, and the challenge is served on the HTTPS side. A `301` on a challenge URL is normal, so treat it as a sign the request reached the cluster rather than evidence the challenge route is broken.
