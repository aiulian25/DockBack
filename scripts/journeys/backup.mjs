// Two tabs and one container's backups: a run one tab asks for and the other only
// watches, an answer that never arrives and the same request made again, a run that
// fails and a run that is cancelled, each as the tabs show it.
import {
  BACKUP_PAGE, backupsOfTheTarget, historyBesideTheServer, must, newBackupsOver, offersABackup,
  runButton, seconds, showsItRunning, textOf, walk, within,
} from "./tabs.mjs";

const JOURNEY = "backup";
// What the harness is asked for. scripts/e2e.sh answers to the same names.
const ASK_FAILING_BACKUP = "the-next-backup-fails";
const ASK_SLOW_BACKUP = "the-next-backup-takes-a-while";
const ASK_CANCEL_BACKUP = "cancel-the-backup";

const BACKUP_REQUESTS = "**/api/backups";
const ASKING = "POST";
const CONSOLE_LINES = "div.font-mono.text-xs div.flex.gap-3";
const WHAT_THE_PAGE_SAID = "div.break-words.rounded.text-secondary, div.break-words.rounded.text-error";
const OFFERED_WITHIN = seconds(90);
const SHOWN_RUNNING_WITHIN = seconds(20);
const TOLD_WITHIN = seconds(30);
const RUN_OVER_WITHIN = seconds(300);
const HISTORY_CAUGHT_UP_WITHIN = seconds(45);

const bothOffer = async (tabs) => (await offersABackup(tabs[0])) && (await offersABackup(tabs[1]));

const bothOnTheBackupPage = async (tabs) => {
  for (const tab of tabs) await tab.go(BACKUP_PAGE);
  await must("both tabs offering a backup", OFFERED_WITHIN, () => bothOffer(tabs));
};

// toldSince — the notices a tab raised after the ones it had already raised, once
// one of them is about a backup.
async function toldSince(tab, already) {
  const told = (await tab.notices()).slice(already);
  return told.some((notice) => notice.includes("Backup of")) ? told : null;
}

// askedAndEnded — one tab asks for a backup; what the server recorded of it once it
// was over, and what the tab said about its end.
async function askedAndEnded(desk, asking, duringTheRun = async () => {}) {
  const earlier = await backupsOfTheTarget(desk);
  const already = (await asking.notices()).length;
  await runButton(asking).click();
  await duringTheRun(earlier);
  const made = await must("the run the tab asked for ending", RUN_OVER_WITHIN, () => newBackupsOver(desk, earlier));
  const told = await within(TOLD_WITHIN, () => toldSince(asking, already));
  return { server: made, told: told || (await asking.notices()).slice(already), page_said: await textOf(asking.page.locator(WHAT_THE_PAGE_SAID)) };
}

async function oneAsksAndOneWatches(desk, asking, watching) {
  const run = await askedAndEnded(desk, asking, async () => {
    desk.note("watching_tab_showed_it_running", Boolean(await within(SHOWN_RUNNING_WITHIN, () => showsItRunning(watching))));
  });
  desk.note("watching_tab_output_lines", await watching.page.locator(CONSOLE_LINES).count());
  desk.note("run_that_worked", run);
}

// anAnswerIsLost — the server starts the backup and the tab never hears of it; the
// tab then asks again, if its page still lets it.
async function anAnswerIsLost(desk, asking) {
  const earlier = await backupsOfTheTarget(desk);
  const answers = await asking.losesAnswersTo(ASKING, BACKUP_REQUESTS);
  await runButton(asking).click();
  await must("the server acting on the request whose answer is lost", OFFERED_WITHIN, () => answers.lost() === 1);
  desk.note("lost_answer_tab_said", await within(TOLD_WITHIN, () => textOf(asking.page.locator(WHAT_THE_PAGE_SAID))));
  await answers.arriveAgain();

  const couldAskAgain = await offersABackup(asking);
  desk.note("lost_answer_could_ask_again", couldAskAgain);
  if (couldAskAgain) await runButton(asking).click();
  desk.note("lost_answer_tab_showed_it_running", Boolean(await within(SHOWN_RUNNING_WITHIN, () => showsItRunning(asking))));
  desk.note("lost_answer_backups", await must("the lost answer's backup ending", RUN_OVER_WITHIN, () => newBackupsOver(desk, earlier)));
  desk.note("lost_answer_tab_was_told", await asking.notices());
}

async function aRunIsCancelled(desk, asking) {
  const run = await askedAndEnded(desk, asking, async (earlier) => {
    const known = new Set(earlier.map((backup) => backup.id));
    const running = await must("the run to cancel starting", OFFERED_WITHIN, async () =>
      (await backupsOfTheTarget(desk)).find((backup) => !known.has(backup.id)));
    await desk.askHarness(ASK_CANCEL_BACKUP, running.id);
  });
  desk.note("run_that_was_cancelled", run);
}

await walk(JOURNEY, async (desk) => {
  const asking = await desk.openTab("asking", BACKUP_PAGE);
  const watching = await desk.openTab("watching", BACKUP_PAGE);
  const tabs = [asking, watching];
  await must("both tabs offering a backup", OFFERED_WITHIN, () => bothOffer(tabs));

  await oneAsksAndOneWatches(desk, asking, watching);
  await must("both tabs offering a backup again", OFFERED_WITHIN, () => bothOffer(tabs));
  await anAnswerIsLost(desk, asking);
  desk.note("history_after_the_runs_that_worked", await historyBesideTheServer(desk, tabs, HISTORY_CAUGHT_UP_WITHIN));

  await desk.askHarness(ASK_FAILING_BACKUP);
  await bothOnTheBackupPage(tabs);
  desk.note("run_that_failed", await askedAndEnded(desk, asking));

  await desk.askHarness(ASK_SLOW_BACKUP);
  await must("the tab offering a backup after the failed one", OFFERED_WITHIN, () => offersABackup(asking));
  await aRunIsCancelled(desk, asking);
  desk.note("history_at_the_end", await historyBesideTheServer(desk, tabs, HISTORY_CAUGHT_UP_WITHIN));
});
