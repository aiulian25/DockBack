import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { writeStackRestoreSeed } from "../lib/stackRestoreSeed";
import StackRestore from "./StackRestore";

// The page previewed one restore and requested another: the plan and the confirm
// said "1 of 2 services, reading from NAS" while the request named neither, and
// the server reads an absent list as the whole stack — so an unticked database
// was overwritten. These render the real page over the real API client and read
// what reaches the wire, because that request is the only thing that matters.

const NODE = "n1";
const OTHER_NODE = "n2";
const PROJECT = "blog";
const RESTORE_PATH = `/api/nodes/${NODE}/stacks/${PROJECT}/restore`;
const PLAN_DEBOUNCE_MS = 300;
const NAS_COPY = "dest-nas";
const TEST_PASSWORD = "test-password";

const STACK_PAGE_TEXT = "the stack's own page";
const OFFERED_COPIES = [
  { id: "local", name: "local", type: "local", services: 2 },
  { id: NAS_COPY, name: "NAS", type: "smb", services: 2 },
];

function planMember(service: string, order: number) {
  return {
    order, service, backup_id: `b-${service}`, target_name: `${PROJECT}-${service}`,
    created_at: 1_700_000_000, verified: "verified", data_tier: false, partial: false, incremental: false,
  };
}

const TWO_SERVICE_PLAN = {
  services: [planMember("db", 1), planMember("web", 2)],
  target_dirs: {},
  source_copies: OFFERED_COPIES,
};

function reply(status: number, body: unknown): Response {
  return { status, ok: status >= 200 && status < 300, statusText: "", text: async () => JSON.stringify(body) } as unknown as Response;
}

const STEP_UP_REPLY = () => reply(401, { error: "re-authentication required", step_up_required: true, totp_required: false });

let holder: HTMLDivElement;
let root: Root;
let restoreReplies: Response[];
let restoreRequests: { params: URLSearchParams; body: Record<string, string> }[];
const git = { source_id: 3, url: "https://example.test/team/repo", reference: "refs/heads/main", file: "app/compose.yaml" };
let hasGit = false;
let apiNode = false;
let portainerEnabled = false;
let confirmDialog: ReturnType<typeof vi.fn>;

async function serveFakeApi(path: string, init?: RequestInit): Promise<Response> {
  const url = new URL(path, "http://dockback.test");
  if (url.pathname === RESTORE_PATH || url.pathname === `/api/nodes/local/stacks/${PROJECT}/restore`) {
    restoreRequests.push({ params: url.searchParams, body: JSON.parse(String(init?.body ?? "{}")) });
    return restoreReplies.shift() ?? reply(202, { status: "started" });
  }
  if (url.pathname === "/api/nodes") return reply(200, [{ id: NODE, name: "source-node", reachable: true, ...(apiNode ? { transport: "portainer", address: "https://manager:9443", portainer_endpoint: 2 } : {}) }, { id: OTHER_NODE, name: "other-node", reachable: true }]);
  if (url.pathname === `/api/nodes/${NODE}/containers` || url.pathname === "/api/nodes/local/containers") return reply(200, { containers: [], stacks: [] });
  if (url.pathname.endsWith("/portainer/git-sources")) return reply(200, [{ id: 4, type: "git", url: git.url }]);
  if (url.pathname.endsWith("/restore-plan")) return reply(200, {
    ...TWO_SERVICE_PLAN, portainer_enabled: portainerEnabled,
    services: TWO_SERVICE_PLAN.services.map(s => ({ ...s, portainer_file: git.file, portainer_settings: hasGit ? { access: "administrators only", updates: true, webhook: true } : undefined, portainer_git: hasGit ? git : undefined })),
  });
  if (url.pathname.endsWith("/restore-defaults")) return reply(200, {});
  if (url.pathname.endsWith("/groups")) return reply(200, []);
  throw new Error(`the fake API has no answer for ${path}`);
}

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  vi.stubGlobal("fetch", vi.fn(serveFakeApi));
  confirmDialog = vi.fn(() => true);
  vi.stubGlobal("confirm", confirmDialog);
  sessionStorage.clear();
  restoreReplies = [];
  portainerEnabled = false;
  apiNode = false;
  hasGit = false;
  restoreRequests = [];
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

