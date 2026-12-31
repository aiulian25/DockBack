import { describe, expect, it } from "vitest";
import { mountDiscovery, mountsToSend } from "./mountSelection";

const data = { destination: "/data" };

describe("mountsToSend", () => {
  it("sends nothing while the mounts are unread", () => {
    expect(mountsToSend(mountDiscovery(null, ""), new Set())).toBeUndefined();
  });

  it("sends nothing after a failed read, so the remembered selection is used and kept", () => {
    const failed = mountDiscovery<typeof data>(null, "502 Bad Gateway");
    expect(failed).toEqual({ state: "failed", reason: "502 Bad Gateway" });
    expect(mountsToSend(failed, new Set())).toBeUndefined();
  });

  it("sends the selection once the mounts are read", () => {
    expect(mountsToSend(mountDiscovery([data], ""), new Set(["/data"]))).toEqual(["/data"]);
  });

  it("sends a deliberate empty selection as an empty list", () => {
    expect(mountsToSend(mountDiscovery([data], ""), new Set())).toEqual([]);
    expect(mountsToSend(mountDiscovery([], ""), new Set())).toEqual([]);
  });

  it("uses a successful retry, not the earlier failure", () => {
    expect(mountDiscovery([data], "502 Bad Gateway").state).toBe("read");
  });
});
