import { RefreshCw } from "lucide-react";
import { Button } from "./ui";

const RETRY_LABEL = "Try again";

// Shown when a read failed. `stale` says earlier content is still on screen, so
// the reader knows it may no longer be true.
export default function ReadFailedNotice({ what, stale, onRetry }: { what: string; stale: boolean; onRetry: () => void }) {
  const text = stale ? `Couldn't refresh ${what} — what is shown may be out of date.` : `Couldn't load ${what}.`;
  return (
    <div role="alert" className="mb-3 flex flex-wrap items-center gap-2 rounded bg-error/10 px-3 py-2 text-sm text-error">
      <span className="min-w-0 flex-1 break-words">{text}</span>
      <Button variant="secondary" size="sm" className="shrink-0" onClick={onRetry}><RefreshCw size={13} /> {RETRY_LABEL}</Button>
    </div>
  );
}
