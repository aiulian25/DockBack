// What the browser journeys share: one signed-in browser and its tabs, the two ways a
// tab loses the server, what only the harness can do meanwhile, and the record of
// what each tab showed.
//
// A journey decides nothing. It writes down what its tabs showed beside what the
// server answered at that moment, and scripts/e2e.sh compares the two.
import { chromium } from "playwright-core";
import { access, mkdir, writeFile } from "node:fs/promises";
import { setTimeout as pause } from "node:timers/promises";
import net from "node:net";
import path from "node:path";

const BASE = process.env.JOURNEY_BASE;
const USER = process.env.JOURNEY_USER;
const PASSWORD = process.env.JOURNEY_PASSWORD;
const SHOWN_FOLDER = process.env.JOURNEY_SHOWN;
export const NODE = process.env.JOURNEY_NODE;
export const CONTAINER = process.env.JOURNEY_CONTAINER;
export const TARGET = process.env.JOURNEY_TARGET;

const SHOWN_FILE = "shown.json";
const ASKS_FOLDER = "asks";
const ANSWERS_FOLDER = "answers";
const WALKED = 0;
const COULD_NOT_BE_WALKED = 1;
const MILLISECONDS = 1000;
const LOOK_EVERY_MS = 500;
const READ_WITHIN_MS = 2000;
const PAGE_WITHIN_MS = 60_000;
const HARNESS_WITHIN_MS = 900_000;
const VIEWPORT = { width: 1440, height: 1400 };
const LOGIN_PAGE = "/login";
const HEALTH_ADDRESS = "/healthz";
const LOG_STREAM_ADDRESS = "/api/logs/stream";
const ANSWER_NEVER_ARRIVES = "connectionreset";
const SERVER = new URL(BASE);
// A link listens under the server's own host name: the browser keeps a cookie for a
// host whatever its port, so a tab stays signed in over its link.
const LINK_HOST = SERVER.hostname;
const ANY_FREE_PORT = 0;
const EMPTY_PAGE = "about:blank";
const STREAM_OPENED = "opened";
const STREAM_FAILED = "failed";
const TOASTS = '[aria-live="polite"] span';

export const HISTORY_PAGE = `/backups?node=${NODE}`;
export const BACKUP_PAGE = `/servers/${NODE}/containers/${CONTAINER}/backup`;
const BACKUPS_OF_THE_NODE = `/api/backups?node_id=${NODE}&page_size=100`;
const STATUS_COLUMN = 1;
const RUNNING = "running";
const RUN_BUTTON = /Start backup|Backup in progress|Backup queued|Starting backup/;
export const START_LABEL = "Start backup";
export const RUNNING_LABEL = "Backup in progress…";

export class JourneyIsVoid extends Error {}

export const seconds = (count) => count * MILLISECONDS;
export const secondsSince = (moment) => (Date.now() - moment) / MILLISECONDS;

// within — what the probe finds, or null when it found nothing in time.
export async function within(limit, probe) {
  const deadline = Date.now() + limit;
  for (;;) {
    const found = await probe();
    if (found) return found;
    if (Date.now() >= deadline) return null;
    await pause(LOOK_EVERY_MS);
  }
}

// must — the same for something the journey cannot go on without.
export async function must(what, limit, probe) {
  const found = await within(limit, probe);
  if (!found) throw new JourneyIsVoid(`${what}: not within ${limit / MILLISECONDS}s`);
  return found;
}

export async function textOf(locator) {
  if ((await locator.count()) === 0) return "";
  const text = await locator.first().innerText({ timeout: READ_WITHIN_MS }).catch(() => "");
  return text.trim();
}

const exists = (file) => access(file).then(() => true, () => false);

// Every notice a page raises is kept as it appears: it is gone again within
// seconds, and a tab is asked about it later.
function keepNotices(selector) {
  window.noticesShown = [];
  const kept = new WeakSet();
  const keep = () => {
    for (const notice of document.querySelectorAll(selector)) {
      if (kept.has(notice) || !notice.textContent) continue;
      kept.add(notice);
      window.noticesShown.push(notice.textContent);
    }
  };
  new MutationObserver(keep).observe(document, { childList: true, subtree: true });
}

// A Link is the wire between one tab and the server: a forwarder on a port of its
// own, which the journey can cut and mend. Cutting it closes every connection the
// tab has open and refuses new ones, as the tab's network going away would. The
// browser's own "offline" switch is not used for this: it refuses new requests and
// leaves a stream that is already open delivering.
class Link {
  constructor() {
    this.isCut = false;
    this.sockets = new Set();
    this.listener = net.createServer((fromTheTab) => this.carry(fromTheTab));
  }

