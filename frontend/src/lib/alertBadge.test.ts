import { describe, expect, it } from "vitest";
import { afterAlertCount, afterFailedAlertCount, alertBadge, ALERTS_LOADING } from "./alertBadge";

const ALL_CLEAR = "Alerts — all clear";

describe("the alert badge", () => {
  it("says all clear only for a zero that was just read", () => {
    expect(alertBadge(afterAlertCount(0)).title).toBe(ALL_CLEAR);
    expect(alertBadge(ALERTS_LOADING).title).not.toBe(ALL_CLEAR);
    expect(alertBadge(afterFailedAlertCount(ALERTS_LOADING)).title).not.toBe(ALL_CLEAR);
    expect(alertBadge(afterFailedAlertCount(afterAlertCount(0))).title).not.toBe(ALL_CLEAR);
  });

  it("marks a count that could not be read", () => {
    const badge = alertBadge(afterFailedAlertCount(ALERTS_LOADING));
    expect(badge.mark).toBe("?");
    expect(badge.title).toContain("could not be read");
  });

  it("keeps the last count, marked out of date, after a failed refresh", () => {
    const badge = alertBadge(afterFailedAlertCount(afterAlertCount(3)));
    expect(badge.mark).toBe("3?");
    expect(badge.title).toContain("3 unacknowledged alerts when last read");
    expect(alertBadge(afterFailedAlertCount(afterFailedAlertCount(afterAlertCount(3)))).mark).toBe("3?");
  });

  it("shows a current count and caps the mark", () => {
    expect(alertBadge(afterAlertCount(1)).title).toBe("1 unacknowledged alert");
    expect(alertBadge(afterAlertCount(250)).mark).toBe("99+");
  });
});
