import { describe, expect, it } from "vitest";
import { folderOwnerProblem } from "./folderOwner";

describe("folderOwnerProblem", () => {
  it("accepts an empty field and a numeric pair", () => {
    expect(folderOwnerProblem("")).toBe("");
    expect(folderOwnerProblem(" 1001:1001 ")).toBe("");
  });
  it("refuses names and half a pair", () => {
    expect(folderOwnerProblem("operator:operator")).not.toBe("");
    expect(folderOwnerProblem("1001")).not.toBe("");
  });
});
