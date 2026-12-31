import { ChevronDown, ChevronRight } from "lucide-react";
// Settings -> Input & shortcuts -> Customize shortcuts.
// Clicking a row's chord enters capture mode (HotkeyRecorder-style: the
// prompt shows held modifiers live, the first non-modifier press records the
// chord, Enter saves, Escape cancels); per-action Unbind and Reset affordances
// sit beside it. Writes go through the keybindings store's patchOverrides,
// whose pre-flight validation rejects a conflicting (or reserved, or
// unparseable) chord BEFORE the hub write - that message renders inline on
// the row. The action list and per-action display bindings are sourced from
// keybindingDisplay.ts - the same module the cheatsheet overlay reads -
// never a hand-maintained copy (the survey's stale-HELP_ROWS lesson).
//
// Saving requires a hub with synced-override support whose override state
// is CURRENT: hubSupport === "supported" plus the store's `loaded` flag (set
// only by a confirmed apply in the current ready generation, cleared on
// rewire/disconnect), no in-flight refresh, and no hub error. Anything less
// gets a truthful status line and no writes - a PATCH composed in the stale
// window would carry the previous hub's revision and payload. Existing
// captures survive same-client recovery, but never a client replacement.
//
// The overrides model owns an action's WHOLE chord set, so the editor edits
// each action's base chord only; cheatsheet.toggle's conditional "?" entry
// (managed by the character-key setting, per shell/cheatsheet/
// cheatsheetController.ts) renders read-only with a note.

import {
  ACTION_DISPLAY_ROWS,
  type Binding,
  CHARACTER_KEY_TRIGGER_BINDING_ID,
  type Chord,
  chordDisplayKeys,
  displayBindingFor,
  displayBindingsFor,
  isActionCustomized,
  modifierDisplayKey,
  type OverrideRule,
  pickerKeyCode,
  serializeChord,
  storeErrorText,
} from "@evener/appwire-client";
import { type KeyboardEvent as ReactKeyboardEvent, useEffect, useId, useRef, useState } from "react";
import { useStore } from "zustand";
import { keybindingsRegistry } from "../../../keybindings/appRegistry";
import { isIMECompositionKeydown } from "../../../keybindings/dispatcher";
import { shortcutTitle } from "../../../keybindings/shortcutTitle";
import { usePaneDocument } from "../../../shell/paneDocument";
import { useIsMobile, useMediaQuery } from "../../../shell/useIsMobile";
import { connectionStore } from "../../../stores/connection";
import { type KeybindingsStoreState, keybindingsStore, useKeybindingsStore } from "../../../stores/keybindings";
import { prefsStore, usePrefsStore } from "../../../stores/prefs";
import { Button, Chip, InlineNotice, Input, KeyHint, Select, Switch, useDismissOnOutsidePress } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import { Diagnostics } from "./diagnostics";
import styles from "./keybindings.module.css";
import { SectionStatus } from "./sectionStatus";
import { displayedPress, matchesShortcut, type SavedDisplay } from "./shortcutSearch";

const CLASS = {
  root: requireClass(styles.root, "keybindings.module.css", "root"),
  intro: requireClass(styles.intro, "keybindings.module.css", "intro"),
  list: requireClass(styles.list, "keybindings.module.css", "list"),
  row: requireClass(styles.row, "keybindings.module.css", "row"),
  label: requireClass(styles.label, "keybindings.module.css", "label"),
  unbound: requireClass(styles.unbound, "keybindings.module.css", "unbound"),
  chord: requireClass(styles.chord, "keybindings.module.css", "chord"),
  controls: requireClass(styles.controls, "keybindings.module.css", "controls"),
  rowError: requireClass(styles.rowError, "keybindings.module.css", "rowError"),
  note: requireClass(styles.note, "keybindings.module.css", "note"),
  captureWrap: requireClass(styles.captureWrap, "keybindings.module.css", "captureWrap"),
  capture: requireClass(styles.capture, "keybindings.module.css", "capture"),
  capturePrompt: requireClass(styles.capturePrompt, "keybindings.module.css", "capturePrompt"),
  captureHint: requireClass(styles.captureHint, "keybindings.module.css", "captureHint"),
};

// The keys that are modifiers themselves: holding one updates the live
// preview but never records a chord.
const MODIFIERS = ["Control", "Alt", "Shift", "Meta"];
const MODIFIER_KEYS = new Set(MODIFIERS);
const KEY_OPTIONS = [
  { value: "", label: "Choose a key" },
  ...[
    ..."ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789",
    "ArrowLeft",
    "ArrowRight",
    "ArrowUp",
    "ArrowDown",
    "Space",
    "Tab",
    "Backspace",
    "Delete",
    "Enter",
    "Escape",
    "Home",
    "End",
    "PageUp",
    "PageDown",
    ..."/.,;[]-'=\\`",
    ...Array.from({ length: 12 }, (_, index) => `F${index + 1}`),
  ].map((key) => ({ value: pickerKeyCode(key), label: key })),
];

