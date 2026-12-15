import type { BackfillStatus } from "../api";

/** A backfill nothing has happened in yet, for the moment between starting one and its first status. */
export function startedBackfill(candidates: number): BackfillStatus {
  return { total: candidates, done: 0, failed: 0, deferred: 0, already_healthy: 0, refused: 0, running: true };
}

/** How many candidates the run has dealt with, whatever came of each. */
export function backfillHandled(status: BackfillStatus): number {
  return status.done + status.failed + status.deferred + status.already_healthy + status.refused;
}

/**
 * backfillOutcomes says what the run did, one phrase per outcome that happened.
 *
 * "Mirrored" is always there, even at zero: a run that sent nothing must say so,
 * which is the number the card used to get wrong.
 */
export function backfillOutcomes(status: BackfillStatus): string[] {
  const others: [number, string][] = [
    [status.already_healthy, "already there"],
    [status.deferred, "deferred"],
    [status.refused, "not sent"],
    [status.failed, "failed"],
  ];
  const happened = others.filter(([count]) => count > 0).map(([count, label]) => `${count} ${label}`);
  return [`${status.done} mirrored`, ...happened];
}

/** Whether the run left a copy that did not arrive and is not simply waiting its turn. */
export function backfillNeedsSomeone(status: BackfillStatus): boolean {
  return status.failed + status.refused > 0;
}
