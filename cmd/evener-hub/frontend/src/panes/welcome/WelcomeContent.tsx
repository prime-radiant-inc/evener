import { CHORD_HINTS } from "../../shell/palette/helpRows";
import { navigate, paneToURL } from "../../shell/routing";
import { FINE_HOVER_POINTER_QUERY, hasFineHoverPointer, useMediaQuery } from "../../shell/useIsMobile";
import { selectLiveRows, selectNeedsYouRows } from "../../stores/navigation/selectors";
import { type NavigationStoreState, useNavigationStore } from "../../stores/navigation/store";
import { Button, KeyHint, ShortcutList } from "../../widgets";
import { requireClass } from "../../widgets/internal/requireClass";
import styles from "./welcome.module.css";

const CLASS = {
  welcomeActions: requireClass(styles.welcomeActions, "welcome.module.css", "welcomeActions"),
  hints: requireClass(styles.hints, "welcome.module.css", "hints"),
  hintFooter: requireClass(styles.hintFooter, "welcome.module.css", "hintFooter"),
};

export interface WelcomeContentProps {
  showNewSession?: boolean;
  showHints?: boolean;
}

function goToNewSession(): void {
  const url = paneToURL("spawn", {});
  if (url) navigate(url);
}

function goToSession(ref: string): void {
  const url = paneToURL("session", { ref });
  if (url) navigate(url, { ordinary: true });
}

/** tbk8: the one session this cold pane offers to resume, when there is one.
 * A rail beside this pane may ALSO show the same session (it's always
 * docked on desktop as of the rail redesign) - that overlap is fine, and is
 * what keeps this pane itself correct on a narrow viewport, where there is
 * no rail to fall back on, and on a genuinely cold load with no restored
 * pane layout to have opened it already.
 *
 * needs-you outranks live, matching the rail's own attention ordering
 * (railNodes.ts's displayState / hubapi.AttentionRank): a session
 * blocked on you is a stronger "come back" signal than one merely still
 * running. Only the first candidate in whichever tier is non-empty - this
 * is a single "jump back in" link, not a list; a list is the rail's job. */
function resumeCandidate(navigation: NavigationStoreState) {
  return selectNeedsYouRows(navigation)[0] ?? selectLiveRows(navigation)[0];
}

/**
 * Presentational body of the Welcome pane: a "Jump back in" resume candidate
 * when one exists, an optional "New session" action, and optional chord hints.
 * No example prompts, and no host-conditional ("am I mobile?") behavior.
 */
export function WelcomeContent({ showNewSession, showHints }: WelcomeContentProps) {
  const navigation = useNavigationStore();
  const candidate = resumeCandidate(navigation);
  const matchesFineHoverPointer = useMediaQuery(FINE_HOVER_POINTER_QUERY);
  const fineHoverPointer =
    typeof window === "undefined" || typeof window.matchMedia !== "function"
      ? hasFineHoverPointer()
      : matchesFineHoverPointer;

  return (
    <div className={CLASS.welcomeActions}>
      {candidate !== undefined && (
        <Button variant="primary" wrap onClick={() => goToSession(candidate.ref)}>
          Jump back in: {candidate.title}
        </Button>
      )}
      {showNewSession && (
        <Button variant="secondary" onClick={goToNewSession}>
          New session
        </Button>
      )}
      {showHints && fineHoverPointer && (
        <div className={CLASS.hints}>
          <ShortcutList layout="inline" items={CHORD_HINTS} />
          <p className={CLASS.hintFooter}>
            <KeyHint keys={["?"]} /> inside the command palette shows all shortcuts.
          </p>
        </div>
      )}
    </div>
  );
}