// Browser key values that collide with the tinykeys GRAMMAR need the
// grammar's canonical, matchable spelling. The spacebar is the one case:
// its event.key is a literal " ", which is the grammar's press SEPARATOR -
// parseChord(" ") throws on the empty string and "Control+ " parses to an
// empty key, so a saved " " binding is dead on the next reconcile.
// tinykeys' matcher (matchKeybindingPress) accepts event.code as well as
// event.key, and the spacebar's code is "Space", so "Space" both survives
// the grammar and matches the key. Every other whitespace-adjacent key
// already arrives grammar-safe (Tab -> "Tab", Enter -> "Enter"). Kept at
// the capture seam on purpose: keybindingChord.ts's parser stays grammar-pure.
const CAPTURE_KEY_NAMES: Record<string, string> = { " ": "Space" };

/** The held modifiers of a key event, in the chord module's canonical order
 * (keybindingChord.ts's MODIFIER_ORDER), so a recorded chord serializes canonically. */
function eventModifiers(event: ReactKeyboardEvent): string[] {
  const modifiers: string[] = [];
  if (event.ctrlKey) modifiers.push("Control");
  if (event.altKey) modifiers.push("Alt");
  if (event.shiftKey) modifiers.push("Shift");
  if (event.metaKey) modifiers.push("Meta");
  return modifiers;
}

// A rejected write keeps the store's own refusal (an introduced conflict, an
// unavailable hub) and shows any other failure in its friendly form.
function errorMessage(error: unknown, mobile: boolean): string {
  return storeErrorText(error)
    .split("\n")
    .map((message) => shortcutWarning(message, mobile))
    .join("\n");
}

// Preflight errors arrive as text. Leave unfamiliar server messages intact.
function shortcutWarning(message: string, mobile: boolean): string {
  const conflict = /^chord "(.+)" in scope "[^"]+" is already bound by "(.+)"(?: \(.+\))?$/.exec(message);
  if (conflict) {
    const row = ACTION_DISPLAY_ROWS.find((item) => item.title === conflict[2]);
    const title = row ? shortcutTitle(row, mobile) : conflict[2];
    return `${conflict[1]?.replaceAll("Control+", "Ctrl+")} already runs “${title}”. Choose another shortcut.`;
  }
  if (message.startsWith('chord "') && message.includes("is reserved by the browser/OS")) {
    return "Your browser or operating system reserves this shortcut. Choose another.";
  }
  return message;
}

function canWriteOverrides(state: KeybindingsStoreState): boolean {
  return state.hubSupport === "supported" && state.hubError === null && !state.hubLoading && state.loaded;
}

/** The full replacement rule set a single-action edit produces: the store's
 * patch semantics are whole-payload (an action the payload drops gets its
 * defaults restored), so every edit re-sends the current overrides with this
 * action's rule swapped - or REMOVED (chord undefined) for reset-to-default.
 * Composition is from the hub's RAW rules (rawOverrides), NOT the validated
 * `overrides`: a rule validation skipped (an unknown action from a newer
 * client, an unparseable chord) is still the hub's state and passes through
 * untouched - composing from the validated set would silently delete it. */
function replacementRules(actionId: string, chord: string | null | undefined): OverrideRule[] {
  const current = keybindingsStore.getState().rawOverrides;
  const rest = current.filter((rule) => rule.action !== actionId);
  if (chord === undefined) return [...rest];
  return [...rest, { action: actionId, chord }];
}

interface CapturedKey {
  value: string;
  code?: string;
  shifted?: boolean;
}

interface CaptureBoxProps {
  title: string;
  active: boolean;
  /** Returns null on success (the box unmounts) or the message to show. */
  onSave: (chord: Chord, displayKey?: string) => Promise<string | null>;
  /** `refocus` is true when the capture ended from the keyboard (Escape) -
   * the row returns focus to its chord button - and false when it ended by
   * clicking away (focus already went where the user put it). */
  onCancel: (refocus: boolean) => void;
}

// Searching or folding the editor changes visibility, not the captured chord.
// Reads nodeType rather than `instanceof Element`: a Dockview popout has its own
// constructors, and its nodes fail an opener-realm instanceof, which would make
// every press in a popped-out Settings pane look like an outside press.
function isShortcutNavigation(target: EventTarget | null): boolean {
  const node = target as Node | null;
  return node !== null && node.nodeType === 1 && (node as Element).closest("[data-keybinding-navigation]") !== null;
}

/** The capture widget: a focusable box that consumes EVERY keydown while it
 * is alive. preventDefault + stopPropagation keep each press from the
 * window-level dispatcher - a captured chord must never fire the action it
 * would replace, and rail.toggle's binding opts out of the
 * defaultPrevented gate, so stopping propagation is the load-bearing half -
 * and from the settings scope's own Escape (settings.close's
 * ignoreIfDefaultPrevented gate is the backstop there, so capture's Escape
 * cancels the capture instead of closing the pane).
 *
 * Single-press chords only: the default map is single-press throughout and
 * multi-press overlap checking is deliberately coarser (keybindingChord.ts's
 * chordsOverlap), so the editor does not author sequences. Plain Enter saves
 * and plain Escape cancels; either key WITH a modifier records as a chord.
 * The FIRST non-modifier press records the chord; later presses are ignored
 * (a stray key before Enter must not silently replace what is saved) - to
 * change the chord, cancel and re-capture. */
