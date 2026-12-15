import { describe, it, expect } from "vitest";
import type { Backup } from "../api";
import {
  locations, failedCopies, goodCopies, rowSummary, parseBlob,
  heldBackCopies, windowDeferredCopies, needsSomeone, failedItsCheck, soundOffsiteCopy,
} from "./backupRows";

// The list rows and the restore timeline each had their own copy of these and
// had diverged: the timeline's returned copies with no name or type, so a row
// rendered from it showed a blank label where the list showed "local".
function backup(fields: Partial<Backup>): Backup {
  return fields as Backup;
}

describe("parseBlob", () => {
  it("reads an object", () => {
    expect(parseBlob('{"a":1}')).toEqual({ a: 1 });
  });

  // A row this build cannot parse must render as "nothing known" rather than
  // taking the page down.
  it("returns null for missing or unparseable input", () => {
    expect(parseBlob(undefined)).toBeNull();
    expect(parseBlob("")).toBeNull();
    expect(parseBlob("not json")).toBeNull();
  });
});

describe("locations", () => {
  it("reads the blob when the row carries one", () => {
    const got = locations(backup({ locations: '[{"kind":"dest","name":"offsite","type":"s3","status":"ok"}]' }));
    expect(got).toHaveLength(1);
    expect(got[0].name).toBe("offsite");
  });

  // Slim rows carry pre-derived copies instead of the blob. Both shapes must
  // produce the same records or the two views disagree about the same backup.
  it("normalises the slim row's copies to the same shape", () => {
    const got = locations(backup({
      summary: { copies: [{ name: "offsite", type: "s3", status: "failed" }] } as Backup["summary"],
    }));
    expect(got).toEqual([{ kind: "dest", name: "offsite", type: "s3", status: "failed", detail: undefined, immutable: undefined }]);
  });

  it("labels a local copy as local in the slim shape", () => {
    const got = locations(backup({ summary: { copies: [{ name: "local", type: "local" }] } as Backup["summary"] }));
    expect(got[0].kind).toBe("local");
  });

  // Every archive is written locally first, so "no recorded copies" means
  // local-only, not "nowhere". The name and type must be filled in — this is
  // exactly what the timeline's copy left blank.
  it("falls back to a fully-named local copy", () => {
    for (const b of [
      backup({}),
      backup({ locations: "[]" }),
      backup({ locations: "not json" }),
      backup({ summary: { copies: [] } as unknown as Backup["summary"] }),
    ]) {
      expect(locations(b)).toEqual([{ kind: "local", name: "local", type: "local" }]);
    }
  });
});

describe("failedCopies / goodCopies", () => {
  const b = backup({
    locations: '[{"kind":"dest","name":"a","type":"s3","status":"failed"},{"kind":"dest","name":"b","type":"s3","status":"ok"},{"kind":"local","name":"local","type":"local"}]',
  });

  it("splits on the failed status", () => {
    expect(failedCopies(b).map((l) => l.name)).toEqual(["a"]);
    expect(goodCopies(b).map((l) => l.name)).toEqual(["b", "local"]);
  });

  it("treats an incomplete copy as degraded and still readable", () => {
    const incomplete = backup({ locations: '[{"kind":"dest","name":"a","type":"s3","status":"incomplete"}]' });
    expect(failedCopies(incomplete).map((l) => l.name)).toEqual(["a"]);
    expect(goodCopies(incomplete).map((l) => l.name)).toEqual(["a"]);
  });

  it("counts a local-only backup as one good copy", () => {
    expect(failedCopies(backup({}))).toHaveLength(0);
    expect(goodCopies(backup({}))).toHaveLength(1);
  });
});

