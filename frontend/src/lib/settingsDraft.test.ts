import { describe, expect, it } from "vitest";
import { draftAfterRefresh, fieldAfterRefresh } from "./settingsDraft";

describe("a settings draft after the server's values are re-read", () => {
  it("keeps a value that was typed and not saved", () => {
    const merged = draftAfterRefresh({ upload: "8", ttl: "12" }, { upload: "2", ttl: "12" }, { upload: "2", ttl: "13" });
    expect(merged).toEqual({ upload: "8", ttl: "13" });
  });

  it("takes the server's value for everything left alone, including new keys", () => {
    const merged = draftAfterRefresh({ upload: "2" }, { upload: "2" }, { upload: "4", fingerprint: "new" });
    expect(merged).toEqual({ upload: "4", fingerprint: "new" });
  });

  it("treats a missing value and an empty one as the same saved state", () => {
    expect(draftAfterRefresh({ image: "" }, {}, { image: "helper" })).toEqual({ image: "helper" });
    expect(draftAfterRefresh({ image: "mine" }, {}, {})).toEqual({ image: "mine" });
  });

  it("applies the same rule to a single field", () => {
    expect(fieldAfterRefresh("13", "12", "12")).toBe("13");
    expect(fieldAfterRefresh("12", "12", "24")).toBe("24");
  });
});
