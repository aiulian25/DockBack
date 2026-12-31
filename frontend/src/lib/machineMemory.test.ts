import { describe, expect, it } from "vitest";
import type { MachineMemory } from "../api";
import { memoryUsedPercent } from "./machineMemory";

// MACH-C: the memory tile showed 0% used whenever the used figure was zero,
// which is what a machine with no memory available was given.

const TOTAL = 8 * 1024 * 1024;
const reading = (used: number, available: number): MachineMemory => ({
  total_bytes: TOTAL, used_bytes: used, available_bytes: available, cached_bytes: 0, swap_total_bytes: 0, swap_used_bytes: 0,
});

describe("the memory in use on the Machine page", () => {
  it("is 100% when nothing is available", () => {
    expect(memoryUsedPercent(reading(TOTAL, 0))).toBe(100);
  });
  it("is the share in use for an ordinary reading", () => {
    expect(memoryUsedPercent(reading(TOTAL * 0.75, TOTAL * 0.25))).toBe(75);
  });
  it("is not reported when the probe could not tell", () => {
    expect(memoryUsedPercent(reading(0, 0))).toBeNull();
  });
  it("is not reported for a reading an older version cached as zero used", () => {
    expect(memoryUsedPercent(reading(0, 0))).toBeNull();
  });
  it("is not reported without a total or without a reading", () => {
    expect(memoryUsedPercent({ ...reading(1, 1), total_bytes: 0 })).toBeNull();
    expect(memoryUsedPercent(undefined)).toBeNull();
  });
  it("never passes 100%", () => {
    expect(memoryUsedPercent(reading(TOTAL * 2, 0))).toBe(100);
  });
});
