// What a backup request says about mounts. A list is a statement: "back up
// exactly these", and an empty list means none. It may be sent only when the
// container's mounts were actually read and the operator could see and change
// the selection. While they are unread, or the read failed, nothing is sent,
// and the server uses the selection remembered for the container.

export type MountDiscovery<Mount> =
  | { state: "unread" }
  | { state: "failed"; reason: string }
  | { state: "read"; mounts: Mount[] };

export function mountDiscovery<Mount>(mounts: Mount[] | null, failure: string): MountDiscovery<Mount> {
  if (mounts) return { state: "read", mounts };
  if (failure) return { state: "failed", reason: failure };
  return { state: "unread" };
}

/** The `mounts` field of a backup request, or undefined to leave it out. */
export function mountsToSend<Mount>(discovery: MountDiscovery<Mount>, selected: Set<string>): string[] | undefined {
  if (discovery.state !== "read") return undefined;
  return Array.from(selected);
}
