/**
 * What a backup's verification state actually proves. Always-on verification reads
 * the archive back end to end; it does not restore it. A test restore or a restore
 * drill is a separate, opt-in check, and every label that says "verified" must not
 * suggest otherwise.
 *
 * A write-only backup is the exception to the read-back (DBC-015). DockBack holds no
 * key for it, so "verified" there covers the stored bytes and nothing inside them.
 * The state the server sends is the same word either way; what it covered is said
 * here, beside it.
 */
export type VerificationState = "verified" | "failed" | "unverified";

const SCOPE: Record<VerificationState, string> = {
  verified:
    "Integrity verified: read back end to end (stored hash, full decrypt and decompress, every archive member, " +
    "and each database dump's header). This is not a test restore; a restore drill is what proves a restore works.",
  failed: "Integrity check failed: the archive could not be read back intact. Do not rely on this backup.",
  unverified: "Not checked yet: stored, but not yet read back.",
};

const VERIFIED_FROM_STORED_BYTES =
  "Stored copy verified: its hash and its signed manifest match what DockBack wrote. This write-only backup is " +
  "sealed to an offline key, so its contents are not read unless that key is supplied for a restore; its report " +
  "lists the checks that ran. Prove it with the offline key before you rely on it.";

/**
 * The sentence a "Verified / Failed / Unverified" badge stands for.
 *
 * `sealedToOfflineKey` is the row's write-only flag. It changes only what
 * "verified" covered: a failed or unchecked backup reads the same in either mode.
 */
export function verificationScope(state: string, sealedToOfflineKey = false): string {
  if (state === "verified" && sealedToOfflineKey) return VERIFIED_FROM_STORED_BYTES;
  return SCOPE[state as VerificationState] ?? SCOPE.unverified;
}

/** The short timeline label for an integrity-verified backup. */
export const INTEGRITY_VERIFIED_LABEL = "Integrity-verified — not test-restored";

/** What the Backups page says of verification as a whole, above the list. */
export const ALWAYS_ON_VERIFICATION_SUMMARY =
  "Every backup is integrity-checked before it is marked verified: read back end to end, or checked from its " +
  "stored bytes alone when it is write-only and DockBack cannot open it. Test restores and restore drills, where " +
  "you run them, prove a restore works.";
