import type { StackPlanEntry } from "../api";

type Replicas = StackPlanEntry["other_replicas"];

/** replicaChip is the short label of a plan row whose service runs as several containers. */
export function replicaChip(others: Replicas): string {
  const count = (others || []).length;
  return count === 1 ? "1 replica not included" : `${count} replicas not included`;
}

/**
 * replicaNote says which container of a scaled service this restore brings back and
 * which it leaves out, and where to restore those from.
 */
export function replicaNote(restored: string, others: Replicas): string {
  const names = (others || []).map((replica) => replica.target_name).join(", ");
  return `This service runs as more than one container. This restore brings back ${restored} only. Not restored here, each with a backup of its own: ${names}. Restore them one at a time from the Backups page if you need their data.`;
}
