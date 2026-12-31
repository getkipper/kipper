# Alerts

Kipper shows important cluster events in the console, including failed backups, crash loops, OOM kills, and resource changes. You can also configure Kipper to send alerts to Slack or by email.

## The bell icon

The bell icon in the sidebar shows a badge with the number of unread alerts. Click it to open the alerts panel, which lists the most recent 50 alerts sorted newest first.

Each alert shows:

- **Severity:** critical (red), warning (yellow), or info (green)
- **App and namespace:** which workload triggered the alert
- **Action:** what happened (memory doubled, CPU increased, stuck pod deleted)
- **Reason:** why the action was taken (OOM kill detected, usage at 92%)
- **Timestamp:** when the event occurred

## What triggers alerts

Alerts come from the resource controller. Failure alerts (crash loops, read-only
volumes, unready nodes, failed jobs, stalled rollouts, failed backups), node memory pressure and
the autoscaling warnings run whether the controller is in auto or expert mode,
because an operator needs to know about those either way. The alerts about resource changes below only appear in auto mode, since
expert mode makes no such changes.

### Resource adjustments

The controller checks CPU and memory usage every 60 seconds. High usage must exceed 80% throughout the current observation window, which holds up to three checks. A fresh window needs one reading for an app or function, or two for a service. Decreases require usage below 20% for three consecutive checks and at least two replicas. Resource-change alerts show the current and recommended values.

