import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { ToastProvider } from "../components/Toast";
import { __resetLogStream } from "../lib/logStream";
import Servers from "./Servers";

// The Servers page loaded its list once. A tab left open on it went on showing a
// node as healthy after the node had stopped answering, and as offline after it
// was back, until somebody reloaded the page (SO-7). These render the real page
// over the real API client and the real shared event stream, and change only
// what the server says.

const NODES_PATH = "/api/nodes";
const CLUSTERS_PATH = "/api/clusters";
const NODE_STATE_EVENT = "node.summary";
const HEALTHY = "Healthy";
const OFFLINE = "Offline";
const RELOAD_WHILE_STREAMING_MS = 60000;
const RELOAD_WITHOUT_STREAM_MS = 8000;

type Listener = (event: MessageEvent) => void;

// One event stream a page has open.
class FakeEventSource {
  static opened: FakeEventSource[] = [];
  onopen: (() => void) | null = null;
  onerror: (() => void) | null = null;
  onmessage: Listener | null = null;
  private readonly named = new Map<string, Set<Listener>>();

  constructor() { FakeEventSource.opened.push(this); }
  addEventListener(name: string, listener: Listener) {
    if (!this.named.has(name)) this.named.set(name, new Set());
    this.named.get(name)!.add(listener);
  }
  removeEventListener(name: string, listener: Listener) { this.named.get(name)?.delete(listener); }
  close() {}

  connect() { this.onopen?.(); }
  drop() { this.onerror?.(); }
  push(name: string, data: unknown) {
    for (const listener of this.named.get(name) ?? []) listener({ data: JSON.stringify(data) } as MessageEvent);
  }
}

// The server's side of every stream that is open, driven by a test. A page that
// opens none hears nothing, which is what the tests are here to notice.
const theServer = {
  acceptsTheStream: () => FakeEventSource.opened.forEach((stream) => stream.connect()),
  dropsTheStream: () => FakeEventSource.opened.forEach((stream) => stream.drop()),
  pushes: (name: string, data: unknown) => FakeEventSource.opened.forEach((stream) => stream.push(name, data)),
};

const listedNode = (id: string, name: string, reachable: boolean) => ({
  id, name, cluster: "", transport: "ssh", address: `${name}.example:22`, status: "", last_seen: 1_700_000_000, created_at: 1_690_000_000, reachable,
});

function reply(body: unknown): Response {
  return { status: 200, ok: true, statusText: "", text: async () => JSON.stringify(body) } as unknown as Response;
}

let holder: HTMLDivElement;
let root: Root;
let fleet: ReturnType<typeof listedNode>[];
let timesTheListWasAskedFor: number;

async function serveFakeApi(path: string): Promise<Response> {
  if (path === CLUSTERS_PATH) return reply({ clusters: [] });
  if (path !== NODES_PATH) throw new Error(`the fake API has no answer for ${path}`);
  timesTheListWasAskedFor += 1;
  return reply(fleet);
}

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval"] });
  vi.stubGlobal("fetch", vi.fn(serveFakeApi));
  vi.stubGlobal("EventSource", FakeEventSource);
  FakeEventSource.opened = [];
  fleet = [listedNode("n1", "nas", true), listedNode("n2", "nuc", true)];
  timesTheListWasAskedFor = 0;
  holder = document.createElement("div");
  document.body.appendChild(holder);
  root = createRoot(holder);
});

afterEach(() => {
  act(() => root.unmount());
  holder.remove();
  __resetLogStream();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

// Lets every reply that is on its way land, without moving the clock on.
const settle = () => act(async () => { await vi.advanceTimersByTimeAsync(0); });
const after = (milliseconds: number) => act(async () => { await vi.advanceTimersByTimeAsync(milliseconds); });

async function openPage() {
  await act(async () => {
    root.render(<MemoryRouter><ToastProvider><Servers /></ToastProvider></MemoryRouter>);
  });
  await settle();
}

async function openPageWithItsStreamUp() {
  await openPage();
  await act(async () => { theServer.acceptsTheStream(); });
  await settle();
}

function rowOf(name: string): string {
  const row = [...holder.querySelectorAll("tbody tr")].find((candidate) => candidate.textContent?.includes(name));
  if (!row) throw new Error(`the page lists no node named "${name}"`);
  return row.textContent ?? "";
}

describe("a tab left open on the Servers page", () => {
  it("shows a node as offline once the server says it has stopped answering, and healthy once it is back", async () => {
    await openPageWithItsStreamUp();
    expect(rowOf("nas")).toContain(HEALTHY);
    const askedBefore = timesTheListWasAskedFor;

    await act(async () => { theServer.pushes(NODE_STATE_EVENT, { node_id: "n1", reachable: false, error: "dial tcp: i/o timeout" }); });

    expect(rowOf("nas")).toContain(OFFLINE);
    expect(rowOf("nuc")).toContain(HEALTHY);

    await act(async () => { theServer.pushes(NODE_STATE_EVENT, { node_id: "n1", reachable: true }); });

    expect(rowOf("nas")).toContain(HEALTHY);
    expect(timesTheListWasAskedFor).toBe(askedBefore);
  });

  it("lists the fleet again when the event stream comes back", async () => {
    await openPageWithItsStreamUp();
    await act(async () => { theServer.dropsTheStream(); });
    await settle();
    fleet = [listedNode("n1", "nas", false), listedNode("n3", "added-elsewhere", true)];

    await act(async () => { theServer.acceptsTheStream(); });
    await settle();

    expect(rowOf("nas")).toContain(OFFLINE);
    expect(rowOf("added-elsewhere")).toContain(HEALTHY);
    expect(holder.textContent).not.toContain("nuc");
  });

  it("lists the fleet again on a slow poll while the stream is up", async () => {
    await openPageWithItsStreamUp();
    fleet = [listedNode("n1", "nas", false)];

    await after(RELOAD_WHILE_STREAMING_MS - 1);
    expect(rowOf("nas")).toContain(HEALTHY);
    await after(1);

    expect(rowOf("nas")).toContain(OFFLINE);
  });

  it("lists it sooner while the stream is down, when the list is all it has", async () => {
    await openPage();
    fleet = [listedNode("n1", "nas", false)];

    await after(RELOAD_WITHOUT_STREAM_MS);

    expect(rowOf("nas")).toContain(OFFLINE);
  });

  it("keeps the nodes it has listed when a reload fails", async () => {
    await openPageWithItsStreamUp();
    vi.stubGlobal("fetch", vi.fn(async () => { throw new TypeError("Failed to fetch"); }));

    await after(RELOAD_WHILE_STREAMING_MS);

    expect(rowOf("nas")).toContain(HEALTHY);
    expect(holder.textContent).not.toContain("Couldn't load servers");
  });
});
