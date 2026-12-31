import { describe, expect, it } from "vitest";
import { Coverage, CoverageNode } from "../api";
import { coverageCountsByNode, stoppedAtRiskTile, unprotectedTile } from "./coverageTiles";

const container = (name: string) => ({ container_id: name, name });
const node = (id: string, unprotected: number, stale: number, stopped: number) => ({
  node_id: id,
  unprotected: Array.from({ length: unprotected }, (_, index) => container(`u${index}`)),
  stale: Array.from({ length: stale }, (_, index) => container(`s${index}`)),
  stopped_at_risk: Array.from({ length: stopped }, (_, index) => container(`x${index}`)),
}) as unknown as CoverageNode;
const coverageOf = (...nodes: CoverageNode[]) => ({ nodes }) as Coverage;

describe("per-server coverage on the dashboard", () => {
  it("has no count for a server the coverage read did not answer for", () => {
    const counts = coverageCountsByNode(coverageOf(node("a", 0, 0, 0)));
    expect(counts.get("a")).toEqual({ unprotected: 0, stoppedAtRisk: 0 });
    expect(counts.get("b")).toBeUndefined();
    expect(coverageCountsByNode(null).size).toBe(0);
  });

  it("claims full coverage only from a count that was read", () => {
    expect(unprotectedTile({ unprotected: 0, stoppedAtRisk: 0 }, 4).title).toBe("Every container has a recent backup");
    const unknown = unprotectedTile(undefined, 4);
    expect(unknown.figure).toBe("?");
    expect(unknown.unknown).toBe(true);
    expect(unknown.title).toContain("could not be read");
    expect(stoppedAtRiskTile(undefined).figure).toBe("?");
  });

  it("counts never-backed-up and stale containers together", () => {
    const counts = coverageCountsByNode(coverageOf(node("a", 1, 2, 1)));
    expect(unprotectedTile(counts.get("a"), 5)).toMatchObject({ figure: "3/5", alarming: true });
    expect(stoppedAtRiskTile(counts.get("a"))).toMatchObject({ figure: "1", alarming: true });
  });
});
