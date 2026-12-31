# Overview, 3-2-1 & least privilege

External destinations are offsite/network places your backups are mirrored to, in addition to the local copy. Manage them in **Settings → External Backup Destinations → Add Storage Provider**.

## The 3-2-1 strategy

Keep **3** copies of your data, on **2** different media, with **1** offsite. DockBack makes this easy: every backup keeps a **Local** copy and is mirrored to **every checked destination**. Add a NAS and a cloud destination, check both in your policy, and each backup is automatically in three places. If one location is lost or corrupt, restore falls back to another (see *Restoring → How restore works*).

## Complete an offsite copy on demand ("Send offsite now")

If a destination is unreachable when a backup runs, the backup is still saved and **verified locally** but flagged **Degraded** (not fully 3-2-1). You don't have to re-run the whole backup to fix that. Open the backup (**Backups → a node → a backup**); in the **Restore from** section, **Send offsite now** reuses the already-stored, encrypted archive and mirrors it — no re-capture, re-compress, re-encrypt or re-verify, so it doesn't waste resources. Progress streams in place, just like a restore.

Every pending destination is listed with a **checkbox** (all ticked by default) so you can send to one, several, or all of them in a single run — and destinations that already hold a good copy are omitted, so nothing is uploaded twice. This also works for a **local-only** backup (e.g. one taken before you added a destination) and for **older backups that failed to mirror** in the past — as long as the local copy still exists.

## Backfilling an existing history

"Send offsite now" is per-backup. When you **add a new destination** (or recover one with *Scan & adopt*), you usually want your **whole existing history** on it — clicking through every backup would be tedious. The destination card has a **Backfill** button that does it in one action.

Backfill finds every successful backup that has **no healthy copy** on this destination and mirrors them **oldest-first**, **one upload at a time**, reusing the same stored-archive mirror path (no re-capture). It respects each node's policy — a node configured to **exclude** this destination is skipped — and it honors the destination's **upload window and bandwidth cap** (see *Per-destination bandwidth & upload window*). Outside the window, a copy is marked **Deferred** and sent automatically when the window opens.

The card counts every backup once, under what actually happened to its copy, while the backfill runs (**Backfill · 34/120 · 30 mirrored · 4 deferred**) and afterwards (**Last backfill: …**, until DockBack restarts):

- **mirrored**: the archive and its recovery envelope are on the destination. Nothing else counts as mirrored.
- **already there**: a sound copy had arrived by the time its turn came, so nothing was sent.
- **deferred**: put off, and sent by itself when the upload window opens or an earlier generation has arrived.
- **not sent**: nothing will be sent until you act. The backup says why: its local archive is gone, an earlier generation needs repair, another send was using it, or the destination is disabled.
- **failed**: the upload or the recovery envelope did not finish, or the send was stopped part-way. A copy its backup shows as failed or incomplete is retried by DockBack; for anything else, run the backfill again.

You get a summary alert when any copy failed or was not sent, and the audit trail records the same counts.

Notes:

- A backup that already has a good copy here is skipped; one whose earlier copy **failed** is re-attempted.
- On a **WORM / immutable (object-lock)** destination, each backfilled copy is written as a fresh **locked** object, just like a normal mirror.
- Only one backfill runs per destination at a time; starting a second while one is in progress is refused until it finishes.

## Scan & adopt — recover backups after a DB loss

Your backups live on the destination as self-describing, encrypted archives — but DockBack finds them through its own catalog (the SQLite database). If that database is lost (a bad restore of an old app-backup, a wiped volume) while the archives on your S3 bucket / Synology / Nextcloud are perfectly intact, those newer archives become **orphaned** — present on disk but invisible in the app.

**Scan & adopt** fixes that. On **Settings → each destination card**, click **Scan & adopt**. DockBack lists the destination's objects, and for every `.dback` archive whose manifest sidecar **verifies under your current encryption key** but has **no catalog row**, it re-creates the entry — reading the node, target, size and timestamp straight from the manifest. The backup then appears on the **Backups** page and can be restored normally.

