import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { createMemoryRouter, RouterProvider } from "react-router-dom";
import { api, Node, ReviewContainer } from "../api";
import MountReview from "./MountReview";

let holder: HTMLDivElement;
let root: Root;
const fixtures = ["app", "worker", "locked"].map((name, i): ReviewContainer => ({
  id: name, name, state: "running", stack: "project", revision: "rev-" + name, last: 90, locked: i === 2,
  mounts: [{ type: "bind", name: "", source: "/srv/shared", rw: i === 0, destination: "/config",
    choice: i === 0 ? "exclude" : "auto", remembered: i === 0, result: i === 0 ? "skipped" : "included" }],
}));

beforeEach(async () => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  holder = document.createElement("div");
  root = createRoot(holder);
  vi.spyOn(api, "nodes").mockResolvedValue([{ id: "one", name: "One" }, { id: "two", name: "Two" }] as Node[]);
  vi.spyOn(api, "mountReview").mockResolvedValue({ containers: fixtures, folders: [], suggestions: ["/srv"], revision: "snapshot" });
  vi.spyOn(api, "saveMountReview").mockResolvedValue({ saved: 1 });
  await act(async () => { root.render(<RouterProvider router={createMemoryRouter([{ path: "/", element: <MountReview /> }])} />); });
});
afterEach(() => {
  act(() => root.unmount());
  vi.restoreAllMocks();
});
const select = (name: string) => holder.querySelector<HTMLSelectElement>(`select[aria-label="${name}"]`)!;
async function choose(label: string, value: string) {
  await act(async () => {
    const field = select(label);
    field.value = value;
    field.dispatchEvent(new Event("change", { bubbles: true }));
  });
}
async function click(label: string) {
  const button = Array.from(holder.querySelectorAll("button")).find(b => b.textContent === label)!;
  await act(async () => { button.click(); });
}

it("stages edits across filters and saves only the selected server and destination", async () => {
  expect(select("app /config").value).toBe("original");
  await choose("Filter mounts", "skipped");
  expect(select("worker /config")).toBeNull();
  await choose("app /config", "auto");
  expect(select("Server").disabled).toBe(true);
  await choose("Filter mounts", "failed");
  await click("Review 1 change");
  expect(holder.textContent).toContain("From Remembered · Exclude");
  expect(api.saveMountReview).not.toHaveBeenCalled();
  await click("Save 1 change");
  expect(api.saveMountReview).toHaveBeenCalledWith("one", [
    { id: "app", revision: "rev-app", choices: { "/config": "auto" } },
  ]);
  expect(select("Server").disabled).toBe(false);
  await choose("Server", "two");
  expect(api.mountReview).toHaveBeenLastCalledWith("two");
});
it("leaves label-managed siblings alone and keeps pending changes on conflict", async () => {
  vi.mocked(api.saveMountReview).mockRejectedValueOnce(new Error("Reload to review"));
  await choose("Apply to visible mounts of /srv/shared", "exclude");
  await click("Review 2 changes");
  expect(holder.textContent).toContain("Exclude for 2 mounts");
  await click("Save 2 changes");
  expect(vi.mocked(api.saveMountReview).mock.calls[0][1].map(x => x.id)).toEqual(["app", "worker"]);
  expect(holder.textContent).toContain("Reload to review");
  await click("Edit choices");
  expect(select("worker /config").value).toBe("exclude");
  await click("Discard");
  expect(select("worker /config").value).toBe("auto");
  expect(select("Server").disabled).toBe(false);
});

it("filters to outside binds and reviews a folder with a per-container exception", async () => {
  const other = ["/srv", "/srv-old/config", "/offsite/photos"].map((source, i) => ({
    ...fixtures[1].mounts[0], source, destination: "/path" + i,
  }));
  const containers = [...fixtures, {
    ...fixtures[1], id: "more", name: "more",
    mounts: [...other, { ...other[0], destination: "/vol", type: "volume" as const, name: "store" }],
  }];
  vi.mocked(api.mountReview).mockResolvedValue({ containers, folders: [], suggestions: ["/srv"], revision: "v2" });
  await choose("Server", "two");
  await choose("Add folder rule", "/srv");
  expect(select("Filter mounts").value).toBe("outside");
  expect(select("app /config")).toBeNull();
  expect(select("more /vol")).toBeNull();
  for (const m of other) expect(select("more " + m.destination)).toBeTruthy();
  expect(holder.textContent).toContain("previously remembered");
  await click("Preview matches");
  expect(select("worker /config").selectedOptions[0].textContent).toBe("Include by folder");
  await choose("worker /config", "exclude");
  await click("Outside folders (3)");
  await click("Review 2 changes");
  expect(holder.textContent).toContain("Include by folder");
  expect(holder.textContent).toContain("Managed by label");
  expect(api.saveMountReview).not.toHaveBeenCalled();
  await click("Save 2 changes");
  expect(api.saveMountReview).toHaveBeenCalledWith("two", [
    { id: "worker", revision: "rev-worker", choices: { "/config": "exclude" } },
  ], { paths: ["/srv"], revision: "v2" });
});

it("loads saved rules, supports removal and keeps rules scoped to a server", async () => {
  vi.mocked(api.mountReview).mockResolvedValueOnce({
    containers: fixtures, folders: ["/srv"], suggestions: ["/srv"], revision: "r",
  });
  await choose("Server", "two");
  expect(select("Filter mounts").value).toBe("outside");
  await click("Remove");
  await click("Review 1 change");
  expect(holder.textContent).toContain("From Include by folder");
  await click("Save 1 change");
  expect(api.saveMountReview).toHaveBeenCalledWith("two", [], { paths: [], revision: "r" });
  expect(select("Filter mounts").value).toBe("all");
});
