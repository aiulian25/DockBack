# A remote Linux server (no SSH)

You can add a remote Docker host **without enabling SSH** by running the same `docker-socket-proxy` on it. DockBack then sees only the Docker API calls the proxy allows, never a shell.

That API is still powerful. With `CONTAINERS` and `POST` allowed, anyone who reaches the proxy's port can create a container that mounts the server's root filesystem. **The port is root on that server**, with no password and no encryption. So it must be reachable from the DockBack host and nothing else:

- **Bind it to a private overlay address** (WireGuard or Tailscale), as below. That keeps it off your LAN. See *Reach nodes over Tailscale / WireGuard* to set one up.
- **Then let only DockBack reach it.** Every other device on the overlay can reach that address too: another laptop, a phone, anything compromised. Step 2 gives the Tailscale ACL and the WireGuard firewall rule.
- **No overlay, or can't limit it?** Use *Connect over SSH* or *Connect over daemon mTLS* instead. Both authenticate DockBack and encrypt the connection.

## 1. Run the socket-proxy, bound to the overlay address

On the remote machine, create a `compose.yml` and replace `<overlay-ip>` with the server's WireGuard or Tailscale address. Compose refuses to start until you do, so this file can't publish the port on every interface by accident.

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

Bring it up:

```bash
docker compose up -d
```

> Project: [tecnativa/docker-socket-proxy](https://github.com/tecnativa/docker-socket-proxy).
>
> `POST` and `EXEC` are required so DockBack can take consistent database dumps and perform restores. Without them you get read-only inventory but backups of databases and all restores will fail.

Never publish it as `"2375:2375"` or on `0.0.0.0`: that puts it on every interface, the LAN and the internet included. A host firewall won't save that setup. Docker adds its own rules for published ports, and traffic to them skips UFW's usual rules, so `ufw deny 2375` does not block a published port. See Docker's [Docker and ufw](https://docs.docker.com/engine/network/packet-filtering-firewalls/#docker-and-ufw).

## 2. Let only DockBack reach the port

The binding keeps the port off your LAN, not off the overlay. Every other device on your tailnet or WireGuard network can still reach it, and any one of them could take over this server. Allow only the DockBack host.

**Tailscale.** In the admin console, tag this server `tag:docker-host` and the DockBack host `tag:dockback` (**Machines** → the machine → **Edit ACL tags**). Then in **Access Controls** add:

```jsonc
{
  "tagOwners": {
    "tag:dockback": ["your-login@example.com"],
    "tag:docker-host": ["your-login@example.com"]
  },
  "acls": [
    { "action": "accept", "src": ["tag:dockback"], "dst": ["tag:docker-host:2375"] }
  ]
}
```

A rule can only add access, never take it away, so no other rule may reach this port. Tailscale's default policy lets every device reach every port (`"dst": ["*:*"]`). Replace that rule with rules that list what each device really needs, or every device on the tailnet can still reach port `2375`. Use the ACL rather than a firewall rule on the server: Tailscale's own firewall rules accept tailnet traffic, and may do so before Docker's are consulted.

**WireGuard.** On this server, add a rule to `DOCKER-USER`, the chain Docker consults before its own rules for published ports (UFW never sees that traffic). Replace `<dockback-overlay-ip>` with the DockBack host's WireGuard address:

```bash
sudo iptables -I DOCKER-USER -p tcp -m conntrack --ctorigdstport 2375 --ctdir ORIGINAL ! -s <dockback-overlay-ip> -j DROP
```

It drops every connection to port `2375` that does not come from DockBack. Keep `--ctdir ORIGINAL`: without it the rule also drops DockBack's answers. The rule is lost on reboot unless you save it, for example on Debian or Ubuntu with `sudo apt install iptables-persistent` and then `sudo netfilter-persistent save`.

**Another overlay** (Netbird, ZeroTier and the like): use its access rules the same way, with only the DockBack host allowed and only on port `2375`.

**Can't do any of these?** Don't use the socket-proxy. Use SSH or daemon mTLS, which make DockBack prove who it is.

## 3. Check who can reach it

Do this before adding the node, and again after the server's next reboot. On the server, the port must be listening on the overlay address only:

```bash
sudo ss -ltnp | grep 2375
```

You should see `<overlay-ip>:2375`, never `0.0.0.0:2375` or `[::]:2375`.

From the DockBack host, it must answer:

```bash
curl -s -m 5 http://<overlay-ip>:2375/version
```

From another machine that is **not** the DockBack host, aimed at the server's ordinary LAN address, it must fail (time out or be refused):

```bash
curl -s -m 5 http://<server-lan-ip>:2375/version
```

From another device on the overlay that is **not** the DockBack host (a laptop or phone on the same tailnet or WireGuard network), it must fail too:

```bash
curl -s -m 5 http://<overlay-ip>:2375/version
```

If either of the last two commands prints a version, stop and fix it before going on: the binding for the first, step 2 for the second.

## 4. Add the node in DockBack

1. **Servers → Add Node**.
2. **Transport** — *Remote socket-proxy (tcp)*.
3. **Address** — `tcp://<overlay-ip>:2375`.
4. **Test Connection** → **Add Node**.
