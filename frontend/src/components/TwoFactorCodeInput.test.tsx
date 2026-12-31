import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, useState } from "react";
import { createRoot, Root } from "react-dom/client";
import StepUpPrompt from "./StepUpPrompt";
import TwoFactorCodeInput from "./TwoFactorCodeInput";

// A recovery code has letters, so a field that also takes one must be able to
// ask a phone for the full keyboard. The six-digit code keeps the number pad.

const USE_RECOVERY_CODE = "Use a recovery code instead";
const USE_AUTHENTICATOR_CODE = "Use an authenticator code instead";
const AUTHENTICATOR_CODE = "123456";
const RECOVERY_CODE = "abcd-2345";
const TEST_PASSWORD = "fixture-password";

let holder: HTMLDivElement;
let root: Root;

function Field() {
  const [code, setCode] = useState("");
  return <TwoFactorCodeInput value={code} onValue={setCode} />;
}

const field = () => holder.querySelector<HTMLInputElement>("input:not([type=password])")!;

async function enter(input: HTMLInputElement, value: string) {
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, value);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

async function press(label: string) {
  const button = [...holder.querySelectorAll("button")].find((candidate) => candidate.textContent?.trim() === label);
  if (!button) throw new Error(`no button labelled ${label}`);
  await act(async () => button.click());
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
});

describe("the two-factor code field", () => {
  it("asks for the number pad for an authenticator code", async () => {
    await act(async () => root.render(<Field />));
    await enter(field(), AUTHENTICATOR_CODE);

    expect(field().inputMode).toBe("numeric");
    expect(field().autocomplete).toBe("one-time-code");
    expect(field().value).toBe(AUTHENTICATOR_CODE);
  });

  it("switches to the full keyboard for a recovery code, clearing what was typed, and back", async () => {
    await act(async () => root.render(<Field />));
    await enter(field(), "12");
    await press(USE_RECOVERY_CODE);

    expect(field().inputMode).toBe("text");
    expect(field().value).toBe("");
    expect(document.activeElement).toBe(field());

    await enter(field(), RECOVERY_CODE);
    expect(field().value).toBe(RECOVERY_CODE);

    await press(USE_AUTHENTICATOR_CODE);
    expect(field().inputMode).toBe("numeric");
    expect(field().value).toBe("");
  });

  it("switches by itself when a pasted or typed code has letters, keeping the code", async () => {
    await act(async () => root.render(<Field />));
    await enter(field(), RECOVERY_CODE);

    expect(field().inputMode).toBe("text");
    expect(field().value).toBe(RECOVERY_CODE);
  });
});

describe("the re-authentication prompt", () => {
  it("sends a recovery code typed in recovery mode, once", async () => {
    const confirmed = vi.fn();
    await act(async () => root.render(<StepUpPrompt totp busy={false} error="" confirmLabel="Confirm" onConfirm={confirmed} />));
    await enter(holder.querySelector<HTMLInputElement>("input[type=password]")!, TEST_PASSWORD);
    await press(USE_RECOVERY_CODE);
    await enter(field(), RECOVERY_CODE);
    await press("Confirm");

    expect(confirmed).toHaveBeenCalledTimes(1);
    expect(confirmed).toHaveBeenCalledWith(TEST_PASSWORD, RECOVERY_CODE);
  });
});
