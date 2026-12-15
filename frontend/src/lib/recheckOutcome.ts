import type { Backup } from "../api";
import { locations, type BackupLocation } from "./backupRows";

/**
 * How a check started with no copy named has ended, read from the backup's row.
 *
 * Such a check reads the local archive, or with none the first destination copy
 * that holds data: the server's rule, mirrored here. A check that read the copy
 * the backup's verdict follows moves the backup's last-verified time. One that
 * could not reach its copy is stamped on that copy alone and leaves the backup as
 * it was, so a wait on the backup's clock alone would never end.
 */
export type RecheckOutcome = "running" | "verdict" | "no-verdict";

/** The two times a check can move: the backup's own, and the stamp on the copy it reads. */
export interface RecheckClocks {
  backup: number;
  copy: number;
}

const STATUSES_WITH_NO_DATA = ["failed", "deferred"];

function holdsData(copy: BackupLocation): boolean {
  return copy.kind === "dest" && !STATUSES_WITH_NO_DATA.includes(copy.status || "");
}

/** The copy a check with no copy named reads. */
export function copyCheckedByDefault(b: Backup): BackupLocation | undefined {
  const copies = locations(b);
  return copies.find((copy) => copy.kind === "local") ?? copies.find(holdsData);
}

/**
 * recheckClocks reads both times off a row. The row must be the full one: a slim
 * list row carries no stamp for its copies, and would read as never checked.
 */
export function recheckClocks(b: Backup): RecheckClocks {
  return { backup: b.last_verified_at || 0, copy: copyCheckedByDefault(b)?.verified_at || 0 };
}

/** What the check has done since `before` was read, going by the row as it is now. */
export function recheckOutcome(before: RecheckClocks, fresh: Backup): RecheckOutcome {
  const now = recheckClocks(fresh);
  if (now.backup > before.backup) return "verdict";
  if (now.copy > before.copy) return "no-verdict";
  return "running";
}

/** Shown when a check ended and left the backup's verified state as it was. */
export const RECHECK_GAVE_NO_VERDICT =
  "The check ended and left this backup's verified state as it was, so nothing was restored. " +
  "Most often its copy could not be reached: the log lines above say what the check found. " +
  "Verify it again once the copy can be reached.";
