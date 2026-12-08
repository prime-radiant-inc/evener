// /dev/plugins-mockups: design mockups for the plugins UI unification -
// settings (Installed + Browse), the plugin detail sheet, and the session
// launcher's plugin list. Everything renders from the REAL widgets and the
// REAL section styles with fixture data, so what you react to here is what
// the implementation would look like. Nothing is live and nothing persists:
// every action is inert except reopening a sheet or expanding a contents
// list. Dev build only - see App.tsx, which gates this route (and this
// module's import) behind import.meta.env.DEV.
//
// Fixture provenance: installed plugin names, versions, descriptions,
// statuses and component inventories were enumerated from this machine's
// real install set on 2026-11-08; catalog entries come from the real
// marketplace indexes. Contents shown for NOT-YET-INSTALLED plugins are
// illustrative - that read does not exist yet (open question 2).

import type { PluginEntry } from "@evener/appwire-client";
import { type ReactElement, type ReactNode, useId, useState } from "react";
import { CatalogPluginRow as SharedCatalogPluginRow } from "../panes/plugins/PluginRow";
import { countsSummary as pluginCountsSummary } from "../panes/plugins/pluginCounts";
import { pluginStatusChips } from "../panes/plugins/pluginStatusChips";
import {
  MARKETPLACE_SOURCE_OPTIONS,
  type MarketplaceSourceKind,
} from "../panes/settings/sections/marketplacesPlugins/marketplaceEdit";
import mpStyles from "../panes/settings/sections/marketplacesPlugins/marketplacesPlugins.module.css";
import psStyles from "../panes/spawn/pluginSelection.module.css";
import {
  Badge,
  Button,
  Card,
  Chip,
  ConfirmDialog,
  Disclosure,
  EmptyState,
  Eyebrow,
  FormRow,
  InlineNotice,
  Input,
  ListRow,
  PropertyList,
  type PropertyListRow,
  RadioGroup,
  SegmentedControl,
  type SegmentedControlOption,
  Sheet,
  StatusDot,
  Switch,
} from "../widgets";
import dialogStyles from "../widgets/dialog/dialog.module.css";
import { OverlayPortalContext } from "../widgets/dialog/OverlayPanel";
import sheetStyles from "../widgets/sheet/sheet.module.css";
import styles from "./plugins-mockups.module.css";

type SheetMode = "installed" | "catalog";

interface MockContents {
  skills: string[];
  agents: string[];
  commands: string[];
  hooks: string[];
  mcpServers: string[];
}

interface MockPlugin {
  name: string;
  marketplace: string;
  /** "" when the catalog does not carry one (pre-install). */
  version: string;
  description: string;
  installed: boolean;
  enabled: boolean;
  autoUpgrade: boolean;
  broken: boolean;
  updateAvailable: boolean;
  source: string;
  author?: string;
  category?: string;
  /** Launcher rows only: whether this launch includes the plugin. */
  selected?: boolean;
  contents: MockContents;
}

const SUPERPOWERS_CHROME: MockPlugin = {
  name: "superpowers-chrome",
  marketplace: "superpowers-marketplace",
  version: "3.3.0",
  description:
    "BETA: VERY LIGHTLY TESTED - Direct Chrome DevTools Protocol access via 'browsing' skill. Skill mode (17 CLI commands) plus an MCP server for tools-style clients.",
  installed: true,
  enabled: true,
  autoUpgrade: true,
  broken: false,
  updateAvailable: false,
  source: "github.com/obra/superpowers-marketplace",
  contents: { skills: ["browsing"], agents: ["browser-user"], commands: [], hooks: [], mcpServers: ["chrome"] },
};

const PRIMERADIANT_OPS: MockPlugin = {
  name: "primeradiant-ops",
  marketplace: "primeradiant",
  version: "2.9.1",
  description: "Prime Radiant AWS operations and infrastructure management",
  installed: true,
  enabled: true,
  autoUpgrade: true,
  broken: false,
  updateAvailable: false,
  source: "github.com/prime-radiant-inc/cc-plugin-primeradiant-ops",
  contents: {
    skills: [
      "access-and-secrets",
      "aws-infrastructure",
      "eod-summary",
      "gws-workspace",
      "htmx",
      "implementing-features",
      "interviewer",
      "linear-ticket-lifecycle",
      "local-dev",
      "maintaining-project-map",
      "observability",
      "par",
      "production-engineering",
      "prompt-mining",
      "provisioning-coworker-accounts",
      "quorum-appliance-remote-run",
      "release-engineering",
      "sen",
      "sen-cli",
      "session-sync",
      "shepherd-pr",
      "tailscale",
      "terminus",
      "terraform",
      "using-git-spice",
      "using-slack-at-prime-radiant",
    ],
    agents: [],
    commands: [],
    hooks: [],
    mcpServers: [],
  },
};

const DESIGN: MockPlugin = {
  name: "design",
  marketplace: "knowledge-work-plugins",
  version: "1.2.0",
  description:
    "Accelerate design workflows - critique, design system management, UX writing, accessibility audits, research synthesis",
  installed: true,
  enabled: false,
  autoUpgrade: true,
  broken: false,
  updateAvailable: false,
  source: "github.com/anthropics/knowledge-work-plugins",
  contents: {
    skills: [
      "accessibility-review",
      "design-critique",
      "design-handoff",
      "design-system",
      "research-synthesis",
      "user-research",
      "ux-copy",
    ],
    agents: [],
    commands: [],
    hooks: [],
    mcpServers: ["asana", "atlassian", "figma", "gmail", "google calendar", "intercom", "linear", "notion", "slack"],
  },
};

const CLAUDE_SESSION_DRIVER: MockPlugin = {
  name: "claude-session-driver",
  marketplace: "superpowers-marketplace",
  version: "4.0.1",
  description: "Launch, control, and monitor other Claude Code sessions as workers via tmux",
  installed: true,
  enabled: false,
  autoUpgrade: true,
  broken: false,
  updateAvailable: true,
  source: "github.com/obra/superpowers-marketplace",
  contents: { skills: ["driving-claude-code-sessions"], agents: [], commands: [], hooks: [], mcpServers: [] },
};

const ELEMENTS_OF_STYLE: MockPlugin = {
  name: "elements-of-style",
  marketplace: "superpowers-marketplace",
  version: "1.0.0",
  description: "Writing guidance based on William Strunk Jr.'s The Elements of Style (1918)",
  installed: true,
  enabled: true,
  autoUpgrade: false,
  broken: false,
  updateAvailable: false,
  source: "github.com/obra/superpowers-marketplace",
  contents: { skills: ["writing-clearly-and-concisely"], agents: [], commands: [], hooks: [], mcpServers: [] },
};

const SUPERPOWERS: MockPlugin = {
  name: "superpowers",
  marketplace: "superpowers-marketplace",
  version: "7.0.2",
  description: "Core skills library for Claude Code: TDD, debugging, collaboration patterns, and proven techniques",
  installed: true,
  enabled: true,
  autoUpgrade: true,
  broken: false,
  updateAvailable: false,
  source: "github.com/obra/superpowers-marketplace",
  contents: {
    skills: [
      "brainstorming",
      "diagnosing-superpowers",
      "dispatching-parallel-agents",
      "executing-plans",
      "finishing-a-development-branch",
      "receiving-code-review",
      "requesting-code-review",
      "subagent-driven-development",
      "systematic-debugging",
      "test-driven-development",
      "using-git-worktrees",
      "using-superpowers",
      "verification-before-completion",
      "writing-plans",
      "writing-skills",
    ],
    agents: [],
    commands: [],
    hooks: [],
    mcpServers: [],
  },
};

const ITERATIVE_DEVELOPMENT: MockPlugin = {
  name: "iterative-development",
  marketplace: "prime-radiant-marketplace",
  version: "0.1.0",
  description:
    "An iterative implementation methodology that pairs with superpowers. Extracts requirements with proof obligations, runs red-green iterations, audits progress.",
  installed: true,
  enabled: true,
  autoUpgrade: false,
  broken: false,
  updateAvailable: false,
  source: "github.com/prime-radiant-inc/prime-radiant-marketplace",
  contents: {
    skills: [
      "auditing-progress",
      "extracting-requirements",
      "implementing-tasks",
      "iterative-development",
      "running-an-iteration",
      "scoping-the-simplest-core",
    ],
    agents: [],
    commands: [],
    hooks: [],
    mcpServers: [],
  },
};

