import type { SearchResult } from "@evener/appwire-client";
import { relativeAge, selectSessionSummary } from "../../stores/navigation/selectors";
import { useNavigationStore } from "../../stores/navigation/store";
import {
  Button,
  EmptyState,
  Eyebrow,
  InlineNotice,
  ShortcutList,
  type ShortcutListItem,
  Skeleton,
  StatusDot,
} from "../../widgets";
import type { NeedsYouChoice } from "../needsYouActions";
import { displayState } from "../rail/railNodes";
import { useRailNow } from "../rail/railNow";
import { useRemoteHost } from "../sessionIdentity";
import { cadenceStateFor } from "../sessionStatus";
import styles from "./commandpalette.module.css";
import type { Command } from "./commands";
import type { computeMode } from "./mode";
import { CLASS, type PaletteItem, type ResultsView } from "./paletteTypes";
import { type HighlightPart, highlightParts } from "./search";

// Search supplies a snapshot age, which can be stale for quiet sessions.
// Prefer the same timestamp and cadence as the rail for loaded sessions.
function SearchAge({ result }: { result: SearchResult }) {
  const host = useRemoteHost(result.ref);
  const updatedAt = useNavigationStore((state) => selectSessionSummary(result.ref, state)?.updated_at);
  const age = relativeAge(updatedAt, useRailNow()) ?? result.age;
  return host || age ? <span className={CLASS.age}>{[host, age].filter(Boolean).join(" · ")}</span> : null;
}

function Highlighted({
  parts,
  hideLead = false,
}: {
  parts: HighlightPart[];
  /** Hides a snippet's context before its first matched word on narrow rows. */
  hideLead?: boolean;
}) {
  return (
    <>
      {parts.map((part, i) => {
        const key = i;
        if (part.mark) {
          return (
            <mark key={key} className={CLASS.mark}>
              {part.text}
            </mark>
          );
        }
        if (hideLead && i === 0) {
          return (
            <span key={key} className={CLASS.snippetLead}>
              {part.text}
            </span>
          );
        }
        return <span key={key}>{part.text}</span>;
      })}
    </>
  );
}

export function PaletteResults(args: {
  mode: ReturnType<typeof computeMode>;
  query: string;
  view: ResultsView;
  showingHelp: boolean;
  helpRows: ShortcutListItem[];
  selectedCommand: Command | null;
  enumStatus: "idle" | "loading" | "loaded" | "error";
  searchFailed: boolean;
  activeIndex: number;
  onActivate: (index: number) => void;
}) {
  const {
    mode,
    query,
    view,
    showingHelp,
    helpRows,
    selectedCommand,
    enumStatus,
    searchFailed,
    activeIndex,
    onActivate,
  } = args;

  if (showingHelp) {
    return (
      <>
        <div className={CLASS.sectionHeader} data-section="help">
          <Eyebrow>Keyboard shortcuts</Eyebrow>
        </div>
        <div className={CLASS.help}>
          <ShortcutList items={helpRows} />
        </div>
      </>
    );
  }

  if (view.entries.length > 0) {
    const rows = view.entries.map((entry) =>
      entry.type === "header" ? (
        <div className={CLASS.sectionHeader} key={`h-${entry.section}`} data-section={entry.section}>
          <Eyebrow>
            <span title={entry.label} className={styles.sectionLabel}>
              {entry.label}
            </span>
          </Eyebrow>
          {entry.action && (
            <Button variant="link" size="sm" data-testid={entry.action.testId} onClick={entry.action.onClick}>
              {entry.action.label}
            </Button>
          )}
        </div>
      ) : (
        <Row
          key={`r-${entry.index}`}
          item={entry.item}
          index={entry.index}
          query={query}
          active={entry.index === activeIndex}
          onActivate={onActivate}
        />
      ),
    );
    return mode === "search" && searchFailed ? (
      <>
        <InlineNotice tone="danger">Search failed</InlineNotice>
        {rows}
      </>
    ) : (
      <>
        {rows}
        {!view.items.length && <EmptyState size="compact" title="No matches" />}
      </>
    );
  }

  // No rows: the mode-specific placeholder.
  if (mode === "search") {
    if (searchFailed) return <InlineNotice tone="danger">Search failed</InlineNotice>;
    if (!query.trim()) return null;
    return <EmptyState size="compact" title="No matches" hint="Nothing in live, past, or this session." />;
  }
  if (mode === "command-filter") {
    return <EmptyState size="compact" title="No commands match" />;
  }
  // command-args
  if (selectedCommand?.args?.kind === "enum") {
    if (enumStatus === "loading") return <Skeleton lines={1} />;
    if (enumStatus === "error")
      return (
        <EmptyState
          size="compact"
          title="Couldn't load options"
          hint="Something went wrong. Close and reopen to retry."
        />
      );
    return <EmptyState size="compact" title="No matches" />;
  }
  // free-arg hint
  return (
    <EmptyState size="compact" title={query.trim() ? `press ↵ to run with: ${query}` : "type a value and press ↵"} />
  );
}

