import { StrictMode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { writeStackRestoreSeed } from "../lib/stackRestoreSeed";
import StackRestore from "./StackRestore";

// A restore opened from one backup restores that backup's point in time. The
// page used to start on "latest" and switch to the chosen snapshot group only
// when the group list answered, so a restore confirmed before then ran from the
// newest backups. It can no longer be confirmed until the chosen group is known
// to cover the stack, and never falls back to "latest" on its own.

const NODE = "nas";
const TARGET = "node-b";
const PROJECT = "demo";
const CHOSEN_GROUP = "g1";
const RESTORE_PATH = `/api/nodes/${NODE}/stacks/${PROJECT}/restore`;
const PLAN_DEBOUNCE_MS = 300;
const LATEST_LABEL = "Latest backup of each service";
const GROUP_COVERS_STACK = [{ id: CHOSEN_GROUP, at: 1_700_000_000, services: ["web"], complete: true }];
const GROUP_INCOMPLETE = [{ id: CHOSEN_GROUP, at: 1_700_000_000, services: ["web"], complete: false }];
const ONE_SERVICE_PLAN = {
  services: [{ order: 1, service: "web", backup_id: "b-web", target_name: "demo-web", created_at: 1_700_000_000, verified: "verified", data_tier: false, partial: false, incremental: false }],
  target_dirs: {}, source_copies: [],
};

function reply(status: number, body: unknown): Response {
  return { status, ok: status >= 200 && status < 300, statusText: "", text: async () => JSON.stringify(body) } as unknown as Response;
}

let holder: HTMLDivElement;
let root: Root;
let restoreRequests: URLSearchParams[];
let planRequests: URLSearchParams[];
let answerGroups: (response: Response) => void;

async function serveFakeApi(path: string): Promise<Response> {
  const url = new URL(path, "http://dockback.test");
  if (url.pathname === RESTORE_PATH) { restoreRequests.push(url.searchParams); return reply(202, { status: "started" }); }
  if (url.pathname === "/api/nodes") return reply(200, [{ id: NODE, name: "nas", reachable: true }, { id: TARGET, name: "b", reachable: true }]);
  if (url.pathname.endsWith("/containers")) return reply(200, { containers: [], stacks: [] });
  if (url.pathname.endsWith("/restore-plan")) { planRequests.push(url.searchParams); return reply(200, ONE_SERVICE_PLAN); }
  if (url.pathname.endsWith("/groups")) return new Promise((resolve) => { answerGroups = resolve; });
  if (url.pathname.endsWith("/restore-defaults")) return reply(200, {});
  throw new Error(`the fake API has no answer for ${path}`);
}

const settle = () => act(async () => { await vi.advanceTimersByTimeAsync(PLAN_DEBOUNCE_MS + 1); });
const restoreButton = () => [...holder.querySelectorAll("button")].find((candidate) => candidate.textContent?.includes("Restore stack"))!;
const notice = () => holder.querySelector("[role=alert]")?.textContent ?? "";

async function openPage(strict = false) {
  const page = (
    <MemoryRouter initialEntries={[`/servers/${NODE}/stacks/${PROJECT}/restore`]}>
      <Routes>
        <Route path="/servers/:id/stacks/:project/restore" element={<StackRestore />} />
        <Route path="/servers/:id/stacks/:project" element={<div>stack page</div>} />
      </Routes>
    </MemoryRouter>
  );
  await act(async () => { root.render(strict ? <StrictMode>{page}</StrictMode> : page); });
  await settle();
}

async function groupsAnswer(response: Response) {
  await act(async () => { answerGroups(response); });
  await settle();
}

async function click(element: HTMLElement) {
  await act(async () => { element.click(); });
  await settle();
}

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  vi.stubGlobal("fetch", vi.fn(serveFakeApi));
  vi.stubGlobal("confirm", vi.fn(() => true));
  sessionStorage.clear();
  restoreRequests = [];
  planRequests = [];
  writeStackRestoreSeed({ nodeID: NODE, project: PROJECT, group: CHOSEN_GROUP, targetNode: TARGET });
  holder = document.createElement("div");
  document.body.appendChild(holder);
  root = createRoot(holder);
});

afterEach(() => {
  act(() => root.unmount());
  holder.remove();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe("a restore opened from one backup", () => {
  it("cannot be confirmed while its snapshot group is still being looked up", async () => {
    await openPage();

    expect(planRequests[planRequests.length - 1]?.get("group")).toBe(CHOSEN_GROUP);
    expect(restoreButton().disabled).toBe(true);
    expect(notice()).toContain("Checking");
    expect(restoreRequests).toHaveLength(0);
  });

  it("restores the chosen point in time once the group is confirmed", async () => {
    await openPage();
    await groupsAnswer(reply(200, GROUP_COVERS_STACK));

    expect(restoreButton().disabled).toBe(false);
    expect(notice()).toBe("");
    await click(restoreButton());

    expect(restoreRequests).toHaveLength(1);
    expect(restoreRequests[0].get("group")).toBe(CHOSEN_GROUP);
    expect(restoreRequests[0].get("target_node")).toBe(TARGET);
  });

  for (const [name, answer, says] of [
    ["the group does not cover the stack", () => reply(200, GROUP_INCOMPLETE), "not part of a snapshot"],
    ["the group is gone", () => reply(200, []), "not part of a snapshot"],
    ["the group list could not be loaded", () => reply(500, { error: "unavailable" }), "could not be loaded"],
  ] as const) {
    it(`does not fall back to the latest backups when ${name}`, async () => {
      await openPage();
      await groupsAnswer(answer());

      expect(restoreButton().disabled).toBe(true);
      expect(notice()).toContain(says);

      const latest = [...holder.querySelectorAll("label")].find((label) => label.textContent?.includes(LATEST_LABEL))!.querySelector("input")!;
      await click(latest);

      expect(notice()).toBe("");
      expect(restoreButton().disabled).toBe(false);
      await click(restoreButton());
      expect(restoreRequests).toHaveLength(1);
      expect(restoreRequests[0].has("group")).toBe(false);
    });
  }

  it("keeps the chosen group and target when React mounts the page twice", async () => {
    await openPage(true);
    await groupsAnswer(reply(200, GROUP_COVERS_STACK));
    await click(restoreButton());

    expect(restoreRequests).toHaveLength(1);
    expect(restoreRequests[0].get("group")).toBe(CHOSEN_GROUP);
    expect(restoreRequests[0].get("target_node")).toBe(TARGET);
    expect(sessionStorage.length).toBe(0);
  });
});
