import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { api } from "../api";
import TwoFactorCard from "./TwoFactorCard";

// The recovery codes are shown once. "Copied" may only appear when the browser
// really took them: an owner who trusts a false "Copied" and finishes has no
// saved code left.

vi.mock("qrcode", () => ({ toDataURL: async () => "data:image/png;base64," }));

const RECOVERY_CODES = ["fixture-code-one", "fixture-code-two"];
const TOTP_CODE = "000000";
const COPIED = "Copied";
const COPY_BUTTON = "Copy codes";
const FINISH_BUTTON = "I've saved them — done";
const SAVE_BY_HAND = "save them by hand";

let holder: HTMLDivElement;
let root: Root;

const settle = () => act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });

async function press(label: string) {
  const button = [...holder.querySelectorAll("button")].find((candidate) => candidate.textContent?.trim() === label);
  if (!button) throw new Error(`no button labelled ${label}`);
  await act(async () => button.click());
  await settle();
}

async function type(value: string) {
  const field = holder.querySelector("input")!;
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(field, value);
    field.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

function clipboardThat(writeText: ((text: string) => Promise<void>) | undefined) {
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: writeText && { writeText } });
}

async function reachRecoveryCodes() {
  await act(async () => root.render(<TwoFactorCard />));
  await settle();
  await press("Enable 2FA");
  await type(TOTP_CODE);
  await press("Verify & enable");
}

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  vi.spyOn(api, "twofaStatus").mockResolvedValue({ enabled: false, recovery_remaining: 0 });
  vi.spyOn(api, "twofaBegin").mockResolvedValue({ secret: "fixture", otpauth_uri: "fixture" });
  vi.spyOn(api, "twofaEnable").mockResolvedValue({ recovery_codes: RECOVERY_CODES });
  holder = document.createElement("div");
  document.body.appendChild(holder);
  root = createRoot(holder);
});

afterEach(() => {
  act(() => root.unmount());
  holder.remove();
  vi.restoreAllMocks();
  Reflect.deleteProperty(navigator, "clipboard");
});

describe("copying the recovery codes", () => {
  it("says the copy failed when the browser has no clipboard", async () => {
    clipboardThat(undefined);
    await reachRecoveryCodes();
    await press(COPY_BUTTON);

    expect(holder.textContent).not.toContain(COPIED);
    expect(holder.querySelector("[role=alert]")?.textContent).toContain(SAVE_BY_HAND);
    expect(holder.textContent).toContain(RECOVERY_CODES[0]);
  });

  it("says the copy failed when the browser refuses it", async () => {
    clipboardThat(async () => { throw new Error("denied"); });
    await reachRecoveryCodes();
    await press(COPY_BUTTON);

    expect(holder.textContent).not.toContain(COPIED);
    expect(holder.querySelector("[role=alert]")?.textContent).toContain(SAVE_BY_HAND);
  });

  it("does not say copied while the browser has not answered", async () => {
    clipboardThat(() => new Promise<void>(() => {}));
    await reachRecoveryCodes();
    await press(COPY_BUTTON);

    expect(holder.textContent).not.toContain(COPIED);
    expect(holder.textContent).toContain(RECOVERY_CODES[0]);
  });

  it("says copied once the browser took every code", async () => {
    const writeText = vi.fn(async () => {});
    clipboardThat(writeText);
    await reachRecoveryCodes();
    await press(COPY_BUTTON);

    expect(writeText).toHaveBeenCalledWith(RECOVERY_CODES.join("\n"));
    expect(holder.querySelector("[role=status]")?.textContent).toContain(COPIED);
    expect(holder.querySelector("[role=alert]")).toBeNull();
  });

  it("lets an owner who saved by hand finish, and clears the failure with the codes", async () => {
    clipboardThat(undefined);
    await reachRecoveryCodes();
    await press(COPY_BUTTON);
    await press(FINISH_BUTTON);

    expect(holder.textContent).not.toContain(RECOVERY_CODES[0]);
    expect(holder.querySelector("[role=alert]")).toBeNull();
  });
});
