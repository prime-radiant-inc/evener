// What a person does with sessions as a whole, and with the turns they consist of. See "User actions" in ../PROTOCOL.md.

import { send } from "./compose.mjs";
import { ended, inInfo, menuOf, open, PATIENCE, pressRow, refOf, refused, returnTo, session, showProjects, taken } from "./reach.mjs";
import { button, enabled, find, findAll, labelOf, propsAbove, testId } from "./screen.mjs";
import { visit } from "./survey.mjs";
import { composerOf, projectOf, transcript } from "./view.mjs";

const inSession = { fork, "retry-turn": retryTurn, "stop-job": async () => refused("the app has no control for it"), "stop-helper": stopHelper };
export const IN_SESSION = Object.keys(inSession);
export const ACTIONS = { ...inSession, archive, end, delete: remove, pin, unpin, favorite };

const messages = (phone) => (session(phone) === null ? null : transcript(session(phone)));
const keyOf = (item) => item.transcriptKey ?? item.id;

// ---- another session from a message ----

// Forks from the message with this key, the last one without a key. The new session opens with the message as its
// draft; `text` is sent there in its place. An earlier fork whose outcome the app does not know keeps it from asking
// for another, unless `again` says to.
async function fork(phone, { key, text, again = false }) {
  if (session(phone) === null) return refused("no session is open");
  const [home, from] = [phone.route.key, refOf(phone)];
  if (key === undefined) {
    const chosen = await inInfo(phone, () => pressRow(phone, "Fork from latest"), { stays: true });
    if (!chosen.taken) return chosen;
  } else {
    const message = find(messages(phone), (el) => el.type === "Pressable" && el.props.onLongPress !== undefined && propsAbove(el, (p) => p.item?.kind === "user" && keyOf(p.item) === key) !== null);
    if (message === null) return refused("no such message");
    await phone.press(message, "onLongPress");
    if (!(await phone.choose("Fork from here"))) {
      await phone.back();
      return refused("the message does not offer it");
    }
  }
  const isOpen = () => phone.route?.name === "Fork";
  if (!(await phone.until(isOpen, PATIENCE))) return refused("the page about the fork did not open");
  const reason = await confirmFork(phone, again);
  const child = () => refOf(phone) !== null && refOf(phone) !== from;
  if (reason === null && (await phone.until(child, PATIENCE))) return text === undefined ? taken : sendThere(phone, text);
  await returnTo(phone, home);
  return refused(reason ?? "the new session did not open");
}
async function confirmFork(phone, again) {
  const control = (label) => button(phone.screen, label);
  const usable = (label) => control(label) !== null && enabled(control(label));
  await phone.until(() => usable("Create fork") || usable("Open fork") || usable("Allow another fork"), PATIENCE);
  if (usable("Open fork")) await phone.press(control("Open fork"));
  else {
    if (usable("Allow another fork")) {
      if (!again) return "an earlier fork may already exist";
      await phone.press(control("Allow another fork"));
      await phone.choose("Allow another fork");
      await phone.until(() => usable("Create fork"), PATIENCE);
    }
    if (!usable("Create fork")) return "the app does not offer it now";
    await phone.press(control("Create fork"));
  }
  return null;
}
async function sendThere(phone, text) {
  // The draft can be sent once the session has loaded.
  const ready = () => {
    const { slot, stopping } = composerOf(phone.screen);
    return slot !== null && !stopping && enabled(slot);
  };
  if (!(await phone.until(ready, PATIENCE))) return refused("the new session takes no message now");
  return send(phone, { text });
}

// ---- a failed answer ----

// The last turn's failure offers to go on with the turn.
async function retryTurn(phone, { key }) {
  if (session(phone) === null) return refused("no session is open");
  const rowOf = (el) => propsAbove(el, (p) => typeof p.onAction === "function" && p.action);
  const control = findAll(messages(phone), (el) => el.type === "Pressable" && rowOf(el) !== null).find((el) => key === undefined || propsAbove(el, (p) => p.item?.kind !== undefined && keyOf(p.item) === key) !== null);
  if (control === undefined) return refused("no failure offers it");
  if (rowOf(control).action.kind !== "retry") return refused("the failure asks for something else");
  if (!enabled(control)) return refused("the control is disabled");
  await phone.press(control);
  return taken;
}

// ---- a helper ----

