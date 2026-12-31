import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { api, Passkey } from "../api";
import PasskeysCard from "./PasskeysCard";

// The badge says what the passkey last reported, and does not promise that the
// passkey is on another device.

const BADGE = "backed up";
const REPORTED = { id: "pk-1", name: "Phone", created_at: 1_700_000_000, last_used_at: 0, synced: true } as Passkey;
const NOT_REPORTED = { ...REPORTED, id: "pk-2", name: "Security key", synced: false };

let holder: HTMLDivElement;
let root: Root;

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

describe("the backup badge", () => {
  it("marks only the passkey that reported a backup, as a last-reported state", async () => {
    vi.spyOn(api, "listPasskeys").mockResolvedValue({ usable: true, reason: "", origin: "", passkeys: [REPORTED, NOT_REPORTED] });
    await act(async () => root.render(<PasskeysCard />));
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });

    const rows = [...holder.querySelectorAll("li")];
    const badge = rows[0].querySelector("[title]");
    expect(badge?.textContent).toBe(BADGE);
    expect(badge?.getAttribute("title")).toContain("last used");
    expect(rows[1].textContent).not.toContain(BADGE);
    expect(holder.textContent).not.toContain("synced");
  });
});
