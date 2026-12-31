# The global backup policy

The **backup policy** is one place that governs *where* backups go and *how many* copies are kept. Find it in **Settings → Backup Policy**.

> **Per-cluster and per-node overrides (configure the fleet once).** The Settings policy is the **global default** for every node. A whole **cluster** can override **destinations** and/or **retention** for all its servers at once (**Settings → Clusters →** expand a cluster), and a single node can override them for just itself (**Servers → a node → Backup Policy — this node**) — everything else keeps inheriting. So you set sane defaults once and only adjust the exceptions (e.g. send one noisy node's backups to a bigger destination, or keep more generations for a critical host). A node with no override always tracks the global policy as it changes. Scheduled backups, auto-prune, and the retention preview all respect each node's effective policy.

## Settings

**Default destinations**
The destinations new and scheduled backups are written to by default. Check the ones you want (Local is always included). This is the default selection you'll see pre-ticked when running a manual backup, and it's what scheduled backups use.

**Copies to keep (per container)**
A simple retention count — how many of the newest backups to keep **per container**, regardless of age.

**GFS retention (daily / weekly / monthly / yearly)**
Grandfather-Father-Son retention: keep the **newest backup of each of the most recent N days, weeks, months, and years** (0 = off for that period). It combines with "copies to keep" — a backup is kept if *any* rule keeps it — and the **newest backup is always kept**. This lets you hold, say, 7 dailies + 4 weeklies + 12 monthlies + 3 yearlies without storing every run forever — so a tiny once-a-year archive survives long after the dailies age out.

**Dry-run preview before anything is deleted**
Click **Preview pruning (dry run)** to see exactly which backups the policy on screen would delete (per container, with the space freed) — *without* removing anything and *without* saving it. You can try stricter numbers freely: nothing changes until you save. **Prune now** always applies the **saved** policy, so it is offered only when the preview is for the policy that is saved. If you changed the numbers, save, preview again, then prune. Pruning removes copies from **every** location they live in (local and all destinations).

**Auto-prune after each backup**
When enabled, the same policy is enforced automatically after each successful, verified backup — so old copies don't pile up (locally or offsite). Leave it off if you prefer to prune manually after reviewing the preview.

**Prune on a schedule**
Auto-prune only runs *when a backup runs*, so a container that stops being backed up never reclaims its space. Enable **Prune on a schedule** to run the retention policy **fleet-wide** on its own cadence (e.g. weekly), independent of any backup — reclaiming space even from targets that aren't being actively backed up. It applies the exact same policy as **Prune now**, honors each node's effective policy, and never deletes a copy whose immutable (WORM) lock hasn't expired. A newly-enabled schedule fires at its next window (it doesn't prune the moment you save), and each run is recorded in the audit trail.

A retention rule set on a **single container** counts for both **Prune now** and the scheduled prune, even when every global and per-server number is 0: the preview, the button and the schedule all work out each container's rule the same way. (Earlier versions showed such a rule in the preview, but the button refused and the schedule skipped; after upgrading, a scheduled prune will start removing what that rule says.)

**Pin a backup (keep forever)**
Any single backup can be **pinned** from its row (the pin icon) or its detail drawer. A pinned backup is **exempt from all pruning** — auto-prune, scheduled prune, and "Prune now" all skip it — so a pre-upgrade snapshot survives no matter how the retention counts age out. Unpin it to let the policy manage it again. You can also give a backup a free-text **label** (e.g. `pre-Immich-upgrade`); labels show on the row and are matched by the Backups search box. Pinning never protects against a manual delete — it only exempts the backup from *automatic* retention. A pin counts from the moment DockBack confirms it: if a prune or a delete has already taken that backup, the pin is refused and says so, rather than being accepted for a backup that is on its way out.

**Automatic snapshots have their own budget**
DockBack takes **protective snapshots automatically** before a risky change — when a watched container is stopped, killed, or updated (a new image is pulled), and before a **standalone volume** is overwritten by a restore. These are labelled `auto:` and, without a separate rule, a flappy container, a busy update night, or a few repeated restores could produce enough of them to age your **scheduled** history out of the GFS buckets. So they get their **own** retention class: **Keep newest auto-snapshots** (Settings → Backup Policy, default **3**) keeps that many per target and prunes the rest **before** the GFS rules run — so automatic snapshots can never crowd out the scheduled generations you rely on. Set it to **0** to treat them like any other backup. Pinned auto-snapshots are always kept and don't count against the budget. The **retention preview** tags rows whose pruning includes automatic snapshots with an `auto` badge.