  async open() {
    await new Promise((opened) => this.listener.listen(ANY_FREE_PORT, LINK_HOST, opened));
    this.origin = `http://${LINK_HOST}:${this.listener.address().port}`;
    return this;
  }

  carry(fromTheTab) {
    if (this.isCut) {
      fromTheTab.destroy();
      return;
    }
    const ends = [fromTheTab, net.connect(Number(SERVER.port), SERVER.hostname)];
    for (const end of ends) {
      this.sockets.add(end);
      end.on("error", () => {});
      end.on("close", () => {
        this.sockets.delete(end);
        ends.forEach((other) => other.destroy());
      });
    }
    ends[0].pipe(ends[1]);
    ends[1].pipe(ends[0]);
  }

  cut() {
    this.isCut = true;
    for (const socket of this.sockets) socket.destroy();
  }

  mend() {
    this.isCut = false;
  }
}

class Tab {
  // A tab reaches the server on the address the browser was given, or over a link
  // of its own when the journey means to cut it off.
  constructor(desk, name, page, link = null) {
    this.desk = desk;
    this.name = name;
    this.page = page;
    this.link = link;
    this.origin = link ? link.origin : "";
    this.earlierNotices = [];
    this.streams = { [STREAM_OPENED]: 0, [STREAM_FAILED]: 0 };
    page.on("dialog", (dialog) => dialog.accept().catch(() => {}));
    page.on("request", (request) => this.countStream(request, STREAM_OPENED));
    page.on("requestfailed", (request) => this.countStream(request, STREAM_FAILED));
  }

  countStream(request, outcome) {
    if (new URL(request.url()).pathname !== LOG_STREAM_ADDRESS) return;
    this.streams[outcome] += 1;
  }

  // go — the page loaded afresh, also when the tab is already on it.
  async go(address) {
    this.earlierNotices = await this.notices();
    await this.page.goto(EMPTY_PAGE);
    await this.page.goto(this.origin + address);
  }

  // notices — every notice the tab has raised so far, oldest first.
  async notices() {
    const current = await this.page.evaluate(() => window.noticesShown || []).catch(() => []);
    return [...this.earlierNotices, ...current];
  }

  // losesAnswersTo — the server acts on these requests, and its answer never
  // reaches the tab.
  async losesAnswersTo(method, addresses) {
    const lost = { count: 0 };
    const lose = async (route) => {
      if (route.request().method() !== method) return route.fallback();
      await route.fetch();
      lost.count += 1;
      return route.abort(ANSWER_NEVER_ARRIVES);
    };
    await this.page.route(addresses, lose);
    return { lost: () => lost.count, arriveAgain: () => this.page.unroute(addresses, lose) };
  }

  async reachesTheServer() {
    return this.page.evaluate(
      (address) => fetch(address, { cache: "no-store" }).then(() => true, () => false),
      HEALTH_ADDRESS,
    );
  }

  // cutOff — this tab alone loses the server: every connection it has open is
  // closed, and it gets no new one. The other tabs keep theirs.
  async cutOff() {
    this.link.cut();
    if (await this.reachesTheServer()) throw new JourneyIsVoid(`the tab "${this.name}" still reaches the server after it was cut off`);
  }

  async reconnect() {
    this.link.mend();
    if (!(await this.reachesTheServer())) throw new JourneyIsVoid(`the tab "${this.name}" does not reach the server after it was reconnected`);
  }

  async picture(moment) {
    const file = path.join(SHOWN_FOLDER, `${this.desk.journey}-${this.name}-${moment}.png`);
    await this.page.screenshot({ path: file, fullPage: true }).catch(() => {});
  }
}

class Desk {
  constructor(journey, browser, context, zone) {
    this.journey = journey;
    this.browser = browser;
    this.context = context;
    this.tabs = [];
    this.shown = { journey, browser_zone: zone, facts: {}, timeline: [] };
  }

  async signIn() {
    const page = await this.context.newPage();
    await page.goto(LOGIN_PAGE);
    await page.locator("#login-username").fill(USER);
    await page.locator("#login-password").fill(PASSWORD);
    await page.locator("#login-password").press("Enter");
    await page.waitForURL((address) => address.pathname !== LOGIN_PAGE);
    await page.close();
  }

  async openTab(name, address, link = null) {
    const tab = new Tab(this, name, await this.context.newPage(), link);
    this.tabs.push(tab);
    await tab.go(address);
    return tab;
  }

  // openTabOverALink — a tab the journey can cut off from the server.
  async openTabOverALink(name, address) {
    return this.openTab(name, address, await new Link().open());
  }

  // note — one thing a tab showed or the server answered, under a name the
  // harness reads it by.
  note(name, value) {
    this.shown.facts[name] = value;
    this.shown.timeline.push({ at: new Date().toISOString(), name, value });
  }

