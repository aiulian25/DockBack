import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { createMemoryRouter, RouterProvider } from "react-router-dom";
import { api, SessionDevice } from "../api";
import { ToastProvider } from "../components/Toast";
import Settings from "./Settings";

// Settings → Security, the signed-in devices. "Only this browser is signed in"
// is an assurance: it is shown only when a list that loaded supports it.

const SECURITY_TAB = "/settings?tab=security";
const ONLY_THIS_BROWSER = "Only this browser is signed in.";
const ONE_OTHER_DEVICE = "One other device is signed in.";
const NO_SESSIONS = "No active sessions.";
const LOADING_DEVICES = "Loading signed-in devices…";
const RETRY = "Try again";
const OUT_OF_DATE = "may be out of date";
const SERVICE_UNAVAILABLE = 503;
const UNAVAILABLE = new Error("unavailable");
const CHANGE_PASSWORD = "Change Password";
const PASSWORD_CHANGED = "Password changed. 1 other session(s) signed out.";
const CURRENT_PASSWORD = "fixture-current-password";
const NEW_PASSWORD = "fixture-updated-password";
const THIS_BROWSER: SessionDevice = { id: "one", current: true, device: "Fixture browser", created_at: 12345, last_seen: 12345 } as SessionDevice;
const TABLET: SessionDevice = { ...THIS_BROWSER, id: "two", current: false, device: "Fixture tablet" };

let holder: HTMLDivElement;
let root: Root;

const settle = () => act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
const devicesAlert = () => [...holder.querySelectorAll("[role=alert]")].find((alert) => alert.textContent?.includes("signed-in devices"));

async function openSecurity() {
  const router = createMemoryRouter([{ path: "*", element: <ToastProvider><Settings /></ToastProvider> }], { initialEntries: [SECURITY_TAB] });
  await act(async () => root.render(<RouterProvider router={router} />));
  await settle();
}

async function press(inside: Element, label: string) {
  const button = [...inside.querySelectorAll("button")].find((candidate) => candidate.textContent?.trim() === label);
  if (!button) throw new Error(`no button labelled ${label}`);
  await act(async () => button.click());
  await settle();
}

async function fill(field: HTMLInputElement, value: string) {
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(field, value);
    field.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

async function changePassword() {
  const [current, fresh, confirmed] = [...holder.querySelectorAll<HTMLInputElement>("input[type=password]")];
  await fill(current, CURRENT_PASSWORD);
  await fill(fresh, NEW_PASSWORD);
  await fill(confirmed, NEW_PASSWORD);
  await press(holder, CHANGE_PASSWORD);
}

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  vi.stubGlobal("fetch", vi.fn(async () => new Response("{}", { status: SERVICE_UNAVAILABLE })));
  window.history.replaceState({}, "", SECURITY_TAB);
  holder = document.createElement("div");
  document.body.appendChild(holder);
  root = createRoot(holder);
});

afterEach(() => {
  act(() => root.unmount());
  holder.remove();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  window.history.replaceState({}, "", "/");
});

describe("the signed-in devices", () => {
  it("keeps saying loading while the list has not answered", async () => {
    vi.spyOn(api, "listSessions").mockReturnValue(new Promise(() => {}));
    await openSecurity();

    expect(holder.textContent).toContain(LOADING_DEVICES);
    expect(devicesAlert()).toBeUndefined();
  });

  it("gives no assurance when the list could not be read, then shows it after another try", async () => {
    const read = vi.spyOn(api, "listSessions").mockRejectedValueOnce(UNAVAILABLE).mockResolvedValue({ sessions: [THIS_BROWSER] });
    await openSecurity();

    expect(holder.textContent).not.toContain(ONLY_THIS_BROWSER);
    expect(holder.textContent).not.toContain(NO_SESSIONS);
    expect(holder.textContent).not.toContain(LOADING_DEVICES);
    expect(devicesAlert()?.textContent).toContain("Couldn't load the signed-in devices");

    await press(devicesAlert()!, RETRY);

    expect(read).toHaveBeenCalledTimes(2);
    expect(devicesAlert()).toBeUndefined();
    expect(holder.textContent).toContain(ONLY_THIS_BROWSER);
    expect(holder.textContent).toContain(THIS_BROWSER.device);
  });

  it("warns about another device, and marks the list as possibly out of date when a later read fails", async () => {
    vi.spyOn(api, "listSessions").mockResolvedValueOnce({ sessions: [THIS_BROWSER, TABLET] }).mockRejectedValue(UNAVAILABLE);
    vi.spyOn(api, "revokeSession").mockResolvedValue({} as never);
    await openSecurity();

    expect(holder.textContent).toContain(ONE_OTHER_DEVICE);
    expect(holder.textContent).not.toContain(ONLY_THIS_BROWSER);

    await press(holder, "Sign out");

    expect(devicesAlert()?.textContent).toContain(OUT_OF_DATE);
    expect(holder.textContent).toContain(TABLET.device);
  });
});

// Changing the password signs the other devices out. The list is read again,
// so the page does not say "signed out" beside a warning that they are still in.
describe("the signed-in devices after a password change", () => {
  it("drops the devices the change signed out", async () => {
    const read = vi.spyOn(api, "listSessions").mockResolvedValueOnce({ sessions: [THIS_BROWSER, TABLET] }).mockResolvedValue({ sessions: [THIS_BROWSER] });
    vi.spyOn(api, "changePassword").mockResolvedValue({ revoked_other_sessions: 1 } as never);
    await openSecurity();
    expect(holder.textContent).toContain(TABLET.device);

    await changePassword();

    expect(read).toHaveBeenCalledTimes(2);
    expect(holder.textContent).toContain(PASSWORD_CHANGED);
    expect(holder.textContent).not.toContain(TABLET.device);
    expect(holder.textContent).not.toContain(ONE_OTHER_DEVICE);
    expect(holder.textContent).not.toContain("1 right now");
    expect(holder.textContent).toContain(ONLY_THIS_BROWSER);
  });

  it("keeps the password result and marks the list as possibly out of date when the list cannot be read again", async () => {
    vi.spyOn(api, "listSessions").mockResolvedValueOnce({ sessions: [THIS_BROWSER, TABLET] }).mockRejectedValue(UNAVAILABLE);
    vi.spyOn(api, "changePassword").mockResolvedValue({ revoked_other_sessions: 1 } as never);
    await openSecurity();

    await changePassword();

    expect(holder.textContent).toContain(PASSWORD_CHANGED);
    expect(devicesAlert()?.textContent).toContain(OUT_OF_DATE);
  });

  it("does not read the list again when the password change is refused", async () => {
    const read = vi.spyOn(api, "listSessions").mockResolvedValue({ sessions: [THIS_BROWSER, TABLET] });
    vi.spyOn(api, "changePassword").mockRejectedValue(new Error("current password is wrong"));
    await openSecurity();

    await changePassword();

    expect(read).toHaveBeenCalledTimes(1);
    expect(holder.textContent).toContain("current password is wrong");
    expect(holder.textContent).toContain(TABLET.device);
  });
});
