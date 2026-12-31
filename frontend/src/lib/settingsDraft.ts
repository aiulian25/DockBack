export type SettingsValues = Record<string, string>;

const isUnsaved = (typed: string | undefined, saved: string | undefined) => (typed ?? "") !== (saved ?? "");

// A value the operator typed and has not saved outlives a re-read of the server's
// values; a value they left alone follows the server.
export function fieldAfterRefresh(typed: string, savedBefore: string, savedNow: string): string {
  return isUnsaved(typed, savedBefore) ? typed : savedNow;
}

export function draftAfterRefresh(draft: SettingsValues, savedBefore: SettingsValues, savedNow: SettingsValues): SettingsValues {
  const merged = { ...savedNow };
  for (const key of Object.keys(draft)) {
    if (isUnsaved(draft[key], savedBefore[key])) merged[key] = draft[key];
  }
  return merged;
}
