# Disaster recovery (recreate a container)

DockBack can restore a container **even if it no longer exists** — deleted, lost with its host, or being rebuilt on a fresh server. This is true disaster recovery, not just data restore.

> **Recovery runbook.** The **Recovery** page auto-generates a step-by-step disaster-recovery runbook from your real backup metadata — the correct restore order (databases first, extensions to reinstall, then app volumes), where every copy lives, key-recovery steps, and the last proven-restore date per service. Print it to PDF or download it as Markdown and keep a copy **off** this machine, so you have the plan even if DockBack is down.

## Starting from nothing: the recovery guide on the dashboard

The hardest part of a total loss is not any one step — it is knowing the **order**, at the worst possible moment. A brand-new DockBack that has no nodes you added and no backups now says so, and lays the sequence out on the dashboard:

1. **Restore DockBack's own backup.** This is first because it brings back everything else at once: every node and its credentials, the entire backup catalog, your settings, destinations and admin account. Upload the archive you kept off-box, or add the destination it was pushed to and fetch the newest one from there. DockBack restarts into the restored state.
2. **Check the destinations still resolve.** The restored catalog *describes* archives that live on your destinations. Confirm each one still connects and holds what the catalog expects — a destination that moved, or whose credentials were rotated, is the difference between having a catalog and having a recovery.
3. **Rebuild each machine you lost.** The Recovery page now lists every node from the restored catalog with the order to bring its services back, and a node whose hardware is gone can be rebuilt onto a different host from the same backups.

The guide **remembers where you are across the restart** that step 1 causes — which is the point at which a note in the database would have been thrown away, since the restore replaces that database. When DockBack comes back it picks up at step 2 by itself.

It appears only on an instance that holds nothing. Connecting a node or taking a backup ends it, and the **×** dismisses it for good if you are simply setting up something new rather than rebuilding something old. Nothing in it runs on its own: every step opens an existing screen and waits for you.

**New backups on the rebuilt machine wait for one step from you.** The restored catalog records the old backups' archives in DockBack's backups folder, and on a new machine that folder holds none of them. A backups drive that is not mounted looks exactly the same, so DockBack writes no new backup there: each one fails with that reason, before anything is captured. Until then, a check of an old backup's local archive says it could not be reached and leaves the backup as it was. A delete or a prune of an old backup removes its copies on the destinations and then stays as **Deletion incomplete**, because the local archive it lists could not be seen. Once the folder is the one you mean to keep, put any file in it and backups run again. From then on the folder is taken at its word: a check of an old backup finds its local archive gone and fails it, although the copy on your destination is whole. So restore what you need from the destinations first.

## Sharing the runbook

In a real incident you often need to hand the restore plan to a helper — a colleague, a family member, or future-you on a phone — who has **no DockBack login**. The **Share link** button on the Recovery page mints a link that opens a **redacted, read-only** copy of the runbook without any credentials.

- **Choose how long it lives** — **1 hour**, **24 hours**, or **7 days**. The link stops working the instant it expires.
- **It's signed, not a secret store.** The token is an HMAC over the link id + expiry using your master key, verified statelessly — a tampered or expired token simply returns *Not found*. Nothing about the runbook is embedded in the link itself.
- **Revoke any time.** The dialog lists your active links; **Revoke** kills one immediately (it then returns *Not found* on the next open).
- **What's redacted.** The shared page shows the **restore order, service and stack names, image references, copy locations (names/types), and the recovery notes** — everything a helper needs to act. It **omits**: the **master-key fingerprint** and key posture, **node addresses**, internal node ids, and per-copy **detail** strings. The shared page also states plainly that the actual restore still needs the master encryption key, which only you hold.
- **Not indexed, not cached.** The page is served with `no-store` and `noindex`, and the endpoint is rate-limited per IP.

Every **mint**, first **view**, and **revoke** is written to the *Audit trail*.

## How it works

Every backup stores the container's full configuration in `config/inspect.json`. When you restore and the target container is missing, DockBack:

