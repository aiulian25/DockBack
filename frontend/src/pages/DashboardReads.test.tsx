import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { api, Coverage, Node } from "../api";
import { ToastProvider } from "../components/Toast";
import { __resetLogStream } from "../lib/logStream";
import Dashboard from "./Dashboard";

// A dashboard read that failed is not a healthy answer: the last fleet stays on
// screen, and coverage that was not read is unknown, never zero.

const FULLY_COVERED = "Every container has a recent backup";
const NOT_READ = "could not be read";
const SERVICE_UNAVAILABLE = 503;

class QuietEventSource {
  onopen: (() => void) | null = null;
  onerror: (() => void) | null = null;
  onmessage: (() => void) | null = null;
  addEventListener() {}
  removeEventListener() {}
  close() {}
}

const server = { id: "n1", name: "alpha", cluster: "", transport: "ssh", address: "alpha.example:22", status: "", last_seen: 1, created_at: 1, reachable: true,
  summary: { total: 4, running: 4, stopped: 0, paused: 0, restarting: 0, stacks_running: 0, stacks_stopped: 0, stacks_errored: 0, cpu_percent: 0, mem_used: 0, mem_total: 0, mem_percent: 0, net_rx: 0, net_tx: 0, events_today: 0, events_total: 0 } } as unknown as Node;
const coverageFor = (...nodeIds: string[]) => ({
  off_machine_destinations: 1, app_off_machine_destinations: 1, unprotected_total: 0, stale_total: 0, running_total: 4, stopped_at_risk_total: 0,
  nodes: nodeIds.map((node_id) => ({ node_id, node_name: "alpha", cluster: "", reachable: true, running: 4, protected: 4, last_backup_at: 1, unprotected: [], stale: [], stopped_at_risk: [] })),
}) as Coverage;

let holder: HTMLDivElement;
let root: Root;

const settle = () => act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
const titled = (fragment: string) => [...holder.querySelectorAll("[title]")].filter((element) => element.getAttribute("title")!.includes(fragment));
const refresh = async () => {
  const button = [...holder.querySelectorAll("button")].find((candidate) => candidate.textContent?.trim() === "Refresh")!;
  await act(async () => button.click());
  await settle();
};

async function openDashboard() {
  await act(async () => root.render(<MemoryRouter><ToastProvider><Dashboard /></ToastProvider></MemoryRouter>));
  await settle();
}

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  vi.stubGlobal("EventSource", QuietEventSource);
  vi.stubGlobal("fetch", vi.fn(async () => new Response("{}", { status: SERVICE_UNAVAILABLE })));
  holder = document.createElement("div");
  document.body.appendChild(holder);
  root = createRoot(holder);
});

