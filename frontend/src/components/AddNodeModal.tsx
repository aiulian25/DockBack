// "Connect New Node" / "Edit Node" modal: name, transport,
// address, credentials, and a live Test Connection before saving. When `edit`
// is provided the form prefills and saves via PUT (blank secret keeps the
// stored key).
import { useEffect, useState } from "react";
import { Copy, Check, AlertTriangle } from "lucide-react";
import { api, Node, PortainerEnvironment } from "../api";
import { Button, Input, Label, Modal, Select } from "./ui";
import ClusterSelect from "./ClusterSelect";

const transports = [
  { v: "portainer", label: "Portainer API (HTTPS)", ph: "https://portainer.example.org:9443" },
  { v: "local-proxy", label: "Local socket-proxy (tcp)", ph: "tcp://socket-proxy:2375" },
  { v: "tcp-proxy", label: "Remote socket-proxy (tcp)", ph: "tcp://10.168.1.172:2375" },
  { v: "ssh", label: "SSH", ph: "ssh://user@10.168.1.172:22" },
  { v: "mtls", label: "Daemon mTLS", ph: "tcp://10.168.1.172:2376" },
];

// Ready-to-run docker-socket-proxy compose for a remote host / NAS. Grants
// exactly what DockBack needs, which is root on that host, so the port is bound
// to an overlay address the operator must fill in: Compose refuses the
// placeholder, and a firewall such as UFW does not filter Docker-published ports.
// The binding keeps the port off the LAN but not off the overlay, and the proxy
// cannot check who connects, so the operator must also let only DockBack reach it.
const SOCKET_PROXY_COMPOSE = `services:
  socket-proxy:
    image: tecnativa/docker-socket-proxy:0.3.0@sha256:9e4b9e7517a6b660f2cc903a19b257b1852d5b3344794e3ea334ff00ae677ac2
    restart: unless-stopped
    ports:
      - "<overlay-ip>:2375:2375"
    environment:
      CONTAINERS: 1
      IMAGES: 1
      VOLUMES: 1
      NETWORKS: 1
      EXEC: 1
      VERSION: 1
      INFO: 1
      EVENTS: 1
      PING: 1
      POST: 1
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock:ro
    networks:
      - dback_internal
    security_opt:
      - "no-new-privileges:true"

networks:
  dback_internal:
    driver: bridge`;

// The help article with the Tailscale ACL and the WireGuard rule for that step.
const REMOTE_LINUX_GUIDE = "/docs/nodes/remote-linux";

function ComposeSnippet() {
  const [copied, setCopied] = useState(false);
  const copy = () => {
    navigator.clipboard?.writeText(SOCKET_PROXY_COMPOSE);
    setCopied(true);
    setTimeout(() => setCopied(false), 1500);
  };
  return (
    <details className="mt-2 rounded border border-outline-variant bg-surface-lowest text-xs">
      <summary className="cursor-pointer px-3 py-2 text-on-surface-variant hover:text-on-surface">
        Need a socket-proxy on that host? Show the compose file
      </summary>
      <div className="border-t border-outline-variant/60 p-2">
        <div className="mb-1 flex items-center justify-between">
          <a href="https://github.com/tecnativa/docker-socket-proxy" target="_blank" rel="noreferrer" className="text-docker-blue hover:underline">
            tecnativa/docker-socket-proxy ↗
          </a>
          <button onClick={copy} className="flex items-center gap-1 rounded border border-outline-variant px-2 py-0.5 text-on-surface-variant hover:text-on-surface">
            {copied ? <><Check size={12} className="text-success" /> Copied</> : <><Copy size={12} /> Copy</>}
          </button>
        </div>
        <pre className="max-h-56 overflow-auto rounded bg-surface px-3 py-2 font-mono text-[11px] leading-relaxed text-on-surface-variant">{SOCKET_PROXY_COMPOSE}</pre>
        <p className="mt-1 text-on-surface-variant">This port is root on that host. Replace <span className="font-mono">&lt;overlay-ip&gt;</span> with its WireGuard or Tailscale address and run <span className="font-mono">docker compose up -d</span>.</p>
        <p className="mt-1 text-on-surface-variant">Then let only DockBack reach the port: every other device on the overlay can reach it too. Use a Tailscale ACL or, on WireGuard, a firewall rule (<a href={REMOTE_LINUX_GUIDE} target="_blank" rel="noreferrer" className="text-docker-blue hover:underline">the steps</a>). Check that another device on the overlay and another machine on your LAN are both refused, then set the address to <span className="font-mono">tcp://&lt;overlay-ip&gt;:2375</span>.</p>
        <p className="mt-1 text-on-surface-variant">No overlay, or can't limit it? Use SSH or Daemon mTLS.</p>
      </div>
    </details>
  );
}

