import { useEffect, useRef, useState } from "react";
import { api } from "../api";
import { folderOwnerProblem } from "../lib/folderOwner";

export interface FolderOwner {
  value: string;
  setValue: (value: string) => void;
  /** The ids of the account DockBack signs in to this machine with, "" when unknown. */
  suggested: string;
  problem: string;
  /** Stores the field for this machine when it differs from what is stored. */
  save: () => Promise<void>;
}

/** The owner rebuilt stack folders get on one machine, loaded for that machine. */
export function useFolderOwner(nodeID: string): FolderOwner {
  const [value, setLoadedValue] = useState("");
  const [stored, setStored] = useState("");
  const [suggested, setSuggested] = useState("");
  // Whether the operator has typed in the field for this machine. What they
  // typed, including an emptied field, is theirs: the answer for the machine
  // used to arrive late and replace it, and the restore then saved that.
  const edited = useRef(false);
  const setValue = (typed: string) => { edited.current = true; setLoadedValue(typed); };

  useEffect(() => {
    let current = true;
    edited.current = false;
    setLoadedValue(""); setStored(""); setSuggested("");
    if (!nodeID) return;
    api.nodeFolderOwner(nodeID)
      .then((answer) => {
        if (!current) return;
        setStored(answer.folder_owner);
        setSuggested(answer.suggested);
        if (!edited.current) setLoadedValue(answer.folder_owner || answer.suggested);
      })
      .catch(() => { /* the field stays empty and the restore falls back to the backup's owner */ });
    return () => { current = false; };
  }, [nodeID]);

  const save = async () => {
    const owner = value.trim();
    if (owner === stored) return;
    const answer = await api.setNodeFolderOwner(nodeID, owner);
    setStored(answer.folder_owner);
  };

  return { value, setValue, suggested, problem: folderOwnerProblem(value), save };
}

export function FolderOwnerField({ owner, machine, disabled }: { owner: FolderOwner; machine: string; disabled?: boolean }) {
  const offered = owner.suggested !== "" && owner.value.trim() === owner.suggested;
  return (
    <div className="mt-2 flex flex-col gap-1">
      <label className="flex flex-col gap-1">
        <span>Folder owner on <b>{machine}</b> (uid:gid) — who can read and edit the rebuilt folder and its compose and .env files:</span>
        <input value={owner.value} onChange={(e) => owner.setValue(e.target.value)}
          placeholder="1000:1000" spellCheck={false} disabled={disabled}
          className={`w-full rounded border bg-surface px-2 py-1 font-mono text-on-surface placeholder:text-on-surface-variant/50 ${owner.problem ? "border-error" : "border-outline-variant/60"}`} />
      </label>
      {owner.problem && <span className="break-words text-error">{owner.problem}</span>}
      <span className="break-words opacity-80">
        {offered ? "Filled in from the account DockBack signs in to this machine with. " : ""}
        Remembered for this machine. Leave it empty to keep the owner the backup recorded. A folder that already exists keeps its own owner.
      </span>
    </div>
  );
}
