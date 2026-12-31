// Whether a stack restore writes project files to the host, and what the plan
// request and the restore request each say about it. Both come from here, so
// the folder the operator reviewed is the folder the restore is told to use.
//
// A files-only restore writes the same project files a host reconstruction
// does. The page used to give the plan the base folder for either, and the
// restore only for a reconstruction: with "Files only" on and "Restore project
// files" off, the restore was sent no base folder and used another one.

export interface ProjectFilesOptions {
  writesProjectFiles: boolean;
  plan: { files_only?: boolean; reconstruct_host?: boolean; host_base_dir?: string };
  restore: { files_only?: boolean; reconstruct_host?: boolean; host_base_dir?: string };
}

export function projectFilesOptions(reconstructHost: boolean, filesOnly: boolean, hostBaseDir: string): ProjectFilesOptions {
  const writesProjectFiles = reconstructHost || filesOnly;
  const baseFolder = hostBaseDir.trim();
  const base = writesProjectFiles && baseFolder ? { host_base_dir: baseFolder } : {};
  return {
    writesProjectFiles,
    // The plan is told the mode too: what a files-only restore writes is not the
    // payload the capacity verdict measures.
    plan: writesProjectFiles ? { ...(filesOnly ? { files_only: true } : {}), reconstruct_host: true, ...base } : {},
    restore: {
      ...(filesOnly ? { files_only: true } : {}),
      ...(reconstructHost ? { reconstruct_host: true } : {}),
      ...base,
    },
  };
}
