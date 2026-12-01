// useStepUp: run an action that the server may refuse until the password is
// confirmed. The first attempt goes out as it is. If the server answers "confirm
// it's you", a dialog asks for the password (and code), and the same action is
// tried again with them. Callers write the action once and render `dialog`.
//
// Several actions can be waiting at once (two switches flipped in a row). They
// share the one prompt: a confirmation retries every one of them, and closing the
// prompt fails every one of them, so no caller is left waiting for ever.
import { useCallback, useRef, useState } from "react";
import { StepUpCredentials, StepUpError } from "../api";
import { Modal } from "./ui";
import StepUpPrompt from "./StepUpPrompt";

/** What an action that was not confirmed fails with, so callers can say nothing changed. */
export const STEP_UP_CANCELLED_MESSAGE = "not confirmed, so nothing was changed";

type Action<T> = (credentials?: StepUpCredentials) => Promise<T>;

/** One action waiting for the password, with the way to settle its caller. */
interface Waiter {
  /** Retries the action. Resolves true once it is settled, false if the server still wants the password. */
  retry: (credentials: StepUpCredentials) => Promise<boolean>;
  cancel: () => void;
}

interface Prompt {
  totp: boolean;
  error: string;
}

export function useStepUp() {
  const [prompt, setPrompt] = useState<Prompt | null>(null);
  const [busy, setBusy] = useState(false);
  const waiters = useRef<Waiter[]>([]);

  const confirmed = useCallback(async <T,>(action: Action<T>): Promise<T> => {
    try {
      return await action();
    } catch (error) {
      if (!(error instanceof StepUpError)) throw error;
      const totp = error.totp_required;
      return new Promise<T>((resolve, reject) => {
        waiters.current.push(waiterFor(action, resolve, reject, setPrompt));
        setPrompt((open) => open ?? { totp, error: "" });
      });
    }
  }, []);

  const confirm = useCallback(async (credentials: StepUpCredentials) => {
    setBusy(true);
    const stillWaiting: Waiter[] = [];
    for (const waiter of waiters.current) {
      const settled = await waiter.retry(credentials);
      if (!settled) stillWaiting.push(waiter);
    }
    waiters.current = stillWaiting;
    if (stillWaiting.length === 0) setPrompt(null);
    setBusy(false);
  }, []);

  const cancel = useCallback(() => {
    const abandoned = waiters.current;
    waiters.current = [];
    setPrompt(null);
    abandoned.forEach((waiter) => waiter.cancel());
  }, []);

  const dialog = prompt && (
    <Modal open onClose={cancel} title="Confirm it's you" dismissible={!busy}>
      <StepUpPrompt totp={prompt.totp} busy={busy} error={prompt.error}
        onConfirm={(password, code) => { void confirm({ password, code }); }} />
    </Modal>
  );

  return { confirmed, dialog };
}

// waiterFor ties one refused action to its caller's promise. A retry that the
// server refuses again (a wrong password) leaves the action waiting and puts the
// server's reason on the prompt; any other outcome settles the caller.
function waiterFor<T>(
  action: Action<T>,
  resolve: (value: T) => void,
  reject: (reason: unknown) => void,
  setPrompt: (prompt: Prompt) => void,
): Waiter {
  return {
    cancel: () => reject(new Error(STEP_UP_CANCELLED_MESSAGE)),
    retry: async (credentials) => {
      try {
        resolve(await action(credentials));
        return true;
      } catch (error) {
        if (error instanceof StepUpError) {
          setPrompt({ totp: error.totp_required, error: error.message });
          return false;
        }
        reject(error);
        return true;
      }
    },
  };
}