// Lets every pending reply land and, past the debounce, the plan request too.
const settle = () => act(async () => { await vi.advanceTimersByTimeAsync(PLAN_DEBOUNCE_MS + 1); });

async function openPage(node = NODE) {
  await act(async () => {
    root.render(
      <MemoryRouter initialEntries={[`/servers/${node}/stacks/${PROJECT}/restore`]}>
        <Routes>
          <Route path="/servers/:id/stacks/:project/restore" element={<StackRestore />} />
          <Route path="/servers/:id/stacks/:project" element={<div>{STACK_PAGE_TEXT}</div>} />
        </Routes>
      </MemoryRouter>,
    );
  });
  await settle();
}

function buttonLabelled(label: string): HTMLButtonElement {
  const button = [...holder.querySelectorAll("button")].find((candidate) => candidate.textContent?.includes(label));
  if (!button) throw new Error(`no button labelled "${label}"`);
  return button;
}

const restoreButton = () => buttonLabelled("Restore stack");
const rebuildBox = () => [...holder.querySelectorAll("label")].find((label) => label.textContent?.includes("Reconstruct stack folder on host"))?.querySelector("input");
const passwordField = () => holder.querySelector<HTMLInputElement>('input[type="password"]');

function sourcePicker(): HTMLSelectElement {
  const picker = [...holder.querySelectorAll("select")].find((select) => select.options[0]?.text.startsWith("Auto"));
  if (!picker) throw new Error("no source copy picker");
  return picker;
}

async function clickAndSettle(element: HTMLElement) {
  await act(async () => { element.click(); });
  await settle();
}

async function untick(service: string) {
  const box = holder.querySelector<HTMLInputElement>(`input[aria-label="Restore ${service}"]`);
  if (!box) throw new Error(`no checkbox for ${service}`);
  await clickAndSettle(box);
}

async function chooseCopy(id: string) {
  const picker = sourcePicker();
  await act(async () => {
    picker.value = id;
    picker.dispatchEvent(new Event("change", { bubbles: true }));
  });
}

async function confirmPassword(field = passwordField()) {
  if (!field) throw new Error("no password prompt");
  const setNativeValue = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")?.set;
  await act(async () => {
    setNativeValue?.call(field, TEST_PASSWORD);
    field.dispatchEvent(new Event("input", { bubbles: true }));
  });
  await clickAndSettle(buttonLabelled("Confirm and restore"));
}

function expectReviewedScope(request: { params: URLSearchParams }) {
  expect(request.params.getAll("service")).toEqual(["db"]);
  expect(request.params.get("source")).toBe(NAS_COPY);
}

