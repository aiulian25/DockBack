# Volumes-only or database-only

A backup can hold volume/bind data, a database dump, or both. Depending on what went wrong, you may want to bring back only the database or only the files. This page says where that choice is made.

## What a restore does with each kind of backup

There is no switch in the restore drawer for "volumes" or "database". What a restore does is decided by what the backup holds:

- A **database container's** backup is restored from its **consistent dump**: the engine is stopped, its data directory is wiped so it starts fresh, and the dump is imported over a local connection. The raw data files are not copied back.
- An **application container's** backup has its volume and bind **files** restored from `volumes.tar`: the container is stopped for a consistent write, the data is unpacked through a helper container, and it is started again.
- An application that **bundles its own database server** in the same container gets both together, files and dump, because either half alone leaves it unusable.
- An **app-native** backup is restored through the application's own **importer** (see *App-native exports*).

## Restoring only the database, or only the files

Applications usually keep the two in **separate containers** of one stack, a database service and an application service, and each has its own backup. That is where the choice is made:

- A bad data migration corrupted the database, but the uploaded files are fine → restore the **database service** only.
- Files were deleted or corrupted, but the database is healthy → restore the **application service** only.

Two ways to do it:

1. **Stack restore, some services.** On the stack's restore page untick the services you do not want. The ones left out are not stopped, restarted or written to. See *One-click stack restore*.
2. **One container's backup.** On the **Backups** page open that container's backup and restore it. Only that container is touched.

An application whose services only make sense together (Immich is one) cannot be split this way: its rows stay ticked, and the server refuses a subset.

Inside **one** container's backup there is nothing to choose between. A single backup that holds both files and a dump belongs to an application with a bundled database, and those are restored together.

**Files only** on the stack restore page is something else again: it puts back the stack's compose file, `.env`, project files and missing single-file binds, and touches no service and no data.

> **For API callers.** The restore request has `volumes` and `database` fields, and the web UI always sends both as true. The combinations are not independent switches: with `database` true a backup that holds a dump is restored from the dump whatever `volumes` says, and with `database` false the same backup has only its captured files written back, which for a database container means its raw data files and not a consistent dump. Leave both true unless you know which of these you are asking for.

For a container that no longer exists at all, DockBack recreates it first — see *Disaster recovery*.

## Partial backups are labelled honestly

Some data is deliberately left out of a backup — most often a **large bind mount** (e.g. a media library) that's excluded by default because it's better handled separately. When that happens, the backup carries a **Partial** badge on the Backups list and in its details, with a *"Not captured"* list naming each excluded mount and why. This means a near-empty backup can never quietly look like a complete one: you always know exactly what a restore will and won't bring back. To start capturing an excluded mount, tick it in the container's backup options and run a new backup.

A backup is **also** marked Partial when a selected bind mount contained **files the backup reader couldn't access** — a permission/ownership mismatch, typically a UID/GID difference or an NFS share exported with `root_squash`. Those unreadable files are silently missing from the copy, so DockBack records the mount under *"Not captured"* with a *"permission denied"* reason rather than letting the backup look complete. To fix it, align the host directory's ownership with the user the container runs as (or the export's squash setting) and run a new backup; once the reader can read every file, the mount is captured in full and the Partial badge clears.
