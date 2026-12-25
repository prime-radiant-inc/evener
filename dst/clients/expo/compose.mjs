// Writing in the composer of the open session, and sending from it.

import { button, enabled, find, findAll, modals, testId, textOf } from "./screen.mjs";
import { refused, session, taken } from "./reach.mjs";
import { composerOf } from "./view.mjs";

const field = (screen) => (screen === null ? null : find(screen, testId("composer-message")));

async function compose(phone, text, images) {
  const screen = session(phone);
  if (screen === null) return "no session is open";
  if (modals(phone.container).length > 0) return "a menu covers the composer";
  if (field(screen) === null) return "no composer";
  if (images !== undefined && images.length > 0) {
    // The text goes in beside the pictures' marks, so what it takes the place of goes first.
    if (text !== undefined && field(screen).props.value !== "" && !(await phone.type(field(screen), ""))) return "the composer is read-only";
    if (!(await phone.press(button(screen, "Add")))) return "no attachment control";
    phone.device.photos = images;
    if (!(await phone.choose("Photo library"))) return "the photo library is not offered";
    await phone.settled();
  }
  if (text !== undefined && !(await phone.type(field(session(phone)), text, { append: images?.length > 0 }))) return "the composer is read-only";
  return null;
}

export async function draft(phone, { text, images }) {
  const reason = await compose(phone, text, images);
  return reason === null ? taken : refused(reason);
}

export async function send(phone, { text, images }) {
  const reason = await compose(phone, text, images);
  if (reason !== null) return refused(reason);
  const { slot, stopping } = composerOf(session(phone));
  if (slot === null || stopping) return refused("no Send control");
  if (!enabled(slot)) return refused("Send is disabled");
  const before = new Set(complaints(phone));
  const pressed = field(session(phone)).props.value;
  await phone.press(slot);
  // The app may decline the press itself: it says why and leaves the text where it was.
  const why = complaints(phone).find((text) => !before.has(text));
  if (why !== undefined && pressed !== "" && field(session(phone))?.props.value === pressed) return refused(why);
  return taken;
}

const complaints = (phone) => [
  ...findAll(phone.screen, (el) => el.props.accessibilityRole === "alert").map(textOf),
  ...phone.device.dialogs.map((d) => d.title),
];
