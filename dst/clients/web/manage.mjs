// What a person changes about a session besides its messages. See "User actions" in ../PROTOCOL.md.

import { enabled, find, findAll, labelOf } from "./page.mjs";
import { composerOf, openPane, PATIENCE, refused, taken } from "./reach.mjs";
import { beside } from "./screen.mjs";
import { requests, toastsOf } from "./view.mjs";

export const ACTIONS = { model, effort, approve: (page, wanted) => decide(page, wanted, "allow"), deny: (page, wanted) => decide(page, wanted, "reject"), goal };
export const IN_SESSION = Object.keys(ACTIONS);

// ---- the line under the composer ----

// A narrow page draws the line once the composer is touched.
async function setting(page, testid) {
  const shown = () => {
    const pane = openPane(page);
    return pane === null ? null : find(pane, `[data-testid=${testid}]`);
  };
  if (shown() === null && composerOf(page) !== null) await page.click(find(composerOf(page), "[role=textbox]"));
  return shown();
}

async function model(page, { model: wanted }) {
  if (openPane(page) === null) return refused("no session is open");
  const reason = await chooseModel(page, await setting(page, "model-switch-trigger"), wanted);
  return reason === null ? taken : refused(reason);
}

// Picks a model from the list that `trigger` opens, the first one when none is named. Answers with what is in the way,
// or null.
export async function chooseModel(page, trigger, wanted) {
  const { document: doc, realm } = page;
  if (trigger === null) return "no model control";
  if (!enabled(trigger)) return "the model cannot be changed";
  await page.click(trigger);
  // An option's id ends in the provider and the model's own name; the text has the name people read.
  const option = () => find(doc, "[role=option]", (el) => wanted === undefined || el.id.endsWith(`:${wanted}`) || el.id.endsWith(`/${wanted}`));
  if (!(await realm.until(() => option() !== null, PATIENCE))) {
    await page.click(trigger);
    return "the model is not offered";
  }
  await page.click(option());
  return null;
}

async function effort(page, { level }) {
  if (openPane(page) === null) return refused("no session is open");
  const line = await setting(page, "status-row-effort");
  const list = line === null ? null : find(line, "select");
  if (list === null) return refused("no effort control");
  return (await page.choose(list, level)) ? taken : refused(enabled(list) ? "the level is not offered" : "the effort cannot be changed");
}

// ---- permission requests ----

// `choice` names one of the request's own choices by its text. Without it the first that allows, or refuses, is meant.
async function decide(page, { id, choice }, verdict) {
  const pane = openPane(page);
  if (pane === null) return refused("no session is open");
  const request = requests(pane).find((r) => id === undefined || r.id === id);
  if (request === undefined) return refused("no such request waits");
  const wanted = request.choices.find((c) => (choice === undefined ? c.verdict === verdict : labelOf(c.el) === choice));
  if (wanted === undefined) return refused("the request does not offer it");
  if (!enabled(wanted.el)) return refused("the request takes no answer now");
  await page.click(wanted.el);
  return taken;
}

// ---- the goal ----

// Writes the goal in the Overview in place of what it says; an empty one clears it.
async function goal(page, { objective }) {
  if (openPane(page) === null) return refused("no session is open");
  const result = await beside(page, "overview about", () => writeGoal(page, objective.trim()));
  return result ?? refused("the Overview did not open");
}
async function writeGoal(page, objective) {
  const { document: doc, realm } = page;
  const group = () => find(doc, "[data-testid=session-details-goal]")?.closest("section") ?? null;
  const field = group() === null ? null : find(group(), "textarea");
  if (field === null) return refused("the goal cannot be changed");
  await page.click(field);
  // The conversation may end while somebody writes its goal, and takes the field along.
  const buttons = () => (group() === null ? [] : findAll(group(), "button"));
  const cancel = buttons().find((el) => labelOf(el) === "Cancel") ?? null;
  if (cancel === null) return refused(field.isConnected ? "the goal cannot be edited" : "the goal went away while somebody wrote it");
  let control = buttons().find((el) => labelOf(el) === "Clear") ?? null;
  if (objective !== "") {
    await page.type(field, objective);
    control = buttons().at(-1);
  }
  if (!field.isConnected) return refused("the goal went away while somebody wrote it");
  if (control === null || !enabled(control)) {
    await page.click(cancel);
    return refused(control === null ? "there is no goal to clear" : "that is the goal already");
  }
  const before = new Set(toastsOf(doc));
  await page.click(control);
  // The editor stays until the hub answers.
  await realm.until(() => group() === null || !cancel.isConnected || toastsOf(doc).some((el) => !before.has(el)), PATIENCE);
  return taken;
}