function Row({
  item,
  index,
  query,
  active,
  onActivate,
}: {
  item: PaletteItem;
  index: number;
  query: string;
  active: boolean;
  onActivate: (index: number) => void;
}) {
  // aria-disabled, never the disabled attribute: the row must stay focusable
  // and activatable so choosing it explains itself (activateCommand /
  // activateHandoff), or is refused in place by the needs-you guard in
  // activateResult, instead of swallowing the keystroke.
  const unavailable =
    (item.kind === "command" && item.command.unavailableReason !== undefined) ||
    (item.kind === "handoff" && (!item.hasFocusedSession || !item.composerAvailable)) ||
    (item.kind === "needsYou" && !item.choice.selectable) ||
    (item.kind === "searchOlder" && item.status === "unavailable");
  const nested = item.kind === "past" && item.row.nested;
  const indirect = item.kind === "past" && item.row.indirect;
  const className = [
    CLASS.row,
    nested && CLASS.rowNested,
    indirect && CLASS.rowIndirect,
    unavailable && CLASS.rowUnavailable,
  ]
    .filter(Boolean)
    .join(" ");
  return (
    <button
      type="button"
      id={`palette-row-${index}`}
      className={className}
      role="option"
      data-kind={item.kind}
      data-ref={item.kind === "needsYou" ? item.choice.summary.ref : undefined}
      data-refresh-state={item.kind === "needsYou" ? (item.choice.refreshState ?? undefined) : undefined}
      data-nested={nested || undefined}
      data-indirect={indirect || undefined}
      aria-selected={active}
      aria-disabled={unavailable || undefined}
      aria-busy={item.kind === "searchOlder" && item.status === "searching" ? "true" : undefined}
      onClick={() => onActivate(index)}
    >
      <RowContent item={item} query={query} />
    </button>
  );
}

