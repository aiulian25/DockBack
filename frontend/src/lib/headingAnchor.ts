import { isValidElement, type ReactNode } from "react";

const NOT_LETTER_OR_DIGIT = /[^a-z0-9]+/g;
const DASH_AT_EITHER_END = /^-+|-+$/g;

// headingAnchor is the fragment a guide heading answers to: the id a link such
// as [Removing a cluster](#removing-a-cluster) points at.
export function headingAnchor(heading: string): string {
  return heading.toLowerCase().replace(NOT_LETTER_OR_DIGIT, "-").replace(DASH_AT_EITHER_END, "");
}

// plainText is the text of what a heading renders, emphasis and code included.
export function plainText(node: ReactNode): string {
  if (typeof node === "string" || typeof node === "number") return String(node);
  if (Array.isArray(node)) return node.map(plainText).join("");
  if (isValidElement<{ children?: ReactNode }>(node)) return plainText(node.props.children);
  return "";
}
