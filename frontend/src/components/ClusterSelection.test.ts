import { describe, expect, it } from "vitest";
import type { Node } from "../api";
import { ALL_CLUSTERS, inSelectedCluster, selectedCluster } from "./ClusterBar";

// WEB-14: a page kept filtering for a cluster that had lost its last server, and
// a cluster called "all" could not be told from every cluster.

const inCluster = (id: string, cluster: string) => ({ id, name: id, cluster }) as Node;
const namesOf = (nodes: Node[]) => nodes.map((node) => node.id);

describe("the cluster a page is narrowed to", () => {
  it("stays chosen while a server is in it", () => {
    const fleet = [inCluster("n1", "edge"), inCluster("n2", "core")];
    expect(selectedCluster("edge", fleet)).toBe("edge");
    expect(namesOf(inSelectedCluster(fleet, "edge"))).toEqual(["n1"]);
  });

  it("falls back to every cluster once its last server has moved away", () => {
    const fleet = [inCluster("n1", "core"), inCluster("n2", "core")];
    expect(selectedCluster("edge", fleet)).toBe(ALL_CLUSTERS);
    expect(namesOf(inSelectedCluster(fleet, selectedCluster("edge", fleet)))).toEqual(["n1", "n2"]);
  });

  it("falls back to every cluster once it has been renamed", () => {
    const fleet = [inCluster("n1", "edge-sites"), inCluster("n2", "core")];
    expect(selectedCluster("edge", fleet)).toBe(ALL_CLUSTERS);
  });

  it("treats a cluster called all as one cluster", () => {
    const fleet = [inCluster("n1", "all"), inCluster("n2", "core")];
    expect(selectedCluster("all", fleet)).toBe("all");
    expect(namesOf(inSelectedCluster(fleet, "all"))).toEqual(["n1"]);
    expect(namesOf(inSelectedCluster(fleet, ALL_CLUSTERS))).toEqual(["n1", "n2"]);
  });

  it("counts a server with no cluster as in the default one", () => {
    const fleet = [inCluster("n1", ""), inCluster("n2", "core")];
    expect(selectedCluster("default", fleet)).toBe("default");
    expect(namesOf(inSelectedCluster(fleet, "default"))).toEqual(["n1"]);
  });
});
