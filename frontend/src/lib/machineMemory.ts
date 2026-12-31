import type { MachineMemory } from "../api";

const WHOLE = 100;

// memoryUsedPercent is how much of the machine's memory is in use, or null when
// the reading does not say. A used figure of zero is "not reported", never 0%:
// the probe leaves it at zero when the kernel gave no usable available figure,
// and a running machine never has all of its memory free. A reading cached by
// an older version, which wrote zero used for a machine with nothing available,
// reads the same way.
export function memoryUsedPercent(memory: MachineMemory | undefined): number | null {
  if (!memory || memory.total_bytes <= 0 || memory.used_bytes <= 0) return null;
  return Math.min(WHOLE, (memory.used_bytes / memory.total_bytes) * WHOLE);
}
