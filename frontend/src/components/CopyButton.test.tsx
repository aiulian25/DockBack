import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import CopyButton, { COPIED_LABEL, NOT_COPIED_LABEL } from "./CopyButton";

// The Copy buttons of the guide's code blocks and of the Add Node compose file.
// "Copied" may appear only when the browser took the text.

const TEXT = "docker compose up -d";

let holder: HTMLDivElement;
let root: Root;

function clipboardThat(writeText: ((text: string) => Promise<void>) | undefined) {
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: writeText ? { writeText } : undefined });
}

async function pressCopy() {
  await act(async () => { root.render(<CopyButton text={() => TEXT} className="" />); });
  await act(async () => { holder.querySelector("button")!.click(); });
  await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
  return holder.textContent ?? "";
}

beforeEach(() => {
  holder = document.createElement("div");
  document.body.appendChild(holder);
  root = createRoot(holder);
});

afterEach(() => {
  act(() => root.unmount());
  holder.remove();
});

describe("CopyButton", () => {
  it("says Copied when the browser took the text", async () => {
    const taken: string[] = [];
    clipboardThat(async (text) => { taken.push(text); });
    expect(await pressCopy()).toContain(COPIED_LABEL);
    expect(taken).toEqual([TEXT]);
  });

  it("does not say Copied when there is no clipboard", async () => {
    clipboardThat(undefined);
    const shown = await pressCopy();
    expect(shown).toContain(NOT_COPIED_LABEL);
    expect(shown.startsWith(COPIED_LABEL)).toBe(false);
  });

  it("does not say Copied when the browser refuses", async () => {
    clipboardThat(async () => { throw new Error("NotAllowedError"); });
    expect(await pressCopy()).toContain(NOT_COPIED_LABEL);
  });
});
