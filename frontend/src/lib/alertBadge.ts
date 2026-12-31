// What is known about the number of unacknowledged alerts. Only a count read just
// now may be shown as all clear.
export type AlertReading =
  | { state: "loading" }
  | { state: "unknown" }
  | { state: "current"; unacked: number }
  | { state: "stale"; unacked: number };

export const ALERTS_LOADING: AlertReading = { state: "loading" };
const BADGE_CEILING = 99;

export function afterAlertCount(unacked: number): AlertReading {
  return { state: "current", unacked };
}

export function afterFailedAlertCount(before: AlertReading): AlertReading {
  if (before.state === "current" || before.state === "stale") return { state: "stale", unacked: before.unacked };
  return { state: "unknown" };
}

export interface AlertBadge { title: string; label: string; mark: string; warn: boolean }

const alertsNoun = (count: number) => `unacknowledged alert${count === 1 ? "" : "s"}`;
const markFor = (count: number) => (count > BADGE_CEILING ? `${BADGE_CEILING}+` : String(count));

export function alertBadge(reading: AlertReading): AlertBadge {
  if (reading.state === "loading") return { title: "Alerts: checking…", label: "Alerts, checking", mark: "", warn: false };
  if (reading.state === "unknown") {
    return { title: "Alerts: the count could not be read. Open to check.", label: "Alerts, count unknown", mark: "?", warn: true };
  }
  if (reading.state === "stale") {
    const lastRead = reading.unacked > 0 ? `${reading.unacked} ${alertsNoun(reading.unacked)}` : "No alerts";
    return {
      title: `${lastRead} when last read. The latest check failed, so this may be out of date.`,
      label: "Alerts, count may be out of date",
      mark: reading.unacked > 0 ? `${markFor(reading.unacked)}?` : "?",
      warn: true,
    };
  }
  if (reading.unacked > 0) {
    return { title: `${reading.unacked} ${alertsNoun(reading.unacked)}`, label: `${reading.unacked} unacknowledged alerts`, mark: markFor(reading.unacked), warn: true };
  }
  return { title: "Alerts — all clear", label: "Alerts", mark: "", warn: false };
}
