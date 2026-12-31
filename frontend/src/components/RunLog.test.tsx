import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { api, RunLogLine } from "../api";
import { RunLogPanel } from "./RunLog";

// The panel is reused when another backup is selected. Its lines and its download
// link must always be for the same run.

type Answer = { backup_id: string; lines: RunLogLine[] };
const logOf = (backupId: string, ...lines: RunLogLine[]): Answer => ({ backup_id: backupId, lines });
const line = (msg: string) => ({ ts: 1, level: "INFO", msg }) as RunLogLine;

let holder: HTMLDivElement;
let root: Root;

const settle = () => act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
const show = (backupId: string) => act(async () => root.render(<RunLogPanel backupId={backupId} />));
const clickText = async (text: string) => {
  const button = [...holder.querySelectorAll("button")].find((candidate) => candidate.textContent?.includes(text))!;
  await act(async () => button.click());
  await settle();
};
const downloadTarget = () => holder.querySelector("a")!.getAttribute("href")!;

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  holder = document.createElement("div");
  document.body.appendChild(holder);
  root = createRoot(holder);
});

afterEach(() => {
  act(() => root.unmount());
  holder.remove();
  vi.restoreAllMocks();
});

describe("the run log panel", () => {
  it("shows the newly selected run's lines, not the previous run's", async () => {
    vi.spyOn(api, "runLog").mockImplementation(async (backupId) => logOf(backupId, line(`lines of ${backupId}`)));
    await show("A");
    await clickText("Run log");
    expect(holder.textContent).toContain("lines of A");

    await show("B");
    await settle();

    expect(holder.textContent).toContain("lines of B");
    expect(holder.textContent).not.toContain("lines of A");
    expect(downloadTarget()).toContain("B");
  });

  it("drops an answer for a run that is no longer shown", async () => {
    const pending = new Map<string, (answer: Answer) => void>();
    vi.spyOn(api, "runLog").mockImplementation((backupId) => new Promise<Answer>((resolve) => { pending.set(backupId, resolve); }));
    await show("A");
    await clickText("Run log");
    await show("B");

    await act(async () => pending.get("B")!(logOf("B", line("lines of B"))));
    await act(async () => pending.get("A")!(logOf("A", line("lines of A"))));
    await settle();

    expect(holder.textContent).toContain("lines of B");
    expect(holder.textContent).not.toContain("lines of A");
  });

  it("says a failed load failed, and loads on retry", async () => {
    const read = vi.spyOn(api, "runLog").mockRejectedValue(new Error("offline"));
    await show("A");
    await clickText("Run log");
    expect(holder.textContent).toContain("Couldn't load this run's log");
    expect(holder.textContent).not.toContain("No stored log");

    read.mockResolvedValue(logOf("A", line("lines of A")));
    await clickText("Try again");
    expect(holder.textContent).toContain("lines of A");
  });

  it("says so when a run has no stored log", async () => {
    vi.spyOn(api, "runLog").mockResolvedValue(logOf("A"));
    await show("A");
    await clickText("Run log");
    expect(holder.textContent).toContain("No stored log for this run.");
  });
});