function CaptureBox({ title, active, onSave, onCancel }: CaptureBoxProps) {
  const [held, setHeld] = useState<string[]>([]);
  const [capturedKey, setCapturedKey] = useState<CapturedKey | null>(null);
  const [error, setError] = useState<string | null>(null);
  const writable = useKeybindingsStore(canWriteOverrides);
  const boxRef = useRef<HTMLDivElement>(null);
  const wrapRef = useRef<HTMLFieldSetElement>(null);
  const touch = useMediaQuery("(any-pointer: coarse)");
  const [saving, setSaving] = useState(false);
  const [selected, setSelected] = useState<string[]>([]);
  // The document the box lives in: a Settings pane moved to a Dockview popout
  // keeps its own document, and the dismissal below must follow the box there.
  const ownerDocument = usePaneDocument();
  // Set by the dismissal hook while an outside press is in flight. onBlur
  // reads it: the browser moves focus as mousedown's default action, so a
  // press on a focusable control below the box blurs the box BEFORE the
  // release. Collapsing on that blur is the very press-time reflow this
  // click-time dismissal avoids (a real-browser check: the row grows ~15px
  // mid-press and the control under the pointer never receives its click), so
  // the blur waits and the completed click dismisses instead.
  const pressInFlight = useRef(false);
  // A save is a hub round trip; keypresses that land while it is in flight
  // are ignored rather than queued into a second patch.
  const savingRef = useRef(false);

  useEffect(() => {
    const box = boxRef.current;
    // Reopening the disclosure resumes recording. Clearing a filter must
    // leave the caret in the search input while the user is still typing.
    if (active && box && !box.ownerDocument.activeElement?.matches("[data-keybinding-navigation] input")) {
      box.focus({ preventScroll: true });
      const wrap = wrapRef.current;
      if (!wrap) return;
      const reveal = () => {
        if (wrap.contains(wrap.ownerDocument.activeElement)) {
          wrap.scrollIntoView?.({ block: "nearest", inline: "nearest" });
        }
      };
      reveal();
      // A longer chord or conflict can grow the editor after it first opens.
      const Observer = wrap.ownerDocument.defaultView?.ResizeObserver;
      if (!Observer) return;
      const observer = new Observer(reveal);
      observer.observe(wrap);
      return () => observer.disconnect();
    }
  }, [active]);

  // Click-away cancels even when the click target is not focusable: onBlur
  // alone only fires when focus MOVES (to another control), so clicking
  // non-focusable text or empty space would leave the capture live.
  //
  // The dismissal runs on the COMPLETED click, not the press. The capture box
  // is the row's IN-FLOW replacement for its buttons and is shorter than they
  // are, so collapsing it at the press re-grows the row before the release and
  // every control below the box moves out from under the pointer - the control
  // the reader aimed at never receives its click. That is exactly the rule
  // useDismissOnOutsidePress states for its "click" mode, so this uses that
  // hook rather than a second listener: the press origin, the deferred
  // fallback for a control that stops its own click's propagation, and the
  // teardown stay in one place. A click only fires when press and release
  // share a target, so a drag or a cancelled press has no click to complete:
  // the capture stays live only while focus is still in the box or on a
  // shortcut-navigation control, and otherwise cancels on a later task.
  //
  // A press outside still cancels once its click completes, with
  // refocus:false: focus goes where the reader put it - or stays, for a
  // non-focusable target. Shortcut-navigation targets are INSIDE here, because
  // searching or folding the editor changes visibility, not the captured
  // chord. The listener dies with the box (unmount on cancel/save).
  useDismissOnOutsidePress({
    ownerDocument,
    enabled: active,
    when: "click",
    pressInFlight,
    // Same realm reasoning as isShortcutNavigation: `instanceof Node` is false
    // for a popout's nodes, so the box's own contents would read as outside.
    isInside: (target) =>
      (target !== null && wrapRef.current?.contains(target as Node) === true) || isShortcutNavigation(target),
    onDismiss: () => onCancel(false),
    // The press held this box's blur open for a click that never came (a drag,
    // a cancelled press, a scroll taking over). The browser still moved focus,
    // so the box is open and unfocused, intercepting keys with no visible
    // owner. Cancel, unless focus is still in the box or on a
    // shortcut-navigation control, which are both live parts of the editor.
    onPressSpentUnclicked: () => {
      if (!active) return;
      const focused = ownerDocument?.activeElement ?? null;
      const box = wrapRef.current;
      if (box !== null && focused !== null && box.contains(focused)) return;
      if (isShortcutNavigation(focused)) return;
      onCancel(false);
    },
  });

  // Only a change in Shift needs the physical dispatch key. Otherwise the
  // recorded character still matches the layout and must participate in
  // conflict checks. The recorded character remains the keycap label: a
  // physical code such as KeyM only names the key's US position.
  const availableKeys = selected.length
    ? KEY_OPTIONS
    : KEY_OPTIONS.filter(({ value }) => value !== "Escape" && value !== "Enter");
  const dispatchKey =
    capturedKey?.code && capturedKey.shifted !== selected.includes("Shift")
      ? capturedKey.code
      : (capturedKey?.value ?? "");
  const captured: Chord | null = dispatchKey ? { key: dispatchKey, modifiers: selected, optionalModifiers: [] } : null;
  const capturedCodeOption = capturedKey?.code
    ? availableKeys.find((option) => option.value === capturedKey.code)
    : undefined;
  const displayKey =
    capturedKey?.code !== undefined && capturedCodeOption === undefined && dispatchKey === capturedKey.code
      ? capturedKey.value
      : undefined;
  const displayChord = captured !== null && displayKey !== undefined ? { ...captured, key: displayKey } : captured;
  const previewKeys = displayChord !== null ? chordDisplayKeys(displayChord) : [];

  function save() {
    if (savingRef.current || !captured || !canWriteOverrides(keybindingsStore.getState())) return;
    savingRef.current = true;
    setSaving(true);
    void onSave(captured, displayKey).then((saveError) => {
      savingRef.current = false;
      setSaving(false);
      if (saveError !== null) setError(saveError);
    });
  }

  const selectedKey = capturedCodeOption?.value ?? pickerKeyCode(capturedKey?.value ?? "");
  function chooseKey(choice: CapturedKey | null, modifiers: string[]) {
    setError(null);
    setSelected(modifiers);
    // Removing the last modifier also removes an Enter/Escape assignment:
    // unmodified, those are the recorder's own Save and Cancel controls.
    const value = choice?.value;
    const allowed = value && (modifiers.length > 0 || (value !== "Escape" && value !== "Enter"));
    setCapturedKey(allowed ? choice : null);
  }

  function handleKeyDown(event: ReactKeyboardEvent<HTMLDivElement>): void {
    // IME composition keydowns are not presses: during composition events
    // arrive with isComposing set and key "Process"/"Unidentified", and an
    // IME COMMIT Enter would otherwise hit the save branch below. The shared
    // guard (keybindings/dispatcher.ts's isIMECompositionKeydown, with its
    // keyCode 229 fallback for browsers that report IME input only through
    // it) precedes preventDefault/stopPropagation, and the dispatcher's own
    // guard covers the propagation we let through. "Process"/"Unidentified"
    // stay local to capture: they must never be RECORDED as a chord.
    if (isIMECompositionKeydown(event.nativeEvent) || event.key === "Process" || event.key === "Unidentified") return;
    event.preventDefault();
    event.stopPropagation();
    if (savingRef.current) return;
    const modifiers = eventModifiers(event);
    if (MODIFIER_KEYS.has(event.key)) {
      setHeld(modifiers);
      return;
    }
    if (event.key === "Escape" && modifiers.length === 0) {
      onCancel(true);
      return;
    }
    if (event.key === "Enter" && modifiers.length === 0) {
      save();
      return;
    }
    // The recorded chord stands: further non-modifier presses are consumed
    // (preventDefault/stopPropagation above) but do NOT overwrite it.
    if (captured !== null) return;
    // ASCII letters normalize to uppercase: KeyboardEvent.key for a
    // mod chord arrives lowercase ("p" for Ctrl+P) while the default map
    // writes letters uppercase, and tinykeys matches case-insensitively, so
    // normalizing keeps display and serialization consistent with the
    // existing rows without changing what matches. The test is ASCII-only on
    // purpose: String.toUpperCase can CHANGE LENGTH on non-ASCII input
    // ("ß".toUpperCase() === "SS"), which would corrupt the chord.
    const key = /^[a-z]$/.test(event.key) ? event.key.toUpperCase() : event.key;
    // German ä stays a letter even on Quote. On the AZERTY digit row,
    // however, Shift changes é to 2 rather than É.
    const letter = /\p{L}/u.test(key) && !/^Digit[0-9]$/.test(event.code);
    chooseKey(
      {
        value: CAPTURE_KEY_NAMES[key] ?? key,
        code: key.length === 1 && !letter ? event.code : undefined,
        shifted: event.shiftKey,
      },
      modifiers,
    );
  }

  function handleKeyUp(event: ReactKeyboardEvent<HTMLDivElement>): void {
    if (MODIFIER_KEYS.has(event.key)) setHeld(eventModifiers(event));
  }

  return (
    <fieldset
      aria-label={`Edit shortcut for ${title}`}
      ref={wrapRef}
      className={CLASS.captureWrap}
      // A press on a disabled button or on the space between controls would
      // otherwise drop focus to the document, which onBlur reads as leaving.
      // The editor takes that focus and hands it to the box.
      tabIndex={-1}
      onFocus={(event) => {
        if (event.target === event.currentTarget) boxRef.current?.focus({ preventScroll: true });
      }}
      onBlur={(event) => {
        if (!active || pressInFlight.current || event.currentTarget.contains(event.relatedTarget)) return;
        if (!isShortcutNavigation(event.relatedTarget)) onCancel(false);
      }}
      onKeyDown={(event) => {
        if (event.key !== "Escape" || isIMECompositionKeydown(event.nativeEvent)) return;
        event.preventDefault();
        event.stopPropagation();
        onCancel(true);
      }}
    >
      {/* Clicking away cancels: the box is modal-ish. A press outside - on a
          focusable control or on plain text - ends the capture on that press's
          COMPLETED click, and the blur it triggers is held in between. Only a
          focus move with no press behind it, such as Tab, ends it via onBlur.
          The
          textbox role names what it is - a keyboard-capture surface in the
          spirit of HotkeyRecorder's input; aria-readonly because every key
          is intercepted rather than typed. */}
      {/* biome-ignore lint/a11y/useSemanticElements: a real <input> cannot hold the KeyHint kbd rendering or the save/cancel hint - only its role is wanted */}
      <div
        ref={boxRef}
        className={CLASS.capture}
        role="textbox"
        aria-readonly="true"
        tabIndex={0}
        aria-label={`Press the new shortcut for ${title}. ${writable ? "Enter saves" : "Saving is unavailable"}, Escape cancels.`}
        data-state={captured !== null ? "captured" : held.length > 0 ? "holding" : "idle"}
        onKeyDown={handleKeyDown}
        onKeyUp={handleKeyUp}
      >
        {captured !== null ? (
          <KeyHint keys={previewKeys} />
        ) : held.length > 0 ? (
          <KeyHint keys={held.map(modifierDisplayKey)} />
        ) : (
          <span className={CLASS.capturePrompt}>{touch ? "Choose a shortcut below" : "Press new shortcut…"}</span>
        )}
        {(!touch || !writable) && (
          <span className={CLASS.captureHint}>
            {writable
              ? "Enter to save · Esc to cancel"
              : "Shortcut retained. Saving waits for hub recovery · Esc to cancel"}
          </span>
        )}
      </div>
      {touch && (
        <div className={styles.touchKeys}>
          <fieldset aria-label="Modifiers">
            {MODIFIERS.map((modifier) => (
              <Button
                key={modifier}
                variant="secondary"
                size="sm"
                disabled={saving}
                aria-pressed={selected.includes(modifier)}
                onClick={() =>
                  chooseKey(
                    capturedKey,
                    MODIFIERS.filter((m) => (m === modifier ? !selected.includes(m) : selected.includes(m))),
                  )
                }
              >
                {modifierDisplayKey(modifier)}
              </Button>
            ))}
          </fieldset>
          <Select
            ariaLabel="Shortcut key"
            disabled={saving}
            value={selectedKey}
            options={
              selectedKey && !availableKeys.some((option) => option.value === selectedKey)
                ? [...availableKeys, { value: selectedKey, label: selectedKey }]
                : availableKeys
            }
            onChange={(event) => chooseKey({ value: event.target.value }, selected)}
          />
        </div>
      )}
      {error !== null && <InlineNotice tone="danger">{error}</InlineNotice>}
      <div className={styles.captureActions}>
        <Button size="sm" variant="secondary" disabled={saving} onClick={() => onCancel(true)}>
          Cancel
        </Button>
        {/* Save refuses through aria-disabled while saving or not writable: a
            native disabled blurs the focused control, and this fieldset's
            onBlur would cancel the capture before a rejection or hub recovery
            could render. Button swallows the refused click and save() guards
            the same window. An uncaptured Save is natively disabled because it
            cannot hold focus until a chord is recorded. */}
        <Button size="sm" variant="primary" aria-disabled={saving || !writable} disabled={!captured} onClick={save}>
          {saving ? "Saving…" : "Save"}
        </Button>
      </div>
    </fieldset>
  );
}