- It **never overwrites** an existing backup, and re-running it is safe — already-catalogued archives are simply counted as *skipped*.
- An archive whose manifest was sealed/signed with a **different master key** (e.g. from another deployment) is **skipped**, never adopted — so you never get a row you couldn't actually decrypt.
- Adopted backups start out **unverified** (they were re-registered from the manifest, not test-restored). Press **Verify now** on one, or let a **scrub** reach it: the check runs on the copy the destination holds, which is the only copy such a backup has, and the backup is then marked **verified** or **failed** by what it found, like a backup made here. A check that could not reach the destination found nothing, so the backup stays as it was and the alert says the copy could not be reached. A local folder that holds nothing at all, as when its drive is not mounted, counts as not reached. That state is about the archive. A copy whose recovery envelope is missing does not fail it, and shows as incomplete until **Send offsite now** writes the envelope again. A restore drill confirms that a backup restores.
- On an S3 bucket that keeps versions, each adopted copy is recorded with the **version** the bucket holds its archive under, like a copy DockBack uploaded itself. Restores and checks read that exact version, so a newer object written under the same name cannot stand in for it, and deleting the backup removes the version itself. An archive stored before the bucket kept versions has none of its own, and is read and deleted by name.

This turns "my DockBack DB is gone but my bucket is intact" from unrecoverable-through-the-app into one click.

### Backups that were deleted from a versioned bucket

An S3 bucket that keeps versions (versioning on, or Object Lock, which requires it) answers a delete by name with a **delete marker** and keeps every byte. Its listing then shows nothing, although every backup is still stored. Scan & adopt looks behind the delete markers:

- A backup found there is adopted like any other, and the scan says how many it found this way. Its copy is recorded with the **version** the bucket holds it under, and is restored from that version.
- If the backup's recovery envelope is behind a delete marker too, the copy is shown as **incomplete**. It restores, and **Send offsite now** (or the next offsite retry) writes the envelope again so the copy can be found by name. That reads the archive back from the bucket once, to check it, and does not upload it again.
- This includes backups that **DockBack itself deleted by name** from such a bucket, which leaves the bytes stored: a copy uploaded or adopted before DockBack recorded its version, or adopted while the bucket's versions could not be listed. The bucket cannot tell that delete from anybody else's. They come back, and deleting them again removes the version itself.
- If the bucket refuses to list its versions (the key lacks `s3:ListBucketVersions`), the scan adopts what it can read by name and tells you it **could not look** behind delete markers. Those copies are recorded without a version, so they are read and deleted by name.

Nothing is written to the bucket by the scan itself.

### What it skipped, and why

Two numbers — *"42 adopted, 7 skipped"* — don't tell you whether those 7 are harmless duplicates or backups you can no longer read. After the scan, the destination card lists **Skipped archives**: the object key, the reason, and, where it could be read, the **master key fingerprint** the archive belongs to.

| Reason shown | What it means |
|---|---|
| *encrypted with a different key* | A genuine DockBack backup, sealed or signed under a **different master key** — from before a key rotation, or from another deployment writing to the same destination. |
| *already in the catalog* | The ordinary case on a re-run. Nothing to do. |
| *manifest couldn't be read* | The sidecar is missing, corrupt, unsigned, or is a sealed manifest belonging to another key (sealed manifests are opaque, so nothing can be read from them — including a fingerprint). |
| *archive file missing* | The manifest is valid but its `.dback` is gone from the destination. |

Foreign-key skips are listed first and called out, because they are the ones that usually need a decision: **re-import that key** (*Settings → Encryption*) and scan again to adopt them, or find out which other DockBack is writing to this destination.

> **Only the key fingerprint is read from an archive that isn't yours.** A foreign manifest may belong to someone else's instance, so its container names, stacks and volume paths are never displayed — just enough to identify the key, which is what makes the skip actionable. Long scans report at most the first 200 skipped objects.

## Organizing older backups (per-stack folders)