1. **Provides the exact image that was running**: from this host when it is still here (or was just loaded from the bundled `image.tar`), otherwise pulled by its recorded digest.
2. **Recreates the container** with its saved configuration — env, ports, mounts/volumes, networks, restart policy, healthcheck.
3. **Restores the data** (volumes and/or the consistent database dump) into the recreated container.
4. **Starts it.**

The result is the container running again with its original configuration and data.

## Is the image still available?

A recreate uses the exact image the backup ran: the one still on this host, or the one pulled by its recorded digest. It falls back to the tag only when the tag still names that same image. When the recorded image is gone and the tag now names a **different** one, the recreate **stops before removing anything** and says so. An application can migrate older data to a newer version beyond going back; Uptime Kuma 2 did exactly that to a backed-up version 1. To go ahead anyway, tick **Allow a newer image** in the restore drawer. Otherwise, load the image (or re-back up with the image bundled) and restore the recorded version, then upgrade later. DockBack surfaces all of this **before** you rely on the backup:

- **On a backup** (Backups → open a backup → Manifest), **Check restore readiness** verifies the image is obtainable right now — present locally, still pullable by digest/tag, or bundled — without pulling anything. A green *Image ready* or an amber warning tells you where you stand.
- **In the runbook** (Recovery), any service whose image is **only referenced by a tag and isn't bundled** is flagged *image not bundled*, because a restore then depends on that tag still existing in its registry.

The fix is the existing **Also save the container image** option: re-back up with it enabled and the image travels inside the archive (`image.tar`), so the restore needs no registry at all and works fully offline. A backup made with that option is always ready.

## Using it

Just restore the backup as usual (*Restore by version & source location*). If the target doesn't exist, DockBack detects that and recreates it automatically — the live log shows "recreating from backup (disaster recovery)".

## First: freeze the evidence

Before restoring anything after a disaster, press **Freeze evidence** on the node's page. It downloads one JSON file describing how every container there is put together: the full `docker inspect` record for each, with environment variables reduced to their **names** and logging-option values removed, plus the node's networks and volumes. It asks for your password like an export, because commands and labels can still carry secrets.

It's the record you'd otherwise rebuild by hand. On the night that prompted it, DockBack's own compose file was gone with everything else, and DockBack was rebuilt from `docker inspect` while its container still ran.

## Files only: the folder is gone, the containers still run

The common disaster isn't a dead machine. It's a deleted folder: a stack manager or a stray `rm -rf` removes `~/docker/<stack>`, and every container keeps running on files that no longer have a path. Tick **Files only** in the restore drawer, for one container or a whole stack, to put back exactly what the folder held:

- your **compose file** and **`.env`**, with the reconstruction beside them (see below);
- the project's **other files**: scripts, READMEs, extra env files (see *What a backup holds* below);
- every **single-file bind** that is missing, such as a key or a licence, with its recorded owner and mode. It goes to the path the container mounts it from now, even if a redeploy has moved it since the backup.

A full restore writes single-file binds the same way, to where the container mounts them. It stops the container first: if the container can't be stopped, the restore fails before any file is written. A file that can't be written also fails the restore.

No container is stopped, restarted or changed, and **nothing that exists is overwritten**. A file still there is kept as it is, and the log says so. That includes a compose file or `.env` you edited after the backup: they aren't renamed aside or replaced, and the backup's copies stay in the archive. A full restore is different, because it puts back what the stack ran from: a different file there is renamed aside, never deleted.

If any file can't be written, the files-only restore **fails** and names each one, instead of reporting success.

Files only brings back **no data**. A bind-mounted data folder that was deleted is still held open by its running container, so it looks fine until that container restarts onto an empty folder. The restore names every such folder in its log. Run a full restore for those before the container restarts.

### What a backup holds of the project folder

Besides your compose file(s) and `.env`, every backup of a compose container carries the rest of its project folder (`config/project-folder.tar`). It leaves out what doesn't belong:

