import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { api, RestoreCompatError, StepUpError, type Backup, type ContainerDetailResp, type RestoreReadiness } from "../api";
import { ToastProvider } from "../components/Toast";
import { __resetLogStream } from "../lib/logStream";
import ContainerDetail from "./ContainerDetail";

// WEB-11: the server checks a restore's compatibility before it asks for the
// password again. The quick restore retried the compatibility warning without
// the password and the password prompt without the accepted warning, so with
// both in play the two prompts took turns and no restore ever started.

const SERVICE_UNAVAILABLE = 503;
const COMPAT_WARNING = "the dump was taken by PostgreSQL 17 and this server is 16";
const PASSWORD = "the-operators-password";
const PAGE = "/servers/n1/containers/c1";

type RestoreBody = Parameters<typeof api.restore>[1];

class QuietEventSource {
  onopen: (() => void) | null = null;
  onerror: (() => void) | null = null;
  onmessage: (() => void) | null = null;
  addEventListener() {}
  removeEventListener() {}
  close() {}
}

const newest = { id: "b1", node_id: "n1", target_name: "web", status: "success", verified: "verified", created_at: 1_700_000_000 } as Backup;
const detail = {
  container: { id: "c1", name: "web", image: "example:1", state: "running", mem_used: 0, mem_limit: 0 },
  backups: [newest], backup_count: 1, total_bytes: 0, storage: "local", node_id: "n1", node_name: "node-one",
  hooks: {}, auto_hooks: [], app_export: {},
} as unknown as ContainerDetailResp;

let holder: HTMLDivElement;
let root: Root;
let sent: RestoreBody[];
let asked: ReturnType<typeof vi.fn>;

const settle = () => act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
const buttonSaying = (text: string) =>
  [...document.querySelectorAll<HTMLButtonElement>("button")].find((candidate) => candidate.textContent?.trim().startsWith(text));

async function press(text: string) {
  const button = buttonSaying(text);
  if (!button) throw new Error(`the page has no "${text}" button`);
  await act(async () => button.click());
  await settle();
}

async function openQuickRestore() {
  await act(async () => {
    root.render(
      <MemoryRouter initialEntries={[PAGE]}>
        <ToastProvider>
          <Routes><Route path="/servers/:id/containers/:cid" element={<ContainerDetail />} /></Routes>
        </ToastProvider>
      </MemoryRouter>,
    );
  });
  await settle();
  await press("Restore…");
}

async function confirmThePassword() {
  const field = document.querySelector<HTMLInputElement>('input[type="password"]');
  if (!field) throw new Error("the page shows no password prompt");
  const setValue = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
  await act(async () => {
    setValue.call(field, PASSWORD);
    field.dispatchEvent(new Event("input", { bubbles: true }));
  });
  await press("Confirm");
}

// The server's order: the compatibility warning first, then the password, then
// the restore starts.
function serverThatAsksForBoth(passwordNeeded: boolean) {
  return async (_id: string, body: RestoreBody) => {
    sent.push(body);
    if (!body.confirm_incompatible) throw new RestoreCompatError(COMPAT_WARNING, []);
    if (passwordNeeded && body.password !== PASSWORD) throw new StepUpError("re-authentication required", false);
    return { status: "restoring" };
  };
}

const started = () => sent.filter((body) => body.confirm_incompatible && body.password === PASSWORD);

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  sent = [];
  asked = vi.fn(() => true);
  vi.stubGlobal("confirm", asked);
  vi.stubGlobal("EventSource", QuietEventSource);
  vi.stubGlobal("fetch", vi.fn(async () => new Response("{}", { status: SERVICE_UNAVAILABLE })));
  vi.spyOn(api, "containerDetail").mockResolvedValue(detail);
  vi.spyOn(api, "restoreReadiness").mockResolvedValue({ image_ok: true, has_image_tar: false, detail: "" } as RestoreReadiness);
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
});

describe("the quick restore when the server asks about compatibility and for the password", () => {
  it("asks each once and starts one restore", async () => {
    vi.spyOn(api, "restore").mockImplementation(serverThatAsksForBoth(true) as typeof api.restore);
    await openQuickRestore();

    await press("Restore now");
    await confirmThePassword();

    expect(asked).toHaveBeenCalledTimes(1);
    expect(started()).toHaveLength(1);
    expect(sent).toHaveLength(3);
    expect(document.querySelector('input[type="password"]')).toBeNull();
  });

  it("starts one restore without a password prompt when none is needed", async () => {
    vi.spyOn(api, "restore").mockImplementation(serverThatAsksForBoth(false) as typeof api.restore);
    await openQuickRestore();

    await press("Restore now");

    expect(asked).toHaveBeenCalledTimes(1);
    expect(sent).toHaveLength(2);
    expect(sent[1].confirm_incompatible).toBe(true);
    expect(document.querySelector('input[type="password"]')).toBeNull();
  });

  it("starts nothing when the compatibility warning is declined", async () => {
    asked.mockReturnValue(false);
    vi.spyOn(api, "restore").mockImplementation(serverThatAsksForBoth(true) as typeof api.restore);
    await openQuickRestore();

    await press("Restore now");

    expect(sent).toHaveLength(1);
    expect(started()).toHaveLength(0);
    expect(document.querySelector('input[type="password"]')).toBeNull();
  });

  it("asks about compatibility again after the card was closed and opened", async () => {
    vi.spyOn(api, "restore").mockImplementation(serverThatAsksForBoth(true) as typeof api.restore);
    await openQuickRestore();
    await press("Restore now");
    expect(document.querySelector('input[type="password"]')).not.toBeNull();

    await press("Cancel");
    await press("Restore…");
    await press("Restore now");

    expect(asked).toHaveBeenCalledTimes(2);
    expect(sent[2].confirm_incompatible).toBeUndefined();
    expect(started()).toHaveLength(0);
  });
});
