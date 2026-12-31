import { describe, expect, it } from "vitest";
import { driftDetail } from "./configDrift";

describe("driftDetail", () => {
  it("names the settings that changed", () => {
    expect(driftDetail({ fields: ["image", "environment"] })).toBe(": image, environment");
  });

  it("says when the comparison could not be made", () => {
    expect(driftDetail({ unavailable: "the newest backup holds no stored container configuration to compare with" }))
      .toContain("could not be read (the newest backup holds no stored container configuration");
  });

  it("adds nothing before the breakdown has arrived", () => {
    expect(driftDetail(null)).toBe("");
    expect(driftDetail({ fields: [] })).toBe("");
  });
});
