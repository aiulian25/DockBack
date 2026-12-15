import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import type { WaitingBackup } from "../api";
import { __resetLogStream } from "../lib/logStream";
import { BACKUP_STATUS_EVENT, waitingReloadInterval, WAITING_ROWS_SHOWN_AT_FIRST } from "../lib/waitingBackups";
import WaitingBackupsCard from "./WaitingBackupsCard";

// Nothing listed the backups that were queued and had not started (SO-5), and no
// page could cancel one. These render the real card over the real API client and
// the real shared event stream, and change only what the server says. The notices
// the card raises are caught here: the page around the card is what shows them.

const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn(), undo: vi.fn(), action: vi.fn() };
vi.mock("./Toast", () => ({ useToast: () => toast }));

const WAITING_LIST_PATH = "/api/backups/queue";
const CANCEL_PATH = /^\/api\/backups\/([^/]+)\/cancel$/;
const ASKING = "POST";
const NOW_MS = 1_700_000_000_000;
const NOW_SECONDS = NOW_MS / 1000;
const SEVEN_HOURS = 7 * 3600;
const LONG_QUEUE = 12;
const OK = 200;
const ACCEPTED = 202;
const SUCCESS_BELOW = 300;
const NOT_THERE = 404;
const SERVER_IS_DOWN = 502;
const REFUSAL = "no queued or running backup with that id";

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
  push(name: string, data: unknown) {
    for (const listener of this.named.get(name) ?? []) listener({ data: JSON.stringify(data) } as MessageEvent);
  }
}

const theServer = {
  acceptsTheStream: () => FakeEventSource.opened.forEach((stream) => stream.connect()),
  saysABackupStarted: (id: string) => FakeEventSource.opened.forEach((stream) => stream.push(BACKUP_STATUS_EVENT, { backup_id: id, status: "running" })),
};

function waiting(over: Partial<WaitingBackup> = {}): WaitingBackup {
  return {
    id: "b1", node_id: "n1", node_name: "nas", target: "nextcloud", schedule_id: "nightly", schedule_name: "Nightly",
    queued_at: NOW_SECONDS - SEVEN_HOURS, not_before: NOW_SECONDS - SEVEN_HOURS, attempt: 1, ...over,
  };
}

const queueOf = (length: number) => Array.from({ length }, (_, index) => waiting({ id: `b${index}`, target: `container-${index}` }));

function reply(status: number, body: unknown): Response {
  return { status, ok: status >= OK && status < SUCCESS_BELOW, statusText: "", text: async () => JSON.stringify(body) } as unknown as Response;
}

// An answer the server has not given yet, and the way to let it give it.
function notAnsweredYet() {
  let answer = () => {};
  const answered = new Promise<void>((resolve) => { answer = resolve; });
  return { answered, answer };
}

let holder: HTMLDivElement;
let root: Root;
let queue: WaitingBackup[];
let serverAnswers: boolean;
let timesTheListWasAskedFor: number;
let cancelsAskedFor: string[];
let cancelIsRefused: boolean;
let cancelIsAnswered: Promise<void>;

// The server takes a backup it cancels off its queue, as DockBack does.
async function serveCancel(id: string): Promise<Response> {
  cancelsAskedFor.push(id);
  await cancelIsAnswered;
  if (cancelIsRefused) return reply(NOT_THERE, { error: REFUSAL });
  queue = queue.filter((backup) => backup.id !== id);
  return reply(ACCEPTED, { status: "canceling" });
}

async function serveFakeApi(path: string, request?: RequestInit): Promise<Response> {
  const cancel = CANCEL_PATH.exec(path);
  if (cancel && request?.method === ASKING) return serveCancel(cancel[1]);
  if (path !== WAITING_LIST_PATH) throw new Error(`the fake API has no answer for ${path}`);
  timesTheListWasAskedFor += 1;
  if (!serverAnswers) return reply(SERVER_IS_DOWN, { error: "bad gateway" });
  return reply(OK, { waiting: queue });
}

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval", "Date"] });
  vi.setSystemTime(NOW_MS);
  vi.stubGlobal("fetch", vi.fn(serveFakeApi));
  vi.stubGlobal("EventSource", FakeEventSource);
  FakeEventSource.opened = [];
  Object.values(toast).forEach((raised) => raised.mockClear());
  queue = [];
  serverAnswers = true;
  timesTheListWasAskedFor = 0;
  cancelsAskedFor = [];
  cancelIsRefused = false;
  cancelIsAnswered = Promise.resolve();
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