// Stops the helper with this ref, the first that runs without one, from its own page behind the list of them.
async function stopHelper(phone, { helper }) {
  if (session(phone) === null) return refused("no session is open");
  const home = phone.route.key;
  const reason = await visit(phone, "overview agents");
  if (reason !== null) return refused(reason);
  const rowOf = (el) => propsAbove(el, (p) => p.row?.kind === "subagent" && typeof p.onOpen === "function")?.row;
  const row = () => findAll(phone.screen, (el) => el.type === "Pressable" && rowOf(el) !== undefined).find((el) => (helper === undefined ? rowOf(el).active : rowOf(el).ref === helper)) ?? null;
  await phone.until(() => row() !== null, PATIENCE);
  const result = row() === null ? refused("no such helper runs") : ((await phone.press(row())), await stopHere(phone));
  await returnTo(phone, home);
  return result;
}
async function stopHere(phone) {
  const direct = () => button(phone.screen, "Stop subagent");
  const asked = () => button(phone.screen, "Ask coordinator to stop it");
  if (!(await phone.until(() => direct() !== null || asked() !== null, PATIENCE))) return refused("the helper offers no Stop");
  if (direct() !== null) {
    await phone.press(direct());
    await phone.choose("Stop");
    await phone.until(() => direct() === null, PATIENCE);
    return taken;
  }
  await phone.press(asked());
  const send = () => (phone.route?.name === "StopSubagentSheet" ? button(phone.screen, "Send stop request") : null);
  if (!(await phone.until(() => send() !== null && enabled(send()), PATIENCE))) return refused("the coordinator takes no message now");
  await phone.press(send());
  return ended((await phone.until(() => phone.route?.name !== "StopSubagentSheet", PATIENCE)) ? null : "the message was not sent");
}

// ---- where a session is listed, and how it goes ----
// Each acts on the open session, or on one the Board shows.

function archive(phone, { session }) {
  return menuOf(phone, session, /^(Archive|Unarchive)$/);
}
async function end(phone, { session }) {
  const chosen = await menuOf(phone, session, "Shut down");
  if (chosen.taken) await phone.choose("Shut down");
  return chosen;
}

// Deletes a session that has ended, from the page behind its Session info. The app goes to the Board once it is gone.
async function remove(phone, { session: ref }) {
  const home = phone.route?.key;
  if (ref !== undefined) {
    const opened = await open(phone, { session: ref });
    if (!opened.taken) return opened;
    const menu = () => (session(phone) === null ? null : button(session(phone), "Session actions"));
    await phone.until(() => menu() !== null && enabled(menu()), PATIENCE);
  }
  const chosen = await inInfo(phone, () => pressRow(phone, "Delete"), { stays: true });
  const control = () => (phone.route?.name === "SessionDeletion" ? button(phone.screen, "Delete saved session") : null);
  const usable = () => control() !== null && enabled(control());
  let result = chosen;
  if (chosen.taken && !(await phone.until(usable, PATIENCE))) result = refused("the app does not offer it now");
  if (result.taken) {
    await phone.press(control());
    await phone.choose("Delete saved session");
    if (await phone.until(() => phone.route?.name !== "SessionDeletion", PATIENCE)) return taken;
  }
  await returnTo(phone, home);
  return result;
}

// Pins the session in the category with this name, a new one if none has it.
function pin(phone, { session, section }) {
  return onPinPage(phone, session, async () => {
    const categoryOf = (el) => propsAbove(el, (p) => p.section === "pin-categories") !== null && labelOf(el).replace(/ · \d+ sessions?$/, "") === section;
    const known = find(phone.screen, (el) => el.type === "Pressable" && categoryOf(el));
    if (known !== null) await phone.press(known);
    else {
      await phone.press(button(phone.screen, "Create a new category"));
      const field = find(phone.screen, (el) => el.type === "TextInput" && enabledField(el));
      if (field === null || !(await phone.type(field, section))) return refused("no name field");
    }
    return pressRow(phone, known === null ? "Create and pin" : "Pin to category");
  });
}
function unpin(phone, { session }) {
  return onPinPage(phone, session, () => pressRow(phone, "Unpin"));
}
const enabledField = (el) => el.props.editable !== false;
// The page about a session's pin, which stays open after a change, and says when it knows the outcome.
async function onPinPage(phone, ref, then) {
  const home = phone.route?.key;
  const chosen = await menuOf(phone, ref, "Pin to category\u2026");
  if (!chosen.taken) return chosen;
  const ready = () => {
    const create = phone.route?.name === "PinAssignment" ? button(phone.screen, "Create a new category") : null;
    return create !== null && enabled(create);
  };
  const result = (await phone.until(ready, PATIENCE)) ? await then() : refused("the app takes no change of the pin now");
  if (result.taken) await phone.until(ready, PATIENCE);
  await returnTo(phone, home);
  return result;
}

// Keeps a project at the top of the Board, or no longer.
async function favorite(phone, { project, on = true }) {
  if (phone.route?.name !== "Sessions") return refused("the session list is not on screen");
  const row = () => find(phone.screen, (el) => testId("project-row")(el) && projectOf(el)?.key === project);
  await showProjects(phone);
  if (row() === null) return refused("the list does not show the project");
  if (!(await phone.press(row(), "onLongPress"))) return refused("the project has no menu");
  if (await phone.choose(on ? "Pin to top" : "Unpin")) return taken;
  await phone.choose("Cancel");
  return refused("the menu does not offer it");
}