const EPISODIC_MEMORY: MockPlugin = {
  name: "episodic-memory",
  marketplace: "superpowers-marketplace",
  version: "",
  description:
    "Semantic search for Claude Code and Codex conversations. Remember past discussions, decisions, and codebases across sessions.",
  installed: false,
  enabled: false,
  autoUpgrade: false,
  broken: false,
  updateAvailable: false,
  source: "github.com/obra/superpowers-marketplace",
  contents: {
    skills: ["conversation-search", "memory-recall"],
    agents: [],
    commands: [],
    hooks: [],
    mcpServers: ["episodic-memory"],
  },
};

const DOUBLE_SHOT_LATTE: MockPlugin = {
  name: "double-shot-latte",
  marketplace: "superpowers-marketplace",
  version: "",
  description:
    "Stop 'Would you like me to continue?' interruptions. Automatically evaluates whether a continuation is wanted and just keeps going.",
  installed: false,
  enabled: false,
  autoUpgrade: false,
  broken: false,
  updateAvailable: false,
  source: "github.com/obra/superpowers-marketplace",
  contents: { skills: ["continuation-policy"], agents: [], commands: [], hooks: [], mcpServers: [] },
};

const GREENFIELD: MockPlugin = {
  name: "greenfield",
  marketplace: "prime-radiant-marketplace",
  version: "",
  description: "Reverse engineer clean behavioral specs from any codebase.",
  installed: false,
  enabled: false,
  autoUpgrade: false,
  broken: false,
  updateAvailable: false,
  source: "github.com/prime-radiant-inc/prime-radiant-marketplace",
  contents: { skills: ["greenfield"], agents: [], commands: [], hooks: [], mcpServers: [] },
};

const TOOLSMITH: MockPlugin = {
  name: "toolsmith",
  marketplace: "prime-radiant-marketplace",
  version: "",
  description:
    "Stops agents from writing throwaway helper scripts: agents check a shared tool chest of proven scripts first.",
  installed: false,
  enabled: false,
  autoUpgrade: false,
  broken: false,
  updateAvailable: false,
  source: "github.com/prime-radiant-inc/prime-radiant-marketplace",
  contents: { skills: ["toolsmith"], agents: [], commands: [], hooks: [], mcpServers: [] },
};

const ATLASSIAN: MockPlugin = {
  name: "atlassian",
  marketplace: "claude-plugins-official",
  version: "",
  description:
    "Connect to Atlassian products including Jira and Confluence. Search and create issues, access data, and automate workflows.",
  installed: false,
  enabled: false,
  autoUpgrade: false,
  broken: false,
  updateAvailable: false,
  source: "github.com/anthropics/claude-plugins-official",
  author: "Atlassian",
  category: "productivity",
  contents: { skills: [], agents: [], commands: [], hooks: [], mcpServers: ["jira", "confluence"] },
};

const INSTALLED: MockPlugin[] = [
  SUPERPOWERS_CHROME,
  SUPERPOWERS,
  PRIMERADIANT_OPS,
  DESIGN,
  ITERATIVE_DEVELOPMENT,
  ELEMENTS_OF_STYLE,
  CLAUDE_SESSION_DRIVER,
];

const LAUNCHER: MockPlugin[] = [
  { ...SUPERPOWERS, selected: true },
  { ...SUPERPOWERS_CHROME, selected: true },
  { ...DESIGN, selected: true },
  { ...CLAUDE_SESSION_DRIVER, selected: false },
];

const BROWSE_TREES: { marketplace: string; plugins: MockPlugin[] }[] = [
  {
    marketplace: "superpowers-marketplace",
    plugins: [SUPERPOWERS_CHROME, EPISODIC_MEMORY, DOUBLE_SHOT_LATTE, ELEMENTS_OF_STYLE],
  },
  {
    marketplace: "prime-radiant-marketplace",
    plugins: [ITERATIVE_DEVELOPMENT, GREENFIELD, TOOLSMITH],
  },
  {
    marketplace: "claude-plugins-official",
    plugins: [ATLASSIAN],
  },
];

// Adapters from this mockup's proposed view model to the production plugin
// vocabulary. MockPlugin is design-only (no production PluginView type exists
// yet), so the shape crossing is here while the labels, tones, order, and
// pluralization stay owned by the production helpers.
function countsSummary(contents: MockContents): string {
  return pluginCountsSummary(
    contents.skills.length,
    contents.agents.length,
    contents.commands.length,
    contents.hooks.length,
    contents.mcpServers.length,
  );
}

function statusChips(plugin: MockPlugin): ReactElement[] {
  const entry: PluginEntry = {
    plugin: plugin.name,
    marketplace: plugin.marketplace,
    version: plugin.version,
    enabled: plugin.enabled,
    autoUpgrade: plugin.autoUpgrade,
    broken: plugin.broken,
    installPath: "",
    installedAt: 0,
    lastUpdated: 0,
    updateAvailable: plugin.updateAvailable,
  };
  return pluginStatusChips(entry);
}

function dotState(plugin: MockPlugin): "idle" | "failed" | "ended" {
  if (plugin.broken) return "failed";
  if (!plugin.enabled) return "ended";
  return "idle";
}

// ---------------------------------------------------------------------------
// The proposed shared row: one ListRow composition rendered by every plugin
// surface. Context supplies the leading dot (installed only), the chips
// (status, or "installed" on a catalog row), and the meta line.
// ---------------------------------------------------------------------------

function InstalledPluginRow({ plugin }: { plugin: MockPlugin }) {
  return (
    <ListRow
      leading={<StatusDot state={dotState(plugin)} />}
      label={plugin.name}
      chips={statusChips(plugin).length > 0 ? statusChips(plugin) : undefined}
      meta={`@ ${plugin.marketplace} · v${plugin.version || "unknown"} · ${countsSummary(plugin.contents)}`}
      onSelect={() => {}}
    />
  );
}

function CatalogPluginRow({ plugin }: { plugin: MockPlugin }) {
  // The mockup persists nothing, but the smoke test needs to see the shipped
  // row's Install control reach a handler; the count is that observable.
  const [installClicks, setInstallClicks] = useState(0);
  return (
    <div data-install-clicks={installClicks}>
      <SharedCatalogPluginRow
        plugin={plugin}
        installed={plugin.installed}
        installDisabled={false}
        onOpen={() => {}}
        onInstall={() => setInstallClicks((clicks) => clicks + 1)}
      />
    </div>
  );
}

function LauncherSwitchRow({ plugin }: { plugin: MockPlugin }) {
  const present = CONTENT_KINDS.filter(([key]) => plugin.contents[key].length > 0);
  return (
    <>
      <Switch
        checked={plugin.selected === true}
        label={plugin.name}
        onChange={() => {}}
        description={
          <span className={styles.launcherMetadata}>
            <span className={styles.launcherSource}>{`installed from ${plugin.marketplace} · v${plugin.version}`}</span>
            {present.length === 0 && <span className={styles.launcherCounts}>{countsSummary(plugin.contents)}</span>}
            <span className={styles.launcherDescription}>{plugin.description}</span>
          </span>
        }
      />
      {present.length > 0 && (
        <div className={styles.launcherInlineContents}>
          {present.map(([key, label]) => (
            <ContentsRow key={key} label={label} names={plugin.contents[key]} />
          ))}
        </div>
      )}
    </>
  );
}

// ---------------------------------------------------------------------------
// The proposed shared detail sheet body: identity, description, CONTENTS
// (the new part), metadata, then contextual switches. The footer and the
// metadata rows are supplied by the mode.
// ---------------------------------------------------------------------------

const CONTENT_KINDS: [keyof MockContents, string][] = [
  ["skills", "Skills"],
  ["agents", "Agents"],
  ["commands", "Commands"],
  ["hooks", "Hooks"],
  ["mcpServers", "MCP servers"],
];