async function openCard() {
  await act(async () => { root.render(<WaitingBackupsCard />); });
  await settle();
}

async function openCardWithItsStreamUp() {
  await openCard();
  await act(async () => { theServer.acceptsTheStream(); });
  await settle();
}

// What a row says of its backup: its name and server, the line under them, and the
// warning once it is asked about. The row's buttons are beside this.
const rowsListed = () => [...holder.querySelectorAll("li")].map((row) => row.firstElementChild?.textContent ?? "");
const targetsListed = () => rowsListed().map((row) => row.split("on nas")[0]);
const button = (label: string) =>
  [...holder.querySelectorAll("button")].find((candidate) => candidate.textContent?.trim() === label) as HTMLButtonElement | undefined;
const cancelButtonOf = (target: string) =>
  holder.querySelector(`button[aria-label="Cancel the backup of ${target} on nas"]`) as HTMLButtonElement | null;
const warning = () => holder.querySelector('[role="alert"]')?.textContent ?? "";

// A press, and the replies it sets off: a cancel is followed by a read of the list.
async function press(pressed: HTMLButtonElement | null | undefined) {
  await act(async () => { pressed!.click(); });
  await settle();
}

describe("WaitingBackupsCard", () => {
  it("shows nothing while nothing waits", async () => {
    await openCard();

    expect(timesTheListWasAskedFor).toBe(1);
    expect(holder.textContent).toBe("");
  });

  it("names the container that waits, its server, the schedule that queued it and how long it has waited", async () => {
    queue = [waiting()];

    await openCard();

    expect(holder.querySelector("h2")?.textContent).toBe("1 backup waiting to start");
    expect(rowsListed()).toEqual(["nextcloudon nasWaiting 7 h · queued by the schedule Nightly"]);
  });

  it("lists the backups in the order the server gives them, which is the order they start in", async () => {
    queue = [waiting({ id: "by-hand", target: "db", schedule_id: undefined, schedule_name: undefined }), waiting({ id: "scheduled" })];

    await openCard();

    expect(targetsListed()).toEqual(["db", "nextcloud"]);
  });

  it("shows the first of a long queue, and the rest once asked", async () => {
    queue = queueOf(LONG_QUEUE);
    await openCard();
    expect(holder.querySelector("h2")?.textContent).toBe(`${LONG_QUEUE} backups waiting to start`);
    expect(rowsListed()).toHaveLength(WAITING_ROWS_SHOWN_AT_FIRST);

    await press(button(`Show all ${LONG_QUEUE}`));

    expect(rowsListed()).toHaveLength(LONG_QUEUE);
    expect(button(`Show the first ${WAITING_ROWS_SHOWN_AT_FIRST}`)).toBeDefined();
  });

  it("reads the list again at once when the server says a backup started", async () => {
    queue = [waiting({ id: "first", target: "db" }), waiting({ id: "second" })];
    await openCardWithItsStreamUp();
    const askedBefore = timesTheListWasAskedFor;
    queue = [waiting({ id: "second" })];

    await act(async () => { theServer.saysABackupStarted("first"); });
    await settle();

    expect(timesTheListWasAskedFor).toBe(askedBefore + 1);
    expect(targetsListed()).toEqual(["nextcloud"]);
  });

  it("finds a backup that was queued since, which no event announces, on its timer", async () => {
    await openCardWithItsStreamUp();
    expect(holder.textContent).toBe("");
    queue = [waiting()];

    await after(waitingReloadInterval(true));

    expect(rowsListed()).toHaveLength(1);
  });

  it("goes away once the last waiting backup has started", async () => {
    queue = [waiting()];
    await openCardWithItsStreamUp();
    queue = [];

    await act(async () => { theServer.saysABackupStarted("b1"); });
    await settle();

    expect(holder.textContent).toBe("");
  });

  it("keeps the list it has when the server cannot be read, and puts it right at the next read", async () => {
    queue = [waiting()];
    await openCard();
    serverAnswers = false;
    queue = [];

    await after(waitingReloadInterval(false));
    expect(rowsListed()).toHaveLength(1);

    serverAnswers = true;
    await after(waitingReloadInterval(false));
    expect(holder.textContent).toBe("");
  });
});

