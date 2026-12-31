import { Coverage } from "../api";

// Per-server backup coverage as the dashboard shows it. A server the coverage
// read did not answer for has no count: it is never shown as zero.
export interface CoverageCounts { unprotected: number; stoppedAtRisk: number }

export function coverageCountsByNode(coverage: Coverage | null): Map<string, CoverageCounts> {
  const counts = new Map<string, CoverageCounts>();
  for (const node of coverage?.nodes ?? []) {
    counts.set(node.node_id, {
      unprotected: node.unprotected.length + (node.stale?.length || 0),
      stoppedAtRisk: node.stopped_at_risk.length,
    });
  }
  return counts;
}

export interface CoverageTile { figure: string; title: string; alarming: boolean; unknown: boolean }

const NOT_READ_FIGURE = "?";
const NOT_READ_TITLE = "Backup coverage for this server could not be read, so this is unknown. Refresh to try again.";
const notRead: CoverageTile = { figure: NOT_READ_FIGURE, title: NOT_READ_TITLE, alarming: false, unknown: true };

export function unprotectedTile(counts: CoverageCounts | undefined, total: number): CoverageTile {
  if (!counts) return notRead;
  const { unprotected } = counts;
  const figure = `${unprotected}/${total}`;
  if (unprotected === 0) return { figure, title: "Every container has a recent backup", alarming: false, unknown: false };
  return {
    figure,
    title: `${unprotected} of ${total} containers have no recent backup — never backed up, or older than their schedule allows. Open the node to protect them`,
    alarming: true,
    unknown: false,
  };
}

export function stoppedAtRiskTile(counts: CoverageCounts | undefined): CoverageTile {
  if (!counts) return notRead;
  const { stoppedAtRisk } = counts;
  const figure = String(stoppedAtRisk);
  if (stoppedAtRisk === 0) return { figure, title: "No stopped container is missing a backup", alarming: false, unknown: false };
  return {
    figure,
    title: `${stoppedAtRisk} stopped container${stoppedAtRisk === 1 ? "" : "s"} with data and no backup — open the node to protect them`,
    alarming: true,
    unknown: false,
  };
}

export interface FleetReads { nodesShown: boolean; nodesUnread: boolean; coverageShown: boolean; coverageUnread: boolean }

// What to say above the fleet when a read failed. A first server list that failed
// has its own message in place of the grid.
export function fleetUnreadNotice(reads: FleetReads): string {
  const staleNodes = reads.nodesShown && reads.nodesUnread;
  if (staleNodes && reads.coverageUnread) return "The server list and backup coverage could not be refreshed. What is shown is from the last successful read and may be out of date.";
  if (staleNodes) return "The server list could not be refreshed. What is shown is from the last successful read and may be out of date.";
  if (!reads.coverageUnread) return "";
  if (reads.coverageShown) return "Backup coverage could not be refreshed. The unprotected counts are from the last successful read and may be out of date.";
  return "Backup coverage could not be read, so which containers lack a recent backup is unknown.";
}
