// HeldBackupsCard: the backups that came, queued, with a restored application
// backup (CAT-B). None starts by itself: each waits here to be run or dismissed.
// Renders nothing while nothing is held, which is always the case unless an
// application backup has been restored.
import { useCallback, useEffect, useState } from "react";
import { Loader2, PauseCircle, Play, X } from "lucide-react";
import { api, WaitingBackup } from "../api";
import { usePoll } from "../hooks/usePoll";
import {
  HELD_CARD_LABEL, HELD_EXPLANATION, dismissLabel, dismissedNotice, heldDetails, heldHeading, notChangedNotice, runLabel, runNotice,
} from "../lib/heldBackups";
import { waitingReloadInterval } from "../lib/waitingBackups";
import { Button, Card } from "./ui";
import { useToast } from "./Toast";

type Change = (id: string) => Promise<unknown>;

export default function HeldBackupsCard() {
  const toast = useToast();
  const [rows, setRows] = useState<WaitingBackup[]>([]);
  const [changing, setChanging] = useState("");

  // A read that fails keeps the list as it was: the next one puts it right.
  const load = useCallback(() => {
    api.waitingBackups().then((result) => setRows(result.held || [])).catch(() => {});
  }, []);
  useEffect(() => { load(); }, [load]);
  usePoll(load, waitingReloadInterval(false), [load]);

  const change = async (row: WaitingBackup, ask: Change, done: string) => {
    setChanging(row.id);
    try {
      await ask(row.id);
      toast.success(done);
    } catch (error) {
      toast.error(notChangedNotice(row, (error as Error).message));
    } finally {
      setChanging("");
      load();
    }
  };

  if (rows.length === 0) return null;

  const busy = changing !== "";

  return (
    <Card className="mb-4 overflow-hidden" aria-label={HELD_CARD_LABEL}>
      <div className="border-b border-outline-variant/50 px-4 py-3">
        <div className="flex flex-wrap items-center gap-2">
          <PauseCircle size={15} className="text-warning" />
          <h2 className="text-sm font-semibold text-on-surface">{heldHeading(rows.length)}</h2>
        </div>
        <p className="mt-1 text-xs text-on-surface-variant">{HELD_EXPLANATION}</p>
      </div>
      <ul className="divide-y divide-outline-variant/50">
        {rows.map((row) => (
          <li key={row.id} className="flex flex-wrap items-start gap-x-3 gap-y-2 px-4 py-2">
            <div className="min-w-0 flex-1">
              <div className="flex flex-wrap items-baseline gap-x-2">
                <span className="font-medium text-on-surface">{row.target}</span>
                <span className="text-sm text-on-surface-variant">on {row.node_name}</span>
              </div>
              <div className="text-xs text-on-surface-variant">{heldDetails(row)}</div>
            </div>
            <div className="flex shrink-0 gap-2">
              <Button size="sm" aria-label={runLabel(row)} disabled={busy} onClick={() => change(row, api.runHeldBackup, runNotice(row))}>
                {changing === row.id ? <Loader2 size={13} className="animate-spin" /> : <Play size={13} />} Run
              </Button>
              <Button size="sm" variant="ghost" aria-label={dismissLabel(row)} disabled={busy} onClick={() => change(row, api.dismissHeldBackup, dismissedNotice(row))}>
                <X size={13} /> Dismiss
              </Button>
            </div>
          </li>
        ))}
      </ul>
    </Card>
  );
}