describe("rowSummary", () => {
  it("prefers the slim row's own digest", () => {
    const got = rowSummary(backup({
      summary: { partial: true, incremental: true, chain_depth: 3, write_only: true, db_fallback: true } as Backup["summary"],
    }));
    expect(got).toEqual({ partial: true, incremental: true, chain_depth: 3, write_only: true, db_fallback: true });
  });

  it("derives the same flags from a fat row's manifest", () => {
    const got = rowSummary(backup({
      manifest_json: JSON.stringify({
        skipped_mounts: [{ covered_by: "" }], incremental: true, chain_depth: 2, wrapped_key_pub: "k", db_fallback: "yes",
      }),
    }));
    expect(got).toEqual({ partial: true, incremental: true, chain_depth: 2, write_only: true, db_fallback: true });
  });

  // A skipped mount that another target already covers is not a partial backup.
  it("does not call a covered mount partial", () => {
    const got = rowSummary(backup({ manifest_json: JSON.stringify({ skipped_mounts: [{ covered_by: "other" }] }) }));
    expect(got.partial).toBe(false);
  });

  // Two different causes, one operator-facing fact: a database was copied live.
  it("treats the embedded-database fallback the same as the dump fallback", () => {
    expect(rowSummary(backup({ manifest_json: JSON.stringify({ sqlite_fallback: "yes" }) })).db_fallback).toBe(true);
  });

  it("reports nothing for a row with neither shape", () => {
    expect(rowSummary(backup({}))).toEqual({
      partial: false, incremental: false, chain_depth: 0, write_only: false, db_fallback: false,
    });
  });
});

// A delta's copy that waits for a generation under it is not waiting for an upload
// window, and a copy that failed its check is not a copy to count on. Both used to
// read as the nearest thing they resembled.
describe("copies held back by an earlier generation", () => {
  const heldBack = backup({
    locations: JSON.stringify([
      { kind: "dest", dest_id: "a", name: "a", type: "s3", status: "deferred", blocked: "parent-damaged", blocked_by: "gen-1", detail: "why" },
      { kind: "dest", dest_id: "b", name: "b", type: "s3", status: "deferred", blocked: "parent-waiting", blocked_by: "gen-1" },
      { kind: "dest", dest_id: "c", name: "c", type: "s3", status: "deferred", detail: "outside upload window" },
      { kind: "dest", dest_id: "d", name: "d", type: "s3", status: "failed", blocked: "parent-missing", blocked_by: "gen-0" },
      { kind: "local", name: "local", type: "local" },
    ]),
  });

  it("lists every copy a generation holds back, whatever its status", () => {
    expect(heldBackCopies(heldBack).map((l) => l.name)).toEqual(["a", "b", "d"]);
  });

  it("keeps a held-back copy out of the upload-window list", () => {
    expect(windowDeferredCopies(heldBack).map((l) => l.name)).toEqual(["c"]);
  });

  it("tells a wait that passes by itself from one that needs someone", () => {
    expect(heldBackCopies(heldBack).filter(needsSomeone).map((l) => l.name)).toEqual(["a", "d"]);
  });

  it("carries the reason through the slim row", () => {
    const slim = backup({
      summary: { copies: [{ name: "a", type: "s3", status: "deferred", blocked: "parent-missing" }] } as Backup["summary"],
    });
    expect(heldBackCopies(slim).map((l) => l.blocked)).toEqual(["parent-missing"]);
    expect(windowDeferredCopies(slim)).toHaveLength(0);
  });

  it("holds nothing back on a backup with no such record", () => {
    expect(heldBackCopies(backup({}))).toHaveLength(0);
  });
});

describe("failedItsCheck / soundOffsiteCopy", () => {
  const finished = { kind: "dest", name: "a", type: "s3" };

  it("does not count a finished copy that failed its check as sound", () => {
    const rotten = { ...finished, verify_ok: false };
    expect(failedItsCheck(rotten)).toBe(true);
    expect(soundOffsiteCopy(rotten)).toBe(false);
  });

  it("counts a verified copy, and one not checked yet, as sound", () => {
    for (const copy of [{ ...finished, verify_ok: true }, finished, { ...finished, status: "ok" }]) {
      expect(soundOffsiteCopy(copy)).toBe(true);
      expect(failedItsCheck(copy)).toBe(false);
    }
  });

  it("calls an unfinished copy neither, whatever an old check said", () => {
    for (const status of ["failed", "deferred", "incomplete"]) {
      const unfinished = { ...finished, status, verify_ok: false };
      expect(soundOffsiteCopy(unfinished)).toBe(false);
      expect(failedItsCheck(unfinished)).toBe(false);
    }
  });

  it("leaves the local copy out of both", () => {
    const local = { kind: "local", name: "local", type: "local", verify_ok: false };
    expect(soundOffsiteCopy(local)).toBe(false);
    expect(failedItsCheck(local)).toBe(false);
  });
});
