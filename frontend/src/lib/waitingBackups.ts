// What the Backups page says of the backups that are queued and have not started
// (SO-5). The server decides what waits and in which order; this only words its
// answer.
import type { WaitingBackup } from "../api";
import { fmtDuration } from "./format";

/** How many waiting backups the page lists before it is asked for the rest. */
export const WAITING_ROWS_SHOWN_AT_FIRST = 5;

const FIRST_ATTEMPT = 1;
const QUEUED_BY_A_SCHEDULE = "queued by a schedule";
const DETAIL_SEPARATOR = " · ";

/** The event that says a backup started or ended: what waits has changed then. */
export const BACKUP_STATUS_EVENT = "backup.status";

// A backup that starts or ends is announced on the event stream, and the list is
// read again then. One that is queued is not announced, so the list is also read
// on a timer: a slow one beside the stream, and the page's usual one without it.
const WAITING_RELOAD_WHILE_STREAMING_MS = 15000;
const WAITING_RELOAD_WITHOUT_STREAM_MS = 5000;

/** How often an open page reads the waiting list again, for the state of the event stream. */
export function waitingReloadInterval(streaming: boolean): number {
  return streaming ? WAITING_RELOAD_WHILE_STREAMING_MS : WAITING_RELOAD_WITHOUT_STREAM_MS;
}

/** waitingHeading counts the backups that wait. */
export function waitingHeading(count: number): string {
  return count === 1 ? "1 backup waiting to start" : `${count} backups waiting to start`;
}

/** waitedFor says how long a backup has been in the queue. */
export function waitedFor(row: Pick<WaitingBackup, "queued_at">, nowSeconds: number): string {
  return `Waiting ${fmtDuration(Math.max(0, nowSeconds - row.queued_at))}`;
}

/** queuedBy names the schedule that queued a backup, and is empty when none did. */
export function queuedBy(row: Pick<WaitingBackup, "schedule_id" | "schedule_name">): string {
  if (!row.schedule_id) return "";
  if (!row.schedule_name) return QUEUED_BY_A_SCHEDULE;
  return `queued by the schedule ${row.schedule_name}`;
}

/** attemptNote marks the try after a failure, and is empty for a first try. */
export function attemptNote(row: Pick<WaitingBackup, "attempt">): string {
  if (row.attempt <= FIRST_ATTEMPT) return "";
  return `retry, attempt ${row.attempt}`;
}

/** canStartIn says how long a backup is still held back for, and is empty once it may start. */
export function canStartIn(row: Pick<WaitingBackup, "not_before">, nowSeconds: number): string {
  const secondsLeft = row.not_before - nowSeconds;
  if (secondsLeft <= 0) return "";
  return `can start in ${fmtDuration(secondsLeft)}`;
}

/** waitingDetails is the line under a waiting backup's name. */
export function waitingDetails(row: WaitingBackup, nowSeconds: number): string {
  const details = [waitedFor(row, nowSeconds), queuedBy(row), attemptNote(row), canStartIn(row, nowSeconds)];
  return details.filter((detail) => detail !== "").join(DETAIL_SEPARATOR);
}

/** shownWaiting is the part of the list the page shows: the first few, or all of it once asked. */
export function shownWaiting(rows: WaitingBackup[], showingAll: boolean): WaitingBackup[] {
  if (showingAll) return rows;
  return rows.slice(0, WAITING_ROWS_SHOWN_AT_FIRST);
}

/** restOfTheListLabel is what the button under the list offers, and is empty when the list is short enough to show whole. */
export function restOfTheListLabel(total: number, showingAll: boolean): string {
  if (total <= WAITING_ROWS_SHOWN_AT_FIRST) return "";
  if (showingAll) return `Show the first ${WAITING_ROWS_SHOWN_AT_FIRST}`;
  return `Show all ${total}`;
}

type NamedBackup = Pick<WaitingBackup, "target" | "node_name">;

const theBackupOf = (row: NamedBackup) => `the backup of ${row.target} on ${row.node_name}`;

/** cancelLabel names the button that asks to cancel a waiting backup, for a reader who cannot see which row it is in. */
export function cancelLabel(row: NamedBackup): string {
  return `Cancel ${theBackupOf(row)}`;
}

/** cancelWarning is what a row says once its backup is about to be canceled, before it is. */
export function cancelWarning(row: Pick<WaitingBackup, "target">): string {
  return `This backup will not run. ${row.target} is next backed up when a schedule that covers it runs, or when you start a backup yourself.`;
}

/** canceledNotice says that a waiting backup was canceled. */
export function canceledNotice(row: NamedBackup): string {
  return `Canceled ${theBackupOf(row)}.`;
}

/** notCanceledNotice says that a waiting backup was not canceled, and the server's reason. */
export function notCanceledNotice(row: NamedBackup, reason: string): string {
  return `Couldn't cancel ${theBackupOf(row)}: ${reason}`;
}
