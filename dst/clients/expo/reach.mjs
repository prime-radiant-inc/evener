// Where a person stands in the app, and the menus and sheets they reach from there.

import { button, enabled, find, findAll, labelOf, matches, modals, testId } from "./screen.mjs";
import { connection, isRow, projectOf, rowOf } from "./view.mjs";

// How long a person waits for a screen to become usable before giving up, in virtual time.
export const PATIENCE = 5000;
// How long they look at a project that unfolded for the sessions in it.
const LOOK = 1000;

export const taken = Object.freeze({ taken: true });
export const refused = (reason) => ({ taken: false, reason });
export const ended = (reason) => (reason === null ? taken : refused(reason));

export const refOf = (phone) => (phone.route?.name === "Conversation" || phone.route?.name === "Subagent" ? phone.route.params.ref : null);
export const session = (phone) => (refOf(phone) === null ? null : phone.screen);

// Backs out of whatever is in front until the Board shows. Whoever went back past it finds the saved hubs there.
export async function toBoard(phone) {
  for (let i = 0; phone.route !== null && phone.route.name !== "Sessions"; i++) {
    const hubs = phone.route.name === "Hubs" ? find(phone.screen, testId("group:saved-hubs")) : null;
    // Whoever leaves a form with something typed in it is asked about that, and wants to go on.
    if (/^Discard/.test(phone.device.dialogs.at(-1)?.title ?? "")) {
      await phone.choose(/^Discard/);
      continue;
    }
    if (i > 8 || (phone.route.name === "Hubs" && hubs === null)) return false;
    if (!(hubs === null ? await phone.back() : await phone.press(find(hubs, enabled)))) return false;
  }
  return true;
}

export async function open(phone, { session: ref }) {
  if (refOf(phone) === ref) return taken;
  if (!(await toBoard(phone))) return refused(`the session list cannot be reached from ${phone.route?.name}`);
  const row = () => (phone.screen === null ? null : find(phone.screen, (el) => isRow(el) && rowOf(el)?.row.ref === ref));
  if (row() !== null) await phone.press(row());
  else {
    // A session the Board does not show is opened the way an alert or a link to it does.
    if (phone.screen === null) return refused("the app is still loading");
    const { navigation } = phone.screen.props;
    const hubId = connection(phone.container)?.activeProfile?.id;
    if (hubId === undefined) return refused("no hub is chosen");
    navigation.navigate("Conversation", { hubId, ref, title: "" });
    await phone.settled();
  }
  return (await phone.until(() => refOf(phone) === ref, PATIENCE)) ? taken : refused("the session did not open");
}

// Goes back to the screen with this key.
export async function returnTo(phone, key) {
  for (let i = 0; phone.route !== null && phone.route.key !== key && i < 8; i++) if (!(await phone.back())) return;
}
// Opens the page about the open session for as long as `then` takes. Answers with what `then` does, or with what is in
// the way. With `stays` the page that `then` led to stays open.
export async function inInfo(phone, then, { stays = false } = {}) {
  if (session(phone) === null) return refused("no session is open");
  const { key } = phone.route;
  const chosen = await sessionMenu(phone, "Session info");
  if (!chosen.taken) return chosen;
  if (!(await phone.until(() => phone.route?.name === "SessionInfoSheet", PATIENCE))) return refused("the page about the session did not open");
  const result = await then();
  if (!stays || !result.taken) await returnTo(phone, key);
  return result;
}
// A row of a page, by its first words.
export const row = (phone, label) => find(phone.screen, (el) => el.type === "Pressable" && labelOf(el).split(",")[0] === label);
export async function pressRow(phone, label) {
  const el = row(phone, label);
  if (el === null) return refused("the session does not offer it");
  if (!enabled(el)) return refused("the control is disabled");
  await phone.press(el);
  return taken;
}

// Chooses an item of the menu of the open session.
export async function sessionMenu(phone, label) {
  if (!(await phone.press(button(session(phone), "Session actions")))) return refused("no session menu");
  const menu = modals(phone.container).at(-1) ?? null;
  return choose(phone, menu === null ? null : find(menu, (el) => el.type === "Pressable" && matches(labelOf(el).split(",")[0], label)));
}
// Chooses an item of a session's menu: the open one's own, which `ref` may leave out, or else that of its row on the Board.
export async function menuOf(phone, ref, label) {
  if (session(phone) !== null && (ref === undefined || refOf(phone) === ref)) return sessionMenu(phone, label);
  if (phone.route?.name !== "Sessions") return refused("the session list is not on screen");
  const line = await onBoard(phone, ref);
  if (line === null) return refused("the list does not show the session");
  if (!(await phone.press(line, "onLongPress"))) return refused("the row has no menu");
  return choose(phone, button(phone.screen, label));
}
// The row of a session on the Board. One that does not show is looked for in the projects, which stay unfolded.
async function onBoard(phone, ref) {
  const row = () => find(phone.screen, (el) => isRow(el) && rowOf(el)?.row.ref === ref);
  await showProjects(phone);
  for (const { key } of findAll(phone.screen, testId("project-row")).map(projectOf)) {
    if (row() !== null) break;
    const folded = find(phone.screen, (el) => testId("project-row")(el) && projectOf(el).key === key && isFolded(el));
    if (await phone.press(folded)) await phone.until(() => row() !== null, LOOK);
  }
  return row();
}
export const showProjects = (phone) => phone.press(find(phone.screen, (el) => testId("project-section-header")(el) && isFolded(el)));
const isFolded = (el) => el.props.accessibilityState?.expanded === false;
async function choose(phone, item) {
  if (item === null || !enabled(item)) {
    await phone.back();
    return refused(item === null ? "the menu does not offer it" : "the menu item is disabled");
  }
  await phone.press(item);
  return taken;
}