type EnvironmentRow = PortainerEnvironment & {
  selected: boolean;
  nodeName: string;
  added?: boolean;
  message?: string;
  error?: string;
};

function origin(address: string) {
  try { return new URL(address).origin; } catch { return ""; }
}

export default function AddNodeModal({
  open, onClose, onAdded, edit, nodes,
}: { open: boolean; onClose: () => void; onAdded: () => void; edit?: Node | null; nodes: Node[] }) {
  const [fingerprint, setFingerprint] = useState("");
  const [trusted, setTrusted] = useState(false);
  const [changed, setChanged] = useState(false);
  const [username, setUsername] = useState("");
  const [mode, setMode] = useState("login");
  const [environments, setEnvironments] = useState<EnvironmentRow[]>([]);
  const [endpoint, setEndpoint] = useState(0);
  const [manager, setManager] = useState("");
  const [agentToken, setAgentToken] = useState("");
  const managers = nodes.filter((n) => n.id !== edit?.id && (n.id === "local" || n.transport === "ssh") && !n.portainer_manager);
  const [name, setName] = useState("");
  const [cluster, setCluster] = useState("default");
  const [transport, setTransport] = useState("tcp-proxy");
  const [address, setAddress] = useState("");
  const [secret, setSecret] = useState("");
  const [passphrase, setPassphrase] = useState("");
  const [password, setPassword] = useState("");
  const [sshAuth, setSshAuth] = useState<"key" | "password">("key"); // SSH: key vs password auth
  const [test, setTest] = useState<{ ok: boolean; msg: string; fp?: string } | null>(null);
  const [busy, setBusy] = useState(false);

  // Prefill when opening in edit mode (or reset for add). For SSH we open on the
  // node's actual auth method (ssh_auth) so a password node edits as a password node.
  useEffect(() => {
    if (!open) return;
    setChanged(false);
    setFingerprint(edit?.portainer_pin || ""); setTrusted(!!edit?.portainer_pin);
    setUsername(""); setMode(edit?.portainer_auth || "login");
    setEnvironments([]); setEndpoint(edit?.transport === "portainer" ? edit.portainer_endpoint || 0 : 0);
    setManager(edit?.portainer_manager || ""); setAgentToken("");
    setTest(null); setSecret(""); setPassphrase(""); setPassword("");
    if (edit) {
      setName(edit.name); setCluster(edit.cluster || "default");
      setTransport(edit.transport); setAddress(edit.address);
      setSshAuth(edit.ssh_auth === "password" ? "password" : "key");
    } else {
      setName(""); setCluster("default"); setTransport("tcp-proxy"); setAddress(""); setSshAuth("key");
    }
  }, [open, edit]);

  const placeholder = transports.find((t) => t.v === transport)?.ph || "";
  // Editing to a DIFFERENT transport than the node was added with: the stored
  // credential belongs to the old transport and won't carry over, so the fields start
  // fresh and prompt for new credentials rather than "leave blank to keep stored".
  const switchingTransport = !!edit && transport !== edit.transport;
  const credEdit = !!edit && !switchingTransport; // editing the SAME transport → keep-stored applies
  const native = transport === "portainer";
  const resetManager = () => {
    setChanged(false); setFingerprint(""); setTrusted(false); setEnvironments([]); setEndpoint(0);
    setUsername(""); setSecret(""); setTest(null);
  };
  const changeTransport = (t: string) => {
    resetManager();
    if (t === "portainer" && edit?.transport === "portainer") {
      setAddress(edit.address); setEndpoint(edit.portainer_endpoint || 0);
      setFingerprint(edit.portainer_pin || ""); setTrusted(!!edit.portainer_pin);
      setMode(edit.portainer_auth || "login");
    } else if (native || t === "portainer") setAddress("");
    setManager(""); setAgentToken(""); setTransport(t); setSecret(""); setPassphrase(""); setPassword(""); setSshAuth("key"); setTest(null);
  };

  // Credential fields for the chosen transport/auth method. SSH sends auth_method +
  // only the relevant field; a blank field on edit keeps the stored value.
  const creds = () =>
    native ? { auth_method: mode, portainer_username: username, secret, portainer_endpoint: endpoint, portainer_pin: fingerprint }
    : transport === "ssh"
      ? { portainer_manager: manager, ...(manager && agentToken ? { portainer_agent_token: agentToken.trim() } : {}), auth_method: sshAuth, ...(sshAuth === "key" ? { secret, passphrase } : { password }) }
      : { secret };

  const batch = native && !edit;
  const clearDiscovery = () => {
    setTest(null);
    setEnvironments([]);
    if (!credEdit) setEndpoint(0);
  };
  const checkCertificate = async () => {
    setBusy(true); setTest(null);
    try {
      const result = await api.discoverPortainer({ transport, address });
      if (!result.fingerprint) throw new Error("Portainer did not return a fingerprint.");
      if (result.fingerprint !== fingerprint) {
        setUsername(""); setSecret(""); clearDiscovery();
      }
      setFingerprint(result.fingerprint);
      setTrusted(result.trusted === true);
      setChanged(result.changed === true);
    } catch (e) { setTest({ ok: false, msg: (e as Error).message }); }
    finally { setBusy(false); }
  };

  const trustCertificate = async () => {
    setBusy(true); setTest(null);
    try {
      const result = await api.trustPortainer(address, fingerprint);
      setTrusted(result.trusted); setChanged(false);
    } catch (e) {
      setFingerprint(""); setTrusted(false);
      setTest({ ok: false, msg: (e as Error).message });
    } finally { setBusy(false); }
  };

  const discover = async () => {
    clearDiscovery();
    setBusy(true); setTest(null);
    try {
      const result = await api.discoverPortainer({ transport, address, ...(edit ? { id: edit.id } : {}), ...creds() });
      const taken = new Set(nodes.map(n => n.name.trim().toLowerCase()));
      setEnvironments((result.environments || []).map(env => {
        const added = result.local_endpoints?.includes(env.id) || nodes.some(n => n.transport === "portainer" && n.portainer_endpoint === env.id && origin(n.address) === origin(address));
        const base = (env.type === 1 && name.trim()) || env.name.trim() || `Docker ${env.id}`;
        let nodeName = base;
        for (let i = 2; taken.has(nodeName.toLowerCase()); i++) nodeName = `${base} (${i})`;
        if (!added && env.status !== 2) taken.add(nodeName.toLowerCase());
        return { ...env, added, nodeName, selected: false };
      }));
      if (!result.environments?.length) setTest({ ok: false, msg: "No accessible Docker environments found." });
    } catch (e) { setTest({ ok: false, msg: (e as Error).message }); }
    finally { setBusy(false); }
  };
  const available = environments.filter(e => !e.added && e.status !== 2);
  const selected = available.filter(e => e.selected);
  const nativeIncomplete = native && (!trusted || (batch ? !selected.length : !endpoint));
  const names = selected.map(e => e.nodeName.trim().toLowerCase());
  const badNames = names.includes("") || new Set(names).size !== names.length ||
    nodes.some(n => names.includes(n.name.trim().toLowerCase()));
  const changeRow = (id: number, values: Partial<EnvironmentRow>) => {
    setTest(null);
    setEnvironments(rows => rows.map(e => e.id === id ? { ...e, ...values, error: "", message: "" } : e));
  };

  const submitBatch = async (action: "test" | "add") => {
    setBusy(true); setTest(null);
    const items = selected.map(e => ({ endpoint: e.id, name: e.nodeName.trim() }));
    try {
      const results = await api.portainerBatch({ transport, address, cluster, auth_method: mode,
        portainer_username: username, portainer_pin: fingerprint, secret, action, items });
      const byId = new Map(results.map(r => [r.endpoint, r]));
      const added = results.filter(r => r.node_id).length;
      setEnvironments(rows => rows.map(e => {
        if (!e.selected) return e;
        const r = byId.get(e.id);
        if (!r || r.error || (action === "add" && !r.node_id))
          return { ...e, message: "", error: r?.error || "No result received. Check Servers before retrying." };
        return action === "test" ? { ...e, message: "Reachable", error: "" }
          : { ...e, selected: false, added: true, message: "", error: "" };
      }));
      if (added) onAdded();
      if (action === "add" && added === items.length) onClose();
      else if (action === "add") setTest({ ok: false, msg: `Added ${added} of ${items.length}. Review the remaining selections and retry.` });
    } catch (e) {
      if (action === "add") {
        onAdded();
        clearDiscovery();
      }
      setTest({ ok: false, msg: (e as Error).message + (action === "add" ? " Check Servers and discover again before retrying." : "") });
    } finally { setBusy(false); }
  };
  const doTest = async () => {
    if (batch) return submitBatch("test");
    setBusy(true); setTest(null);
    try {
      const r = await api.testNode({ transport, address, ...creds(), ...(edit ? { id: edit.id } : {}) });
      setTest(r.ok
        ? { ok: true, msg: r.summary ? `Reachable · ${r.summary.total} containers, ${r.summary.stacks} stacks` : "Reachable", fp: r.host_key_fingerprint }
        : { ok: false, msg: r.error || "unreachable", fp: r.host_key_fingerprint });
    } catch (e) { setTest({ ok: false, msg: (e as Error).message }); }
    finally { setBusy(false); }
  };

  const save = async () => {
    if (batch) return submitBatch("add");
    setBusy(true);
    try {
      if (edit) await api.updateNode(edit.id, { name, cluster, transport, address, ...creds() });
      else await api.addNode({ name, cluster, transport, address, ...creds() });
      onAdded(); onClose();
    } catch (e) { setTest({ ok: false, msg: (e as Error).message }); }
    finally { setBusy(false); }
  };

  return (
    <Modal
      open={open} dismissible={!busy} onClose={onClose} title={edit ? "Edit Node" : "Connect New Node"}
      footer={
        <>
          <Button variant="ghost" disabled={busy} onClick={onClose}>Cancel</Button>
          <Button variant="secondary" onClick={doTest} disabled={busy || !address || nativeIncomplete}>{batch ? "Test selected" : "Test Connection"}</Button>
          <Button variant="primary" onClick={save} disabled={busy || (batch ? badNames : !name) || !address || nativeIncomplete}>{edit ? "Save Changes" : batch && selected.length > 1 ? `Add ${selected.length} nodes` : "Add Node"}</Button>
        </>
      }
    >
      <div className="space-y-4">
        <div className="grid grid-cols-2 gap-3">
          {!batch && <div><Label>Name</Label><Input value={name} onChange={(e) => setName(e.target.value)} placeholder="prod-east" /></div>}
          {/* F104: a picker over the registered clusters instead of free text —
              typing a new name still creates one, but an existing cluster is now
              a click rather than a spelling test. */}
          <ClusterSelect value={cluster} onChange={setCluster} reloadKey={open} />
        </div>
        <div>
          <Label>Transport</Label>
          <Select disabled={busy} value={transport} onChange={(e) => changeTransport(e.target.value)}>
            {transports.map((t) => <option key={t.v} value={t.v}>{t.label}</option>)}
          </Select>
          {switchingTransport && (
            <div className="mt-2 flex items-start gap-2 rounded border border-warning/40 bg-warning/10 px-3 py-2 text-xs text-warning">
              <AlertTriangle size={13} className="mt-0.5 shrink-0" />
              <span>You're changing this node's connection method (was <span className="font-mono">{edit?.transport}</span>). Enter fresh credentials for the new method below — the old ones don't carry over.</span>
            </div>
          )}
        </div>
        <div>
          <Label>{native ? "Portainer URL" : "Address (DOCKER_HOST)"}</Label>
          <Input disabled={busy || (native && credEdit)} value={address} onChange={(e) => { if (native) resetManager(); setAddress(e.target.value); setTest(null); }} placeholder={placeholder} />
          {transport === "ssh" && (
            <p className="mt-1 text-xs text-on-surface-variant">
              Include the SSH port if it isn't 22 — e.g. <span className="font-mono">ssh://user@host:2222</span>
            </p>
          )}
          {(transport === "tcp-proxy" || transport === "local-proxy") && <ComposeSnippet />}
        </div>
        {native && <fieldset className="space-y-3" disabled={busy}>
          {!fingerprint ? <Button variant="secondary" disabled={!address || busy} onClick={checkCertificate}>Continue</Button>
            : trusted ? <details className="text-xs text-on-surface-variant">
              <summary className="cursor-pointer">Certificate details</summary>
              <div className="my-2 break-all font-mono">{fingerprint}</div>
              <Button variant="ghost" onClick={checkCertificate}>Check certificate</Button>
            </details> : <>
              {changed && <p role="alert" className="text-sm text-warning">Portainer’s certificate has changed. Verify the replacement before continuing.</p>}
              <p className="text-xs text-on-surface-variant">Compare this SHA-256 fingerprint with the certificate on your Portainer server.</p>
              <div className="break-all rounded border border-outline-variant p-2 font-mono text-xs">{fingerprint}</div>
              <label className="flex items-center gap-2 text-sm">
                <input type="checkbox" checked={false} onChange={trustCertificate} />
                I trust this certificate for this Portainer server
              </label>
            </>}
          {trusted && <>
            {credEdit && fingerprint !== edit.portainer_pin && <p className="text-xs text-on-surface-variant">Enter fresh credentials for this certificate and save the node.</p>}
            <Label>Portainer authentication</Label>
            <Select value={mode} onChange={e => { setMode(e.target.value); setSecret(""); setUsername(""); clearDiscovery(); }}>
              <option value="login">Username and password</option>
              <option value="token">API token</option>
            </Select>
            {mode === "login" && <><Label>Portainer username</Label>
              <Input value={username} autoComplete="off" placeholder="Portainer account" onChange={e => { setUsername(e.target.value); clearDiscovery(); }} /></>}
            <Label>{mode === "login" ? "Portainer password" : "Portainer API token"}</Label>
            <Input type="password" autoComplete="new-password" value={secret} onChange={e => { setSecret(e.target.value); clearDiscovery(); }}
              placeholder={credEdit && fingerprint === edit?.portainer_pin ? "Leave blank to keep saved credentials" : "Required"} />
            <p className="text-xs text-on-surface-variant">DockBack encrypts this credential for scheduled jobs and stack recovery. For MFA or SSO, use an API token. This account needs Docker access.</p>
            {credEdit ? <p className="text-sm">Environment #{edit?.portainer_endpoint}. Add a new node to choose a different environment.</p> :
              <Button variant="secondary" disabled={busy || !secret || (mode === "login" && !username.trim())} onClick={discover}>Discover environments</Button>}
            {batch && !!environments.length && <div className="space-y-2">
              <div className="flex items-center justify-between gap-2">
                <label className="flex items-center gap-2 text-sm">
                  <input type="checkbox" checked={!!available.length && selected.length === available.length}
                    ref={el => { if (el) el.indeterminate = selected.length > 0 && selected.length < available.length; }}
                    disabled={!available.length} onChange={e => {
                      const checked = e.target.checked;
                      setTest(null);
                      setEnvironments(rows => rows.map(row => ({ ...row, selected: checked && !row.added && row.status !== 2 })));
                    }} />
                  Select all available
                </label>
                <span className="text-xs text-on-surface-variant">{selected.length} selected</span>
              </div>
              <div className="divide-y divide-outline-variant rounded border border-outline-variant">
                {environments.map(env => <div key={env.id} className="space-y-2 p-3">
                  <label className="flex items-center gap-2 text-sm">
                    <input type="checkbox" checked={env.selected} disabled={env.added || env.status === 2}
                      onChange={e => changeRow(env.id, { selected: e.target.checked })} />
                    <span className="min-w-0 break-words">{env.name} · #{env.id} · {env.type === 2 ? "Agent" : "Direct"}</span>
                    {env.added ? <span className="ml-auto text-xs text-success">Already added</span>
                      : env.status === 2 && <span className="ml-auto text-xs text-on-surface-variant">Offline</span>}
                  </label>
                  {env.selected && <label className="block text-xs text-on-surface-variant">Node name
                    <Input aria-label={`Node name for ${env.name} #${env.id}`} value={env.nodeName}
                      onChange={e => changeRow(env.id, { nodeName: e.target.value })} />
                  </label>}
                  {env.selected && (env.error || env.message) && <p role="status" className={env.error ? "text-xs text-error" : "text-xs text-success"}>{env.error || env.message}</p>}
                </div>)}
              </div>
              {badNames && <p role="alert" className="text-xs text-error">Give each selected node a unique, nonempty name.</p>}
            </div>}
            {!batch && !!environments.length && <>
              <Label>Docker environment</Label>
              <Select value={endpoint} onChange={e => { setEndpoint(Number(e.target.value)); setTest(null); }}>
                <option value={0}>Select an environment</option>
                {environments.map(env => <option key={env.id} disabled={env.status === 2} value={env.id}>{env.name} · #{env.id} · {env.type === 2 ? "Agent" : "Direct"}{env.status === 2 ? " · offline" : ""}</option>)}
              </Select>
            </>}
          </>}
        </fieldset>}
        {transport === "ssh" && (
          <div className="space-y-2">
            <Label>Portainer server</Label>
            <Select value={manager} onChange={(e) => { setManager(e.target.value); setAgentToken(""); setTest(null); }}>
              <option value="">This host (auto-detect)</option>
              {manager && !managers.some((m) => m.id === manager) && <option value={manager}>Unavailable manager — choose another</option>}
              {managers.map((m) => <option key={m.id} value={m.id}>{m.name} — manages this agent</option>)}
            </Select>
            {manager ? <>
              <Label>Portainer access token for agent backups</Label>
              <Input type="password" autoComplete="off" value={agentToken} onChange={(e) => { setAgentToken(e.target.value); setTest(null); }}
                placeholder={manager === edit?.portainer_manager && address === edit.address ? "Leave blank to keep the saved token" : "From the selected Portainer server"} />
              <p className="text-xs text-on-surface-variant">Use a token that can view this environment, Docker info and its stacks. Saved encrypted for scheduled backups. Test Connection matches the agent to the SSH engine automatically.</p>
            </> : <p className="text-xs text-on-surface-variant">Leave this selected for a standalone Portainer server. If this host runs an agent, choose the Portainer server that manages it.</p>}
          </div>
        )}
        {transport === "mtls" && (
          <div>
            <Label>TLS bundle: CA --- CERT --- KEY</Label>
            <textarea
              value={secret} onChange={(e) => setSecret(e.target.value)} rows={4}
              className="w-full rounded border border-outline-variant bg-surface-lowest px-3 py-2 font-mono text-xs outline-none focus:border-docker-blue"
              placeholder={credEdit ? "Leave blank to keep the stored credential" : "CA PEM\\n---\\nCERT PEM\\n---\\nKEY PEM"}
            />
          </div>
        )}
        {transport === "ssh" && (
          <>
            <div>
              <Label>Authentication</Label>
              <div className="flex gap-1 rounded-lg border border-outline-variant p-1">
                {([["key", "Private key"], ["password", "Password"]] as const).map(([m, label]) => (
                  <button
                    key={m} type="button" onClick={() => { setSshAuth(m); setTest(null); }}
                    className={`flex-1 rounded-md px-3 py-1.5 text-sm font-medium transition-colors ${sshAuth === m ? "bg-primary/15 text-primary" : "text-on-surface-variant hover:text-on-surface"}`}
                  >{label}</button>
                ))}
              </div>
            </div>
            {sshAuth === "key" ? (
              <>
                <div>
                  <Label>SSH private key (PEM)</Label>
                  <textarea
                    value={secret} onChange={(e) => setSecret(e.target.value)} rows={4}
                    className="w-full rounded border border-outline-variant bg-surface-lowest px-3 py-2 font-mono text-xs outline-none focus:border-docker-blue"
                    placeholder={credEdit ? "Leave blank to keep the stored key" : "-----BEGIN OPENSSH PRIVATE KEY-----"}
                  />
                </div>
                <div>
                  <Label>Key passphrase (if the key is encrypted)</Label>
                  <Input
                    type="password" value={passphrase} onChange={(e) => setPassphrase(e.target.value)}
                    placeholder={credEdit ? "Leave blank to keep the stored passphrase" : "passphrase for an encrypted SSH key"}
                  />
                </div>
              </>
            ) : (
              <div>
                <Label>SSH password</Label>
                <Input
                  type="password" value={password} onChange={(e) => setPassword(e.target.value)} autoComplete="off"
                  placeholder={credEdit ? "Leave blank to keep the stored password" : "password for the SSH user"}
                />
                <p className="mt-1 text-xs text-on-surface-variant">
                  The username comes from the address above (<span className="font-mono">ssh://user@host</span>). A key is more secure than a password where you can use one — either way, <b>verify the host fingerprint</b> below.
                </p>
              </div>
            )}
            <p className="text-xs text-on-surface-variant">Credentials are encrypted at rest and remembered across restarts/rebuilds.</p>
          </>
        )}
        {test && (
          <div className={`rounded px-3 py-2 text-sm ${test.ok ? "bg-success/10 text-success" : "bg-error/10 text-error"}`}>
            {test.ok ? "✓ " : "✗ "}{test.msg}
          </div>
        )}
        {/* Host-key fingerprint — shown whenever the handshake reached it (even on an
            auth failure), so the user can verify the server before trusting it. This
            is what protects the connection, and any password, from a man-in-the-middle. */}
        {transport === "ssh" && test?.fp && (
          <div className="rounded border border-outline-variant bg-surface-lowest px-3 py-2 text-xs">
            <div className="font-medium text-on-surface">Host key fingerprint — verify this matches your server</div>
            <div className="mt-1 break-all font-mono text-on-surface">{test.fp}</div>
            <div className="mt-1 text-on-surface-variant">Pinned on first connect; a later change is refused until you reset the pinned key in the node's settings.</div>
          </div>
        )}
      </div>
    </Modal>
  );
}
