// What a recovery point's records prove, said the same way wherever it is
// shown. Three things are kept apart: whether the archive read back intact
// (integrity), whether a restore of it was actually tried (a drill), and
// whether that attempt worked. A date is proof only when it is the date of a
// drill that passed; a failed integrity check is not "not checked yet", and a
// drill that passed does not cancel it.
import type { Backup, DrillStatus } from "../api";
import { failedCopies } from "./backupRows";
import { INTEGRITY_VERIFIED_LABEL } from "./verificationScope";

export type PointState = "key" | "integrity-failed" | "degraded" | "drill-failed" | "drilled" | "verified" | "unverified";

// Worst and most actionable first, so a point that cannot be relied on never
// hides behind a green one.
export function pointState(b: Backup, drill?: DrillStatus): PointState {
  if (b.key_mismatch) return "key";
  if (b.verified === "failed") return "integrity-failed";
  if (failedCopies(b).length > 0) return "degraded";
  if (drill && !drill.ok) return "drill-failed";
  if (drill && drill.ok && b.verified === "verified") return "drilled";
  if (b.verified === "verified") return "verified";
  return "unverified";
}

export const POINT_STATE_LABEL: Record<PointState, string> = {
  key: "Key mismatch — needs the original encryption key",
  "integrity-failed": "Integrity check failed — do not rely on this backup",
  degraded: "Degraded — an offsite copy is missing",
  "drill-failed": "Restore drill failed",
  drilled: "Drill-proven restorable",
  verified: INTEGRITY_VERIFIED_LABEL,
  unverified: "Stored, not yet verified",
};

/** A drill of a point whose integrity check failed: both are shown, neither wins silently. */
export function conflictingEvidence(b: Backup, drill?: DrillStatus): string {
  if (b.verified !== "failed" || !drill?.ok) return "";
  return "A restore drill of this backup passed earlier, and its integrity check has failed since. Treat it as failed.";
}

export interface DrillRecord {
  last_drill_at?: number;
  last_drill_ok?: boolean;
}

/**
 * The value beside "Last proven restore". Only a drill that passed is proof; a
 * failed one is an attempt, and is said to be one, with its date.
 */
export function provenRestore(record: DrillRecord, formatDate: (unixSeconds: number) => string): string {
  if (!record.last_drill_at || record.last_drill_ok === undefined) return "never";
  if (record.last_drill_ok) return formatDate(record.last_drill_at);
  return `never — the last drill, on ${formatDate(record.last_drill_at)}, failed`;
}
