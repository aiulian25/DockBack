/**
 * Why retention keeps a backup its rules would have pruned, as the retention
 * preview reports it. The codes are the server's (internal/backup/retention.go);
 * these are the ones that mean "a recovery point nothing kept can stand in for".
 */
const RECOVERY_POINT_NOTES: Record<string, string> = {
  last_healthy: "the last verified backup",
  last_complete: "the last verified backup holding data that newer ones leave out",
  last_read_back: "the last backup whose contents were read back",
};

/**
 * The note that follows a container's "keep N" count in the preview, naming each
 * kind of recovery point kept on top of the rules. Empty when there is none.
 */
export function keptRecoveryPointsNote(reasons: (string | undefined)[]): string {
  const notes = Object.keys(RECOVERY_POINT_NOTES)
    .filter((reason) => reasons.includes(reason))
    .map((reason) => RECOVERY_POINT_NOTES[reason]);
  if (notes.length === 0) return "";
  return ` (including ${notes.join(" and ")})`;
}