interface KeybindingRowProps {
  actionId: string;
  title: string;
  /** False on hubs without synced-override support: the row renders read-only. */
  editable: boolean;
  bindings: readonly Binding[];
  characterKeyTriggers: boolean;
  hidden: boolean;
  mobile: boolean;
  /** The recorded display key for a saved physical-key override while this
   * editor stays mounted: the hub stores only the chord, so a reload loses
   * the recorded character and falls back to the physical code. */
  savedDisplay: SavedDisplay | undefined;
  onSavedDisplayChange: (display: SavedDisplay | null) => void;
}

function KeybindingRow({
  actionId,
  title,
  editable,
  bindings,
  characterKeyTriggers,
  hidden,
  mobile,
  savedDisplay,
  onSavedDisplayChange,
}: KeybindingRowProps) {
  const [capturing, setCapturing] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // A failed save leaves this row's inline error AND the store's hubError
  // set. When a later confirmed hub payload (refresh or notification) clears
  // hubError, the row's stale error clears with it - the bindings it
  // described are no longer the truth, and the store's isEditable gate
  // already reopens. Local state only: an unrelated capture is untouched.
  const hubError = useKeybindingsStore((s) => s.hubError);
  useEffect(() => {
    if (hubError === null) setError(null);
  }, [hubError]);
  // Finding 33: preflight and generation-fence rejections deliberately never
  // set hubError, so the hubError transition above cannot clear a row error
  // they left behind. Every confirmed hub payload (refresh, notification, or
  // a later successful patch) supersedes the bindings that error described,
  // so clear on the apply serial instead.
  const appliedSerial = useKeybindingsStore((s) => s.appliedSerial);
  // biome-ignore lint/correctness/useExhaustiveDependencies: appliedSerial is a deliberate trigger-only dep - the effect's whole job is to re-run on the serial bump
  useEffect(() => {
    setError(null);
  }, [appliedSerial]);
  // Reset availability derives from the hub's RAW rules, not the validated
  // set: a persisted rule validation skips (reserved/malformed/conflicting)
  // never reaches `overrides`, but dropping it is exactly the meaningful
  // action - replacementRules composes from rawOverrides for the same
  // reason. The Customized marker stays on the effective bindings.
  const hasOverride = useKeybindingsStore((s) => s.rawOverrides.some((rule) => rule.action === actionId));
  const rowRef = useRef<HTMLLIElement>(null);
  const chordButtonRef = useRef<HTMLButtonElement>(null);
  // Set when a capture ends from the keyboard (Escape cancel, Enter save):
  // focus returns to the chord button so the keyboard flow continues where
  // it started. A click-away cancel does NOT set it - focus already went
  // where the user put it.
  const refocusOnCloseRef = useRef(false);
  // A save is a hub round trip and OUTLIVES the capture that started it: a
  // click-away cancel closes the box while the PATCH is in flight, and the
  // user can open a NEW capture before the old save resolves. Every capture
  // open/cancel bumps this generation; a resolving save applies its result
  // (closing the box, clearing the row error, refocusing) only while its
  // generation is still current, so a stale continuation cannot close or
  // repaint a capture it did not start. Same role as CaptureBox's
  // savingRef, one level up.
  const captureGenerationRef = useRef(0);

  useEffect(() => {
    if (!capturing && refocusOnCloseRef.current) {
      refocusOnCloseRef.current = false;
      chordButtonRef.current?.focus();
    }
  }, [capturing]);

  // Capability loss invalidates an in-flight save's continuation, NOT its
  // proposal. The store can synthesize a result when an old generation's
  // response arrives; that is not confirmation this capture was saved.
  // Subscribe synchronously so a batched disconnect/reconnect cannot hide
  // the loss. A different client is a different registration: discard its
  // capture instead of transferring intent to the replacement hub.
  useEffect(() => {
    const unsubscribeCapability = keybindingsStore.subscribe((state, previous) => {
      if (canWriteOverrides(previous) && !canWriteOverrides(state)) captureGenerationRef.current += 1;
    });
    const unsubscribeConnection = connectionStore.subscribe((state, previous) => {
      if (state.client === previous.client) return;
      captureGenerationRef.current += 1;
      refocusOnCloseRef.current = false;
      setCapturing(false);
      setError(null);
    });
    return () => {
      unsubscribeCapability();
      unsubscribeConnection();
    };
  }, []);

  const binding = displayBindingFor(bindings, actionId);
  const customized = isActionCustomized(keybindingsRegistry.parseKeybinding, bindings, actionId, characterKeyTriggers);
  // Extra default entries beyond the platform base entry - in practice
  // exactly cheatsheet.toggle's conditional "?" trigger. The overrides model
  // owns an action's whole chord set, so these are the setting's to manage,
  // not the editor's: read-only, with the consequence spelled out.
  const conditionalEntries = displayBindingsFor(bindings, actionId).filter(
    (entry) => entry.id === CHARACTER_KEY_TRIGGER_BINDING_ID,
  );

  async function saveCapture(chord: Chord, displayKey?: string): Promise<string | null> {
    const generation = captureGenerationRef.current;
    const serialized = serializeChord([chord]);
    try {
      // A THUNK: the store serializes writes, so this composition must run
      // when the write executes (against the raw set the previous write left
      // behind), not now - composing at call time would race an in-flight
      // edit from another row with a stale expectedRevision and payload.
      await keybindingsStore.getState().patchOverrides(() => replacementRules(actionId, serialized));
    } catch (saveError) {
      return errorMessage(saveError, mobile);
    }
    // The label belongs to the confirmed binding even if the user clicked away.
    onSavedDisplayChange(displayKey === undefined ? null : { chord: serialized, key: displayKey });
    // Cancelled (or cancelled-and-reopened) while the PATCH was in flight:
    // the capture this save belongs to is gone; its resolution must not
    // touch the row's current capture state.
    if (captureGenerationRef.current !== generation) return null;
    refocusOnCloseRef.current = rowRef.current?.contains(document.activeElement) ?? false;
    setCapturing(false);
    setError(null);
    return null;
  }

  function cancelCapture(refocus: boolean): void {
    captureGenerationRef.current += 1;
    refocusOnCloseRef.current = refocus;
    setCapturing(false);
  }

  async function applyRules(rules: readonly OverrideRule[] | (() => readonly OverrideRule[])): Promise<void> {
    try {
      await keybindingsStore.getState().patchOverrides(rules);
      setError(null);
    } catch (patchError) {
      setError(errorMessage(patchError, mobile));
    }
  }

  const chordCell =
    binding === undefined ? (
      <span className={CLASS.unbound}>Unbound</span>
    ) : (
      <span className={CLASS.chord}>
        {binding.chord.map((press, i) => {
          const serialized = serializeChord([press]);
          const displayPress = displayedPress(press, binding.chord.length, savedDisplay);
          // biome-ignore lint/suspicious/noArrayIndexKey: repeated presses in a multi-press sequence ("g g") are content-identical, position is identity, and the list is static per binding
          return <KeyHint key={`${i}:${serialized}`} keys={chordDisplayKeys(displayPress)} />;
        })}
      </span>
    );

  return (
    <li
      ref={rowRef}
      className={CLASS.row}
      hidden={hidden}
      data-action={actionId}
      data-customized={customized || undefined}
      data-unbound={binding === undefined || undefined}
    >
      <span className={CLASS.label}>
        {title}
        {customized && <Chip>Customized</Chip>}
      </span>
      {capturing ? (
        <CaptureBox title={title} active={!hidden} onSave={saveCapture} onCancel={cancelCapture} />
      ) : editable ? (
        <span className={CLASS.controls}>
          <Button
            ref={chordButtonRef}
            variant="quiet"
            size="sm"
            aria-label={binding === undefined ? `Set a shortcut for ${title}` : `Change the shortcut for ${title}`}
            onClick={() => {
              captureGenerationRef.current += 1;
              setError(null);
              setCapturing(true);
            }}
          >
            {binding === undefined ? <span className={CLASS.unbound}>Unbound</span> : chordCell}
          </Button>
          {binding !== undefined && (
            <Button variant="quiet" size="xs" onClick={() => void applyRules(() => replacementRules(actionId, null))}>
              Unbind
            </Button>
          )}
          {hasOverride && (
            <Button
              variant="quiet"
              size="xs"
              onClick={() => void applyRules(() => replacementRules(actionId, undefined))}
            >
              Reset
            </Button>
          )}
        </span>
      ) : (
        chordCell
      )}
      {conditionalEntries.length > 0 && (
        <p className={CLASS.note} data-testid="conditional-trigger-note">
          Also opens on{" "}
          {conditionalEntries.map((entry) =>
            entry.chord.map((press) => <KeyHint key={serializeChord([press])} keys={chordDisplayKeys(press)} />),
          )}{" "}
          while the character-key setting above is on. That entry follows the setting, not this editor; changing or
          unbinding this shortcut replaces it too.
        </p>
      )}
      {error !== null && (
        <div className={CLASS.rowError}>
          <InlineNotice tone="danger">{error}</InlineNotice>
        </div>
      )}
    </li>
  );
}