function RowContent({ item, query }: { item: PaletteItem; query: string }) {
  if (item.kind === "command") {
    return (
      <>
        <span className={CLASS.glyph} aria-hidden="true">
          /
        </span>
        <span className={CLASS.title}>{item.command.title}</span>
        <span className={CLASS.cmdId}>/{item.command.id}</span>
        {/* The reason takes the hint's place rather than sitting beside it:
            on a row the user cannot run, why is the only thing worth the
            width. */}
        {item.command.unavailableReason ? (
          <span className={CLASS.unavailable}>{item.command.unavailableReason}</span>
        ) : (
          item.command.hint && <span className={CLASS.hint}>{item.command.hint}</span>
        )}
      </>
    );
  }
  if (item.kind === "arg") {
    return (
      <>
        <span className={CLASS.title}>{item.item.label || item.item.id}</span>
        {item.item.hint && <span className={CLASS.hint}>{item.item.hint}</span>}
      </>
    );
  }
  if (item.kind === "handoff") {
    if (!item.hasFocusedSession) {
      return (
        <>
          <span className={CLASS.glyph} aria-hidden="true">
            /
          </span>
          <span className={CLASS.title}>Focus a session to run this command</span>
          <span className={CLASS.hint}>{item.query}</span>
        </>
      );
    }
    if (!item.composerAvailable) {
      return (
        <>
          <span className={CLASS.glyph} aria-hidden="true">
            /
          </span>
          <span className={CLASS.title}>This session is managed by another agent</span>
          <span className={CLASS.hint}>{item.query}</span>
        </>
      );
    }
    return (
      <>
        <span className={CLASS.glyph} aria-hidden="true">
          /
        </span>
        <span className={CLASS.title}>Continue in the composer</span>
        <span className={CLASS.hint}>{item.query}</span>
      </>
    );
  }
  if (item.kind === "needsYou") {
    const refusal = needsYouRefusal(item.choice);
    const state = displayState(item.choice.summary);
    const askPending = item.choice.summary.ask_pending === true;
    const approvalPending = item.choice.summary.approval_pending === true;
    const awaitingAnswer = item.choice.summary.awaiting_answer === true;
    return (
      <>
        <StatusDot state={cadenceStateFor(state, { askPending, approvalPending, awaitingAnswer })} />
        <span className={CLASS.title}>{item.choice.summary.title}</span>
        {refusal ? <span className={CLASS.unavailable}>{refusal}</span> : <span className={CLASS.hint}>needs you</span>}
      </>
    );
  }
  if (item.kind === "findInSession") {
    return (
      <>
        <span className={CLASS.glyph} aria-hidden="true">
          ↳
        </span>
        <span className={CLASS.title}>Find in session</span>
        <span className={CLASS.hint}>Open in session Find</span>
      </>
    );
  }
  if (item.kind === "insession") {
    return (
      <>
        <span className={CLASS.glyph} aria-hidden="true">
          ↳
        </span>
        <span className={CLASS.snippet}>
          <Highlighted parts={item.match.snippet} hideLead />
        </span>
        <span className={CLASS.age}>turn {item.match.turn}</span>
      </>
    );
  }
  if (item.kind === "searchOlder") {
    return (
      <>
        <span className={CLASS.glyph} aria-hidden="true">
          ↑
        </span>
        <span className={CLASS.title}>
          {item.status === "searching" ? "Searching older messages…" : "Search older messages in this session"}
        </span>
        {item.status === "unavailable" && <span className={CLASS.unavailable}>unavailable</span>}
      </>
    );
  }
  if (item.kind === "past" && item.row.nested) {
    // A matching subagent: indented under its group's anchor, labelled so the
    // family reads at a glance. Its state dot would always be the neutral
    // ended one, so the nesting glyph speaks instead.
    return (
      <>
        <span className={CLASS.glyph} aria-hidden="true">
          ↳
        </span>
        <span className={CLASS.body}>
          <span className={CLASS.title}>
            <Highlighted parts={highlightParts(item.row.result.title, query)} />
          </span>
          {item.snippet && (
            <span className={CLASS.snippet}>
              <Highlighted parts={item.snippet} hideLead />
            </span>
          )}
        </span>
        <span className={CLASS.hint}>subagent</span>
        <SearchAge result={item.row.result} />
      </>
    );
  }
  // live / past / message: the title and project get <mark> around the query
  // match (§2.3, search.js:994-1013), and under the title a message snippet
  // shows the text that matched, when the hub sent one.
  const result = item.kind === "message" ? item.result : item.row.result;
  return (
    <>
      <StatusDot
        state={cadenceStateFor(displayState({ state: result.state, approval_pending: result.approvalPending }), {
          askPending: result.askPending === true,
          approvalPending: result.approvalPending === true,
          awaitingAnswer: result.awaitingAnswer === true,
        })}
      />
      <span className={CLASS.body}>
        <span className={CLASS.title}>
          <Highlighted parts={highlightParts(result.title, query)} />
        </span>
        {item.snippet && (
          <span className={CLASS.snippet}>
            <Highlighted parts={item.snippet} hideLead />
          </span>
        )}
      </span>
      <span className={CLASS.metadata}>
        <SearchAge result={result} />
        {result.project && (
          <span className={CLASS.project}>
            <Highlighted parts={highlightParts(result.project, query)} />
          </span>
        )}
      </span>
    </>
  );
}

// needsYouRefusal is the palette row's reason a needs-you choice cannot be
// activated, or undefined when it can. It reads the controller's structured
// refresh state, never the row's appearance. The copy matches #4846's
// NextNeedsYou.rowMeta; it stays local because that file is out of this
// follow-up's scope.
function needsYouRefusal(choice: NeedsYouChoice): string | undefined {
  if (choice.selectable) return undefined;
  if (choice.refreshState === "failed") return "Couldn't refresh";
  if (choice.refreshState === "refreshing") return "Refreshing";
  return undefined;
}
