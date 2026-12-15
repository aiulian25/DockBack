// What an unfinished cleanup is and where it stands, in the words the Logs page
// shows. The backend decides when to try again; this only reads its answer.
import type { UnfinishedCleanup } from "../api";
import { fmtDuration } from "./format";

const TITLE_BY_KIND: Record<string, string> = {
  pause: "Paused for a backup and not unpaused",
  stop: "Stopped for a backup and not started again",
  hooks: "Backup window not closed",
  restore: "Restore interrupted",
};
const UNKNOWN_KIND_TITLE = "Cleanup not finished";

export const WAITING_FOR_YOU = "Waiting for you";
export const NOT_TRIED_YET = "Not tried yet";
export const TRYING_AGAIN_SHORTLY = "Trying again shortly";

/** cleanupTitle says what was left undone, from the journal row's kind. */
export function cleanupTitle(kind: string): string {
  return TITLE_BY_KIND[kind] ?? UNKNOWN_KIND_TITLE;
}

/** cleanupStanding says whether DockBack is still trying, and when it tries next. */
export function cleanupStanding(row: Pick<UnfinishedCleanup, "needs_operator" | "attempts" | "next_attempt_at">, nowSeconds: number): string {
  if (row.needs_operator) return WAITING_FOR_YOU;
  if (row.attempts === 0) return NOT_TRIED_YET;
  const secondsLeft = row.next_attempt_at - nowSeconds;
  if (secondsLeft <= 0) return TRYING_AGAIN_SHORTLY;
  return `Trying again in ${fmtDuration(secondsLeft)}`;
}

/** attemptsLabel counts the tries that did not finish the cleanup. */
export function attemptsLabel(attempts: number): string {
  return attempts === 1 ? "1 attempt" : `${attempts} attempts`;
}
