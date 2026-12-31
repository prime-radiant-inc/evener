import type { SessionURL, ThreadModel } from "@evener/appwire-client";
import { fileURLToPath } from "@evener/appwire-client/docContent";
import FileText from "lucide-react/icons/file-text";
import Globe from "lucide-react/icons/globe";
import LinkGlyph from "lucide-react/icons/link";
import { type JSX, type MouseEvent as ReactMouseEvent, useMemo, useState } from "react";
import { EmptyState, Eyebrow, Input, isWebHref, SegmentedControl } from "../../../widgets";
import { requireClass } from "../../../widgets/internal/requireClass";
import { openDocBeside } from "../../doc/openDoc";
import { fileBesideReference } from "../transcript/fileOpenBeside";
import { ActivityTime, type ActivityTimeValue, unixSecondsActivityTime } from "./activityTime";
import styles from "./sessionlinkssection.module.css";

/** A `file://` link can open in-app beside the transcript; every other href is web. */
function isFileHref(href: string): boolean {
  return /^file:\/\//.test(href);
}

type LinksOrderMode = "recent" | "grouped";
type LinkCategory = "Artifacts & Docs" | "Pull Requests" | "Issues" | "Local files" | "Other links";

interface PreparedLink {
  entry: SessionURL;
  category: LinkCategory;
  categoryLower: string;
  labelLower: string;
  urlLower: string;
  addedTime: ActivityTimeValue | undefined;
}

const CATEGORY_ORDER: readonly LinkCategory[] = [
  "Artifacts & Docs",
  "Pull Requests",
  "Issues",
  "Local files",
  "Other links",
];

const MODE_OPTIONS: readonly { value: LinksOrderMode; label: string }[] = [
  { value: "recent", label: "Recent" },
  { value: "grouped", label: "Grouped" },
];

const CLASS = {
  root: requireClass(styles.root, "sessionlinkssection.module.css", "root"),
  toolbar: requireClass(styles.toolbar, "sessionlinkssection.module.css", "toolbar"),
  filterWrap: requireClass(styles.filterWrap, "sessionlinkssection.module.css", "filterWrap"),
  groups: requireClass(styles.groups, "sessionlinkssection.module.css", "groups"),
  group: requireClass(styles.group, "sessionlinkssection.module.css", "group"),
  groupHeader: requireClass(styles.groupHeader, "sessionlinkssection.module.css", "groupHeader"),
  groupCount: requireClass(styles.groupCount, "sessionlinkssection.module.css", "groupCount"),
  list: requireClass(styles.list, "sessionlinkssection.module.css", "list"),
  link: requireClass(styles.link, "sessionlinkssection.module.css", "link"),
  row: requireClass(styles.row, "sessionlinkssection.module.css", "row"),
  glyph: requireClass(styles.glyph, "sessionlinkssection.module.css", "glyph"),
  label: requireClass(styles.label, "sessionlinkssection.module.css", "label"),
  time: requireClass(styles.time, "sessionlinkssection.module.css", "time"),
};

// A web address leaves the app for a new tab; a local file cannot, so its row
// opens the document beside the session instead (see renderItem).
const NEW_TAB = { target: "_blank", rel: "noopener noreferrer" } as const;

/** A document for a local file, the web for a web address, a link for any
 * other scheme. Saved links can be agent-authored, so the glyph never fetches
 * a site's favicon: inspecting a link must stay local. */
function linkGlyph(url: string): JSX.Element {
  const Glyph = isFileHref(url) ? FileText : isWebHref(url) ? Globe : LinkGlyph;
  return (
    <span className={CLASS.glyph}>
      <Glyph size={16} aria-hidden="true" />
    </span>
  );
}

function linkCategory(rawUrl: string): LinkCategory {
  if (isFileHref(rawUrl)) return "Local files";
  try {
    const parsed = new URL(rawUrl);
    const host = parsed.hostname.toLowerCase();
    const path = parsed.pathname.toLowerCase();
    if (/\/(?:pull|pulls|merge_requests)\b/.test(path) || /\/pr\/\d+/.test(path)) {
      return "Pull Requests";
    }
    if (/\/(?:issues|issue)\b/.test(path)) {
      return "Issues";
    }
    if (
      host.startsWith("artifacts.") ||
      host.startsWith("docs.") ||
      host.includes("notion.") ||
      host.includes("wiki.") ||
      path.startsWith("/p/") ||
      path.startsWith("/docs/") ||
      path.startsWith("/doc/") ||
      path.endsWith(".md")
    ) {
      return "Artifacts & Docs";
    }
    return "Other links";
  } catch {
    return "Other links";
  }
}

function prepareLinksByRecency(urls: readonly SessionURL[]): PreparedLink[] {
  return urls
    .map((entry, index) => ({ entry, index }))
    .sort((a, b) => {
      const aTime = a.entry.addedAt ?? -1;
      const bTime = b.entry.addedAt ?? -1;
      if (aTime !== bTime) return bTime - aTime;
      return b.index - a.index;
    })
    .map(({ entry }) => {
      const category = linkCategory(entry.url);
      return {
        entry,
        category,
        categoryLower: category.toLowerCase(),
        labelLower: (entry.label ?? "").toLowerCase(),
        urlLower: entry.url.toLowerCase(),
        addedTime: unixSecondsActivityTime(entry.addedAt, "added"),
      };
    });
}