function ContentsRow({ label, names }: { label: string; names: string[] }) {
  const [showAll, setShowAll] = useState(false);
  const visible = showAll ? names : names.slice(0, 8);
  const rest = names.length - visible.length;
  return (
    <div className={styles.contentsRow}>
      <span className={styles.kindLabel}>{label}</span>
      <Badge count={names.length} />
      <span className={styles.names}>
        {visible.join(", ")}
        {rest > 0 && <Button variant="link" size="sm" onClick={() => setShowAll(true)}>{` +${rest} more`}</Button>}
      </span>
    </div>
  );
}

function DetailBody({ plugin, mode, diagnostics }: { plugin: MockPlugin; mode: SheetMode; diagnostics?: ReactNode }) {
  const chips = mode !== "catalog" || plugin.installed ? statusChips(plugin) : [];
  const present = CONTENT_KINDS.filter(([key]) => plugin.contents[key].length > 0);
  const metaRows: PropertyListRow[] = [];
  if (mode !== "catalog") metaRows.push({ label: "Version", value: `v${plugin.version || "unknown"}`, mono: true });
  metaRows.push({ label: "Marketplace", value: plugin.marketplace });
  metaRows.push({ label: "Source", value: plugin.source, mono: true });
  if (mode === "catalog" && plugin.author !== undefined) metaRows.push({ label: "Author", value: plugin.author });
  return (
    <>
      {chips.length > 0 && <div className={mpStyles.chipRow}>{chips}</div>}
      <p className={mpStyles.sheetDesc}>{plugin.description}</p>
      {mode !== "catalog" && (
        <div className={styles.contents}>
          <Eyebrow as="h3">Contents</Eyebrow>
          {present.length === 0 ? (
            <p className={styles.noContents}>Manifest only - no skills, agents, commands, hooks, or MCP servers.</p>
          ) : (
            <div className={styles.contentsList}>
              {present.map(([key, label]) => (
                <ContentsRow key={key} label={label} names={plugin.contents[key]} />
              ))}
            </div>
          )}
          {diagnostics}
        </div>
      )}
      <div className={mpStyles.metaList}>
        <PropertyList rows={metaRows} />
      </div>
      {mode === "installed" && (
        <div className={mpStyles.switchRows}>
          <Switch
            checked={plugin.enabled}
            onChange={() => {}}
            label="Enabled by default"
            description="Used by new sessions with the default plugin selection. Custom launches and existing sessions keep their own selections."
          />
          <Switch checked={plugin.autoUpgrade} onChange={() => {}} label="Auto-upgrade" />
        </div>
      )}
    </>
  );
}

function detailFooter(plugin: MockPlugin, mode: SheetMode, onInstall?: () => void): ReactNode {
  if (mode === "installed") {
    return (
      <>
        {plugin.updateAvailable && (
          <Button variant="primary" onClick={() => {}}>
            Upgrade
          </Button>
        )}
        <Button variant="danger" onClick={() => {}}>
          Remove
        </Button>
      </>
    );
  }
  if (mode === "catalog") {
    return (
      <Button variant="primary" onClick={onInstall}>
        Install
      </Button>
    );
  }
  return undefined;
}

// The real Sheet is position:fixed, which headless screenshot tooling cannot
// rasterize (the whole page captures as the bare background). The default
// render is a static stand-in composed from the SAME dialog/sheet classes -
// .panel, .standard, .header, .title, .body, .footer - minus the
// fixed-position geometry, so a capture shows exactly what the sheet body
// looks like. Flip "Live sheets" on to interact with the real Sheet widget
// (scrim, slide-in, Escape) in a browser.
function StaticSheet({
  plugin,
  mode,
  diagnostics,
  onInstall,
}: {
  plugin: MockPlugin;
  mode: SheetMode;
  diagnostics?: ReactNode;
  onInstall?: () => void;
}) {
  const footer = detailFooter(plugin, mode, onInstall);
  return (
    <div className={styles.staticWrap}>
      <div className={`${dialogStyles.panel} ${sheetStyles.standard} ${styles.staticSheet}`}>
        <header className={dialogStyles.header}>
          <h2 className={dialogStyles.title}>{plugin.name}</h2>
        </header>
        <div className={dialogStyles.body}>
          <DetailBody plugin={plugin} mode={mode} diagnostics={diagnostics} />
        </div>
        {footer !== undefined && <div className={dialogStyles.footer}>{footer}</div>}
      </div>
    </div>
  );
}

function LiveSheetFrame({
  plugin,
  mode,
  diagnostics,
}: {
  plugin: MockPlugin;
  mode: SheetMode;
  diagnostics?: ReactNode;
}) {
  const [open, setOpen] = useState(true);
  return (
    <div className={styles.sheetFrame}>
      {!open && (
        <div className={styles.reopen}>
          <Button variant="quiet" size="sm" onClick={() => setOpen(true)}>
            Reopen sheet
          </Button>
        </div>
      )}
      <Sheet
        open={open}
        onClose={() => setOpen(false)}
        title={plugin.name}
        side="right"
        footer={detailFooter(plugin, mode)}
      >
        <DetailBody plugin={plugin} mode={mode} diagnostics={diagnostics} />
      </Sheet>
    </div>
  );
}

function SheetFrame({
  plugin,
  mode,
  label,
  note,
  diagnostics,
  live,
}: {
  plugin: MockPlugin;
  mode: SheetMode;
  label: string;
  note?: string;
  diagnostics?: ReactNode;
  live: boolean;
}) {
  return (
    <div className={styles.frameCell}>
      <p className={styles.frameLabel}>{label}</p>
      {live ? (
        <LiveSheetFrame plugin={plugin} mode={mode} diagnostics={diagnostics} />
      ) : (
        <StaticSheet plugin={plugin} mode={mode} diagnostics={diagnostics} />
      )}
      {note !== undefined && <p className={styles.frameNote}>{note}</p>}
    </div>
  );
}

// ---------------------------------------------------------------------------
// Section 1: today, for side-by-side comparison.
// ---------------------------------------------------------------------------

function TodayBrowseNode() {
  const [open, setOpen] = useState(true);
  const rows = [SUPERPOWERS_CHROME, EPISODIC_MEMORY, DOUBLE_SHOT_LATTE];
  return (
    <Disclosure open={open} onOpenChange={setOpen} summary={`superpowers-marketplace (${rows.length})`}>
      <ul aria-label="superpowers-marketplace plugins" className={mpStyles.treeChildren}>
        {rows.map((p) => (
          <li key={p.name}>
            <Card variant="outlined">
              <div className={mpStyles.row}>
                <div className={mpStyles.rowMain}>
                  <div className={mpStyles.rowText}>{p.name}</div>
                  <div className={mpStyles.rowMeta}>{p.description}</div>
                </div>
                <div className={mpStyles.rowActions}>
                  {p.installed ? (
                    <Chip kind="installed">Installed</Chip>
                  ) : (
                    <Button size="sm" onClick={() => {}}>
                      Install
                    </Button>
                  )}
                </div>
              </div>
            </Card>
          </li>
        ))}
      </ul>
    </Disclosure>
  );
}

function LauncherCard({ renderRow }: { renderRow: (plugin: MockPlugin) => ReactNode }) {
  const launcherSelected = LAUNCHER.filter((p) => p.selected).length;
  return (
    <Card variant="outlined" role="region" aria-label="Plugins for this session">
      <div className={psStyles.content}>
        <div className={psStyles.tools}>
          <div className={psStyles.resultCount} role="status">
            {launcherSelected} of {LAUNCHER.length} selected
          </div>
          <div className={psStyles.actions}>
            <Button variant="quiet" size="xs" type="button" aria-label="All" onClick={() => {}}>
              All
            </Button>
            <Button variant="quiet" size="xs" type="button" aria-label="None" onClick={() => {}}>
              None
            </Button>
          </div>
        </div>
        <div className={psStyles.list}>
          {LAUNCHER.map((p) => (
            <div className={styles.launcherRow} key={p.name}>
              {renderRow(p)}
            </div>
          ))}
        </div>
      </div>
    </Card>
  );
}

