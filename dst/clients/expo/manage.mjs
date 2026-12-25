// What a person changes about a session besides its messages. See "User actions" in ../PROTOCOL.md.

import { draft, send } from "./compose.mjs";
import { inInfo, PATIENCE, pressRow, refused, returnTo, row, session, taken } from "./reach.mjs";
import { button, enabled, find, findAll, labelOf, propsAbove } from "./screen.mjs";
import { requests } from "./view.mjs";

export const ACTIONS = {
  model,
  effort,
  approve: (phone, wanted) => decide(phone, wanted, "allow"),
  deny: (phone, wanted) => decide(phone, wanted, "reject"),
  goal,
  compact: (phone) => inInfo(phone, () => pressRow(phone, "Compact context")),
  rename,
};
export const IN_SESSION = Object.keys(ACTIONS);

// ---- the model and its effort ----

// Opens the page with both for as long as `then` takes, from the composer or, where that does not name the model, from the
// page about the session.
async function inModel(phone, then) {
  const screen = session(phone);
  if (screen === null) return refused("no session is open");
  const { key } = phone.route;
  const isOpen = () => phone.route?.name === "ModelSheet";
  const run = async () => {
    if (!(await phone.until(isOpen, PATIENCE))) return refused("the models did not open");
    const result = await then();
    // The page closes itself once the hub took a model, and says why when it did not.
    const settled = () => !isOpen() || find(phone.screen, (el) => el.props.accessibilityRole === "alert") !== null;
    if (result.closes) await phone.until(settled, PATIENCE);
    await returnTo(phone, key);
    return result.closes ? taken : result;
  };
  if (await phone.press(button(screen, /^Model: /))) return run();
  return inInfo(phone, async () => {
    const pressed = await pressRow(phone, "Model");
    return pressed.taken ? run() : pressed;
  });
}

const named = (wanted, { provider, model: id }) => wanted === `${provider}/${id}` || wanted === id;
export const modelRow = (screen, wanted) => find(screen, (el) => el.type === "Pressable" && propsAbove(el, (p) => p.entry?.model !== undefined && named(wanted, p.entry.model)) !== null);

function model(phone, { model: wanted }) {
  return inModel(phone, async () => {
    const option = () => (phone.screen === null ? null : modelRow(phone.screen, wanted));
    if (!(await phone.until(() => option() !== null, PATIENCE))) return refused("the model is not offered");
    if (!enabled(option())) return refused("the model cannot be changed");
    await phone.press(option());
    return { closes: true };
  });
}

function effort(phone, { level }) {
  return inModel(phone, async () => {
    const choices = findAll(phone.screen, (el) => el.props.accessibilityRole === "radio");
    const list = choices.length === 0 ? null : propsAbove(choices[0], (p) => Array.isArray(p.options) && typeof p.onChange === "function");
    if (list === null) return refused("no effort control");
    const option = choices[list.options.findIndex((o) => o.value === level)];
    if (option === undefined) return refused("the level is not offered");
    if (option.props.accessibilityState.checked) return taken;
    if (!enabled(option)) return refused("the effort cannot be changed");
    await phone.press(option);
    return taken;
  });
}

// ---- permission requests ----

// `choice` names one of the request's own choices by its text. Without it the first that allows, or refuses, is meant.
async function decide(phone, { id, choice }, verdict) {
  const screen = session(phone);
  if (screen === null) return refused("no session is open");
  const request = requests(screen).find((r) => id === undefined || r.id === id);
  if (request === undefined) return refused("no such request waits");
  if (request.offScreen) return refused("another request is in front");
  const wanted = request.choices.find((c) => (choice === undefined ? c.verdict === verdict : labelOf(c.el) === choice));
  if (wanted === undefined) return refused("the request does not offer it");
  if (!enabled(wanted.el)) return refused("the request takes no answer now");
  await phone.press(wanted.el);
  return taken;
}

// ---- the goal, and the name ----

// The page about the session clears a goal, and hands a new one to the composer to be written and sent there.
async function goal(phone, { objective }) {
  const text = objective.trim();
  if (text === "") {
    const result = await inInfo(phone, () => pressRow(phone, "Clear goal"));
    return result;
  }
  const { key } = phone.route ?? {};
  const asked = await inInfo(phone, async () => {
    const label = row(phone, "Edit goal") === null ? "Set a goal" : "Edit goal";
    return pressRow(phone, label);
  });
  if (!asked.taken) return asked;
  await phone.until(() => phone.route?.key === key, PATIENCE);
  if (phone.device.dialogs.length > 0) {
    await phone.choose("Cancel");
    return refused("a draft is in the way");
  }
  const result = await send(phone, { text: `/goal ${text}` });
  if (!result.taken) await draft(phone, { text: "" });
  return result;
}

function rename(phone, { session: ref, title }) {
  if (ref !== undefined && ref !== phone.route?.params?.ref) return refused("only the open session can be renamed");
  return inInfo(phone, async () => {
    const name = button(phone.screen, /, rename$/);
    if (name === null) return refused("the session cannot be renamed");
    if (!enabled(name)) return refused("Rename is disabled");
    await phone.press(name);
    const field = () => find(phone.screen, (el) => el.type === "TextInput" && el.props.accessibilityLabel === "Session name");
    if (!(await phone.type(field(), title))) return refused("no name field");
    const { input } = field().props;
    phone.device.event(() => input.props.onSubmitEditing?.({ nativeEvent: { text: title } }));
    // While the hub has not answered, the page stays; then it asks whether to give the name up.
    const { key } = phone.route;
    for (let i = 0; i < 12; i++) {
      await phone.until(() => field() === null || phone.route?.key !== key, PATIENCE);
      if (field() === null || phone.route?.key !== key) return taken;
      await phone.back();
    }
    return taken;
  });
}
