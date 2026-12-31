# Back up & restore DockBack itself

Container backups protect your *workloads*. This protects **DockBack's own setup** — so if the DockBack host dies, you can stand up a fresh instance and be back exactly where you were, in seconds.

A DockBack application backup captures the app's entire state:

- every **node** and its stored connection credentials,
- the complete **container-backup catalog** (every backup, where its copies live, verification status),
- your **settings**, backup **policy**, schedule, and external **destinations**,
- the **admin account** — including **2FA/TOTP** if you enabled it.

> It does **not** copy the container backup *archives* themselves (those already live in `/app/backups` and your external destinations). It copies the **index and configuration** that ties everything together.

## Automatic backups (on by default)

DockBack backs itself up without being asked:

- **Weekly**, Sunday 04:00 by default, keeping the newest 7. Change it, or switch it off, under **Settings → Advanced → Application Backup & Restore**. A schedule you have saved, including one you switched off, is never changed.
- **Straight away** the first time the schedule is active, so a new install, or one that has never had an app backup, is covered today rather than next week.
- **After a configuration change**: a new node, schedule, destination, policy, account or setting is backed up once the configuration has been unchanged for 10 minutes, so a burst of edits makes one backup. That covers everything saved through the console that an application backup holds, including a server's restore folder owner, passkeys and two-factor being switched on or off, ignored containers, a stack's schedule and a shared runbook link. Reads, runs and sign-ins do not count.
- **Off the machine**, when an external destination is set (see below). Without one, every copy stays on this host, and the log says so.

You're told when this stops working:

- **appbackup.stale**: the newest app backup is older than 8 days, or there isn't one, once there are container backups to lose.
- **appbackup.failed**: a scheduled app backup failed, or it was made but didn't reach an external destination.

> Keep DockBack's own folder, the one holding its compose file and the `.env` with `DOCKBACK_ENCRYPTION_KEY`, outside any directory a stack manager can delete, and keep the key in your password manager. On the night that prompted these defaults, DockBack's folder was deleted along with every stack. The key survived only because the container was still running.

## Create a backup

**Settings → Application Backup & Restore → Create backup.**

Each backup is stored on the backups volume and appears in the **Available backups** list with its date, a summary (nodes / catalog entries / destinations) and size. From the list you can **Download**, **Restore** or **Delete** any entry.

A backup appears in the list only once it is complete. DockBack writes it to an unfinished file first and checks that it decrypts and opens as a valid database. Only then does it give the backup its final name. A backup that fails part-way leaves no entry and doesn't touch any other backup, and an unfinished file left by a crash is cleared at the next start. Backups started in the same second, such as a manual one and a scheduled one, are kept as separate files, and a second backup waits for the first to finish.

