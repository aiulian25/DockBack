// Two tabs on Settings → Schedules: a save whose answer never arrives and is made
// again, one schedule edited in both tabs and what the tab that had not seen the
// other's change is told, a "Backup Now" whose answer never arrives and is asked for
// again, what the page says about when the schedule next runs when the browser's
// zone is not the server's, what the Backups page lists as waiting while one of the
// schedule's backups waits behind another, and what becomes of such a backup when
// the tab cancels it from that list.
import {
  BACKUP_PAGE, TARGET, backupsOfTheTarget, historyBesideTheServer, isOver, must, offersABackup, runButton, seconds,
  textOf, walk, within,
} from "./tabs.mjs";

const JOURNEY = "schedules";
const BROWSER_ZONE = process.env.JOURNEY_BROWSER_ZONE;
// What the harness is asked for. scripts/e2e.sh answers to the same names.
const ASK_ONE_SCHEDULE = "keep-one-schedule";
const ASK_SLOW_BACKUPS = "backups-take-a-while";
const ASK_LONG_BACKUPS = "backups-take-longer";

const SCHEDULES_PAGE = "/settings#schedule";
const SCHEDULES_ADDRESS = "/api/schedules";
const BACKUPS_PAGE = "/backups";
const WAITING_LIST_ADDRESS = "/api/backups/queue";
const WAITING_CARD = "Backups waiting to start";
const ASK_TO_CANCEL = /^Cancel the backup of /;
const CANCEL_IT = "Cancel backup";
const AUDIT_ADDRESS = "/api/audit";
const CANCEL_AUDITED_AS = "backup.cancel";
const SAVE_REQUESTS = "**/api/schedules";
const RUN_REQUESTS = "**/api/schedules/*/run";
const ASKING = "POST";
const SCHEDULE_NAME = "Nightly";
const NAME_FROM_THE_SECOND_TAB = "Nightly, renamed";
const FIRST_TIME = process.env.JOURNEY_FIRST_TIME;
const TIME_FROM_THE_FIRST_TAB = process.env.JOURNEY_LATER_TIME;
const NAME_FIELD = "Schedule name";
const FREQUENCY_FIELD = "select";
const DAILY = "daily";
const TIME_FIELD = 'input[type="time"]';
const ADD = "Add schedule";
const SAVE = "Save changes";
const UNSAVED = "You have unsaved changes";
const SAVE_FAILED = "span.text-sm.text-error";
const PICK_CONTAINERS = /specific/;
const RUN_NOW = /Backup Now/;
const RUN_SAID = "div.mt-3.rounded.text-secondary";
const RUN_STARTED = /started for/;
const NEXT_RUN = /Next run:/;
const SCHEDULES_CARD = "#schedule";
const ZONE_WORDS = /\b(UTC|GMT|time ?zone|server('s)? (time|clock)|local time)\b/gi;
const PAGE_WITHIN = seconds(60);
const SAVED_WITHIN = seconds(30);
const TOLD_WITHIN = seconds(30);
// A schedule's backups start within its jitter, which is 30 seconds unless it was
// set to something else.
const RUN_AT_WORK_WITHIN = seconds(90);
const RUNS_OVER_WITHIN = seconds(400);
const QUIET_FOR = seconds(20);
const HISTORY_CAUGHT_UP_WITHIN = seconds(45);
const OFFERED_WITHIN = seconds(60);
const WAITING_WITHIN = seconds(30);
const WAITING_LISTED_WITHIN = seconds(30);
// The backup that waits starts once the one before it is over, which the harness
// has made take a while.
const WAITING_STARTED_WITHIN = seconds(180);

const cards = (tab) => tab.page.locator("div.rounded-lg.border.p-4").filter({ has: tab.page.getByPlaceholder(NAME_FIELD) });
const card = (tab) => cards(tab).first();
const isUnsaved = async (tab) => (await tab.page.getByText(UNSAVED).count()) > 0;
const heldByTheServer = (desk) => desk.server(SCHEDULES_ADDRESS);

async function onTheSchedulesPage(tab) {
  await tab.go(SCHEDULES_PAGE);
  await must(`the tab "${tab.name}" showing the schedules`, PAGE_WITHIN, () => tab.page.getByRole("button", { name: ADD }).count());
}

async function namesListed(tab) {
  const names = [];
  for (const field of await tab.page.getByPlaceholder(NAME_FIELD).all()) names.push(await field.inputValue());
  return names.sort();
}

const asShown = async (tab) => ({
  name: await card(tab).getByPlaceholder(NAME_FIELD).inputValue(),
  time: await card(tab).locator(TIME_FIELD).inputValue(),
});

async function save(tab) {
  await tab.page.getByRole("button", { name: SAVE }).click();
  await must(`the tab "${tab.name}" saving`, SAVED_WITHIN, async () => !(await isUnsaved(tab)));
}

// aSaveIsLost — the first tab drafts a schedule; the server stores it and the tab
// never hears of it; the tab then saves again.
async function aSaveIsLost(desk, tab) {
  await tab.page.getByRole("button", { name: ADD }).click();
  await card(tab).getByPlaceholder(NAME_FIELD).fill(SCHEDULE_NAME);
  await card(tab).locator(FREQUENCY_FIELD).first().selectOption(DAILY);
  await card(tab).locator(TIME_FIELD).fill(FIRST_TIME);
  await card(tab).getByRole("button", { name: PICK_CONTAINERS }).click();
  await card(tab).locator("label").filter({ hasText: TARGET }).locator('input[type="checkbox"]').check();

  const answers = await tab.losesAnswersTo(ASKING, SAVE_REQUESTS);
  await tab.page.getByRole("button", { name: SAVE }).click();
  await must("the server storing the schedule whose answer is lost", SAVED_WITHIN, () => answers.lost() === 1);
  desk.note("lost_save_tab_said", await within(TOLD_WITHIN, () => textOf(tab.page.locator(SAVE_FAILED))));
  await answers.arriveAgain();

  await save(tab);
  const held = await heldByTheServer(desk);
  desk.note("after_saving_again", { server: held.map((schedule) => schedule.name).sort(), tab: await namesListed(tab) });
}

// saidSince — the notices a tab raised after the ones it had already raised.
async function saidSince(tab, already) {
  const said = (await tab.notices()).slice(already);
  return said.length > 0 ? said : null;
}

// oneScheduleInTwoTabs — both tabs read the schedule; the first moves its time and
// saves; the second, which has not seen that, renames it and saves. What the second
// tab then says and shows is written down beside what the server holds, and the
// operator makes the change again if the tab no longer shows it.
async function oneScheduleInTwoTabs(desk, first, second) {
  await onTheSchedulesPage(first);
  await onTheSchedulesPage(second);
  await card(first).locator(TIME_FIELD).fill(TIME_FROM_THE_FIRST_TAB);
  await save(first);
  const already = (await second.notices()).length;
  await card(second).getByPlaceholder(NAME_FIELD).fill(NAME_FROM_THE_SECOND_TAB);
  await save(second);

  const [afterTheUnseenChange] = await heldByTheServer(desk);
  desk.note("after_a_save_that_had_not_seen_the_change", {
    server: { name: afterTheUnseenChange.name, time: afterTheUnseenChange.time },
    second_tab: await asShown(second),
    second_tab_said: (await within(TOLD_WITHIN, () => saidSince(second, already))) || [],
    time_saved_by_the_first_tab: TIME_FROM_THE_FIRST_TAB,
  });
  if ((await asShown(second)).name !== NAME_FROM_THE_SECOND_TAB) {
    await card(second).getByPlaceholder(NAME_FIELD).fill(NAME_FROM_THE_SECOND_TAB);
    await save(second);
  }

  const [held] = await heldByTheServer(desk);
  desk.note("after_both_tabs_saved", {
    server: { name: held.name, time: held.time },
    first_tab: await asShown(first),
    second_tab: await asShown(second),
    asked_for: { name: NAME_FROM_THE_SECOND_TAB, time: TIME_FROM_THE_FIRST_TAB },
  });
}

async function whenItNextRuns(desk, tab) {
  await onTheSchedulesPage(tab);
  const [held] = await heldByTheServer(desk);
  desk.note("next_run", {
    server: held.next_run,
    time_field: (await asShown(tab)).time,
    tab: await textOf(card(tab).getByText(NEXT_RUN)),
    as_this_browser_writes_that_instant: await tab.page.evaluate((instant) => new Date(instant * 1000).toLocaleString(), held.next_run),
    browser_zone: BROWSER_ZONE,
    words_about_a_zone_on_the_page: (await textOf(tab.page.locator(SCHEDULES_CARD))).match(ZONE_WORDS) || [],
  });
}

// quietWatch — a probe that is true once no backup of the container has run, and none has been
// added, for a while: a run that waited behind another has had time to start.
function quietWatch(desk) {
  const seen = { count: -1, at: Date.now() };
  return async () => {
    const backups = await backupsOfTheTarget(desk);
    const changed = backups.length !== seen.count || !backups.every(isOver);
    if (changed) Object.assign(seen, { count: backups.length, at: Date.now() });
    return Date.now() - seen.at >= QUIET_FOR ? backups : null;
  };
}

// aRunNowIsLost — the tab asks for the schedule's backups now; the server queues
// them and the tab never hears of it; the tab then asks again.
async function aRunNowIsLost(desk, asking, watching) {
  const earlier = await backupsOfTheTarget(desk);
  const answers = await asking.losesAnswersTo(ASKING, RUN_REQUESTS);
  await card(asking).getByRole("button", { name: RUN_NOW }).click();
  await must("the server queueing the run whose answer is lost", SAVED_WITHIN, () => answers.lost() === 1);
  const lostSaid = await within(TOLD_WITHIN, () => textOf(asking.page.locator(RUN_SAID)));
  await answers.arriveAgain();

  await card(asking).getByRole("button", { name: RUN_NOW }).click();
  const againSaid = await within(TOLD_WITHIN, async () => {
    const said = await textOf(asking.page.locator(RUN_SAID));
    return RUN_STARTED.test(said) ? said : null;
  });
  await must("a backup the schedule was asked for being at work", RUN_AT_WORK_WITHIN, async () => !(await backupsOfTheTarget(desk)).every(isOver));
  const whileOneRuns = await historyBesideTheServer(desk, [watching], HISTORY_CAUGHT_UP_WITHIN);
  const afterwards = await must("the runs asked for ending", RUNS_OVER_WITHIN, quietWatch(desk));
  desk.note("history_while_the_first_ran", whileOneRuns);
  desk.note("run_now_asked_twice", {
    tab_said_when_the_answer_was_lost: lostSaid,
    tab_said_when_asked_again: againSaid,
    backups_made: afterwards.length - earlier.length,
  });
}

const waitingCard = (tab) => tab.page.getByLabel(WAITING_CARD);

// waitingOnTheServer — the backups the server lists as queued and not started.
async function waitingOnTheServer(desk) {
  const listed = await desk.server(WAITING_LIST_ADDRESS);
  return listed.waiting.map((backup) => ({ target: backup.target, schedule: backup.schedule_name || "" }));
}

// waitingBesideTheServer — what the tab's Backups page lists as waiting, beside what
// the server lists at that moment. The tab is given time to say what is expected;
// what the two said when it did, or when that time was over, is what is written down.
async function waitingBesideTheServer(desk, tab, expected) {
  let seen;
  await within(WAITING_LISTED_WITHIN, async () => {
    seen = { server: await waitingOnTheServer(desk), tab: await textOf(waitingCard(tab)) };
    return expected(seen);
  });
  return seen;
}

const oneIsListed = (seen) => seen.server.length === 1 && seen.tab !== "";
const noneIsListed = (seen) => seen.server.length === 0 && seen.tab === "";

// oneWaitsBehindAnother — a backup asked for by hand is at work when the schedule is
// asked for its backups: the schedule's backup of the same container waits until the
// first is over.
async function oneWaitsBehindAnother(desk, byHand, scheduled) {
  await byHand.go(BACKUP_PAGE);
  await must("the tab offering a backup by hand", OFFERED_WITHIN, () => offersABackup(byHand));
  await runButton(byHand).click();
  await must("the backup asked for by hand being at work", RUN_AT_WORK_WITHIN, async () => !(await backupsOfTheTarget(desk)).every(isOver));
  await card(scheduled).getByRole("button", { name: RUN_NOW }).click();
  await must("the schedule's backup waiting behind it", WAITING_WITHIN, async () => (await waitingOnTheServer(desk)).length === 1);
}

// aWaitingBackupIsLeftToStart — the tab that asked by hand opens the Backups page
// while the schedule's backup waits, and is left on it while that backup starts.
async function aWaitingBackupIsLeftToStart(desk, byHand, scheduled) {
  await oneWaitsBehindAnother(desk, byHand, scheduled);
  await byHand.go(BACKUPS_PAGE);
  desk.note("while_a_backup_waited", await waitingBesideTheServer(desk, byHand, oneIsListed));
  await byHand.picture("while-a-backup-waited");
  await must("the backup that waited starting", WAITING_STARTED_WITHIN, async () => (await waitingOnTheServer(desk)).length === 0);
  desk.note("once_the_waiting_backup_had_started", await waitingBesideTheServer(desk, byHand, noneIsListed));
  await must("the runs asked for ending", RUNS_OVER_WITHIN, quietWatch(desk));
}

// cancelsAudited — what the audit trail says of each backup that was cancelled.
async function cancelsAudited(desk) {
  const entries = await desk.server(AUDIT_ADDRESS);
  return entries.filter((entry) => entry.action === CANCEL_AUDITED_AS).map((entry) => entry.detail);
}

// aWaitingBackupIsCancelled — the tab that asked by hand opens the Backups page while
// the schedule's backup waits, and cancels that backup from the list. What the tab
// then says and lists is written down beside what the server lists and has audited,
// with how many backups were made in the end. Those are told by their ids: a backup
// that is kept can have an older one pruned, and the count is then what it was.
async function aWaitingBackupIsCancelled(desk, byHand, scheduled) {
  const earlier = new Set((await backupsOfTheTarget(desk)).map((backup) => backup.id));
  await oneWaitsBehindAnother(desk, byHand, scheduled);
  await byHand.go(BACKUPS_PAGE);
  const already = (await byHand.notices()).length;
  await waitingCard(byHand).getByRole("button", { name: ASK_TO_CANCEL }).click();
  await byHand.picture("asked-to-cancel-a-waiting-backup");
  await waitingCard(byHand).getByRole("button", { name: CANCEL_IT, exact: true }).click();
  const listed = await waitingBesideTheServer(desk, byHand, noneIsListed);
  const said = (await within(TOLD_WITHIN, () => saidSince(byHand, already))) || [];
  const afterwards = await must("the backup asked for by hand ending", RUNS_OVER_WITHIN, quietWatch(desk));
  desk.note("a_waiting_backup_was_cancelled", {
    ...listed,
    tab_said: said,
    audited_as: await cancelsAudited(desk),
    backups_made: afterwards.filter((backup) => !earlier.has(backup.id)).length,
  });
}

await walk(JOURNEY, async (desk) => {
  const first = await desk.openTab("first", SCHEDULES_PAGE);
  const second = await desk.openTab("second", SCHEDULES_PAGE);
  await must("the first tab showing the schedules", PAGE_WITHIN, () => first.page.getByRole("button", { name: ADD }).count());

  await aSaveIsLost(desk, first);
  await desk.askHarness(ASK_ONE_SCHEDULE);
  await oneScheduleInTwoTabs(desk, first, second);
  await whenItNextRuns(desk, second);

  await desk.askHarness(ASK_SLOW_BACKUPS);
  await aRunNowIsLost(desk, second, first);
  await desk.askHarness(ASK_LONG_BACKUPS);
  await aWaitingBackupIsLeftToStart(desk, first, second);
  await aWaitingBackupIsCancelled(desk, first, second);
  desk.note("history_at_the_end", await historyBesideTheServer(desk, [first, second], HISTORY_CAUGHT_UP_WITHIN));
}, BROWSER_ZONE);
