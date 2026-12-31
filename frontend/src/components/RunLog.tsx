// RunLogPanel shows a finished run's persisted log (F8), fetched on demand, with
// a "Download log" link. Used in the Backups detail drawer (collapsible) and on
// the container page per backup row (always-open in an expanded table row).
import { useCallback, useEffect, useRef, useState } from "react";
import { ScrollText, ChevronDown, Download, Loader2 } from "lucide-react";
import { api, RunLogLine } from "../api";

// The colour of a log line's severity, shared by every view of a run's output.
export function levelClass(level: string) {
  if (level === "ERR") return "text-error";
  if (level === "WARN") return "text-warning";
  return "text-secondary";
}

const MILLISECONDS_PER_SECOND = 1000;

// What the panel knows about one run's log. It belongs to that run: a panel that is
// handed another run starts over, and an answer for an earlier run is dropped.
type LogReading =
  | { state: "unasked" }
  | { state: "loading" }
  | { state: "failed" }
  | { state: "read"; lines: RunLogLine[] };

export function RunLogPanel({ backupId, collapsible = true }: { backupId: string; collapsible?: boolean }) {
  const [open, setOpen] = useState(!collapsible);
  const [reading, setReading] = useState<LogReading>({ state: "unasked" });
  const shownRun = useRef(backupId);
  shownRun.current = backupId;

  const load = useCallback(async () => {
    const stillShown = () => shownRun.current === backupId;
    setReading({ state: "loading" });
    try {
      const answer = await api.runLog(backupId);
      if (stillShown()) setReading({ state: "read", lines: answer.lines || [] });
    } catch {
      if (stillShown()) setReading({ state: "failed" });
    }
  }, [backupId]);

  // Non-collapsible (table) use fetches immediately; collapsible fetches on open.
  useEffect(() => {
    setReading({ state: "unasked" });
    if (!collapsible || open) load();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [collapsible, load]);

  const toggle = () => {
    const next = !open;
    setOpen(next);
    if (next && reading.state === "unasked") load();
  };

  return (
    <div className="rounded-lg border border-outline-variant">
      <div className="flex items-center gap-2 px-3 py-2">
        {collapsible ? (
          <button onClick={toggle} className="flex flex-1 items-center gap-2 text-sm font-medium text-on-surface hover:text-primary">
            <ScrollText size={15} className="text-primary" /> Run log
            <ChevronDown size={15} className={`transition-transform ${open ? "rotate-180" : ""}`} />
          </button>
        ) : (
          <span className="flex flex-1 items-center gap-2 text-sm font-medium text-on-surface">
            <ScrollText size={15} className="text-primary" /> Run log
          </span>
        )}
        <a
          href={api.runLogDownloadURL(backupId)}
          download
          className="inline-flex items-center gap-1 rounded px-2 py-1 text-xs text-on-surface-variant hover:bg-surface-highest hover:text-on-surface"
          title="Download this run's log as a text file"
        >
          <Download size={13} /> Download log
        </a>
      </div>

      {open && (
        <div className="border-t border-outline-variant/50">
          <RunLogBody reading={reading} onRetry={load} />
        </div>
      )}
    </div>
  );
}

function RunLogBody({ reading, onRetry }: { reading: LogReading; onRetry: () => void }) {
  if (reading.state === "failed") {
    return (
      <div role="alert" className="px-3 py-4 text-sm text-error">
        Couldn't load this run's log. <button className="underline" onClick={onRetry}>Try again</button>
      </div>
    );
  }
  if (reading.state !== "read") {
    return (
      <div className="flex items-center gap-2 px-3 py-4 text-sm text-on-surface-variant">
        <Loader2 size={14} className="animate-spin" /> Loading log…
      </div>
    );
  }
  if (reading.lines.length === 0) return <div className="px-3 py-4 text-sm text-on-surface-variant">No stored log for this run.</div>;
  return (
    <div className="max-h-72 overflow-y-auto bg-surface-lowest p-3 font-mono text-xs leading-relaxed">
      {reading.lines.map((line, index) => (
        <div key={index} className="flex gap-2 py-0.5">
          <span className="shrink-0 text-on-surface-variant">{new Date(line.ts * MILLISECONDS_PER_SECOND).toLocaleTimeString()}</span>
          <span className={`shrink-0 font-semibold ${levelClass(line.level)}`}>{line.level}</span>
          <span className="break-all text-on-surface">{line.msg}</span>
        </div>
      ))}
    </div>
  );
}
