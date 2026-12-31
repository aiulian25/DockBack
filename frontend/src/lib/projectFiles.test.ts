import { describe, expect, it } from "vitest";
import { projectFilesOptions } from "./projectFiles";

const BASE = "/srv/demo";

describe("projectFilesOptions", () => {
  it("sends the reviewed base folder with a files-only restore when reconstruction is off", () => {
    const options = projectFilesOptions(false, true, BASE);
    expect(options.writesProjectFiles).toBe(true);
    expect(options.plan.host_base_dir).toBe(BASE);
    expect(options.restore).toEqual({ files_only: true, host_base_dir: BASE });
  });

  it("plans and requests the same folder through every toggle sequence", () => {
    for (const [reconstruct, filesOnly] of [[true, false], [true, true], [false, true], [false, false]] as const) {
      const options = projectFilesOptions(reconstruct, filesOnly, ` ${BASE} `);
      expect(options.restore.host_base_dir).toBe(options.plan.host_base_dir);
    }
  });

  it("names no folder when the restore writes no project files", () => {
    const options = projectFilesOptions(false, false, BASE);
    expect(options).toEqual({ writesProjectFiles: false, plan: {}, restore: {} });
  });

  it("leaves the folder to the recorded Compose directory when none is typed", () => {
    const options = projectFilesOptions(false, true, "");
    expect(options.plan).toEqual({ files_only: true, reconstruct_host: true });
    expect(options.restore).toEqual({ files_only: true });
  });

  it("keeps a reconstruction marked as one", () => {
    expect(projectFilesOptions(true, false, BASE).restore).toEqual({ reconstruct_host: true, host_base_dir: BASE });
  });
});
