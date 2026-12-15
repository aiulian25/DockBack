import { describe, expect, it } from "vitest";
import { attemptsLabel, cleanupStanding, cleanupTitle, NOT_TRIED_YET, TRYING_AGAIN_SHORTLY, WAITING_FOR_YOU } from "./unfinishedCleanup";

const NOW = 1_800_000_000;
const TEN_MINUTES = 600;

describe("cleanupTitle", () => {
  it("names each kind of cleanup the journal can hold", () => {
    expect(cleanupTitle("pause")).toBe("Paused for a backup and not unpaused");
    expect(cleanupTitle("stop")).toBe("Stopped for a backup and not started again");
    expect(cleanupTitle("hooks")).toBe("Backup window not closed");
    expect(cleanupTitle("restore")).toBe("Restore interrupted");
  });

  it("still says something for a kind this build does not know", () => {
    expect(cleanupTitle("something-newer")).toBe("Cleanup not finished");
  });
});

describe("cleanupStanding", () => {
  it("says a row DockBack has stopped retrying is waiting for the operator", () => {
    expect(cleanupStanding({ needs_operator: true, attempts: 30, next_attempt_at: 0 }, NOW)).toBe(WAITING_FOR_YOU);
  });

  it("puts waiting for the operator ahead of a stale retry time", () => {
    expect(cleanupStanding({ needs_operator: true, attempts: 2, next_attempt_at: NOW + TEN_MINUTES }, NOW)).toBe(WAITING_FOR_YOU);
  });

  it("says a row left by a previous start has not been tried yet", () => {
    expect(cleanupStanding({ needs_operator: false, attempts: 0, next_attempt_at: 0 }, NOW)).toBe(NOT_TRIED_YET);
  });

  it("says how long until the next automatic attempt", () => {
    expect(cleanupStanding({ needs_operator: false, attempts: 4, next_attempt_at: NOW + TEN_MINUTES }, NOW)).toBe("Trying again in 10 min");
  });

  it("does not count down past zero when the attempt is already due", () => {
    expect(cleanupStanding({ needs_operator: false, attempts: 1, next_attempt_at: NOW - 5 }, NOW)).toBe(TRYING_AGAIN_SHORTLY);
  });
});

describe("attemptsLabel", () => {
  it("counts in the singular and the plural", () => {
    expect(attemptsLabel(1)).toBe("1 attempt");
    expect(attemptsLabel(0)).toBe("0 attempts");
    expect(attemptsLabel(30)).toBe("30 attempts");
  });
});
