import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { api } from "../api";
import PasskeysCard from "./PasskeysCard";
import TwoFactorCard from "./TwoFactorCard";

// A read that failed is neither "still loading" nor a known state. Both cards
// say so, offer another try, and keep earlier content only when it is marked as
// possibly out of date.

vi.mock("qrcode", () => ({ toDataURL: async () => "data:image/png;base64," }));

const LOADING = "Loading…";
const RETRY = "Try again";
const NO_PASSKEYS = "No passkeys yet.";
const ENABLE_TWO_FACTOR = "Enable 2FA";
const OUT_OF_DATE = "may be out of date";
const PASSKEYS_READY = { usable: true, reason: "", origin: "", passkeys: [] };
const TWO_FACTOR_OFF = { enabled: false, recovery_remaining: 0 };
const UNAVAILABLE = new Error("unavailable");

let holder: HTMLDivElement;
let root: Root;

const settle = () => act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
const alertText = () => holder.querySelector("[role=alert]")?.textContent ?? "";

async function show(card: JSX.Element) {
  await act(async () => root.render(card));
  await settle();
}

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

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  holder = document.createElement("div");
  document.body.appendChild(holder);
  root = createRoot(holder);
});

afterEach(() => {
  act(() => root.unmount());
  holder.remove();
  vi.restoreAllMocks();
});

describe("the passkey card", () => {
  it("keeps saying loading while the read has not answered", async () => {
    vi.spyOn(api, "listPasskeys").mockReturnValue(new Promise(() => {}));
    await show(<PasskeysCard />);

    expect(holder.textContent).toContain(LOADING);
    expect(holder.querySelector("[role=alert]")).toBeNull();
  });

  it("says the read failed, then shows the passkeys after another try", async () => {
    const read = vi.spyOn(api, "listPasskeys").mockRejectedValueOnce(UNAVAILABLE).mockResolvedValue(PASSKEYS_READY);
    await show(<PasskeysCard />);

    expect(holder.textContent).not.toContain(LOADING);
    expect(holder.textContent).not.toContain(NO_PASSKEYS);
    expect(alertText()).toContain("Couldn't load your passkeys");

    await press(RETRY);

    expect(read).toHaveBeenCalledTimes(2);
    expect(holder.querySelector("[role=alert]")).toBeNull();
    expect(holder.textContent).toContain(NO_PASSKEYS);
  });
});

describe("the two-factor card", () => {
  it("says the read failed, then shows the status after another try", async () => {
    vi.spyOn(api, "twofaStatus").mockRejectedValueOnce(UNAVAILABLE).mockResolvedValue(TWO_FACTOR_OFF);
    await show(<TwoFactorCard />);

    expect(holder.textContent).not.toContain(LOADING);
    expect(holder.textContent).not.toContain(ENABLE_TWO_FACTOR);
    expect(alertText()).toContain("Couldn't load the two-factor status");

    await press(RETRY);

    expect(holder.querySelector("[role=alert]")).toBeNull();
    expect(holder.textContent).toContain(ENABLE_TWO_FACTOR);
  });

  it("marks the earlier status as possibly out of date when a later read fails", async () => {
    vi.spyOn(api, "twofaStatus").mockResolvedValueOnce(TWO_FACTOR_OFF).mockRejectedValue(UNAVAILABLE);
    vi.spyOn(api, "twofaBegin").mockResolvedValue({ secret: "fixture", otpauth_uri: "fixture" });
    vi.spyOn(api, "twofaEnable").mockResolvedValue({ recovery_codes: ["fixture-code"] });
    await show(<TwoFactorCard />);
    await press(ENABLE_TWO_FACTOR);
    await type("000000");
    await press("Verify & enable");
    await press("I've saved them — done");

    expect(alertText()).toContain(OUT_OF_DATE);
    expect(holder.textContent).toContain(ENABLE_TWO_FACTOR);
  });
});