/** Dedicated Overview Links view: switch between recency and grouped
 * categories, filter by label/URL/category, and render clean hover-underlined
 * labels, each with a glyph and its relative added time under the label when
 * available, keeping the exact destination in the native tooltip. */
export function SessionLinksSection({
  sessionRef,
  model,
  sourcePaneId,
  now = Date.now(),
}: {
  sessionRef: string;
  model: ThreadModel;
  sourcePaneId?: string;
  now?: number;
}): JSX.Element {
  const [mode, setMode] = useState<LinksOrderMode>("grouped");
  const [query, setQuery] = useState("");

  const preparedLinks = useMemo(() => prepareLinksByRecency(model.sessionUrls), [model.sessionUrls]);

  const normalizedQuery = query.trim().toLowerCase();
  const filteredLinks = useMemo(() => {
    if (!normalizedQuery) return preparedLinks;
    return preparedLinks.filter(
      (item) =>
        item.labelLower.includes(normalizedQuery) ||
        item.urlLower.includes(normalizedQuery) ||
        item.categoryLower.includes(normalizedQuery),
    );
  }, [preparedLinks, normalizedQuery]);

  const groupedLinks = useMemo(() => {
    if (mode !== "grouped") return [];
    const buckets = new Map<LinkCategory, PreparedLink[]>();
    for (const item of filteredLinks) {
      const list = buckets.get(item.category);
      if (list) list.push(item);
      else buckets.set(item.category, [item]);
    }
    return CATEGORY_ORDER.flatMap((category) => {
      const items = buckets.get(category);
      return items && items.length > 0 ? [{ category, items }] : [];
    });
  }, [filteredLinks, mode]);

  if (model.sessionUrls.length === 0) {
    return (
      <div className={CLASS.root}>
        <EmptyState size="compact" title="No saved links" />
      </div>
    );
  }

  function renderItem({ entry, addedTime }: PreparedLink) {
    const title = entry.label || entry.url;
    const content = (
      <>
        {linkGlyph(entry.url)}
        <span className={CLASS.label} data-destination={title !== entry.url ? entry.url : undefined}>
          {title}
        </span>
        {addedTime ? (
          <span className={CLASS.time}>
            <ActivityTime value={addedTime} now={now} />
          </span>
        ) : null}
      </>
    );

    const web = isWebHref(entry.url);
    const reference =
      isFileHref(entry.url) && sourcePaneId !== undefined
        ? fileBesideReference(fileURLToPath(entry.url), model.cwd, {
            artifactsDir: model.artifactsDir,
            scratchDir: model.scratchDir,
          })
        : undefined;
    // A served local file opens beside the session from its own row, as a
    // transcript file link does: a plain click or Enter opens it, while a
    // modified or middle click stays prevented and does nothing, since the
    // browser cannot navigate to file://.
    const fileOpen =
      reference !== undefined && sourcePaneId !== undefined
        ? {
            onClick: (event: ReactMouseEvent<HTMLAnchorElement>) => {
              event.preventDefault();
              if (event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return;
              openDocBeside({ session: sessionRef, reference, sourcePaneId });
            },
            onAuxClick: (event: ReactMouseEvent<HTMLAnchorElement>) => {
              if (event.button === 1) event.preventDefault();
            },
          }
        : undefined;

    if (web || fileOpen !== undefined) {
      return (
        <li key={entry.id} data-link-url={entry.url}>
          <a
            className={CLASS.link}
            data-testid={`about-link-${entry.id}`}
            href={entry.url}
            title={entry.url}
            {...(fileOpen ?? NEW_TAB)}
          >
            {content}
          </a>
        </li>
      );
    }

    return (
      <li key={entry.id} data-link-url={entry.url}>
        <div className={CLASS.row} data-testid={`about-link-${entry.id}`} title={entry.url}>
          {content}
        </div>
      </li>
    );
  }

  let listContent: JSX.Element;
  if (filteredLinks.length === 0) {
    listContent = <EmptyState size="compact" title="No matching links" />;
  } else if (mode === "recent") {
    listContent = (
      <ul className={CLASS.list} aria-label="Session links">
        {filteredLinks.map((item) => renderItem(item))}
      </ul>
    );
  } else {
    listContent = (
      <section className={CLASS.groups} aria-label="Session links">
        {groupedLinks.map(({ category, items }) => (
          <section key={category} className={CLASS.group}>
            <div className={CLASS.groupHeader}>
              <Eyebrow as="h3">{category}</Eyebrow>
              <span className={CLASS.groupCount}>{items.length}</span>
            </div>
            <ul className={CLASS.list}>{items.map((item) => renderItem(item))}</ul>
          </section>
        ))}
      </section>
    );
  }

  return (
    <div className={CLASS.root}>
      <div className={CLASS.toolbar}>
        <div className={CLASS.filterWrap}>
          <Input
            type="search"
            fill
            value={query}
            onChange={(event) => setQuery(event.target.value)}
            placeholder="Filter links…"
            aria-label="Filter links"
          />
        </div>
        <SegmentedControl<LinksOrderMode>
          label="Link order"
          hideLabel
          size="sm"
          value={mode}
          onChange={setMode}
          options={MODE_OPTIONS}
        />
      </div>

      {listContent}
    </div>
  );
}