describe("StackRestore submits what the operator reviewed", () => {
  it("sends only the services left ticked and the chosen copy", async () => {
    await openPage();
    await untick("web");
    await chooseCopy(NAS_COPY);
    expect(holder.textContent).toContain("1 of 2 service");
    expect(holder.textContent).toContain("reading from NAS");

    await clickAndSettle(restoreButton());

    expect(restoreRequests).toHaveLength(1);
    expectReviewedScope(restoreRequests[0]);
    expect(holder.textContent).toContain(STACK_PAGE_TEXT);
  });

  // The engine reads ANY list as a partial restore and then will not write the
  // compose file it rebuilt, so a full restore has to stay a request without one.
  it("names no service and no copy for the whole stack on Auto", async () => {
    await openPage();

    await clickAndSettle(restoreButton());

    expect(restoreRequests).toHaveLength(1);
    expect(restoreRequests[0].params.has("service")).toBe(false);
    expect(restoreRequests[0].params.has("source")).toBe(false);
  });

  it("keeps the scope through the password prompt and does not ask to confirm twice", async () => {
    restoreReplies = [STEP_UP_REPLY()];
    await openPage();
    await untick("web");
    await chooseCopy(NAS_COPY);

    await clickAndSettle(restoreButton());
    await confirmPassword();

    expect(restoreRequests).toHaveLength(2);
    expectReviewedScope(restoreRequests[1]);
    expect(restoreRequests[1].body.password).toBe(TEST_PASSWORD);
    expect(restoreRequests[1].params.has("password")).toBe(false);
    expect(confirmDialog).toHaveBeenCalledTimes(1);
  });

  // The server asks about devices first and the password second, so an operator
  // can meet both on one restore. Neither answer may be lost to the other.
  it("keeps the scope and the device answer through both prompts", async () => {
    restoreReplies = [
      reply(409, { error: "the target machine lacks devices", missing_devices: ["db: /dev/dri"] }),
      STEP_UP_REPLY(),
    ];
    await openPage();
    await untick("web");
    await chooseCopy(NAS_COPY);

    await clickAndSettle(restoreButton());
    await confirmPassword();

    expect(restoreRequests).toHaveLength(3);
    expect(restoreRequests[0].params.has("confirm_missing_devices")).toBe(false);
    for (const answered of restoreRequests.slice(1)) {
      expectReviewedScope(answered);
      expect(answered.params.get("confirm_missing_devices")).toBe("true");
    }
    expect(restoreRequests[2].body.password).toBe(TEST_PASSWORD);
    expect(confirmDialog).toHaveBeenCalledTimes(2);
  });

  it("declining the device prompt sends nothing further", async () => {
    restoreReplies = [reply(409, { error: "the target machine lacks devices", missing_devices: ["db: /dev/dri"] })];
    await openPage();
    await untick("web");
    confirmDialog.mockReturnValueOnce(true).mockReturnValueOnce(false);

    await clickAndSettle(restoreButton());

    expect(restoreRequests).toHaveLength(1);
    expect(holder.textContent).not.toContain(STACK_PAGE_TEXT);
  });

  // The prompt completes the request that was confirmed. With a different choice
  // on the page it would be completing something the operator is no longer looking
  // at, so that choice has to go through the confirm again.
  it("withdraws the password prompt when the selection changes, and returns it when changed back", async () => {
    restoreReplies = [STEP_UP_REPLY()];
    await openPage();
    await clickAndSettle(restoreButton());
    expect(passwordField()).not.toBeNull();

    await untick("web");
    expect(passwordField()).toBeNull();

    const box = holder.querySelector<HTMLInputElement>('input[aria-label="Restore web"]');
    await clickAndSettle(box as HTMLInputElement);
    expect(passwordField()).not.toBeNull();
  });

  it("withdraws the password prompt when the chosen copy changes", async () => {
    restoreReplies = [STEP_UP_REPLY()];
    await openPage();
    await clickAndSettle(restoreButton());
    expect(passwordField()).not.toBeNull();

    await chooseCopy(NAS_COPY);

    expect(passwordField()).toBeNull();
  });

  // A reply can arrive after the operator has moved on: the prompt it opens must
  // not offer to complete the older choice under the newer one.
  it("does not open the password prompt for a selection changed while the request was in flight", async () => {
    let answerRestore: (response: Response) => void = () => {};
    const stalled = new Promise<Response>((resolve) => { answerRestore = resolve; });
    vi.stubGlobal("fetch", vi.fn(async (path: string, init?: RequestInit) => (
      new URL(path, "http://dockback.test").pathname === RESTORE_PATH ? stalled : serveFakeApi(path, init)
    )));
    await openPage();
    await clickAndSettle(restoreButton());

    await untick("web");
    await act(async () => { answerRestore(STEP_UP_REPLY()); });
    await settle();

    expect(passwordField()).toBeNull();
  });

  // Carried over from a backup's drawer, or left behind by a different point in
  // time. Sending it would read from wherever it falls back to while the page
  // names the copy, and quietly clearing it would swap the operator's choice.
  describe("a chosen copy these backups do not have", () => {
    const WITHDRAWN_COPY = "dest-removed";

    beforeEach(() => {
      writeStackRestoreSeed({ nodeID: NODE, project: PROJECT, source: WITHDRAWN_COPY });
    });

    it("blocks the restore and says why", async () => {
      await openPage();

      expect(restoreButton().disabled).toBe(true);
      expect(holder.textContent).toContain("no copy there");
      expect(holder.textContent).not.toContain(`reading from ${WITHDRAWN_COPY}`);
      await clickAndSettle(restoreButton());
      expect(restoreRequests).toHaveLength(0);
    });

    it("shows as the picker's value, so choosing another is a real change", async () => {
      await openPage();
      expect(sourcePicker().value).toBe(WITHDRAWN_COPY);

      await chooseCopy("");

      expect(restoreButton().disabled).toBe(false);
      await clickAndSettle(restoreButton());
      expect(restoreRequests[0].params.has("source")).toBe(false);
    });

    it("can be replaced by a copy they do have", async () => {
      await openPage();

      await chooseCopy(NAS_COPY);
      await clickAndSettle(restoreButton());

      expect(restoreRequests[0].params.get("source")).toBe(NAS_COPY);
    });
  });

  // A cross-host restore left Wiki.js without its compose file and .env: the
  // backup held both, and the box that writes them back was off by default.
  describe("rebuilding the stack folder", () => {
    it("is on for a restore to another machine", async () => {
      writeStackRestoreSeed({ nodeID: NODE, project: PROJECT, targetNode: OTHER_NODE });
      await openPage();
      expect(rebuildBox()?.checked).toBe(true);

      await clickAndSettle(restoreButton());

      expect(restoreRequests[0].params.get("target_node")).toBe(OTHER_NODE);
      expect(restoreRequests[0].params.get("reconstruct_host")).toBe("true");
    });

    it("is off for a restore in place", async () => {
      await openPage();
      expect(rebuildBox()?.checked).toBe(false);

      await clickAndSettle(restoreButton());

      expect(restoreRequests[0].params.has("reconstruct_host")).toBe(false);
    });

    it("stays off on another machine when the operator unticks it", async () => {
      writeStackRestoreSeed({ nodeID: NODE, project: PROJECT, targetNode: OTHER_NODE });
      await openPage();
      await clickAndSettle(rebuildBox() as HTMLInputElement);

      await clickAndSettle(restoreButton());

      expect(restoreRequests[0].params.has("reconstruct_host")).toBe(false);
    });
  });
});

