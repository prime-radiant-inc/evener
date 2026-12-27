// Writing in the composer of the open session, or of the one in the pane `at` answers with, and sending from it.

import { editorText, enabled, find } from "./page.mjs";
import { composerIn, ended, openPane, refused, taken } from "./reach.mjs";
import { toastsOf } from "./view.mjs";

async function compose(page, text, images, at) {
  const form = composerIn(at());
  if (form === null) return at() === null ? "no session is open" : "no composer";
  const editor = find(form, "[role=textbox]");
  if (editor === null) return "the composer is hidden";
  if (images !== undefined && images.length > 0) {
    const input = form.querySelector("input[type=file]");
    if (input === null) return "no attachment control";
    // What stood there is replaced: a picture puts its marker beside it.
    if (text !== undefined && !(await page.type(editor, ""))) return "the composer is read-only";
    await page.files(input, images);
  }
  if (text !== undefined) {
    // Attachment markers live in the text; typing goes after them, as with a real caret.
    const ok = images?.length > 0 ? await page.append(editor, text) : await page.type(editor, text);
    if (!ok) return "the composer is read-only";
  }
  return null;
}

export async function draft(page, { text, images }) {
  return ended(await compose(page, text, images, () => openPane(page)));
}

export async function send(page, { text, images, mode = "auto" }, at = () => openPane(page)) {
  const reason = await compose(page, text, images, at);
  if (reason !== null) return refused(reason);
  const form = composerIn(at());
  if (form === null) return refused("the composer closed");
  const control = find(form, mode === "steer" ? "[data-testid=composer-steer]" : "[data-testid=composer-submit]");
  if (control === null) return refused(`no ${mode === "steer" ? "Steer" : "Send"} control`);
  if (!enabled(control)) return refused("the control is disabled");
  const before = new Set(toastsOf(page.document));
  const pressed = editorText(find(form, "[role=textbox]"));
  await page.click(control);
  // The app may decline the press itself: it says why and leaves the text where it was.
  const error = toastsOf(page.document).find((el) => el.getAttribute("data-kind") === "error" && !before.has(el));
  const left = composerIn(at());
  if (error !== undefined && left !== null && editorText(find(left, "[role=textbox]")) === pressed) return refused(error.textContent);
  return taken;
}
