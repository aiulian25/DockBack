import { describe, expect, it } from "vitest";
import addNodeDialog from "../components/AddNodeModal.tsx?raw";

// A Docker API port published with no address listens on every interface. The
// socket-proxy DockBack asks for allows container creation, so whoever reaches
// that port owns the host, and Docker's own rules for published ports skip a host
// firewall such as UFW. Every copy-ready snippet must name the address.
const DOCKER_API_PORT = "237[56]";
const PUBLISH_ON_EVERY_INTERFACE = new RegExp(
  `(^\\s*-\\s*["']?|\\s-p\\s+)(0\\.0\\.0\\.0:|\\[::\\]:)?${DOCKER_API_PORT}:${DOCKER_API_PORT}\\b`,
  "m",
);

// The same in-app articles Docs.tsx loads, plus the Add Node dialog's Copy snippet.
const guidance: Record<string, string> = {
  ...(import.meta.glob("./content/**/*.md", { query: "?raw", import: "default", eager: true }) as Record<string, string>),
  "components/AddNodeModal.tsx": addNodeDialog,
};

// Binding the proxy to an overlay address keeps it off the LAN, not off the overlay:
// every other device on the tailnet or WireGuard network can still reach the port. So
// guidance that hands out the proxy must make "let only DockBack reach it" a step, and
// its check must try the port from another overlay device, not only from the LAN.
const PUBLISHES_THE_PROXY = /:2375:2375/;
const LETS_ONLY_DOCKBACK_IN = /only DockBack/i;
const CHECKS_FROM_ANOTHER_OVERLAY_DEVICE = /another device on the overlay/i;

// The WireGuard rule the help gives, proven in a network namespace: DockBack's address
// passes, any other is dropped, and without --ctdir ORIGINAL DockBack's own replies are
// dropped too.
const DOCKER_USER_RULE = /iptables -I DOCKER-USER -p tcp -m conntrack --ctorigdstport 2375 --ctdir ORIGINAL ! -s <dockback-overlay-ip> -j DROP/;
const TAILSCALE_RULE = /"src": \["tag:dockback"\], "dst": \["tag:docker-host:2375"\]/;

describe("remote node guidance", () => {
  it("never publishes the Docker API on every interface", () => {
    const offenders = Object.keys(guidance).filter((file) => PUBLISH_ON_EVERY_INTERFACE.test(guidance[file]));
    expect(offenders).toEqual([]);
  });

  it("recognises the publications it forbids", () => {
    for (const unsafe of [`      - "2375:2375"`, `      - 2375:2375`, `      - "0.0.0.0:2375:2375"`, `docker run -p 2376:2376 x`]) {
      expect(PUBLISH_ON_EVERY_INTERFACE.test(unsafe), unsafe).toBe(true);
    }
    expect(PUBLISH_ON_EVERY_INTERFACE.test(`      - "<overlay-ip>:2375:2375"`)).toBe(false);
    expect(PUBLISH_ON_EVERY_INTERFACE.test(`      - "10.10.0.2:2375:2375"`)).toBe(false);
  });

  it("makes every copy of the proxy reachable by DockBack alone", () => {
    const offering = Object.keys(guidance).filter((file) => PUBLISHES_THE_PROXY.test(guidance[file]));
    expect(offering.length).toBeGreaterThan(0);
    for (const file of offering) {
      expect(LETS_ONLY_DOCKBACK_IN.test(guidance[file]), `${file} must say to let only DockBack reach the port`).toBe(true);
      expect(CHECKS_FROM_ANOTHER_OVERLAY_DEVICE.test(guidance[file]), `${file} must check from another overlay device`).toBe(true);
    }
  });

  it("gives the rules that let only DockBack in, on Tailscale and on WireGuard", () => {
    const article = guidance["./content/nodes/remote-linux.md"];
    expect(TAILSCALE_RULE.test(article), "Tailscale ACL").toBe(true);
    expect(DOCKER_USER_RULE.test(article), "WireGuard DOCKER-USER rule").toBe(true);
  });
});
