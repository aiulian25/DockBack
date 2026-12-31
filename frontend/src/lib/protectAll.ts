// What "Protect all" may say once every unit has answered. A request that
// succeeds is not the same as a unit that is protected: the server answers 200
// for a unit whose schedule is switched off, and for one whose first backup did
// not start because something else was running. Each is counted on its own, so
// the message never says more than happened.

export interface ProtectAnswer {
  scheduled: boolean;
  schedule_enabled: boolean;
  schedule_id: string;
  backup_started: boolean;
}

export type ProtectAttempt = { name: string; answer: ProtectAnswer } | { name: string; error: string };

export interface ProtectUnits {
  projects: string[];
  standalone: { container_id: string; name: string }[];
}

/** A stack is one unit however many of its members are unprotected. */
export function protectUnits(unprotected: { container_id: string; name: string; stack?: string }[]): ProtectUnits {
  const projects = Array.from(new Set(unprotected.flatMap((c) => (c.stack ? [c.stack] : [])))).sort();
  return { projects, standalone: unprotected.filter((c) => !c.stack) };
}

export interface ProtectAllReport {
  clean: boolean;
  message: string;
  /** Schedules that hold a unit and are switched off; enabling them is the operator's choice. */
  schedulesOff: string[];
}

const list = (label: string, names: string[]) => (names.length === 0 ? "" : ` ${label}: ${names.join(", ")}.`);

export function protectAllReport(nodeName: string, attempts: ProtectAttempt[]): ProtectAllReport {
  const failed = attempts.flatMap((a) => ("error" in a ? [`${a.name} (${a.error})`] : []));
  const answered = attempts.flatMap((a) => ("answer" in a ? [a] : []));
  const unscheduled = answered.filter((a) => !a.answer.scheduled).map((a) => a.name);
  const off = answered.filter((a) => a.answer.scheduled && !a.answer.schedule_enabled);
  const notStarted = answered.filter((a) => !a.answer.backup_started).map((a) => a.name);
  const automatic = answered.length - unscheduled.length - off.length;
  const schedulesOff = Array.from(new Set(off.map((a) => a.answer.schedule_id).filter(Boolean)));
  const units = attempts.length;
  const noun = units === 1 ? "unit" : "units";

  const clean = failed.length + unscheduled.length + off.length + notStarted.length === 0;
  if (clean) {
    return { clean, schedulesOff, message: `Protected ${units} ${noun} on ${nodeName} — first backups started.` };
  }
  const message =
    `${automatic} of ${units} ${noun} on ${nodeName} will back up automatically.` +
    list("Failed", failed) +
    list("Not on any schedule", unscheduled) +
    list("On a schedule that is switched off", off.map((a) => a.name)) +
    list("First backup not started", notStarted);
  return { clean, schedulesOff, message };
}
