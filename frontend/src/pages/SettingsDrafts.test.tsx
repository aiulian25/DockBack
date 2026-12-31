import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { createMemoryRouter, RouterProvider } from "react-router-dom";
import { api, Policy } from "../api";
import { ToastProvider } from "../components/Toast";
import Settings from "./Settings";

// Settings keeps one map of drafts for several sections. Saving one section, or
// re-reading the server's values after it, must not drop a value typed in another.

const UPLOAD_LABEL = "Max offsite upload";
const LIFETIME_LABEL = "Session lifetime";
const UPLOAD_KEY = "upload.max_mbps";
const LIFETIME_KEY = "security.session_ttl_hours";
const SAVE_POLICY = "Save sign-in policy";
const UNSAVED = "You have unsaved changes";
const SERVICE_UNAVAILABLE = 503;
const SAVED_POLICY = { destinations: [], generations: 5, autoprune: false, schedule: { enabled: false } } as unknown as Policy;

let holder: HTMLDivElement;
let root: Root;
let stored: Record<string, string>;
let patches: Record<string, string>[];

const settle = () => act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });

function button(label: string) {
  const found = [...holder.querySelectorAll("button")].find((candidate) => candidate.textContent?.trim().startsWith(label));
  if (!found) throw new Error(`no button labelled ${label}`);
  return found;
}

function field(label: string) {
  const caption = [...holder.querySelectorAll("label")].find((candidate) => candidate.textContent?.trim().startsWith(label));
  const input = caption?.parentElement?.querySelector("input");
  if (!input) throw new Error(`no field labelled ${label}`);
  return input;
}

