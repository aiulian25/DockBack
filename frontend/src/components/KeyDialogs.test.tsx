import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { api } from "../api";
import KeyRotateModal from "./KeyRotateModal";
import KeyEscrowModal from "./KeyEscrowModal";

// Both dialogs ask the operator to confirm they hold a key before something that
// cannot be undone. The confirmation has to be about the key on screen now, and a
// key shown only once must not vanish with a stray click.

const FIRST_KEY = "a".repeat(64);
const SECOND_KEY = "b".repeat(64);
const CURRENT_KEY = "c".repeat(64);
const PRIVATE_KEY = "dummy-private-key-not-a-real-one";
const SERVICE_UNAVAILABLE = 503;

let holder: HTMLDivElement;
let root: Root;

const settle = () => act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
const everything = () => document.body;

function button(label: string) {
  const found = [...everything().querySelectorAll("button")].find((candidate) => candidate.textContent?.trim().startsWith(label));
  if (!found) throw new Error(`no button labelled ${label}`);
  return found as HTMLButtonElement;
}

async function click(label: string) {
  await act(async () => button(label).click());
  await settle();
}

async function type(input: HTMLInputElement, value: string) {
  const setValue = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
  await act(async () => {
    setValue.call(input, value);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  vi.stubGlobal("fetch", vi.fn(async () => new Response("{}", { status: SERVICE_UNAVAILABLE })));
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

describe("confirming the new key is saved before a rotation", () => {
  const fields = () => [...everything().querySelectorAll("input")] as HTMLInputElement[];
  const newKeyField = () => fields().find((input) => input.placeholder.startsWith("generate one"))!;
  const currentKeyField = () => fields().find((input) => input.placeholder.startsWith("the DOCKBACK_ENCRYPTION_KEY"))!;
  const passwordField = () => fields().find((input) => input.type === "password")!;
  const savedBox = () => fields().find((input) => input.type === "checkbox")!;

  async function openWithAConfirmedKey() {
    await act(async () => root.render(<KeyRotateModal open onClose={() => {}} />));
    await type(currentKeyField(), CURRENT_KEY);
    await type(newKeyField(), FIRST_KEY);
    await type(passwordField(), "the account password");
    await act(async () => savedBox().click());
  }

  it("lets the rotation through for the key that was confirmed", async () => {
    await openWithAConfirmedKey();
    expect(savedBox().checked).toBe(true);
    expect(button("Rotate key").disabled).toBe(false);
  });

  it("drops the confirmation when the key is edited", async () => {
    await openWithAConfirmedKey();

    await type(newKeyField(), SECOND_KEY);

    expect(savedBox().checked).toBe(false);
    expect(button("Rotate key").disabled).toBe(true);
  });

  it("drops the confirmation when another key is generated", async () => {
    await openWithAConfirmedKey();

    await click("Generate");

    expect(newKeyField().value).not.toBe(FIRST_KEY);
    expect(savedBox().checked).toBe(false);
    expect(button("Rotate key").disabled).toBe(true);
  });

  it("takes the confirmation back for the same key typed again", async () => {
    await openWithAConfirmedKey();
    await type(newKeyField(), SECOND_KEY);

    await type(newKeyField(), FIRST_KEY);

    expect(savedBox().checked).toBe(true);
  });

  it("cannot be ticked before there is a usable key", async () => {
    await act(async () => root.render(<KeyRotateModal open onClose={() => {}} />));
    expect(savedBox().disabled).toBe(true);
  });
});

describe("leaving the dialog while a once-only key is on screen", () => {
  let closed: ReturnType<typeof vi.fn<() => void>>;

  async function openWithThePrivateKeyShown() {
    closed = vi.fn<() => void>();
    vi.spyOn(api, "writeOnlyStatus").mockResolvedValue({ enabled: false, public_key: "", fingerprint: "" });
    vi.spyOn(api, "enableWriteOnly").mockResolvedValue({ private_key: PRIVATE_KEY, fingerprint: "fp" } as never);
    await act(async () => root.render(<KeyEscrowModal open onClose={closed} />));
    await settle();
    await click("Enable write-only backups");
    expect(everything().textContent).toContain(PRIVATE_KEY);
  }

  it("asks before closing from the Close button, and goes back to the key", async () => {
    await openWithThePrivateKeyShown();

    await click("Close");

    expect(closed).not.toHaveBeenCalled();
    expect(everything().querySelector('[role="alert"]')?.textContent).toContain("shown only once");
    await click("Go back to the key");
    expect(everything().textContent).toContain(PRIVATE_KEY);
    expect(closed).not.toHaveBeenCalled();
  });

  const dialog = () => everything().querySelector('[role="dialog"]') as HTMLElement;

  it("asks before closing from the Escape key", async () => {
    await openWithThePrivateKeyShown();

    await act(async () => { dialog().dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true })); });
    await settle();

    expect(closed).not.toHaveBeenCalled();
    expect(everything().querySelector('[role="alert"]')?.textContent).toContain("shown only once");
    expect(everything().textContent).toContain(PRIVATE_KEY);
  });

  it("asks before closing from a click outside the dialog", async () => {
    await openWithThePrivateKeyShown();

    await act(async () => dialog().parentElement!.click());
    await settle();

    expect(closed).not.toHaveBeenCalled();
    expect(everything().querySelector('[role="alert"]')?.textContent).toContain("shown only once");
  });

  it("closes once the operator says they hold their own copy", async () => {
    await openWithThePrivateKeyShown();
    await click("Close");

    await click("I have my own copy");

    expect(closed).toHaveBeenCalledTimes(1);
  });

  it("closes without asking once the recovery sheet was downloaded", async () => {
    await openWithThePrivateKeyShown();
    URL.createObjectURL = vi.fn(() => "blob:fixture");
    URL.revokeObjectURL = vi.fn();
    vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
    await click("Download recovery sheet");

    await click("Close");

    expect(closed).toHaveBeenCalledTimes(1);
  });

  it("closes without asking when no once-only key is shown", async () => {
    closed = vi.fn<() => void>();
    vi.spyOn(api, "writeOnlyStatus").mockResolvedValue({ enabled: false, public_key: "", fingerprint: "" });
    await act(async () => root.render(<KeyEscrowModal open onClose={closed} />));
    await settle();

    await click("Close");

    expect(closed).toHaveBeenCalledTimes(1);
  });
});