For a resource with user bounds, the controller adjusts only the request within that range. A proposal that resolves to the current allocation produces no resize alert, so an idle app at its floor stays quiet. See [Your own CPU and memory values](/en/resource-management#your-own-values).

### OOM kills

For automatically sized memory, an out-of-memory (OOM) kill triggers a recommendation to double memory, subject to the [OOM cap](/en/resource-management#oom-memory-cap), and a critical alert. Recovery starts on the first detection, without waiting for usage readings.

For user-set or [held memory](/en/resource-management#held-values), Kipper preserves the limit and raises a critical **OOMKilled at your limit** alert. You decide whether to increase it.

### Stuck pods

If a pod remains in `ContainerCreating` state for more than 5 minutes, the controller deletes it (allowing Kubernetes to recreate it) and creates a warning alert.

### Stalled rollouts

When a rollout exceeds its Kubernetes progress deadline, the controller raises a warning alert with the available diagnostic details. These may identify a scheduling problem, a quota limit, or pods that have not become ready. See [When a rollout waits](/en/deploying-apps#when-a-rollout-waits) for troubleshooting steps. The alert repeats at most once every 30 minutes, and an all-clear follows once the rollout finishes.

### Node resource pressure

When a node's memory use stays at or above 80% of its allocatable memory for 15 minutes, the controller generates an alert that names the node. The alert is a warning below 90% and critical at 90% or higher. Memory use is the node's working set from metrics-server, which the kubelet also uses to calculate available memory for pod evictions. It covers k3s itself, system components, and the kernel's active page cache along with your apps. Each node is checked independently. The 15-minute wait matches the node-exporter alert rules. It tolerates gaps of up to 5 minutes in metrics-server readings, matching Prometheus’s default lookback period. A longer gap restarts the wait if it was incomplete at the last reading. Alerts already due or sent retain their state across gaps. After a warning, the first rise to critical triggers another alert immediately. Reminders repeat at most every 4 hours while usage is at or above 80%. Memory falling below 75% ends the episode, so a later rise alerts again. The alert runs in both auto and expert mode. In auto mode, when pod metrics are available, it also names up to three Kipper workloads using the most memory across the cluster.

### Nodes that are down

When a node is not Ready, or is fenced, the controller raises a critical alert on its next check and repeats it at most once every 30 minutes while the node stays down. When the node hosts Kipper services with a single-node Longhorn volume, the alert names each service, the nodes that hold a current copy of its data, and the command `kip node fence <node>` to run once you know the node is down for good. The copy locations are left out when Longhorn's replicas cannot be read. The alert for a fenced node names `kip node add` to rejoin it and `kip node remove <node> --force` to remove it. See [When a node dies](/en/worker-nodes#when-a-node-dies).

Kipper sends an all-clear when the affected node is Ready again. Only cluster admins can see node alerts in the console.

### Backups

Kipper checks Velero backups every 5 minutes. Only cluster admins can see the following backup alerts in the console.

| Alert | Severity | When |
| --- | --- | --- |
| **backup failed** | critical | The latest finished backup for a schedule failed, or a manual backup failed. |
| **backup partially failed** | warning | Velero saved the backup, but some data may be missing. |
| **backup overdue** | critical | A daily or more frequent schedule last ran more than two days ago, or a weekly schedule last ran more than two weeks ago. |
| **backup never ran** | critical | The schedule has no recorded run since creation and is older than two days (daily or more frequent) or two weeks (weekly). |

For a failed or partially failed backup, the alert includes the backup name. Run `kip backup describe <name>` to see what went wrong.

Kipper checks each schedule’s latest finished backup by start time and alerts once for each new failure it detects. If the schedule stays unhealthy without a new failure, Kipper sends a daily reminder. It sends an all-clear when a later backup completes successfully and the schedule is back on track.

Kipper reports a failed or partially failed manual backup once if it finished within the last 24 hours. It skips paused schedules and all backup alerts on clusters with read-only backup storage, such as recovery installations. If Kipper cannot read Velero backups, it logs the error and checks again 5 minutes later.

### Failed jobs

Kipper raises one warning when a managed job run fails permanently. Each later failed run gets its own warning.

### Faulted dump volumes

For services with [consistent backups](/en/backups#consistent-database-dumps), the controller raises a **dump volume faulted** warning if Longhorn reports the fault for 10 minutes. The warning includes the command to replace the dump volume. A node reboot faults Longhorn volumes until their copies are back, which usually takes a few minutes, so faults that clear sooner raise no warning. After a console-api restart, the 10-minute wait starts again from the first check because the service may still report a fault that has since cleared. Consistent dumps fail while the dump volume is faulted, and the database pod cannot start again until the dump volume is replaced. The warning fires once per fault and can fire for a new fault after the dump volume has recovered or been replaced. After a console-api restart, the controller uses the 50 stored alerts to avoid repeating warnings for faults already reported.

### Autoscaling

For an app with [autoscaling](/en/deploying-apps#autoscaling), two situations raise a warning:

- **autoscaling at maximum:** the app runs its maximum number of pods and the autoscaler reports that the maximum stops it from adding more (`ScalingLimited` with reason `TooManyReplicas`). The warning fires once per episode and again only after the app has dropped below its maximum. If the load is expected to last, raise the maximum, or the request of each metric the autoscaler tracks, which the warning names. The app's [Traffic and scaling](/en/deploying-apps#traffic-and-scaling) charts help you compare traffic, resource use and scaling around the warning.
- **autoscaling not ready:** the App's `AutoscalingReady` condition is False. The alert names the reason and the message, for example an invalid policy or an autoscaler that could not be written. It fires once per reason, and again after the condition has returned to True or been removed.

Container restarts, such as those after a node reboot, can cause CPU spikes that trigger scaling. For 10 minutes after the latest detected container restart, scale changes appear only in the resource log and new at-maximum warnings are deferred. After the hold expires, the warning becomes eligible if the app is still at its maximum and the autoscaler still requests more pods. New pods created by scaling out do not trigger this hold.

An ordinary scale out or scale in is recorded as an info alert and in the capacity panel's **Scaling activity**. Scale changes are recorded in auto mode. When the controller first sees an autoscaler, for example after a console-api restart, a scale within the last three minutes is recorded as a scale from the minimum, unless the resource log already holds it. After a console-api restart, a warning whose alert is still among the stored 50 is not repeated. The exception is an at-maximum limit that lifted and returned while the app stayed at its maximum, which can be reported once more after a restart.

### Default profile application

When a new app has no resource requests configured, the controller applies profile defaults and creates an informational alert recording which profile was used.

### Crash loops

A crash-looping container generates hourly warnings for six hours, then a critical alert and daily reminders. This keeps recurring failures visible while preserving space in the 50-alert history.

After ten minutes of healthy running, the episode closes. An escalated episode also produces an all-clear alert.

Kipper suppresses crash-loop and stuck-rollout alerts for [stopped apps](/en/deploying-apps#stopping-and-starting-an-app) and resets their crash-loop history. After the app starts again, any new crash loop begins a fresh episode.

### Read-only volumes

When a container with a writable persistent volume fails, Kipper checks its previous logs for read-only filesystem errors. A matching message produces a critical `ReadOnlyFilesystem` alert containing the log evidence and mounted volumes.

The message identifies a write failure, but may not identify which filesystem failed. Check the affected mount before recreating the pod. See [Recovering a read-only volume](#recovering-a-read-only-volume).

## All-clear messages {#all-clear}

Kipper sends one informational all-clear when an escalated crash loop ends, a stalled rollout finishes, a node recovers, or a backup schedule returns to normal. The action ends in “resolved,” as in **rollout stuck resolved** or **backup problem resolved**. Only problems that triggered an alert get an all-clear. Kipper skips the all-clear if you stop or delete the app.

## After a console-api restart

At startup, the controller reads up to 50 stored alerts to avoid repeating reports about nodes, rollouts, jobs, and backups. It can still send an all-clear for a backup schedule with an open alert. For nodes and rollouts, it restores open alerts from the last 24 hours.

If a job or backup failed while console-api was down, the controller can still alert you if Kubernetes retains the record and the failure meets the criteria above. Failed builds are eligible for removal after an hour and one-off jobs after a day.

When the store is full, Kipper treats job and backup failures older than the oldest stored alert as already reported. If the original alert has dropped out of the store, Kipper skips its all-clear. For an unhealthy backup schedule, the next reminder may come up to a day after the restart.

## Where alerts go

Kipper sends alerts to Slack if you configure a webhook. Otherwise, it emails cluster admins if you configure SMTP and at least one admin has an email address. Without a delivery channel, only people who check the console bell see alerts. `kip install` prints a note at the end if it detects neither a Slack webhook nor an SMTP host.

The console’s **Settings** page and `kip status` show whether alerts go to Slack, to email, or only to the bell.

```
$ kip status

  Alerts:
    ⚠  not leaving this cluster
       Alerts are stored in the console bell and delivered nowhere. Add a
       Slack webhook or SMTP server under Settings in the console.
```

Configure a channel under **Settings** in the console. See
[Configuration](/en/configuration#slack-notifications) for the Slack setup.

### When a delivery fails

For temporary failures, Kipper retries a Slack post or email up to three times, waiting 5, 15, and 45 seconds between attempts. If Slack requests a longer delay, Kipper waits up to 2 minutes. It stops posting the rest of the batch to Slack if the requested delay exceeds 2 minutes or Slack keeps requesting delays without a successful post.

Once retries run out, Kipper tries each subsequent alert once until delivery succeeds. For email, this limit applies separately to each admin address. Without a confirmed SMTP fallback, each new batch of Slack posts starts with the full retry schedule.

Kipper skips retries for permanent rejections, such as a deleted webhook, and treats redirects as rejections. If Slack or the mail server may have received a message without confirming it, Kipper skips retries to avoid duplicates.

If a Slack post fails and SMTP is configured, Kipper emails the alert to the cluster admins. If Slack received the message without confirming it, you may see it in both places.

Kipper can queue about 200 alerts for a slow channel, including the batch in progress. It accepts the entire batch that reaches the limit. Until space opens up, new alerts appear only in the bell. Alerts still waiting when console-api stops also remain in the bell only.

If the last delivery through the configured channel failed, **Settings** and `kip status` show the recorded failure.

```
  Alerts:
    ⚠  the last delivery to Slack failed at 2026-10-21T12:00:00Z
       the webhook returned status 404
       The alert was emailed to the cluster admins instead.
```

The message disappears after a successful delivery through that channel or when you change its settings. A successful Slack test also clears a Slack failure.

## Dismissing alerts

Click **Dismiss** in the alerts panel to mark all current alerts as read. The unread count on the bell icon resets to zero. Dismiss is per-user, so each team member has their own read/unread state.

Dismissed alerts remain in the panel’s history. New alerts increase the unread count again.

## Storage

Alerts are stored in a Kubernetes ConfigMap (`kipper-alerts` in the `kipper-system` namespace). The system retains the most recent 50 alerts, automatically discarding older ones. No external database is required.

## Recovering a read-only volume

A Longhorn volume holds an iSCSI session between the node and the pod serving the
volume's data. When that session drops, the block device underneath the mounted
filesystem fails, and ext4 answers by remounting the filesystem read-only.

The pod does not notice until it writes. A database then dies on its first write,
gets restarted by Kubernetes into the same read-only mount, and dies again. Every
signal reads as an ordinary crash loop: the volume is attached, the pod is
scheduled, and the container's own log is the only place that says why.

**Restarting the container does not fix it.** The mount belongs to the pod, so
kubelet has to detach and re-attach the volume, and that only happens when the
pod is recreated:

```bash
kip service restart <name>
```

The volume's data is untouched. The pod is recreated and its volume reattached.

To confirm what is happening first:

```bash
kip service list           # Shows crash-looping services and their restart counts.
kip status
```

`kip status` reads mounts over SSH on the cluster host and every recorded
worker and names any node it could not check. The alert above runs in the
cluster and sees pods on every node.

### What causes the session to drop

The common trigger is a security update. Debian's needrestart restarts daemons
holding a patched library, and restarting `iscsid` takes every Longhorn session
on the node with it.

Kipper’s protection covers restarts initiated by needrestart. An upgrade of the open-iscsi package can restart `iscsid` through its own package script, so plan storage-related package upgrades carefully.

Kipper writes `/etc/needrestart/conf.d/50-kipper-storage.conf` during
`kip install` and `kip node add` to stop that, leaving `iscsid`,
`systemd-networkd` and `systemd-resolved` for you to restart at a time you
choose. A node added by an older `kip` does not have the file. Repair every
recorded node, or one node by address:

```bash
kip node repair-host
kip node repair-host --host <address>
```

The same command configures the [NFS client](/en/shared-storage#shared-volumes) for shared volumes, [early image cleanup](/en/worker-nodes#data-and-availability), [orderly shutdown](/en/cli-reference#orderly-shutdown), and the cryptsetup tools and `dm_crypt` kernel module that Longhorn needs for encrypted volumes. On Ubuntu and Debian, it installs `cryptsetup-bin` and `dmsetup`, which leave the initramfs unchanged. On Rocky Linux, AlmaLinux and CentOS Stream, it installs `cryptsetup`. It loads `dm_crypt` and lists it in `/etc/modules-load.d/kipper-storage.conf` so it loads again at boot. The command stops if a node cannot load the module.

The command compares the start time of k3s on the server or k3s-agent on a worker with the modification times of the kubelet configuration files for image cleanup and shutdown. It restarts the service if it started at or before the last change or if its start time is unreadable. Existing pods continue to run. On the server, the Kubernetes API pauses until k3s is ready. If the restart fails, the command stops and names the node. Rerunning the command retries the restart if the active service still meets either condition.

On Rocky Linux, AlmaLinux and CentOS Stream, Kipper enables `iscsid` and reads pending restarts from `dnf needs-restarting`. The needrestart drop-in applies only to Ubuntu and Debian. The NFS client, image cleanup, shutdown, and encrypted-volume settings apply on every supported distribution. Kipper records the version of the applied host settings on each Kubernetes node object. `kip status` names nodes whose record is missing, outdated or from a replaced machine and recommends `kip node repair-host` to fix them. Schedule `iscsi-initiator-utils` updates during planned downtime because package scripts may restart `iscsid` and disrupt mounted volumes.

`kip status` reports services that still need a restart to load updated libraries:

```
  Pending restarts:
    ⚠  storage services awaiting restart: iscsid.service
       These services need a restart to load updated libraries.
       Restarting them can disrupt Longhorn volumes. Schedule downtime
       and reboot with 'kip node reboot' instead of restarting these
       services directly.
```

Apply the updates during planned downtime with [`kip node reboot`](/en/cli-reference#kip-node-reboot).
Restarting `iscsid` on its own can disconnect mounted Longhorn volumes.
