import { describe, expect, it } from "vitest";
import { protectAllReport, protectUnits, type ProtectAnswer } from "./protectAll";

const fine: ProtectAnswer = { scheduled: true, schedule_enabled: true, schedule_id: "nightly", backup_started: true };

describe("protectUnits", () => {
  it("counts a stack once however many members are unprotected", () => {
    const units = protectUnits([
      { container_id: "1", name: "blog-db", stack: "blog" },
      { container_id: "2", name: "blog-app", stack: "blog" },
      { container_id: "3", name: "paperless" },
    ]);
    expect(units.projects).toEqual(["blog"]);
    expect(units.standalone.map((c) => c.name)).toEqual(["paperless"]);
  });
});

describe("protectAllReport", () => {
  it("is a plain success only when every unit is scheduled, switched on and started", () => {
    const report = protectAllReport("nas", [{ name: "blog", answer: fine }, { name: "paperless", answer: fine }]);
    expect(report.clean).toBe(true);
    expect(report.message).toBe("Protected 2 units on nas — first backups started.");
  });

  it("names a unit on a switched-off schedule and a stack whose backup did not start", () => {
    const report = protectAllReport("nas", [
      { name: "paperless", answer: { ...fine, schedule_enabled: false, schedule_id: "weekly" } },
      { name: "blog", answer: { ...fine, backup_started: false } },
    ]);
    expect(report.clean).toBe(false);
    expect(report.message).toContain("1 of 2 units on nas will back up automatically.");
    expect(report.message).toContain("On a schedule that is switched off: paperless.");
    expect(report.message).toContain("First backup not started: blog.");
    expect(report.schedulesOff).toEqual(["weekly"]);
  });

  it("keeps a hard failure beside the units that worked, and lists a shared schedule once", () => {
    const off = { ...fine, schedule_enabled: false, schedule_id: "weekly" };
    const report = protectAllReport("nas", [
      { name: "a", answer: off },
      { name: "b", answer: off },
      { name: "c", error: "node unreachable" },
      { name: "d", answer: { ...fine, scheduled: false, schedule_id: "" } },
      { name: "e", answer: fine },
    ]);
    expect(report.message).toContain("1 of 5 units");
    expect(report.message).toContain("Failed: c (node unreachable).");
    expect(report.message).toContain("Not on any schedule: d.");
    expect(report.schedulesOff).toEqual(["weekly"]);
  });
});
