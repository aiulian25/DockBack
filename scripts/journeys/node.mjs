// A node whose daemon stops answering while tabs are open, and answers again: how
// soon the server says so, whether a tab left open follows it, what a page loaded
// afresh shows, whether the pages that need no node keep answering, what a backup
// asked for meanwhile comes to, and whether one works afterwards.
import {
  BACKUP_PAGE, HISTORY_PAGE, NODE, backupsOfTheTarget, historyBesideTheServer, isOver, must, newBackupsOver,
  offersABackup, runButton, seconds, secondsSince, textOf, walk, within,
} from "./tabs.mjs";

const JOURNEY = "node";
// What the harness is asked for. scripts/e2e.sh answers to the same names.
const ASK_NODE_STOPS = "the-node-stops-answering";
const ASK_NODE_ANSWERS = "the-node-answers-again";
// Who is watched for the node's new state. scripts/e2e.sh reads them by these names.
const THE_SERVER = "the_server";
const THE_DASHBOARD = "the_dashboard_left_open";
const THE_SERVERS_PAGE = "the_servers_page_left_open";

const DASHBOARD_PAGE = "/";
const SERVERS_PAGE = "/servers";
const SETTINGS_PAGE = "/settings#schedule";
const NODES_ADDRESS = "/api/nodes";
// Both pages write the state in capitals, by style. It is compared in lower case.
const SERVERS_PAGE_STATE = /^\s*(Healthy|Offline)\s*$/;
const HEALTHY = "healthy";
const OFFLINE = "offline";
const DASHBOARD_STATE = /All systems nominal|\d+\/\d+ reachable/;
const EVERY_NODE_REACHABLE = "all systems nominal";
const ADD_SCHEDULE = "Add schedule";
const WHAT_THE_PAGE_SAID = "div.break-words.rounded.text-secondary, div.break-words.rounded.text-error";
const LEFT_OPEN_WHILE_QUIET = "left-open-while-the-node-is-quiet";
const LEFT_OPEN_ONCE_ANSWERING = "left-open-once-the-node-answers";
const SHOWN_AT_FIRST_WITHIN = seconds(90);
// Each watch is longer than the time scripts/e2e.sh allows, so that one that comes
// late is written down with how late it was.
const SERVER_SAYS_QUIET_WITHIN = seconds(120);
const SERVER_SAYS_ANSWERING_WITHIN = seconds(360);
const TABS_FOLLOW_WITHIN = seconds(90);
const PAGE_WITHIN = seconds(60);
const OFFERED_WHILE_QUIET_WITHIN = seconds(45);
const TOLD_WHILE_QUIET_WITHIN = seconds(90);
const OFFERED_AFTERWARDS_WITHIN = seconds(120);
const RUN_OVER_WITHIN = seconds(400);
const HISTORY_CAUGHT_UP_WITHIN = seconds(45);

const serversPageShows = async (tab) => (await textOf(tab.page.getByText(SERVERS_PAGE_STATE))).toLowerCase();
const dashboardShows = async (tab) => (await textOf(tab.page.getByText(DASHBOARD_STATE))).toLowerCase();
const saysANodeIsDown = (words) => words !== "" && words !== EVERY_NODE_REACHABLE;

async function reachableSaysTheServer(desk) {
  const nodes = await desk.server(NODES_ADDRESS);
  return nodes.find((node) => node.id === NODE).reachable;
}

// secondsUntilEach — how long the server and the two tabs left open each took to
// show the node's new state. The watch ends once all three have, or once the tabs
// have had their time to follow the server. One that never showed it is null.
async function secondsUntilEach(shows, serverWithin) {
  const since = Date.now();
  const took = Object.fromEntries(Object.keys(shows).map((who) => [who, null]));
  const look = async (who) => {
    if (took[who] !== null || !(await shows[who]())) return;
    took[who] = secondsSince(since);
  };
  const everyOneShowedIt = () => Object.values(took).every((taken) => taken !== null);
  const tabsHadTheirTime = () => took[THE_SERVER] !== null && seconds(secondsSince(since) - took[THE_SERVER]) >= TABS_FOLLOW_WITHIN;
  await within(serverWithin + TABS_FOLLOW_WITHIN, async () => {
    for (const who of Object.keys(shows)) await look(who);
    return everyOneShowedIt() || tabsHadTheirTime();
  });
  return took;
}

// whatEachShows — the node's state as the server holds it, as the two tabs left open
// show it, and as the Servers page shows it once it is loaded afresh.
async function whatEachShows(desk, tabs, moment) {
  await desk.pictures(moment);
  const leftOpen = { dashboard: await dashboardShows(tabs.dashboard), servers_page: await serversPageShows(tabs.servers) };
  await tabs.servers.go(SERVERS_PAGE);
  const loadedAfresh = await within(PAGE_WITHIN, () => serversPageShows(tabs.servers));
  return { server_says_reachable: await reachableSaysTheServer(desk), left_open: leftOpen, servers_page_loaded_afresh: loadedAfresh || "" };
}

