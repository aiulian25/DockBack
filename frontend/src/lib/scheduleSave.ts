// Saving the list of schedules on the Settings page.
//
// The page edits a copy of the list and saves its difference from the list the
// server last gave it: schedules gone from the copy are deleted, drafts are
// created, and changed ones are written back.
//
// Two things used to go wrong here. A draft had no identity until the server
// answered, so a save whose answer was lost was sent again as a new schedule and
// stored twice (SO-2). And a schedule was written back whole from whatever the
// page had listed, so a page that had not seen another page's change undid it,
// and neither was told (SO-4). A draft now carries the id it is to be saved under,
// a saved schedule carries the revision it was listed at, and the server refuses
// a write that either would make wrong. This is where the page learns of it.
import { ScheduleChangedError, type NamedSchedule } from "../api";

/** The part of the API a save writes through. */
export interface ScheduleWriter {
  addSchedule: (draft: NamedSchedule) => Promise<unknown>;
  updateSchedule: (id: string, schedule: NamedSchedule) => Promise<unknown>;
  deleteSchedule: (id: string) => Promise<unknown>;
}

/** What a save has to do. */
export interface ScheduleSavePlan {
  removed: NamedSchedule[];
  drafts: NamedSchedule[];
  changed: NamedSchedule[];
}

// A schedule's id is this many random bytes, written as hexadecimal: the shape
// the server keeps when a page proposes one.
const SCHEDULE_ID_BYTES = 6;

/** How long the notice about schedules that were not saved stays up. */
export const SCHEDULES_CHANGED_NOTICE_MS = 15000;

/**
 * The id a draft is to be saved under, chosen when the draft is added. A save of
 * the draft that is sent twice then names the same schedule both times.
 * getRandomValues rather than randomUUID, which browsers only offer over HTTPS.
 */
export function newScheduleDraftId(): string {
  const bytes = crypto.getRandomValues(new Uint8Array(SCHEDULE_ID_BYTES));
  return Array.from(bytes, (byte) => byte.toString(16).padStart(2, "0")).join("");
}

/**
 * planScheduleSave compares the page's copy with the list the server last gave
 * it. A schedule without an id is a draft. Pure: it reads nothing but its
 * arguments.
 */
export function planScheduleSave(current: NamedSchedule[], listed: NamedSchedule[]): ScheduleSavePlan {
  const kept = new Set(current.map((schedule) => schedule.id));
  const asListed = new Map(listed.map((schedule) => [schedule.id, JSON.stringify(schedule)]));
  const saved = current.filter((schedule) => schedule.id);
  return {
    removed: listed.filter((schedule) => schedule.id && !kept.has(schedule.id)),
    drafts: current.filter((schedule) => !schedule.id),
    changed: saved.filter((schedule) => asListed.get(schedule.id) !== JSON.stringify(schedule)),
  };
}

async function refusedAsChanged(write: () => Promise<unknown>): Promise<boolean> {
  try {
    await write();
    return false;
  } catch (failure) {
    if (failure instanceof ScheduleChangedError) return true;
    throw failure;
  }
}

/**
 * saveSchedules carries a plan out, and returns the names of the schedules the
 * server would not write because they are no longer what this page listed. Such
 * a refusal does not stop the save: the other schedules are still written, and
 * the caller reloads its list and tells the operator. Any other failure stops it.
 */
export async function saveSchedules(plan: ScheduleSavePlan, writer: ScheduleWriter): Promise<string[]> {
  for (const schedule of plan.removed) await writer.deleteSchedule(schedule.id);
  const writes = [
    ...plan.drafts.map((draft) => ({ name: draft.name, write: () => writer.addSchedule(draft) })),
    ...plan.changed.map((schedule) => ({ name: schedule.name, write: () => writer.updateSchedule(schedule.id, schedule) })),
  ];
  const notWritten: string[] = [];
  for (const { name, write } of writes) {
    if (await refusedAsChanged(write)) notWritten.push(name);
  }
  return notWritten;
}

/** What the page says once it has reloaded its list after such a save. */
export function schedulesChangedNotice(names: string[]): string {
  const quoted = names.map((name) => `“${name}”`).join(", ");
  const one = names.length === 1;
  const wereNotSaved = one ? "was not saved: it" : "were not saved: they";
  const yourChange = one ? "your change" : "your changes";
  return `${quoted} ${wereNotSaved} had already been changed or saved somewhere else. The list now shows what is saved — make ${yourChange} again.`;
}
