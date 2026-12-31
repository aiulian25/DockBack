// A value read from the server, with a failed read kept apart from "still
// loading" (value null, not failed) and from "loaded" — an empty answer and no
// answer are different things to show. A failed refresh keeps the last value,
// so the caller can show it marked as out of date. Only the newest read counts:
// an older one that answers late is dropped. Pass a stable `read`.
import { useCallback, useRef, useState } from "react";

export function useReading<T>(read: () => Promise<T>) {
  const [value, setValue] = useState<T | null>(null);
  const [failed, setFailed] = useState(false);
  const newestAttempt = useRef(0);

  const load = useCallback(async () => {
    const attempt = ++newestAttempt.current;
    try {
      const fresh = await read();
      if (attempt !== newestAttempt.current) return;
      setValue(fresh);
      setFailed(false);
    } catch {
      if (attempt === newestAttempt.current) setFailed(true);
    }
  }, [read]);

  return { value, failed, load };
}
