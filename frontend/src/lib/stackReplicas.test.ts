import { describe, expect, it } from "vitest";
import { replicaChip, replicaNote } from "./stackReplicas";

const replica = (name: string) => ({ target_name: name, backup_id: `${name}-backup`, created_at: 100 });

describe("what a stack plan says of a service that runs as several containers", () => {
  it("counts the replicas it leaves out", () => {
    expect(replicaChip([replica("shop-web-1")])).toBe("1 replica not included");
    expect(replicaChip([replica("shop-web-1"), replica("shop-web-3")])).toBe("2 replicas not included");
  });

  it("names the container restored and every one left out", () => {
    const note = replicaNote("shop-web-2", [replica("shop-web-1"), replica("shop-web-3")]);
    expect(note).toContain("brings back shop-web-2 only");
    expect(note).toContain("shop-web-1, shop-web-3");
    expect(note).toContain("Backups page");
  });
});
