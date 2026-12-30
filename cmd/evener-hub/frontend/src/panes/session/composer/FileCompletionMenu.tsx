import { type FileSearchItem, matchFileMentionPositions } from "@evener/appwire-client";
import { FileText, Folder } from "lucide-react";
import { type ReactNode, useEffect, useMemo, useRef } from "react";
import { Loader } from "../../../widgets";
import { ListboxOption } from "../../../widgets/internal/listbox";
import { requireClass } from "../../../widgets/internal/requireClass";
import styles from "./filecompletionmenu.module.css";

const option = requireClass(styles.option, "filecompletionmenu.module.css", "option");
const optionActive = requireClass(styles.optionActive, "filecompletionmenu.module.css", "optionActive");
const EMPTY_POSITION_SET = new Set<number>();

export function fileOptionId(listboxId: string, index: number): string {
  return `${listboxId}-opt-${index}`;
}

export interface FileCompletionMenuProps {
  id: string;
  query: string;
  items: FileSearchItem[];
  highlightedIndex: number;
  placement?: "above" | "below";
  showLoader: boolean;
  truncated: boolean;
  onSelect: (item: FileSearchItem) => void;
}

function renderHighlightedSegment(text: string, baseOffset: number, matched: Set<number>): ReactNode[] {
  if (text.length === 0) return [];
  const runs: Array<{ text: string; active: boolean; offset: number }> = [];
  let runStart = 0;
  let runActive = matched.has(baseOffset);
  for (let i = 1; i < text.length; i += 1) {
    const active = matched.has(baseOffset + i);
    if (active !== runActive) {
      runs.push({ text: text.slice(runStart, i), active: runActive, offset: baseOffset + runStart });
      runStart = i;
      runActive = active;
    }
  }
  runs.push({ text: text.slice(runStart), active: runActive, offset: baseOffset + runStart });

  return runs.map((run) =>
    run.active ? (
      <span key={run.offset} className={styles.match}>
        {run.text}
      </span>
    ) : (
      run.text
    ),
  );
}

export function FileCompletionMenu({
  id,
  query,
  items,
  highlightedIndex,
  placement = "above",
  showLoader,
  truncated,
  onSelect,
}: FileCompletionMenuProps) {
  const listboxRef = useRef<HTMLUListElement>(null);
  const positionSets = useMemo(
    () =>
      items.map((item) => {
        const positions = matchFileMentionPositions(item.path, query);
        return positions.length === 0 ? EMPTY_POSITION_SET : new Set(positions);
      }),
    [items, query],
  );

  useEffect(() => {
    if (highlightedIndex < 0 || items.length === 0) return;
    const doc = listboxRef.current?.ownerDocument ?? document;
    doc.getElementById(fileOptionId(id, highlightedIndex))?.scrollIntoView?.({ block: "nearest" });
  }, [highlightedIndex, id, items.length]);

  return (
    <ul
      ref={listboxRef}
      // biome-ignore lint/a11y/noNoninteractiveElementToInteractiveRole: virtual focus stays in the editor
      role="listbox"
      id={id}
      aria-label="Files"
      className={placement === "below" ? `${styles.listbox} ${styles.below}` : styles.listbox}
      data-placement={placement}
      data-testid="composer-file-menu"
    >
      {items.map((item, index) => {
        const active = index === highlightedIndex;
        const displayPath = item.kind === "dir" ? `${item.path}/` : item.path;
        const lastSlash = item.path.lastIndexOf("/");
        const dirPart = lastSlash >= 0 ? item.path.slice(0, lastSlash) : "";
        const baseStart = lastSlash >= 0 ? lastSlash + 1 : 0;
        const basePart = displayPath.slice(baseStart);
        const posSet = positionSets[index] ?? EMPTY_POSITION_SET;

        return (
          <ListboxOption
            key={item.path}
            id={fileOptionId(id, index)}
            selected={active}
            active={active}
            className={option}
            activeClassName={optionActive}
            onSelect={() => onSelect(item)}
          >
            {item.kind === "dir" ? <Folder aria-hidden size={16} /> : <FileText aria-hidden size={16} />}
            <span className={styles.basename}>{renderHighlightedSegment(basePart, baseStart, posSet)}</span>
            {dirPart && <span className={styles.directory}>{renderHighlightedSegment(dirPart, 0, posSet)}</span>}
          </ListboxOption>
        );
      })}
      {showLoader && items.length === 0 && (
        <li className={styles.loaderRow}>
          <Loader label="Searching files" />
        </li>
      )}
      {truncated && items.length > 0 && (
        <li role="note" className={styles.status}>
          Showing top matches from the first 25,000 scanned paths; keep typing to narrow.
        </li>
      )}
    </ul>
  );
}
