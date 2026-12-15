import { describe, expect, it } from "vitest";
import type { AdoptionResult } from "../api";
import { adoptionNotices } from "./adoptionNotice";

function texts(result: AdoptionResult): string[] {
  return adoptionNotices(result).map((notice) => notice.text);
}

describe("adoptionNotices", () => {
  it("says only the counts for a scan that found nothing behind delete markers", () => {
    expect(texts({ adopted: 3, skipped: 1, behind_delete_markers: 0, versions_unread: "" })).toEqual(["3 backup(s) adopted, 1 skipped"]);
  });

  it("says nothing new was found when nothing was adopted", () => {
    const notices = adoptionNotices({ adopted: 0, skipped: 2 });
    expect(notices.map((notice) => notice.tone)).toEqual(["info"]);
    expect(notices[0].text).toContain("No new backups found");
  });

  // The counts alone read the same as on a bucket nobody touched.
  it("says how many adopted backups were behind delete markers", () => {
    const said = texts({ adopted: 3, skipped: 0, behind_delete_markers: 2 });
    expect(said).toHaveLength(2);
    expect(said[1]).toContain("2 of the adopted backup(s) were behind delete markers");
  });

  // A scan that could not look must not read as a scan that found nothing.
  it("says why it could not look behind delete markers", () => {
    const said = texts({ adopted: 0, skipped: 0, versions_unread: "Access Denied." });
    expect(said).toHaveLength(2);
    expect(said[1]).toContain("could not be listed");
    expect(said[1]).toContain("Access Denied.");
  });

  // Without the listing a copy is read and deleted by name, which the counts do not say.
  it("says the adopted backups carry no version when the versions could not be listed", () => {
    const said = texts({ adopted: 2, skipped: 0, versions_unread: "Access Denied." });
    expect(said[1]).toContain("recorded without their versions");
  });

  it("keeps a finding on screen longer than the counts", () => {
    const [counts, finding] = adoptionNotices({ adopted: 1, skipped: 0, behind_delete_markers: 1 });
    expect(finding.shownForMs).toBeGreaterThan(counts.shownForMs);
  });

  it("reads a result from a server that sends neither field", () => {
    expect(texts({ adopted: 1, skipped: 0 })).toEqual(["1 backup(s) adopted, 0 skipped"]);
  });
});
