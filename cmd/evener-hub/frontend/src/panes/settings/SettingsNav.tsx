import { useId, useState } from "react";
import { isIMECompositionKeydown } from "../../keybindings/dispatcher";
import { iPhoneHost } from "../../shell/iPhoneHost";
import { useIsMobile } from "../../shell/useIsMobile";
import { Chevron, EmptyState, Eyebrow, Input, ListRow } from "../../widgets";
import { requireClass } from "../../widgets/internal/requireClass";
import {
  matchesSettingsSection,
  SETTINGS_CLUSTERS,
  SETTINGS_SECTIONS,
  type SettingsSection,
  settingsEnterTarget,
} from "./sections";
import styles from "./settings.module.css";

export interface SettingsNavProps {
  /** null on the mobile list view - no row is "current" when no content
   * sits beside the list for a highlight to refer to. */
  activeId: string | null;
  onNavigate: (sectionId: string) => void;
}

const CLASS = {
  nav: requireClass(styles.nav, "settings.module.css", "nav"),
  filterRow: requireClass(styles.filterRow, "settings.module.css", "filterRow"),
  clusterHeader: requireClass(styles.clusterHeader, "settings.module.css", "clusterHeader"),
  clusterRows: requireClass(styles.clusterRows, "settings.module.css", "clusterRows"),
  clusterRowsGrouped: requireClass(styles.clusterRowsGrouped, "settings.module.css", "clusterRowsGrouped"),
  navRow: requireClass(styles.navRow, "settings.module.css", "navRow"),
  linkChevron: requireClass(styles.linkChevron, "settings.module.css", "linkChevron"),
};

function NavLink({
  section,
  hint,
  active,
  onNavigate,
}: {
  section: SettingsSection;
  hint?: string;
  active: boolean;
  onNavigate: (id: string) => void;
}) {
  const hintId = useId();
  return (
    <div className={CLASS.navRow} data-nav-section={section.id}>
      <ListRow
        variant="plain"
        aria-current={active ? "page" : undefined}
        onSelect={() => onNavigate(section.id)}
        label={section.label}
        aria-label={hint ? section.label : undefined}
        aria-describedby={hint ? hintId : undefined}
        meta={hint ? <span id={hintId}>{hint}</span> : undefined}
      />
      <span className={CLASS.linkChevron} aria-hidden="true" data-testid="settings-nav-chevron">
        <Chevron direction="right" size={16} />
      </span>
    </div>
  );
}

/**
 * Task groups in metadata order. Filter state stays here so mobile
 * drill-in and Back preserve it. Empty groups disappear from results.
 */
export function SettingsNav({ activeId, onNavigate }: SettingsNavProps) {
  const [filter, setFilter] = useState("");
  const isMobile = useIsMobile();

  const isIPhone = !!iPhoneHost();
  const matching = SETTINGS_SECTIONS.filter((section) => matchesSettingsSection(section, filter, isIPhone));

  return (
    <nav aria-label="Settings sections" className={CLASS.nav} data-settings-nav="">
      <div className={CLASS.filterRow}>
        <Input
          type="search"
          aria-label="Filter settings"
          value={filter}
          onChange={(event) => setFilter(event.target.value)}
          placeholder="Search settings"
          onKeyDown={(event) => {
            if (event.defaultPrevented || isIMECompositionKeydown(event.nativeEvent)) return;
            if (event.key === "Enter") {
              const target = settingsEnterTarget(matching, filter);
              if (!target) return;
              event.preventDefault();
              onNavigate(target.id);
            } else if (event.key === "Escape" && filter) {
              event.preventDefault();
              setFilter("");
            }
          }}
        />
      </div>
      {matching.length === 0 && (
        <div role="status">
          <EmptyState
            size="compact"
            reason="empty"
            title="No matching settings"
            hint="Try a control name, such as font or marketplace."
          />
        </div>
      )}
      {SETTINGS_CLUSTERS.map((cluster) => {
        const sections = matching.filter((section) => section.cluster === cluster.id);
        if (sections.length === 0) return null;
        return (
          <div key={cluster.id}>
            <div className={CLASS.clusterHeader} data-section={cluster.id}>
              <Eyebrow>{cluster.label}</Eyebrow>
            </div>
            <div className={isMobile ? CLASS.clusterRowsGrouped : CLASS.clusterRows}>
              {sections.map((section) => (
                <NavLink
                  key={section.id}
                  section={section}
                  hint={filter.trim() ? section.searchHint : undefined}
                  active={section.id === activeId}
                  onNavigate={onNavigate}
                />
              ))}
            </div>
          </div>
        );
      })}
    </nav>
  );
}
