import { describe, expect, it } from "vitest";
import type { BackfillStatus } from "../api";
import { backfillHandled, backfillNeedsSomeone, backfillOutcomes, startedBackfill } from "./backfillStatus";

function status(fields: Partial<BackfillStatus>): BackfillStatus {
  return { ...startedBackfill(0), running: false, ...fields };
}

describe("backfillHandled", () => {
  // Progress used to be the mirrored count alone, so a run that deferred or failed
  // everything sat at 0 of N until it vanished.
  it("counts every candidate dealt with, whatever came of it", () => {
    expect(backfillHandled(status({ total: 9, done: 2, failed: 1, deferred: 3, already_healthy: 1, refused: 1 }))).toBe(8);
  });

  it("is zero for a run that has just started", () => {
    expect(backfillHandled(startedBackfill(12))).toBe(0);
  });
});

describe("backfillOutcomes", () => {
  it("says only what happened, mirrored first", () => {
    expect(backfillOutcomes(status({ total: 6, done: 3, deferred: 2, failed: 1 }))).toEqual(["3 mirrored", "2 deferred", "1 failed"]);
  });

  // The finding: outside the upload window nothing is sent, and the run read as
  // having mirrored everything.
  it("says nothing was mirrored when every copy was deferred", () => {
    expect(backfillOutcomes(status({ total: 4, deferred: 4 }))).toEqual(["0 mirrored", "4 deferred"]);
  });

  it("names a copy that was already there and one that was not sent", () => {
    expect(backfillOutcomes(status({ total: 3, done: 1, already_healthy: 1, refused: 1 }))).toEqual(["1 mirrored", "1 already there", "1 not sent"]);
  });
});

describe("backfillNeedsSomeone", () => {
  it("is quiet when every copy arrived, was there, or is waiting its turn", () => {
    expect(backfillNeedsSomeone(status({ total: 6, done: 3, deferred: 2, already_healthy: 1 }))).toBe(false);
  });

  it("speaks up for a copy that failed or was not sent", () => {
    expect(backfillNeedsSomeone(status({ total: 2, done: 1, failed: 1 }))).toBe(true);
    expect(backfillNeedsSomeone(status({ total: 2, done: 1, refused: 1 }))).toBe(true);
  });
});
