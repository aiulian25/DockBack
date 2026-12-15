import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";

// DBC-015: a write-only backup is marked verified from its stored bytes, because
// DockBack holds no key to open it. The README and the in-app guide said every
// backup is read back end to end, which an operator could take as proof of a
// backup nothing had ever decrypted, and act on by retiring the host it came from.

const README = "README.md";
// Vite serves nothing from above the frontend, so the front page is read from disk.
const README_FROM_HERE = "../../../README.md";
const WRITE_ONLY_ARTICLE = "./content/security/write-only.md";
const SCOPE_SECTION = "What Verified means on a write-only backup";
const PROOF_SECTION = "Prove a write-only backup before you rely on it";
const README_SCOPE_HEADING = "### What `Verified` proves";
const README_SCOPE_LINK = "(#what-verified-proves)";

// What only a verification that opened the archive may say of a backup.
const READ_BACK_CLAIM = /read back end to end|full\s+decrypt|GCM tag authenticates|intact\s+and\s+readable/i;
const WRITE_ONLY = /write-only/i;
// A paragraph ends at a blank line, and a list item at the next one.
const BLOCK_BOUNDARY = /\n\s*\n|\n(?=\s*(?:[-*]|\d+\.)\s)/;
const NEXT_SECTION = /\n## /;
const WHITESPACE_RUN = /\s+/g;
const OFFENDER_PREVIEW_LENGTH = 70;

const readme = readFileSync(new URL(README_FROM_HERE, import.meta.url), "utf8");

// The same in-app articles Docs.tsx loads, plus the repository's front page.
const guidance: Record<string, string> = {
  ...(import.meta.glob("./content/**/*.md", { query: "?raw", import: "default", eager: true }) as Record<string, string>),
  [README]: readme,
};

/** The pieces a reader takes in one at a time: a paragraph, a list item, a table. */
function blocksOf(text: string): string[] {
  return text.split(BLOCK_BOUNDARY);
}

function claimsAReadBackOfEveryBackup(block: string): boolean {
  return READ_BACK_CLAIM.test(block) && !WRITE_ONLY.test(block);
}

function unqualifiedReadBackClaims(sources: Record<string, string>): string[] {
  return Object.keys(sources).flatMap((file) =>
    blocksOf(sources[file])
      .filter(claimsAReadBackOfEveryBackup)
      .map((block) => `${file}: ${block.trim().replace(WHITESPACE_RUN, " ").slice(0, OFFENDER_PREVIEW_LENGTH)}`),
  );
}

/** The text under one `## heading` of an article, up to the next. */
function sectionOf(article: string, heading: string): string {
  const title = `\n## ${heading}\n`;
  const start = article.indexOf(title);
  if (start < 0) return "";
  const body = article.slice(start + title.length);
  const end = body.search(NEXT_SECTION);
  return end < 0 ? body : body.slice(0, end);
}

describe("what the guidance says verification read", () => {
  it("never says a backup was read back without naming the write-only exception", () => {
    expect(unqualifiedReadBackClaims(guidance)).toEqual([]);
  });

  it("recognises the claims it forbids", () => {
    const promised = [
      "Every backup is read back end to end\nbefore it is marked verified.",
      "- **Always-on verification** — every backup is integrity-checked (ciphertext\n  SHA-256, full decrypt + decompress + archive walk). `Verified`\n  proves the archive is intact and readable.",
      "DockBack verifies it: the archive is complete (every chunk's GCM tag authenticates).",
    ];
    for (const claim of promised) {
      expect(unqualifiedReadBackClaims({ claim }), claim).toHaveLength(1);
    }
    const qualified = "A backup is read back end to end. A write-only backup is checked from its stored bytes alone.";
    expect(unqualifiedReadBackClaims({ qualified })).toEqual([]);
    expect(unqualifiedReadBackClaims({ unrelated: "The connection is proven end to end." })).toEqual([]);
  });

  it("judges a list item on its own, not by the item after it", () => {
    const list = "- Every backup is read back end to end.\n- Write-only backups are optional.";
    expect(unqualifiedReadBackClaims({ list })).toHaveLength(1);
  });
});

describe("the write-only guide", () => {
  const article = guidance[WRITE_ONLY_ARTICLE];

  it("says what Verified covers on a write-only backup, and what it does not", () => {
    const scope = sectionOf(article, SCOPE_SECTION);
    expect(scope).toMatch(/\*\*The archive opens and reads\*\*.*\| Checked \| \*\*Not checked\*\* \|/);
    expect(scope).toMatch(/does \*\*not\*\* mean that the archive decrypts/);
    expect(scope).toMatch(/`archive-payload`/);
  });

  it("tells the operator to prove one with the offline key before relying on it", () => {
    const proof = sectionOf(article, PROOF_SECTION);
    expect(proof).toMatch(/before you retire the host/);
    expect(proof).toMatch(/--private-key/);
    expect(proof).toMatch(/--verify/);
    expect(proof).toMatch(/Restore as a copy/);
    expect(proof).toMatch(/DockBack does not know that you did any of this/);
  });

  it("does not give the read-back the name of the opt-in database import", () => {
    const deepVerification = blocksOf(article).filter((block) => block.trimStart().startsWith("- **Deep verification**"));
    expect(deepVerification).toHaveLength(1);
    expect(deepVerification[0]).not.toMatch(/decrypt/i);
    expect(deepVerification[0]).toMatch(/database dump/);
  });
});

describe("the README", () => {
  it("has the section its verification claims point to", () => {
    expect(readme).toContain(`\n${README_SCOPE_HEADING}\n`);
    expect(readme.split(README_SCOPE_LINK).length - 1).toBeGreaterThanOrEqual(3);
  });

  it("tells the operator to prove a write-only backup before retiring its host", () => {
    const scope = readme.slice(readme.indexOf(README_SCOPE_HEADING));
    expect(scope).toMatch(/\*\*Before you rely on write-only backups\*\*/);
    expect(scope).toMatch(/before you retire the host/);
    expect(scope).toMatch(/dockback-recover\.py/);
  });
});
