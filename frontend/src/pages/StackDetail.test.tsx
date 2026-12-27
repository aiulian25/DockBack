import { ToastProvider } from "../components/Toast";
import { afterEach, expect, it, vi } from "vitest";
import { act, StrictMode } from "react";
import { createRoot, Root } from "react-dom/client";
import { createMemoryRouter, RouterProvider } from "react-router-dom";
import { api } from "../api";
import StackDetail from "./StackDetail";

let root: Root;
afterEach(() => {
  act(() => root.unmount());
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

it("locks label-managed mounts and waits for a single confirmed write before backup", async () => {
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  let scans = 0;
  vi.stubGlobal("fetch", async (url: string) => {
    const path = String(url).split("?")[0];
    if (path.endsWith("/mounts")) scans++;
    const data = path.endsWith("/options") ? ["locked", "manual"].map(name =>
      ({ name, container_id: name, backup_options: {}, mounts_total: 1 })) :
      path.endsWith("/mounts") ? [{ type: "bind", destination: "/data", source: "/srv/data",
        label_managed: path.includes("/locked/"), selected: false }] :
      path.endsWith("/backups") ? { items: [] } : [];
    return new Response(JSON.stringify(data), { headers: { "Content-Type": "application/json" } });
  });
  let finish!: () => void;
  const save = vi.spyOn(api, "setMountSelection").mockImplementation(() =>
    new Promise(resolve => { finish = () => resolve({ mounts: ["/data"], total: 1 }); }));
  const holder = document.createElement("div");
  root = createRoot(holder);
  const router = createMemoryRouter([{ path: "/:id/:project", element: <ToastProvider><StackDetail /></ToastProvider> }],
    { initialEntries: ["/local/project"] });
  await act(async () => { root.render(<StrictMode><RouterProvider router={router} /></StrictMode>); });
  await act(async () => {
    holder.querySelectorAll<HTMLButtonElement>("button[aria-expanded=false]").forEach(button => button.click());
  });
  const box = (locked: boolean) => Array.from(holder.querySelectorAll("label"))
    .find(l => l.textContent?.includes("/data") && !!l.querySelector("input[title]") === locked)!
    .querySelector("input")!;
  const buttons = Array.from(holder.querySelectorAll("button")).filter(b => /Back up stack|Start backup/.test(b.textContent ?? ""));
  expect(buttons).toHaveLength(2);
  expect(box(true).disabled).toBe(true);
  const initialScans = scans;
  await act(async () => { box(false).click(); });
  expect(save).toHaveBeenCalledExactlyOnceWith("local", "manual", ["/data"]);
  expect(box(false).disabled).toBe(true);
  expect(buttons.every(b => b.disabled)).toBe(true);
  await act(async () => { finish(); });
  expect(scans).toBe(initialScans);
  expect(box(false).checked).toBe(true);
  save.mockRejectedValueOnce(new Error("write failed"));
  await act(async () => { box(false).click(); });
  expect(scans).toBe(initialScans + 1);
  expect(holder.textContent).toContain("Couldn’t save");
  expect(box(false).checked).toBe(false);
  expect(buttons.every(b => !b.disabled)).toBe(true);
});