/** Why the section is read-only, rendered as the status line's `data-reason`. */
type ReadOnlyReason = "hub-unknown" | "unsupported" | "unsupported-overrides-retained" | "loading" | "load-failed";

interface ReadOnlyStatus {
  reason: ReadOnlyReason;
  text: string;
}

const LOAD_FAILED_STATUS: ReadOnlyStatus = {
  reason: "load-failed",
  text: "Editing is unavailable until this hub's synced keybinding overrides load cleanly.",
};

export function KeybindingsSection() {
  const [customizeOpen, setCustomizeOpen] = useState(false);
  const [query, setQuery] = useState("");
  const [savedDisplays, setSavedDisplays] = useState<Record<string, SavedDisplay | undefined>>({});
  const editorId = useId();
  const mobile = useIsMobile();
  const search = query.trim().toLocaleLowerCase();
  const bindings = useStore(keybindingsRegistry, (s) => s.bindings);
  const matchingActions = new Set(
    ACTION_DISPLAY_ROWS.filter(
      (row) =>
        matchesShortcut(row.actionId, shortcutTitle(row, mobile), bindings, search, savedDisplays[row.actionId]) ||
        (mobile && row.title.toLocaleLowerCase().includes(search)),
    ).map((row) => row.actionId),
  );
  const hubSupport = useKeybindingsStore((s) => s.hubSupport);
  const hubLoading = useKeybindingsStore((s) => s.hubLoading);
  const hubError = useKeybindingsStore((s) => s.hubError);
  const loaded = useKeybindingsStore((s) => s.loaded);
  const warnings = useKeybindingsStore((s) => s.warnings);
  const characterKeyTriggers = usePrefsStore((s) => s.characterKeyTriggers);
  const editable = useKeybindingsStore(canWriteOverrides);

  let status: ReadOnlyStatus | undefined;
  if (hubSupport === "unknown") {
    status = { reason: "hub-unknown", text: "Waiting for the hub connection to report keybindings support." };
  } else if (hubSupport === "unsupported") {
    // Finding 35: after an un-apply ROLLBACK the hubError alert says the
    // old overrides are still in effect - the status must not contradict it
    // by claiming the built-in defaults.
    status =
      hubError === null
        ? {
            reason: "unsupported",
            text: "This hub does not support synced keybinding overrides. The built-in defaults are in effect.",
          }
        : {
            reason: "unsupported-overrides-retained",
            text: "This hub does not support synced keybinding overrides. The previously synced overrides are still in effect; restoring the built-in defaults is retried on the next connection change.",
          };
  } else if (hubLoading || !loaded) {
    // The stale-hub window: a client replacement reset the loaded state and
    // the new hub's refresh has not landed (or failed - the alert below
    // carries that message). Read-only until the overrides are current.
    status =
      hubError === null
        ? {
            reason: "loading",
            text: "Loading this hub's synced keybinding overrides; the shortcuts shown are read-only until they arrive.",
          }
        : LOAD_FAILED_STATUS;
  } else if (hubError !== null) {
    // A patch or re-refresh failed AFTER a successful load: the listing is
    // current, but editing waits for a clean reload (the alert carries the
    // failure itself).
    status = LOAD_FAILED_STATUS;
  }

  return (
    <div className={CLASS.root} data-switch-layout="trailing">
      <Switch
        label="Character-key shortcuts"
        checked={characterKeyTriggers}
        onChange={(value) => prefsStore.getState().setCharacterKeyTriggers(value)}
        description="Saved in this browser. Press ? outside text fields to show shortcuts. Turning this off leaves custom single-key shortcuts active."
      />

      {status !== undefined && <SectionStatus reason={status.reason}>{status.text}</SectionStatus>}
      {hubError !== null && (
        <InlineNotice
          tone="danger"
          action={
            // Finding 37: the round-3 gate locks editing while hubError is
            // set, and a successful refresh clears it - offer the recovery
            // inline. Supported hubs only: on an unsupported hub a refresh
            // cannot help (refreshFor's entry guard refuses it), and the
            // rollback message's own retry is connection-change-driven.
            // Disabled while hubLoading so a double-click cannot double-fire
            // the refresh.
            hubSupport === "supported" ? (
              <span data-keybinding-navigation>
                <Button
                  variant="quiet"
                  size="xs"
                  disabled={hubLoading}
                  onClick={() => void keybindingsStore.getState().refreshOverrides()}
                >
                  Retry
                </Button>
              </span>
            ) : undefined
          }
        >
          Could not load keybinding overrides: {hubError}
        </InlineNotice>
      )}
      {warnings.length > 0 && (
        <Diagnostics
          diagnostics={warnings.map((warning) => ({ ...warning, message: shortcutWarning(warning.message, mobile) }))}
          title={
            warnings.some((warning) => warning.reason === "character-key-conflict")
              ? "Keybinding warnings:"
              : "Some saved overrides were skipped:"
          }
        />
      )}

      <div data-keybinding-navigation>
        <Button
          variant="quiet"
          aria-expanded={customizeOpen}
          aria-controls={editorId}
          onClick={() => setCustomizeOpen((open) => !open)}
        >
          Customize shortcuts
          {customizeOpen ? <ChevronDown size={16} aria-hidden /> : <ChevronRight size={16} aria-hidden />}
        </Button>
      </div>
      <div id={editorId} hidden={!customizeOpen}>
        <p className={CLASS.intro}>
          {editable
            ? "Shortcut changes apply to all devices paired with this hub. Select a key combination to edit it."
            : "Keyboard shortcuts use this hub's synced overrides. The shortcuts currently in effect are shown below."}
        </p>
        <div data-keybinding-navigation>
          <Input
            aria-label="Search shortcuts"
            value={query}
            onChange={(event) => setQuery(event.target.value)}
            placeholder="Search shortcuts"
            onKeyDown={(event) => {
              if (event.key !== "Escape" || !query || isIMECompositionKeydown(event.nativeEvent)) return;
              event.preventDefault();
              event.stopPropagation();
              setQuery("");
            }}
          />
        </div>
        {matchingActions.size === 0 && <p role="status">No matching shortcuts.</p>}
        <ul className={CLASS.list}>
          {ACTION_DISPLAY_ROWS.map((row) => (
            <KeybindingRow
              key={row.actionId}
              actionId={row.actionId}
              title={shortcutTitle(row, mobile)}
              mobile={mobile}
              editable={editable}
              bindings={bindings}
              characterKeyTriggers={characterKeyTriggers}
              hidden={!customizeOpen || !matchingActions.has(row.actionId)}
              savedDisplay={savedDisplays[row.actionId]}
              onSavedDisplayChange={(display) =>
                setSavedDisplays((current) => ({ ...current, [row.actionId]: display ?? undefined }))
              }
            />
          ))}
        </ul>
      </div>
    </div>
  );
}