- every **bind-mounted path** inside it, because the volume data has its own capture (or was deliberately left out);
- `.git`, `node_modules`, `__pycache__` and `.cache`, at any depth;
- anything listed in a **`.dockbackignore`** in the project folder. It works like `.gitignore`: `*.log` matches at any depth, and `/build` or `cache/data` match from the folder's root.

The project archive is capped at 64 MiB. Smaller files are captured first, so a large unmounted file does not displace small configuration files and scripts. Files that do not fit, or could not be read, are listed as configuration omissions. The backup is marked partial and its confidence is capped at C; the restore plan names the gaps. A file that grows during capture can still cause the bounded archive to be skipped, with the reason recorded.

For a standalone `docker run` container, set the **`dockback.project-dir`** label to the absolute path of its deployment directory to include unmounted configuration and scripts beside its data. This is an explicit opt-in: only that directory is captured, with the same bind exclusions, ignore file and budget as a Compose project. Without that label, only Docker's recorded configuration and the selected mounts are captured.

Every declared Compose and environment input is recorded in source order. Missing inputs are named explicitly. When a restore rebuilds the stack folder (full or files only), project-local inputs are restored at their recorded relative paths, including inputs captured separately from the project archive. For multiple or nested inputs, `DOCKBACK_COMPOSE_COMMAND.txt` records a manual command with every `-f` and `--env-file` in source order; DockBack does not execute it. A project started with a single named environment file, such as `env/deploy.env`, gets that file back at that path and nowhere else: DockBack does not also write it as the folder's `.env`, which the project never had and which would change what Compose reads the next time it runs without that flag. Existing files are preserved, and differing input contents make the restore incomplete. Inputs outside the project root are retained in the archive where readable for manual extraction, and the plan names that remaining work.

## Rebuild the on-host stack folder (compose file + directory)

If you keep each stack in its own directory — e.g. `/opt/docker/<stack>/` holding a `docker-compose.yml` and the app's config folders — a plain recreate brings the **container** back but doesn't reproduce that tidy on-host layout: Docker only makes the exact bind-mount folders it needs, and the compose file stays inside the backup.

**Restore project files on the host** is selected by default for a Compose stack or container and for standalone containers with an explicitly captured project folder. It works on the original host and on another host, including when the container is restored in place. DockBack:

- **creates the stack directory** on the target host,
- **writes your own compose file and `.env` from the backup** into it — or, when the backup holds no original compose file, the one DockBack rebuilds from the container's configuration — and
- owns what it writes to **match the stack directory**, so a folder that is yours stays yours, and
- puts back **the project's other files** the backup holds (scripts, READMEs, config), adding only what is missing.

**When the folder is brand new, it isn't left to root.** A folder that is gone is created by Docker a moment before DockBack writes into it — as root, because that is what Docker does. That would hand you a stack folder you need `sudo` to edit, on the one machine where you are most likely to be editing it. So when the folder reads as root, DockBack gives it, what it writes into it and the project files it puts back to the first of these it knows: your pinned `uid:gid` for the container if you set one, then **the owner the folder had when the backup was made**, then the ids the image declares. A whole stack has one folder for all its services, so a restore of a whole stack asks every service for the first two before it reads the ids any of them declares, and the first service in its restore order that has an answer gives it. A backup made by a release up to v2.37.0 does not record the folder's owner. If none of the three is known, the folder stays root's and the restore log says so.

**On another machine, name the folder's owner.** A user id means a user on the machine that made the backup; on the machine you restore to, the same number can belong to someone else, or to no one (compare `id -u` on both). The restore dialogs therefore have a **Folder owner on this machine** field, written as `uid:gid`, shown when *Restore project files on the host* is ticked. A new folder, its compose file, its `.env` and the project files put back go to that owner before any answer in the list above. DockBack remembers it per machine, so you type it once. On a node reached over SSH it is filled in from the account DockBack signs in with; on any other node, run `id` there and type the two numbers. Leave it empty to keep the list above. The data folders inside keep the owners their containers need.

