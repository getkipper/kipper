# Platform Resources

Kipper's cluster runs a small set of system components alongside your apps: Prometheus and Grafana for metrics, Loki for logs, Longhorn for storage, Traefik for ingress, Dex for identity, Zot for the local registry, and the console plus its API. The platform resource layer keeps those components sized appropriately for the box they're running on, and reacts when something runs short of memory.

Use sizing profiles for initial allocations and overrides for individual components.

## Sizing profiles

At install time, `kip install` selects one of five profiles from the node's RAM and CPU count, or uses the profile specified with `--profile`. Each profile maps to a set of memory limits for the system components.

| Profile  | Detected RAM (MiB) | Prometheus | Loki   | What it's for |
|----------|----------|------------|--------|---------------|
| `nano`   | < 6000 | off        | off    | Trying Kipper, prototypes and small projects. Monitoring is off by default to leave memory for apps. |
| `small`  | 6000–7499 | 512 Mi     | 384 Mi | Side projects and small workloads. Monitoring uses tight memory limits. |
| `medium` | 7500–14999 | 1 Gi       | 512 Mi | Higher monitoring limits than the small profile, with capacity for apps depending on workload. |
| `large`  | 15000–29999 | 1 Gi       | 512 Mi | Same limits as medium, more headroom for apps. |
| `xlarge` | ≥ 30000 | 2 Gi       | 1 Gi   | Mature production with many services. |

A new `nano` cluster uses local storage by default. Every `nano` cluster, including clusters upgraded to this version, runs a minimum of one KEDA HTTP interceptor instead of three. See [Start Small with Nano](/en/nano).

These ranges use the RAM value printed by the installer (`MemTotal` from `/proc/meminfo`, divided by 1024). The `medium`, `large` and `xlarge` cutoffs allow a margin below advertised 8, 16 and 32 GB server sizes. Hosts below 6000 MiB get `nano` by default to leave memory for the platform and apps.

The installer estimates platform CPU requests at about 1.1 CPU for `nano`, 1.4 for `small`, and 1.6 for `medium` and larger. It lowers the RAM-based selection until at least 0.5 CPU remains for a default database service. An 8 GB server with 2 vCPUs therefore gets `small`. On a single vCPU, it selects `nano`, the minimum, and warns about insufficient CPU capacity. On the 2 vCPU server, `kip install --profile medium` overrides the selection and triggers a warning about CPU headroom. These are sizing estimates. Actual scheduling also depends on enabled components, overrides, and other workloads.

Actual memory use depends on the enabled components and workload. Check usage after installation and leave capacity for startup, backups, and updates.

## Auto-bump on OOM

If Prometheus or Loki gets killed for running out of memory, Kipper does not wait for you to notice. A controller watching pod events sees the OOMKilled signal, doubles the component's memory limit, and writes the new value to the `PlatformConfig` CR. The reconciler picks the change up, patches the underlying HelmChart, and helm-controller redeploys the pod with the new limit.

A few invariants:

