import type { WaitingBackup } from "../api";
import { queuedBy } from "./waitingBackups";

type NamedBackup = Pick<WaitingBackup, "target" | "node_name">;

export const HELD_CARD_LABEL = "Backups held for review";
export const HELD_EXPLANATION =
  "These were queued when the application backup you restored was taken. They may have run since, so none has been started. Run the ones you still want and dismiss the rest.";

const SECONDS_TO_MILLISECONDS = 1000;

export function heldHeading(count: number): string {
  return count === 1 ? "1 backup held for review" : `${count} backups held for review`;
}

/** heldDetails says who queued a held backup and when, as the restored backup recorded it. */
export function heldDetails(row: WaitingBackup): string {
  const queuedOn = new Date(row.queued_at * SECONDS_TO_MILLISECONDS).toLocaleString();
  return `${queuedBy(row)} · queued ${queuedOn}`;
}

export const runLabel = (row: NamedBackup) => `Run the held backup of ${row.target} on ${row.node_name}`;
export const dismissLabel = (row: NamedBackup) => `Dismiss the held backup of ${row.target} on ${row.node_name}`;
export const runNotice = (row: NamedBackup) => `The backup of ${row.target} on ${row.node_name} is queued and will start in its turn.`;
export const dismissedNotice = (row: NamedBackup) => `The held backup of ${row.target} on ${row.node_name} was dismissed. It did not run.`;
export const notChangedNotice = (row: NamedBackup, reason: string) =>
  `The held backup of ${row.target} on ${row.node_name} was not changed: ${reason}`;