describe("Portainer registration", () => {
  const checkbox = (label: string) => [...holder.querySelectorAll("label")].find(l => l.textContent?.includes(label))!.querySelector("input")!;
  it("requires explicit approval for Portainer access and webhook recovery and binds it to the reviewed backups", async () => {
    apiNode = portainerEnabled = hasGit = true;
    restoreReplies = [STEP_UP_REPLY()];
    await openPage();
    await clickAndSettle(checkbox("Register missing stack"));
    expect(checkbox("Deploy first for unsupported layouts").checked).toBe(false);
    expect(checkbox("Safety snapshot first").disabled).toBe(true);
    const settings = checkbox("Restore Portainer access");
    expect(settings.checked).toBe(false);
    await clickAndSettle(settings);
    await clickAndSettle(buttonLabelled("Register and restore"));
    await confirmPassword();
    expect(confirmDialog.mock.calls[0][0]).toContain("Reapply access for administrators only");
    for (const r of restoreRequests) {
      expect(r.body.portainer_restore_settings).toBe(true);
      expect(r.body.portainer_backups).toEqual({ db: "b-db", web: "b-web" });
      expect(r.body).not.toHaveProperty("portainer_deploy_first");
    }
  });
  it("drops authorization for automation when the operator chooses to deploy before restoring data", async () => {
    apiNode = portainerEnabled = hasGit = true;
    await openPage();
    await clickAndSettle(checkbox("Register missing stack"));
    await clickAndSettle(checkbox("Restore Portainer access"));
    await clickAndSettle(checkbox("Deploy first for unsupported layouts"));
    expect(holder.textContent).not.toContain("Restore Portainer access");
    await clickAndSettle(buttonLabelled("Register and restore"));
    expect(confirmDialog.mock.calls[0][0]).toContain("empty data");
    expect(restoreRequests[0].body.portainer_deploy_first).toBe(true);
    expect(restoreRequests[0].body).not.toHaveProperty("portainer_restore_settings");
  });
  it.each([true, false])("uses a captured Git link only when selected (%s) through fresh auth", async (keep) => {
    apiNode = portainerEnabled = hasGit = true;
    restoreReplies = [STEP_UP_REPLY()];
    await openPage();
    await clickAndSettle(checkbox("Register missing stack"));
    expect(holder.textContent).toContain("Using the latest backup of each service");
    expect(holder.textContent).toContain(new Date(1_700_000_000_000).toLocaleString());
    const link = checkbox("Keep stack linked to Git");
    expect(link.checked).toBe(true);
    if (!keep) await clickAndSettle(link);
    await clickAndSettle(buttonLabelled("Register and restore"));
    await confirmPassword();
    expect(restoreRequests).toHaveLength(2);
    for (const r of restoreRequests) expect(r.body.portainer_git).toEqual(keep ? git : undefined);
    expect(confirmDialog.mock.calls[0][0]).toContain(keep ? git.url : "archived YAML");
  });

  it("requires a manager source for old backups and retains the nested Compose path", async () => {
    apiNode = portainerEnabled = true;
    await openPage();
    await clickAndSettle(checkbox("Register missing stack"));
    await clickAndSettle(checkbox("Keep stack linked to Git"));
    const submit = buttonLabelled("Register and restore");
    expect(submit.disabled).toBe(true);
    await clickAndSettle(buttonLabelled("Load Portainer Git sources"));
    const select = [...holder.querySelectorAll("select")].find(s => s.textContent?.includes(git.url))!;
    await act(async () => {
      select.value = "4";
      select.dispatchEvent(new Event("change", { bubbles: true }));
    });
    expect(submit.disabled).toBe(false);
    await clickAndSettle(submit);
    expect(restoreRequests[0].body.portainer_git).toEqual({ ...git, source_id: 4 });
  });

  it("uses the enrolled API account through fresh authentication without resending its secret", async () => {
    apiNode = true;
    try {
      portainerEnabled = true;
      restoreReplies = [STEP_UP_REPLY()];
      await openPage(NODE);
      const box = [...holder.querySelectorAll("label")].find(l => l.textContent?.includes("Register missing stack in Portainer"))?.querySelector("input");
      if (!box) throw new Error("missing checkbox");
      await clickAndSettle(box);
      expect(holder.textContent).toContain("environment #2");
      expect(passwordField()).toBeFalsy();
      await clickAndSettle(buttonLabelled("Register and restore"));
      await confirmPassword(passwordField()!);
      expect(restoreRequests).toHaveLength(2);
      for (const r of restoreRequests) {
        expect(r.body.register_with_portainer).toBe(true);
        expect(r.body).not.toHaveProperty("portainer_token");
      }
    } finally { apiNode = false; }
  });
  it.each(["local", NODE])("keeps the token in the request body through reauthentication on %s", async (node) => {
    restoreReplies = [STEP_UP_REPLY()];
    portainerEnabled = true;
    await openPage(node);
    const box = [...holder.querySelectorAll("label")].find((l) => l.textContent?.includes("Register missing stack in Portainer"))?.querySelector("input");
    if (!box) throw new Error("missing registration option");
    await clickAndSettle(box);
    const action = () => buttonLabelled("Register and restore");
    expect(action().disabled).toBe(true);
    const token = passwordField();
    if (!token) throw new Error("missing token input");
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")?.set?.call(token, "test-key");
      token.dispatchEvent(new Event("input", { bubbles: true }));
    });
    expect(action().disabled).toBe(false);
    await clickAndSettle(action());
    const password = [...holder.querySelectorAll<HTMLInputElement>('input[type="password"]')].find((input) => input !== token);
    if (!password) throw new Error("missing reauthentication prompt");
    await confirmPassword(password);
    expect(restoreRequests).toHaveLength(2);
    for (const request of restoreRequests) {
      expect(request.params.toString()).not.toContain("test-key");
      expect(request.body.portainer_token).toBe("test-key");
    }
    expect(restoreRequests[1].body.password).toBe(TEST_PASSWORD);
    expect(holder.textContent).toContain(STACK_PAGE_TEXT);
  });

  it("hides the controls on a local node without Portainer enabled", async () => {
    await openPage("local");
    expect(holder.textContent).not.toContain("Register missing stack in Portainer");
    expect(holder.textContent).not.toContain("Portainer files");
  });

  it("hides registration when the remote node does not support it", async () => {
    await openPage();
    expect(holder.textContent).not.toContain("Register missing stack in Portainer");
  });
});
