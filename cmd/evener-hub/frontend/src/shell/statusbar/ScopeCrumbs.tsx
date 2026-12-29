import { ChevronRight, Ellipsis } from "lucide-react";
import { useAgentName } from "../../panes/zoom/agentName";
// The activity sidebar's scope breadcrumb: the path from the root session to
// the scope you're reading. Crumbs above the leaf open their session; the leaf
// is current text, never a link to itself.

import { useLayoutEffect, useMemo, useRef } from "react";
import { resolveThreadName } from "../../panes/session/threadTitle";
import { navigationStore, useNavigationStore } from "../../stores/navigation/store";
import { useThreadsStore } from "../../stores/threads";
import { Button } from "../../widgets";
import { requireClass } from "../../widgets/internal/requireClass";
import { openSessionByRef } from "../sessionPlacement";
import styles from "./scopeCrumbs.module.css";
import type { ScopeCrumb } from "./statusScope";

const CLASS = {
  hierarchy: requireClass(styles.hierarchy, "scopeCrumbs.module.css", "hierarchy"),
  crumbs: requireClass(styles.crumbs, "scopeCrumbs.module.css", "crumbs"),
  crumbWrap: requireClass(styles.crumbWrap, "scopeCrumbs.module.css", "crumbWrap"),
  crumbSep: requireClass(styles.crumbSep, "scopeCrumbs.module.css", "crumbSep"),
  crumbCurrent: requireClass(styles.crumbCurrent, "scopeCrumbs.module.css", "crumbCurrent"),
};

/** A scope's display title: the eligible loaded thread name, then the exact
 * navigation row's title, then the caller's fallback. Callers with an identity
 * fence pass its result as allowModelName so a stale image cannot name a scope.
 * Activity ancestor titles are session ids, not display names. */
export function useScopeTitle(ref: string, fallback: string, allowModelName = true): string {
  const name = useThreadsStore((state) => (allowModelName ? state.threads.get(ref)?.name : undefined));
  useNavigationStore((state) => state.resources);
  const navigation = navigationStore.getState();
  return useMemo(() => resolveThreadName(ref, name, navigation) ?? fallback, [name, ref, navigation, fallback]);
}

function ScopeCrumbLabel({
  crumb,
  depth,
  last,
  hierarchy,
  onNavigate,
}: {
  crumb: ScopeCrumb;
  depth: number;
  last: boolean;
  hierarchy: boolean;
  onNavigate?: (ref: string) => void;
}) {
  const threadTitle = useScopeTitle(crumb.ref, crumb.title);
  const title = useAgentName(crumb.ref) ?? threadTitle;
  const navigate = () => {
    if (onNavigate) {
      onNavigate(crumb.ref);
      return;
    }
    // An ancestor is always its live conversation: reuse an open session
    // pane for it, else open one at its route.
    openSessionByRef(crumb.ref);
  };
  return (
    <span
      className={CLASS.crumbWrap}
      style={hierarchy ? { marginInlineStart: `calc(var(--space-2) * ${Math.min(depth, 3)})` } : undefined}
    >
      {depth > 0 && !hierarchy ? <span className={CLASS.crumbSep}>›</span> : null}
      {last ? (
        <span className={CLASS.crumbCurrent} aria-current="page" title={title}>
          {title}
        </span>
      ) : (
        <Button variant="link" title={title} data-session-navigation-ref={crumb.ref} onClick={navigate}>
          {title}
        </Button>
      )}
    </span>
  );
}

export function ScopeCrumbs({
  path,
  hierarchy = false,
  compact = false,
  onNavigate,
}: {
  path: ScopeCrumb[];
  hierarchy?: boolean;
  compact?: boolean;
  onNavigate?: (ref: string) => void;
}) {
  useNavigationStore((state) => state.resources);
  const current = path.at(-1);
  const parent = path.at(-2);
  if (compact && current) {
    if (!parent)
      return (
        <div className={styles.phoneName}>
          <PathTitle crumb={current} />
        </div>
      );
    return <AgentPath key={current.ref} current={current} ancestors={path.slice(0, -1)} onNavigate={onNavigate} />;
  }
  return (
    <nav className={`${CLASS.crumbs}${hierarchy ? ` ${CLASS.hierarchy}` : ""}`} aria-label="Scope">
      {path.map((crumb, depth) => (
        <ScopeCrumbLabel
          key={crumb.ref}
          crumb={crumb}
          depth={depth}
          last={depth === path.length - 1}
          hierarchy={hierarchy}
          onNavigate={onNavigate}
        />
      ))}
    </nav>
  );
}

function PathTitle({ crumb }: { crumb: ScopeCrumb }) {
  const fallback = useScopeTitle(crumb.ref, crumb.title);
  const name = useAgentName(crumb.ref) ?? fallback;
  return <span title={name}>{name}</span>;
}

function AgentPath({
  current,
  ancestors,
  onNavigate,
}: {
  current: ScopeCrumb;
  ancestors: ScopeCrumb[];
  onNavigate?: (ref: string) => void;
}) {
  const ref = useRef<HTMLDetailsElement>(null);
  useLayoutEffect(() => {
    if (ancestors.length < 3) return;
    const element = ref.current;
    if (!element) return;
    const doc = element.ownerDocument;
    const dismiss = (e: Event) => {
      if (element.open && !element.contains(e.target as Node)) element.open = false;
    };
    const onEscape = (e: KeyboardEvent) => {
      if (!element.open || e.key !== "Escape") return;
      e.stopPropagation();
      e.preventDefault();
      element.open = false;
      element.querySelector("summary")?.focus();
    };
    doc.addEventListener("pointerdown", dismiss, true);
    doc.addEventListener("focusin", dismiss, true);
    doc.defaultView?.addEventListener("keydown", onEscape, true);
    return () => {
      doc.removeEventListener("pointerdown", dismiss, true);
      doc.removeEventListener("focusin", dismiss, true);
      doc.defaultView?.removeEventListener("keydown", onEscape, true);
    };
  }, [ancestors.length]);
  const top = ancestors[0];
  const parent = ancestors.at(-1);
  const middle = ancestors.slice(1, -1);
  const destination = (crumb: ScopeCrumb) => (
    <Button
      variant="quiet"
      size="sm"
      wrap
      key={crumb.ref}
      data-session-navigation-ref={crumb.ref}
      onClick={() => {
        if (ref.current) ref.current.open = false;
        if (onNavigate) onNavigate(crumb.ref);
        else openSessionByRef(crumb.ref);
      }}
    >
      <PathTitle crumb={crumb} />
    </Button>
  );
  return (
    <nav className={styles.agentPath} aria-label="Scope">
      <div className={styles.trail}>
        {top && destination(top)}
        {middle.length > 0 && (
          <>
            <ChevronRight size={13} aria-hidden />
            <details ref={ref}>
              <summary aria-label="Show intermediate agents" title="Show intermediate agents">
                <Ellipsis size={16} aria-hidden />
              </summary>
              <div className={styles.intermediate}>{middle.map(destination)}</div>
            </details>
          </>
        )}
        {parent && parent !== top && (
          <>
            <ChevronRight size={13} aria-hidden />
            {destination(parent)}
          </>
        )}
      </div>
      <div className={styles.currentName} aria-current="page">
        <PathTitle crumb={current} />
      </div>
    </nav>
  );
}
