// Keeping a page's list of nodes current while the page stays open.
//
// A node's state reaches an open page two ways. The server pushes a
// "node.summary" event when a node's health or inventory changes. And the page
// reloads the list when the event stream reconnects, when its tab comes back into
// view and on a slow poll, which is how it learns what the event does not carry:
// a node added, renamed or forgotten in another tab, a last-seen time, a changed
// host key. The dashboard has always done both. The Servers page loaded its list
// once, so a tab left open on it went on showing a node as healthy long after the
// node had stopped answering (SO-7).
import type { Node } from "../api";

/** The event the server pushes when a node's health or inventory changes. */
export const NODE_SUMMARY_EVENT = "node.summary";

/** What that event carries. */
export interface NodeSummaryEvent {
  node_id: string;
  reachable: boolean;
  error?: string;
  summary?: Node["summary"];
}

// With the stream up the reload only reconciles; with it down the reload is all
// the page has.
const NODE_RELOAD_WHILE_STREAMING_MS = 60000;
const NODE_RELOAD_WITHOUT_STREAM_MS = 8000;

/** How often an open page reloads its nodes, for the state of the event stream. */
export function nodeReloadInterval(streaming: boolean): number {
  return streaming ? NODE_RELOAD_WHILE_STREAMING_MS : NODE_RELOAD_WITHOUT_STREAM_MS;
}

/**
 * withNodeSummary is the list with one node's pushed state put in place. A list
 * that has not loaded yet stays unloaded, and an event for a node the list does
 * not hold changes nothing: the next reload brings the node itself. Pure.
 */
export function withNodeSummary(nodes: Node[] | null, event: NodeSummaryEvent): Node[] | null {
  if (!nodes) return nodes;
  const pushed = { reachable: event.reachable, error: event.error, summary: event.summary };
  return nodes.map((node) => (node.id === event.node_id ? { ...node, ...pushed } : node));
}