A folder that already exists under an owner of its own keeps that owner. For one that an earlier restore left with the wrong owner, change it once by hand, without `-R`:

```bash
sudo chown "$(id -un):$(id -gn)" <folder> <folder>/docker-compose.yml <folder>/.env
```

The helper that does this is given the stack directory and nothing else, so it cannot read or write the stacks beside it. It cannot see who owns the folder that holds them either, which is why the owner comes from you or from the list above and not from that folder.

It's deliberately safe:

- It writes **the filename `docker compose` will actually read** — the name this stack was deployed from, or the one already in the folder if that differs. A file whose name has to be passed with `-f` every time is a file that quietly stops being the one anybody edits.
- **Your own file is the one Compose runs.** When the backup holds your original compose file, it's written under that name, and DockBack's reconstruction goes beside it as `docker-compose.dockback.yml`, which Compose ignores unless you pass it with `-f`. Only when the backup has no original does the reconstruction take the name. Then read it before relying on it: it's built from the container's runtime configuration, so `env_file`, profiles and comments aren't in it, and its secrets are moved to the `.env` as `${VAR}`.
- It **never destroys** an existing file. If a different one is already there, it is **renamed aside** to `<name>.pre-dockback-restore-<timestamp>` first, and the log names both paths. If the file already matches, nothing is written or renamed at all — running a restore twice converges instead of leaving a backup behind each time.
- Compose and environment files written by the configuration restore use **mode 600**. Other project files keep their recorded modes, including executable scripts. Bind mounts keep their service-specific modes and owners.
- The target directory comes from the recorded Compose working directory or the explicit standalone project directory. A standalone backup without a recorded project directory uses `‹base›/‹container-name›/` with the base from the restore panel.
- If DockBack cannot complete the requested host-file recovery, it reports **Incomplete** and keeps the recovered services in place. The log names the missing files or permission failures.
- Writes are strictly validated — DockBack refuses system paths (`/etc`, `/usr`, `/var/lib`, …) and anything too shallow to be a real stack directory.

The live log names the exact path it wrote and the ownership it applied. This works per-container, for a whole stack, and for a whole-node restore.

## Remap the machine IP (cross-host)

A service that pins itself to the **old** host's IP address often won't come up on a new machine. The classic case is a published port bound to a specific address — e.g. `10.168.1.10:8080` — which **fails to start** on a host that doesn't own that IP ("cannot assign requested address"). Old IPs also hide in environment variables (advertise/URL settings) and `extra_hosts` entries.

Tick **Remap machine IP** in the restore panel to fix this as part of the restore. When the container is recreated, DockBack rewrites the **source** machine's IP to the **target** machine's IP in:

