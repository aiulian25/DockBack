// WaitingBackupsCard: the backups that are queued and have not started (SO-5), next
// to start first, each with a way to cancel it. Renders nothing while nothing waits.
import { useCallback, useEffect, useState } from "react";
import { Hourglass, Loader2, X } from "lucide-react";
import { api, WaitingBackup } from "../api";
import { useEventStream } from "../hooks/useEventStream";
import { usePoll } from "../hooks/usePoll";
import {
  BACKUP_STATUS_EVENT, cancelLabel, cancelWarning, canceledNotice, notCanceledNotice, restOfTheListLabel, shownWaiting,
  waitingDetails, waitingHeading, waitingReloadInterval,
} from "../lib/waitingBackups";
import { Button, Card } from "./ui";
import { useToast } from "./Toast";

const MILLISECONDS_PER_SECOND = 1000;
const CARD_LABEL = "Backups waiting to start";

type CancelControlsProps = {
  row: WaitingBackup;
  asked: boolean;
  busy: boolean;
  canceling: boolean;
  onAsk: () => void;
  onKeep: () => void;
  onCancel: () => void;
};

// The first press asks and the second cancels. The list moves up as backups start,
// and a press meant for one row must not cancel the backup that took its place.
function CancelControls({ row, asked, busy, canceling, onAsk, onKeep, onCancel }: CancelControlsProps) {
  if (!asked) {
    return (
      <Button size="sm" variant="ghost" className="shrink-0" aria-label={cancelLabel(row)} onClick={onAsk} disabled={busy}>
        <X size={13} /> Cancel…
      </Button>
    );
  }
  return (
    <div className="flex shrink-0 gap-2">
      <Button size="sm" onClick={onKeep} disabled={busy}>Keep</Button>
      <Button size="sm" variant="danger" onClick={onCancel} disabled={busy}>
        {canceling && <Loader2 size={13} className="animate-spin" />} Cancel backup
      </Button>
    </div>
  );
}

export default function WaitingBackupsCard() {
  const toast = useToast();
  const [rows, setRows] = useState<WaitingBackup[]>([]);
  const [showingAll, setShowingAll] = useState(false);
  const [askedToCancel, setAskedToCancel] = useState("");
  const [canceling, setCanceling] = useState("");

  // A read that fails keeps the list as it was: the next one puts it right.
  const load = useCallback(() => {
    api.waitingBackups().then((result) => setRows(result.waiting || [])).catch(() => {});
  }, []);
  useEffect(() => { load(); }, [load]);
  const { connected } = useEventStream({ [BACKUP_STATUS_EVENT]: load });
  usePoll(load, waitingReloadInterval(connected), [load, connected]);

  // Nothing announces that a waiting backup was canceled, so the list is read again
  // here, whatever the server answered.
  const cancel = async (row: WaitingBackup) => {
    setCanceling(row.id);
    try {
      await api.cancelBackup(row.id);
      toast.success(canceledNotice(row));
    } catch (error) {
      toast.error(notCanceledNotice(row, (error as Error).message));
    } finally {
      setCanceling("");
      setAskedToCancel("");
      load();
    }
  };

  if (rows.length === 0) return null;

  const nowSeconds = Date.now() / MILLISECONDS_PER_SECOND;
  const restOfTheList = restOfTheListLabel(rows.length, showingAll);
  const busy = canceling !== "";

  return (
    <Card className="mb-4 overflow-hidden" aria-label={CARD_LABEL}>
      <div className="flex flex-wrap items-center gap-2 border-b border-outline-variant/50 px-4 py-3">
        <Hourglass size={15} className="text-info" />
        <h2 className="text-sm font-semibold text-on-surface">{waitingHeading(rows.length)}</h2>
        <span className="text-xs text-on-surface-variant">Queued and not started yet. The next to start is first.</span>
      </div>
      <ul className="divide-y divide-outline-variant/50">
        {shownWaiting(rows, showingAll).map((row) => (
          <li key={row.id} className="flex flex-wrap items-start gap-x-3 gap-y-2 px-4 py-2">
            <div className="min-w-0 flex-1">
              <div className="flex flex-wrap items-baseline gap-x-2">
                <span className="font-medium text-on-surface">{row.target}</span>
                <span className="text-sm text-on-surface-variant">on {row.node_name}</span>
              </div>
              <div className="text-xs text-on-surface-variant">{waitingDetails(row, nowSeconds)}</div>
              {askedToCancel === row.id && (
                <p role="alert" className="mt-2 rounded bg-warning/10 px-3 py-2 text-sm text-on-surface">{cancelWarning(row)}</p>
              )}
            </div>
            <CancelControls
              row={row} asked={askedToCancel === row.id} busy={busy} canceling={canceling === row.id}
              onAsk={() => setAskedToCancel(row.id)} onKeep={() => setAskedToCancel("")} onCancel={() => cancel(row)}
            />
          </li>
        ))}
      </ul>
      {restOfTheList && (
        <div className="border-t border-outline-variant/50 px-4 py-2">
          <Button size="sm" variant="ghost" onClick={() => setShowingAll((all) => !all)}>{restOfTheList}</Button>
        </div>
      )}
    </Card>
  );
}
