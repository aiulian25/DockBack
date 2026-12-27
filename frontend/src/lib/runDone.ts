// The structured "this run is over" signal.
//
// Consoles used to learn a run's outcome by matching the TEXT of its log lines,
// which produced three separate defects in one investigation: a pattern ending
// `restored$` closed the stream after `[1/5] Service "db" restored`, a pattern
// reading `stack .* restored` reported a partial failure as success, and 27
// lines logged at "ERROR" reached nothing at all. Each was a message the backend
// can reword at any time.
//
// The server now says it once, structurally, on the named-event channel that
// already carries node.summary and backup.status. The prose is unchanged — an
// operator still reads it — but nothing DECIDES on it.
//
// The text matching each console already has stays in place as a fallback, and
// deliberately: run.done is not replayed to a client that connects late. A
// console that hears the event acts on it; one that does not carries on exactly
// as it did.

/**
 * How a run ended. Canceled is its own answer — the operator chose it. Interrupted
 * means DockBack itself stopped during the run.
 */
export type RunOutcome = "ok" | "failed" | "incomplete" | "canceled" | "interrupted";

export type RunDone = { run_id: string; execution_id?: string; outcome: RunOutcome; message: string };

/**
 * onRunDone calls fn when the run identified by runId reports that it is over.
 *
 * runId is what the console is already following: a backup id,
 * `stack:<project>` or `node:<id>`. Events for any other run are ignored, so
 * two consoles open at once never end each other's run.
 *
 * Returns a function that detaches the listener. Closing the EventSource
 * detaches it too, so a caller that only ever closes the stream can ignore it.
 */
export function onRunDone(
  es: EventSource,
  runId: string,
  fn: (outcome: RunOutcome, message: string) => void,
): () => void {
  const handler = (e: MessageEvent) => {
    let data: unknown;
    try { data = JSON.parse(e.data); } catch { return; } // a malformed frame is not a verdict
    const d = parseRunDone(data, runId);
    if (d) fn(d.outcome, d.message);
  };
  es.addEventListener("run.done", handler as EventListener);
  return () => es.removeEventListener("run.done", handler as EventListener);
}

/**
 * parseRunDone reads a run.done payload and returns the verdict when it belongs
 * to this run, or null. Pure, so the shared log stream can dispatch it through
 * its own fan-out and the rule still lives in one place.
 */
export function parseRunDone(data: unknown, runId: string): { outcome: RunOutcome; message: string; executionId?: string } | null {
  const d = data as RunDone | null;
  if (!d || typeof d !== "object") return null;
  if (d.run_id !== runId) return null;
  if (!isRunOutcome(d.outcome)) return null;
  return { outcome: d.outcome, message: d.message ?? "", executionId: d.execution_id };
}

/** Whether a value is a finished run's outcome, as opposed to "running" or junk. */
export function isRunOutcome(value: unknown): value is RunOutcome {
  return value === "ok" || value === "failed" || value === "incomplete" || value === "canceled" || value === "interrupted";
}

// What a backup's record says once the backup is over, where that is not "failed".
const BACKUP_RECORD_SUCCEEDED = "success";
const BACKUP_RECORD_CANCELED = "canceled";

/**
 * backupRecordOutcome is how a finished backup ended, read from its record: a
 * page that follows a backup through the polled list has the record and not the
 * run.done event. The record says "success", "canceled" or "failed". The page
 * used to take everything but success for a failure, so a backup the operator
 * cancelled was announced, in the tab that had asked for it, as failed (SO-6).
 */
export function backupRecordOutcome(status: string): RunOutcome {
  if (status === BACKUP_RECORD_SUCCEEDED) return "ok";
  if (status === BACKUP_RECORD_CANCELED) return "canceled";
  return "failed";
}

// A run id's hex length, matching what the server accepts for a proposed execution id.
const EXECUTION_ID_BYTES = 16;

/**
 * A console's own name for a run it is about to start. It has to exist before the
 * request does, because the console starts listening first. getRandomValues rather
 * than randomUUID, which browsers only offer over HTTPS.
 */
export function newExecutionId(): string {
  const bytes = crypto.getRandomValues(new Uint8Array(EXECUTION_ID_BYTES));
  return Array.from(bytes, (b) => b.toString(16).padStart(2, "0")).join("");
}
