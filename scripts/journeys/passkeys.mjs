// A passkey made and used in a browser, at the address it is bound to: the page's
// own buttons, the browser's own WebAuthn, and an authenticator the browser is given
// in place of a fingerprint reader. The journey then asks what that passkey is good
// for elsewhere: when the authenticator did not verify its user, at another port of
// the same name, at the server's bare address, and once it has been removed.
import { JourneyIsVoid, must, seconds, textOf, walk, within } from "./tabs.mjs";

const JOURNEY = "passkeys";
const BOUND_ADDRESS = process.env.JOURNEY_BASE;
const BARE_ADDRESS = process.env.JOURNEY_BARE_ADDRESS;
const PASSWORD = process.env.JOURNEY_PASSWORD;

const LOGIN_PAGE = "/login";
const SETTINGS_PAGE = "/settings";
const SECURITY_TAB = "Security";
const ADD_A_PASSKEY = "Add a passkey";
const SIGN_IN_WITH_A_PASSKEY = "Sign in with a passkey";
// The page puts the cursor in the field it asks for the password again in.
const PASSWORD_ASKED_AGAIN = 'input[type="password"]:focus';
const ADDED = /^Added /;
const PASSKEYS_ADDRESS = "/api/account/passkeys";
const WHO_IS_SIGNED_IN = "/api/me";
const BEGIN_ADDRESS = "/api/passkeys/login/begin";
const FINISH_ADDRESS = "/api/passkeys/login/finish";
const NOBODY = "";
const USER_NOT_VERIFIED = "discouraged";
// An authenticator built into the device, which keeps the passkey itself and checks
// who is using it: what a fingerprint reader or a device PIN is to the browser.
const AUTHENTICATOR = {
  protocol: "ctap2", transport: "internal", hasResidentKey: true, hasUserVerification: true,
  isUserVerified: true, automaticPresenceSimulation: true,
};
const ADDED_WITHIN = seconds(60);
const OFFERED_WITHIN = seconds(15);
const SIGNED_IN_WITHIN = seconds(45);
const REFUSED_WITHIN = seconds(45);
const REMOVED_WITHIN = seconds(30);

async function giveAnAuthenticator(page) {
  const browser = await page.context().newCDPSession(page);
  await browser.send("WebAuthn.enable");
  const { authenticatorId } = await browser.send("WebAuthn.addVirtualAuthenticator", { options: AUTHENTICATOR });
  return {
    verifiesItsUser: (does) => browser.send("WebAuthn.setUserVerified", { authenticatorId, isUserVerified: does }),
    passkeysHeld: async () => (await browser.send("WebAuthn.getCredentials", { authenticatorId })).credentials.length,
  };
}

// finishesSeen — every answer the tab got to a passkey sign-in it sent, in order.
function finishesSeen(page) {
  const seen = [];
  page.on("response", (response) => {
    if (new URL(response.url()).pathname === FINISH_ADDRESS) seen.push(response.status());
  });
  return seen;
}

const whoIsSignedIn = (page) => page.evaluate(async (address) => {
  const answer = await fetch(address, { cache: "no-store" });
  return answer.ok ? (await answer.json()).username : "";
}, WHO_IS_SIGNED_IN);

const passkeyButton = (page) => page.getByRole("button", { name: SIGN_IN_WITH_A_PASSKEY });
const isOffered = async (page) => (await passkeyButton(page).count()) > 0;
const whatThePageSaid = (page) => textOf(page.getByRole("alert"));
const namesTheServerLists = async (desk) => (await desk.server(PASSKEYS_ADDRESS)).passkeys.map((passkey) => passkey.name);

async function openTheSecurityTab(page) {
  await page.goto(BOUND_ADDRESS + SETTINGS_PAGE);
  await page.getByRole("tab", { name: SECURITY_TAB, exact: true }).click();
}

