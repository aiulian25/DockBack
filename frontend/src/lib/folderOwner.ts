// Client-side check for the restore dialogs' folder-owner field. The server is
// the authority; this says it while the operator types.

const OWNER_PATTERN = /^\d+:\d+$/;

/** The message to show under the folder-owner field, or "" when it is fine. */
export function folderOwnerProblem(value: string): string {
  const owner = value.trim();
  if (owner === "" || OWNER_PATTERN.test(owner)) return "";
  return "Write it as uid:gid, two numbers — for example 1000:1000. Run `id` on that machine to see yours.";
}
