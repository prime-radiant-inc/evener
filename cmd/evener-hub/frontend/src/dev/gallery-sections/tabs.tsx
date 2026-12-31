import { useId, useState } from "react";
import { SidebarTab, type TabOption, Tabs } from "../../widgets";
import { GallerySection } from "../GallerySection";
import styles from "../gallery-section.module.css";

const FILTERS = [
  ["All", null],
  ["Needs you", 3],
  ["Working", 12],
  ["Waiting", 2],
  ["Idle", 3],
] as const;
const OVERVIEW = ["About", "Links", "Agents", "Jobs", "Watches", "Tasks"];

const SIMPLE_OPTIONS: readonly TabOption[] = [
  { value: "details", label: "Details" },
  { value: "history", label: "History" },
  { value: "raw", label: "Raw" },
];

function SidebarExamples() {
  const [filter, setFilter] = useState("All");
  const [tab, setTab] = useState("About");
  const id = useId();
  return (
    <>
      <fieldset aria-label="Session status" className={styles.sidebarTabs}>
        {FILTERS.map(([name, count]) => (
          <SidebarTab key={name} aria-pressed={filter === name} onClick={() => setFilter(name)}>
            {name} {count !== null && <span>{count}</span>}
          </SidebarTab>
        ))}
      </fieldset>
      <div role="tablist" aria-label="Overview" className={styles.sidebarTabs}>
        {OVERVIEW.map((name) => (
          <SidebarTab
            key={name}
            id={id + name}
            role="tab"
            aria-selected={tab === name}
            aria-controls={id}
            onClick={() => setTab(name)}
          >
            {name}
          </SidebarTab>
        ))}
      </div>
      <div role="tabpanel" id={id} aria-labelledby={id + tab}>
        {tab} · {filter}
      </div>
    </>
  );
}

function InteractiveSimpleTabs() {
  const [value, setValue] = useState("details");
  return <Tabs label="Inspector view" value={value} options={SIMPLE_OPTIONS} onChange={setValue} />;
}

export default function TabsSection() {
  return (
    <GallerySection
      title="Tabs"
      note="SidebarTab filters Sessions and switches Overview panels. Tabs switches inspector views. Try Left, Right, Home and End."
    >
      <div className={styles.tabExample}>
        <SidebarExamples />
        <InteractiveSimpleTabs />
      </div>
    </GallerySection>
  );
}