async function addsAPasskey(desk, page) {
  await openTheSecurityTab(page);
  await page.getByRole("button", { name: ADD_A_PASSKEY }).click();
  const asked = page.locator(PASSWORD_ASKED_AGAIN);
  const passwordAskedAgain = Boolean(await within(OFFERED_WITHIN, async () => (await asked.count()) === 1));
  if (!passwordAskedAgain) throw new JourneyIsVoid("the page never asked for the password again");
  await asked.fill(PASSWORD);
  await asked.press("Enter");
  const said = await within(ADDED_WITHIN, () => textOf(page.getByRole("status").filter({ hasText: ADDED })));
  return { password_asked_again: passwordAskedAgain, page_said: said || (await whatThePageSaid(page)), server_lists: await namesTheServerLists(desk) };
}

// signsInWithThePasskey — a browser that is not signed in, at the address the
// passkey is bound to, and the page's own button.
async function signsInWithThePasskey(desk, page) {
  await desk.context.clearCookies();
  await page.goto(BOUND_ADDRESS + LOGIN_PAGE);
  const offered = Boolean(await within(OFFERED_WITHIN, () => isOffered(page)));
  if (!offered) return { offered, signed_in_as: NOBODY, page_said: await whatThePageSaid(page) };
  await passkeyButton(page).click();
  await within(SIGNED_IN_WITHIN, async () => new URL(page.url()).pathname !== LOGIN_PAGE || (await whatThePageSaid(page)) !== "");
  return { offered, signed_in_as: await whoIsSignedIn(page), page_said: await whatThePageSaid(page) };
}

// isRefusedAtThePage — the same button, pressed when the sign-in is not to work.
async function isRefusedAtThePage(desk, page, finishes) {
  const sentBefore = finishes.length;
  await desk.context.clearCookies();
  await page.goto(BOUND_ADDRESS + LOGIN_PAGE);
  await must("the page offering a passkey", OFFERED_WITHIN, () => isOffered(page));
  await passkeyButton(page).click();
  const said = await within(REFUSED_WITHIN, () => whatThePageSaid(page));
  return { page_said: said || "", server_answered: finishes.slice(sentBefore), signed_in_as: await whoIsSignedIn(page) };
}

// A page that asks for a sign-in without verifying the user, which DockBack's own
// page never does: the server's request reaches the browser with that one word
// changed, as a page that had been tampered with would change it.
async function withoutVerifyingTheUser(page, steps) {
  const relax = async (route) => {
    const answer = await route.fetch();
    const begun = await answer.json();
    begun.options.userVerification = USER_NOT_VERIFIED;
    await route.fulfill({ response: answer, json: begun });
  };
  await page.route(`**${BEGIN_ADDRESS}`, relax);
  try {
    return await steps();
  } finally {
    await page.unroute(`**${BEGIN_ADDRESS}`, relax);
  }
}

// asksByHand — the sign-in ceremony done by the page's own script and not by its
// button, as any page at that address could do it: what the browser said, and what
// the server answered when the browser let it through.
const asksByHand = (page) => page.evaluate(async ({ begin, finish }) => {
  const decoded = (text) => {
    const base64 = text.replace(/-/g, "+").replace(/_/g, "/");
    return Uint8Array.from(atob(base64.padEnd(Math.ceil(base64.length / 4) * 4, "=")), (character) => character.charCodeAt(0));
  };
  const encoded = (buffer) => btoa(String.fromCharCode(...new Uint8Array(buffer))).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  const post = (address, body) => fetch(address, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) });
  const begunAnswer = await post(begin, {});
  if (!begunAnswer.ok) return { browser_said: "", server_answered: begunAnswer.status, origin_signed: "" };
  const begun = await begunAnswer.json();
  let credential;
  try {
    credential = await navigator.credentials.get({ publicKey: { ...begun.options, challenge: decoded(begun.options.challenge) } });
  } catch (refusal) {
    return { browser_said: refusal.name, server_answered: 0, origin_signed: "" };
  }
  const made = credential.response;
  const answer = await post(finish, {
    ceremony: begun.ceremony,
    credential: {
      id: credential.id, rawId: encoded(credential.rawId), type: credential.type, clientExtensionResults: {},
      response: {
        clientDataJSON: encoded(made.clientDataJSON), authenticatorData: encoded(made.authenticatorData),
        signature: encoded(made.signature), userHandle: made.userHandle ? encoded(made.userHandle) : undefined,
      },
    },
  });
  const origin = JSON.parse(new TextDecoder().decode(made.clientDataJSON)).origin;
  return { browser_said: "", server_answered: answer.status, origin_signed: origin };
}, { begin: BEGIN_ADDRESS, finish: FINISH_ADDRESS });