function TodaySection() {
  return (
    <section id="today" className={styles.section}>
      <h2 className={styles.sectionTitle}>1 · Today</h2>
      <p className={styles.sectionNote}>
        The current screens, drawn with their real markup and this page&apos;s fixture data: three different row shapes
        for the same thing, and no surface shows what a plugin contains.
      </p>
      <div className={styles.columns}>
        <div className={styles.column}>
          <Eyebrow as="h3">Installed (settings)</Eyebrow>
          <ul aria-label="Installed plugins today" className={mpStyles.list}>
            {INSTALLED.slice(0, 4).map((p) => (
              <li key={p.name}>
                <ListRow
                  leading={<StatusDot state={dotState(p)} />}
                  label={p.name}
                  chips={statusChips(p).length > 0 ? statusChips(p) : undefined}
                  meta={`@ ${p.marketplace} · v${p.version}`}
                  onSelect={() => {}}
                />
              </li>
            ))}
          </ul>
        </div>
        <div className={styles.column}>
          <Eyebrow as="h3">Browse (settings)</Eyebrow>
          <ul aria-label="Marketplace browse tree today" className={mpStyles.tree}>
            <li className={mpStyles.treeNode}>
              <TodayBrowseNode />
            </li>
          </ul>
        </div>
        <div className={styles.column}>
          <Eyebrow as="h3">Session launcher (spawn)</Eyebrow>
          <LauncherCard renderRow={(plugin) => <LauncherSwitchRow plugin={plugin} />} />
        </div>
      </div>
    </section>
  );
}

// ---------------------------------------------------------------------------
// Section 2: the settings screens on the shared row. The segmented control
// and the installed filter actually work.
// ---------------------------------------------------------------------------

const SEGMENT_OPTIONS: SegmentedControlOption[] = [
  { value: "installed", label: "Installed (7)" },
  { value: "browse", label: "Browse" },
  { value: "sources", label: "Sources (7)" },
];

function BrowseTreeNode({ marketplace, plugins }: { marketplace: string; plugins: MockPlugin[] }) {
  const [open, setOpen] = useState(true);
  return (
    <li className={mpStyles.treeNode}>
      <Disclosure open={open} onOpenChange={setOpen} summary={marketplace}>
        <ul aria-label={`${marketplace} plugins`} className={mpStyles.treeChildren}>
          {plugins.map((p) => (
            <li key={p.name}>
              <CatalogPluginRow plugin={p} />
            </li>
          ))}
        </ul>
      </Disclosure>
    </li>
  );
}

function SettingsDemo() {
  const [segment, setSegment] = useState("installed");
  const [filter, setFilter] = useState("");
  const query = filter.trim().toLowerCase();
  const visible =
    query === ""
      ? INSTALLED
      : INSTALLED.filter((p) => p.name.toLowerCase().includes(query) || p.marketplace.includes(query));
  return (
    <section className={mpStyles.page}>
      <SegmentedControl
        label="View"
        value={segment}
        onChange={(value) => setSegment(value)}
        options={SEGMENT_OPTIONS}
        fullWidth
      />
      <p className={mpStyles.help}>
        Installation makes a plugin available on this host. Enabled defaults apply to new sessions using the default
        plugin selection; custom launches choose their own plugins. Existing sessions keep their selected plugins.
      </p>
      {segment === "installed" ? (
        <section className={mpStyles.section}>
          <div className={mpStyles.filterRow}>
            <Input
              aria-label="Filter installed"
              value={filter}
              onChange={(event) => setFilter(event.target.value)}
              placeholder="Filter installed…"
            />
          </div>
          <ul aria-label="Installed plugins" className={mpStyles.list}>
            {visible.map((p) => (
              <li key={p.name}>
                <InstalledPluginRow plugin={p} />
              </li>
            ))}
            {visible.length === 0 && (
              <li>
                <EmptyState size="compact" title={`No plugins match "${filter.trim()}".`} />
              </li>
            )}
          </ul>
        </section>
      ) : (
        <section className={mpStyles.section}>
          <div className={mpStyles.filterRow}>
            <Input aria-label="Filter plugins" value="" onChange={() => {}} placeholder="Filter plugins…" />
          </div>
          <ul aria-label="Marketplace browse tree" className={mpStyles.tree}>
            {BROWSE_TREES.map((node) => (
              <BrowseTreeNode key={node.marketplace} marketplace={node.marketplace} plugins={node.plugins} />
            ))}
          </ul>
        </section>
      )}
    </section>
  );
}

function SharedRowSection() {
  return (
    <section id="rows" className={styles.section}>
      <h2 className={styles.sectionTitle}>2 · One row, every list</h2>
      <p className={styles.sectionNote}>
        Installed and to-install render from one row composition. Installed rows carry the status dot, status chips, and
        counts in meta (decision 3). Browse rows carry the description and an inline Install button, and still open the
        detail sheet (decision 1: both). Browse rows use the shipped shared plugin row and ListRow trailing-control
        composition. Upgrade, Remove, Enabled and Auto-upgrade live in the sheet. The filter and the segments work on
        this page.
      </p>
      <SettingsDemo />
    </section>
  );
}

// ---------------------------------------------------------------------------
// Section 3: the expanded view.
// ---------------------------------------------------------------------------

function SheetSection({ live }: { live: boolean }) {
  return (
    <section id="sheets" className={styles.section}>
      <h2 className={styles.sectionTitle}>3 · The expanded view: contents</h2>
      <p className={styles.sectionNote}>
        The same detail sheet for every plugin, with a Contents block between the description and the metadata: one row
        per component kind the plugin actually ships, a count badge, and the loaded names. Switches and footer actions
        stay contextual. On a phone the sheet slides from the bottom, as today.
      </p>
      <div className={styles.frameGrid}>
        <SheetFrame
          live={live}
          plugin={SUPERPOWERS_CHROME}
          mode="installed"
          label="Installed - every component kind"
          note="Auto-upgrade chip because the plugin auto-upgrades. Skills, agents, and MCP servers all present."
        />
        <SheetFrame
          live={live}
          plugin={PRIMERADIANT_OPS}
          mode="installed"
          label="Installed - long contents list"
          note="26 skills: the first eight names render inline, the +18 link expands the rest. MCP-heavy plugins behave the same for their servers."
        />
        <SheetFrame
          live={live}
          plugin={DESIGN}
          mode="installed"
          label="Installed - off by default"
          note="Status chips carry over verbatim (off by default, auto-upgrade). 9 MCP servers from the plugin's .mcp.json."
        />
        <SheetFrame
          live={live}
          plugin={CLAUDE_SESSION_DRIVER}
          mode="installed"
          label="Installed - update available + load diagnostics"
          diagnostics={
            <InlineNotice tone="danger" title="One component failed to load" live="status">
              MCP config failed: parsing .mcp.json: unexpected token (synthetic fixture - real loads surface
              MCPConfigWarnings, skipped components, and unsupported hooks here).
            </InlineNotice>
          }
          note="Upgrade appears in the footer when the hub's update check found one. Load diagnostics (warnings, skipped components) surface under Contents when present."
        />
        <SheetFrame
          live={live}
          plugin={ATLASSIAN}
          mode="catalog"
          label="To-install - catalog mode"
          note="Same sheet, no switches; Install replaces Remove. Contents are deferred (decision 2): the catalog index carries name/description/category/author only, so this sheet shows catalog metadata; the Contents block appears once a plugin is installed."
        />
      </div>
    </section>
  );
}

// ---------------------------------------------------------------------------
// Section 4: the session launcher.
// ---------------------------------------------------------------------------

function LauncherSection() {
  return (
    <section id="launcher" className={styles.section}>
      <h2 className={styles.sectionTitle}>4 · Session launcher</h2>
      <p className={styles.sectionNote}>
        The launcher keeps its Switch rows and its one-tap toggling; each row speaks the shared vocabulary (source,
        counts, description) and lists what the plugin contains directly beneath its switch. There is no details pane:
        the switch is the only per-session control, and the contents are always visible.
      </p>
      <div className={styles.frameGrid}>
        <div className={styles.frameCell}>
          <p className={styles.frameLabel}>Launcher - shared vocabulary, Switch rows (primary)</p>
          <LauncherCard renderRow={(plugin) => <LauncherSwitchRow plugin={plugin} />} />
          <p className={styles.frameNote}>
            Rejected alternative (decision 4): drill-in rows with the toggle in the sheet - one extra tap per toggle:
          </p>
          <ul aria-label="Drill-in launcher variant" className={mpStyles.list}>
            <li>
              <ListRow
                leading={<StatusDot state="idle" />}
                label={PRIMERADIANT_OPS.name}
                meta={`installed from ${PRIMERADIANT_OPS.marketplace} · ${countsSummary(PRIMERADIANT_OPS.contents)}`}
                onSelect={() => {}}
              />
            </li>
          </ul>
        </div>
      </div>
    </section>
  );
}