describe("cancelling a waiting backup from the card", () => {
  it("asks before it cancels, and says what cancelling means", async () => {
    queue = [waiting()];
    await openCard();

    await press(cancelButtonOf("nextcloud"));

    expect(cancelsAskedFor).toEqual([]);
    expect(warning()).toContain("This backup will not run.");
    expect(button("Keep")).toBeDefined();
    expect(button("Cancel backup")).toBeDefined();
  });

  it("leaves the backup waiting when it is kept", async () => {
    queue = [waiting()];
    await openCard();
    await press(cancelButtonOf("nextcloud"));

    await press(button("Keep"));

    expect(cancelsAskedFor).toEqual([]);
    expect(warning()).toBe("");
    expect(cancelButtonOf("nextcloud")).not.toBeNull();
    expect(rowsListed()).toHaveLength(1);
  });

  it("cancels the backup once that is confirmed, says so, and reads the list again", async () => {
    queue = [waiting(), waiting({ id: "b2", target: "db" })];
    await openCard();
    const askedBefore = timesTheListWasAskedFor;
    await press(cancelButtonOf("nextcloud"));

    await press(button("Cancel backup"));

    expect(cancelsAskedFor).toEqual(["b1"]);
    expect(toast.success).toHaveBeenCalledWith("Canceled the backup of nextcloud on nas.");
    expect(toast.error).not.toHaveBeenCalled();
    expect(timesTheListWasAskedFor).toBe(askedBefore + 1);
    expect(targetsListed()).toEqual(["db"]);
  });

  it("sends one cancel, however often it is pressed before the server has answered", async () => {
    queue = [waiting(), waiting({ id: "b2", target: "db" })];
    const server = notAnsweredYet();
    cancelIsAnswered = server.answered;
    await openCard();
    await press(cancelButtonOf("nextcloud"));
    await press(button("Cancel backup"));
    expect(button("Cancel backup")!.disabled).toBe(true);
    expect(button("Keep")!.disabled).toBe(true);
    expect(cancelButtonOf("db")!.disabled).toBe(true);

    await press(button("Cancel backup"));
    expect(cancelsAskedFor).toEqual(["b1"]);

    await act(async () => { server.answer(); });
    await settle();
    expect(targetsListed()).toEqual(["db"]);
    expect(cancelButtonOf("db")!.disabled).toBe(false);
  });

  it("says why when the server does not cancel it, reads the list again and puts the question away", async () => {
    queue = [waiting()];
    await openCard();
    cancelIsRefused = true;
    const askedBefore = timesTheListWasAskedFor;
    await press(cancelButtonOf("nextcloud"));

    await press(button("Cancel backup"));

    expect(toast.error).toHaveBeenCalledWith(`Couldn't cancel the backup of nextcloud on nas: ${REFUSAL}`);
    expect(toast.success).not.toHaveBeenCalled();
    expect(timesTheListWasAskedFor).toBe(askedBefore + 1);
    expect(warning()).toBe("");
    expect(cancelButtonOf("nextcloud")!.disabled).toBe(false);
  });

  it("cancels the backup it was asked about, also once the list has moved up under the question", async () => {
    queue = [waiting({ id: "first", target: "db" }), waiting({ id: "second" }), waiting({ id: "third", target: "wiki" })];
    await openCardWithItsStreamUp();
    await press(cancelButtonOf("nextcloud"));
    queue = [waiting({ id: "second" }), waiting({ id: "third", target: "wiki" })];
    await act(async () => { theServer.saysABackupStarted("first"); });
    await settle();
    expect(targetsListed()).toEqual(["nextcloud", "wiki"]);
    expect(warning()).toContain("nextcloud is next backed up");

    await press(button("Cancel backup"));

    expect(cancelsAskedFor).toEqual(["second"]);
    expect(targetsListed()).toEqual(["wiki"]);
  });
});
