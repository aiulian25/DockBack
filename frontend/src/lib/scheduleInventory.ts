// Which scheduled targets may be called "missing". A target is missing only
// against a list of the node's containers that was read successfully and is
// current. A node that could not be asked, or that answered with the list from
// its last contact, proves nothing: its targets are unresolved, and they stay in
// the schedule.
import type { Container, ScheduleTarget } from "../api";

export type NodeInventory =
  | { state: "listed"; containers: Container[] }
  // containers is what the node last reported, when anything is known: good
  // enough to pick from, not to remove by.
  | { state: "unavailable"; reason: string; containers: Container[] };

export const NODE_UNREACHABLE = "the node cannot be reached, so this list is from its last contact";

export function inventoryFrom(answer: { containers: Container[]; reachable?: boolean }): NodeInventory {
  if (answer.reachable === false) return { state: "unavailable", reason: NODE_UNREACHABLE, containers: answer.containers };
  return { state: "listed", containers: answer.containers };
}

export function inventoryFailed(error: unknown): NodeInventory {
  return { state: "unavailable", reason: (error as Error)?.message || "the containers could not be read", containers: [] };
}

const isSpecific = (t: ScheduleTarget) => !!(t.container_id || t.container_name);

/** A saved target is matched by name (it survives recreation), else by the legacy id. */
export const targetIs = (t: ScheduleTarget, c: Container) => (t.container_name ? t.container_name === c.name : t.container_id === c.id);

export function missingTargets(targets: ScheduleTarget[], nodeId: string, inventory: NodeInventory | undefined): ScheduleTarget[] {
  if (inventory?.state !== "listed") return [];
  const live = inventory.containers;
  const liveStacks = new Set(live.map((c) => c.stack).filter(Boolean));
  return targets.filter((t) => {
    if (t.node_id !== nodeId) return false;
    if (t.stack) return !liveStacks.has(t.stack);
    return isSpecific(t) && !live.some((c) => targetIs(t, c));
  });
}

/** Targets on nodes whose containers could not be confirmed; never offered for removal. */
export function unresolvedTargets(targets: ScheduleTarget[], nodeId: string, inventory: NodeInventory | undefined): ScheduleTarget[] {
  if (inventory?.state !== "unavailable") return [];
  return targets.filter((t) => t.node_id === nodeId && (isSpecific(t) || !!t.stack));
}

/**
 * Of the targets a list called missing, those a fresh read still calls missing.
 * The read is repeated because the list on screen can be minutes old; a node
 * that cannot be read again keeps all of its targets.
 */
export async function confirmedMissing(
  candidates: ScheduleTarget[],
  targets: ScheduleTarget[],
  read: (nodeId: string) => Promise<NodeInventory>,
): Promise<{ confirmed: ScheduleTarget[]; inventories: Record<string, NodeInventory> }> {
  const nodeIds = Array.from(new Set(candidates.map((t) => t.node_id)));
  const inventories: Record<string, NodeInventory> = {};
  const confirmed: ScheduleTarget[] = [];
  for (const nodeId of nodeIds) {
    inventories[nodeId] = await read(nodeId);
    const stillMissing = new Set(missingTargets(targets, nodeId, inventories[nodeId]));
    confirmed.push(...candidates.filter((t) => stillMissing.has(t)));
  }
  return { confirmed, inventories };
}

/** Lets only the newest request for a key apply its answer. */
export function latestOnly() {
  const newest: Record<string, number> = {};
  return {
    begin: (key: string) => (newest[key] = (newest[key] ?? 0) + 1),
    isNewest: (key: string, ticket: number) => newest[key] === ticket,
  };
}

/** Why a node's list cannot be relied on, or "" when it can (or is not read yet). */
export const unconfirmedReason = (inventory: NodeInventory | undefined) => (inventory?.state === "unavailable" ? inventory.reason : "");