// ---------------------------------------------------------------------------
// Section 5: spec notes.
// ---------------------------------------------------------------------------

function SpecSection() {
  return (
    <section id="spec" className={styles.section}>
      <h2 className={styles.sectionTitle}>5 · Spec notes</h2>
      <div className={styles.columns}>
        <div className={styles.column}>
          <Eyebrow as="h3">Data plumbing</Eyebrow>
          <ul className={styles.plainList}>
            <li>
              New hub read, plugin components: for each installed plugin, the loaded names per kind (skills, agents,
              commands, hook events, MCP servers) plus load diagnostics (MCP config warnings, skipped components,
              unsupported/unknown hooks). The loader already produces all of it; only the RPC surface is new.
            </li>
            <li>
              ListRow grows an interactive variant with a trailing control (decision 1): the row becomes a container
              whose main area is the tap target, with the control in the trailing slot - no nested buttons.
            </li>
            <li>
              Shared view model: PluginEntry (installed status), MarketplaceCatalogPlugin (catalog metadata), and
              PluginLaunchCandidate (launcher counts) unify into one plugin view the three surfaces render from.
            </li>
          </ul>
        </div>
        <div className={styles.column}>
          <Eyebrow as="h3">Preserved</Eyebrow>
          <ul className={styles.plainList}>
            <li>Installed / Browse / Sources segments, filters, help text, empty states, retry notices.</li>
            <li>
              Status chip vocabulary: broken, off by default, auto-upgrade, update available, installed. Same tones.
            </li>
            <li>
              Switch semantics and copy (Enabled by default, Auto-upgrade), Upgrade and Remove with their confirm
              dialogs, the install confirm dialog.
            </li>
            <li>Launcher: Switch rows, All/None, counts and descriptions, preview diagnostics, selection state.</li>
            <li>Sheet geometry: right side on desktop, bottom sheet on mobile (useIsMobile).</li>
          </ul>
        </div>
      </div>
      <Eyebrow as="h3">Decisions (Jesse, 2026-11-08)</Eyebrow>
      <ol className={styles.questionList}>
        <li>
          <strong>Install placement: both.</strong> Browse rows keep an inline Install button and open the detail sheet.
          Needs the ListRow extension above; the composed rows in section 2 are the visual.
        </li>
        <li>
          <strong>Pre-install contents: deferred.</strong> To-install sheets show catalog metadata (description, author,
          category, marketplace, source); the Contents block is installed-only for now. The fetch-and-inspect read is
          the natural follow-up when wanted.
        </li>
        <li>
          <strong>Counts in list rows: included.</strong> Installed row meta reads &quot;@ marketplace · v1.2.3 · 7
          skills · 9 MCP servers&quot;. Catalog rows gain counts too if the pre-install read lands later.
        </li>
        <li>
          <strong>Launcher rows: Switch rows, shared vocabulary.</strong> One-tap toggling unchanged, and each row lists
          its component names and load warnings directly beneath the switch instead of opening a details pane.
        </li>
      </ol>
      <p className={styles.sectionNote}>
        Phase 2 - merging the Browse and Sources screens into one marketplace surface - is deliberately not mocked here.
        The shared row and sheet are shaped so that step inherits everything.
      </p>
    </section>
  );
}

// ---------------------------------------------------------------------------
// Section 6: the restored marketplace sheet (2026-12-07 proposal, option A).
// Today's inline body beside the proposed sheet, so the container is the
// only difference on screen: same catalog, same editor facts, same actions,
// rendered from the real widgets and the real section styles exactly as the
// implementation would compose them. Section 5's note said phase 2 was
// deliberately not mocked; this is that mockup, shaped by the 2026-12-07
// design doc on branch marketplace-detail-sheet.
// ---------------------------------------------------------------------------

// The real sosumi-ai marketplace from the screenshot that started this
// redesign, with a catalog drawn from the fixture plugins (one marked
// installed, to show the Installed chip inside a catalog).
const SOSUMI_MARKETPLACE = {
  name: "sosumi-ai",
  sourceKind: "github" as MarketplaceSourceKind,
  repo: "NSHipster/sosumi.ai",
  sourceLabel: "NSHipster/sosumi.ai",
  ref: "main",
  installLocation: "/home/jesse/.config/evener/plugins/marketplaces/sosumi-ai",
  lastUpdated: "12/7/2026, 9:58:00 AM",
};

const SOSUMI_CATALOG: MockPlugin[] = [ATLASSIAN, { ...DOUBLE_SHOT_LATTE, installed: true }, EPISODIC_MEMORY];

// The unified Plugins segment (Jesse 2026-12-07): one installed-attributed
// row per marketplace group, then the uninstalled catalog folded behind one
// row per marketplace. The sosumi fixture carries the real sosumi plugin's
// description, so the group reads like the machine it came from.
const SOSUMI_INSTALLED: MockPlugin = {
  ...DOUBLE_SHOT_LATTE,
  name: "sosumi",
  marketplace: "sosumi-ai",
  version: "1.2.0",
  description: "Search and read Apple Developer documentation, Human Interface Guidelines, WWDC transcripts.",
  installed: true,
  enabled: true,
  source: "github: NSHipster/sosumi.ai",
  contents: { skills: ["sosumi"], agents: [], commands: [], hooks: [], mcpServers: [] },
};

const SOSUMI_FOLDED_FIRST: MockPlugin = { ...ATLASSIAN, marketplace: "sosumi-ai" };

const SOSUMI_FOLDED: MockPlugin[] = [
  SOSUMI_FOLDED_FIRST,
  // installed: false because the fold holds the UNINSTALLED catalog - the
  // base fixture is installed, so the row would otherwise wear an Installed
  // chip behind a fold whose summary says "more".
  { ...DOUBLE_SHOT_LATTE, marketplace: "sosumi-ai", installed: false },
];

const SUPERPOWERS_INSTALLED: MockPlugin[] = [
  SUPERPOWERS_CHROME,
  { ...EPISODIC_MEMORY, installed: true, version: "0.9.0" },
];

const SUPERPOWERS_FOLDED: MockPlugin[] = [{ ...DOUBLE_SHOT_LATTE }];

// The catalog-less directory-sourced group: a real marketplace on this
// machine (simplify-code-dev), shown with no fold because its catalog is
// empty - the header row alone stays reachable for management.
const SIMPLIFY_CODE_DEV = {
  name: "simplify-code-dev",
  sourceKind: "directory",
  sourceLabel: "/home/jesse/git/simplify-code",
};

// The Plugins segment's groups, so the parent can compute filter matches
// across all of them (the EmptyState must not render beside a match).
type PluginGroupFixture = {
  name: string;
  sourceKind: string;
  sourceLabel: string;
  installed: MockPlugin[];
  folded: MockPlugin[];
};

const PLUGIN_GROUPS: PluginGroupFixture[] = [
  {
    name: SOSUMI_MARKETPLACE.name,
    sourceKind: "github",
    sourceLabel: SOSUMI_MARKETPLACE.sourceLabel,
    installed: [SOSUMI_INSTALLED],
    folded: SOSUMI_FOLDED,
  },
  {
    name: "superpowers-marketplace",
    sourceKind: "github",
    sourceLabel: "obra/superpowers-marketplace",
    installed: SUPERPOWERS_INSTALLED,
    folded: SUPERPOWERS_FOLDED,
  },
  {
    name: SIMPLIFY_CODE_DEV.name,
    sourceKind: SIMPLIFY_CODE_DEV.sourceKind,
    sourceLabel: SIMPLIFY_CODE_DEV.sourceLabel,
    installed: [],
    folded: [],
  },
];

