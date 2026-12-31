// The field for a two-factor code where a recovery code is also accepted. An
// authenticator code is six digits, so phones get the number pad; a recovery
// code has letters, so the switch below asks for the full keyboard instead.
import { useRef, useState } from "react";
import { Input } from "./ui";

const HAS_LETTER = /[a-z]/i;
const AUTHENTICATOR_PLACEHOLDER = "123456";
const RECOVERY_PLACEHOLDER = "abcd-efgh";
const USE_RECOVERY_CODE = "Use a recovery code instead";
const USE_AUTHENTICATOR_CODE = "Use an authenticator code instead";

type FieldProps = Omit<React.InputHTMLAttributes<HTMLInputElement>, "value" | "onChange" | "inputMode" | "autoComplete" | "placeholder">;

export default function TwoFactorCodeInput({ value, onValue, ...field }: { value: string; onValue: (value: string) => void } & FieldProps) {
  const [recovery, setRecovery] = useState(false);
  const holder = useRef<HTMLDivElement>(null);

  const typed = (text: string) => {
    if (HAS_LETTER.test(text)) setRecovery(true);
    onValue(text);
  };
  const switchKind = () => {
    setRecovery(!recovery);
    onValue("");
    // Back to the field, so a phone reopens its keyboard in the new layout.
    holder.current?.querySelector("input")?.focus();
  };

  return (
    <div ref={holder}>
      <Input
        {...field} value={value} onChange={(e) => typed(e.target.value)}
        inputMode={recovery ? "text" : "numeric"} autoComplete={recovery ? "off" : "one-time-code"}
        autoCapitalize="none" autoCorrect="off" spellCheck={false}
        placeholder={recovery ? RECOVERY_PLACEHOLDER : AUTHENTICATOR_PLACEHOLDER}
      />
      <button type="button" onClick={switchKind} className="mt-1 text-xs text-primary underline-offset-2 hover:underline">
        {recovery ? USE_AUTHENTICATOR_CODE : USE_RECOVERY_CODE}
      </button>
    </div>
  );
}
