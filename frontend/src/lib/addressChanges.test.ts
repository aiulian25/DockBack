import { expect, it } from "vitest";
import { addressChangesOf, domainPairIncomplete } from "./addressChanges";

it("lists exactly the address changes a request carries", () => {
  expect(addressChangesOf({})).toEqual([]);
  expect(addressChangesOf({
    new_site_address: "https://cloud.example.org", new_upstream_address: "10.0.0.5:8080",
    remap_domain: true, remap_from_domain: "old.example.org", remap_to_domain: "new.example.org",
  })).toEqual([
    "site address set to https://cloud.example.org",
    "upstream address set to 10.0.0.5:8080",
    "domain old.example.org rewritten to new.example.org",
  ]);
});

it("calls a switched-on remap with a missing side incomplete", () => {
  expect(domainPairIncomplete(false, "", "")).toBe(false);
  expect(domainPairIncomplete(true, "old.example.org", "new.example.org")).toBe(false);
  expect(domainPairIncomplete(true, "old.example.org", " ")).toBe(true);
  expect(domainPairIncomplete(true, "", "new.example.org")).toBe(true);
});