// millisecondsToShow — how long the tab takes to load a page and show what it is
// for, or null when it never did.
async function millisecondsToShow(tab, address, shown) {
  const asked = Date.now();
  await tab.go(address);
  const showed = await within(PAGE_WITHIN, shown);
  return showed ? Date.now() - asked : null;
}

// askedWhileQuiet — the tab asks for a backup of a container on the quiet node, if
// its page lets it; what the page then says.
async function askedWhileQuiet(tab) {
  await tab.go(BACKUP_PAGE);
  const offered = Boolean(await within(OFFERED_WHILE_QUIET_WITHIN, () => offersABackup(tab)));
  if (!offered) return { offered, page_said: await textOf(tab.page.locator(WHAT_THE_PAGE_SAID)) };
  await runButton(tab).click();
  const said = await within(TOLD_WHILE_QUIET_WITHIN, () => textOf(tab.page.locator(WHAT_THE_PAGE_SAID)));
  return { offered, page_said: said || "", notices: await tab.notices() };
}

async function whileTheNodeIsQuiet(desk, tabs) {
  const earlier = await backupsOfTheTarget(desk);
  await desk.askHarness(ASK_NODE_STOPS);
  const took = await secondsUntilEach({
    [THE_SERVER]: async () => !(await reachableSaysTheServer(desk)),
    [THE_DASHBOARD]: async () => saysANodeIsDown(await dashboardShows(tabs.dashboard)),
    [THE_SERVERS_PAGE]: async () => (await serversPageShows(tabs.servers)) === OFFLINE,
  }, SERVER_SAYS_QUIET_WITHIN);
  desk.note("node_went_quiet", { seconds_until_it_was_shown_by: took, ...(await whatEachShows(desk, tabs, LEFT_OPEN_WHILE_QUIET)) });
  desk.note("pages_while_the_node_is_quiet", {
    history_ms: await millisecondsToShow(tabs.other, HISTORY_PAGE, () => tabs.other.page.locator("thead").count()),
    settings_ms: await millisecondsToShow(tabs.other, SETTINGS_PAGE, () => tabs.other.page.getByRole("button", { name: ADD_SCHEDULE }).count()),
  });
  desk.note("backup_asked_for_while_quiet", await askedWhileQuiet(tabs.other));
  return earlier;
}

async function onceTheNodeAnswersAgain(desk, tabs, earlier) {
  await desk.askHarness(ASK_NODE_ANSWERS);
  const took = await secondsUntilEach({
    [THE_SERVER]: () => reachableSaysTheServer(desk),
    [THE_DASHBOARD]: async () => (await dashboardShows(tabs.dashboard)) === EVERY_NODE_REACHABLE,
    [THE_SERVERS_PAGE]: async () => (await serversPageShows(tabs.servers)) === HEALTHY,
  }, SERVER_SAYS_ANSWERING_WITHIN);
  desk.note("node_answered_again", { seconds_until_it_was_shown_by: took, ...(await whatEachShows(desk, tabs, LEFT_OPEN_ONCE_ANSWERING)) });
  const leftFromTheQuiet = await within(RUN_OVER_WITHIN, async () => {
    const made = (await backupsOfTheTarget(desk)).slice(earlier.length);
    return made.every(isOver) ? made : null;
  });
  desk.note("backups_from_while_it_was_quiet", leftFromTheQuiet || (await backupsOfTheTarget(desk)).slice(earlier.length));

  const before = await backupsOfTheTarget(desk);
  await tabs.other.go(BACKUP_PAGE);
  await must("the tab offering a backup once the node answers", OFFERED_AFTERWARDS_WITHIN, () => offersABackup(tabs.other));
  await runButton(tabs.other).click();
  desk.note("backup_afterwards", await must("the backup asked for afterwards ending", RUN_OVER_WITHIN, () => newBackupsOver(desk, before)));
}

await walk(JOURNEY, async (desk) => {
  const tabs = {
    dashboard: await desk.openTab("dashboard", DASHBOARD_PAGE),
    servers: await desk.openTab("servers", SERVERS_PAGE),
    other: await desk.openTab("other", HISTORY_PAGE),
  };
  await must("the Servers page showing the node healthy before it goes quiet", SHOWN_AT_FIRST_WITHIN, async () => (await serversPageShows(tabs.servers)) === HEALTHY);
  await must("the Dashboard showing every node reachable before it goes quiet", SHOWN_AT_FIRST_WITHIN, async () => (await dashboardShows(tabs.dashboard)) === EVERY_NODE_REACHABLE);

  const earlier = await whileTheNodeIsQuiet(desk, tabs);
  await onceTheNodeAnswersAgain(desk, tabs, earlier);
  desk.note("history_at_the_end", await historyBesideTheServer(desk, [tabs.servers, tabs.other], HISTORY_CAUGHT_UP_WITHIN));
});
