import { describe, expect, it } from "vitest";
import type { WaitingBackup } from "../api";
import {
  attemptNote, cancelLabel, cancelWarning, canceledNotice, canStartIn, notCanceledNotice, queuedBy, restOfTheListLabel,
  shownWaiting, waitedFor, waitingDetails, waitingHeading, waitingReloadInterval, WAITING_ROWS_SHOWN_AT_FIRST,
} from "./waitingBackups";

const NOW = 1_700_000_000;
const SEVEN_HOURS = 7 * 3600;
const FOUR_MINUTES = 4 * 60;
const SERVERS_REASON = "no queued or running backup with that id";

function waiting(over: Partial<WaitingBackup> = {}): WaitingBackup {
  return {
    id: "b1", node_id: "n1", node_name: "nas", target: "nextcloud",
    queued_at: NOW - SEVEN_HOURS, not_before: NOW - SEVEN_HOURS, attempt: 1, ...over,
  };
}

const queueOf = (length: number) => Array.from({ length }, (_, index) => waiting({ id: `b${index}` }));

describe("waitingHeading", () => {
  it("counts one backup and several", () => {
    expect(waitingHeading(1)).toBe("1 backup waiting to start");
    expect(waitingHeading(12)).toBe("12 backups waiting to start");
  });
});

describe("waitedFor", () => {
  it("says how long the backup has been in the queue", () => {
    expect(waitedFor(waiting(), NOW)).toBe("Waiting 7 h");
  });

  it("does not count backwards when the browser's clock is behind the server's", () => {
    expect(waitedFor(waiting({ queued_at: NOW + 30 }), NOW)).toBe("Waiting 0 sec");
  });
});

describe("queuedBy", () => {
  it("names the schedule that queued the backup", () => {
    expect(queuedBy({ schedule_id: "nightly", schedule_name: "Nightly" })).toBe("queued by the schedule Nightly");
  });

  it("still says a schedule queued it when that schedule has no name any more", () => {
    expect(queuedBy({ schedule_id: "nightly" })).toBe("queued by a schedule");
    expect(queuedBy({ schedule_id: "single-schedule", schedule_name: "" })).toBe("queued by a schedule");
  });

  it("says nothing of a backup nobody scheduled", () => {
    expect(queuedBy({})).toBe("");
  });
});

describe("attemptNote", () => {
  it("says nothing of a first try", () => {
    expect(attemptNote({ attempt: 1 })).toBe("");
  });

  it("marks the try after a failure", () => {
    expect(attemptNote({ attempt: 2 })).toBe("retry, attempt 2");
  });
});

describe("canStartIn", () => {
  it("says how long a backup is still held back for", () => {
    expect(canStartIn({ not_before: NOW + FOUR_MINUTES }, NOW)).toBe("can start in 4 min");
  });

  it("says nothing once the backup may start", () => {
    expect(canStartIn({ not_before: NOW }, NOW)).toBe("");
    expect(canStartIn({ not_before: NOW - SEVEN_HOURS }, NOW)).toBe("");
  });
});

describe("waitingDetails", () => {
  it("is the wait alone for a backup nobody scheduled that may start", () => {
    expect(waitingDetails(waiting(), NOW)).toBe("Waiting 7 h");
  });

  it("puts the schedule, the attempt and the hold after the wait", () => {
    const retry = waiting({ schedule_id: "nightly", schedule_name: "Nightly", attempt: 2, queued_at: NOW - 60, not_before: NOW + FOUR_MINUTES });
    expect(waitingDetails(retry, NOW)).toBe("Waiting 60 sec · queued by the schedule Nightly · retry, attempt 2 · can start in 4 min");
  });
});

describe("shownWaiting and restOfTheListLabel", () => {
  it("show a short list whole and offer nothing", () => {
    const queue = queueOf(WAITING_ROWS_SHOWN_AT_FIRST);
    expect(shownWaiting(queue, false)).toEqual(queue);
    expect(restOfTheListLabel(queue.length, false)).toBe("");
    expect(restOfTheListLabel(queue.length, true)).toBe("");
  });

  it("show the first of a long list, which are the next to start, and offer the rest", () => {
    const queue = queueOf(12);
    expect(shownWaiting(queue, false)).toEqual(queue.slice(0, WAITING_ROWS_SHOWN_AT_FIRST));
    expect(restOfTheListLabel(queue.length, false)).toBe("Show all 12");
  });

  it("show a long list whole once asked, and offer the short one again", () => {
    const queue = queueOf(12);
    expect(shownWaiting(queue, true)).toEqual(queue);
    expect(restOfTheListLabel(queue.length, true)).toBe("Show the first 5");
  });
});

describe("waitingReloadInterval", () => {
  it("reads the list more often when the event stream is down", () => {
    expect(waitingReloadInterval(false)).toBeLessThan(waitingReloadInterval(true));
  });
});

describe("what is said of cancelling a waiting backup", () => {
  it("names the backup on the button that asks, for a reader who cannot see its row", () => {
    expect(cancelLabel(waiting())).toBe("Cancel the backup of nextcloud on nas");
  });

  it("says before the backup is canceled that it will not run, and when its container is next backed up", () => {
    expect(cancelWarning(waiting())).toBe(
      "This backup will not run. nextcloud is next backed up when a schedule that covers it runs, or when you start a backup yourself.",
    );
  });

  it("says which backup was canceled", () => {
    expect(canceledNotice(waiting())).toBe("Canceled the backup of nextcloud on nas.");
  });

  it("says which backup was not canceled, and the server's reason", () => {
    expect(notCanceledNotice(waiting(), SERVERS_REASON)).toBe(`Couldn't cancel the backup of nextcloud on nas: ${SERVERS_REASON}`);
  });
});
