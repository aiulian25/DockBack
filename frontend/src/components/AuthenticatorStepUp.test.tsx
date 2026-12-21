import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import PasskeysCard from "./PasskeysCard";
import TwoFactorCard from "./TwoFactorCard";

// Turning on 2FA and removing a passkey ask for the password first, as adding a
// passkey does: a session alone could otherwise enrol its own authenticator and
// remove the owner's passkeys. These render the real cards over the real API
// client and read what reaches the wire.

vi.mock("qrcode", () => ({ toDataURL: async () => "data:image/png;base64," }));

const TEST_PASSWORD = "test-password";
const PASSKEY_ID = "pk-1";
const PASSKEY_PATH = `/api/account/passkeys/${PASSKEY_ID}`;
const TOTP_BEGIN_PATH = "/api/account/2fa/begin";
const ENROLMENT_SECRET = "JBSWY3DPEHPK3PXP";

type Sent = { method: string; path: string; body: Record<string, string> };

function reply(status: number, body: unknown): Response {
  return { status, ok: status >= 200 && status < 300, statusText: "", text: async () => JSON.stringify(body) } as unknown as Response;
}

const STEP_UP = () => reply(401, { error: "re-authentication required", step_up_required: true, totp_required: false });

let holder: HTMLDivElement;
let root: Root;
let sent: Sent[];

function fakeApi(answer: (request: Sent) => Response | undefined) {
  vi.stubGlobal("fetch", vi.fn(async (path: string, init?: RequestInit) => {
    const request = { method: init?.method ?? "GET", path: new URL(path, "http://dockback.test").pathname, body: JSON.parse(String(init?.body ?? "{}")) };
    sent.push(request);
    const answered = answer(request);
    if (!answered) throw new Error(`the fake API has no answer for ${request.method} ${request.path}`);
    return answered;
  }));
}

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  vi.stubGlobal("confirm", vi.fn(() => true));
  sent = [];
  holder = document.createElement("div");
  document.body.appendChild(holder);
  root = createRoot(holder);
});

afterEach(() => {
  act(() => root.unmount());
  holder.remove();
  vi.unstubAllGlobals();
});

const settle = () => act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });

function buttonLabelled(label: string): HTMLButtonElement {
  const button = [...holder.querySelectorAll("button")].find((b) => b.textContent?.includes(label) || b.getAttribute("aria-label") === label);
  if (!button) throw new Error(`no button labelled "${label}"`);
  return button;
}

async function click(element: HTMLElement) {
  await act(async () => { element.click(); });
  await settle();
}

async function confirmPassword(label: string) {
  const field = holder.querySelector<HTMLInputElement>('input[type="password"]');
  if (!field) throw new Error("no password prompt");
  const setValue = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")?.set;
  await act(async () => {
    setValue?.call(field, TEST_PASSWORD);
    field.dispatchEvent(new Event("input", { bubbles: true }));
  });
  await click(buttonLabelled(label));
}

describe("changing how the owner signs in asks for the password", () => {
  it("removing a passkey retries with the password the prompt took", async () => {
    let removed = false;
    fakeApi((request) => {
      if (request.path === "/api/account/passkeys" && request.method === "GET") {
        const passkeys = removed ? [] : [{ id: PASSKEY_ID, name: "Laptop", synced: false, created_at: 1_700_000_000, last_used_at: 0 }];
        return reply(200, { usable: true, reason: "", origin: "", passkeys });
      }
      if (request.path !== PASSKEY_PATH || request.method !== "DELETE") return undefined;
      if (request.body.password !== TEST_PASSWORD) return STEP_UP();
      removed = true;
      return reply(200, { status: "removed" });
    });
    await act(async () => { root.render(<PasskeysCard />); });
    await settle();

    await click(buttonLabelled("Remove Laptop"));
    expect(holder.textContent).toContain("Re-authentication required");
    await confirmPassword("Confirm removal");

    const deletes = sent.filter((r) => r.method === "DELETE");
    expect(deletes).toHaveLength(2);
    expect(deletes[0].body.password).toBeUndefined();
    expect(deletes[1].body.password).toBe(TEST_PASSWORD);
    expect(holder.textContent).toContain("No passkeys yet");
  });

  it("turning on 2FA shows the authenticator's key only after the password", async () => {
    fakeApi((request) => {
      if (request.path === "/api/account/2fa") return reply(200, { enabled: false, recovery_remaining: 0 });
      if (request.path !== TOTP_BEGIN_PATH) return undefined;
      if (request.body.password !== TEST_PASSWORD) return STEP_UP();
      return reply(200, { secret: ENROLMENT_SECRET, otpauth_uri: "otpauth://totp/DockBack:admin?secret=" + ENROLMENT_SECRET });
    });
    await act(async () => { root.render(<TwoFactorCard />); });
    await settle();

    await click(buttonLabelled("Enable 2FA"));
    expect(holder.textContent).not.toContain(ENROLMENT_SECRET);
    expect(holder.textContent).toContain("Re-authentication required");
    await confirmPassword("Enable 2FA");

    const begun = sent.filter((r) => r.path === TOTP_BEGIN_PATH);
    expect(begun).toHaveLength(2);
    expect(begun[1].body.password).toBe(TEST_PASSWORD);
    expect(holder.textContent).toContain(ENROLMENT_SECRET);
  });
});
