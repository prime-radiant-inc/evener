// Settings destination metadata shared by navigation, content and pane titles.

export type SettingsClusterId = "preferences" | "agents-models" | "extensions" | "system";

export interface SettingsSection {
  id: string;
  label: string;
  searchTerms: readonly string[];
  searchHint?: string;
  iPhoneSearchTerms?: readonly string[];
  cluster: SettingsClusterId;
}

export interface SettingsCluster {
  id: SettingsClusterId;
  label: string;
}

export const SETTINGS_CLUSTERS: SettingsCluster[] = [
  { id: "preferences", label: "Preferences" },
  { id: "agents-models", label: "Agent setup" },
  { id: "extensions", label: "Extensions" },
  { id: "system", label: "System" },
];

export const SETTINGS_SECTIONS: SettingsSection[] = [
  {
    id: "theme",
    searchTerms: ["theme", "font", "color", "phone density", "text size", "transcript width", "conversation width"],
    label: "Appearance",
    cluster: "preferences",
  },
  {
    id: "transcript",
    searchTerms: [
      "transcript",
      "tokens",
      "cost",
      "thinking",
      "tool calls",
      "desktop layout",
      "mobile layout",
      "unread",
      "open at unread replies",
    ],
    label: "Conversation display",
    cluster: "preferences",
  },
  {
    id: "keybindings",
    searchTerms: [
      "composer",
      "enter sends",
      "shift",
      "steer",
      "character-key shortcuts",
      "character key shortcuts",
      "keyboard",
      "keybindings",
      "key bindings",
      "hotkey",
      "Ctrl",
      "?",
    ],
    label: "Input & shortcuts",
    cluster: "preferences",
  },
  {
    id: "notifications",
    searchTerms: [
      "title bar count",
      "tab title",
      "browser tab indicator",
      "tab icon",
      "badge",
      "favicon",
      "desktop notifications",
      "permission",
      "sound",
      "tone",
      "audio",
      "background alerts",
      "quiet",
      "loud for",
      "alert for",
      "questions, reply requests, approvals & errors",
      "everything needing me",
    ],
    iPhoneSearchTerms: [
      "in-app alerts on this iPhone",
      "a session fails",
      "a session asks a question, needs approval, or needs your reply",
      "hold alerts while reading or typing",
      "haptics",
    ],
    label: "Notifications",
    cluster: "preferences",
  },
  // --- Agents & models -----------------------------------------------
  {
    id: "credentials",
    searchTerms: [
      "API key",
      "provider",
      "OAuth",
      "token",
      "endpoint",
      "sign in",
      "sign-in",
      "connect provider",
      "models",
      "add custom model",
      "refresh live models",
      "credential JSON",
      "base URL",
    ],
    label: "Providers & credentials",
    cluster: "agents-models",
  },
  {
    id: "agents",
    searchHint: "Agent roles",
    searchTerms: [
      "default",
      "explorer",
      "subagent",
      "sub-agent",
      "sub agent",
      "doctor",
      "built-in agents",
      "builtin agents",
      "built in agents",
      "agent roster",
      "agent roles",
      "agent files",
      "agent definitions",
      "plugin agents",
      "open in editor",
      "read-only",
      "general tasks",
      "delegated tasks",
      "searches the workspace",
      "troubleshooting",
    ],
    label: "Agents",
    cluster: "agents-models",
  },
  {
    id: "external-harnesses",
    searchTerms: ["ACP", "install", "adapter"],
    label: "External harnesses",
    cluster: "agents-models",
  },
  {
    id: "agents-md",
    searchHint: "Personal instructions",
    searchTerms: [
      "personal instructions",
      "agent instructions",
      "custom instructions",
      "agents md",
      "AGENTS.md contents",
    ],
    label: "AGENTS.md",
    cluster: "agents-models",
  },
  { id: "launch-evener", searchTerms: ["launch options"], label: "Session defaults", cluster: "agents-models" },
  // --- Extensions ------------------------------------------------------
  {
    id: "plugins-manager",
    searchTerms: ["marketplace", "plugin directory", "plugin directories", "sources", "installed", "browse"],
    label: "Plugins",
    cluster: "extensions",
  },
  { id: "skills", searchTerms: ["skill directory"], label: "Skill directories", cluster: "extensions" },
  { id: "mcp", searchTerms: ["tools", "server"], label: "MCP servers", cluster: "extensions" },
  {
    id: "hub",
    searchTerms: ["updates", "restart", "daemons", "workers", "dictation", "speech", "transcription", "whisper"],
    label: "Hub",
    cluster: "system",
  },
  { id: "hosts", searchTerms: ["remote", "connections"], label: "Hosts", cluster: "system" },
  {
    id: "clients",
    searchTerms: [
      "pairing",
      "phone",
      "device",
      "mobile",
      "client",
      "install",
      "app",
      "pwa",
      "home screen",
      "sign in",
      "sign out",
      "browser",
    ],
    label: "Clients",
    cluster: "system",
  },
  { id: "storage", searchTerms: ["cache", "index", "state directory"], label: "Storage", cluster: "system" },
  { id: "about", searchTerms: ["version", "credits", "license"], label: "About", cluster: "system" },
];

export const DEFAULT_SECTION_ID = "theme";

export function resolveSettingsSection(section: string | undefined, remembered: string | null): string {
  if (section !== undefined) {
    return section === "project" || isKnownSettingsSection(section) ? section : DEFAULT_SECTION_ID;
  }
  return remembered !== null && isKnownSettingsSection(remembered) ? remembered : DEFAULT_SECTION_ID;
}

export function settingsSectionLabel(id: string): string {
  if (id === "project") return "Project settings";
  return SETTINGS_SECTIONS.find((s) => s.id === id)?.label ?? id;
}

export function isKnownSettingsSection(id: string): boolean {
  return SETTINGS_SECTIONS.some((s) => s.id === id);
}

function normalizeSettingsQuery(query: string): string {
  return query.trim().toLowerCase().replace(/[‐‑]/g, "-").replace(/\s+/g, " ");
}

export function matchesSettingsSection(section: SettingsSection, query: string, iPhone = false): boolean {
  const needle = normalizeSettingsQuery(query);
  return (
    section.label.toLowerCase().includes(needle) ||
    section.searchTerms.some((term) => term.toLowerCase().includes(needle)) ||
    (iPhone && !!section.iPhoneSearchTerms?.some((term) => term.toLowerCase().includes(needle)))
  );
}

// Keep partial matches visible. Enter prefers an exact destination label
// (Agents vs AGENTS.md), then an unambiguous role or control name.
export function settingsEnterTarget(matches: readonly SettingsSection[], query: string): SettingsSection | undefined {
  const needle = normalizeSettingsQuery(query);
  if (!needle) return undefined;
  if (matches.length === 1) return matches[0];
  const labels = matches.filter((section) => section.label.toLowerCase() === needle);
  if (labels.length) return labels.length === 1 ? labels[0] : undefined;
  const terms = matches.filter((section) => section.searchTerms.some((term) => term.toLowerCase() === needle));
  return terms.length === 1 ? terms[0] : undefined;
}
