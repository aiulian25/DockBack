import { describe, expect, it } from "vitest";
import type { Node, NodeSummary } from "../api";
import { nodeReloadInterval, withNodeSummary } from "./nodeUpdates";

const node = (id: string, reachable: boolean, error?: string): Node => ({
  id, name: `node ${id}`, cluster: "", transport: "ssh", address: `${id}.example:22`,
  status: "", last_seen: 1700000000, created_at: 1690000000, reachable, error,
});

const summaryWithRunning = (running: number): NodeSummary => ({
  running, stopped: 0, paused: 0, restarting: 0, total: running, images: 0, volumes: 0, networks: 0, stacks: 0,
  stacks_running: 0, stacks_stopped: 0, stacks_errored: 0, cpu_percent: 0, mem_used: 0, mem_total: 0, mem_percent: 0,
  net_rx: 0, net_tx: 0, events_today: 0, events_total: 0,
});

describe("a node's pushed state", () => {
  it("shows a node that has stopped answering as offline, and leaves the others as they were", () => {
    const first = node("a", true), second = node("b", true);

    const shown = withNodeSummary([first, second], { node_id: "b", reachable: false, error: "dial tcp: i/o timeout" });

    expect(shown).toEqual([first, { ...second, reachable: false, error: "dial tcp: i/o timeout" }]);
    expect(shown?.[0]).toBe(first);
  });

  it("shows a node that answers again as healthy, without the old error", () => {
    const summary = summaryWithRunning(3);

    const shown = withNodeSummary([node("a", false, "dial tcp: i/o timeout")], { node_id: "a", reachable: true, summary });

    expect(shown?.[0].reachable).toBe(true);
    expect(shown?.[0].error).toBeUndefined();
    expect(shown?.[0].summary).toBe(summary);
  });

  it("keeps what the event does not carry", () => {
    const listed = { ...node("a", true), host_key_changed: true };

    const shown = withNodeSummary([listed], { node_id: "a", reachable: false });

    expect(shown?.[0]).toMatchObject({ name: "node a", address: "a.example:22", last_seen: 1700000000, host_key_changed: true });
  });

  it("changes nothing for a node the list does not hold", () => {
    const listed = [node("a", true)];

    expect(withNodeSummary(listed, { node_id: "gone", reachable: false })).toEqual(listed);
  });

  it("leaves a list that has not loaded yet unloaded", () => {
    expect(withNodeSummary(null, { node_id: "a", reachable: false })).toBeNull();
  });
});

describe("how often an open page reloads its nodes", () => {
  it("reloads sooner while the event stream is down", () => {
    expect(nodeReloadInterval(true)).toBe(60000);
    expect(nodeReloadInterval(false)).toBe(8000);
  });
});
