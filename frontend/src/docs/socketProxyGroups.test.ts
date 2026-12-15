import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import addNodeDialog from "../components/AddNodeModal.tsx?raw";

// SP-5: the socket proxy's image lets some groups through unless it is told
// otherwise. The compose file named nine groups and the proxy let eleven through,
// while the guide said that anything outside its list is refused. A list that
// names what the image lets through by itself is the whole of what the proxy
// allows, so every copy of the list has to name it.

// Vite serves nothing from above the frontend, so the compose file is read from disk.
const COMPOSE_FILE_FROM_HERE = "../../../docker-compose.yml";
const PROXY_ARTICLE = "./content/security/socket-proxy.md";
const ADD_NODE_DIALOG = "components/AddNodeModal.tsx";
// What tecnativa/docker-socket-proxy lets through when its environment says nothing.
const LET_THROUGH_UNASKED = ["EVENTS", "PING", "VERSION"];
// The one group a node can do without: a registry is then not asked about an image.
const OPTIONAL_GROUP = "DISTRIBUTION";
const EXAMPLES_FOR_A_REMOTE_NODE = [PROXY_ARTICLE, "./content/nodes/synology.md", "./content/nodes/remote-linux.md", ADD_NODE_DIALOG];
const GROUP_SWITCHED_ON = /^\s*([A-Z_]+):\s*1\b/;

const composeFile = readFileSync(new URL(COMPOSE_FILE_FROM_HERE, import.meta.url), "utf8");

// The same in-app articles Docs.tsx loads, plus the Add Node dialog's Copy snippet.
const guidance: Record<string, string> = {
  ...(import.meta.glob("./content/**/*.md", { query: "?raw", import: "default", eager: true }) as Record<string, string>),
  [ADD_NODE_DIALOG]: addNodeDialog,
};

/** Each run of consecutive `GROUP: 1` lines of a text: one copy of the proxy's list. */
function groupLists(text: string): string[][] {
  const lists: string[][] = [];
  let current: string[] = [];
  for (const line of `${text}\n`.split("\n")) {
    const group = GROUP_SWITCHED_ON.exec(line)?.[1];
    if (group) {
      current.push(group);
      continue;
    }
    if (current.length > 0) lists.push(current);
    current = [];
  }
  return lists;
}

function leftOut(list: string[], wanted: string[]): string[] {
  return wanted.filter((group) => !list.includes(group));
}

/** What is wrong with each copy of the list in the guidance, measured against the compose file's. */
function wrongCopies(sources: Record<string, string>, shipped: string[]): string[] {
  return Object.keys(sources).flatMap((file) =>
    groupLists(sources[file]).flatMap((list) => [
      ...leftOut(list, LET_THROUGH_UNASKED).map((group) => `${file}: lets ${group} through without naming it`),
      ...leftOut(shipped, list).map((group) => `${file}: names ${group}, which the compose file does not`),
    ]),
  );
}

describe("the socket proxy's group list", () => {
  const shippedLists = groupLists(composeFile);
  const shipped = shippedLists[0] ?? [];

  it("names in the compose file every group the image lets through unasked", () => {
    expect(shippedLists).toHaveLength(1);
    expect(leftOut(shipped, LET_THROUGH_UNASKED)).toEqual([]);
  });

  it("is the compose file's list in the guide, group for group", () => {
    const [stated] = groupLists(guidance[PROXY_ARTICLE]);
    expect([...stated].sort()).toEqual([...shipped].sort());
  });

  it("lets nothing through unnamed in any copy, and names nothing the compose file does not", () => {
    expect(wrongCopies(guidance, shipped)).toEqual([]);
  });

  it("is in every example for a remote node, which may leave out only the registry peek", () => {
    for (const file of EXAMPLES_FOR_A_REMOTE_NODE) {
      const lists = groupLists(guidance[file]);
      const example = lists[lists.length - 1] ?? [];
      const mustBeNamed = shipped.filter((group) => group !== OPTIONAL_GROUP);
      expect(leftOut(example, mustBeNamed), file).toEqual([]);
    }
  });

  it("recognises a list, and a copy that is wrong", () => {
    expect(groupLists("services:\n  proxy:\n    environment:\n      PING: 1 # reachable\n      POST: 1\n    ports: []\nEXEC: 1")).toEqual([
      ["PING", "POST"],
      ["EXEC"],
    ]);
    expect(groupLists("PORT: 1000\nlevel: 1\n")).toEqual([]);
    expect(wrongCopies({ example: "VERSION: 1\nPING: 1\nSWARM: 1\n" }, ["VERSION", "PING", "EVENTS"])).toEqual([
      "example: lets EVENTS through without naming it",
      "example: names SWARM, which the compose file does not",
    ]);
  });
});
