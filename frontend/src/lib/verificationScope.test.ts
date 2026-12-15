import { describe, expect, it } from "vitest";
import { ALWAYS_ON_VERIFICATION_SUMMARY, INTEGRITY_VERIFIED_LABEL, verificationScope } from "./verificationScope";

// What only a verification that opened the archive may claim.
const READ_BACK_CLAIM = /read back end to end|full decrypt/;

// DBK-022: a verified badge read as "this backup was test-restored", which the
// default always-on check never does.
describe("verificationScope", () => {
  it("says what verified proves and what it does not", () => {
    const verified = verificationScope("verified");
    expect(verified).toMatch(/read back end to end/);
    expect(verified).toMatch(/not a test restore/);
  });

  it("keeps failed and unverified apart, and treats anything else as unchecked", () => {
    expect(verificationScope("failed")).toMatch(/failed/);
    expect(verificationScope("unverified")).toMatch(/Not checked yet/);
    expect(verificationScope("something-new")).toBe(verificationScope("unverified"));
  });

  it("never labels an integrity check as a restore", () => {
    expect(INTEGRITY_VERIFIED_LABEL).not.toMatch(/by test-restore/);
    expect(INTEGRITY_VERIFIED_LABEL).toMatch(/not test-restored/);
  });
});

// DBC-015: a write-only backup is marked verified from its stored bytes. DockBack
// holds no key for it, so nothing that says "verified" there may claim a read-back.
describe("verificationScope of a write-only backup", () => {
  const sealedToOfflineKey = true;

  it("does not claim the archive was decrypted or read back", () => {
    const verified = verificationScope("verified", sealedToOfflineKey);
    expect(verified).not.toMatch(READ_BACK_CLAIM);
    expect(verified).toMatch(/Stored copy verified/);
    expect(verified).toMatch(/contents are not read unless that key is supplied/);
  });

  it("tells the operator to prove it with the offline key", () => {
    expect(verificationScope("verified", sealedToOfflineKey)).toMatch(/Prove it with the offline key before you rely on it/);
  });

  it("leaves an ordinary backup's read-back claim as it was", () => {
    expect(verificationScope("verified", !sealedToOfflineKey)).toBe(verificationScope("verified"));
    expect(verificationScope("verified")).toMatch(READ_BACK_CLAIM);
  });

  it("reads failed and unverified the same in either mode", () => {
    expect(verificationScope("failed", sealedToOfflineKey)).toBe(verificationScope("failed"));
    expect(verificationScope("unverified", sealedToOfflineKey)).toBe(verificationScope("unverified"));
    expect(verificationScope("something-new", sealedToOfflineKey)).toBe(verificationScope("unverified"));
  });

  it("is named as the exception wherever the page says every backup is read back", () => {
    expect(ALWAYS_ON_VERIFICATION_SUMMARY).toMatch(READ_BACK_CLAIM);
    expect(ALWAYS_ON_VERIFICATION_SUMMARY).toMatch(/write-only/);
    expect(ALWAYS_ON_VERIFICATION_SUMMARY).toMatch(/stored bytes alone/);
  });
});
