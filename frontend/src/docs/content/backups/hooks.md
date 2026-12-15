# Quiesce hooks (pre/post)

Quiesce hooks let you put an application into a consistent state **just before** its data is captured, and restore normal operation **right after** — even if the backup fails.

## Why

Some apps need a moment of quiet to guarantee a consistent snapshot: flush caches, enter maintenance mode, or briefly pause writes. Hooks run commands inside the container at the right points so the captured files and database represent a single, coherent instant.

## Pre vs post

- **Pre-hooks** run before data capture. If a pre-hook fails, the backup is aborted (so you never store an inconsistent snapshot).
- **Post-hooks** always run once any pre-hook has started — including when a pre-hook fails, since it may already have changed something — and as soon as the capture is done, not after the upload, so the app is out of maintenance before compression and upload begin. If DockBack dies inside the window, they run when it next starts, so write them to be safe to run twice. A post-hook that fails doesn't fail the backup, but it does raise an alert, and the window stays listed until it is closed (see below). This way the app is never left in maintenance mode unnoticed. Example: turn Nextcloud maintenance mode **on** in pre, **off** in post.

## When the window cannot be closed

DockBack records the window before the first pre-hook runs. If that record cannot be written, no hook runs and the backup fails: a hook that put the app into maintenance could not be undone after a restart that nothing remembers. The same rule applies before a container is paused or stopped for the copy, and before an in-place restore starts.

A post-hook that fails is also kept under **Logs → Alerts → Unfinished cleanup**, with what failed, until the window is closed:

- **Built-in hooks** (such as Nextcloud maintenance mode off) are safe to repeat, so DockBack runs them again by itself: after a minute, then at growing intervals of up to an hour, 30 attempts in all over about a day. After that it stops and waits for you.
- **Your own post-hooks** are run once. If one failed, or DockBack stopped while they were running, it does not run them a second time by itself, because it cannot know what running them twice does. Check the app, then choose **Try again** to run them now, or **Dismiss** once you have dealt with it.

The next backup of the same container replaces an older entry, because its post-hooks run after whatever the older one left.

The same list holds a container that DockBack paused or stopped for a backup and could not bring back, which it keeps retrying on the same schedule, and a restore that a restart interrupted. An interrupted restore is never resumed and its container is never started automatically, since its data may be partly restored; dismiss the entry once you have checked the app.

## Configuring hooks

On a container's detail page, expand **Advanced — Backup Hooks**. Enter the pre and post commands (one per line) and, if needed, the user to run them as. Hooks execute inside the container via the node's `EXEC`/`POST` permissions.

> **Security:** Hook commands run inside the target container with that container's privileges and user — treat them like operator-level shell access and enter only commands you trust. Only a signed-in administrator can set hooks, and the change is protected against cross-site requests. Saving a new or changed command also asks for your **password again** (and your 2FA code, if you use one), so a browser left signed in cannot be used to run commands in your containers. The same applies to an app-native **export profile** and to an **export preset**, which are commands too; a preset supplies them for every container whose image it matches. Saving a form unchanged, or clearing commands, asks for nothing.

> Hooks require a shell in the target container. Containers built `FROM scratch`/distroless (no `/bin/sh`) can't run shell hooks — capture their data with the standard volume/dump strategy or an app-native export instead.

## Auto-detected hooks

For some well-known images, sensible hooks are suggested automatically so you don't have to write them from scratch. Review and adjust them to your needs before relying on them.