Newer backups are stored as `<node>/<stack>/<container>/<timestamp>_<id>.dback`; backups made before that layout existed sit at older flat paths, splitting a destination's folder into two shapes. **Settings → Backups → Organize existing backups** converges them: one background pass copies each old archive (and its manifest sidecar) to the canonical path on **every** location, verifies the copy, repoints the catalog, and only then deletes the old objects — so an interrupted run can at worst leave a harmless duplicate, never a missing backup. It's safe to re-run any time; already-organized backups are untouched. **Immutable (WORM) copies can't be moved** and are skipped with a note — they age out naturally under retention. The same goes for a backup with a copy on a **versioned bucket** that DockBack has pinned to its exact object version: moving it would write a new version under the new path while the catalog still named the old one, so it is left where it is and counted as *left in place (version-pinned)*. Nothing is wrong with such a backup; it simply keeps its old path.

## Per-destination bandwidth & upload window

Each destination has optional **advanced** settings (in the Add/Edit dialog) to keep a metered or slow offsite target from saturating your uplink, while a fast LAN NAS stays unlimited:

- **Max upload rate (Mbit/s)** — caps the mirror speed to *this* destination only (0 = unlimited). It applies on top of any global `DOCKBACK_MAX_UPLOAD_MBPS` aggregate cap, so the tighter of the two wins.
- **Upload window (from / to)** — only mirror to this destination during a time window (server local time; a window like `22:00`–`06:00` that crosses midnight is fine). Leave both blank for no window.

Outside its window, a backup still completes and is **verified locally**; the offsite copy is marked **Deferred** (not failed) and is sent automatically once the window opens, with no new backup needed, including after a restart. To push it immediately regardless of the window, use **Send offsite now** — a deliberate on-demand push overrides the window.

The same background sender retries a copy that **failed** or is **incomplete**. It sends one at a time, oldest first, waiting 15 minutes after a first failure and doubling up to once a day. After 8 failures in a row you get one alert and it keeps trying daily. It stops only when a copy can no longer be made, because the local archive is gone and the destination does not hold a sound one either, and the copy says so. **Send offsite now** always tries immediately and starts the count again.

Nothing is sent into a **local folder destination that holds nothing at all** while backups are recorded in it. That is how a folder looks when its drive is not mounted, and a send would write beside the drive and not onto it. The copy shows as **failed** with that reason, and the background sender delivers it once the drive is back. An emptied folder looks the same, so if you emptied it on purpose, put any file in it and send again. A delete is held to the same: an archive that is not found in such a folder is not taken for removed, and the backup stays as **Deletion incomplete** until the drive is back.

An **incomplete** copy already has its archive on the destination and lacks only its recovery envelope, so finishing it does not need the local archive. If the local archive is lost or fails verification first, DockBack reads the destination's archive back, checks it against the checksum the backup recorded, and only then publishes the envelope. Nothing is uploaded. If that archive does not match, the copy stays incomplete, says so, and is no longer retried. A local archive that failed verification is still never sent to a destination that needs it.

An incremental backup is useless without the generations under it, so its offsite copy is **held back** until every one of them has a sound copy on the same destination. DockBack sends any missing generations first, and holding a copy back uses none of its retries.

The backup's drawer says which generation is in the way and what to do:

- **Still on its way.** The earlier generation is waiting for its window or being retried. Nothing to do: the copy follows it.
- **Cannot be sent.** DockBack gave up on the earlier generation's copy, or that generation's archive failed verification. Open that backup to see why, then use **Send offsite now** there, or take a new full backup.
- **Failed its last check.** The earlier generation's copy is on the destination, but verification found it damaged or could not read it. DockBack never replaces such a copy by itself. Open that backup and **verify the copy** again, or tick the destination under **Send offsite now** to replace it from the local archive. It is replaced only if the local archive has not itself failed verification; on a versioned or locked bucket the old version stays stored until its lock ends.
- **No longer in the catalog.** The generation was deleted. Run **Scan & adopt** on a destination that still holds it, or take a new full backup.
- **Chain cannot be followed.** The recorded chain loops back on itself or is longer than any chain can be. Take a new full backup.

A copy that failed its check is not a healthy copy to **Backfill** either: backfill sends that backup again.

## Supported providers

| Provider | Protocol | Use |
|----------|----------|-----|
| **Synology NAS** | SMB | Synology shared folders |
| **Samba / SMB share** | SMB | Any SMB/CIFS server |
| **Nextcloud** | WebDAV | Nextcloud (and WebDAV servers) |
| **S3 / Backblaze B2** | S3 API | AWS S3, Backblaze B2, MinIO, Wasabi |
| **SSH (SFTP)** | SFTP over SSH | Any Linux box / Pi / NAS with sshd — pinned host key |

