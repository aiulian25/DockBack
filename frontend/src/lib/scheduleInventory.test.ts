import { describe, expect, it } from "vitest";
import type { Container, ScheduleTarget } from "../api";
import { confirmedMissing, inventoryFailed, inventoryFrom, latestOnly, missingTargets, unresolvedTargets, type NodeInventory } from "./scheduleInventory";

const container = (name: string, stack = ""): Container =>
  ({ id: `${name}-id`, name, image: "", image_id: "", state: "running", status: "", ports: "", stack, service: "", created_at: 0, mounts: [] });

const web: ScheduleTarget = { node_id: "a", container_name: "web" };
const blog: ScheduleTarget = { node_id: "a", stack: "blog" };
const other: ScheduleTarget = { node_id: "b", container_name: "db" };
const targets = [web, blog, other];
const liveOnA = inventoryFrom({ containers: [container("web"), container("blog-app", "blog")] });

describe("missingTargets", () => {
  it("calls nothing missing on a node whose containers could not be read", () => {
    const failed = inventoryFailed(new Error("502"));
    expect(missingTargets(targets, "a", failed)).toEqual([]);
    expect(missingTargets(targets, "a", undefined)).toEqual([]);
    expect(unresolvedTargets(targets, "a", failed)).toEqual([web, blog]);
  });

  it("does not trust the list an unreachable node last reported", () => {
    const stale = inventoryFrom({ containers: [], reachable: false });
    expect(stale.state).toBe("unavailable");
    expect(missingTargets(targets, "a", stale)).toEqual([]);
  });

  it("finds the targets live after a retry and reports none missing", () => {
    expect(missingTargets(targets, "a", liveOnA)).toEqual([]);
    expect(unresolvedTargets(targets, "a", liveOnA)).toEqual([]);
  });

  it("reports a confirmed absence, for containers and stacks, on that node only", () => {
    const emptied = inventoryFrom({ containers: [container("unrelated")], reachable: true });
    expect(missingTargets(targets, "a", emptied)).toEqual([web, blog]);
    expect(missingTargets(targets, "b", inventoryFrom({ containers: [container("db")] }))).toEqual([]);
  });
});

describe("confirmedMissing", () => {
  it("keeps every target of a node that cannot be read again, and removes only what is still absent", async () => {
    const read = async (nodeId: string): Promise<NodeInventory> =>
      nodeId === "a" ? inventoryFailed(new Error("timeout")) : inventoryFrom({ containers: [] });
    const { confirmed } = await confirmedMissing([web, blog, other], targets, read);
    expect(confirmed).toEqual([other]);
  });

  it("drops a candidate whose container is back", async () => {
    const { confirmed } = await confirmedMissing([web, blog], targets, async () => inventoryFrom({ containers: [container("web")] }));
    expect(confirmed).toEqual([blog]);
  });
});

describe("latestOnly", () => {
  it("lets an answer that arrives after a newer request be ignored", () => {
    const requests = latestOnly();
    const first = requests.begin("a");
    const second = requests.begin("a");
    expect(requests.isNewest("a", first)).toBe(false);
    expect(requests.isNewest("a", second)).toBe(true);
    expect(requests.isNewest("b", requests.begin("b"))).toBe(true);
  });
});
