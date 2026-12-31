import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import StackRestore from "./StackRestore";

// The values a stack restore remembers belong to one target. Switching the
// target used to leave the first target's site and upstream addresses in their
// fields and send them to the second. A ticked domain remap with one side empty
// used to be dropped from the request without a word.

const SOURCE = "nas";
const TARGET_A = "node-a";
const TARGET_B = "node-b";
const PROJECT = "demo";
const RESTORE_PATH = `/api/nodes/${SOURCE}/stacks/${PROJECT}/restore`;
const PLAN_DEBOUNCE_MS = 300;
const SITE_OF_A = "https://a.example.org";
const UPSTREAM_OF_A = "10.0.0.5:8080";
const TYPED_SITE = "https://typed.example.org";
const DOMAIN_NOTICE = "Remap domain needs both";

function planWith(prompts: boolean) {
  return {
    services: [{ order: 1, service: "web", backup_id: "b-web", target_name: "demo-web", created_at: 1_700_000_000, verified: "verified", data_tier: false, partial: false, incremental: false }],
    target_dirs: {}, source_copies: [],
    ...(prompts ? { app_preconditions: { app: "Nextcloud", blocking: false, notes: ["check the address"], address_prompt: "New site address", upstream_prompt: "New upstream address" } } : {}),
  };
}

function reply(status: number, body: unknown): Response {
  return { status, ok: status >= 200 && status < 300, statusText: "", text: async () => JSON.stringify(body) } as unknown as Response;
}

let holder: HTMLDivElement;
let root: Root;
let restoreRequests: URLSearchParams[];
let promptsShown: boolean;
let defaults: Record<string, unknown>;

async function serveFakeApi(path: string): Promise<Response> {
  const url = new URL(path, "http://dockback.test");
  if (url.pathname === RESTORE_PATH) { restoreRequests.push(url.searchParams); return reply(202, { status: "started" }); }
  if (url.pathname === "/api/nodes") return reply(200, [SOURCE, TARGET_A, TARGET_B].map((id) => ({ id, name: id, reachable: true })));
  if (url.pathname.endsWith("/containers")) return reply(200, { containers: [], stacks: [] });
  if (url.pathname.endsWith("/restore-plan")) return reply(200, planWith(promptsShown));
  if (url.pathname.endsWith("/groups")) return reply(200, []);
  if (url.pathname.endsWith("/restore-defaults")) return reply(200, defaults[url.searchParams.get("target_node") ?? ""] ?? {});
  throw new Error(`the fake API has no answer for ${path}`);
}

const settle = () => act(async () => { await vi.advanceTimersByTimeAsync(PLAN_DEBOUNCE_MS + 1); });
const restoreButton = () => [...holder.querySelectorAll("button")].find((candidate) => candidate.textContent?.includes("Restore stack"))!;

async function openPage() {
  await act(async () => {
    root.render(
      <MemoryRouter initialEntries={[`/servers/${SOURCE}/stacks/${PROJECT}/restore`]}>
        <Routes>
          <Route path="/servers/:id/stacks/:project/restore" element={<StackRestore />} />
          <Route path="/servers/:id/stacks/:project" element={<div>stack page</div>} />
        </Routes>
      </MemoryRouter>,
    );
  });
  await settle();
}

async function chooseTarget(node: string) {
  const picker = [...holder.querySelectorAll("select")].find((select) => [...select.options].some((option) => option.value === node))!;
  await act(async () => {
    picker.value = node;
    picker.dispatchEvent(new Event("change", { bubbles: true }));
  });
  await settle();
}

async function type(field: HTMLInputElement, value: string) {
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(field, value);
    field.dispatchEvent(new Event("input", { bubbles: true }));
  });
  await settle();
}

async function click(element: HTMLElement) {
  await act(async () => { element.click(); });
  await settle();
}

const fieldAfter = (label: string) => [...holder.querySelectorAll("div")].find((div) => div.textContent === label)!.parentElement!.querySelector("input")!;
const boxLabelled = (label: string) => [...holder.querySelectorAll("label")].find((candidate) => candidate.textContent?.includes(label))!.querySelector("input")!;

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  vi.stubGlobal("fetch", vi.fn(serveFakeApi));
  vi.stubGlobal("confirm", vi.fn(() => true));
  sessionStorage.clear();
  restoreRequests = [];
  promptsShown = true;
  defaults = { [TARGET_A]: { new_site_address: SITE_OF_A, new_upstream_address: UPSTREAM_OF_A } };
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

describe("values remembered for a restore target", () => {
  it("are sent to that target", async () => {
    await openPage();
    await chooseTarget(TARGET_A);
    expect(holder.textContent).toContain(`site address set to ${SITE_OF_A}`);
    await click(restoreButton());

    expect(restoreRequests[0].get("target_node")).toBe(TARGET_A);
    expect(restoreRequests[0].get("new_site_address")).toBe(SITE_OF_A);
    expect(restoreRequests[0].get("new_upstream_address")).toBe(UPSTREAM_OF_A);
  });

  it("do not follow the operator to another target", async () => {
    await openPage();
    await chooseTarget(TARGET_A);
    await chooseTarget(TARGET_B);
    await click(restoreButton());

    expect(restoreRequests[0].get("target_node")).toBe(TARGET_B);
    expect(restoreRequests[0].has("new_site_address")).toBe(false);
    expect(restoreRequests[0].has("new_upstream_address")).toBe(false);
  });

  it("leave an address the operator typed where it is", async () => {
    await openPage();
    await chooseTarget(TARGET_A);
    await type(fieldAfter("New site address"), TYPED_SITE);
    await chooseTarget(TARGET_B);
    await click(restoreButton());

    expect(restoreRequests[0].get("new_site_address")).toBe(TYPED_SITE);
    expect(restoreRequests[0].has("new_upstream_address")).toBe(false);
  });

  it("are not sent from fields the plan does not show", async () => {
    promptsShown = false;
    await openPage();
    await chooseTarget(TARGET_A);
    await click(restoreButton());

    expect(restoreRequests[0].has("new_site_address")).toBe(false);
    expect(restoreRequests[0].has("new_upstream_address")).toBe(false);
  });
});

describe("a domain remap", () => {
  it("cannot be started with one of its domains missing", async () => {
    await openPage();
    await click(boxLabelled("Remap domain"));

    expect(restoreButton().disabled).toBe(true);
    expect(holder.textContent).toContain(DOMAIN_NOTICE);

    const [from, to] = [...holder.querySelectorAll<HTMLInputElement>("input")].filter((input) => input.placeholder.startsWith("app."));
    await type(from, "old.example.org");
    expect(restoreButton().disabled).toBe(true);
    await type(to, "new.example.org");

    expect(holder.textContent).not.toContain(DOMAIN_NOTICE);
    await click(restoreButton());
    expect(restoreRequests[0].get("remap_from_domain")).toBe("old.example.org");
    expect(restoreRequests[0].get("remap_to_domain")).toBe("new.example.org");
  });
});