- published-port host IPs,
- environment variables,
- `extra_hosts` entries, and
- the reconstructed compose file (when you're also reconstructing the host layout).

The two IP fields are **prefilled** from the node addresses (when a node is addressed by IP) and you can edit either — useful when a node is reached by hostname, so its IP isn't known automatically. It's **opt-in** and precise:

- Only **exact** matches of the source IP are changed — remapping `10.168.1.1` never touches `10.168.1.10`.
- **IPv6 works the same way.** An address is matched as a whole in any spelling of it, inside URL brackets or not: remapping `2001:db8::1` changes `http://[2001:db8::1]:8080/` and never touches `2001:db8::1:2`, which is another machine.
- **Between IPv4 and IPv6**, URL brackets follow the address: an IPv6 target gains them where it sits before a port or in a URL (`http://192.0.2.1:8080/` becomes `http://[2001:db8::2]:8080/`), and an IPv4 target loses them. A port binding and an extra-host entry take the bare address.
- A port stays bound to a **specific interface** (the target's IP); DockBack never quietly widens a binding to all interfaces.
- Every substitution is written to the restore log, so you can see exactly what changed.

> Set the **target** IP to an address that actually exists on the new host (the prefilled value is the target node's own IP). If you point it at an IP the host doesn't have, the bind will still fail — now with your chosen address.

## Remap stack paths (cross-host)

The same class of problem exists for **folders**: a recreated container keeps its bind mounts' original **host paths**, so restoring onto a machine organized differently silently reproduces the *old* machine's layout — Docker auto-creates directories like `/home/olduser/docker/<stack>/data` on a host whose stacks live under `/opt/stacks`.

Tick **Remap stack paths** in the restore panel to move everything to the new machine's layout in one step. When the container is recreated, DockBack rewrites the old base directory to the new one in:

- every **bind mount's host source** (`/opt/docker/app1/data` → `/opt/stacks/app1/data`),
- the **reconstructed compose file's** volume paths (when you're also reconstructing the host layout), and
- the **stack folder location** itself, so the compose file and the data land together under the new base.

The **From** base is prefilled with the parent of the stack's recorded compose folder; the **To** base with your reconstruction base directory. It's **opt-in** and precise:

- Only **exact prefix** matches move — remapping `/opt/docker` never touches `/opt/dockerx`, a container-side path after a bind's `:` separator, or a path merely containing the base (like `/mnt/opt/docker`).
- **Named volumes are never touched** — they're recreated by name on the target as always.
- The target base is validated against the same **protected system roots** the host reconstruction refuses (`/etc`, `/usr`, `/var/lib`, …) — a remap can never point a stack into a system directory.
- Every substitution is written to the restore log.

With the toggle off, restores behave exactly as before.

## The stack's `.env` moves with it

A compose file that reads `${DOMAIN}` holds no domain — the value is in the `.env` beside it. DockBack captures that file too (on every kind of node, alongside the compose file, into the encrypted archive) and writes it back on a restore **through the same remaps**: the IP, the domain and the path rewrites all apply to it.

This matters more than it sounds. Without it, a cross-host restore recreated the containers with a correctly remapped environment — and then the first `docker compose up` re-read the old `.env` and put the previous address straight back. The pair you run has to agree with the containers, or the containers lose.

When your original Compose file is restored, its `.env` gets only the remaps you requested. This matters for services that use `env_file: .env`, since Compose passes every entry in that file to the service. DockBack keeps values needed by its comparison file in a separate `docker-compose.dockback.env` with mode `0600`.

When a remap is switched on and finds **nothing** to change, the log says so as a **warning**, not a quiet note. On a machine that has just moved, "the old address does not appear" almost never means the address was already right — it means the value reaches the container through a `${VAR}`, so the message names the file to look in.

Older backups may lack the original `.env`. Check for missing inputs with `docker compose config -q` and supply any missing values before redeploying. A new backup captures the current files.

## Restoring onto a new server

1. Connect the new server as a **node** (*Connecting Servers*).
2. Make sure the backup's destination is reachable from DockBack (it usually already is — your offsite copy).
3. Restore the backup targeting the new node; DockBack recreates the container there. **Reconstruct stack folder on host** is ticked for you, so the `‹stack›/docker-compose.yml` layout is rebuilt on the new machine, and **Remap machine IP** (above) if any service is pinned to the old host's address.

## Whole stacks

To bring back a multi-container application (app + database + sidecars) in the correct order, use *One-click stack restore*.

## Whole node (run the runbook)

When you've lost or are rebuilding an entire host, the **Recovery** page has a **Restore entire node** button per node. It executes the runbook's computed order in one action: it recreates and restores **every** service on that node from its latest backup — **databases first** (each proven healthy before anything that depends on it starts), then the applications — snapshotting each service's current state first so a bad restore can roll back. Progress streams live on the page.

**Rebuilding onto a different machine.** *Restore entire node* recreates everything back onto the node it belongs to — which is not much help when that node is the thing you lost. **Rebuild onto another node…** beside it opens the same plan with a target picker: choose any reachable node and the whole runbook executes there instead, in the same proven order, while the original node is left untouched. The picker starts empty and the original node is not in it: nothing is sent until you choose where the rebuild goes. The services listed in the dialog are the ones that run, on the node the dialog names.

It carries the cross-host options the stack dialog has always had, and for the same reasons: **reconstruct the stack folders** on the new host, **remap the machine IP** (both ends filled in from the two nodes' addresses when you leave them blank — if neither can be derived, the rebuild refuses rather than silently remapping nothing), and **remap the stack paths** to the new machine's layout. Each project's old base directory is read from *its own* recorded layout, because one machine's projects rarely share one; a project that records none keeps its paths rather than failing the rebuild.

A **compose project is restored as one step**, through the same stack path the stack dialog uses — so it keeps its own dependency order, its handling of applications whose services are only meaningful together, and the single merged compose file written at the end. The trade-off is worth stating: ordering is stack-at-a-time rather than every database on the machine before every application. Within a project nothing changes, and each service still passes its health gate before the next starts.

**You see the plan first.** Clicking the button opens the exact sequence the run will execute — every service numbered in restore order, which backup it comes from, how old it is, and whether that backup is verified. Nothing is confirmed until you have read it.

**Anything it cannot restore is named there, not discovered part-way.** A service the whole-node run has no way to handle is marked in the plan with the reason, and the run **will not start** while one is listed. Either restore that service on its own first, or tick **Skip these and restore the rest** — an explicit choice, with the affected services named, and the skipped ones stated in the first line of the run log.

The usual reason is a **write-only** backup: it is sealed to your offline keypair. Paste that key into the **Offline private key** box the plan shows and those services stop being blocked and join the run; leave it blank and they are simply left out. The key is used for that one run and is never saved, logged, or written to the audit trail — which records only that a key was supplied. The other is a database whose recorded environment could not re-initialise an empty data directory — the same check the single-container restore makes before it wipes anything.

Because a restore is destructive it takes each affected stack's exclusive lock for the duration, so it can't overlap a backup or another restore of the same stack (you'll get a clear "already in progress" message if one is). If any container on the node is marked **protected**, the run asks for your password before it starts. If a service fails to come up healthy, the run **stops** at that service — the ones already restored stay up, the rest are left untouched — and raises a high-priority alert, so you never end up with apps started against a database that didn't come back.

## Network topology is restored, not reinvented

A recreate used to put the container on a **bare bridge network**: whatever custom networks it was attached to were created with a default subnet and nothing else. Three things went missing, none of them visibly:

- the **subnet**, so an address a service had pinned in its own configuration no longer existed on the network it came back on;
- the container's **static IP**, so anything referring to it by address broke;
- the **`internal`** flag, so a network deliberately cut off from the outside came back with internet access — a silent loss of isolation.

DockBack now records each attached network's full definition at backup time — driver, subnet, gateway, IP range, `internal`/`attachable`/IPv6 flags, driver options and labels — along with **this container's own address and DNS aliases**. On a disaster-recovery restore those networks are recreated with their recorded properties, and the container is reattached at the address it had.

You can see what was recorded on any backup: open it and look for **Networks** in the Manifest panel.

### What is deliberately not done

**An existing network is never modified.** If the network already exists on the target host but differs — a different subnet, say — DockBack leaves it exactly as it is and writes a warning naming each difference. Changing a live network's subnet would disrupt every other service on it, and restoring one container has no business doing that. Recreate it by hand if the difference matters.

**A pinned address that cannot be honored falls back rather than failing.** If the recorded IP is already taken, or outside the subnet this host's network uses, the container is attached with a dynamic address and the log says so:

```
Network: could not reattach stack_backend at 172.20.0.5 (…) — connected with a dynamic address instead
```

A container that is *reachable but at the wrong address* is recoverable; one that never came back is not. The warning is there so you know to correct it.

**A network the container cannot be put back on stops the restore, and nothing is replaced.** That address fallback is the only one. Before the existing container is removed, DockBack asks Docker which networks the new one is on and whether each of them exists. If one is missing, because Docker refused the attachment or the network is not there and could not be created, the new container is removed again, the existing one keeps its name and keeps running, and the restore fails naming the network and Docker's reason. Fix the network (create it by hand if DockBack is not allowed to) and restore again.

**Only pinned addresses are restored.** A container that took whatever address Docker handed it stays dynamic — recording the lease it happened to hold would make it fail to restore the moment that address was in use.

**Isolated clones get none of this.** A clone deliberately has no network and never claims the original's addresses.

### A logging driver the target host does not have

A container is recreated with the logging driver it was captured with. If that driver is a plugin the target host has not installed — or a name that daemon simply does not know — the create is refused outright, and in a stack restore that ends the whole run at whichever service hits it first:

```
Service "db" failed: recreate container: creating container "Wiki.js-DB":
error looking up logging plugin db: plugin "db" not found
```

That trade is wrong in an obvious direction. A logging driver decides where the container's stdout is written; it has nothing to do with its data, and the daemon's default works everywhere. So DockBack drops it, recreates the container with default logging, and says exactly what it dropped:

```
this container was captured using the "db" logging driver, which this host cannot
provide — it was recreated with the daemon's default logging instead. Its data is
unaffected and nothing else changed.
```

Install the driver on the new host and recreate the container if its logs need to keep going to the same place. The restore plan also flags a non-default logging driver **before** you start, under the service that uses it.

### Your compose file, and the reconstruction beside it

At backup time DockBack reads the compose file(s) the stack was deployed from, and the `.env` beside them, straight from the host, on every kind of node. Both go into the encrypted archive. When the restore rebuilds the stack folder:

- **`docker-compose.yml`** (or whatever name the stack was deployed from) is **your own file**, byte for byte, with only the remaps you asked for applied. It's the file `docker compose` runs.
- **`.env`**, mode `600`, contains the captured project settings with any requested remaps.
- **`docker-compose.dockback.yml`** describes the restored containers for comparison. If DockBack also wrote **`docker-compose.dockback.env`**, check that pair with `docker compose --env-file docker-compose.dockback.env -f docker-compose.dockback.yml config -q`. Keep both files private. A normal `docker compose up -d` uses your project files.

DockBack creates these files with mode `0600`. A full restore keeps a different existing primary file under a timestamped name. Files-only recovery leaves existing files in place.

**Redis and Valkey after Compose teardown.** During full stack recovery with project files, DockBack can give a recreated broker a named volume when its snapshot would otherwise live in the container layer or an anonymous image volume. For a standard original Compose file, keep the generated `compose.override.yaml` alongside it. Plain `docker compose down` followed by `docker compose up -d` will reconnect the same external volume. If you supply `-f`, include `-f compose.override.yaml` last. Keep that Docker volume when cleaning up unused resources.

If the project already uses a different override or an explicit file list, check the restore log before redeploying. DockBack reports when it cannot safely add the mapping. Add the named volume shown in the log as an external volume for the indicated service at `/data`. Existing bind mounts and explicitly named volumes keep their original configuration. Avoid `down -v` when you need to retain project data.

A conventional single-input layout is **checked with Docker Compose** in a short-lived helper on the selected host. For ordered inputs, use the recovered command with `config -q` in place of `up -d` to validate the whole set before redeploying.

The automatic check reports invalid files and compares the service configuration hashes when available. A move can change a bind path and cause Compose to recreate that service. Even when hashes match, changes to images, networks or overrides can affect the deployment. Check that required data is on persistent mounts before replacing containers. After running `docker compose up -d`, check `docker compose ps` and read and write data through the application.

Anything Compose warns about, such as a variable that isn't set and would become blank, is quoted in the same line. The helper is the official Docker CLI image (a 67 MB download), pinned to one version for every machine. DockBack fetches it when it's needed and removes it again afterwards, unless the machine already had it. If it can't be fetched, the log says the files went unchecked, and the restore carries on.

When the backup holds **no** original compose file (it couldn't be read at backup time), the reconstruction takes the compose file's name instead, but only if Docker Compose accepts it. One that Compose rejects goes beside the folder as `docker-compose.dockback.yml` for you to fix, and the compose file already there (if any) is left alone. A restore that covers only part of a project, because services were left out or have no backup, puts back your own files where they are missing, leaves a file that is already in the folder as it is, and never writes a reconstruction of the part.

### What the reconstruction is

The reconstruction is synthesized from `docker inspect`: a faithful record of what was **running**, not of what you wrote.

- **Values are resolved.** The reconstruction references extracted secrets as `${VAR}`. It uses `docker-compose.dockback.env` when it sits beside your original Compose file, or `.env` when it is the primary file. Literal dollar signs are escaped as `$$`.
- **The image is pinned to what actually ran.** Image defaults (`PATH` and the like) are left out unless the container overrode them.
- **The stack's own networks** are declared under the names Compose gave them, with their recorded subnets. **Networks it only joins** (a proxy network another stack owns) are `external: true`, so Compose joins them instead of creating copies.
- **Named volumes** are declared `external: true` by their real names. After a restore the data is already in them.
- **Not reproducible from a running container:** `pull_policy`, `env_file`, profiles, `build` and comments. Anything else the container runs with that Compose can't express, such as a non-default logging driver, is listed on its service under `x-dockback-not-written`.

It's a valid Compose file for the cases DockBack's own end-to-end drill checks. Still, read it before relying on it, especially on another host.

**Updating a side container** (tika, gotenberg, a database) is the ordinary compose workflow either way: change the tag, run `docker compose up -d`, and only that service is recreated.

## NFS- and CIFS-backed volumes keep their backing store

A named volume created with the `local` driver and NFS options — `type=nfs,o=addr=…,device=:/export` — used to be recreated on restore as a **plain empty local volume**. The restored data then went to local disk instead of the NAS, with nothing to indicate it.

DockBack now records each named volume's **driver options and labels**, and creates the volumes with those options **before** recreating the container. That ordering is the fix: Docker auto-creates a missing named volume as a plain local one the instant a container references it, so anything done afterwards is too late.

The Manifest panel shows the driver type beside each volume — `app_data (nfs)` — so you can see what a restore will need before you start one.

### Credentials are deliberately not stored

CIFS/SMB volumes usually carry a password in their options (`o=username=backup,password=…`). DockBack **does not record it**.

The reason is where the manifest goes: the copy written beside every archive is **readable by default**, so it travels in the clear to S3, SMB, WebDAV and SFTP. A password recorded there would be exposed on every destination the backup reaches. Everything else in the mount specification *is* kept — the share, the NFS version, the user id — so only the secret itself is missing.

When a volume's options included a credential, the backup lists it under **Volume credentials** and the restore **refuses to create that volume**, with a message naming it. Create it by hand with its full options first, then restore — DockBack will then use it. Half-creating it would produce a volume that fails to mount, or quietly falls back to local disk, which is the failure this whole feature exists to prevent.

### An existing volume is never modified

If the volume already exists but with a different driver or different options, the restore reports the difference and stops before it changes anything:

```
Volume: volume app_data exists with different driver options
(device recorded as ":/export/app", host has ":/export/other")
— restoring into it would write to the wrong backing store
```

Docker offers no way to change a volume's options, and silently reusing one backed by different storage is exactly the wrong-place failure being fixed. So the container that mounts it is not recreated and none of its data is written: mounting the volume would put the backup's data on that other storage. The same applies when the node does not answer whether the volume exists, and when a volume's credential was withheld and you have not created it by hand yet. Fix or create the volume, then run the restore again. In a stack restore the message names the service; the others are not affected by this check.

Backups taken before this feature recorded no options and restore exactly as they did before.
