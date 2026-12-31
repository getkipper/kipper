---
title: 'Recover a lost server from external backups'
description: 'Rebuild a Kipper cluster on a new server after losing the old one: what to keep outside the cluster, the install and restore commands in order, and how to check the result.'
---

# Recover a Lost Server

Use this guide to rebuild your cluster on a new server if you lose the old one. Recovery requires [external backup storage](/en/installation#external-backup-storage) because in-cluster backups are lost with the server.

Recovery brings back the data in the latest completed backup. Changes since that backup are lost. With successful daily backups on the default schedule, you can lose up to a day of data. Failover is manual. Someone must detect the outage and follow these steps.

## Keep these outside the cluster

After installation, save the following items in a safe place separate from both the server and the backup bucket.

| What | How to save it |
|---|---|
| Backup repository key | `kip backup repository-key export --to ~/example-backups.key` |
| SSE-C key, if the backups use [SSE-C](/en/installation#backup-sse-c) | `kip backup sse-key export --to ~/example-backups-sse.key` |
| Credentials for the bucket | From your storage provider |
| Bucket name, region and endpoint | `kip backup storage show` |
| The cluster's domain and organization | The `--domain` and `--org` values from the install |
| DNS access for the domain | From your DNS provider |

Without the repository key, the volume data in the backups cannot be read. The new cluster creates its own [volume encryption](/en/security#volume-encryption) key, so the old one is not needed.

::: warning Daily backups expire after 7 days
A cluster with write access to the bucket deletes expired backups, including backups from the lost server. If the newest backup is more than 5 days old, add `--backup-storage-read-only` in step 3. This prevents the new cluster from creating or deleting backups in that bucket.

If you use read-only mode, follow the extra instructions in step 7 to start backups in a new bucket.
:::

## Rebuild the cluster

1. Make sure the old server stays off. Two running copies would both send emails, run scheduled jobs and write to the same external services.

2. Create a new server that meets the [requirements](/en/installation), and point the domain and its wildcard record to the new address.

3. Install Kipper with the old cluster's domain, the existing bucket and the saved keys. Unless you use read-only mode, the new cluster takes over the bucket and continues saving backups there.

   ```bash
   kip install --host 203.0.113.20 --domain example.com --ssh-key ~/.ssh/id_ed25519 \
     --org example \
     --backup-storage-bucket example-backups \
     --backup-storage-region eu-central-1 \
     --backup-storage-endpoint https://s3.example.com \
     --backup-storage-credentials ~/example-credentials.ini \
     --backup-repository-key-file ~/example-backups.key \
     --backup-storage-sse-c-key-file ~/example-backups-sse.key
   ```

   Omit `--backup-storage-sse-c-key-file` unless the backups use SSE-C. Before running this command, make sure the old server cannot restart. Two clusters must never write to the same bucket.

4. Find the backup to restore. Choose the most recent `velero-daily-apps` backup marked `Completed` before the server failed. The weekly system backup and backups of single projects do not contain every app. The old cluster's backups can take a minute to appear:

   ```bash
   kip backup list
   ```

5. Restore it, including the projects:

   ```bash
   kip backup restore velero-daily-apps-20260318030000 --cluster-resources --repair-credentials
   ```

   `--repair-credentials` attaches the restored service credentials without asking, which is safe on a new cluster nobody else can write to.

   Keep the server running until the restore finishes. If the server restarts while the restore is `InProgress`, Velero marks the restore as `Failed` and apps can start with incomplete data. If this happens, delete only the projects created by this restore on the new cluster. Then run the restore again.

6. Bring back the console accounts, sign-in connectors and roles:

   ```bash
   kip user import --from-backup velero-daily-apps-20260318030000 --restart-dex
   ```

7. Check the result:

   ```bash
   kip status
   kip doctor
   ```

   Open each app and compare its latest data with the time of the backup.

   **If you used read-only mode to recover a lost server**, switch to a new bucket before continuing to step 8. Skip this switch during a practice recovery.

   1. Save the `dex-config` ConfigMap from the `dex` namespace as `snapshot.yaml` in a secure location. [Re-running the installer](/en/installation#re-running-install) resets the console accounts you imported.
   2. Run the `kip install` command from step 3 again with a new, empty bucket and omit `--backup-storage-read-only` so backups start there.
   3. Run `kip user import snapshot.yaml --restart-dex` to restore accounts and connectors. Check any connectors that store client secrets outside the ConfigMap because snapshot imports skip them.

8. Check that the new cluster saves backups. Create one and wait until it is `Completed`:

   ```bash
   kip backup create
   kip backup list
   ```

9. Check settings the restore may have missed. Configure [alerts](/en/alerts) if none arrive, and set up the [operator access list](/en/security#operator-access) for SSH and the Kubernetes API.

## What to expect after the restore

- **Apps built from Git may run newer code.** The old cluster's registry may have held the only copy of an image. After a successful restore, kip starts a rebuild when the app reports the missing image. The build uses the current state of the app's branch, which may be newer than the backup. If the app is stopped, the restore is incomplete, the image check is inconclusive, or the build request fails, kip shows how to rebuild the app manually.
- **Promoted apps need a replacement image.** kip lists apps that need an image promoted from another environment or pushed to the old registry. Rebuild the app in the source environment first, then run [`kip app promote`](/en/cli-reference#kip-app-promote) again or push the image to the new registry. Do the same for functions and jobs that use an image from the cluster's registry.
- **One-off jobs do not run again.** They keep their recorded outcome. If the backup has no recorded outcome, Kipper shows `not started` because the job may have run after the backup. To run it, delete and recreate it.
- **Scheduled jobs resume at their next scheduled time.** Kipper skips runs missed during the outage.
- **Certificates come from the backup** and are renewed as usual.
- **The registry and other platform services** keep the new cluster's own data. kip names the volumes it skipped.
- **Apps can start while shared volumes are still restoring.** Some shared files may be unavailable at first. `kip volume list` shows the restore until it finishes.

## Practice recovery

Run a [restore drill](/en/backups#test-a-restore-with-a-drill) regularly to check backup data on the running cluster. Practice the entire recovery on a temporary server at least once and record how long it takes. Make the following changes while the production cluster is running.

- **Use a separate domain** such as `recovery.example.com` in steps 2 and 3. Keep the production DNS records unchanged so visitors stay on the production server.
- **Protect the backup bucket.** Add `--backup-storage-read-only` in step 3 to prevent the practice cluster from creating or deleting backups. Velero still writes the log and results of a restore to the bucket's `restores/` folder. Skip step 8.
- **Restrict outgoing connections.** Restored apps and scheduled jobs start with production credentials. Before step 5, use your provider's firewall to block access to services they must avoid, such as your mail server and payment provider. Allow access to DNS, the backup bucket, your image registry and your Git host because the restore needs them.
- **Restrict incoming connections.** Restored apps can serve production data to anyone who sends requests to the practice server's IP address using the apps' production hostnames. After step 3, restrict access to ports 80 and 443 to your own IP address until you delete the server.
- **Target the practice cluster.** Add `--cluster <name>` to each `kip` command, replacing `<name>` with the practice cluster's name.
