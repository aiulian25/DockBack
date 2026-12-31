import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { api, type Container, type ContainerPage, type ContainerQuery, type Destination, type Node } from "../api";
import { __resetPaletteIndex, indexIsWhole, readPaletteIndex, unreadNotice } from "./paletteIndex";

// WEB-16: the palette read one page of 500 containers per server and took a
// failed read for an empty list, so a container past the 500th could not be
// found and the palette answered "No matches" over an incomplete list.

const CONTAINERS_ON_THE_LARGE_NODE = 501;
const LAST_CONTAINER = "unique-last-one";

const node = (id: string, name: string) => ({ id, name, cluster: "", address: `${name}.example:22`, reachable: true }) as Node;
const container = (id: string, name: string) => ({ id, name, image: "example:1", stack: "", service: "", state: "running" }) as Container;
const largeInventory = [
  ...Array.from({ length: CONTAINERS_ON_THE_LARGE_NODE - 1 }, (_, position) => container(`c${position}`, `worker-${position}`)),
  container("c-last", LAST_CONTAINER),
];

// Answers the way the server does: a page when a page size is given, and the
// whole list when it is not.
function serverPage(all: Container[], query: ContainerQuery = {}): ContainerPage {
  const size = query.page_size ?? 0;
  const start = ((query.page ?? 1) - 1) * size;
  const containers = size > 0 ? all.slice(start, start + size) : all;
  return { containers, stacks: [], total: all.length, page: query.page ?? 1, page_size: size };
}

beforeEach(() => {
  __resetPaletteIndex();
  vi.spyOn(api, "destinations").mockResolvedValue([{ id: "d1", name: "nas-share", type: "webdav" } as Destination]);
});
afterEach(() => { vi.restoreAllMocks(); });

describe("the command palette's index", () => {
  it("holds a server's container that is past the first 500", async () => {
    vi.spyOn(api, "nodes").mockResolvedValue([node("n1", "large")]);
    vi.spyOn(api, "containersPage").mockImplementation(async (_id, query) => serverPage(largeInventory, query));

    const index = await readPaletteIndex();

    expect(index.containers).toHaveLength(CONTAINERS_ON_THE_LARGE_NODE);
    expect(index.containers.some(({ c }) => c.name === LAST_CONTAINER)).toBe(true);
    expect(indexIsWhole(index)).toBe(true);
    expect(unreadNotice(index)).toBe("");
  });

  it("names a server whose containers could not be read, and keeps the others", async () => {
    vi.spyOn(api, "nodes").mockResolvedValue([node("n1", "large"), node("n2", "unplugged")]);
    vi.spyOn(api, "containersPage").mockImplementation(async (id, query) => {
      if (id === "n2") throw new Error("dial tcp: i/o timeout");
      return serverPage(largeInventory, query);
    });

    const index = await readPaletteIndex();

    expect(index.containers).toHaveLength(CONTAINERS_ON_THE_LARGE_NODE);
    expect(index.nodesUnread.map((unread) => unread.name)).toEqual(["unplugged"]);
    expect(unreadNotice(index)).toContain("the containers of unplugged");
  });

  it("says so when the server list or the destinations could not be read", async () => {
    vi.spyOn(api, "nodes").mockRejectedValue(new Error("offline"));
    vi.spyOn(api, "destinations").mockRejectedValue(new Error("offline"));

    const index = await readPaletteIndex();

    expect(index.serversUnread).toBe(true);
    expect(index.destinationsUnread).toBe(true);
    expect(unreadNotice(index)).toContain("the server list");
    expect(unreadNotice(index)).toContain("the destinations");
  });

  it("reads again after an incomplete read, and keeps a whole one for a while", async () => {
    const nodes = vi.spyOn(api, "nodes").mockResolvedValue([node("n1", "large")]);
    const pages = vi.spyOn(api, "containersPage").mockRejectedValue(new Error("offline"));
    await readPaletteIndex();

    pages.mockImplementation(async (_id, query) => serverPage(largeInventory, query));
    const second = await readPaletteIndex();
    expect(second.containers).toHaveLength(CONTAINERS_ON_THE_LARGE_NODE);
    expect(nodes).toHaveBeenCalledTimes(2);

    await readPaletteIndex();
    expect(nodes).toHaveBeenCalledTimes(2);
  });
});
