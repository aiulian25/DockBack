import { useState } from "react";
import { Check, Copy, TriangleAlert } from "lucide-react";
import { copyText } from "../clipboard";

// A Copy button that says "Copied" only when the browser took the text. Over
// plain HTTP, or with clipboard access denied, the copy does not happen, and a
// button that says it did sends the reader off to paste something else.
// When it fails the text is still on screen beside the button: the label says
// to select it by hand.

export const COPIED_LABEL = "Copied";
export const NOT_COPIED_LABEL = "Not copied — select the text";
const NOTICE_MILLISECONDS = 1500;
const FAILED_NOTICE_MILLISECONDS = 6000;

type CopyOutcome = "none" | "copied" | "failed";

export default function CopyButton({ text, className }: { text: () => string; className: string }) {
  const [outcome, setOutcome] = useState<CopyOutcome>("none");
  const copy = async () => {
    const landed = await copyText(text());
    setOutcome(landed ? "copied" : "failed");
    setTimeout(() => setOutcome("none"), landed ? NOTICE_MILLISECONDS : FAILED_NOTICE_MILLISECONDS);
  };
  return (
    <button onClick={copy} className={className}>
      {outcome === "copied" && <><Check size={12} className="text-success" /> {COPIED_LABEL}</>}
      {outcome === "failed" && <><TriangleAlert size={12} className="text-warning" /> {NOT_COPIED_LABEL}</>}
      {outcome === "none" && <><Copy size={12} /> Copy</>}
    </button>
  );
}