// elsewhere — a browser that is not signed in, at an address other than the one the
// passkey was made at, or at that one once the passkey is gone: whether the page
// offers it, and what comes of asking by hand.
async function elsewhere(desk, page, address) {
  await desk.context.clearCookies();
  await page.goto(address + LOGIN_PAGE);
  const offered = Boolean(await within(OFFERED_WITHIN, () => isOffered(page)));
  const byHand = await asksByHand(page);
  return { page_address: new URL(page.url()).origin, offered, ...byHand, signed_in_as: await whoIsSignedIn(page) };
}

// Removing a passkey asks for the password again, as adding one does: a session
// alone could otherwise strip the owner's passkeys.
async function removesThePasskey(desk, page, name) {
  await openTheSecurityTab(page);
  await page.getByRole("button", { name: `Remove ${name}`, exact: true }).click();
  const asked = page.locator(PASSWORD_ASKED_AGAIN);
  const passwordAskedAgain = Boolean(await within(OFFERED_WITHIN, async () => (await asked.count()) === 1));
  if (passwordAskedAgain) {
    await asked.fill(PASSWORD);
    await asked.press("Enter");
  }
  await within(REMOVED_WITHIN, async () => (await namesTheServerLists(desk)).length === 0);
  return { password_asked_again: passwordAskedAgain, server_lists: await namesTheServerLists(desk) };
}

await walk(JOURNEY, async (desk) => {
  // The tab's link is another port of the name the passkey is bound to.
  const tab = await desk.openTabOverALink("the-browser", LOGIN_PAGE);
  const page = tab.page;
  const otherPort = tab.origin;
  if (new URL(otherPort).hostname !== new URL(BOUND_ADDRESS).hostname) throw new JourneyIsVoid(`${otherPort} is not another port of ${BOUND_ADDRESS}`);
  const authenticator = await giveAnAuthenticator(page);
  const finishes = finishesSeen(page);

  const added = await addsAPasskey(desk, page);
  desk.note("added", added);
  if (added.server_lists.length !== 1) throw new JourneyIsVoid(`no passkey was added: the page said "${added.page_said}"`);
  desk.note("authenticator_holds_after_adding", await authenticator.passkeysHeld());
  desk.note("signed_in", await signsInWithThePasskey(desk, page));

  await authenticator.verifiesItsUser(false);
  desk.note("user_not_verified", await isRefusedAtThePage(desk, page, finishes));
  desk.note("user_not_verified_and_not_asked_for", await withoutVerifyingTheUser(page, () => isRefusedAtThePage(desk, page, finishes)));
  await authenticator.verifiesItsUser(true);
  desk.note("signed_in_again", await signsInWithThePasskey(desk, page));

  desk.note("at_another_port", await elsewhere(desk, page, otherPort));
  desk.note("at_the_bare_address", await elsewhere(desk, page, BARE_ADDRESS));

  desk.note("signed_in_before_removing", await signsInWithThePasskey(desk, page));
  desk.note("removed", await removesThePasskey(desk, page, added.server_lists[0]));
  desk.note("after_removing", await elsewhere(desk, page, BOUND_ADDRESS));
  desk.note("authenticator_holds_at_the_end", await authenticator.passkeysHeld());
});
