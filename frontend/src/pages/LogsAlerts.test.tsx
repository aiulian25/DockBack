import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { Alert, api } from "../api";
import { __resetLogStream } from "../lib/logStream";
import Logs from "./Logs";

// The alerts inbox is where the bell leads. An empty list means all clear only
// when the server said the list is empty.

const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn(), undo: vi.fn(), action: vi.fn() };
vi.mock("../components/Toast", () => ({ useToast: () => toast }));

const ALL_CLEAR = "No alerts — all clear.";
const waiting = { id: 7, ts: 1, severity: "critical", kind: "backup.failed", title: "Backup failed", message: "disk full", acked: false } as Alert;

const listed = (...alerts: Alert[]) => ({ alerts, page: 1 });

class QuietEventSource {
  onopen: (() => void) | null = null;
  onerror: (() => void) | null = null;
  onmessage: (() => void) | null = null;
  addEventListener() {}
  removeEventListener() {}
  close() {}
}

let holder: HTMLDivElement;
let root: Root;

const settle = () => act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
const click = async (label: string) => {
  const button = [...holder.querySelectorAll("button")].find((candidate) => candidate.textContent?.trim() === label)!;
  await act(async () => button.click());
  await settle();
};

async function openInbox() {
  await act(async () => root.render(<MemoryRouter initialEntries={["/logs?tab=alerts"]}><Logs /></MemoryRouter>));
  await settle();
}

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  vi.stubGlobal("EventSource", QuietEventSource);
  vi.spyOn(api, "unfinishedCleanup").mockResolvedValue({ cleanup: [] });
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
  vi.clearAllMocks();
});

describe("the alerts inbox", () => {
  it("does not say all clear when the alerts could not be loaded", async () => {
    vi.spyOn(api, "listAlerts").mockRejectedValue(new Error("offline"));
    await openInbox();
    expect(holder.textContent).not.toContain(ALL_CLEAR);
    expect(holder.textContent).toContain("Couldn't load the alerts");
  });

  it("says all clear for an empty answer", async () => {
    vi.spyOn(api, "listAlerts").mockResolvedValue(listed());
    await openInbox();
    expect(holder.textContent).toContain(ALL_CLEAR);
    expect(holder.querySelector('[role="alert"]')).toBeNull();
  });

  it("keeps the alerts already shown when a refresh fails, and recovers on retry", async () => {
    const list = vi.spyOn(api, "listAlerts").mockResolvedValue(listed(waiting));
    await openInbox();
    expect(holder.textContent).toContain("Backup failed");

    list.mockRejectedValue(new Error("offline"));
    vi.spyOn(api, "ackAlert").mockResolvedValue(undefined as never);
    await click("Acknowledge");
    expect(holder.textContent).toContain("Backup failed");
    expect(holder.textContent).toContain("Couldn't refresh the alerts");

    list.mockResolvedValue(listed());
    await click("Try again");
    expect(holder.textContent).toContain(ALL_CLEAR);
  });

  it("reports an acknowledgement that failed", async () => {
    vi.spyOn(api, "listAlerts").mockResolvedValue(listed(waiting));
    vi.spyOn(api, "ackAllAlerts").mockRejectedValue(new Error("read-only catalog"));
    await openInbox();
    await click("Acknowledge all");
    expect(toast.error).toHaveBeenCalledWith("Couldn't acknowledge: read-only catalog");
    expect(holder.textContent).toContain("Backup failed");
  });
});
