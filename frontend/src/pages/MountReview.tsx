import { useEffect, useMemo, useState } from "react";
import { Link, useBlocker } from "react-router-dom";
import { ArrowLeft, Folder, HardDrive, RefreshCw } from "lucide-react";
import { api, MountChoice, Node, ReviewContainer, ReviewMount } from "../api";
import { Button, Select } from "../components/ui";

type Row = { c: ReviewContainer; m: ReviewMount; key: string };
const labels = { auto: "Automatic", include: "Include", exclude: "Exclude" };
const results = { included: "In backup", skipped: "Skipped", failed: "Run failed", unknown: "No matching record" };
const original = (m: ReviewMount) => m.remembered ? "Remembered · " + labels[m.choice] : labels[m.choice];

export default function MountReview() {
  const [nodes, setNodes] = useState<Node[]>([]);
  const [node, setNode] = useState("");
  const [data, setData] = useState<ReviewContainer[]>([]);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [filter, setFilter] = useState("all");
  const [query, setQuery] = useState("");
  const [review, setReview] = useState(false);
  const [edits, setEdits] = useState<Record<string, MountChoice>>({});
  const [refresh, setRefresh] = useState(0);
  const count = Object.keys(edits).length;
  const blocker = useBlocker(count > 0);
  useEffect(() => {
    if (blocker.state !== "blocked") return;
    if (!saving && window.confirm("Discard unsaved mount choices?")) blocker.proceed();
    else blocker.reset();
  }, [blocker, saving]);

  useEffect(() => {
    let active = true;
    setLoading(true);
    setError("");
    setData([]);
    async function load() {
      if (!node) {
        const list = await api.nodes();
        if (!active) return;
        setNodes(list);
        if (list.length) { setNode(list[0].id); return; }
      } else {
        const list = await api.mountReview(node);
        if (active) setData(list);
      }
      if (active) setLoading(false);
    }
    load().catch(e => { if (active) { setError(e.message); setLoading(false); } });
    return () => { active = false; };
  }, [node, refresh]);

  useEffect(() => {
    if (!count) return;
    function warn(e: BeforeUnloadEvent) { e.preventDefault(); e.returnValue = ""; }
    window.addEventListener("beforeunload", warn);
    return () => window.removeEventListener("beforeunload", warn);
  }, [count]);

  const groups = useMemo(() => {
    const map = new Map<string, Row[]>();
    for (const c of data) for (const m of c.mounts) {
      const key = JSON.stringify([c.id, m.destination]);
      const source = m.type + ":" + ((m.type === "volume" ? m.name : m.source) || key);
      if (!map.has(source)) map.set(source, []);
      map.get(source)!.push({ c, m, key });
    }
    return [...map.entries()].sort(([a], [b]) => a.localeCompare(b));
  }, [data]);

  const search = query.trim().toLowerCase();
  const visible = groups.map(([source, rows]) => ({
    source, total: rows.length,
    rows: rows.filter(({ c, m, key }) => review ? !!edits[key] :
      (filter === "all" || filter === m.result || filter === m.type ||
        (filter === "shared" && rows.length > 1) || (filter === "stopped" && c.state !== "running")) &&
      [c.name, c.stack, m.source, m.name, m.destination].some(v => v.toLowerCase().includes(search))),
  })).filter(g => g.rows.length);
  const exclusions = Object.values(edits).filter(choice => choice === "exclude").length;

  function change(rows: Row[], value: string) {
    setNotice("");
    const next = { ...edits };
    for (const { key, m, c } of rows) {
      if (c.locked) continue;
      if (value === "original" || (!m.remembered && value === m.choice)) delete next[key];
      else next[key] = value as MountChoice;
    }
    setEdits(next);
  }

  function reset() {
    setEdits({}); setReview(false); setNotice(""); setError("");
  }

  async function save() {
    const changes = data.flatMap(c => {
      const choices: Record<string, MountChoice> = {};
      for (const m of c.mounts) {
        const choice = edits[JSON.stringify([c.id, m.destination])];
        if (choice) choices[m.destination] = choice;
      }
      return Object.keys(choices).length ? [{ id: c.id, revision: c.revision, choices }] : [];
    });
    setSaving(true);
    setError("");
    try {
      const res = await api.saveMountReview(node, changes);
      reset();
      setNotice(`Saved ${res.saved} mount choice${res.saved === 1 ? "" : "s"}. No backup was started.`);
      setRefresh(n => n + 1);
    } catch (e) { setError((e as Error).message); }
    finally { setSaving(false); }
  }

  return <div className="space-y-4 pb-8">
    <Link to="/backups" className="inline-flex items-center gap-2 text-sm text-primary">
      <ArrowLeft size={15} /> Backups
    </Link>
    <h1 className="text-2xl font-bold">Review mounts</h1>
    <p className="max-w-4xl text-sm text-on-surface-variant">
      Choose what future backups of each container should capture. Automatic follows DockBack’s defaults for bind sizes, named volumes and recovery.
      Remembered choices may come from a previous backup or a manual selection. Shared sources are grouped for comparison.
    </p>
    <details className="text-sm text-on-surface-variant">
      <summary className="cursor-pointer text-primary">How choices affect recovery</summary>
      <p className="mt-2 max-w-4xl">Choices follow the server, container name and destination path. Check them after changing a source. Saving a full selection in a container or stack replaces these choices.
        Excluded data can leave a restore incomplete. Database dumps, required volume sets and shared copies in a stack still follow backup safety rules.
        The last run shows matches in its manifest. A skipped copy may exist elsewhere. Changing a choice leaves previous backups and schedules alone.</p>
    </details>
    <div className="grid gap-3 sm:grid-cols-[1fr_2fr_1fr_auto]">
      <Select aria-label="Server" value={node} disabled={!!count || saving} onChange={e => {
        reset(); setQuery(""); setFilter("all"); setNode(e.target.value);
      }}>{nodes.map(n => <option key={n.id} value={n.id}>{n.name}</option>)}</Select>
      <input type="search" aria-label="Search mounts" placeholder="Search container, stack or path" disabled={review} value={query}
        onChange={e => setQuery(e.target.value)} className="min-w-0 rounded border border-outline-variant bg-surface-lowest px-3 py-2 text-sm" />
      <Select aria-label="Filter mounts" value={filter} disabled={review} onChange={e => setFilter(e.target.value)}>
        <option value="all">All mounts</option><option value="skipped">Skipped last run</option>
        <option value="failed">Failed runs</option><option value="unknown">No matching record</option>
        <option value="shared">Shared sources</option><option value="bind">Bind mounts</option>
        <option value="volume">Named volumes</option><option value="stopped">Non-running containers</option>
      </Select>
      <Button variant="secondary" disabled={!!count || loading || saving} onClick={() => { reset(); setRefresh(n => n + 1); }}>
        <RefreshCw size={15} /> Reload
      </Button>
    </div>
    {notice && <div role="status" className="text-sm text-primary">{notice}</div>}
    <div className="sticky top-0 z-10 space-y-2 rounded border border-outline-variant bg-surface-container p-3 text-sm">
      <div className="flex flex-wrap items-center gap-3">
        <span className="mr-auto">{review ? "Confirm changes across all filters" : loading ? "Loading mounts…" :
          `${visible.reduce((n, g) => n + g.rows.length, 0)} mounts across ${visible.length} sources`}</span>
        {!!count && <>{review ?
          <Button size="sm" variant="secondary" disabled={saving} onClick={() => setReview(false)}>Edit choices</Button> :
          <Button size="sm" variant="secondary" onClick={() => { reset(); setRefresh(n => n + 1); }}>Discard</Button>}
          <Button size="sm" disabled={saving} onClick={() => review ? save() : setReview(true)}>
            {saving ? "Saving…" : `${review ? "Save" : "Review"} ${count} change${count === 1 ? "" : "s"}`}
          </Button>
        </>}
      </div>
      {review && exclusions > 0 && <p className="text-warning">You chose Exclude for {exclusions} {exclusions === 1 ? "mount" : "mounts"}. Check that you can recover any data you need.</p>}
      {error && <div role="alert" className="text-error">{error}</div>}
    </div>
    {!loading && !error && !visible.length && <p>{node ? "No eligible mounts match this view." : "Add a server to review its mounts."}</p>}
    {visible.map(({ source, total, rows }) => {
      const m = rows[0].m;
      const title = m.type === "volume" ? m.name : m.source;
      const editable = rows.filter(r => !r.c.locked);
      return <section key={source} className="overflow-hidden rounded-lg border border-outline-variant">
        <div className="flex flex-wrap items-center gap-2 bg-surface-container px-4 py-3">
          {m.type === "volume" ? <HardDrive size={16} /> : <Folder size={16} />}
          <h2 className="min-w-0 flex-1 break-all font-mono text-sm">{title || m.destination}</h2>
          <span className="text-xs text-on-surface-variant">{m.type === "volume" ? "Named volume" : "Bind"}{total > 1 && ` · Shared × ${total}`}</span>
          {!review && editable.length > 1 && <div><Select aria-label={`Apply to visible mounts of ${title}`} value="" onChange={e => change(editable, e.target.value)}>
            <option value="" disabled>Set {editable.length} visible…</option>
            <option value="include">Include</option><option value="exclude">Exclude</option><option value="auto">Automatic</option><option value="original">Undo for this group</option>
          </Select></div>}
        </div>
        {rows.map(({ c, m, key }) => <div key={key} className="grid items-center gap-3 border-t border-outline-variant px-4 py-3 text-sm sm:grid-cols-[minmax(0,1fr)_10rem_13rem]">
          <div className="break-all">
            <strong>{c.name}</strong> <span className="text-xs text-on-surface-variant">{c.stack} · {c.state}</span>
            <div className="font-mono">{m.destination} <span className="text-xs text-on-surface-variant">{m.rw ? "RW" : "RO"}</span></div>
          </div>
          <div className="text-xs text-on-surface-variant">
            <div className={m.result === "failed" ? "text-error" : m.result === "included" ? "text-primary" : ""}>{results[m.result]}</div>
            {c.last > 0 && new Date(c.last * 1000).toLocaleString()}
          </div>
          <div>{edits[key] && <div className="mb-1 text-xs text-primary">From {original(m)}</div>}
            {review ? <strong>{labels[edits[key]]}</strong> : c.locked ? <span>Managed by label · {labels[m.choice]}</span> :
              <Select aria-label={`${c.name} ${m.destination}`} value={edits[key] ?? (m.remembered ? "original" : m.choice)}
                onChange={e => change([{ c, m, key }], e.target.value)}>
                {m.remembered && <option value="original">{original(m)}</option>}
                <option value="auto">Automatic</option><option value="include">Include</option><option value="exclude">Exclude</option>
              </Select>}
          </div>
        </div>)}
      </section>;
    })}
  </div>;
}
