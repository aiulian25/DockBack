import { act } from "react";
import { createRoot } from "react-dom/client";
import { expect, it, vi } from "vitest";
import type { Node } from "../api";
import { api } from "../api";
import AddNodeModal from "./AddNodeModal";

vi.mock("./ClusterSelect", () => ({ default: () => null }));
vi.mock("../api", () => ({ api: { testNode: vi.fn(async () => ({ ok: true })) } }));

it("offers direct managers only and clears the token when the server changes", async () => {
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  const div = document.createElement("div");
  document.body.appendChild(div);
  const root = createRoot(div);
  const nodes = [
    { id: "local", name: "Main", transport: "local-proxy" },
    { id: "x", name: "Other", transport: "ssh" },
    { id: "s", name: "Satellite", transport: "ssh", portainer_manager: "x", address: "ssh://user@host" },
    { id: "a", name: "Agent", transport: "ssh", portainer_manager: "local" },
    { id: "p", name: "Proxy", transport: "tcp-proxy" },
  ] as Node[];
  try {
    await act(async () => root.render(<AddNodeModal open onClose={vi.fn()} onAdded={vi.fn()} edit={nodes[2]} nodes={nodes} />));
    const select = document.querySelector<HTMLOptionElement>('option[value="local"]')!.parentElement as HTMLSelectElement;
    expect(Array.from(select.options, o => o.value)).toEqual(["", "local", "x"]);
    expect(select.value).toBe("x");
    const input = document.querySelector<HTMLInputElement>('input[placeholder*="saved token"]')!;
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, "dummy-token");
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
    const test = Array.from(document.querySelectorAll("button")).find(b => b.textContent === "Test Connection")!;
    await act(async () => test.click());
    expect(api.testNode).toHaveBeenCalledWith(expect.objectContaining({ portainer_manager: "x", portainer_agent_token: "dummy-token" }));
    await act(async () => {
      select.value = "local";
      select.dispatchEvent(new Event("change", { bubbles: true }));
    });
    expect(input.value).toBe("");
    await act(async () => test.click());
    expect(vi.mocked(api.testNode).mock.lastCall?.[0]).not.toHaveProperty("portainer_agent_token");
  } finally {
    await act(async () => root.unmount());
    div.remove();
    vi.unstubAllGlobals();
  }
});
