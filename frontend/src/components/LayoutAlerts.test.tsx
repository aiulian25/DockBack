import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { api } from "../api";
import Layout from "./Layout";

// The bell says "all clear" only for a zero the server just answered with. A
// count that was never read, or could not be refreshed, is said to be that.

const ALL_CLEAR = "Alerts — all clear";
const SERVICE_UNAVAILABLE = 503;
type Count = { unacked: number };

let holder: HTMLDivElement;
let root: Root;

const settle = () => act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
const bell = () => holder.querySelector('button[aria-label^="Alerts"], button[aria-label$="alerts"]') as HTMLButtonElement;
const refocus = () => act(async () => { window.dispatchEvent(new Event("focus")); });

async function openLayout() {
  await act(async () => root.render(<MemoryRouter><Layout><div /></Layout></MemoryRouter>));
  await settle();
}

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  vi.stubGlobal("fetch", vi.fn(async () => new Response("{}", { status: SERVICE_UNAVAILABLE })));
  // jsdom lays nothing out, so it has no scrolling for the page shell to call.
  HTMLElement.prototype.scrollTo = () => {};
  holder = document.createElement("div");
  document.body.appendChild(holder);
  root = createRoot(holder);
});

afterEach(() => {
  act(() => root.unmount());
  holder.remove();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("the alert bell", () => {
  it("does not say all clear when the first count fails", async () => {
    vi.spyOn(api, "alertsCount").mockRejectedValue(new Error("offline"));
    await openLayout();
    expect(bell().title).toContain("could not be read");
    expect(bell().textContent).toBe("?");
  });

  it("says all clear for a zero and counts a positive number", async () => {
    const count = vi.spyOn(api, "alertsCount").mockResolvedValue({ unacked: 0 });
    await openLayout();
    expect(bell().title).toBe(ALL_CLEAR);

    count.mockResolvedValue({ unacked: 2 });
    await refocus();
    await settle();
    expect(bell().title).toBe("2 unacknowledged alerts");
    expect(bell().textContent).toBe("2");
  });

  it("marks the last count out of date after a failed refresh, then recovers", async () => {
    const count = vi.spyOn(api, "alertsCount").mockResolvedValue({ unacked: 0 });
    await openLayout();

    count.mockRejectedValue(new Error("offline"));
    await refocus();
    await settle();
    expect(bell().title).not.toBe(ALL_CLEAR);
    expect(bell().title).toContain("when last read");

    count.mockResolvedValue({ unacked: 0 });
    await refocus();
    await settle();
    expect(bell().title).toBe(ALL_CLEAR);
  });

  it("lets the newer of two answers stand, whichever arrives last", async () => {
    const answers: { resolve: (count: Count) => void; reject: (failure: Error) => void }[] = [];
    vi.spyOn(api, "alertsCount").mockImplementation(() => new Promise<Count>((resolve, reject) => { answers.push({ resolve, reject }); }));
    await openLayout();
    await refocus();
    const [older, newer] = [answers[answers.length - 2], answers[answers.length - 1]];

    await act(async () => newer.resolve({ unacked: 4 }));
    await act(async () => older.reject(new Error("timed out")));
    await settle();
    expect(bell().title).toBe("4 unacknowledged alerts");

    await refocus();
    await refocus();
    const [olderGood, newerBad] = [answers[answers.length - 2], answers[answers.length - 1]];
    await act(async () => newerBad.reject(new Error("offline")));
    await act(async () => olderGood.resolve({ unacked: 0 }));
    await settle();
    expect(bell().title).toContain("4 unacknowledged alerts when last read");
  });
});