afterEach(() => {
  act(() => root.unmount());
  holder.remove();
  __resetLogStream();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("the dashboard when a read fails", () => {
  it("shows coverage as unknown when it could not be read", async () => {
    vi.spyOn(api, "nodes").mockResolvedValue([server]);
    vi.spyOn(api, "coverage").mockRejectedValue(new Error("offline"));
    await openDashboard();

    expect(holder.textContent).toContain("alpha");
    expect(titled(FULLY_COVERED)).toHaveLength(0);
    expect(titled("No stopped container is missing a backup")).toHaveLength(0);
    expect(titled(NOT_READ).length).toBeGreaterThan(0);
    expect(holder.querySelector('[role="alert"]')?.textContent).toContain("Backup coverage could not be read");
  });

  it("shows a server the coverage answer left out as unknown", async () => {
    vi.spyOn(api, "nodes").mockResolvedValue([server]);
    vi.spyOn(api, "coverage").mockResolvedValue(coverageFor("another"));
    await openDashboard();

    expect(titled(FULLY_COVERED)).toHaveLength(0);
    expect(titled(NOT_READ).length).toBeGreaterThan(0);
  });

  it("claims full coverage from a coverage answer that says so", async () => {
    vi.spyOn(api, "nodes").mockResolvedValue([server]);
    vi.spyOn(api, "coverage").mockResolvedValue(coverageFor("n1"));
    await openDashboard();

    expect(titled(FULLY_COVERED)).toHaveLength(1);
    expect(holder.querySelector('[role="alert"]')).toBeNull();
  });

  it("keeps the last fleet when a refresh fails, and says it is out of date", async () => {
    const nodes = vi.spyOn(api, "nodes").mockResolvedValue([server]);
    vi.spyOn(api, "coverage").mockResolvedValue(coverageFor("n1"));
    await openDashboard();

    nodes.mockRejectedValue(new Error("offline"));
    await refresh();

    expect(holder.textContent).toContain("alpha");
    expect(holder.querySelector('[role="alert"]')?.textContent).toContain("server list could not be refreshed");

    nodes.mockResolvedValue([server]);
    await refresh();
    expect(holder.querySelector('[role="alert"]')).toBeNull();
  });

  it("says the servers could not be loaded when the first read fails", async () => {
    vi.spyOn(api, "nodes").mockRejectedValue(new Error("offline"));
    vi.spyOn(api, "coverage").mockRejectedValue(new Error("offline"));
    await openDashboard();

    expect(holder.textContent).toContain("Couldn't load the servers");
    expect(holder.textContent).not.toContain("All systems nominal");
    expect(holder.textContent).not.toContain("Connect New Node");
  });
});

const serverIn = (id: string, name: string, cluster: string) => ({ ...server, id, name, cluster }) as Node;

function clusterChip(label: string): HTMLButtonElement {
  const chip = [...holder.querySelectorAll<HTMLButtonElement>("button[aria-pressed]")].find((button) => button.firstElementChild?.textContent === label);
  if (!chip) throw new Error(`the dashboard has no cluster chip "${label}"`);
  return chip;
}

// WEB-14: the dashboard kept filtering for a cluster that had lost its last
// server and hid the filter, so it showed no server at all.
describe("the cluster filter on the dashboard", () => {
  it("goes back to every cluster when the chosen one has no server left", async () => {
    const nodes = vi.spyOn(api, "nodes").mockResolvedValue([serverIn("n1", "alpha", "edge"), serverIn("n2", "bravo", "core")]);
    vi.spyOn(api, "coverage").mockResolvedValue(coverageFor("n1", "n2"));
    await openDashboard();
    await act(async () => clusterChip("edge").click());
    expect(holder.textContent).toContain("alpha");
    expect(holder.textContent).not.toContain("bravo");

    nodes.mockResolvedValue([serverIn("n1", "alpha", "core"), serverIn("n2", "bravo", "core")]);
    await refresh();

    expect(holder.textContent).toContain("alpha");
    expect(holder.textContent).toContain("bravo");
  });

  it("goes back to every cluster when the chosen one was renamed", async () => {
    const nodes = vi.spyOn(api, "nodes").mockResolvedValue([serverIn("n1", "alpha", "edge"), serverIn("n2", "bravo", "core")]);
    vi.spyOn(api, "coverage").mockResolvedValue(coverageFor("n1", "n2"));
    await openDashboard();
    await act(async () => clusterChip("edge").click());

    nodes.mockResolvedValue([serverIn("n1", "alpha", "edge-sites"), serverIn("n2", "bravo", "core")]);
    await refresh();

    expect(clusterChip("All").getAttribute("aria-pressed")).toBe("true");
    expect(holder.textContent).toContain("alpha");
    expect(holder.textContent).toContain("bravo");
  });

  it("shows only its own servers for a cluster that is called all", async () => {
    vi.spyOn(api, "nodes").mockResolvedValue([serverIn("n1", "alpha", "all"), serverIn("n2", "bravo", "core")]);
    vi.spyOn(api, "coverage").mockResolvedValue(coverageFor("n1", "n2"));
    await openDashboard();

    await act(async () => clusterChip("all").click());

    expect(clusterChip("all").getAttribute("aria-pressed")).toBe("true");
    expect(clusterChip("All").getAttribute("aria-pressed")).toBe("false");
    expect(holder.textContent).toContain("alpha");
    expect(holder.textContent).not.toContain("bravo");
  });
});

