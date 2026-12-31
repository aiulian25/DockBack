import { describe, expect, it } from "vitest";
import { categories } from "./manifest";
import { headingAnchor } from "../lib/headingAnchor";

// WEB-9: the clusters article linked to (#removing-a-cluster) and the rendered
// page had no element with that id, so the link did nothing.

const articles = import.meta.glob("./content/**/*.md", { query: "?raw", import: "default", eager: true }) as Record<string, string>;

const IN_PAGE_LINK = /\]\(#([^)\s]+)\)/g;
// The headings the guide gives an id to: second and third level.
const ANCHORED_HEADING = /^#{2,3}\s+(.+)$/gm;
const EMPHASIS_AND_CODE_MARKS = /[*_`]/g;
const APP_NATIVE_ARTICLE = "backups/app-native";
// The applications internal/backup/appexport.go has a recipe for.
const BUILT_IN_RECIPES = ["Paperless", "Gitea", "Forgejo"];

function anchorsOf(article: string): Set<string> {
  const headings = [...article.matchAll(ANCHORED_HEADING)].map((found) => found[1].replace(EMPHASIS_AND_CODE_MARKS, ""));
  return new Set(headings.map(headingAnchor));
}

describe("links inside a guide article", () => {
  it("each point at a heading of the same article", () => {
    const broken: string[] = [];
    let checked = 0;
    for (const [file, article] of Object.entries(articles)) {
      const anchors = anchorsOf(article);
      for (const link of article.matchAll(IN_PAGE_LINK)) {
        checked += 1;
        if (!anchors.has(link[1])) broken.push(`${file}: #${link[1]}`);
      }
    }
    expect(checked).toBeGreaterThan(0);
    expect(broken).toEqual([]);
  });
});

describe("the title of the app-native exports article", () => {
  it("names the applications that have a built-in recipe, and no other", () => {
    const listed = categories.flatMap((category) => category.articles).find((article) => article.file === APP_NATIVE_ARTICLE);
    expect(listed).toBeDefined();
    for (const application of BUILT_IN_RECIPES) expect(listed?.title).toContain(application);
    expect(listed?.title).not.toContain("Nextcloud");
  });
});
