// clipboard.ts: the copy implementation behind CopyButton. Tries the async
// Clipboard API first; falls back to a hidden-textarea + execCommand("copy")
// when that API is unavailable or throwing (e.g. a non-secure-context remote
// hub, where navigator.clipboard is undefined entirely). Every step runs on
// the document that owns the button: Dockview pops a pane into its own
// document, where the opener's document and clipboard are the wrong ones.
function withSelectedTextarea(text: string, doc: Document, action: () => boolean): boolean {
  // Focusing the textarea moves focus out of a dialog; an Escape afterwards
  // would no longer reach the dialog's handler. Remember what had focus and
  // give it back once the textarea is gone.
  const previousFocus = doc.activeElement;
  const textarea = doc.createElement("textarea");
  textarea.value = text;
  // Off-screen but still focusable/selectable - execCommand("copy") only
  // acts on the current selection.
  textarea.style.position = "fixed";
  textarea.style.opacity = "0";
  doc.body.appendChild(textarea);
  textarea.focus();
  textarea.select();
  let ok = false;
  try {
    ok = action();
  } catch {
    ok = false;
  } finally {
    doc.body.removeChild(textarea);
    // Dockview-adopted nodes keep their opener realm's prototype, so an
    // instanceof check here would reject a perfectly focusable element.
    if (previousFocus?.isConnected && "focus" in previousFocus) {
      (previousFocus as HTMLElement).focus({ preventScroll: true });
    }
  }
  return ok;
}

function copyViaExecCommand(text: string, doc: Document): boolean {
  return withSelectedTextarea(text, doc, () => doc.execCommand("copy"));
}

function copyRichViaExecCommand(html: string, text: string, doc: Document): boolean {
  let wroteRich = false;
  const onCopy = (event: ClipboardEvent) => {
    if (!event.clipboardData) return;
    event.clipboardData.setData("text/html", html);
    event.clipboardData.setData("text/plain", text);
    event.preventDefault();
    wroteRich = true;
  };
  doc.addEventListener("copy", onCopy);
  try {
    return withSelectedTextarea(text, doc, () => doc.execCommand("copy") && wroteRich);
  } finally {
    doc.removeEventListener("copy", onCopy);
  }
}

/** Writes text to the clipboard, reporting whether either path succeeded.
 * doc defaults to the opener document; a control rendered in another
 * document (a popout) passes its own. */
export async function copyText(text: string, doc: Document = document): Promise<boolean> {
  const clipboard = doc.defaultView?.navigator.clipboard;
  if (clipboard?.writeText) {
    try {
      await clipboard.writeText(text);
      return true;
    } catch {
      // fall through to the execCommand fallback below
    }
  }
  return copyViaExecCommand(text, doc);
}

/** Writes rich HTML plus its plain-text fallback to the clipboard, reporting
 * whether either path succeeded. */
export async function copyRichText(html: string, text: string, doc: Document = document): Promise<boolean> {
  const view = doc.defaultView;
  const clipboard = view?.navigator.clipboard;
  const ClipboardItemCtor = view?.ClipboardItem;
  const BlobCtor = view?.Blob ?? Blob;
  if (clipboard?.write && ClipboardItemCtor) {
    try {
      await clipboard.write([
        new ClipboardItemCtor({
          "text/html": new BlobCtor([html], { type: "text/html" }),
          "text/plain": new BlobCtor([text], { type: "text/plain" }),
        }),
      ]);
      return true;
    } catch {
      // fall through to the execCommand fallback below
    }
  }
  return copyRichViaExecCommand(html, text, doc);
}
