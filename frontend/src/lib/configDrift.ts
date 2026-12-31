// What follows "Configuration changed since the last backup" on a container's
// page: the settings that changed, or that they could not be read. An empty
// breakdown is not shown as nothing: when the comparison could not be made, the
// banner says so, because "changed, no particular field" reads as trivial.

export interface DriftBreakdown {
  fields?: string[];
  unavailable?: string;
}

export const DRIFT_REQUEST_FAILED = "the request failed";

export function driftDetail(breakdown: DriftBreakdown | null): string {
  if (!breakdown) return "";
  if (breakdown.fields && breakdown.fields.length > 0) return `: ${breakdown.fields.join(", ")}`;
  if (breakdown.unavailable) return ` — which settings changed could not be read (${breakdown.unavailable})`;
  return "";
}
