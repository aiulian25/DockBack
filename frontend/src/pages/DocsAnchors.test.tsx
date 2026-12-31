// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import Docs from "./Docs";

// WEB-9: the clusters article links to its own "Removing a cluster" section, and
// the rendered page had no element with that id, so the link did nothing.

const CLUSTERS_ARTICLE = "/docs/nodes/clusters";
const LINKED_SECTION = "Removing a cluster";
const LINKED_FRAGMENT = "#removing-a-cluster";
const HEADING_WITH_EMPHASIS = "what-is-not-deleted";

let holder: HTMLDivElement;
let root: Root;

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  // jsdom does not scroll; the page scrolls its article to the top when one opens.
  Element.prototype.scrollTo = () => {};
  holder = document.createElement("div");
  document.body.appendChild(holder);
  root = createRoot(holder);
});

afterEach(() => {
  act(() => root.unmount());
  holder.remove();
});

async function openTheClustersArticle(): Promise<HTMLAnchorElement> {
  await act(async () => {
    root.render(
      <MemoryRouter initialEntries={[CLUSTERS_ARTICLE]}>
        <Routes><Route path="/docs/:cat/:art" element={<Docs />} /></Routes>
      </MemoryRouter>,
    );
  });
  return vi.waitFor(() => {
    const link = [...holder.querySelectorAll("a")].find((anchor) => anchor.textContent === LINKED_SECTION);
    if (!link) throw new Error("the article has not rendered its link yet");
    return link;
  });
}

describe("the guide's clusters article", () => {
  it("has the section its own link points at", async () => {
    const link = await openTheClustersArticle();
    expect(link.getAttribute("href")).toBe(LINKED_FRAGMENT);

    const target = document.getElementById(LINKED_FRAGMENT.slice(1));
    expect(target?.tagName).toBe("H2");
    expect(target?.textContent).toBe(LINKED_SECTION);
  });

  it("gives a heading with emphasis in it an id from its text", async () => {
    await openTheClustersArticle();
    expect(document.getElementById(HEADING_WITH_EMPHASIS)?.tagName).toBe("H3");
  });
});
