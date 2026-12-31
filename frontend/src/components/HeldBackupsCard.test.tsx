import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { api, type WaitingBackup } from "../api";
import { HELD_CARD_LABEL, dismissLabel, runLabel } from "../lib/heldBackups";
import HeldBackupsCard from "./HeldBackupsCard";

// CAT-B: a backup that was queued inside a restored application backup does not
// start by itself. The card lists it, and runs or dismisses it when asked.

const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn(), undo: vi.fn(), action: vi.fn() };
vi.mock("./Toast", () => ({ useToast: () => toast }));

const held: WaitingBackup = {
  id: "held-1", node_id: "n1", node_name: "node-one", target: "web", schedule_id: "s1", schedule_name: "Nightly",
  queued_at: 1_700_000_000, not_before: 1_700_000_000, attempt: 1,
};

let holder: HTMLDivElement;
let root: Root;

const settle = () => act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
const card = () => holder.querySelector(`[aria-label="${HELD_CARD_LABEL}"]`);
const button = (label: string) => holder.querySelector<HTMLButtonElement>(`button[aria-label="${label}"]`)!;

async function openCard() {
  await act(async () => root.render(<HeldBackupsCard />));
  await settle();
}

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
  vi.clearAllMocks();
});

describe("the card of backups held for review", () => {
  it("is not there while nothing is held, also when the server sends no held list", async () => {
    vi.spyOn(api, "waitingBackups").mockResolvedValue({ waiting: [{ ...held, id: "waiting-1" }] });
    await openCard();
    expect(card()).toBeNull();
  });

  it("lists a held backup with why it is held", async () => {
    vi.spyOn(api, "waitingBackups").mockResolvedValue({ waiting: [], held: [held] });
    await openCard();

    expect(card()?.textContent).toContain("1 backup held for review");
    expect(card()?.textContent).toContain("web");
    expect(card()?.textContent).toContain("node-one");
    expect(card()?.textContent).toContain("Nightly");
    expect(card()?.textContent).toContain("none has been started");
  });

  it("runs the one that was asked for and reads the list again", async () => {
    const list = vi.spyOn(api, "waitingBackups").mockResolvedValue({ waiting: [], held: [held] });
    const run = vi.spyOn(api, "runHeldBackup").mockResolvedValue({ status: "queued" });
    await openCard();
    list.mockResolvedValue({ waiting: [held], held: [] });

    await act(async () => button(runLabel(held)).click());
    await settle();

    expect(run).toHaveBeenCalledWith("held-1");
    expect(toast.success).toHaveBeenCalledTimes(1);
    expect(card()).toBeNull();
  });

  it("dismisses the one that was asked for", async () => {
    const list = vi.spyOn(api, "waitingBackups").mockResolvedValue({ waiting: [], held: [held] });
    const dismiss = vi.spyOn(api, "dismissHeldBackup").mockResolvedValue({ status: "dismissed" });
    const run = vi.spyOn(api, "runHeldBackup");
    await openCard();
    list.mockResolvedValue({ waiting: [], held: [] });

    await act(async () => button(dismissLabel(held)).click());
    await settle();

    expect(dismiss).toHaveBeenCalledWith("held-1");
    expect(run).not.toHaveBeenCalled();
    expect(card()).toBeNull();
  });

  it("says so and keeps the backup listed when the server refuses", async () => {
    vi.spyOn(api, "waitingBackups").mockResolvedValue({ waiting: [], held: [held] });
    vi.spyOn(api, "runHeldBackup").mockRejectedValue(new Error("no held backup with that id"));
    await openCard();

    await act(async () => button(runLabel(held)).click());
    await settle();

    expect(toast.error).toHaveBeenCalledTimes(1);
    expect(toast.error.mock.calls[0][0]).toContain("no held backup with that id");
    expect(card()).not.toBeNull();
  });
});
