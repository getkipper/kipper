---
title: 'Back up a Kubernetes cluster to S3 and restore it'
description: 'Daily and on-demand backups of resources and volumes with Velero, kept on the cluster or in an S3-compatible bucket, and restored into any namespace.'
---

# Backup & Restore

Kipper includes automatic backup and restore powered by [Velero](https://velero.io). The default daily schedule backs up user resources and persistent volume data, with the namespace exclusions described below.

There are two storage modes:

- **In-cluster MinIO (the default on Longhorn clusters).** Zero configuration, no external account required. Backups live on Longhorn-backed storage on the same host as the cluster.
- **External S3-compatible storage** (AWS S3, Cloudflare R2, self-hosted MinIO, B2, Wasabi, Spaces). Backups live off-cluster and survive a `kip cluster uninstall` or a host failure.

To rebuild a cluster after losing its server, follow [Recover a lost server](/en/recovery).

For any cluster that holds data you cannot afford to lose, configure external storage at install time. See [External backup storage](/en/installation#external-backup-storage) on the installation page for the flags.

A cluster with [local storage](/en/nano) runs Velero only after you configure external storage, because a backup on the same disk would be lost if the disk failed. Until then, `kip backup` and the console's Backups page explain that backups are not configured, and `kip node reboot` reboots without its usual backup. To add external storage later, run `kip install` again with `--backup-storage-bucket` and its related flags. Read [Re-running install](/en/installation#re-running-install) first, because a re-run resets users created in the console.

## Automatic backups

A daily backup runs at 3:00 AM and is retained for 7 days. This is configured during `kip install` and runs automatically.

```bash
kip backup schedules
```

```
  NAME                      SCHEDULE        STATUS       LAST BACKUP
  velero-daily-apps         0 3 * * *       Enabled      2026-03-18T03:00:00Z
  velero-weekly-system      0 4 * * 0       Enabled      2026-03-15T04:00:00Z
```

Kipper raises an [alert](/en/alerts#backups) when a backup fails or a schedule stops running.

## Manual backups

### Back up everything (user namespaces)

```bash
kip backup create
```

This skips the system namespaces (`kube-system`, `kube-public`, `kube-node-lease`, `traefik`, `longhorn-system`, `keda`, `monitoring`, `velero`), the restore drill's namespace (`kipper-restore-drill`), and the build namespace (`kipper-builds`), and captures everything else. The daily schedule uses the same exclusion. Excluding `velero` prevents the backup from capturing the MinIO volume that stores its own output.

### Back up the system namespaces too

```bash
kip backup create everything --include-system
```

Use this when your recovery plan requires system resources. It also captures every cluster-wide object, such as ClusterIssuers and ClusterRoles. Review the storage warning above before including Velero’s own namespace.

On a cluster with [volume encryption](/en/security#volume-encryption), the Secret that holds the volume key stays out of these backups, and so do Longhorn's share-manager pods. Create these backups with a version of kip that includes the `kip cluster volume-encryption` command, because older versions include those pods. A cluster installed or upgraded by that version rejects backups that could include `longhorn-system` unless they exclude those pods. This also guards against backups created by older kip versions. Velero's own account is exempt so that scheduled backups keep working, which means a Velero schedule you create yourself must exclude the pods too. [`kip status` and `kip doctor`](/en/cli-reference#kip-doctor) warn about schedules missing this exclusion.

Even here, cert-manager's transient issuance objects (CertificateRequests, Orders, Challenges) stay out of the backup. cert-manager recreates them on demand, and restoring stale issuance state can interfere with renewal.

Every backup also excludes Dex's signing keys and sessions to prevent anyone from using backed-up keys or sessions to create or renew console sessions. Console accounts, OAuth clients and sign-in connectors remain included, along with connector client secrets. Restores exclude keys and sessions even from backups taken before this exclusion was introduced. Restoring into a running cluster preserves its current keys and sessions, so users stay signed in.

A restore preserves existing objects, including the cluster's current Dex configuration and user list. On a new cluster, only accounts created during installation can sign in. Accounts and connectors from the backup are not applied.

### Back up a specific project

```bash
kip backup create --project blog --environment test
```

### Back up with a custom name

```bash
kip backup create pre-migration --project blog
```

### List backups

```bash
kip backup list
```

```
  NAME                                STATUS       NAMESPACES           CREATED           DUMPS
  velero-daily-apps-20260318030000    Completed    all except system    2026-03-18 03:00  complete (2)
  pre-migration                       Completed    blog-test            2026-03-18 14:30  complete (1)
  manual-20260318-153000              Completed    all except system    2026-03-18 15:30  -
```

`all except system` means the system-namespace exclusion was applied. `all` means `--include-system` was passed, so no namespace was skipped. A namespace name means the backup was scoped via `--project`. DUMPS reports the status of [consistent database dumps](#consistent-database-dumps) and counts their volumes: `pending` while the backup runs, `complete (n)` when the backup completed, all recorded dump volumes were copied, and hook attempts were recorded without failures. `failed` means the backup, a hook or a volume copy failed, or hook attempts are missing. `-` means validation failed or a completed backup has no dump records or hook failures. `unknown` means a failed backup has neither dump records nor hook failures, or kip cannot read the volume copy records.

### Delete a backup

```bash
kip backup delete manual-20260318-153000
```

Velero deletes the backup's data in the backup storage, the records of restores made from it, and then the backup. Until it has finished, `kip backup list` shows the backup as `Deleting`. A backup also stays in `Deleting` when the deletion fails, for example because the storage could not be reached. Velero can also refuse a request before it starts, and then the backup keeps its earlier phase. In both cases, run `kip backup delete` again to see Velero's error and retry the deletion. If Velero restarted during the deletion, run `kip backup delete <name> --retry` to replace the unfinished request. Velero does not resume interrupted deletions.

kip refuses to submit a deletion request when Velero is stopped, as during a backup storage move or a repository key reset, or when the backup's storage is read-only, as it is on recovery installs. kip asks for confirmation before deleting. Pass `--yes` to skip the question.

A new backup, including one waiting in Velero's queue, holds no data, so kip deletes it directly. If Velero is about to start the backup or is already running it, wait until it completes or fails before deleting it.

Delete backups of the [AI bundle](/en/ai) with `kip ai backup delete`, which removes the bundle's paired backups together.

### Consistent database dumps {#consistent-database-dumps}

A volume backup copies a running database's files, so restoring it requires crash recovery. By default, new Postgres and MySQL services also include a consistent dump of every user database in each backup. Before Velero copies the volumes, a hook in the database container writes the dumps to a separate volume the same size as the data volume. A second hook removes the dumps after Velero copies both volumes.

For Postgres, the hook dumps the roles and takes a separate snapshot of each database. It uses the same snapshot for the database dump and the row count of each table. A manifest alongside the dumps lists each database, its dump size, SHA-256 checksum, and `pg_dump` exit code. It ends with `complete true` when all dump and row-count sessions succeed.

For MySQL, the hook runs one `mysqldump` for all user databases, so they share a single snapshot. It excludes the system schemas `mysql`, `sys`, `performance_schema`, and `information_schema`, including any tables you created in them. The dump includes views, routines, triggers and events. The hook saves a list of database defaults, tables, and other objects alongside the dump. The manifest lists the databases and the SHA-256 checksums of both files. MySQL cannot share a snapshot between two sessions without blocking writes, so its dumps have no row counts. Database accounts are not part of the dump.

A MySQL dump fails in any of the following cases.

- A user database contains a table that uses an engine other than InnoDB. The snapshot covers only InnoDB tables.
- The hook detects a new, changed, or dropped database, table, view, routine, trigger, or event by comparing inventories before and after the dump. Inserts, updates, and deletes are safe, but `TRUNCATE` counts as a schema change. Run migrations outside the backup window. The comparison can miss changes reversed before the dump ends. An `ALTER TABLE` may also wait for the dump to finish. Later queries on that table can queue behind it. By default, MySQL drops an event after its last run, so apps that schedule work with one-time events can cause dumps to fail.
- A view refers to a table or column that no longer exists.
- A database name contains a single or double quotation mark, a backslash, a line break, or a tab.

Loading a MySQL dump from its SQL file can change some values without warning.

- `FLOAT` columns are written with six significant digits, so 16777216 becomes 16777200. Use `DOUBLE` for more precision or `DECIMAL` for exact decimal values.
- Stored generated columns are computed again during the load, in UTC. A column such as `DATE(ts)` for a `TIMESTAMP` can therefore change.
- If an `ENUM` includes the empty string, the dump cannot distinguish it from an invalid `ENUM` value. If a `SET` contains several members including the empty string, the dump omits the empty member.

The volume copy keeps each value as MySQL stored it, so use it if your tables depend on any of these values. Velero copies the volume after the dump while the app keeps writing, so rows can differ between the two. If both must hold the same data, pause writes for the whole backup.

If a dump fails, Velero continues with the volume backup and marks the whole backup `PartiallyFailed`, even if only one of many services is affected. `kip backup list` shows `failed` in the DUMPS column for that backup. To find the cause, check Velero's logs. For example, this command shows hook errors for `mydb` from the last 24 hours.

```bash
kubectl logs -n velero deployment/velero --since=24h | grep 'hookContainer=mydb ' | grep 'stderr: '
```

If the logs omit the cause, as can happen when the Postgres dump volume is too full, run `kip backup drill <namespace> --backup <name> --allow-partial`. The drill reports the reason recorded in the failed dump's manifest and continues checking other services. On the `nano` profile, `kip service restore-dump mydb --to <empty service> --backup <name> --allow-partial` also reports the recorded reason. If the dump process was killed or the hook timed out, the manifest may lack a reason.

If a dump fails every night, fix it promptly. Drills, dump restores, and account imports require a `Completed` backup unless you pass `--allow-partial`. On a cluster with backups configured, moving a service to Longhorn also requires a `Completed` backup. If you can't fix the cause, turn off dumps for that service.

For services with consistent dumps enabled, Kipper defers automatic CPU and memory changes during a backup to avoid restarting the database. This applies for up to six hours after the backup starts. If the database was killed because it ran out of memory, Kipper can still increase memory within your limits and the project's quota.

Before starting the dump, the hook checks once that the dump volume has room for the data directory. It excludes the Postgres write-ahead log or the MySQL redo and binary logs from the estimate. Insufficient free space on the dump volume can show `failed` even for a healthy database. Increasing the service's storage expands both volumes when the storage class supports expansion. When the dump and data volumes share a filesystem, as local volumes do, the check also reserves 2 GiB or 10% of its capacity, whichever is larger. A database whose name contains a line break or a tab makes the dump fail, because the manifest cannot record it.

Enable or disable consistent dumps for an existing service. Changing the setting restarts the database once:

```bash
kip service update mydb --consistent-backups
kip service update mydb --consistent-backups=false
kip service add postgres --name mydb --consistent-backups=false   # Create a service with consistent dumps disabled.
```

For a Postgres or MySQL service declared in `kipper.yaml`, set `consistentBackups: true` to enable consistent dumps. Omitting this field from the service's manifest entry disables consistent dumps when the manifest is applied. If the field is currently set, `kip apply` lists it as a field to be cleared and requires `--force` to proceed. Each Postgres database uses a consistent snapshot. Postgres databases are dumped sequentially, so their snapshots represent different points in time. Each service stores its current set of dumps on its own dump volume and removes the previous set before starting a new one.

The dump volume always keeps one copy, regardless of how many copies the service has, because the next backup writes its contents again. If the disk holding that copy fails, Longhorn reports the dump volume as faulted. Consistent dumps then fail, and the database pod cannot start again until the dump volume is replaced. A running pod continues running until it restarts. Kipper watches Longhorn's volumes and raises a [warning alert](/en/alerts#faulted-dump-volumes) when Longhorn reports the fault. If the watch is unavailable, Kipper checks every minute. You decide when to delete the dump volume. `kip service info` shows a warning with the command that replaces it:

```bash
kip service recreate-dump mydb
```

kip checks that Longhorn reports the dump volume as faulted and that the dump volume, StatefulSet and any existing pod belong to the service. It also checks that the service is not moving to Longhorn and that no backup of the namespace or restore into it is still running, because restarting the pod would interrupt that work. It refuses if it cannot read the backup and restore status. It asks for confirmation, then repeats all these checks before deleting the dump volume and restarting the database pod. `--yes` skips only the confirmation prompt. The controller creates a new, empty dump volume. The data volume is left unchanged. If the data volume is faulted too, kip says so, because the pod still cannot start afterwards. See [When a node dies](/en/maintenance#when-a-node-dies).

## Restoring from a backup

### Restore to the same namespace

```bash
kip backup restore pre-migration
```

### Restore to a different namespace

Useful for testing a restore without affecting the live environment:

```bash
kip backup restore pre-migration --namespace-mapping blog-test:blog-restored
```

This restores only `blog-test` into `blog-restored`. If you also pass `--namespace`, it must match the source namespace (`blog-test`).

The copy excludes the source's Ingresses because they would claim the live app's hostnames. It also excludes cert-manager Certificates because they would keep renewing certificates for those hostnames. Pass `--include-ingresses` to restore both. The copy's Secrets and connection settings retain references to the source environment's services, so check them before allowing the copy to connect.

### Test a restore with a drill

A drill tests whether services from the latest completed backup can be restored in a separate namespace while keeping the live environment running:

```bash
kip backup drill blog-prod
```

It restores the database and other service pods of `blog-prod`, with their volumes and credentials, into `kipper-restore-drill` from the latest completed backup that covers `blog-prod`. The files of the namespace's shared volumes and project shared storage are restored through their holder pods. App pods, Deployments, Jobs, CronJobs and Ingresses are excluded to avoid starting applications that could connect to the live database or claim live hostnames. Before restoring anything, kip creates a NetworkPolicy that allows traffic between drill pods and outgoing queries to the cluster's DNS. Enforcement requires a NetworkPolicy controller. k3s runs one unless started with `--disable-network-policy`. Kubernetes still allows traffic between a pod and its node.

Before the restore starts, kip estimates the storage the drill needs, on Longhorn or on local disks. It multiplies each selected volume's current size by its storage class's copy count, capped by the eligible nodes on this cluster and with a minimum of one copy, then adds the results. A local volume counts once. A backup taken before volumes were added, removed or resized restores different sizes, so the estimate is a guide.

kip then checks that every PVC-backed volume of the restored services and holder pods has a completed volume restore, reports each shared volume as `files restored`, waits for each service to become ready, and counts rows in its user tables with `count(*)`. For Postgres, it checks all connectable, non-template databases and includes the database and schema in each table name. For MySQL, it checks tables outside the system schemas and includes the database in each table name. Direct counts remain useful after crash recovery resets Postgres statistics during startup of a restored volume. Other service types are reported as restored without a row check.

A dump that started before the backup likely came from an earlier backup. It fails the drill unless the backup is `Completed` and the dump started at most ten minutes early. This allowance accounts for clock differences between nodes.

When a restored Postgres service carries a consistent dump, kip also tests the logical restore. It checks that the manifest marks the dump as complete and that each dump matches its recorded SHA-256 checksum. It then restores each database's dump into a scratch database inside the drill namespace and compares the exact per-table row counts with the counts recorded from the dump's snapshot. A dump that is incomplete, altered or restores with different counts fails the drill. When the backup contains no consistent dump, kip says that it checked only the volume copy. For a test restore, kip estimates the free space needed on the restored data volume by starting with the larger of the database's size and the dump file's recorded size for the copy. It adds the same amount for the write-ahead log the restore produces, capped at twice Postgres's `max_wal_size` when that setting is readable. It then adds 64 MiB. When available space is below this estimate, kip still verifies the dump's checksum and checks that its table of contents is readable. It reports that the restore was skipped and how much space it needed, and the other checks determine the drill's result. Skipping restores that exceed the available space estimate helps prevent them from filling the volume and stopping Postgres in the drill. The estimate is not a guarantee, so a database with unusually large indexes can still run out of space during the test restore. If both sizes are unavailable or kip cannot read the available space, it attempts the restore.

For MySQL, kip pauses the event scheduler before counting rows in the restored volume copy. It waits up to a minute for running events to finish. The service check fails if an event is still running then or if Performance Schema is off or missing thread records, since kip cannot reliably detect running events in that case. If the scheduler was disabled at startup, kip skips this step.

kip checks services one at a time after the entire restore finishes. In a large namespace, events may run in the restored copy for minutes or longer before kip reaches it. They can change the row counts without affecting the dump that kip loads next.

If the backup includes a MySQL dump, the drill checks the manifest and both file checksums. It replaces only the listed databases in the drill copy, leaving databases found only in the volume copy intact. It verifies the recorded database defaults and checks for every recorded table, view, routine, trigger, and event. Only one-time events and recurring events with an end date can be missing, and only if they lack `ON COMPLETION PRESERVE`. With `--keep`, the drill copy retains the loaded data. Restarting that copy restores the scheduler's configured setting, which defaults to on.

The drill's volumes keep their storage class, so a volume with two copies asks for two in the drill too. When Longhorn cannot place every copy, kip warns that the volume has fewer copies than configured. That is harmless for the drill's scratch copy.

The drill's copy of each service needs enough resources on a node. If kip observes a restored pod staying unschedulable for two minutes, for example because the node has no CPU or memory available, kip stops waiting, reports the scheduler's reason and leaves the restore running.

If Longhorn reports a scheduling failure with zero placed copies of a restored volume for two minutes, kip stops waiting, reports Longhorn's reason and leaves the restore running. For example, the disks may lack enough free space for the volume's size. One placed copy is enough because a drill accepts a volume with fewer copies than configured.

In either case, resolve the scheduling error or end the restore with `kip backup restore --cancel <restore>` (see [Cancel a stuck restore](#cancel-a-stuck-restore)). Then remove the namespace with `kip backup drill <namespace> --clean`. `kip service restore-dump` behaves the same way.

kip refuses a drill on a cluster with the `nano` profile. Running a second copy of every service in the namespace exceeds a small server's memory capacity. To check one Postgres or MySQL service's backup on a `nano` cluster, restore its database dump with `kip service restore-dump`. The limit will be lifted once drills run reliably on small servers.

Finally, kip prints the backup's name and completion time and requests deletion of the drill namespace unless `--keep` is set.

| Flag | Default | Description |
|---|---|---|
| `--backup` | the latest completed backup that covers the namespace | Backup to restore |
| `--allow-partial` | `false` | Also accept a `PartiallyFailed` backup |
| `--keep` | `false` | Keep the drill namespace for inspection |
| `--clean` | `false` | Only delete a drill namespace left by `--keep` or an interrupted drill, after waiting for any drill restore still running |

Record each drill's date and result with your compliance records because kip does not retain them. The drill namespace is excluded from the schedules and from `kip backup create` by default. A backup made with `--include-system` can include a retained drill.

If you interrupt a drill without `--keep`, kip requests deletion of the drill namespace if its restore has already finished or is absent. If the restore is still running or its state cannot be checked, kip leaves the namespace and tells you to run `kip backup drill <namespace> --clean` later.

### Restore a database dump into a new service {#restore-a-postgres-dump-into-a-new-service}

A volume restore brings a database back as it was on disk. To recover a database from its consistent dump, restore the dump into a new, empty service of the same type in the same namespace:

```bash
kip service add postgres --name mydb-restored
kip service restore-dump mydb --to mydb-restored
```

For MySQL, create the target with `kip service add mysql --name mydb-restored` and run the same restore command. See [Restore a MySQL dump](#restore-a-mysql-dump) for the differences.

kip restores only `mydb` from the backup into the isolated drill namespace. This includes its pod, credentials, TLS objects, and data and dump volumes. The restore excludes the namespace's other services and their volumes, so the node needs space for `mydb-restored`'s volumes and a temporary copy of `mydb`'s data and dump volumes. The data volume is included because Velero restores a volume's files through the pod that mounted it, and the database pod mounts both the data and dump volumes.

The restored copy's database container requests only 1m CPU and 1 MiB of memory and keeps the limits recorded in the backup. These smaller requests help the copy fit alongside the source and target, although scheduling still depends on the node's available capacity. The database still needs memory to run and can use up to those limits. A Velero resource modifier in the `velero` namespace sets these requests. Velero also adds a `restore-wait` init container to the pod, and Kipper configures it to request 10m CPU and 16 MiB of memory. A cluster installed with an earlier release gets this setting with a full `kip upgrade`. Kipper preserves an operator's restore helper settings if their ConfigMap has a different name from Kipper's `fs-restore-action-config`. Cleanup removes the modifier before requesting deletion of the drill namespace.

kip waits up to four hours for Velero to finish the restore, including the volumes. The dump then passes through the machine running kip. For a large database, run the command on a machine with a fast connection to the cluster.

kip checks the dump manifest and every dump's SHA-256 checksum before writing to the target. As in a drill, kip rejects dumps that started before the backup, allowing up to ten minutes of clock skew only for `Completed` backups. Each Postgres database is then streamed through the Kubernetes API into `mydb-restored` in one transaction, so a dump that fails to load or arrives truncated leaves that database empty. If the connection to the target drops during a load, kip cannot tell whether that transaction committed and says so. After each successful load, kip checks the checksum of the streamed file again in case the restored copy changed after the first check. The per-table row counts must match the counts recorded with the dump. Resource tuning is paused for the target during the restore.

At the end, kip requests deletion of the drill namespace if the Velero restore has finished or is absent. If the restore is still running or its state cannot be checked, kip leaves the namespace and prints cleanup instructions. If a restore fails partway through, the target may already contain data. Retry with a new, empty service under a different name.

For Postgres, the target must have no user tables in any connectable, non-template database. kip checks this before the restore starts and again immediately before the first load. If an app bound to the target creates tables between these checks, kip refuses the restore to protect those tables. A new Postgres service that requires TLS starts only once its certificate is issued. Until then, kip explains that the restore must wait for the certificate. Roles and grants are not restored. The target's user owns every restored object. Bound apps connect as that user, so they can access the restored data.

kip lists the restored databases at the end. Reconnect each app to its previous database with `kip service bind mydb-restored <app> --database <name>`. Without `--database`, the app connects to `app`, which may be empty.

Use `--backup` to choose a specific backup instead of the default, the latest completed backup covering the namespace. When selecting a backup automatically, kip warns if it skips a newer `PartiallyFailed` backup. This can happen if another service's dump failed. Pass `--allow-partial` to use the newer backup. kip still requires complete volumes and an intact dump for `mydb`. `--project` and `--environment` select the namespace. Drills and dump restores share the drill namespace, so only one can run at a time.

#### Restore a MySQL dump {#restore-a-mysql-dump}

- Create the target with the same MySQL version as the source, for example `--version 8.0`. A newer major version may reject older table definitions. kip detects this only when the load fails.
- Run the restore outside the backup schedule. A backup that starts during the load can be marked `Completed` even if both the dump and the volume copy contain only part of the target's data. After the restore, take a new backup before relying on backups of the target.
- All user databases in the target must be empty, with no tables, views, routines, triggers or events. kip checks this twice, as for Postgres. Both checks and the post-load comparison skip MySQL's system schemas. If another client creates a table with the same name after the second check, the load stops at that table and preserves its rows. Wait until the restore finishes before binding apps.
- MySQL cannot roll back a load. If the load fails, retry with a new, empty service under a different name. Before deleting the failed target, check that no other client has written to it. `kip service delete` keeps the failed target's volume. A service with the old name cannot start until you remove that volume. Adding `--delete-data` permanently deletes it.
- After the load, kip checks that every recorded user database has its original default character set and collation. It also checks for every recorded table, view, routine, trigger, and event. By default, MySQL drops one-time events and recurring events with an end date when their schedules end. Unless the event specifies `ON COMPLETION PRESERVE`, kip reports its absence and continues. Any extra table, view, routine, trigger, or event in a user database fails the restore. Keep other clients off the target until the restore finishes because kip cannot detect changes to rows.
- kip pauses MySQL's event scheduler until the checks pass. It then resumes the scheduler if it was on before the restore. If it was off, perhaps because of an earlier failed attempt, kip warns you and leaves it off. The restore stops before loading any data if an event is still running after a minute or if Performance Schema is off or missing thread records, preventing kip from reliably detecting running events. If the scheduler was disabled at startup, kip skips the wait and the Performance Schema check. Review scheduled events before restoring alongside a service that is still running.
- If the event scheduler is back on after the object checks, kip marks the restore as failed because events may have changed rows. A MySQL restart can turn the scheduler back on.
- Database accounts and grants are not restored. When you run `kip service bind` with `--database`, kip grants the app's MySQL user access to the named database. If a view, routine, trigger or event runs as an account that the target lacks, kip names the account. The object fails until you create the account and grant it access.
- The dump is not written to the target's binary log.
- If a table uses a custom tablespace, create that tablespace on the target before restoring.
- To load a very large value, allow about 15 times its size in memory in addition to MySQL's usual 500 MB. The default of `1Gi` is enough for values up to about 20 MB. For larger ones, increase `--memory` when creating the target.

### Restore projects

Backups also include Kipper's cluster-wide objects: projects, their resource adjustments, the platform configuration and the cluster identity. Restores exclude these by default. To restore projects and their resource adjustments, run:

```bash
kip backup restore pre-migration --cluster-resources
```

`--cluster-resources` restores projects and their resource adjustments. By default, Velero skips existing objects, preserving live project settings. This flag cannot be combined with `--namespace-mapping`. The platform configuration and cluster identity are always excluded from restores because each cluster creates its own during installation.

### Copies after a restore

A restored volume keeps the storage class it was backed up with, and so the number of copies that class keeps. On a cluster with fewer nodes that can hold copies, Longhorn reports the volume degraded until enough nodes are available, and `kip status` lists it under copies that need attention. The volume's files are complete either way.

### Restore progress and credentials

`kip backup restore` waits up to four hours for Velero to finish and reports phase changes as it polls. Press Ctrl-C to stop waiting. The restore continues in the cluster.

After a `Completed` or `PartiallyFailed` restore, kip checks restored service credentials Secrets. Those with no live owner need to be re-attached to their matching service. On a terminal, kip lists the affected services and asks for confirmation. Confirm only if nobody else could write Secrets in those projects during the restore, since repair relies on labels that those writers could also set.

The published environment of an app, function or job and a MongoDB service's shell configuration can also be restored without an owner. Kipper re-attaches these automatically, without prompting, when their identity labels match the workload or service and their contents match exactly what it would write.

For an unattended restore, pass `--repair-credentials` only if nobody else could write Secrets in those projects during the restore. If you decline or run without a terminal and omit the flag, kip shows how to repair the credentials later with `kip service credentials --repair`.

After checking credentials, kip returns an error for a `PartiallyFailed` restore even if credential repair succeeds. The exception is when skipped volumes in `kipper-system` account for all restore errors. For example, a new cluster already runs its own registry, so skipping only its volume counts as success.

### Volume data and app images after a restore

Velero writes files to a volume through a restored pod. If the app is already running, Kubernetes may remove the extra pod before Velero can start writing. Kipper requests cancellation after about a minute if the pod is gone. For an app volume, kip names the skipped volume and reports an error. The existing data stays in place. To recover the backed-up files, restore a copy with `--namespace-mapping`.

Apps built from Git use images from the cluster's own registry. On a new cluster, those images may be missing. After a successful restore, kip starts a build from the current state of the app's branch when a pod reports that the image is missing. If the restore is incomplete, the app is stopped, or kip can't determine whether the image is available within 90 seconds, kip shows how to rebuild it manually.

### Jobs after a restore

Kipper preserves the recorded outcome of a restored one-off job and skips rerunning it. If the backup has no recorded outcome, Kipper shows `not started` because the job may have run after the backup. To run it, delete and recreate it.

If the destination cluster runs Kipper v0.48.0 or earlier, run `kip upgrade` before restoring. Those versions rerun one-off jobs when the backup has no recorded outcome.

Scheduled jobs resume at their next scheduled time.

By default, restores exclude Kubernetes batch Jobs and their pods, including pods of running jobs. When the restore includes pods, Kipper filters out every object with the `batch.kubernetes.io/job-name` label, regardless of resource type. Explicitly listing `jobs` or `jobs.batch` in `--resources` disables both exclusions, so failed or unfinished batch Jobs may run again.

### Operator access list after a restore

A restore that recreates the `kipper-access` ConfigMap in `kipper-system` can bring back an older [operator access list](/en/security#operator-access) than the nodes enforce. kip then refuses access changes and `kip node add` to avoid reopening prefixes the newer list revoked. Run `kip cluster access apply --accept-older-record` to see what the record would admit again on each node and apply it. Once that apply succeeds, `allow` and `revoke` work from the restored list again. To keep the newer list instead, restore the record from a backup of `kipper-system` taken after that list was applied.

### Cancel a stuck restore

Velero works on one restore at a time. A restore stuck in `InProgress`, for example while waiting for a volume restore that never finishes, holds up every restore and drill behind it. A drill lists the names of restores ahead of it in the queue. Cancel a restore by name:

```bash
kip backup restore --cancel restore-manual-20261019-090000-090611
```

kip asks Velero's node agent to cancel the restore's unfinished volume restores, which usually lets the restore end as `PartiallyFailed`. If it is still `InProgress` after five minutes, kip restarts the Velero server, which marks `InProgress` restores `Failed` when it starts. A restart also fails backups and other restores that are `InProgress`. Unless you pass `--force`, kip blocks the restart and lists their names. A backup that starts after this check can still be affected by the restart.

kip reports success only once the restore has ended and none of its volume restores is still running. The Restore object is retained as a record of what happened. Objects and volume data restored before cancellation remain in place and may be incomplete, so remove a drill's namespace afterwards with `kip backup drill <namespace> --clean`.

This command cannot cancel restic volume restores or restores that use CSI data movement.

### Partially failed backups

`kip doctor` and `kip status` warn when the newest finished backup of a schedule partially failed, and fail when it failed. `kip backup describe <name>` shows why:

```bash
kip backup describe velero-daily-apps-20260318030000
```

It prints the backup's status, error and warning counts when either is non-zero, available start, completion and expiry times, and item counts when Velero reports a total. It also shows each recorded file-system volume backup, including Velero's message for failed volumes, and the error and warning messages Velero recorded. Velero stores those messages with the backup, so kip asks Velero for a short-lived download link and fetches them from your machine. This works with AWS S3 or another external store reachable from your machine. In-cluster MinIO is reachable only within the cluster. If kip cannot fetch the messages, it reports the problem and prints the remaining details.

`kip backup restore` requires `--allow-partial` to restore a backup marked `PartiallyFailed`, because restored data or resources may be incomplete. Choose a `Completed` backup when possible. If you proceed with `--allow-partial`, kip warns about missing data and lists volumes with failed or canceled backups when those details are available.

### CPU and memory after a restore

A restore recovers resource settings and their field ownership. User-set CPU and memory values therefore remain user settings. If ownership cannot be restored for an App value, Kipper holds it unchanged until you confirm it or enable automatic sizing. See [Values Kipper cannot attribute](/en/resource-management#held-values).

Resource tuning records are excluded from backups. After a restore, Kipper creates new records from the current workload allocation, collects fresh usage readings and starts without the previous OOM cooldown or pending recommendation.

## Mirror an S3 bucket into a locked bucket {#backup-mirror}

Velero backs up what lives in the cluster. Files an app keeps in an external S3 bucket, such as uploaded documents, are outside its reach. `kip backup mirror` copies such a bucket once a day into a second bucket at another endpoint, where S3 Object Lock in compliance mode keeps every copied version for a fixed number of days. Within that period nobody can delete or shorten the lock, including whoever holds the mirror's key and the account owner.

The mirror runs as a CronJob in the `velero` namespace. Every run first checks that the protection is in place and refuses to copy anything when it is not. Then it runs `rclone sync` and `rclone check`, so deletions in the source become delete markers in the mirror and the check confirms that every source object arrived. Each upload asks for a compliance lock as long as the bucket's default retention, which makes rclone send the checksum that S3 requires of a write into a locked bucket. A default given in years is counted in calendar days plus one, so no upload is locked for less than the default. Any S3-compatible store that supports versioning and Object Lock works.

Both endpoints must support HTTPS and be reachable from your machine because `kip` checks them before creating the mirror. The cluster's built-in backup storage uses plain HTTP inside the cluster, so it cannot be a mirror source.

### Prepare the buckets

Set the buckets up with your provider's console or the AWS CLI before running `kip`. Kipper creates no buckets and changes no bucket settings.

**Source bucket.** Turn on versioning, so the source keeps deleted and overwritten objects. A lifecycle rule that expires noncurrent versions after the retention period keeps the bucket from growing without bound.

**Mirror bucket.** Create it at a different endpoint, ideally in a separate account or project whose keys the app never holds. Many providers, Hetzner among them, allow Object Lock only on a new bucket, so create the bucket with it:

```bash
aws --endpoint-url https://eu-2.objects.example.com s3api create-bucket \
  --bucket app-uploads-backup --object-lock-enabled-for-bucket
aws --endpoint-url https://eu-2.objects.example.com s3api put-object-lock-configuration \
  --bucket app-uploads-backup \
  --object-lock-configuration '{"ObjectLockEnabled":"Enabled","Rule":{"DefaultRetention":{"Mode":"COMPLIANCE","Days":30}}}'
```

Add the same noncurrent-version lifecycle rule to the mirror bucket. The lock keeps each version until it expires, and the lifecycle rule removes it afterwards.

**A compliance lock cannot be undone.** A wrong retention or the wrong bucket leaves data you pay for and cannot delete until every lock expires, and the bucket cannot be deleted before then. Try the whole setup on a throwaway bucket with a one-day retention first.

**Keys.** The mirror reads the source and writes the mirror bucket. Grant it no more than this:

- On the source bucket: `s3:ListBucket`, `s3:GetBucketVersioning`, `s3:GetObject` and `s3:GetObjectVersion`. Nothing that writes or deletes.
- On the mirror bucket: `s3:ListBucket`, `s3:GetBucketObjectLockConfiguration`, `s3:PutObject`, `s3:PutObjectRetention`, `s3:GetObject`, `s3:GetObjectVersion`, `s3:GetObjectRetention` and `s3:DeleteObject`. A compliance lock can only be extended, never shortened, so `s3:PutObjectRetention` cannot weaken it. The checks also try `s3:DeleteObjectVersion` on the canary, which the lock refuses.

One key from the mirror's account, granted the source actions through a bucket policy on the source, can serve both sides. With two different keys, give the target key no access to the source at all, because the checks only probe the source with the source key.

### Add the mirror

Both credentials files use the AWS format, the same as `--backup-storage-credentials` at install time. Pass the same file twice when one key serves both sides:

```bash
kip backup mirror add uploads \
  --source s3://eu-1.objects.example.com/app-uploads --source-region eu-1 \
  --target s3://eu-2.objects.example.com/app-uploads-backup --target-region eu-2 \
  --source-credentials ~/.aws/mirror --target-credentials ~/.aws/mirror \
  --retention-days 30
```

```
  Checking s3://eu-1.objects.example.com/app-uploads and s3://eu-2.objects.example.com/app-uploads-backup...

  ✔  endpoints differ: eu-1.objects.example.com and eu-2.objects.example.com
  ✔  source versioning: enabled on s3://eu-1.objects.example.com/app-uploads
  ✔  target object lock: COMPLIANCE, 30 days
  ✔  canary write: version 7d0c920e-222e-440a-ac80-68a359c987da
  ✔  canary retention: locked until 2026-11-19T03:00:00Z
  ✔  canary delete refused: access denied: Access Denied
  ✔  source write refused: write, delete and version delete of .kipper-mirror/canary denied

  ✔  Created Secret and CronJob backup-mirror-uploads in velero, schedule "0 3 * * *"
  ✔  Added alert KipperBackupMirrorStale for no successful run within 48h
```

`add` runs the checks from your machine and creates cluster resources only after all of them pass. The CronJob repeats them before every copy:

| Check | Passes when |
|---|---|
| endpoints differ | The source and mirror use different endpoints |
| source versioning | Versioning on the source is `Enabled` |
| target object lock | The mirror bucket has Object Lock with a `COMPLIANCE` default retention of at least `--retention-days` |
| canary write | A one-byte object written to `.kipper-mirror/canary` in the mirror gets a version ID |
| canary retention | That version is locked in compliance mode for about the bucket's default retention |
| canary delete refused | Deleting that version is refused with `AccessDenied` or a lock error, and the version is still there afterwards |
| source write refused | Writing, deleting and deleting a version of the canary key in the source with the source key each get `AccessDenied` |

The canary versions stay in the mirror until their locks expire, one per run. The sync and the check skip `.kipper-mirror/`. The source probes touch only the canary key, which is reserved for these checks. They show that the source key cannot write or delete there. A bucket policy that grants writes on other prefixes would pass, so keep the source grant to the read actions listed above.

| Flag | Default | Description |
|---|---|---|
| `--source`, `--target` | (required) | Buckets as `s3://endpoint/bucket` |
| `--source-region`, `--target-region` | (required) | Region as the provider names it |
| `--source-credentials`, `--target-credentials` | (required) | AWS-format credentials files |
| `--source-profile`, `--target-profile` | `default` | Profile within each file |
| `--retention-days` | (required) | Minimum default retention of the target bucket, in days |
| `--schedule` | `0 3 * * *` | Cron schedule, in the cluster's time zone |
| `--max-delete` | `-1` (off) | Maximum objects one run may delete from the target. Exceeding it fails the run without a retry |
| `--image-tag` | | Run the mirror image built from this commit |

Set `--max-delete` above the largest number of deletions you expect in a normal day. When a mass deletion at the source reaches the limit, rclone stops, the run fails without a retry and the failed-job alert fires. Deletions up to the limit have already been mirrored as delete markers, and the locked versions behind them stay. The limit applies to each scheduled run on its own, so later runs keep mirroring deletions up to the limit and succeed again once the remaining deletions fit within it. When the alert fires and the deletions should not reach the mirror, run `kip backup mirror remove` and add the mirror again after restoring the source.

To change the schedule, keys or retention, remove the mirror and add it again.

### Check on it

```bash
kip backup mirror status uploads
```

```
  Backup mirror uploads

  Source        s3://eu-1.objects.example.com/app-uploads
  Target        s3://eu-2.objects.example.com/app-uploads-backup
  Retention     at least 30 days, compliance lock
  Max delete    off
  Schedule      0 3 * * *
  Last run      2026-10-20 03:00 UTC (5h ago), succeeded
  Last success  5h ago
  Preflight     passed
  Sync          12 copied (3 MiB), 2 deleted, 1200 checked, 0 errors in 12s
  Check         passed
```

Without a name, `status` shows every mirror. A failed run, including a failed check, raises the usual failed-job alert through the cluster's [alert channels](/en/alerts). `add` also installs a Prometheus rule, `KipperBackupMirrorStale`, that fires when the mirror has had no successful run for twice its schedule interval, which also catches a CronJob that has stopped running. The condition must hold for 15 minutes before the alert fires. That rule appears in Grafana under Alerting. The monitoring stack ships without Alertmanager, so the rule sends no notifications on its own.

### Remove the mirror

```bash
kip backup mirror remove uploads
```

This deletes the CronJob, the Secret holding both keys and the alert rule. Both buckets and everything in them stay as they are.

### Restore from the mirror

Restore with rclone directly from any machine, without cluster access. Kipper has no restore command for mirrors. Configure an rclone remote named `mirror` with a key that can read the mirror bucket's versions, and one named `source` with a key that can write to the bucket you restore into. The mirror's own source key is read-only and cannot restore.

Restore one object as it was at a point in time by copying the old version forward. The `version_at` option on the `mirror` remote picks the version that was current at that time, and the object's current version in the source stays behind as a noncurrent version:

```bash
rclone copyto \
  "mirror,version_at='2026-10-18T12:00:00Z':app-uploads-backup/invoices/2026/report.pdf" \
  source:app-uploads/invoices/2026/report.pdf
```

Set `version_at` on the reading remote only. rclone refuses to write to a remote that has it.

After losing the source bucket, copy the mirror into a new bucket and point the app at it. Leave out `version_at` for the latest state, or set it to restore the bucket as it was at an earlier time:

```bash
rclone copy --exclude "/.kipper-mirror/**" mirror:app-uploads-backup new:app-uploads-restored
```

Practise a restore regularly into a scratch bucket, then compare it with `rclone check --one-way --exclude "/.kipper-mirror/**" mirror:app-uploads-backup scratch:restore-drill` and record the date and result. If deleted data has to stay deleted, for example after an erasure request, keep a record of what was erased and erase it again from anything you restore.

### Mirror limits

- A mirror is a daily copy. Anything written since the last successful run is not in it yet.
- The lock protects each mirrored version for the retention period after it was copied, and no longer. An object that stays unchanged for longer keeps its copy in the mirror, but that copy is no longer locked, so a key allowed to delete versions in the mirror bucket could delete it. Where your provider lets you, give the mirror's key no `s3:DeleteObjectVersion` on the mirror bucket.
- The sync and the check compare MD5 checksums where the store provides them. Objects your app uploaded in parts carry no plain MD5 checksum, so rclone compares only their sizes. An object overwritten in place with new content of exactly the same size is then not copied again. The check output counts such objects as hashes that could not be checked. Apps that write a new key for each new file are not affected.
- An object added to the source between the sync and the check fails the check. The Job retries twice, and the next run picks the object up.
- Both keys sit in a Secret in the `velero` namespace. Anyone who can read that Secret can read every object in the source.

### Console accounts after recovery onto a new cluster {#console-accounts-after-recovery}

A restore skips objects that already exist, and every installation creates its own console accounts and roles. A restore onto a new cluster therefore brings back the apps and services but leaves out the old cluster's accounts, sign-in connectors and roles. Add them with:

```bash
kip user import --from-backup <backup> --restart-dex
```

kip restores the backup's Dex configuration, connector client secrets and roles into the [drill namespace](#test-a-restore-with-a-drill), adds what the cluster lacks, and removes the namespace again. Anything the new cluster already has keeps its current value, so the admin created at installation keeps its new password. When the new cluster has a different domain, kip updates imported connectors whose callback URL matches the source Dex issuer's callback and prints the new URL to set in those providers' app settings. Custom callback URLs stay unchanged. The backup must cover the `dex` and `kipper-system` namespaces, which every backup made without `--project` does. To import from a `PartiallyFailed` backup, pass `--allow-partial` and check that all expected accounts were imported. The import can start once the drill namespace is available. If a restore may still be running, kip keeps the namespace and prints cleanup instructions.

## What gets backed up

| Resource | Backed up? | How |
|---|---|---|
| Deployments, Services, Ingresses | Yes | Kubernetes resource definitions |
| ConfigMaps, Secrets | Yes | Kubernetes resource definitions |
| Environment variables and app secrets | Yes | Workload specs and Kubernetes Secrets |
| PostgreSQL data | Yes | PVC data via Kopia file-system backup |
| Redis data | Yes | PVC data via Kopia file-system backup |
| Longhorn volumes | Yes | Full file-system backup of volume contents |
| Shared volumes and project shared storage | Yes | File-system backup through a holder pod, whether or not an app mounts the volume |
| Projects and resource adjustments | Yes | Restored only with `--cluster-resources` |
| Platform configuration and cluster identity | Yes | Included in backups and always excluded from restores |
| Resource tuning records | No | The auto-sizer rebuilds them from the running workloads |
| Dex signing keys and console sessions | No | On a new cluster, Dex creates new keys. Restores preserve a running cluster's current keys and sessions. |
| Console accounts and sign-in connectors | Yes | A restore keeps the cluster's current Dex configuration, so the backup's accounts and connectors are not applied |
| cert-manager CertificateRequests, Orders and Challenges | No | cert-manager recreates them on demand |

## Architecture

### In-cluster MinIO (default)

```mermaid
flowchart LR
    A[Velero] -->|stores backups| B[MinIO]
    B -->|backed by| C[Longhorn PVC 10Gi]
    D[Node Agent] -->|reads PVC data| E[App Volumes]
    D -->|uploads to| B
    A -->|manages| D
```

- **Velero** orchestrates backups and restores
- **Node Agent** (DaemonSet) reads actual file data from persistent volumes using Kopia
- **MinIO** provides S3-compatible storage inside the cluster
- **Longhorn** provides durable storage for MinIO itself

### External S3-compatible storage

```mermaid
flowchart LR
    A[Velero] -->|stores backups| B[External S3 bucket]
    D[Node Agent] -->|reads PVC data| E[App Volumes]
    D -->|uploads to| B
    A -->|manages| D
    F[cloud-credentials Secret] -->|read by| A
    F -->|read by| D
```

- **External bucket** lives in AWS S3, Cloudflare R2, self-hosted MinIO, B2, Wasabi, DigitalOcean Spaces, or any other S3-compatible service
- **cloud-credentials Secret** in the `velero` namespace holds the access key, written from the credentials file you passed at install time
- The Velero HelmChart references the Secret by name; the credentials never appear in any HelmChart CR or kubectl-apply output
- Local `~/.kip/config.yaml` records mode + bucket + region + endpoint, never the keys
- With SSE-C, which `kip install` turns on where the store supports it, the store encrypts Velero's own objects with a key in the `kipper-backup-sse-key` Secret, and volume data stays encrypted by the backup repository key. See [SSE-C](/en/installation#backup-sse-c)

`kip backup storage show` shows whether backups go to in-cluster MinIO or an external bucket. For external storage, it prints the bucket, region and endpoint. It also shows the configured object encryption. For Velero, it shows when the server last checked the location or reports that the server is stopped. Credentials are never printed.

To rotate keys later, run `kip install` again with the updated credentials file pointing at the same host. That replaces the Secret in place. Note it re-runs the rest of the install too, which is not free: see [what an upgrade moves](/en/maintenance#what-an-upgrade-moves-and-what-it-does-not).

## Move backups to another bucket {#move-backup-storage}

`kip backup storage set` sends a cluster's future backups to another external bucket that holds no backups, for example from AWS S3 to Hetzner Object Storage. New backups go to the new bucket under a new repository key. Existing backups stay intact in the old bucket.

```bash
kip backup storage set --bucket example-new-backups --region hel1 \
  --endpoint https://objects.example.com --credentials ~/new-bucket-credentials --sse-c \
  --export-new-key-to ~/example-new-backups.key \
  --export-previous-key-to ~/example-old-backups.key \
  --export-sse-c-key-to ~/example-new-backups-sse.key
```

kip shows both locations and asks for confirmation. Pass `--yes` to skip confirmation. It then checks that the new bucket has no top-level `backups/`, `kopia/` or `restic/` folder. Other objects are allowed. It saves the old and new repository keys to the files you name. With `--sse-c`, it also tests the SSE-C key against the new bucket and saves it. A cluster that already uses SSE-C keeps its key for both the old and new buckets. With `--sse-c`, a cluster without SSE-C gets a new key. All key files are written before Velero switches. New files use mode 0600. An existing non-empty file must hold the same key and pass the key-file permission checks. Empty regular files are replaced so an interrupted export can resume.

Velero then stops for a few minutes. kip refuses to stop it while a backup, restore, repository maintenance job or backup deletion is running. It names the work in progress so you can run the command again once that work has finished. If one starts while Velero is stopping, kip starts Velero again before the switch. During the switch kip deletes the cluster's Backup objects for the old bucket (the backups in the bucket stay), installs the new key and the new bucket's credentials, points Velero at the new bucket and restarts Velero and its node agents. A scheduled backup missed during the pause runs once after the switch.

If the command stops partway, for example because the connection is lost, run it again with the same flags to continue. Until the switch begins, each retry checks that the new bucket still holds no backups. During this phase, `kip backup storage set --abort` cancels the move and keeps backups going to the old bucket. While a move is unfinished, `kip install` and `kip upgrade` refuse to run, and `kip backup storage set` refuses a different bucket.

After the move, `kip upgrade` from any machine uses the new bucket and saves it to that machine's `~/.kip/config.yaml`. `kip backup list` names the old bucket below the list.

### Read the old backups {#read-old-backups}

Each cluster uses one repository key, so the moved cluster cannot restore from the old bucket. To restore from it, install a separate cluster attached to the old bucket read-only, with the previous key file:

```bash
kip install --host 203.0.113.20 --domain recovery.example.com \
  --backup-storage-bucket example-old-backups --backup-storage-region eu-west-1 \
  --backup-storage-credentials ~/old-bucket-credentials \
  --backup-storage-read-only --backup-repository-key-file ~/example-old-backups.key
```

Add `--backup-storage-sse-c-key-file` when the old backups use SSE-C. Velero marks the location `ReadOnly`, which blocks new backups, deletion and repository maintenance there, and both backup schedules are off. kip and the console refuse a new backup there, `kip node reboot` reboots without one, and `kip upgrade --longhorn` refuses to start. Restores and drills work as usual. Velero still writes each restore's log and results under `restores/` in the bucket, so the recovery credentials need write access there. Upgrades preserve read-only access even when run from a machine whose kip settings lack the flag, so the recovery cluster stays read-only for that bucket permanently.

### Forget the old bucket

After the move, wait for a backup created in the new bucket to complete, ideally followed by a [drill](#test-a-restore-with-a-drill). Then tell kip to forget the old bucket:

```bash
kip backup storage retire-previous
```

kip deletes the cluster's copy of the old repository key, so keep the file saved during the move to read those backups. The bucket and its contents stay intact. Delete the bucket and revoke its credentials at the provider once you no longer need its backups. To keep the last backups for their full retention periods, wait until those periods expire. A cluster has to retire its previous bucket before it can move again.

`kip backup storage set` moves future backups between external buckets. It cannot move backups from in-cluster MinIO.

## Retention

Default retention is 7 days (`168h`). To create a backup with custom retention:

```bash
kip backup create --ttl 720h  # 30 days
```

## Limitations

- **In-cluster mode**: backups are stored inside the cluster, so a host loss or `kip cluster uninstall` takes the backups with it. Configure [external backup storage](#external-s3-compatible-storage) for clusters that hold data you care about.
- Kipper's backups copy files from volumes mounted by regular containers in running pods. Without such a mount, a backup saves the volume's Kubernetes objects but none of its files. This includes volumes used only by an app stopped with `kip app stop`. [Shared volumes and project shared storage](/en/shared-storage#backups) are the exception, because each has a holder pod that keeps it mounted while backups are configured. When backups exist and it can read the cluster's pods and volumes, `kip backup list` names volumes in user-workload namespaces whose files a backup would omit with the current mounts. It skips volumes explicitly labelled for exclusion from backups. Start the app before the backup runs, or remove a volume you no longer need.
- Database volumes are copied while the database runs. Postgres and MySQL services with [consistent backups](#consistent-database-dumps) also include a native dump. MongoDB includes only the volume copy, so use its native tools alongside Velero when you need a logical dump.
- Backup storage mode is chosen at install time, and there is no command that migrates a running cluster from one mode to another. **Do not uninstall in order to switch.** In in-cluster mode the backups live on the cluster, so `kip cluster uninstall` removes them along with everything else, and a backup taken just beforehand is gone before you can restore it. Re-running `kip install` with `--backup-storage-bucket` does repoint Velero at external storage, but it leaves your existing backups behind and re-runs the rest of the install, so it is a deliberate change rather than a migration. The route that keeps your data is to install a second cluster with external storage and move workloads onto it. See [One-shot decision](/en/installation#one-shot-decision). To send future backups to another external bucket, use [`kip backup storage set`](#move-backup-storage).