**Download** gives you a single encrypted file named `dockback-config-<timestamp>-<random>.dback`. Backups made by earlier versions have no random part, and they still list, download and restore as before. Keep a copy *off the box* — Nextcloud, a Synology share, an SMB drive, a USB stick, a password manager's file vault — so a full host loss doesn't take your only copy with it. Because it contains credentials, treat it like a secret (it's encrypted, but defence in depth matters).

## How it's protected

The whole file is **AES-256-GCM encrypted with your master `DOCKBACK_ENCRYPTION_KEY`** — the same key that protects your container backups. Two consequences:

- The file is **opaque** to anyone without that key.
- **Restore requires the same key.** A restore only succeeds if the instance you're restoring into holds the identical key. (Live sessions are stripped from the backup, so it never carries an active login.)

> This is why *Back up your encryption key* is the most important step in DockBack. Without the key, neither your container backups **nor** this application backup can be restored.

## External destinations (off-box copies)

Local backups live on the same host — fine for quick rollback, but not real disaster recovery on their own. Add an **External destination** (under *Application Backup & Restore → External destinations*) to push application backups to your own server — **Nextcloud, Synology, SMB, or S3/B2** — kept entirely separate from the destinations used for *container* backups.

- **Add destination** — pick a provider, enter its details, and **Test Connection** before saving (same form as container destinations). A live status dot shows whether each is reachable.
- **Back up to external now** — uploads a fresh encrypted backup to every *enabled* external destination.
- **Browse** — lists the backups already on a destination, each with a **Restore** action — so even after a total host loss you can stand up a new instance (same encryption key) and pull your setup straight back from the remote.

## Restore

Three ways, all identical under the hood (decrypt → validate → restart):

- **Restore** an entry from the **Available backups** (local) list,
- **Browse** an external destination and **Restore** an entry from there, or
- **Upload & restore…** a `.dback` file you kept off-box.

DockBack will:

1. **Decrypt and validate** it (a wrong key or corrupt file is rejected before anything changes).
2. **Stage** the restored database and **restart** the app to swap it in cleanly.
3. Come back up with all your nodes, backups, settings, and 2FA — as if nothing happened.

**One restore at a time.** Whichever of the three ways you use, only one restore can be waiting for the restart that applies it. If you start a second, different restore before that restart has happened, it is refused with a message saying one is already staged, and the first one is applied as accepted. Asking again for the *same* backup is accepted and changes nothing. Once the restart has applied a restore you can stage another.

Restore **replaces all current data** and signs you out; sign back in after the app restarts (a few seconds). Validation means more than "it is a database": DockBack opens a throwaway copy of the restored database exactly as it would at startup, with any upgrade steps it needs, and reads the tables it cannot start without. A backup this version cannot run on is refused when you ask for the restore, and nothing is staged.

At the restart the same check runs again before anything is replaced. The database that was running is then set aside, not deleted, and is only let go once the restored one has opened in its place. If the restored one does not open, the previous database is put back, the restored file is kept beside it as `restore.db.bad` so the same restore is not tried on every start, and the reason is in the startup log. A restart that was interrupted half-way is finished or undone the same way. Either way a bad file can't stop the app from starting.

### Work that was queued or held when the backup was taken

An application backup is a picture of one moment, and that moment may have had backups **queued** and containers **paused or stopped** for a backup. Since then the queued backup has run, or been cancelled, and the container has been let go. A restore brings the old records back, and DockBack does not act on them by itself:

- **Queued backups** from the restored backup do not start. They appear on the **Backups** page under *Backups held for review*, each with **Run** (it joins the queue like any other backup) and **Dismiss** (it is removed and never runs). Your schedules are not affected: the next window queues its own backups as usual.
- **Records of containers it had paused or stopped** are not used to release anything. They appear under *Unfinished cleanup* on the **Logs** page, marked as having come with a restored backup. Look at the container first: if somebody paused it since for their own reasons, **Dismiss** the record. **Retry** only if the container really is still held by that old backup.

An alert says how many of each were set aside. Work queued after the restore is ordinary work, and a normal restart, with no restore before it, resumes its queue and settles its holds exactly as before. If the records cannot be set aside at the restart (a database error), that start neither resumes the queue nor retries cleanup, says so in an alert, and tries again at the next restart.

## Proving the app-backup restores

This is the one backup that rescues every *other* backup's catalog — so DockBack proves it, automatically. On a weekly cadence (configurable; **Settings → Encryption / tuning**, `appbackup.drill_interval_days`, 0 = off) an **integrity drill** decrypts the **newest** stored app-backup into a temporary folder, opens the contained database **read-only**, runs SQLite's `PRAGMA integrity_check`, and confirms the core catalog tables are readable. It then goes two steps further, on a throwaway copy: it opens the database as a startup would, upgrade steps included, so a backup this version could not start on fails the drill; and it checks that the credentials saved in it (destinations, node connections, notifications) open with the encryption key in use. Nothing is ever staged or swapped in, and the stored backup is never changed.

The Application-backup card shows **Last proven** with a tick and how long ago, or a red failure with the reason. Press **Test restore now** to run it on demand (bounded to two minutes). If a drill ever fails, DockBack raises the **same high-priority alert as a bit-rot scrub failure**, naming the file — a signal to create a fresh app-backup and investigate before you actually need to restore.

## Disaster-recovery drill (recommended)

On a fresh DockBack instance configured with the **same encryption key**, upload your latest `.dback` and confirm your nodes and backup catalog reappear. Knowing your recovery works *before* you need it is the whole point. (The automatic **integrity drill** above proves the archive decrypts and opens cleanly; this end-to-end drill additionally proves a full new-instance restore.)