## How retention chooses what to keep

- A backup that **failed verification** doesn't count toward the kept set, so a failed or corrupt run never displaces a good one. The newest backup always stays, even if it failed, as evidence of what happened; older failed ones are pruned. If every backup of a container failed, none is pruned, because one of them may be all that's left.
- The **last healthy backup is always kept**: if your rules would keep nothing verified, the newest backup whose whole chain verified stays too, on top of your count. That can keep more than the number you set, and the preview says so. A chain counts only if a restore would accept it: every backup in it verified, each parent still the exact archive its delta was taken against, and a full backup at the bottom.
- A backup only replaces an older one if it **holds at least as much**. When a newer verified backup left a mount out (a *partial* backup), the newest verified backup that still holds that data stays as well, until a later backup captures everything, or at least everything the older one held. A mount recorded as captured by another container counts as held only while that container has a verified backup of the same path.
- A **write-only** backup verified without its offline key has had its stored bytes checked but its contents never read, so it can't retire the last backup that was read back. Verifying it with the offline key loaded lifts that.
- The **last backup of each kind is kept too**. Some things a backup can hold are not mounts: a **database dump**, an **app-native export**, a **bundled image** and the **project's own files** (your compose file and the files beside it). A newer verified backup that captured every mount but holds no dump does not make the last backup with a dump prunable, and the same goes for each of the others. That backup stays, on top of your count, until a newer verified backup holds that kind as well, and the preview shows it as *the last verified backup holding data that newer ones leave out*.
- A backup with **no verdict yet** (still being verified, or adopted from existing archives and not checked since) counts like any other, but can't displace the last healthy one. If a container has nothing verified at all, the preview tells you.
- Pruning is **per container** (node + container name), so each app keeps its own N most-recent copies.
- Each backup shows its retention state in the UI: **Keep (N gen)** for copies within the limit, **Prunable** for ones that will be removed.

Save with **Save changes**, the bar that appears at the bottom of Settings once something is edited.

## Deleting backups by hand

Automatic pruning aside, you can remove specific backups yourself from **Backups → a node**. Tick the checkboxes on the rows you want gone (or the header checkbox to select the whole page) and click **Delete selected**; a single backup can also be deleted from its detail drawer. Deletion removes the encrypted archive from **every** location it lives in and is **permanent** — it asks for confirmation first, and each removal is recorded in the Audit Trail. A copy held on a destination under an **immutable / WORM object-lock** is left in place until its lock expires — that's the whole point of the lock — so it can survive an accidental delete.

**A backup is only forgotten once no copy of it is left.** If a copy cannot be removed (it is locked, or its destination did not answer), DockBack removes everything else and keeps the backup listed as **Deletion incomplete**. Open the row to see which copy is left and why. DockBack finishes the delete by itself when the lock ends or the destination answers again; you can also **Try again now**, or **Stop tracking** the backup, which leaves that copy where it is for you to remove by hand. A backup that is being deleted can no longer be restored, and it is left out of coverage, retention and success rates. It stays in the list, and in the list's totals, until its last copy is gone.

**A folder whose drive is not mounted cannot say that an archive is gone.** This is a local folder destination that holds nothing at all, or DockBack's own backups folder while it holds nothing but DockBack's own folders. An archive DockBack does not find in such a folder is not taken for removed: the backup stays as **Deletion incomplete** with that reason, and the delete finishes by itself once the drive is back. Automatic pruning follows the same rule. If the folder is empty on purpose, put any file in it and the delete goes through, or use **Stop tracking**.

Two deletes are refused, with the reason:

- a backup that something is reading right now: a restore, a restore drill, a verification, a download or file read, an offsite copy or a key rotation. A restore or file read of an incremental backup also holds every generation under it. Try again when it has finished. Automatic pruning follows the same rule: it leaves such a backup alone and takes it on a later sweep.
- any backup of a container that is **on hold** after a suspected mass-change event (see **Ransomware tripwire**). Clear the hold on the container's page first.
