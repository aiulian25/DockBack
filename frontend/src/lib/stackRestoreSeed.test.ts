import { beforeEach, expect, it } from "vitest";
import { discardStackRestoreSeed, peekStackRestoreSeed, writeStackRestoreSeed } from "./stackRestoreSeed";

// The seed carries a caller's restore choices to the stack-restore page via
// one-shot sessionStorage. Three guarantees matter: reading it changes nothing
// (React may run the read twice), the page discards it once it is on screen (so
// it cannot be replayed), and it is REFUSED for a different stack (so one
// stack's selections can never be applied to another's restore).

beforeEach(() => sessionStorage.clear());

it("gives the same seed to every read until it is discarded", () => {
  writeStackRestoreSeed({ nodeID: "n1", project: "blog", group: "g1", recreate: true });

  const first = peekStackRestoreSeed("n1", "blog");
  const second = peekStackRestoreSeed("n1", "blog");
  expect(first).toMatchObject({ nodeID: "n1", project: "blog", group: "g1", recreate: true });
  expect(second).toEqual(first);

  discardStackRestoreSeed();
  expect(peekStackRestoreSeed("n1", "blog")).toBeNull();
});

it("refuses a seed left for a different stack, and the discard clears it", () => {
  writeStackRestoreSeed({ nodeID: "n1", project: "blog" });

  expect(peekStackRestoreSeed("n1", "other")).toBeNull();
  discardStackRestoreSeed();
  // Removed, so even the right stack now gets nothing: it is never applied to a
  // later restore of a different stack.
  expect(peekStackRestoreSeed("n1", "blog")).toBeNull();
});

it("returns null when nothing was written", () => {
  expect(peekStackRestoreSeed("n1", "blog")).toBeNull();
});

it("returns null on a corrupt seed rather than throwing", () => {
  sessionStorage.setItem("dback.stack_restore_seed", "{not valid json");
  expect(peekStackRestoreSeed("n1", "blog")).toBeNull();
});
