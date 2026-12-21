# Socket-proxy permissions explained

DockBack never talks to the raw Docker socket. All Docker access goes through a `tecnativa/docker-socket-proxy` that whitelists only the API groups DockBack needs. This is true for the bundled local sidecar and for any remote proxy you set up.

## The whitelist DockBack uses

```yaml
CONTAINERS: 1   # list / inspect containers
IMAGES: 1       # inspect images; pull-by-digest for the volume sidecar & restore
DISTRIBUTION: 1 # ask a registry whether an image is still there (nothing is downloaded)
VOLUMES: 1      # inventory volumes
NETWORKS: 1     # inventory networks (and recreate)
EXEC: 1         # run database dumps, hooks, and restore imports inside containers
VERSION: 1      # Docker API version negotiation
INFO: 1         # what the daemon is: storage, runtimes, data root
EVENTS: 1       # the daemon's event stream
PING: 1         # is the daemon reachable
POST: 1         # allow mutating calls: create / start / stop / exec / wait
```

These eleven are the whole list for the bundled proxy: `docker-compose.yml` names every one of them, and the proxy refuses every group it does not name.

## Why each one

- **CONTAINERS / IMAGES / VOLUMES / NETWORKS** — discovery and the configuration captured in the manifest, plus image re-pull on restore.
- **EXEC + POST** — the powerful pair. They let DockBack run commands *inside* containers (consistent DB dumps, quiesce hooks) and perform restores (create/start/stop/wait). **Without them you get read-only inventory and all database backups + restores fail.**
- **VERSION / INFO** — negotiation, and what DockBack shows and checks about the daemon itself.
- **DISTRIBUTION** — lets the daemon ask a registry what an image reference resolves to, without downloading it. DockBack uses it to say, before a restore, whether the image can still be pulled, and to notice a tag that now points somewhere else. It is the one group you can leave out: those two checks then say they could not ask.
- **EVENTS / PING** — the daemon's event stream, which is how the inventory refreshes when a container starts, stops or is removed instead of being polled, and the check that a server is reachable. The proxy's image lets these two through unless it is told otherwise. They are written out so that the list above is everything the proxy lets through, and nothing is allowed by default.

## What's deliberately *not* enabled

Anything outside this list is refused, for example swarm, secrets, plugins, image builds and system-wide operations. That narrows what a mistake or a bug in DockBack can reach.

It does **not** stop the proxy from being host root. `CONTAINERS` and `POST` together let a caller create a container that mounts the host's root filesystem, or runs privileged, and start it. Anyone who can reach a proxy with this whitelist can take over that host. Treat its port exactly like the raw Docker socket: reachable from DockBack and nothing else.

## Hardening the deployment

- The raw socket is mounted **read-only** into the proxy only, never into DockBack.
- **Keep Docker Engine patched on every node: 29.5.1 or later.** The proxy chooses which API calls get through, but it passes those calls to the daemon unchanged, so a daemon bug reachable through them is not stopped by it. 29.5.1 fixes the `docker cp` archive flaws (CVE-2026-41567, CVE-2026-41568, CVE-2026-42306), and 29.3.1 the AuthZ and plugin-privilege ones (CVE-2026-34040, CVE-2026-33997). Check a node with `docker version --format '{{.Server.Version}}'`.
- DockBack talks to the local proxy over a **private, internal-only** Docker network.
- For remote proxies, **bind the port to a private overlay address** (WireGuard or Tailscale), never to all interfaces, **and let only DockBack reach it** with a Tailscale ACL or a WireGuard firewall rule: the binding keeps the port off the LAN, not off the rest of the overlay. Then check that other machines are refused (*Connecting Servers → A remote Linux server*). UFW is not enough: Docker's rules for published ports skip UFW's usual ones.
- The DockBack app container itself runs **non-root, read-only rootfs, all Linux capabilities dropped, `no-new-privileges`**, and under a **custom seccomp allow-list** (`deploy/seccomp.json`) that permits only the syscalls a static Go/SQLite server needs — stricter than Docker's default. Remove that one `security_opt` line to fall back to the default profile.

## Ready-to-use compose for a remote node

Run this on any host (or NAS) you want DockBack to manage, then add it as a *Remote socket-proxy (tcp)* node pointing at `tcp://<overlay-ip>:2375`. Replace `<overlay-ip>` with the host's WireGuard or Tailscale address; Compose refuses to start until you do. Project: [tecnativa/docker-socket-proxy](https://github.com/tecnativa/docker-socket-proxy).