  // server — what the server answers the signed-in browser, outside any tab.
  async server(address) {
    const answer = await this.context.request.get(address);
    if (!answer.ok()) throw new JourneyIsVoid(`${address} answered ${answer.status()}`);
    return answer.json();
  }

  // askHarness — something only the harness can do: it is asked through a file, and
  // the journey goes on once the harness says it is done.
  async askHarness(request, detail = "") {
    await this.pictures(`before-${request}`);
    await writeFile(path.join(SHOWN_FOLDER, ASKS_FOLDER, request), detail);
    await must(`the harness doing "${request}"`, HARNESS_WITHIN_MS, () => exists(path.join(SHOWN_FOLDER, ANSWERS_FOLDER, request)));
  }

  async pictures(moment) {
    for (const tab of this.tabs) await tab.picture(moment);
  }

  async close() {
    await writeFile(path.join(SHOWN_FOLDER, SHOWN_FILE), JSON.stringify(this.shown, null, 2));
    await this.browser.close();
  }
}

async function openDesk(journey, zone) {
  await mkdir(path.join(SHOWN_FOLDER, ASKS_FOLDER), { recursive: true });
  await mkdir(path.join(SHOWN_FOLDER, ANSWERS_FOLDER), { recursive: true });
  const browser = await chromium.launch();
  const context = await browser.newContext({ baseURL: BASE, viewport: VIEWPORT, ...(zone ? { timezoneId: zone } : {}) });
  context.setDefaultTimeout(PAGE_WITHIN_MS);
  await context.addInitScript(keepNotices, TOASTS);
  const desk = new Desk(journey, browser, context, zone);
  await desk.signIn();
  return desk;
}

// walk — one journey, start to finish. One that cannot be walked says why in what it
// wrote down and leaves with a failure: the row it belongs to proves nothing then.
export async function walk(journey, steps, zone = "") {
  const desk = await openDesk(journey, zone);
  let outcome = WALKED;
  try {
    await steps(desk);
    await desk.pictures("at-the-end");
  } catch (error) {
    outcome = COULD_NOT_BE_WALKED;
    desk.shown.void = String(error?.stack || error);
    console.error(desk.shown.void);
    await desk.pictures("where-it-stopped");
  } finally {
    await desk.close();
  }
  process.exit(outcome);
}

// ── what several journeys read ──────────────────────────────────────────────

export const runButton = (tab) => tab.page.locator("button").filter({ hasText: RUN_BUTTON });

export async function offersABackup(tab) {
  const button = runButton(tab);
  if ((await textOf(button)) !== START_LABEL) return false;
  return button.first().isEnabled();
}

export const showsItRunning = async (tab) => (await textOf(runButton(tab))) === RUNNING_LABEL;

// backupsOfTheTarget — the server's record of the container's backups, oldest first.
export async function backupsOfTheTarget(desk) {
  const held = await desk.server(BACKUPS_OF_THE_NODE);
  return held.items
    .filter((backup) => backup.target_name === TARGET)
    .sort((one, other) => one.created_at - other.created_at)
    .map((backup) => ({ id: backup.id, status: backup.status, verified: backup.verified || "", error: backup.error || "" }));
}

export const isOver = (backup) => backup.status !== RUNNING;

// newBackupsOver — the backups made since the ones given, once none of them runs.
export async function newBackupsOver(desk, earlier) {
  const known = new Set(earlier.map((backup) => backup.id));
  const made = (await backupsOfTheTarget(desk)).filter((backup) => !known.has(backup.id));
  if (made.length === 0 || !made.every(isOver)) return null;
  return made;
}

const inOneOrder = (statuses) => statuses.map((status) => status.trim().toLowerCase()).sort();

// statusesListed — the status the history page shows for each of the container's
// backups, as the page words it.
async function statusesListed(tab) {
  const rows = tab.page.locator("tbody tr").filter({ has: tab.page.getByLabel(`Select backup of ${TARGET}`, { exact: true }) });
  const statuses = [];
  for (const row of await rows.all()) statuses.push(await textOf(row.locator("td").nth(STATUS_COLUMN)));
  return statuses;
}

// historyBesideTheServer — each tab on the history page, and what it lists beside
// what the server holds. A tab is given time to catch up; what it lists when that
// time is over is what is written down.
export async function historyBesideTheServer(desk, tabs, limit) {
  const server = inOneOrder((await backupsOfTheTarget(desk)).map((backup) => backup.status));
  const listed = { server };
  for (const tab of tabs) {
    await tab.go(HISTORY_PAGE);
    await within(limit, async () => JSON.stringify(inOneOrder(await statusesListed(tab))) === JSON.stringify(server));
    listed[tab.name] = inOneOrder(await statusesListed(tab));
  }
  return listed;
}
