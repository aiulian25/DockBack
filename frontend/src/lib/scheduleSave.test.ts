import { describe, expect, it, vi } from "vitest";
import { ScheduleChangedError, type NamedSchedule } from "../api";
import { newScheduleDraftId, planScheduleSave, saveSchedules, schedulesChangedNotice, type ScheduleWriter } from "./scheduleSave";

const listed = (id: string, name: string, time = "03:00"): NamedSchedule => ({
  id, name, enabled: true, kind: "daily", time, weekday: 0, monthday: 1, cron: "", targets: [],
  last_run: 1700000000, next_run: 1700086400, revision: `revision-of-${id}`,
});
const draft = (name: string): NamedSchedule => ({ ...listed("", name), draft_id: newScheduleDraftId(), revision: undefined });

const writerThatAccepts = (): ScheduleWriter => ({
  addSchedule: vi.fn().mockResolvedValue({}),
  updateSchedule: vi.fn().mockResolvedValue({}),
  deleteSchedule: vi.fn().mockResolvedValue({}),
});

describe("what a save of the schedule list has to do", () => {
  it("writes nothing for a list that is as it was listed", () => {
    const asListed = [listed("a", "Nightly"), listed("b", "Weekly")];

    expect(planScheduleSave(asListed.map((schedule) => ({ ...schedule })), asListed)).toEqual({ removed: [], drafts: [], changed: [] });
  });

  it("deletes what is gone, creates the drafts and writes back only what changed", () => {
    const nightly = listed("a", "Nightly"), weekly = listed("b", "Weekly"), monthly = listed("c", "Monthly");
    const added = draft("Schedule 4");
    const moved = { ...weekly, time: "04:00" };

    const plan = planScheduleSave([nightly, moved, added], [nightly, weekly, monthly]);

    expect(plan).toEqual({ removed: [monthly], drafts: [added], changed: [moved] });
  });

  it("does not take a draft for a schedule that was removed", () => {
    const first = draft("Schedule 1"), second = draft("Schedule 2");

    expect(planScheduleSave([first, second], [])).toEqual({ removed: [], drafts: [first, second], changed: [] });
  });
});

describe("the id a draft is given", () => {
  it("is the shape the server keeps, and its own", () => {
    const first = newScheduleDraftId(), second = newScheduleDraftId();

    expect(first).toMatch(/^[0-9a-f]{12}$/);
    expect(second).toMatch(/^[0-9a-f]{12}$/);
    expect(first).not.toBe(second);
  });
});

describe("carrying a save out", () => {
  it("deletes, creates and writes back what the plan says", async () => {
    const writer = writerThatAccepts();
    const gone = listed("c", "Monthly"), added = draft("Schedule 4"), moved = listed("b", "Weekly", "04:00");

    const notWritten = await saveSchedules({ removed: [gone], drafts: [added], changed: [moved] }, writer);

    expect(notWritten).toEqual([]);
    expect(writer.deleteSchedule).toHaveBeenCalledWith("c");
    expect(writer.addSchedule).toHaveBeenCalledWith(added);
    expect(writer.updateSchedule).toHaveBeenCalledWith("b", moved);
  });

  it("names a schedule the server would not write, and still writes the others", async () => {
    const writer = writerThatAccepts();
    const stale = listed("a", "Nightly", "04:00"), fresh = listed("b", "Weekly", "05:00"), added = draft("Schedule 3");
    writer.updateSchedule = vi.fn(async (id: string) => {
      if (id === stale.id) throw new ScheduleChangedError("this schedule was changed somewhere else");
      return {};
    });

    const notWritten = await saveSchedules({ removed: [], drafts: [added], changed: [stale, fresh] }, writer);

    expect(notWritten).toEqual(["Nightly"]);
    expect(writer.updateSchedule).toHaveBeenCalledWith("b", fresh);
    expect(writer.addSchedule).toHaveBeenCalledWith(added);
  });

  it("names a draft that had been saved before and has changed since", async () => {
    const writer = writerThatAccepts();
    const added = draft("Schedule 3");
    writer.addSchedule = vi.fn().mockRejectedValue(new ScheduleChangedError("this schedule was already saved from this page"));

    expect(await saveSchedules({ removed: [], drafts: [added], changed: [] }, writer)).toEqual(["Schedule 3"]);
  });

  it("stops at any other failure", async () => {
    const writer = writerThatAccepts();
    const first = listed("a", "Nightly", "04:00"), second = listed("b", "Weekly", "05:00");
    writer.updateSchedule = vi.fn().mockRejectedValue(new Error("Failed to fetch"));

    await expect(saveSchedules({ removed: [], drafts: [], changed: [first, second] }, writer)).rejects.toThrow("Failed to fetch");
    expect(writer.updateSchedule).toHaveBeenCalledTimes(1);
  });
});

describe("what the page says about schedules that were not saved", () => {
  it("names one", () => {
    expect(schedulesChangedNotice(["Nightly"])).toBe(
      "“Nightly” was not saved: it had already been changed or saved somewhere else. The list now shows what is saved — make your change again.",
    );
  });

  it("names several", () => {
    expect(schedulesChangedNotice(["Nightly", "Weekly"])).toBe(
      "“Nightly”, “Weekly” were not saved: they had already been changed or saved somewhere else. The list now shows what is saved — make your changes again.",
    );
  });
});
