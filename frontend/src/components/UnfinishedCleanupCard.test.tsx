import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import UnfinishedCleanupCard from "./UnfinishedCleanupCard";
import { api, UnfinishedCleanup } from "../api";

const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn(), undo: vi.fn(), action: vi.fn() };
vi.mock("./Toast", () => ({ useToast: () => toast }));

const ROW_ID = "op-1:hooks:c1";
const OUTCOME = "a post-hook failed: rm /tmp/frozen: exit 1";

function openWindow(): UnfinishedCleanup {
  return {
    id: ROW_ID, node_id: "n1", container_id: "c1", name: "nextcloud", kind: "hooks", op_id: "op-1",
    created_at: 0, attempts: 1, outcome: OUTCOME, next_attempt_at: 0, needs_operator: true,
  };
}

describe("UnfinishedCleanupCard", () => {
  let host: HTMLDivElement;
  let root: Root;

  const open = async () => {
    await act(async () => { root.render(<UnfinishedCleanupCard />); });
  };
  const button = (label: string) =>
    Array.from(host.querySelectorAll("button")).find((candidate) => candidate.textContent?.trim() === label) as HTMLButtonElement;

  beforeEach(() => {
    (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
    host = document.createElement("div");
    document.body.appendChild(host);
    root = createRoot(host);
  });
  afterEach(() => {
    act(() => root.unmount());
    host.remove();
    vi.restoreAllMocks();
    vi.clearAllMocks();
  });

  it("shows nothing when no cleanup is owed", async () => {
    vi.spyOn(api, "unfinishedCleanup").mockResolvedValue({ cleanup: [] });
    await open();
    expect(host.textContent).toBe("");
  });

  it("says the check failed instead of showing nothing, and loads on retry", async () => {
    const read = vi.spyOn(api, "unfinishedCleanup").mockRejectedValue(new Error("offline"));
    await open();
    expect(host.textContent).toContain("Couldn't check for unfinished cleanup");

    read.mockResolvedValue({ cleanup: [openWindow()] });
    await act(async () => { button("Try again").click(); });
    expect(host.textContent).toContain("nextcloud");
    expect(host.textContent).not.toContain("Couldn't check");
  });

  it("keeps the rows and marks them out of date when a refresh fails", async () => {
    const read = vi.spyOn(api, "unfinishedCleanup").mockResolvedValue({ cleanup: [openWindow()] });
    vi.spyOn(api, "retryCleanup").mockResolvedValue({ settled: false, cleanup: openWindow() });
    await open();
    read.mockRejectedValue(new Error("offline"));
    await act(async () => { button("Try again").click(); });
    expect(host.textContent).toContain("nextcloud");
    expect(host.textContent).toContain("may be out of date");
  });

  it("names the container, what was left, the last result and that it waits for the operator", async () => {
    vi.spyOn(api, "unfinishedCleanup").mockResolvedValue({ cleanup: [openWindow()] });
    await open();
    const text = host.textContent || "";
    expect(text).toContain("nextcloud");
    expect(text).toContain("Backup window not closed");
    expect(text).toContain(OUTCOME);
    expect(text).toContain("Waiting for you");
    expect(text).toContain("1 attempt");
  });

  it("asks for another attempt by the row's own id and says when that finished it", async () => {
    const list = vi.spyOn(api, "unfinishedCleanup").mockResolvedValueOnce({ cleanup: [openWindow()] }).mockResolvedValue({ cleanup: [] });
    const retry = vi.spyOn(api, "retryCleanup").mockResolvedValue({ settled: true });
    await open();
    await act(async () => { button("Try again").click(); });
    expect(retry).toHaveBeenCalledWith(ROW_ID);
    expect(toast.success).toHaveBeenCalledWith("Cleanup for nextcloud is finished.");
    expect(list).toHaveBeenCalledTimes(2);
    expect(host.textContent).toBe("");
  });

  it("keeps the row and says why when another attempt still cannot finish", async () => {
    vi.spyOn(api, "unfinishedCleanup").mockResolvedValue({ cleanup: [openWindow()] });
    vi.spyOn(api, "retryCleanup").mockResolvedValue({ settled: false, cleanup: { ...openWindow(), attempts: 2 } });
    await open();
    await act(async () => { button("Try again").click(); });
    expect(toast.info).toHaveBeenCalledWith(`Still not finished: ${OUTCOME}`);
    expect(host.textContent).toContain("nextcloud");
  });

  it("dismisses only after a second, explicit confirmation", async () => {
    vi.spyOn(api, "unfinishedCleanup").mockResolvedValue({ cleanup: [openWindow()] });
    const dismiss = vi.spyOn(api, "dismissCleanup").mockResolvedValue({ status: "dismissed" });
    await open();
    await act(async () => { button("Dismiss…").click(); });
    expect(dismiss).not.toHaveBeenCalled();
    expect(host.querySelector('[role="alert"]')?.textContent).toContain("never try it again");
    await act(async () => { button("Dismiss").click(); });
    expect(dismiss).toHaveBeenCalledWith(ROW_ID);
  });

  it("reports a failed attempt instead of swallowing it", async () => {
    vi.spyOn(api, "unfinishedCleanup").mockResolvedValue({ cleanup: [openWindow()] });
    vi.spyOn(api, "retryCleanup").mockRejectedValue(new Error("this is being worked on right now"));
    await open();
    await act(async () => { button("Try again").click(); });
    expect(toast.error).toHaveBeenCalledWith("Couldn't try again: this is being worked on right now");
  });
});
