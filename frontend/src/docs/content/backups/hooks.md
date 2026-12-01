# Quiesce hooks (pre/post)

Quiesce hooks let you put an application into a consistent state **just before** its data is captured, and restore normal operation **right after** — even if the backup fails.

## Why

Some apps need a moment of quiet to guarantee a consistent snapshot: flush caches, enter maintenance mode, or briefly pause writes. Hooks run commands inside the container at the right points so the captured files and database represent a single, coherent instant.

## Pre vs post

- **Pre-hooks** run before data capture. If a pre-hook fails, the backup is aborted (so you never store an inconsistent snapshot).
- **Post-hooks** always run once any pre-hook has started — including when a pre-hook fails, since it may already have changed something — and as soon as the capture is done, not after the upload, so the app is out of maintenance before compression and upload begin. If DockBack dies inside the window, they run when it next starts, so write them to be safe to run twice. A post-hook that fails doesn't fail the backup, but it does raise an alert. This way the app is never left in maintenance mode unnoticed. Example: turn Nextcloud maintenance mode **on** in pre, **off** in post.

## Configuring hooks

On a container's detail page, expand **Advanced — Backup Hooks**. Enter the pre and post commands (one per line) and, if needed, the user to run them as. Hooks execute inside the container via the node's `EXEC`/`POST` permissions.

> **Security:** Hook commands run inside the target container with that container's privileges and user — treat them like operator-level shell access and enter only commands you trust. Only a signed-in administrator can set hooks, and the change is protected against cross-site requests. Saving a new or changed command also asks for your **password again** (and your 2FA code, if you use one), so a browser left signed in cannot be used to run commands in your containers. The same applies to an app-native **export profile** and to an **export preset**, which are commands too; a preset supplies them for every container whose image it matches. Saving a form unchanged, or clearing commands, asks for nothing.

> Hooks require a shell in the target container. Containers built `FROM scratch`/distroless (no `/bin/sh`) can't run shell hooks — capture their data with the standard volume/dump strategy or an app-native export instead.

## Auto-detected hooks

For some well-known images, sensible hooks are suggested automatically so you don't have to write them from scratch. Review and adjust them to your needs before relying on them.
