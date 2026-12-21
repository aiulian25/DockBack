import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import addNodeDialog from "../components/AddNodeModal.tsx?raw";

// The images a default installation runs with Docker-host authority: DockBack,
// which drives the Docker API, and the socket proxy, which holds the socket. A tag
// is a name the registry can point at something else; a digest is the image
// itself. Every shipped or copy-ready reference to either must name a digest, so a
// moved tag or a substituted image in the registry is refused instead of run.

// Vite serves nothing from above the frontend, so the compose file is read from disk.
const COMPOSE_FILE_FROM_HERE = "../../../docker-compose.yml";
const PROXY_IMAGE = "tecnativa/docker-socket-proxy";
const DOCKBACK_IMAGE = "ghcr.io/aiulian25/dockback";
const DIGEST = /@sha256:[0-9a-f]{64}$/;

const composeFile = readFileSync(new URL(COMPOSE_FILE_FROM_HERE, import.meta.url), "utf8");

// The same in-app articles Docs.tsx loads, plus the Add Node dialog's Copy snippet.
const guidance: Record<string, string> = {
  ...(import.meta.glob("./content/**/*.md", { query: "?raw", import: "default", eager: true }) as Record<string, string>),
  "components/AddNodeModal.tsx": addNodeDialog,
};

/** Every `image:` value in a text that names this image, with any ${VAR:-default} reduced to its default. */
function imageReferences(text: string, image: string): string[] {
  const references: string[] = [];
  for (const match of text.matchAll(/^\s*image:\s*["']?([^"'\s#]+)/gm)) {
    const value = match[1].replace(/^\$\{[A-Z_]+:-(.*)\}$/, "$1");
    if (value.startsWith(image)) references.push(value);
  }
  return references;
}

describe("images with Docker-host authority", () => {
  it("the shipped compose runs DockBack and the proxy by digest", () => {
    const dockback = imageReferences(composeFile, DOCKBACK_IMAGE);
    const proxy = imageReferences(composeFile, PROXY_IMAGE);
    expect(dockback.length, "the compose names DockBack's image").toBe(1);
    expect(proxy.length, "the compose names the proxy's image").toBe(1);
    expect(dockback[0], "DockBack's default image").toMatch(DIGEST);
    expect(proxy[0], "the proxy's image").toMatch(DIGEST);
  });

  it("every copy-ready proxy is the one the compose runs, by the same digest", () => {
    const shipped = imageReferences(composeFile, PROXY_IMAGE)[0];
    const copies = Object.entries(guidance).flatMap(([file, text]) =>
      imageReferences(text, PROXY_IMAGE).map((reference) => ({ file, reference })));
    expect(copies.length, "the guidance offers the proxy").toBeGreaterThan(0);
    for (const { file, reference } of copies) {
      expect(reference, `${file} must name the proxy by its digest`).toBe(shipped);
    }
  });

  it("recognises a reference that is only a tag", () => {
    expect(imageReferences(`    image: ${PROXY_IMAGE}:0.3.0`, PROXY_IMAGE)[0]).not.toMatch(DIGEST);
    expect(imageReferences(`    image: \${DOCKBACK_IMAGE:-${DOCKBACK_IMAGE}:latest}`, DOCKBACK_IMAGE)[0]).toBe(`${DOCKBACK_IMAGE}:latest`);
    expect(`${PROXY_IMAGE}:0.3.0@sha256:${"a".repeat(64)}`).toMatch(DIGEST);
  });
});
