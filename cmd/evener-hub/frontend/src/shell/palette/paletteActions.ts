import { errorText, isHubLaunchError } from "@evener/appwire-client";
import { navigationStore } from "../../stores/navigation/store";
import type { NeedsYouController, NeedsYouSnapshot } from "../needsYouActions";
import { observeRouteHistory } from "../routing";
import { workspaceStore } from "../workspace";
import { closePalette, paletteStore } from "./paletteController";

// commandErrorMessage extracts a rejected command Promise's message, falling
// back through the stringified error to the literal "command failed"
// (search.js:867-871).
//
// The hubLaunch prefix keeps a failed auto-resume from being read as a failed
// command - see protocol/errors.ts's sessionActionError, which shares this
// module's discriminator and covers the labelled session controls. The
// palette states the resume in lower case because it has no command label to
// give way to: it renders the rejection's own text, whatever that text is.
export function commandErrorMessage(err: unknown): string {
  if (isHubLaunchError(err)) {
    return `couldn't start this session: ${errorText(err) || "launch failed"}`;
  }
  if (err instanceof Error && err.message) return err.message;
  const msg = String(err ?? "").trim();
  return msg || "command failed";
}

// deferNeedsYouAction closes the palette, waits until the controller reports
// itself unblocked, then runs one intended needs-you action. The palette's own
// dialog is an aria-modal surface, and the controller observes modal
// transitions on a MutationObserver microtask, so acting immediately after
// closePalette cannot work. Both the needs-you result row and the
// next-needs-you command go through this one helper, so they share one
// deferral rule and one cancellation fence: a newer palette activation, a
// navigation generation change, any workspace write (including a host
// transition's host-scoped pane rewrite), an accepted route event, popstate,
// a newer modal, or unmount discards the intent before it acts.
export function deferNeedsYouAction(
  controller: NeedsYouController,
  pendingSelection: { current: (() => void) | null },
  act: (snapshot: NeedsYouSnapshot) => void,
): void {
  pendingSelection.current?.();
  // A modal opening after this activation is a newer modal intent and
  // supersedes the deferred action. The controller counts opens and does not
  // count closes, so a dialog that was already open under the palette cannot
  // expire this intent when it closes.
  const modalOpenCount = controller.getSnapshot().modalOpenCount;
  let active = true;
  let unsubscribeController = () => {};
  let unsubscribeNavigation = () => {};
  let unsubscribeWorkspace = () => {};
  let unsubscribeRoute = () => {};
  let unsubscribePalette = () => {};
  const cleanup = () => {
    if (!active) return;
    active = false;
    unsubscribeController();
    unsubscribeNavigation();
    unsubscribeWorkspace();
    unsubscribeRoute();
    unsubscribePalette();
    window.removeEventListener("popstate", cancel);
    if (pendingSelection.current === cleanup) pendingSelection.current = null;
  };
  const cancel = () => cleanup();
  const generation = navigationStore.getState().clientGenerationID;
  unsubscribeNavigation = navigationStore.subscribe((state) => {
    if (state.clientGenerationID !== generation) cancel();
  });
  unsubscribeWorkspace = workspaceStore.subscribe(cancel);
  unsubscribeRoute = observeRouteHistory(cancel);
  // A new palette activation supersedes whatever this palette had deferred:
  // it is a newer modal intent, so it must not inherit the old intent.
  unsubscribePalette = paletteStore.subscribe((state) => {
    if (state.open) cancel();
  });
  window.addEventListener("popstate", cancel);
  const attempt = () => {
    if (!active) return;
    const snapshot = controller.getSnapshot();
    if (snapshot.modalOpenCount !== modalOpenCount) {
      cleanup();
      return;
    }
    if (snapshot.blocked) return;
    cleanup();
    act(snapshot);
  };
  unsubscribeController = controller.subscribe(attempt);
  pendingSelection.current = cleanup;
  closePalette();
  attempt();
}
