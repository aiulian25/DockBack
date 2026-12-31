import { createElement } from "react";
import { describe, expect, it } from "vitest";
import { headingAnchor, plainText } from "./headingAnchor";

describe("headingAnchor", () => {
  it("is the heading in lower case with dashes for everything else", () => {
    expect(headingAnchor("Removing a cluster")).toBe("removing-a-cluster");
    expect(headingAnchor("What a cluster is — and is not")).toBe("what-a-cluster-is-and-is-not");
    expect(headingAnchor("  Store backups on a bigger disk (a mounted SSD)  ")).toBe("store-backups-on-a-bigger-disk-a-mounted-ssd");
  });
});

describe("plainText", () => {
  it("reads through emphasis and code inside a heading", () => {
    const heading = ["What is ", createElement("em", null, "not"), " deleted in ", createElement("code", null, "v2")];
    expect(plainText(heading)).toBe("What is not deleted in v2");
  });
});