- Each component has a ceiling. Prometheus tops out at 4 Gi, Loki at 2 Gi. If a bump would exceed the ceiling, it stops there and flags the component as `at ceiling` so you know automated help has run out.
- A 10-minute cooldown sits between consecutive bumps on the same component, so a still-failing rollout doesn't burn through the ceiling in seconds.
- The same OOMKilled event never triggers two bumps. Kipper records which OOM event it handled (the container's `FinishedAt` timestamp) so a routine pod status update doesn't look like a fresh OOM and double the limit again.
- The bump never lowers a manual override. If you set Prometheus to 6 Gi yourself and it OOMs, Kipper leaves your value alone and reports the ceiling instead.
- The auto-bump is recorded on the CR's status (`LastBumpAt`, `LastBumpFrom`, `LastBumpTo`, `LastBumpReason`), visible in the Platform section of the console.

## Memory for startup and resync peaks {#components-sized-for-their-peak-not-their-average}

Some components use far more memory for a moment than they do at rest, and the limit has to cover the moment.

`kube-state-metrics` is the clearest case. It keeps every object it watches in memory, and an API server restart makes it re-list all of them at once, so its peak has little to do with the few tens of megabytes it sits at while nothing changes. Kipper gives it a 192 Mi limit against a 32 Mi request for that reason. A limit reserves nothing, so the headroom costs an idle cluster nothing and is there when the cluster needs it.

It is resizable like everything else below, because the peak scales with how many objects a cluster holds:

```bash
kip platform resize kube-state-metrics --memory 384Mi
```

## Manual resizing

You can set a memory limit yourself, either through the Platform page in the console or with `kip platform resize`. The override is stored on the `PlatformConfig` CR and the reconciler applies it to the HelmChart on the next pass.

When an override lowers the limit below the profile’s memory request, Kipper lowers the request to match. This keeps the request within the limit; the component still needs enough memory to start and run.

## Running short of memory

`kip status` and the console dashboard warn when a node has less than 10% of its memory available, and `kip status` also warns when processes on a node keep waiting for memory. The resource controller raises a [node memory pressure](/en/alerts#node-resource-pressure) alert from 80% use. A node with memory this low can stall during a restart or deploy, and the API server and sign-ins stall with it.

You can free memory without reinstalling:

- `kip platform profile set small` keeps monitoring on with lower Prometheus and Loki limits.
- `kip platform profile set nano` turns Prometheus, Grafana, kube-state-metrics, Loki and Promtail off, unless you enabled one of them explicitly. Live logs from `kip app logs -f` keep working, Kipper's own alerts keep reaching Slack, and the storage mode stays as it is. You lose Grafana, stored logs and the console's usage history, and `kip backup drill` and fresh `kip ai install` runs require a profile larger than nano.
- `kip platform disable prometheus` and `kip platform disable loki` turn the same components off while keeping the current profile.
- `kip app update <name> --memory-limit <size>` caps an app that grows large.

## Console

Admins get a Platform link in the sidebar. The page shows the active profile, a card per system component with its current limit and recent bump history, and inline controls to change the limit or disable a component.

When the dashboard's "N OOM-killed pods" warning lists a pod in the `monitoring` namespace, the row is a deep-link to this page so you can see what just happened and react.

## `kip platform`

Same actions, command-line edition:

```bash
kip platform status                          # active profile + per-component state
kip platform resize prometheus --memory 2Gi  # set a manual memory override
kip platform disable loki                    # turn a component off
kip platform enable loki                     # turn it back on
kip platform restart prometheus              # rolling restart
kip platform profile show                    # current profile
kip platform profile set large               # change profile
```

Restart works for the cluster components too (`console`, `console-api`, `dex`, `traefik`).

## Reinstall and upgrade behavior

`kip install` and `kip upgrade` both treat the `PlatformConfig` CR as the source of truth. Re-running install on an existing cluster does not bring back components you disabled, and an upgrade does not downsize Prometheus or Loki to the profile default after you bumped them manually.

What that looks like in practice:

- If you ran `kip platform disable loki` and then re-run `kip install`, the install step for Loki prints "(disabled in PlatformConfig; skipping)" and the HelmChart stays gone.
- If you bumped Prometheus to 3 Gi and then run `kip upgrade`, the upgrade renders the HelmChart with your 3 Gi override, not the medium profile's 1 Gi default.
- `kip install` writes the `PlatformConfig` CR, so a fresh cluster always has one. If `kip upgrade` finds it missing, it stops and asks you to run `kip install` first. That keeps the upgrade from guessing a profile and downsizing Prometheus or Loki by accident.

## Running a central observability stack

If you already have Prometheus, Loki, and Grafana running somewhere centrally and you don't want the per-cluster ones, disable them and claim back roughly 1.5 GB on a `medium`-or-larger profile:

```bash
kip platform disable prometheus
kip platform disable loki
```

The console's Platform page has the same toggle. The HelmCharts are deleted, and helm-controller uninstalls the releases. The next `kip upgrade` leaves them uninstalled as long as the override is in place. Disabling Loki also deletes its log volume and the logs stored on it.

Forwarding metrics and logs from this cluster to your central stack (Prometheus remote-write, Loki client) is a separate feature on the roadmap. For now the supported pattern is "scrape from outside, run thin here."

## Planning capacity {#footprint-in-context}

Profiles set initial allocations. They are a starting point for capacity planning: leave room for applications, storage, backups, and overlapping pods during updates. Monitor actual usage and adjust component limits as the cluster grows.

See [Installation sizing](/en/installation#preflight-checks) for the installer’s minimums and [Resource Management](/en/resource-management) for app resources.

## How it's wired

For the curious:

- `PlatformConfig` is a cluster-scoped CR. There's exactly one, named `platform`. It carries the active profile and per-component overrides.
- `PlatformConfigReconciler` (in `console-api`) watches the CR. On change it patches the relevant HelmCharts' valuesContent and, for enable/disable, creates or deletes the chart entirely.
- `PodOOMReconciler` watches pods in the `monitoring` namespace. On OOMKilled it writes a memory bump to the CR.
- `kip install` picks the profile from `/proc/meminfo` and `nproc` at install time, allowing a margin below advertised RAM capacity and lowering the profile when estimated CPU headroom is insufficient. `--profile` selects a profile explicitly.