function marketplaceMetaRows(): PropertyListRow[] {
  return [
    { label: "Install location", value: SOSUMI_MARKETPLACE.installLocation, mono: true },
    { label: "Ref", value: SOSUMI_MARKETPLACE.ref, mono: true },
    { label: "Last updated", value: SOSUMI_MARKETPLACE.lastUpdated },
  ];
}

function MarketplaceCatalogList() {
  return (
    <ul aria-label={`${SOSUMI_MARKETPLACE.name} plugins`} className={mpStyles.treeChildren}>
      {SOSUMI_CATALOG.map((plugin) => (
        <li key={plugin.name}>
          <CatalogPluginRow plugin={plugin} />
        </li>
      ))}
    </ul>
  );
}

// Today's shape: the inline body a marketplace row expands under itself - the
// catalog, the meta table, Refresh and Edit, the loud full-width danger
// Remove, and Hide details at the very bottom.
function MarketplaceTodayList() {
  return (
    <ul aria-label="Marketplaces today" className={mpStyles.list}>
      <li>
        <ListRow
          label="primeradiant"
          chips={<Chip>url</Chip>}
          meta="https://github.com/prime-radiant-inc/cc-plugin-primeradiant-ops"
          onSelect={() => {}}
        />
      </li>
      <li>
        <ListRow
          label="simplify-code-dev"
          chips={<Chip>directory</Chip>}
          meta="/home/jesse/git/simplify-code"
          onSelect={() => {}}
        />
      </li>
      <li>
        <ListRow
          label="sosumi-ai"
          chips={<Chip>github</Chip>}
          meta="github: NSHipster/sosumi.ai"
          aria-expanded
          onSelect={() => {}}
        />
        <div className={mpStyles.marketplaceBody}>
          <MarketplaceCatalogList />
          <div className={mpStyles.metaList}>
            <PropertyList rows={marketplaceMetaRows()} />
          </div>
          <div className={mpStyles.sheetActions}>
            <Button variant="quiet" onClick={() => {}}>
              Refresh
            </Button>
            <Button variant="quiet" onClick={() => {}}>
              Edit
            </Button>
          </div>
          <hr className={mpStyles.sheetDivider} />
          <div className={mpStyles.sheetActions}>
            <Button variant="danger" onClick={() => {}}>
              Remove
            </Button>
            <Button variant="link" size="xs" type="button" onClick={() => {}}>
              Hide details
            </Button>
          </div>
        </div>
      </li>
      <li>
        <ListRow
          label="superpowers-marketplace"
          chips={<Chip>github</Chip>}
          meta="github: obra/superpowers-marketplace"
          onSelect={() => {}}
        />
      </li>
      <li>
        <ListRow
          label="toolsmith"
          chips={<Chip>github</Chip>}
          meta="github: prime-radiant-inc/toolsmith"
          onSelect={() => {}}
        />
      </li>
    </ul>
  );
}

// The proposed sheet's body: the marketplace's editor only (Jesse
// 2026-12-07: mixing the provider metadata with the catalog felt weird, so
// the catalog leaves the sheet and lives in the Plugins segment's folds
// below). The prefilled editor has no Edit toggle and the git ref stays
// unexposed: Ref is a read-only meta row, and a source change drops the
// pins exactly as today. The action row is horizontal, so the buttons stay
// compact - the full-width slabs in today's shape are the wart being fixed.
// Remove is dangerQuiet (the design-law critics' finding: the filled red
// slab was the loudest control on the surface, contradicting the quiet
// danger the law reserves for destruction behind its confirm dialog).
// When draft/onDraftChange are wired (the live variant), the fields engage
// and the source-dirty refetch note appears; otherwise the clean static
// stand-in keeps Save disabled.
interface MarketplaceDraft {
  name: string;
  kind: MarketplaceSourceKind;
  url: string;
  repo: string;
  path: string;
}

function MarketplaceSheetBody({
  draft,
  onDraftChange,
}: {
  draft?: MarketplaceDraft;
  onDraftChange?: (patch: Partial<MarketplaceDraft>) => void;
}) {
  const ids = useId();
  const value = draft ?? {
    name: SOSUMI_MARKETPLACE.name,
    kind: SOSUMI_MARKETPLACE.sourceKind,
    url: "",
    repo: SOSUMI_MARKETPLACE.repo,
    path: "",
  };
  const change = onDraftChange ?? (() => {});
  const sourceTouched = draft !== undefined && draft.kind !== SOSUMI_MARKETPLACE.sourceKind;
  return (
    <>
      <div className={mpStyles.sheetForm}>
        <FormRow label="Name" htmlFor={`${ids}-name`}>
          <Input id={`${ids}-name`} value={value.name} onChange={(event) => change({ name: event.target.value })} />
        </FormRow>
        <RadioGroup
          label="Source"
          value={value.kind}
          onChange={(kind) => change({ kind: kind as MarketplaceSourceKind })}
          options={MARKETPLACE_SOURCE_OPTIONS}
        />
        <FormRow label="owner/repo" htmlFor={`${ids}-repo`}>
          <Input id={`${ids}-repo`} value={value.repo} onChange={(event) => change({ repo: event.target.value })} />
        </FormRow>
        {sourceTouched && (
          <InlineNotice>Saving re-fetches the marketplace. Installed plugins are unaffected.</InlineNotice>
        )}
      </div>
      <div className={mpStyles.metaList}>
        <PropertyList rows={marketplaceMetaRows()} />
      </div>
      <hr className={mpStyles.sheetDivider} />
      <div className={mpStyles.rowActions}>
        <Button variant="quiet" onClick={() => {}}>
          Refresh
        </Button>
        <span className={styles.actionEnd}>
          <Button variant="dangerQuiet" onClick={() => {}}>
            Remove
          </Button>
        </span>
      </div>
    </>
  );
}

// The static stand-in for the wide marketplace sheet, composed from the same
// dialog and sheet classes minus the fixed-position geometry (the same trick
// as StaticSheet), so a capture shows the body exactly as it would look.
// The footer carries the dirty-gated Save: clean means disabled.
function StaticMarketplaceSheet() {
  return (
    <div className={styles.staticWrap}>
      <div className={`${dialogStyles.panel} ${sheetStyles.wide} ${styles.staticSheetWide}`}>
        <header className={dialogStyles.header}>
          <h2 className={dialogStyles.title}>{SOSUMI_MARKETPLACE.name}</h2>
        </header>
        <div className={dialogStyles.body}>
          <MarketplaceSheetBody />
        </div>
        <div className={dialogStyles.footer}>
          <Button variant="primary" disabled onClick={() => {}}>
            Save
          </Button>
        </div>
      </div>
    </div>
  );
}

// The live wide marketplace sheet, pinned open so the real Sheet widget can
// be interacted with (scrim, slide-in, Escape). The draft state is owned
// here so the prefilled fields genuinely engage the dirty-gated Save: type
// in the Name field and Save lights up; change the source kind and the
// refetch note appears.
function LiveMarketplaceSheet({
  open,
  onClose,
  onReopen,
}: {
  open: boolean;
  onClose: () => void;
  onReopen: () => void;
}) {
  const [draft, setDraft] = useState<MarketplaceDraft>({
    name: SOSUMI_MARKETPLACE.name,
    kind: SOSUMI_MARKETPLACE.sourceKind,
    url: "",
    repo: SOSUMI_MARKETPLACE.repo,
    path: "",
  });
  const dirty = draft.name.trim() !== SOSUMI_MARKETPLACE.name.trim() || draft.kind !== SOSUMI_MARKETPLACE.sourceKind;
  return (
    <div className={styles.sheetFrameWide}>
      {!open && (
        <div className={styles.reopen}>
          <Button variant="quiet" size="sm" onClick={onReopen}>
            Reopen sheet
          </Button>
        </div>
      )}
      <Sheet
        open={open}
        onClose={onClose}
        title={SOSUMI_MARKETPLACE.name}
        side="right"
        size="wide"
        footer={
          <Button variant="primary" disabled={!dirty} onClick={() => {}}>
            Save
          </Button>
        }
      >
        <MarketplaceSheetBody
          draft={draft}
          onDraftChange={(patch) => setDraft((current) => ({ ...current, ...patch }))}
        />
      </Sheet>
    </div>
  );
}

