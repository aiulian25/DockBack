import { api, type Container, type Destination, type Node } from "../api";
import { wholeInventory } from "./containerInventory";

export interface IndexedContainer { c: Container; nodeId: string; nodeName: string }

// What the command palette searches, and what of it could not be read: a search
// over a list with a hole in it must not answer "No matches" as if it were whole.
export interface PaletteIndex {
  at: number;
  nodes: Node[];
  containers: IndexedContainer[];
  destinations: Destination[];
  serversUnread: boolean;
  nodesUnread: Node[];
  destinationsUnread: boolean;
}

const FRESH_FOR_MS = 10000;
let cached: PaletteIndex | null = null;

export const indexIsWhole = (index: PaletteIndex): boolean =>
  !index.serversUnread && !index.destinationsUnread && index.nodesUnread.length === 0;

export const freshPaletteIndex = (): PaletteIndex | null =>
  cached && Date.now() - cached.at < FRESH_FOR_MS ? cached : null;

export function __resetPaletteIndex() { cached = null; }

interface NodeReading { node: Node; containers: Container[]; read: boolean }

const readNode = (node: Node): Promise<NodeReading> =>
  wholeInventory(node.id)
    .then((inventory) => ({ node, containers: inventory.containers || [], read: true }))
    .catch(() => ({ node, containers: [], read: false }));

// readPaletteIndex reads every server, every container of each and every
// destination. A read that fails is recorded, never taken for an empty list,
// and an index with a failed read is not kept: the next opening reads again.
export async function readPaletteIndex(): Promise<PaletteIndex> {
  const fresh = freshPaletteIndex();
  if (fresh) return fresh;
  const [nodes, destinations] = await Promise.all([
    api.nodes().catch(() => null),
    api.destinations().catch(() => null),
  ]);
  const readings = await Promise.all((nodes || []).map(readNode));
  const index: PaletteIndex = {
    at: Date.now(),
    nodes: nodes || [],
    containers: readings.flatMap(({ node, containers }) => containers.map((c) => ({ c, nodeId: node.id, nodeName: node.name }))),
    destinations: destinations || [],
    serversUnread: nodes === null,
    nodesUnread: readings.filter((reading) => !reading.read).map((reading) => reading.node),
    destinationsUnread: destinations === null,
  };
  cached = indexIsWhole(index) ? index : null;
  return index;
}

// unreadNotice says what is missing from the results, or nothing when the
// index is whole.
export function unreadNotice(index: PaletteIndex): string {
  const missing: string[] = [];
  if (index.serversUnread) missing.push("the server list");
  if (index.nodesUnread.length > 0) missing.push(`the containers of ${index.nodesUnread.map((node) => node.name).join(", ")}`);
  if (index.destinationsUnread) missing.push("the destinations");
  if (missing.length === 0) return "";
  return `Could not read ${missing.join(" or ")}, so these results leave them out.`;
}
