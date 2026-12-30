// @vitest-environment node
import { expect, test } from "vitest";
import {
  DEFAULT_SECTION_ID,
  isKnownSettingsSection,
  matchesSettingsSection,
  resolveSettingsSection,
  SETTINGS_CLUSTERS,
  SETTINGS_SECTIONS,
  settingsSectionLabel,
} from "./sections";

test("every section id is unique", () => {
  const ids = SETTINGS_SECTIONS.map((s) => s.id);
  expect(new Set(ids).size).toBe(ids.length);
});

test("every section belongs to its cluster, in navigation order", () => {
  expect(SETTINGS_SECTIONS.map((section) => [section.id, section.cluster])).toEqual([
    ["theme", "preferences"],
    ["transcript", "preferences"],
    ["keybindings", "preferences"],
    ["notifications", "preferences"],
    ["credentials", "agents-models"],
    ["agents", "agents-models"],
    ["external-harnesses", "agents-models"],
    ["agents-md", "agents-models"],
    ["launch-evener", "agents-models"],
    ["plugins-manager", "extensions"],
    ["skills", "extensions"],
    ["mcp", "extensions"],
    ["hub", "system"],
    ["hosts", "system"],
    ["clients", "system"],
    ["storage", "system"],
    ["about", "system"],
  ]);
});

test.each([
  ["", true],
  ["   ", true],
  ["  ExAm  ", true],
  [" control ", true],
  ["missing", false],
  ["example control", false],
])("matches labels and separate terms for query %s", (query, expected) => {
  expect(
    matchesSettingsSection({ id: "test", label: "Example", searchTerms: ["Control"], cluster: "preferences" }, query),
  ).toBe(expected);
});

test.each([
  ["  BUILT‑IN   agents  ", "agents"],
  [" agent   roles ", "agents"],
  ["built-in", "agents"],
  ["built in agents", "agents"],
  ["builtin", "agents"],
  ["agent file", "agents"],
  ["roles", "agents"],
  ["sub agent", "agents"],
  ["roster", "agents"],
  ["delegated task", "agents"],
  ["OAuth", "credentials"],
  ["endpoint", "credentials"],
  ["token", "credentials"],
  ["sign in", "credentials"],
  ["Desktop notifications", "notifications"],
  ["Title bar count", "notifications"],
  ["Browser tab indicator", "notifications"],
  ["badge", "notifications"],
  ["Loud for", "notifications"],
  ["Alert for", "notifications"],
  ["approval", "notifications"],
  ["questions", "notifications"],
  ["Phone density", "theme"],
  ["mobile layout", "transcript"],
  ["desktop layout", "transcript"],
  ["quiet", "notifications"],
  ["pairing", "clients"],
  ["composer", "keybindings"],
  ["favicon", "notifications"],
  ["transcript", "transcript"],
  ["cost", "transcript"],
  ["open at unread", "transcript"],
  ["Open at unread replies", "transcript"],
  ["mobile", "clients"],
  ["install", "clients"],
  ["session defaults", "launch-evener"],
  ["launch", "launch-evener"],
])("control query %s finds its owning destination %s", (query, owner) => {
  expect(
    SETTINGS_SECTIONS.filter((section) => matchesSettingsSection(section, query)).map((section) => section.id),
  ).toContain(owner);
});

test.each(["origin", "TLS"])("unsupported Hub field %s does not offer a destination", (query) => {
  expect(SETTINGS_SECTIONS.filter((section) => matchesSettingsSection(section, query))).toEqual([]);
});

test("SETTINGS_CLUSTERS lists the 4 labeled clusters in nav order, each with a label", () => {
  expect(SETTINGS_CLUSTERS.map((c) => c.id)).toEqual(["preferences", "agents-models", "extensions", "system"]);
  for (const cluster of SETTINGS_CLUSTERS) expect(cluster.label).not.toBe("");
});

test("every section's cluster field (when set) references a real cluster id", () => {
  const clusterIds = new Set(SETTINGS_CLUSTERS.map((c) => c.id));
  for (const section of SETTINGS_SECTIONS) {
    if (section.cluster !== undefined) expect(clusterIds.has(section.cluster)).toBe(true);
  }
});

test("DEFAULT_SECTION_ID names the Appearance preference", () => {
  const match = SETTINGS_SECTIONS.find((s) => s.id === DEFAULT_SECTION_ID);
  expect(match).toBeDefined();
  expect(match?.id).toBe("theme");
  expect(match?.cluster).toBe("preferences");
});

test("settingsSectionLabel resolves a known id to that section's own label", () => {
  for (const section of SETTINGS_SECTIONS) {
    expect(section.label).not.toBe(section.id);
    expect(settingsSectionLabel(section.id)).toBe(section.label);
  }
});

test("settingsSectionLabel falls back to the raw id for an unknown section (e.g. a stale bookmark)", () => {
  expect(settingsSectionLabel("some-removed-section")).toBe("some-removed-section");
});

test("isKnownSettingsSection distinguishes real ids from unknown ones", () => {
  expect(isKnownSettingsSection("hub")).toBe(true);
  expect(isKnownSettingsSection("not-a-real-section")).toBe(false);
});

test.each([
  [undefined, null, "theme"],
  [undefined, "notifications", "notifications"],
  ["display", "notifications", "theme"],
  ["general", "notifications", "theme"],
  ["plugins", "notifications", "theme"],
  ["inrepo", "notifications", "theme"],
  ["mobile", "notifications", "theme"],
  [undefined, "inrepo", "theme"],
  [undefined, "plugins", "theme"],
  ["plugins-manager", "notifications", "plugins-manager"],
  [undefined, "general", "theme"],
  ["unrecognized", "notifications", "theme"],
  ["project", "theme", "project"],
  [undefined, "project", "theme"],
  [undefined, "display", "theme"],
  ["hub", "notifications", "hub"],
] as const)("resolves explicit %s and remembered %s to %s", (explicit, remembered, expected) => {
  expect(resolveSettingsSection(explicit, remembered)).toBe(expected);
});

test("Input & shortcuts can be found by either switch label", () => {
  const section = SETTINGS_SECTIONS.find((s) => s.id === "keybindings")!;
  for (const query of ["Character-key shortcuts", "character key", "Enter sends", "steer"]) {
    expect(matchesSettingsSection(section, query)).toBe(true);
  }
});

test.each(["Hold alerts", "haptics", "in-app alerts"])("only offers native controls on iPhone for %s", (query) => {
  const matches = (native: boolean) =>
    SETTINGS_SECTIONS.filter((section) => matchesSettingsSection(section, query, native)).map((section) => section.id);
  expect(matches(true)).toContain("notifications");
  expect(matches(false)).not.toContain("notifications");
});

test.each(["default", "explorer", "subagent", "doctor"])("agent role %s finds the roster", (query) => {
  const agents = SETTINGS_SECTIONS.find((section) => section.id === "agents")!;
  expect(matchesSettingsSection(agents, query)).toBe(true);
});

test.each([
  ["model", "credentials"],
  ["custom model", "credentials"],
  ["defaults", "launch-evener"],
])("routes %s to the control owner, outside the roster", (query, owner) => {
  expect(
    SETTINGS_SECTIONS.filter((section) => matchesSettingsSection(section, query)).map((section) => section.id),
  ).toEqual([owner]);
});

test.each(["agents md", "AGENTS.md", "instructions", "personal instructions", "agent instructions"])(
  "%s leads to the instructions file alone",
  (query) => {
    expect(
      SETTINGS_SECTIONS.filter((section) => matchesSettingsSection(section, query)).map((section) => section.id),
    ).toEqual(["agents-md"]);
  },
);