// The filter matches a group by its marketplace name, its installed plugin
// names, or its catalog plugins' names and categories. Takes the processed
// (trimmed, lowercased) query, so the segment and its groups agree on one
// answer and the parent can gate the EmptyState on the same predicate.
function groupMatchesQuery(name: string, installed: MockPlugin[], folded: MockPlugin[], query: string): boolean {
  if (query === "") return true;
  return (
    name.toLowerCase().includes(query) ||
    installed.some((plugin) => plugin.name.toLowerCase().includes(query)) ||
    folded.some(
      (plugin) => plugin.name.toLowerCase().includes(query) || (plugin.category ?? "").toLowerCase().includes(query),
    )
  );
}

// One marketplace's group in the unified Plugins segment (Jesse 2026-12-07):
// the group header is the credentials picker's group-label shape, not a row -
// the marketplace's name, kind, and source closed by a rule, with the
// marketplace's management as one explicit quiet control - so a marketplace
// never reads as a peer of its plugins (v3's header row wore the same frame
// as the plugin rows and the two collapsed into one flat list). Installed
// plugins list flat under the header (no fold), the uninstalled catalog folds
// behind one row per marketplace, and a search expands every fold. The fold
// is skipped for a catalog-less marketplace, and its summary reads "N more
// from <name>" only when installed rows sit above it, else "Catalog (N)" -
// "more" implies installed siblings.
function MarketplaceGroup({
  name,
  sourceKind,
  sourceLabel,
  installed,
  folded,
  foldOpen,
  query,
  onOpenSheet,
  onOpenPlugin,
}: {
  name: string;
  sourceKind: string;
  sourceLabel: string;
  installed: MockPlugin[];
  folded: MockPlugin[];
  foldOpen: boolean;
  query: string;
  onOpenSheet: () => void;
  onOpenPlugin: (plugin: MockPlugin) => void;
}) {
  const [userOpen, setUserOpen] = useState(foldOpen);
  const open = query !== "" || userOpen;
  const foldSummary = installed.length > 0 ? `${folded.length} more from ${name}` : `Catalog (${folded.length})`;
  const groupMatches = groupMatchesQuery(name, installed, folded, query);
  if (query !== "" && !groupMatches) return null;
  return (
    <div className={styles.marketplaceGroup}>
      <div className={styles.groupHeaderLine}>
        <span className={styles.groupHeaderName}>{name}</span>
        <Chip>{sourceKind}</Chip>
        <span className={styles.groupHeaderSource}>{sourceLabel}</span>
        <Button variant="quiet" size="sm" onClick={onOpenSheet}>
          Manage
        </Button>
      </div>
      {installed.map((plugin) => (
        <ListRow
          key={plugin.name}
          leading={<StatusDot state={plugin.broken ? "failed" : "idle"} />}
          label={plugin.name}
          chips={statusChips(plugin)}
          meta={`v${plugin.version || "unknown"} · ${countsSummary(plugin.contents)}`}
          onSelect={() => onOpenPlugin(plugin)}
        />
      ))}
      {folded.length > 0 && (
        <Disclosure open={open} onOpenChange={setUserOpen} summary={foldSummary}>
          <ul aria-label={`${name} catalog`} className={mpStyles.treeChildren}>
            {folded.map((plugin) => (
              <li key={plugin.name}>
                <ProposedCatalogPluginRow plugin={plugin} onOpen={() => onOpenPlugin(plugin)} />
              </li>
            ))}
          </ul>
        </Disclosure>
      )}
    </div>
  );
}

// The proposed catalog row: identity only, one target - the row opens the
// plugin sheet, and the single Install lives in that sheet's footer (v3
// gave the row a trailing Install beside the chevron, so the same
// affordance appeared twice on one flow; §10 keeps a row a single target).
// The description drops from the row entirely (§10: "Display-only content a
// row does not carry (a plugin's catalog description) is pulled lazily
// through the browse cache"), and the category rides the mono meta line.
function ProposedCatalogPluginRow({ plugin, onOpen }: { plugin: MockPlugin; onOpen: () => void }) {
  return (
    <ListRow
      data-kind="plugin-row"
      data-mode="catalog"
      label={plugin.name}
      chips={plugin.installed ? <Chip kind="installed">Installed</Chip> : undefined}
      meta={plugin.category ?? ""}
      onSelect={onOpen}
    />
  );
}

// The unified Plugins segment: "Installed" renamed to "Plugins" and
// organized by marketplace (Jesse 2026-12-07). The marketplaces segment
// dissolves: each group header's Manage control opens the marketplace's
// management sheet, and Add marketplace sits at the Plugins segment's
// bottom. The filter matches marketplace names, plugin names, and catalog
// categories, and a query expands every fold; the compact EmptyState answers
// a no-match.
function PluginsSegmentList({
  onOpenSheet,
  onOpenPlugin,
}: {
  onOpenSheet: () => void;
  onOpenPlugin: (plugin: MockPlugin) => void;
}) {
  const [segment, setSegment] = useState("plugins");
  const [filter, setFilter] = useState("");
  const query = filter.trim().toLowerCase();
  const anyMatch = PLUGIN_GROUPS.some((group) => groupMatchesQuery(group.name, group.installed, group.folded, query));
  return (
    <div className={mpStyles.page}>
      <SegmentedControl
        label="View"
        value={segment}
        onChange={(value) => setSegment(value)}
        options={[
          { value: "plugins", label: "Plugins (3)" },
          { value: "directories", label: "Directories (2)" },
        ]}
        fullWidth
      />
      {segment === "plugins" ? (
        <>
          <div className={mpStyles.filterRow}>
            <Input
              aria-label="Filter plugins"
              value={filter}
              onChange={(event) => setFilter(event.target.value)}
              placeholder="Filter plugins and marketplaces…"
            />
          </div>
          <div className={styles.marketplaceGroupStack}>
            {PLUGIN_GROUPS.map((group) => (
              <MarketplaceGroup
                key={group.name}
                {...group}
                foldOpen={false}
                query={query}
                onOpenSheet={onOpenSheet}
                onOpenPlugin={onOpenPlugin}
              />
            ))}
          </div>
          {query !== "" && !anyMatch && <EmptyState size="compact" title={`No plugins match "${filter.trim()}".`} />}
          <div className={styles.addActionRow}>
            <Button variant="quiet" onClick={() => {}}>
              + Add marketplace
            </Button>
          </div>
        </>
      ) : (
        <ul aria-label="Plugin directories" className={mpStyles.list}>
          <li>
            <ListRow label="~/.config/evener/plugins" meta="/home/jesse/.config/evener/plugins" onSelect={() => {}} />
          </li>
          <li>
            <ListRow label="~/.claude/plugins" meta="/home/jesse/.claude/plugins" onSelect={() => {}} />
          </li>
        </ul>
      )}
    </div>
  );
}

// The fold-open group for the stacked frame: the same group with its fold
// open, so the frame can show what a catalog row's sheet opens over.
function FoldOpenGroupList({ onOpenPlugin }: { onOpenPlugin: (plugin: MockPlugin) => void }) {
  return (
    <div className={styles.marketplaceGroupStack}>
      <MarketplaceGroup
        name={SOSUMI_MARKETPLACE.name}
        sourceKind="github"
        sourceLabel={SOSUMI_MARKETPLACE.sourceLabel}
        installed={[SOSUMI_INSTALLED]}
        folded={SOSUMI_FOLDED}
        foldOpen={true}
        query=""
        onOpenSheet={() => {}}
        onOpenPlugin={onOpenPlugin}
      />
    </div>
  );
}

