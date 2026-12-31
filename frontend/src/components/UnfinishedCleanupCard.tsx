// UnfinishedCleanupCard: cleanup DockBack still owes after a backup or restore. An
// alert can be acknowledged and gone; these rows stay until the cleanup is done or
// somebody dismisses them. Renders nothing when there is nothing left to do.
import { useEffect, useState } from "react";
import { Loader2, RefreshCw, TriangleAlert, X } from "lucide-react";
import { api, fmtAgo, UnfinishedCleanup } from "../api";
import { attemptsLabel, cleanupStanding, cleanupTitle } from "../lib/unfinishedCleanup";
import { Button, Card } from "./ui";
import { useToast } from "./Toast";

const MILLISECONDS_PER_SECOND = 1000;

type Pending = { id: string; action: "retry" | "dismiss" } | null;

export default function UnfinishedCleanupCard() {
  const toast = useToast();
  const [rows, setRows] = useState<UnfinishedCleanup[]>([]);
  const [pending, setPending] = useState<Pending>(null);
  const [confirmingDismiss, setConfirmingDismiss] = useState("");

  // Nothing on screen means nothing is owed, so a read that failed has to be said.
  const [unread, setUnread] = useState(false);
  const load = () => api.unfinishedCleanup()
    .then((result) => { setRows(result.cleanup || []); setUnread(false); })
    .catch(() => setUnread(true));
  useEffect(() => { load(); }, []);

  const retry = async (row: UnfinishedCleanup) => {
    setPending({ id: row.id, action: "retry" });
    try {
      const result = await api.retryCleanup(row.id);
      if (result.settled) toast.success(`Cleanup for ${row.name} is finished.`);
      else toast.info(`Still not finished: ${result.cleanup?.outcome || "no reason was recorded"}`);
    } catch (error) {
      toast.error(`Couldn't try again: ${(error as Error).message}`);
    } finally {
      setPending(null);
      load();
    }
  };

  const dismiss = async (row: UnfinishedCleanup) => {
    setPending({ id: row.id, action: "dismiss" });
    try {
      await api.dismissCleanup(row.id);
      toast.success(`Dismissed. DockBack will not come back to ${row.name} for this.`);
    } catch (error) {
      toast.error(`Couldn't dismiss it: ${(error as Error).message}`);
    } finally {
      setPending(null);
      setConfirmingDismiss("");
      load();
    }
  };

  if (rows.length === 0 && unread) {
    return (
      <Card className="mb-4 flex flex-wrap items-center gap-3 px-4 py-3" aria-label="Unfinished cleanup">
        <TriangleAlert size={15} className="text-warning" />
        <span role="alert" className="min-w-0 flex-1 text-sm text-on-surface">Couldn't check for unfinished cleanup, so whether any is waiting is unknown.</span>
        <Button size="sm" onClick={load}><RefreshCw size={13} /> Try again</Button>
      </Card>
    );
  }
  if (rows.length === 0) return null;

  const nowSeconds = Date.now() / MILLISECONDS_PER_SECOND;
  const busy = pending !== null;
  const spinning = (row: UnfinishedCleanup, action: "retry" | "dismiss") => pending?.id === row.id && pending.action === action;

  return (
    <Card className="mb-4 overflow-hidden" aria-label="Unfinished cleanup">
      <div className="flex items-center gap-2 border-b border-outline-variant/50 px-4 py-3">
        <TriangleAlert size={15} className="text-warning" />
        <h2 className="text-sm font-semibold text-on-surface">Unfinished cleanup</h2>
        <span className="text-xs text-on-surface-variant">
          What DockBack still has to undo after a backup or restore. These stay until done or dismissed.
        </span>
        {unread && <span role="alert" className="text-xs text-warning">Couldn't refresh this list; it may be out of date.</span>}
      </div>
      <ul className="divide-y divide-outline-variant/50">
        {rows.map((row) => (
          <li key={row.id} className="flex flex-wrap items-start gap-x-3 gap-y-2 px-4 py-3">
            <div className="min-w-0 flex-1">
              <div className="flex flex-wrap items-baseline gap-x-2">
                <span className="font-medium text-on-surface">{row.name}</span>
                <span className="text-sm text-on-surface-variant">{cleanupTitle(row.kind)}</span>
              </div>
              {row.outcome && <div className="break-words text-sm text-on-surface-variant">Last result: {row.outcome}</div>}
              <div className="mt-0.5 text-xs text-on-surface-variant">
                {cleanupStanding(row, nowSeconds)} · {attemptsLabel(row.attempts)} · since {fmtAgo(row.created_at)}
              </div>
              {confirmingDismiss === row.id && (
                <p role="alert" className="mt-2 rounded bg-warning/10 px-3 py-2 text-sm text-on-surface">
                  DockBack will forget this and never try it again. Dismiss it only once you have checked {row.name} yourself.
                </p>
              )}
            </div>
            {confirmingDismiss === row.id ? (
              <div className="flex shrink-0 gap-2">
                <Button size="sm" onClick={() => setConfirmingDismiss("")} disabled={busy}>Keep</Button>
                <Button size="sm" variant="danger" onClick={() => dismiss(row)} disabled={busy}>
                  {spinning(row, "dismiss") && <Loader2 size={13} className="animate-spin" />} Dismiss
                </Button>
              </div>
            ) : (
              <div className="flex shrink-0 gap-2">
                <Button size="sm" variant="ghost" onClick={() => setConfirmingDismiss(row.id)} disabled={busy}>
                  <X size={13} /> Dismiss…
                </Button>
                <Button size="sm" onClick={() => retry(row)} disabled={busy}>
                  {spinning(row, "retry") ? <Loader2 size={13} className="animate-spin" /> : <RefreshCw size={13} />} Try again
                </Button>
              </div>
            )}
          </li>
        ))}
      </ul>
    </Card>
  );
}