```yaml
services:
  socket-proxy:
    image: tecnativa/docker-socket-proxy:0.3.0@sha256:9e4b9e7517a6b660f2cc903a19b257b1852d5b3344794e3ea334ff00ae677ac2
    restart: unless-stopped
    ports:
      - "<overlay-ip>:2375:2375"
    environment:
      CONTAINERS: 1
      IMAGES: 1
      VOLUMES: 1
      NETWORKS: 1
      EXEC: 1
      VERSION: 1
      INFO: 1
      EVENTS: 1
      PING: 1
      POST: 1
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock:ro
    networks:
      - dback_internal
    security_opt:
      - "no-new-privileges:true"

networks:
  dback_internal:
    driver: bridge
```

> This port is root on that host, and every device on the overlay can reach it until you let only DockBack in (*A remote Linux server → Let only DockBack reach the port*). Before adding the node, check from another device on the overlay and from another machine on your LAN that the connection is refused (*A remote Linux server → Check who can reach it*). No overlay, or can't limit it? Use SSH or daemon mTLS instead.

This file leaves `DISTRIBUTION` out. A node set up from it works in full, except that DockBack cannot ask a registry on its behalf: before a restore there it can only say whether the image is already on that machine. Add `DISTRIBUTION: 1` to the list to have the registry asked too.

## Volume sidecar image pinning

Backups run a tiny helper container — the **volume sidecar** — on each managed server, attached to the target with `--volumes-from …:ro`. That means it runs **with read access to the data being backed up**, so which image it is matters.

DockBack records the image's **digest** the first time it runs a sidecar on a server, and **refuses to run a different one** afterwards. This is the same trust-on-first-use posture SSH host keys already get: the first use establishes what is trusted, and any later change is refused rather than accepted silently.

Without it, a repushed or hijacked `alpine:3.20` tag would simply be pulled and executed on every one of your servers, with no visible symptom.

Two more things limit what a wrong image could do:

- **Changing the image, or re-pinning it, asks for your password again.** A browser left signed in cannot swap it.
- **Helper containers run with no network** and with only the capabilities that copying files needs (no raw sockets, no changing user, no new privileges). They hand their result back over the Docker connection, so they have nowhere else to send it. That includes the hardware probe behind the Machine page, which reads the host read-only, and the check a restore runs on a compose file with Docker Compose itself: a compose file that includes something from another machine is reported as one Compose could not resolve, and nothing is fetched. The GPU probe has no network either; its capabilities are left to the GPU runtime.
- **A helper is given what it works on, and not the folder around it.** A backup's helper gets the container's own volumes and folders, read-only. Some containers mount the Docker socket, or a folder that holds it, such as the machine's root, `/var`, `/var/run` or `/run`: an agent that manages Docker, a monitor that watches the machine. No helper of such a container's backup or restore is given that mount. The helper gets the container's other volumes and folders, one by one, and a backup does not hold the socket or such a folder. A backup made by an earlier version may hold one: a restore leaves that part out, leaves what the machine has there as it is, and says so in its log. One file of that part is not put back either: the request is refused. The helper that rebuilds a stack folder gets that folder, so it cannot write to the stack beside it. The one that reads your compose file or `.env` gets that one file, read-only. The ones that check which bind-mount folders a machine has, and how much room a restore's folder has, get those folders read-only, hold no capability at all and run as nobody: they can read there only what every user of that machine may read. The check for bind-mount folders is never given the Docker socket, or a folder that holds it, such as the machine's root: when a container mounts one of those, DockBack asks Docker itself whether the machine has it, and no helper is made. Three cases get more, each the least that can do the job. A single file that a container mounts by itself is written by way of the folder it is in, because a file is replaced through its folder. The free-space check for a folder that does not exist yet is given the nearest folder above it that does, read-only and as nobody, because a check must not create the folder it asks about. And the hardware probe behind the Machine page reads the whole host, read-only.

### What you see

Each server's page shows **Volume sidecar image** with its reference and pinned digest. Before the first backup it reads *"Not pinned yet — pins on the first backup"*.

If the image changes, the backup **fails and the image is not run**, and you get a **critical alert**. The message distinguishes two very different situations:

- *"the volume sidecar image changed since it was pinned"* — the same reference now resolves to different content. If you didn't cause that, treat it as a possible supply-chain compromise.
- *"the volume sidecar image was changed from X to Y"* — the configured reference itself changed, which is usually something you did on purpose.

### Re-pinning

After deliberately changing the image, use **Re-pin** on the server's page. That clears the pin so the next backup records what is present.

Re-pin does **not** accept a digest you supply — the pin must always be something DockBack observed itself, or the refusal could be waved through with an attacker's value. The action is confirmed, and recorded in the audit trail as `node.sidecar.repin`.

### Pinning the reference too

You can go further and pin the reference itself, so the tag can never be re-resolved at all:

```
docker inspect --format='{{index .RepoDigests 0}}' alpine:3.20
# then in .env:
DOCKBACK_SIDECAR_IMAGE=alpine@sha256:…
```

The per-node pin still applies on top, so a change is caught either way.
