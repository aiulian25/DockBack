import { describe, expect, it } from "vitest";
import { keptRecoveryPointsNote } from "./retentionReasons";

// DBC-001: the preview used to know one reason a backup outlives the rules. A
// backup kept because newer ones hold less, or were never read back, has to say so.
describe("keptRecoveryPointsNote", () => {
  it("says nothing when the rules alone decided", () => {
    expect(keptRecoveryPointsNote([])).toBe("");
    expect(keptRecoveryPointsNote([undefined, "chain", "immutable"])).toBe("");
  });

  it("names the last verified backup as before", () => {
    expect(keptRecoveryPointsNote([undefined, "last_healthy"])).toBe(" (including the last verified backup)");
  });

  it("says when a backup stays for the data it holds", () => {
    expect(keptRecoveryPointsNote(["last_complete"])).toMatch(/holding data that newer ones leave out/);
  });

  it("says when a backup stays because newer ones were never read back", () => {
    expect(keptRecoveryPointsNote(["last_read_back"])).toMatch(/contents were read back/);
  });

  it("names each kind once when several apply", () => {
    const note = keptRecoveryPointsNote(["last_complete", "last_read_back", "last_complete"]);
    expect(note).toBe(
      " (including the last verified backup holding data that newer ones leave out and the last backup whose contents were read back)",
    );
  });
});
