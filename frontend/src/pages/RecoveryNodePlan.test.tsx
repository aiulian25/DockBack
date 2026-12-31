import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { api, Node, NodeRestorePlanEntry, Runbook, RunbookService } from "../api";
import { ToastProvider } from "../components/Toast";
import Recovery from "./Recovery";

// The whole-node restore dialog shows a plan and sends a restore. Both must be
// about the same node: a plan that answered late for a dialog already closed
// used to replace the list on screen while the button still sent the restore to
// the node the dialog was opened for, with no list of services at all.

vi.mock("../lib/logStream", () => ({ followRun: () => () => {} }));

const NODE_A = "node-a";
const NODE_B = "node-b";
const RESTORE_BUTTON = "Restore entire node";
const REBUILD_BUTTON = "Rebuild onto another node";
const CHOOSE_DESTINATION = "Choose the node to rebuild onto. Nothing is sent until you do.";
const SERVICE_UNAVAILABLE = 503;

const service = (container: string) => ({ container, role: "application", locations: [] } as unknown as RunbookService);
const RUNBOOK = {
  generated_at: 1, app_version: "test", key: { fingerprint: "f", acknowledged: true, ephemeral: false },
  app_backup: { exists: true, newest_at: 1, count: 1 }, destinations: [],
  nodes: [
    { node_id: NODE_A, node_name: "Alpha", reachable: true, services: [service("a-db")] },
    { node_id: NODE_B, node_name: "Bravo", reachable: true, services: [service("b-db")] },
  ],
  summary: { services: 2, databases: 2, partial_backups: 0, undrilled: 0 },
} as Runbook;
const NODES = [{ id: NODE_A, name: "Alpha", reachable: true }, { id: NODE_B, name: "Bravo", reachable: true }] as Node[];
const planOf = (label: string) => ({ services: [{ order: 1, label, container: label, role: "database", backup_id: "b-" + label, created_at: 1, verified: "verified" } as NodeRestorePlanEntry], blocked: 0 });

type PlanAnswer = { resolve: (plan: ReturnType<typeof planOf>) => void };

let holder: HTMLDivElement;
let root: Root;
let plans: Record<string, PlanAnswer>;

const settle = () => act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
const page = () => document.body.textContent ?? "";

function buttonsLabelled(label: string) {
  return [...document.body.querySelectorAll("button")].filter((candidate) => candidate.textContent?.trim().startsWith(label));
}

async function press(button: HTMLButtonElement | undefined) {
  if (!button) throw new Error("that button is not on the page");
  await act(async () => button.click());
  await settle();
}

async function answerPlan(node: string, label: string) {
  await act(async () => plans[node].resolve(planOf(label)));
  await settle();
}

beforeEach(async () => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  vi.stubGlobal("fetch", vi.fn(async () => new Response("{}", { status: SERVICE_UNAVAILABLE })));
  plans = {};
  vi.spyOn(api, "runbook").mockResolvedValue(RUNBOOK);
  vi.spyOn(api, "nodes").mockResolvedValue(NODES);
  vi.spyOn(api, "restoreNodeAllPlan").mockImplementation((node: string) => new Promise((resolve) => { plans[node] = { resolve }; }));
  holder = document.createElement("div");
  document.body.appendChild(holder);
  root = createRoot(holder);
  await act(async () => root.render(<MemoryRouter><ToastProvider><Recovery /></ToastProvider></MemoryRouter>));
  await settle();
});

afterEach(() => {
  act(() => root.unmount());
  holder.remove();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("the whole-node restore dialog", () => {
  it("ignores a plan that answers for a dialog already closed, and sends what it shows", async () => {
    const restore = vi.spyOn(api, "restoreNodeAll").mockResolvedValue({ status: "started" } as never);
    await press(buttonsLabelled(RESTORE_BUTTON)[0]);
    await press(buttonsLabelled("Cancel")[0]);
    await press(buttonsLabelled(RESTORE_BUTTON)[1]);

    await answerPlan(NODE_B, "b-db");
    await answerPlan(NODE_A, "a-db");

    expect(page()).toContain("Restore entire node “Bravo”");
    expect(page()).not.toContain("a-db-plan-marker");
    await press(buttonsLabelled("Restore 1 service")[0]);

    expect(restore).toHaveBeenCalledTimes(1);
    const [node, options] = restore.mock.calls[0];
    expect(node).toBe(NODE_B);
    expect(options?.services).toEqual(["b-db"]);
    expect(options?.target_node).toBeUndefined();
  });

  it("shows the plan asked for last when the same node is opened twice", async () => {
    await press(buttonsLabelled(RESTORE_BUTTON)[0]);
    const first = plans[NODE_A];
    await press(buttonsLabelled("Cancel")[0]);
    await press(buttonsLabelled(RESTORE_BUTTON)[0]);

    await answerPlan(NODE_A, "current-db");
    await act(async () => first.resolve(planOf("stale-db")));
    await settle();

    expect(buttonsLabelled("Restore 1 service")).toHaveLength(1);
    expect(page()).toContain("current-db");
    expect(page()).not.toContain("stale-db");
  });

  it("sends nothing for a rebuild until a destination is chosen", async () => {
    const restore = vi.spyOn(api, "restoreNodeAll").mockResolvedValue({ status: "started" } as never);
    await press(buttonsLabelled(REBUILD_BUTTON)[0]);
    await answerPlan(NODE_A, "a-db");

    const rebuild = buttonsLabelled("Restore 1 service")[0] ?? buttonsLabelled("Rebuild 1 service")[0];
    expect(page()).toContain(CHOOSE_DESTINATION);
    expect(rebuild.disabled).toBe(true);

    const destination = document.body.querySelector("select")!;
    expect([...destination.options].map((option) => option.value)).not.toContain(NODE_A);
    await act(async () => {
      destination.value = NODE_B;
      destination.dispatchEvent(new Event("change", { bubbles: true }));
    });
    await settle();
    await press(buttonsLabelled("Rebuild 1 service")[0]);

    expect(restore).toHaveBeenCalledTimes(1);
    expect(restore.mock.calls[0][0]).toBe(NODE_A);
    expect(restore.mock.calls[0][1]?.target_node).toBe(NODE_B);
    expect(restore.mock.calls[0][1]?.services).toEqual(["a-db"]);
  });
});
