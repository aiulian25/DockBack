import { act } from "react";
import { createRoot } from "react-dom/client";
import { expect, it, vi } from "vitest";
import type { Node } from "../api";
import { api } from "../api";
import AddNodeModal from "./AddNodeModal";

vi.mock("./ClusterSelect", () => ({ default: () => null }));
vi.mock("../api", () => ({ api: { discoverPortainer: vi.fn(), testNode: vi.fn(async () => ({ ok: true })) } }));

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

it.each(["login", "token"])("enrolls a pinned Portainer environment with %s", async (mode) => {
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  vi.clearAllMocks();
  const div = document.createElement("div");
  document.body.appendChild(div);
  const root = createRoot(div);
  const address = "https://manager.test:9443";
  const pin = "b".repeat(64);
  vi.mocked(api.discoverPortainer).mockResolvedValueOnce({ fingerprint: pin })
    .mockResolvedValueOnce({ environments: [{ id: 3, type: 2, name: "Agent", status: 1 }] });
  const click = async (label: string) => {
    const b = [...document.querySelectorAll("button")].find(b => b.textContent === label)!;
    await act(async () => b.click());
  };
  const fill = async (selector: string, value: string) => {
    const input = document.querySelector<HTMLInputElement>(selector)!;
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, value);
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
  };
  const select = async (value: string) => {
    const s = document.querySelector<HTMLOptionElement>(`option[value="${value}"]`)!.parentElement as HTMLSelectElement;
    await act(async () => { s.value = value; s.dispatchEvent(new Event("change", { bubbles: true })); });
  };
  try {
    await act(async () => root.render(<AddNodeModal open onClose={vi.fn()} onAdded={vi.fn()} nodes={[]} />));
    await select("portainer");
    await fill('input[placeholder^="https"]', address);
    await click("Check certificate");
    expect(api.discoverPortainer).toHaveBeenCalledWith({ transport: "portainer", address });
    expect(document.querySelector('input[type="password"]')).toBeNull();
    await act(async () => document.querySelector<HTMLInputElement>('input[type="checkbox"]')!.click());
    if (mode === "login") await fill('input[placeholder="Portainer account"]', "tester");
    else await select("token");
    await fill('input[type="password"]', "example");
    await click("Discover environments");
    await select("3");
    await click("Test Connection");
    expect(api.testNode).toHaveBeenCalledWith(expect.objectContaining({
      address, transport: "portainer", portainer_pin: pin, portainer_endpoint: 3,
      secret: "example", auth_method: mode, portainer_username: mode === "login" ? "tester" : "",
    }));
    await fill('input[placeholder^="https"]', address + "0");
    expect(document.querySelector('input[type="password"]')).toBeNull();
    expect(document.body.textContent).not.toContain(pin);
  } finally {
    await act(async () => root.unmount());
    div.remove();
    vi.unstubAllGlobals();
  }
});
