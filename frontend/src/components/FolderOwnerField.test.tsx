import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act } from "react";
import { createRoot, Root } from "react-dom/client";
import { api } from "../api";
import { FolderOwnerField, useFolderOwner } from "./FolderOwnerField";

// The folder owner is suggested or remembered per machine, and that answer can
// take seconds to come. What the operator typed in the meantime is theirs: the
// late answer used to replace it, and the restore saved the suggestion.

const TYPED = "1111:1111";
const SUGGESTED = "2222:2222";

type Answer = { folder_owner: string; suggested: string };

let holder: HTMLDivElement;
let root: Root;
let answers: Record<string, (answer: Answer) => void>;
let save: () => Promise<void>;

function Harness({ node }: { node: string }) {
  const owner = useFolderOwner(node);
  save = owner.save;
  return <FolderOwnerField owner={owner} machine={node} />;
}

const field = () => holder.querySelector("input")!;

async function show(node: string) {
  await act(async () => root.render(<Harness node={node} />));
}

async function type(value: string) {
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(field(), value);
    field().dispatchEvent(new Event("input", { bubbles: true }));
  });
}

async function answer(node: string, reply: Answer) {
  await act(async () => { answers[node](reply); });
}

beforeEach(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  answers = {};
  vi.spyOn(api, "nodeFolderOwner").mockImplementation((node: string) => new Promise((resolve) => { answers[node] = resolve; }));
  holder = document.createElement("div");
  document.body.appendChild(holder);
  root = createRoot(holder);
});

afterEach(() => {
  act(() => root.unmount());
  holder.remove();
  vi.restoreAllMocks();
});

describe("the folder owner field", () => {
  it("fills an untouched field from the machine's suggestion", async () => {
    await show("node-a");
    await answer("node-a", { folder_owner: "", suggested: SUGGESTED });

    expect(field().value).toBe(SUGGESTED);
  });

  it("keeps what the operator typed when the suggestion arrives late, and saves that", async () => {
    const stored = vi.spyOn(api, "setNodeFolderOwner").mockImplementation(async (_node, owner) => ({ folder_owner: owner }));
    await show("node-a");
    await type(TYPED);
    await answer("node-a", { folder_owner: "", suggested: SUGGESTED });

    expect(field().value).toBe(TYPED);
    await act(async () => { await save(); });
    expect(stored).toHaveBeenCalledWith("node-a", TYPED);
  });

  it("keeps a field the operator emptied", async () => {
    await show("node-a");
    await type(TYPED);
    await type("");
    await answer("node-a", { folder_owner: "", suggested: SUGGESTED });

    expect(field().value).toBe("");
  });

  it("starts again for another machine, and ignores the first machine's late answer", async () => {
    await show("node-a");
    await type(TYPED);
    await show("node-b");
    expect(field().value).toBe("");

    await answer("node-b", { folder_owner: "3333:3333", suggested: "" });
    await answer("node-a", { folder_owner: "", suggested: SUGGESTED });

    expect(field().value).toBe("3333:3333");
  });
});
