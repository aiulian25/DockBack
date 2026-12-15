import type { AdoptionResult } from "../api";

/** One line a Scan & adopt has to say, and how long it stays on screen. */
export interface AdoptionNotice {
  tone: "success" | "info";
  text: string;
  shownForMs: number;
}

const COUNT_SHOWN_FOR_MS = 4000;
/** A deleted bucket and a listing that was refused are read once and acted on, so they stay longer. */
const FINDING_SHOWN_FOR_MS = 15000;

function countNotice(result: AdoptionResult): AdoptionNotice {
  if (result.adopted > 0) {
    return { tone: "success", text: `${result.adopted} backup(s) adopted, ${result.skipped} skipped`, shownForMs: COUNT_SHOWN_FOR_MS };
  }
  return {
    tone: "info",
    text: `No new backups found — ${result.skipped} already in the catalog or not for this key`,
    shownForMs: COUNT_SHOWN_FOR_MS,
  };
}

function behindDeleteMarkersNotice(result: AdoptionResult): AdoptionNotice[] {
  const found = result.behind_delete_markers ?? 0;
  if (found === 0) return [];
  return [
    {
      tone: "info",
      text: `${found} of the adopted backup(s) were behind delete markers: they were deleted from this bucket by name, and the bucket still holds them. Each one says so on its copy.`,
      shownForMs: FINDING_SHOWN_FOR_MS,
    },
  ];
}

function versionsUnreadNotice(result: AdoptionResult): AdoptionNotice[] {
  if (!result.versions_unread) return [];
  return [
    {
      tone: "info",
      text: `This bucket's versions could not be listed, so backups behind delete markers were not looked for, and the backups adopted are recorded without their versions: ${result.versions_unread}`,
      shownForMs: FINDING_SHOWN_FOR_MS,
    },
  ];
}

/**
 * adoptionNotices says what a Scan & adopt did: the counts first, then what it
 * found behind delete markers, then why it could not look there when it could not.
 *
 * A bucket that keeps versions holds every byte after its objects are deleted by
 * name. A scan that took up such backups, or could not look for them, must say so:
 * the counts alone read the same as on a bucket nobody touched.
 */
export function adoptionNotices(result: AdoptionResult): AdoptionNotice[] {
  return [countNotice(result), ...behindDeleteMarkersNotice(result), ...versionsUnreadNotice(result)];
}
