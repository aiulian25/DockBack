import { act } from "react";
import { createRoot } from "react-dom/client";
import { expect, it, vi } from "vitest";
import type { Node } from "../api";
import { api } from "../api";
import AddNodeModal from "./AddNodeModal";

vi.mock("./ClusterSelect", () => ({ default: () => null }));
vi.mock("../api", () => ({ api: { discoverPortainer: vi.fn(), trustPortainer: vi.fn(async () => ({ trusted: true })), portainerBatch: vi.fn(), testNode: vi.fn(async () => ({ ok: true })) } }));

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

it.each(["login", "token"])("tests, adds and retries selected Portainer environments with %s", async (mode) => {
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  vi.clearAllMocks();
  const div = document.createElement("div");
  document.body.appendChild(div);
  const root = createRoot(div);
  const address = "https://manager.test:9443";
  const pin = "b".repeat(64);
  vi.mocked(api.discoverPortainer).mockResolvedValueOnce({ fingerprint: pin })
    .mockResolvedValueOnce({ local_endpoints: [8], environments: [
      { id: 3, type: 2, name: "Agent", status: 1 },
      { id: 4, type: 1, name: "Direct", status: 1 },
      { id: 5, type: 2, name: "Offline", status: 2 },
      { id: 6, type: 2, name: "Saved", status: 1 },
      { id: 8, type: 1, name: "Proxy", status: 1 },
    ] });
  const onClose = vi.fn(), onAdded = vi.fn();
  const nodes = [
    { address: address + "/", transport: "portainer", name: "Saved", portainer_endpoint: 6 },
    { address: "https://other.test", transport: "portainer", name: "Agent", portainer_endpoint: 3 },
  ] as Node[];
  vi.mocked(api.portainerBatch)
    .mockResolvedValueOnce([{ endpoint: 4, error: "HTTP 502" }, { endpoint: 3 }])
    .mockResolvedValueOnce([{ endpoint: 3, node_id: "ok" }, { endpoint: 4, error: "Still offline" }])
    .mockResolvedValueOnce([{ endpoint: 4, node_id: "recovered" }]);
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
    await act(async () => root.render(<AddNodeModal open onClose={onClose} onAdded={onAdded} nodes={nodes} />));
    await select("portainer");
    await fill('input[placeholder^="https"]', address);
    await click("Continue");
    expect(api.discoverPortainer).toHaveBeenCalledWith({ transport: "portainer", address });
    expect(document.querySelector('input[type="password"]')).toBeNull();
    await act(async () => document.querySelector<HTMLInputElement>('input[type="checkbox"]')!.click());
    expect(api.trustPortainer).toHaveBeenCalledWith(address, pin);
    expect(document.body.textContent).not.toContain("I trust this certificate");
    if (mode === "login") await fill('input[placeholder="Portainer account"]', "tester");
    else await select("token");
    await fill('input[type="password"]', "example");
    await click("Discover environments");
    const boxes = [...document.querySelectorAll<HTMLInputElement>('input[type="checkbox"]')];
    const [all, agent, direct, offline, saved, proxy] = boxes;
    expect([offline.disabled, saved.disabled, proxy.disabled]).toEqual([true, true, true]);
    await act(async () => agent.click());
    expect(all.indeterminate).toBe(true);
    await act(async () => all.click());
    expect(boxes.map(b => b.checked)).toEqual([true, true, true, false, false, false]);
    const input = 'input[aria-label="Node name for Direct #4"]';
    await fill(input, "agent (2)");
    expect(document.querySelector('[role="alert"]')).not.toBeNull();
    await fill(input, "My server");
    await click("Test selected");
    expect(api.portainerBatch).toHaveBeenCalledWith(expect.objectContaining({
      address, transport: "portainer", portainer_pin: pin, action: "test",
      items: [{ endpoint: 3, name: "Agent (2)" }, { endpoint: 4, name: "My server" }],
      secret: "example", auth_method: mode, portainer_username: mode === "login" ? "tester" : "",
    }));
    expect(document.body.textContent).toContain("HTTP 502");
    expect(document.body.textContent).toContain("Reachable");
    expect(onAdded).not.toHaveBeenCalled();
    await click("Add 2 nodes");
    expect(onAdded).toHaveBeenCalledOnce();
    expect(onClose).not.toHaveBeenCalled();
    expect(agent.disabled && !agent.checked && direct.checked).toBe(true);
    expect(document.body.textContent).toContain("Still offline");
    await click("Add Node");
    expect(api.portainerBatch).toHaveBeenLastCalledWith(expect.objectContaining({
      action: "add", items: [{ endpoint: 4, name: "My server" }],
    }));
    expect(onClose).toHaveBeenCalledOnce();
    expect(onAdded).toHaveBeenCalledTimes(2);
    await fill('input[type="password"]', "replacement");
    expect(document.body.textContent).not.toContain("Select all available");
    await fill('input[placeholder^="https"]', address + "0");
    expect(document.querySelector('input[type="password"]')).toBeNull();
    expect(document.body.textContent).not.toContain(pin);
  } finally {
    await act(async () => root.unmount());
    div.remove();
    vi.unstubAllGlobals();
  }
});

it("skips the prompt for a remembered manager and requires confirmation after a change", async () => {
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  vi.clearAllMocks();
  const div = document.createElement("div");
  document.body.appendChild(div);
  const root = createRoot(div);
  const pin = "a".repeat(64), replacement = "b".repeat(64);
  const address = "https://manager.test:9443";
  const edit = { id: "api", transport: "portainer", name: "Server", address,
    portainer_pin: pin, portainer_endpoint: 2, portainer_auth: "token" } as Node;
  const click = async (label: string) => {
    const button = [...document.querySelectorAll("button")].find(b => b.textContent === label)!;
    await act(async () => button.click());
  };
  vi.mocked(api.discoverPortainer)
    .mockResolvedValueOnce({ fingerprint: pin, trusted: true })
    .mockResolvedValueOnce({ fingerprint: replacement, changed: true, trusted: false });
  try {
    await act(async () => root.render(<AddNodeModal open onClose={vi.fn()} onAdded={vi.fn()} nodes={[]} />));
    const transport = document.querySelector('option[value="portainer"]')!.parentElement as HTMLSelectElement;
    await act(async () => { transport.value = "portainer"; transport.dispatchEvent(new Event("change", { bubbles: true })); });
    const input = document.querySelector<HTMLInputElement>('input[placeholder^="https"]')!;
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, address);
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await click("Continue");
    expect(document.body.textContent).not.toContain("I trust");
    expect(document.querySelector('input[type="password"]')).not.toBeNull();
    await act(async () => root.render(<AddNodeModal open edit={edit} onClose={vi.fn()} onAdded={vi.fn()} nodes={[edit]} />));
    expect(document.body.textContent).not.toContain("Compare this");
    expect(api.trustPortainer).not.toHaveBeenCalled();
    await click("Check certificate");
    expect(api.discoverPortainer).toHaveBeenLastCalledWith({ transport: "portainer", address });
    expect(document.body.textContent).toContain("certificate has changed");
    expect(document.querySelector('input[type="password"]')).toBeNull();
    await act(async () => document.querySelector<HTMLInputElement>('input[type="checkbox"]')!.click());
    expect(api.trustPortainer).toHaveBeenCalledWith(address, replacement);
    expect(document.body.textContent).not.toContain("certificate has changed");
    expect(document.querySelector<HTMLInputElement>('input[type="password"]')!.placeholder).toBe("Required");
  } finally {
    await act(async () => root.unmount());
    div.remove();
    vi.unstubAllGlobals();
  }
});
