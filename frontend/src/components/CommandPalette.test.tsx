// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { MemoryRouter, useLocation } from "react-router-dom";
import { api, type Container, type ContainerPage, type ContainerQuery, type Destination, type Node } from "../api";
import { __resetPaletteIndex } from "../lib/paletteIndex";
import CommandPalette from "./CommandPalette";

// WEB-16, on the mounted palette: a container past the 500th is found, a server
// that could not be read is named instead of a bare "No matches", the results
// follow the last thing typed, and a destination opens the Destinations tab.

const CONTAINERS_ON_THE_LARGE_NODE = 501;
const LAST_CONTAINER = "unique-last-one";
const NO_MATCHES = "No matches.";
const DESTINATION = "nas-share";
const DESTINATIONS_TAB = "/settings?tab=destinations";

const node = (id: string, name: string) => ({ id, name, cluster: "", address: `${name}.example:22`, reachable: true }) as Node;
const container = (id: string, name: string) => ({ id, name, image: "example:1", stack: "", service: "", state: "running" }) as Container;
const largeInventory = [
  ...Array.from({ length: CONTAINERS_ON_THE_LARGE_NODE - 1 }, (_, position) => container(`c${position}`, `worker-${position}`)),
  container("c-last", LAST_CONTAINER),
];

function serverPage(all: Container[], query: ContainerQuery = {}): ContainerPage {
  const size = query.page_size ?? 0;
  const containers = size > 0 ? all.slice(0, size) : all;
  return { containers, stacks: [], total: all.length, page: 1, page_size: size };
}

let holder: HTMLDivElement;
let root: Root;
let address = "";

function AddressProbe() {
  const location = useLocation();
  address = location.pathname + location.search;
  return null;
}

const settle = () => act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });

async function openPalette(startingAt = "/") {
  await act(async () => {
    root.render(
      <MemoryRouter initialEntries={[startingAt]}>
        <AddressProbe />
        <CommandPalette open onClose={() => {}} />
      </MemoryRouter>,
    );
  });
  await settle();
}

async function type(query: string) {
  const input = holder.querySelector("input")!;
  const setValue = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
  await act(async () => {
    setValue.call(input, query);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

const resultTitles = () => [...holder.querySelectorAll("button[data-idx]")].map((row) => row.textContent ?? "");

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  Element.prototype.scrollIntoView = () => {};
  __resetPaletteIndex();
  vi.spyOn(api, "nodes").mockResolvedValue([node("n1", "large")]);
  vi.spyOn(api, "containersPage").mockImplementation(async (_id, query) => serverPage(largeInventory, query));
  vi.spyOn(api, "destinations").mockResolvedValue([{ id: "d1", name: DESTINATION, type: "webdav" } as Destination]);
  holder = document.createElement("div");
  document.body.appendChild(holder);
  root = createRoot(holder);
});

afterEach(() => {
  act(() => root.unmount());
  holder.remove();
  vi.restoreAllMocks();
});

describe("the command palette", () => {
  it("finds the 501st container of a server", async () => {
    await openPalette();
    await type(LAST_CONTAINER);

    expect(resultTitles().some((title) => title.includes(LAST_CONTAINER))).toBe(true);
    expect(holder.querySelector('[role="status"]')).toBeNull();
  });

  it("says which server it could not read when nothing matches", async () => {
    vi.spyOn(api, "nodes").mockResolvedValue([node("n1", "large"), node("n2", "unplugged")]);
    vi.spyOn(api, "containersPage").mockImplementation(async (id, query) => {
      if (id === "n2") throw new Error("dial tcp: i/o timeout");
      return serverPage(largeInventory, query);
    });
    await openPalette();
    await type("a-container-of-the-unplugged-server");

    expect(holder.textContent).toContain(NO_MATCHES);
    expect(holder.querySelector('[role="status"]')?.textContent).toContain("the containers of unplugged");
  });

  it("shows the results of the last thing typed", async () => {
    await openPalette();
    await type("worker-1");
    await type("worker-12");
    await type(LAST_CONTAINER);

    const titles = resultTitles();
    expect(titles).toHaveLength(1);
    expect(titles[0]).toContain(LAST_CONTAINER);
  });

  it("opens the Destinations tab for a destination, from Settings and from another page", async () => {
    for (const startingAt of ["/", "/settings"]) {
      await openPalette(startingAt);
      await type(DESTINATION);
      const hit = [...holder.querySelectorAll<HTMLButtonElement>("button[data-idx]")].find((row) => row.textContent?.includes(DESTINATION))!;

      await act(async () => hit.click());

      expect(address).toBe(DESTINATIONS_TAB);
      act(() => root.unmount());
      root = createRoot(holder);
    }
  });
});