function MarketplaceSection({ live }: { live: boolean }) {
  const [marketplaceOpen, setMarketplaceOpen] = useState(false);
  const [openedPlugin, setOpenedPlugin] = useState<MockPlugin | null>(null);
  const [pluginOpen, setPluginOpen] = useState(false);
  const [pendingInstall, setPendingInstall] = useState<MockPlugin | null>(null);
  return (
    <section id="marketplace" className={styles.section}>
      <h2 className={styles.sectionTitle}>6 · Plugins organized by marketplace</h2>
      <p className={styles.sectionNote}>
        The 2026-12-07 shape after the fresh-model review: the Installed segment becomes Plugins and organizes by
        marketplace - each group header is the credentials picker&apos;s group-label shape (marketplace name, kind,
        source, a rule, and the marketplace&apos;s management as one explicit quiet control), not a peer row, so a
        marketplace never wears the same frame as its plugins. Installed plugins list flat under each header, the
        uninstalled catalog folds behind one row per marketplace, and a search expands every fold. A catalog row is a
        single target: it opens the plugin sheet, and the one Install lives in that sheet&apos;s footer. The catalog
        leaves the marketplace sheet, so the sheet is the marketplace&apos;s editor only, and its actions sit on one
        compact line - Refresh left, the dangerQuiet Remove right, behind its confirm dialog; the install confirm
        renders primary, not danger. The timestamp renders in sans; tabular figures need a PropertyList knob the widget
        does not have yet (flagged for the implementation). Rendered from the real widgets and the real section styles;
        the central flows are wired: the filter expands folds, the header&apos;s Manage opens the management sheet, a
        folded row opens the plugin sheet directly over the page, and the sheet&apos;s Install runs the one shared
        confirm.
      </p>
      <div className={styles.frameGrid}>
        <div className={styles.frameCell}>
          <p className={styles.frameLabel}>Today - the inline body in the 44rem column</p>
          <MarketplaceTodayList />
          <p className={styles.frameNote}>
            The shape from the screenshot that started the redesign: the expanded body pushes superpowers-marketplace
            and toolsmith down the scroll, the full-width danger Remove is the loudest control on the page, and Hide
            details sits under the whole catalog.
          </p>
        </div>
        <div className={styles.frameCell}>
          <p className={styles.frameLabel}>Proposed - the Plugins segment, organized by marketplace</p>
          {live ? (
            <OverlayPortalContext.Provider value={false}>
              <PluginsSegmentList
                onOpenSheet={() => setMarketplaceOpen(true)}
                onOpenPlugin={(plugin) => {
                  setOpenedPlugin(plugin);
                  setPluginOpen(true);
                }}
              />
            </OverlayPortalContext.Provider>
          ) : (
            <PluginsSegmentList onOpenSheet={() => {}} onOpenPlugin={() => {}} />
          )}
          <p className={styles.frameNote}>
            Installed rows sit flat under each marketplace&apos;s header line; the header&apos;s Manage control opens
            the marketplace&apos;s management sheet (the next frame); the uninstalled catalog sits behind one fold per
            marketplace, and a search expands every fold. simplify-code-dev shows the catalog-less shape: the header
            line alone, no fold (the fold would render "0 more from X" and expand to nothing). The marketplaces segment
            dissolves: Add marketplace sits at this segment&apos;s bottom.
          </p>
        </div>
        <div className={styles.frameCell}>
          <p className={styles.frameLabel}>Proposed - the marketplace sheet, management only</p>
          {live ? (
            <OverlayPortalContext.Provider value={false}>
              <LiveMarketplaceSheet
                open={marketplaceOpen}
                onClose={() => setMarketplaceOpen(false)}
                onReopen={() => setMarketplaceOpen(true)}
              />
            </OverlayPortalContext.Provider>
          ) : (
            <StaticMarketplaceSheet />
          )}
          <p className={styles.frameNote}>
            The sheet is the marketplace&apos;s editor: prefilled name and source (no Edit toggle, and the git ref stays
            unexposed: Ref is a read-only meta row), the meta table, then one compact action line under the divider -
            Refresh left, the dangerQuiet Remove right, behind its existing confirm dialog. Save is dirty-gated: with
            Live sheets on, type in the Name field and Save lights up. Escape, the scrim, and Close dismiss it and
            restore focus to the opener control.
          </p>
        </div>
        <div className={styles.frameCell}>
          <p className={styles.frameLabel}>Proposed - a folded catalog row opens the plugin sheet</p>
          {live ? (
            <OverlayPortalContext.Provider value={false}>
              <FoldOpenGroupList
                onOpenPlugin={(plugin) => {
                  setOpenedPlugin(plugin);
                  setPluginOpen(true);
                }}
              />
              <div className={styles.sheetFrame}>
                {!pluginOpen && (
                  <div className={styles.reopen}>
                    <Button variant="quiet" size="sm" onClick={() => setPluginOpen(true)}>
                      Reopen sheet
                    </Button>
                  </div>
                )}
                <Sheet
                  open={pluginOpen}
                  onClose={() => setPluginOpen(false)}
                  title={(openedPlugin ?? SOSUMI_FOLDED_FIRST).name}
                  side="right"
                  footer={detailFooter(openedPlugin ?? SOSUMI_FOLDED_FIRST, "catalog", () =>
                    setPendingInstall(openedPlugin ?? SOSUMI_FOLDED_FIRST),
                  )}
                >
                  <DetailBody plugin={openedPlugin ?? SOSUMI_FOLDED_FIRST} mode="catalog" />
                </Sheet>
              </div>
            </OverlayPortalContext.Provider>
          ) : (
            <>
              <FoldOpenGroupList onOpenPlugin={() => {}} />
              <StaticSheet
                plugin={SOSUMI_FOLDED_FIRST}
                mode="catalog"
                onInstall={() => setPendingInstall(SOSUMI_FOLDED_FIRST)}
              />
            </>
          )}
          <p className={styles.frameNote}>
            With the catalog out of the marketplace sheet there is no stacking: a folded catalog row opens the plugin
            sheet directly over the page. The row carries identity only - the description and the single Install live in
            the sheet it opens, and the sheet&apos;s Install runs the one shared confirm.
          </p>
        </div>
      </div>
      <ConfirmDialog
        open={pendingInstall !== null}
        title="Install plugin"
        confirmLabel="Install"
        destructive={false}
        onConfirm={() => setPendingInstall(null)}
        onCancel={() => setPendingInstall(null)}
      >
        {pendingInstall !== null &&
          `Install "${pendingInstall.name}" from ${pendingInstall.marketplace}? This makes it available on this host.`}
      </ConfirmDialog>
    </section>
  );
}

const SECTIONS = new Set(["today", "rows", "sheets", "launcher", "spec", "marketplace"]);

export default function PluginsMockups() {
  const [liveSheets, setLiveSheets] = useState(false);
  // ?section=<today|rows|sheets|launcher|spec> renders only that section, so
  // a capture (or a review link) starts with it in view - the headless
  // screenshot path cannot rasterize a scrolled page.
  const sectionParam = new URLSearchParams(window.location.search).get("section");
  return (
    <div className={styles.page}>
      <h1 className={styles.pageTitle}>Plugins UI mockups</h1>
      <p className={styles.intro}>
        Mockups for unifying the plugins UI: the settings screens (Installed and Browse), the plugin detail sheet with
        its contents, and the session launcher&apos;s plugin list - all rendered from the real widgets and the real
        section styles. Fixture data comes from this machine&apos;s real install set and marketplace indexes. Nothing is
        live, and nothing you click here persists. Section 5 records the decisions already made on this page.
      </p>
      <Switch
        checked={liveSheets}
        onChange={() => setLiveSheets((v) => !v)}
        label="Live sheets"
        description="Sheet mocks render as static panels by default (headless screenshot tooling cannot rasterize fixed-position overlays). Turn this on to interact with the real Sheet widget instead - same content, plus the scrim, slide-in, and Escape handling."
      />
      {!SECTIONS.has(sectionParam ?? "") && (
        <>
          <TodaySection />
          <SharedRowSection />
          <SheetSection live={liveSheets} />
          <LauncherSection />
          <SpecSection />
          <MarketplaceSection live={liveSheets} />
        </>
      )}
      {sectionParam === "today" && <TodaySection />}
      {sectionParam === "rows" && <SharedRowSection />}
      {sectionParam === "sheets" && <SheetSection live={liveSheets} />}
      {sectionParam === "launcher" && <LauncherSection />}
      {sectionParam === "spec" && <SpecSection />}
      {sectionParam === "marketplace" && <MarketplaceSection live={liveSheets} />}
    </div>
  );
}