All of these run as userspace clients (no kernel mounts), so they work inside the hardened, read-only container.

## Least-privilege guarantee

> DockBack **only ever reads, writes, and deletes inside the sub-path you configure** on a destination. It never touches any other files on that server. Empty keys and path-traversal (`..`) are rejected at the storage layer, so a bug or bad input can't escape your backup folder.

For defence in depth, also scope the **credential** itself: a dedicated user/share/bucket/app-password that can only see the backup folder. Each provider's guide explains how.

## What a destination operator can see

The **archive** (`.dback`) is always AES-256-GCM encrypted — a storage provider only ever sees opaque bytes, sizes, and object names. But each backup also ships a small **manifest sidecar** describing it (container name, image, stack, volume paths, database engine and extensions). Whether that sidecar is readable is a per-destination choice:

- **Seal manifests on this destination** (checkbox when adding/editing a destination) stores the sidecar as `.manifest.json.enc`, encrypted with your master key — the provider learns nothing about what's inside, not even the container's name beyond what the object path itself reveals. New **S3 and WebDAV** destinations default to sealed (a third party holds the bytes); new **LAN shares** (SMB/Synology) default to readable, and destinations created before this option keep following the global *Encrypt manifests* setting in *Settings → Encryption*.
- A **readable** sidecar (`.manifest.json` + an HMAC `.sig`) is self-describing for hand-recovery — you can open it in any editor mid-disaster — and still tamper-evident.

Either way nothing is lost: **Scan & adopt**, scrubs, key rotation, and the offline recovery script (`dockback-recover.py --manifest <file>.manifest.json.enc --key <hex>`) all handle both forms. Your **local** copies always follow the global setting, never a destination's choice.

## Making copies hard to delete

For S3 there is **Object Lock** — real WORM, enforced by the bucket, which refuses a delete even when asked with your own credentials. Nothing equivalent exists on a NAS share or an SSH box, which is exactly where most homelab copies live.

For **SMB / Synology** and **SSH (SFTP)** destinations you can set a **Retention lock (days)** when adding or editing the destination. After each upload DockBack makes that copy read-only and records when the lock expires. Two things follow:

- **DockBack's own retention will not prune a locked copy.** This is the most common way a copy actually disappears, and it is now closed — the backup is kept whole until the lock expires, then pruned normally.
- **Overwrite-in-place is refused.** That is the shape ransomware takes on a mounted share: open every file, encrypt, write back. A read-only file (or the SMB read-only attribute) turns that into an error.

### Be clear about what this is not

**A filesystem retention lock is a speed bump, not S3 Object Lock.** Object Lock is enforced by the storage server. This is a file permission on the target machine, so:

- **Root on the target can remove it**, always.
- On Linux/Unix, permission to **delete** a file comes from its **folder**, not the file — so anyone with write access to the backup folder can still delete a locked copy, they just have to mean it (`rm -f` rather than `rm`).
- On SMB, a client with write access to the share can clear the read-only attribute.
- For SFTP, DockBack additionally attempts `chattr +i`, a genuine kernel-level immutable flag. It needs privileges the SSH user usually does not have, so it is best-effort — when it fails, the read-only permission still stands and nothing is reported as broken.

If a copy's lock could **not** be applied, DockBack does **not** mark it as locked, and says so in the run log — you will never see an `Immutable` badge on a copy that nothing is protecting.

> **Locked copies occupy disk for the whole period.** They are exempt from pruning, so choose a period you can afford to store. The maximum is 3650 days, and a lock cannot be lifted from the UI once applied — the file can only be freed on the target machine itself.

For genuinely tamper-proof offsite copies, an S3 bucket with Object Lock and an append-only key remains the strongest option; a retention lock on the NAS is a worthwhile second layer, not a replacement.

## Credentials at rest

Destination credentials are encrypted with your master key before they're stored. Test a destination with a real write/read/delete round-trip before saving — see *Testing & capacity*.
