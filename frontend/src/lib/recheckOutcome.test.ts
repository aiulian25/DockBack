import { describe, it, expect } from "vitest";
import type { Backup } from "../api";
import type { BackupLocation } from "./backupRows";
import { copyCheckedByDefault, recheckClocks, recheckOutcome } from "./recheckOutcome";

const EARLIER = 1_700_000_000;
const LATER = EARLIER + 60;

const LOCAL: BackupLocation = { kind: "local", name: "local", type: "local" };
const OFFSITE: BackupLocation = { kind: "dest", name: "nas", type: "sftp", dest_id: "d-nas" };
const NEVER_SENT: BackupLocation = { kind: "dest", name: "cloud", type: "s3", dest_id: "d-cloud", status: "failed" };

function row(copies: BackupLocation[], lastVerifiedAt = 0): Backup {
  return { locations: JSON.stringify(copies), last_verified_at: lastVerifiedAt } as Backup;
}

describe("copyCheckedByDefault", () => {
  it("is the local archive when the backup has one", () => {
    expect(copyCheckedByDefault(row([OFFSITE, LOCAL]))?.kind).toBe("local");
  });

  // An adopted backup has no local archive: the server reads its first copy that
  // holds data, and skips one that was never sent.
  it("is the first destination copy that holds data when there is no local archive", () => {
    expect(copyCheckedByDefault(row([NEVER_SENT, OFFSITE]))?.dest_id).toBe("d-nas");
  });

  it("is nothing when no copy holds data", () => {
    expect(copyCheckedByDefault(row([NEVER_SENT]))).toBeUndefined();
  });
});

describe("recheckOutcome", () => {
  const adopted = (stamp: Partial<BackupLocation>, lastVerifiedAt = 0) => row([{ ...OFFSITE, ...stamp }], lastVerifiedAt);

  it("is still running while neither time has moved", () => {
    const before = recheckClocks(adopted({ verified_at: EARLIER, verify_ok: true }, EARLIER));
    expect(recheckOutcome(before, adopted({ verified_at: EARLIER, verify_ok: true }, EARLIER))).toBe("running");
  });

  it("is a verdict once the backup's last-verified time moves", () => {
    const before = recheckClocks(adopted({}));
    expect(recheckOutcome(before, adopted({ verified_at: LATER, verify_ok: true }, LATER))).toBe("verdict");
  });

  // The check could not reach the copy: the copy is stamped, the backup is not.
  // Waiting on the backup's time alone kept the operator for the full half hour.
  it("is no verdict once only the copy's stamp moves", () => {
    const before = recheckClocks(adopted({ verified_at: EARLIER, verify_ok: true }, EARLIER));
    expect(recheckOutcome(before, adopted({ verified_at: LATER, verify_ok: false }, EARLIER))).toBe("no-verdict");
  });

  it("is no verdict for a local archive that could not be reached", () => {
    const before = recheckClocks(row([LOCAL], EARLIER));
    expect(recheckOutcome(before, row([{ ...LOCAL, verified_at: LATER, verify_ok: false }], EARLIER))).toBe("no-verdict");
  });

  // A stamp on a copy the check does not read says nothing of how the check went.
  it("ignores the stamp of a copy the check does not read", () => {
    const before = recheckClocks(row([LOCAL, OFFSITE], EARLIER));
    const offsiteChecked = row([LOCAL, { ...OFFSITE, verified_at: LATER, verify_ok: false }], EARLIER);
    expect(recheckOutcome(before, offsiteChecked)).toBe("running");
  });

  it("reads a copy stamped before the check began as not moved", () => {
    const stamped = adopted({ verified_at: EARLIER, verify_ok: false });
    expect(recheckOutcome(recheckClocks(stamped), stamped)).toBe("running");
  });
});
