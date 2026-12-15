// A tab that starts a restore and is then cut off from the server: once while the
// restore goes on to finish, once while it is cancelled. What the tab shows while it
// is cut off, and what it shows once it is back, beside the server's own record.
import {
  CONTAINER, JourneyIsVoid, NODE, HISTORY_PAGE, backupsOfTheTarget, historyBesideTheServer, must, seconds, secondsSince,
  walk, within,
} from "./tabs.mjs";

const JOURNEY = "restore";
// What the harness is asked for. scripts/e2e.sh answers to the same name.
const ASK_CANCEL_RESTORE = "cancel-the-restore";

const CONTAINER_PAGE = `/servers/${NODE}/containers/${CONTAINER}`;
const RESTORE_REQUEST = /^\/api\/backups\/([^/]+)\/restore$/;
const ASKING = "POST";
const OPENS_THE_RESTORE = /from its newest backup, in place/;
const RESTORE_NOW = "Restore now";
const VERIFIED = "verified";
const AT_WORK = "running";
const FINISHED = "ok";
const CANCELLED = "canceled";
const SOMETHING_ELSE = "neither at work, finished nor cancelled";
const SHOWN_AT_WORK = /closing this dialog does not stop it/;
const SHOWN_FINISHED = /Restore completed\./;
const SHOWN_CANCELLED = /Restore canceled/;
const NOT_OVER = ["", AT_WORK];
const STARTED_WITHIN = seconds(60);
const RESTORE_OVER_WITHIN = seconds(600);
const TRUTH_WITHIN = seconds(120);
const SNAPSHOT_VERIFIED_WITHIN = seconds(90);
const HISTORY_CAUGHT_UP_WITHIN = seconds(45);

const isRestoreRequest = (request) => request.method() === ASKING && RESTORE_REQUEST.test(new URL(request.url()).pathname);

// whatTheTabShows — the state of the restore as the tab's dialog words it.
async function whatTheTabShows(tab) {
  if (await tab.page.getByText(SHOWN_FINISHED).count()) return FINISHED;
  if (await tab.page.getByText(SHOWN_CANCELLED).count()) return CANCELLED;
  if (await tab.page.getByText(SHOWN_AT_WORK).count()) return AT_WORK;
  return SOMETHING_ELSE;
}

// startedFrom — the tab restores the container's newest backup; which backup and
// which run the server knows it by.
async function startedFrom(tab) {
  await tab.page.getByTitle(OPENS_THE_RESTORE).click();
  const asked = tab.page.waitForRequest(isRestoreRequest);
  await tab.page.getByRole("button", { name: RESTORE_NOW }).click();
  const request = await asked;
  const answer = await request.response();
  if (!answer || !answer.ok()) throw new JourneyIsVoid(`the restore was not accepted: ${answer ? answer.status() : "no answer"}`);
  await must("the tab showing the restore at work", STARTED_WITHIN, async () => (await whatTheTabShows(tab)) === AT_WORK);
  return {
    backup: RESTORE_REQUEST.exec(new URL(request.url()).pathname)[1],
    execution: request.postDataJSON().execution_id,
  };
}

async function recordOver(desk, run) {
  const record = await desk.server(`/api/restores/${run.backup}/status?execution=${run.execution}`);
  if (NOT_OVER.includes(record.outcome || "")) return null;
  return { outcome: record.outcome, message: record.message || "" };
}

// cutOffUntilItIsOver — the tab loses the server while its restore is at work, and
// gets it back only after the server has recorded how the restore ended.
async function cutOffUntilItIsOver(desk, tab, run, whileCutOff = async () => {}) {
  const streamsBefore = { ...tab.streams };
  await tab.cutOff();
  await whileCutOff();
  const server = await must("the server recording how the restore ended", RESTORE_OVER_WITHIN, () => recordOver(desk, run));
  const shownWhileCutOff = await whatTheTabShows(tab);
  const streamsWhileCutOff = { ...tab.streams };

  const back = Date.now();
  await tab.reconnect();
  const caughtUp = await within(TRUTH_WITHIN, async () => (await whatTheTabShows(tab)) !== AT_WORK);
  return {
    server,
    tab_while_cut_off: shownWhileCutOff,
    tab_once_back: await whatTheTabShows(tab),
    seconds_until_the_tab_caught_up: caughtUp ? secondsSince(back) : null,
    stream_requests: { before: streamsBefore, while_cut_off: streamsWhileCutOff, once_back: { ...tab.streams } },
  };
}

await walk(JOURNEY, async (desk) => {
  const restoring = await desk.openTabOverALink("restoring", CONTAINER_PAGE);
  const watching = await desk.openTab("watching", HISTORY_PAGE);

  const first = await startedFrom(restoring);
  desk.note("restore_that_finished", await cutOffUntilItIsOver(desk, restoring, first));

  // The newest backup is now the first restore's safety snapshot, which is what the
  // tab restores next: it is given time to verify, and the page is loaded afresh.
  await within(SNAPSHOT_VERIFIED_WITHIN, async () => (await backupsOfTheTarget(desk)).at(-1).verified === VERIFIED);
  await restoring.go(CONTAINER_PAGE);
  const second = await startedFrom(restoring);
  desk.note("restore_that_was_cancelled", await cutOffUntilItIsOver(desk, restoring, second, () => desk.askHarness(ASK_CANCEL_RESTORE, second.backup)));
  desk.note("history_at_the_end", await historyBesideTheServer(desk, [watching, restoring], HISTORY_CAUGHT_UP_WITHIN));
});