async function type(label: string, value: string) {
  const input = field(label);
  const setValue = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
  await act(async () => {
    setValue.call(input, value);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

async function openTab(label: string) {
  const tab = [...holder.querySelectorAll('[role="tab"]')].find((candidate) => candidate.textContent?.trim() === label) as HTMLButtonElement;
  await act(async () => tab.click());
  await settle();
}

async function openSettings() {
  const router = createMemoryRouter([{ path: "*", element: <ToastProvider><Settings /></ToastProvider> }]);
  await act(async () => root.render(<RouterProvider router={router} />));
  await settle();
}

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  stored = { [UPLOAD_KEY]: "2", [LIFETIME_KEY]: "12", "security.session_idle_minutes": "30", "security.min_password_len": "12" };
  patches = [];
  vi.stubGlobal("fetch", vi.fn(async () => new Response("{}", { status: SERVICE_UNAVAILABLE })));
  vi.spyOn(api, "getPolicy").mockResolvedValue({ policy: SAVED_POLICY, next_run: 0 });
  vi.spyOn(api, "getSettings").mockImplementation(async () => ({ ...stored }));
  vi.spyOn(api, "setSettings").mockImplementation(async (patch) => {
    patches.push(patch);
    stored = { ...stored, ...patch };
    return undefined as never;
  });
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

async function typeUploadThenSavePolicy() {
  await openSettings();
  await openTab("Advanced");
  await type(UPLOAD_LABEL, "8");
  expect(holder.textContent).toContain(UNSAVED);
  await openTab("Security");
  await type(LIFETIME_LABEL, "13");
  await act(async () => button(SAVE_POLICY).click());
  await settle();
}

describe("a draft in one section while another is saved", () => {
  it("survives the sign-in policy save and is then saved by the bar", async () => {
    await typeUploadThenSavePolicy();

    expect(patches).toHaveLength(1);
    expect(patches[0][LIFETIME_KEY]).toBe("13");
    expect(patches[0][UPLOAD_KEY]).toBeUndefined();
    expect(holder.textContent).toContain(UNSAVED);
    await openTab("Advanced");
    expect(field(UPLOAD_LABEL).value).toBe("8");

    await act(async () => button("Save changes").click());
    await settle();

    expect(stored[UPLOAD_KEY]).toBe("8");
    expect(stored[LIFETIME_KEY]).toBe("13");
    expect(holder.textContent).not.toContain(UNSAVED);
  });

  it("is discarded back to the saved value, leaving the saved policy alone", async () => {
    await typeUploadThenSavePolicy();

    await act(async () => button("Discard").click());
    await settle();

    await openTab("Advanced");
    expect(field(UPLOAD_LABEL).value).toBe("2");
    await openTab("Security");
    expect(field(LIFETIME_LABEL).value).toBe("13");
    expect(patches).toHaveLength(1);
  });

  it("survives when the values cannot be read back after the save", async () => {
    await openSettings();
    await openTab("Advanced");
    await type(UPLOAD_LABEL, "8");
    await openTab("Security");
    await type(LIFETIME_LABEL, "13");
    vi.spyOn(api, "getSettings").mockRejectedValue(new Error("offline"));

    await act(async () => button(SAVE_POLICY).click());
    await settle();

    expect(field(LIFETIME_LABEL).value).toBe("13");
    expect(button(SAVE_POLICY).disabled).toBe(true);
    await openTab("Advanced");
    expect(field(UPLOAD_LABEL).value).toBe("8");
    expect(holder.textContent).toContain(UNSAVED);
  });

  it("shows the value the server enforced, not the one typed", async () => {
    vi.spyOn(api, "setSettings").mockImplementation(async (patch) => {
      patches.push(patch);
      stored = { ...stored, [LIFETIME_KEY]: "720" };
      return undefined as never;
    });
    await openSettings();
    await openTab("Security");
    await type(LIFETIME_LABEL, "9999");

    await act(async () => button(SAVE_POLICY).click());
    await settle();

    expect(field(LIFETIME_LABEL).value).toBe("720");
    expect(button(SAVE_POLICY).disabled).toBe(true);
  });
});

describe("a sign-in policy draft while another section is saved", () => {
  it("survives a save from the bar", async () => {
    await openSettings();
    await openTab("Security");
    await type(LIFETIME_LABEL, "13");
    await openTab("Advanced");
    await type(UPLOAD_LABEL, "8");

    await act(async () => button("Save changes").click());
    await settle();

    expect(stored[UPLOAD_KEY]).toBe("8");
    expect(stored[LIFETIME_KEY]).toBe("12");
    await openTab("Security");
    expect(field(LIFETIME_LABEL).value).toBe("13");
    expect(button(SAVE_POLICY).disabled).toBe(false);
  });

  it("survives a response that arrives after a later edit", async () => {
    let finishSave: () => void = () => {};
    vi.spyOn(api, "setSettings").mockImplementation((patch) => new Promise((resolve) => {
      finishSave = () => { patches.push(patch); stored = { ...stored, ...patch }; resolve(undefined as never); };
    }));
    await openSettings();
    await openTab("Security");
    await type(LIFETIME_LABEL, "13");
    await act(async () => button(SAVE_POLICY).click());

    await openTab("Advanced");
    await type(UPLOAD_LABEL, "8");
    await act(async () => finishSave());
    await settle();

    expect(field(UPLOAD_LABEL).value).toBe("8");
    expect(holder.textContent).toContain(UNSAVED);
    expect(stored[UPLOAD_KEY]).toBe("2");
  });
});

const selectedTab = () => holder.querySelector('[role="tab"][aria-selected="true"]')?.textContent?.trim();

async function openSettingsAt(address: string) {
  const router = createMemoryRouter([{ path: "*", element: <ToastProvider><Settings /></ToastProvider> }], { initialEntries: [address] });
  await act(async () => root.render(<RouterProvider router={router} />));
  await settle();
  return router;
}

// WEB-16: a link to the Destinations tab followed while Settings was open
// changed the address and left the page on the tab it was on.
describe("the Settings tab a link names", () => {
  it("is the one opened when the link is followed from another page", async () => {
    await openSettingsAt("/settings?tab=destinations");
    expect(selectedTab()).toBe("Destinations");
  });

  it("is the one shown when the link is followed with Settings already open", async () => {
    const router = await openSettingsAt("/settings");
    expect(selectedTab()).toBe("Backups");

    await act(async () => { await router.navigate("/settings?tab=destinations"); });
    await settle();

    expect(selectedTab()).toBe("Destinations");
  });

  it("stays where a click put it when the address names no tab", async () => {
    await openSettingsAt("/settings");
    await openTab("Security");
    expect(selectedTab()).toBe("Security");
  });
});

