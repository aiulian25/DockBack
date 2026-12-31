import { describe, expect, it } from "vitest";
import type { Backup, DrillStatus } from "../api";
import { conflictingEvidence, pointState, POINT_STATE_LABEL, provenRestore } from "./recoveryEvidence";

const backup = (verified: string, extra: Partial<Backup> = {}) => ({ id: "b1", verified, ...extra }) as Backup;
const drill = (ok: boolean) => ({ backup_id: "b1", ok, detail: "", ran_at: 1600000000 }) as DrillStatus;
const date = (at: number) => `day ${at}`;

describe("provenRestore", () => {
  it("gives a date only for a drill that passed", () => {
    expect(provenRestore({ last_drill_at: 1600000000, last_drill_ok: true }, date)).toBe("day 1600000000");
  });

  it("does not call a failed drill's date a proven restore", () => {
    const text = provenRestore({ last_drill_at: 1600000000, last_drill_ok: false }, date);
    expect(text.startsWith("never")).toBe(true);
    expect(text).toContain("day 1600000000");
    expect(text).toContain("failed");
  });

  it("says never when no drill was run", () => {
    expect(provenRestore({}, date)).toBe("never");
    expect(provenRestore({ last_drill_at: 1600000000 }, date)).toBe("never");
  });
});

describe("pointState", () => {
  it("tells a failed integrity check from one not run yet", () => {
    expect(pointState(backup("failed"))).toBe("integrity-failed");
    expect(pointState(backup("unverified"))).toBe("unverified");
    expect(POINT_STATE_LABEL["integrity-failed"]).not.toBe(POINT_STATE_LABEL.unverified);
  });

  it("keeps a failed integrity check failed when a drill of it passed", () => {
    expect(pointState(backup("failed"), drill(true))).toBe("integrity-failed");
    expect(conflictingEvidence(backup("failed"), drill(true))).toContain("Treat it as failed");
    expect(conflictingEvidence(backup("verified"), drill(true))).toBe("");
  });

  it("calls a read-back with no drill verified, not drill-proven", () => {
    expect(pointState(backup("verified"))).toBe("verified");
  });

  it("reports the latest drill's failure, and a pass only on a verified backup", () => {
    expect(pointState(backup("verified"), drill(false))).toBe("drill-failed");
    expect(pointState(backup("verified"), drill(true))).toBe("drilled");
    expect(pointState(backup("unverified"), drill(true))).toBe("unverified");
  });

  it("puts a key mismatch first", () => {
    expect(pointState(backup("failed", { key_mismatch: true }), drill(true))).toBe("key");
  });
});
