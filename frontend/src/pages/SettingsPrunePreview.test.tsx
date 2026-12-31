import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { createMemoryRouter, RouterProvider } from "react-router-dom";
import { api, Policy, RetentionPreview } from "../api";
import { ToastProvider } from "../components/Toast";
import Settings from "./Settings";

// Settings → Backups. "Preview pruning (dry run)" shows what the policy on screen
// would prune and saves nothing. A preview that saved the policy made the next
// scheduled prune use numbers the operator was only trying out.

const PREVIEW_BUTTON = "Preview pruning (dry run)";
const SAVED_GENERATIONS = 5;
const SERVICE_UNAVAILABLE = 503;
const SAVED_POLICY = { destinations: [], generations: SAVED_GENERATIONS, autoprune: false, schedule: { enabled: false } } as unknown as Policy;
const SAVED_COUNTS = { generations: SAVED_GENERATIONS, keep_daily: 0, keep_weekly: 0, keep_monthly: 0, keep_yearly: 0 };
const TWO_TO_PRUNE = {
  active: true, total_prune: 2, total_prune_bytes: 0, policy: SAVED_COUNTS,
  targets: [{ node_id: "n1", node_name: "node", target: "app", keep: 1, prune: 2, prune_bytes: 0, items: [] }],
} as RetentionPreview;

let holder: HTMLDivElement;
let root: Root;

const settle = () => act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });

function button(label: string) {
  const found = [...holder.querySelectorAll("button")].find((candidate) => candidate.textContent?.trim().startsWith(label));
  if (!found) throw new Error(`no button labelled ${label}`);
  return found;
}

async function openSettings() {
  const router = createMemoryRouter([{ path: "*", element: <ToastProvider><Settings /></ToastProvider> }]);
  await act(async () => root.render(<RouterProvider router={router} />));
  await settle();
}

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  vi.stubGlobal("fetch", vi.fn(async () => new Response("{}", { status: SERVICE_UNAVAILABLE })));
  vi.spyOn(api, "getPolicy").mockResolvedValue({ policy: SAVED_POLICY, next_run: 0 });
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

describe("previewing a prune", () => {
  it("asks for the policy on screen and does not save it", async () => {
    const save = vi.spyOn(api, "setPolicy");
    const preview = vi.spyOn(api, "retentionPreviewOf").mockResolvedValue(TWO_TO_PRUNE);
    await openSettings();

    await act(async () => button(PREVIEW_BUTTON).click());
    await settle();

    expect(preview).toHaveBeenCalledWith(SAVED_COUNTS);
    expect(save).not.toHaveBeenCalled();
    expect(holder.textContent).toContain("Would delete 2 backup(s)");
    expect(button("Prune now").disabled).toBe(false);
  });

  it("sends the previewed policy with the prune", async () => {
    vi.spyOn(api, "retentionPreviewOf").mockResolvedValue(TWO_TO_PRUNE);
    vi.spyOn(api, "retentionPreview").mockResolvedValue({ ...TWO_TO_PRUNE, total_prune: 0, targets: [] });
    const prune = vi.spyOn(api, "retentionPrune").mockResolvedValue({ pruned: 2, freed_bytes: 0 });
    vi.stubGlobal("confirm", vi.fn(() => true));
    await openSettings();
    await act(async () => button(PREVIEW_BUTTON).click());
    await settle();

    await act(async () => button("Prune now").click());
    await settle();

    expect(prune).toHaveBeenCalledWith(SAVED_COUNTS);
  });
});
