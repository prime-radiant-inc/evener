import { type LaunchConfigLayer, WireError } from "@evener/appwire-client";
import { callsTo } from "@evener/appwire-client/testing/fakeClient";
import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { resetConnectionStoreForTests } from "../../../stores/connection";
import { resetExtensionsStoreForTests } from "../../../stores/extensions";
import { connectReadyFakeClient } from "../../../testing/connectionTestUtils";
import { PluginsDirsSection } from "./pluginsDirs";
import { shownReasons } from "./reasonTestUtils";
import { SkillsDirsSection } from "./skillsDirs";

beforeEach(() => {
  resetConnectionStoreForTests();
  resetExtensionsStoreForTests();
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

function connectDirectories(layer: LaunchConfigLayer = { pluginDirs: ["/opt/plugins"], skillsDirs: ["/opt/skills"] }) {
  return connectReadyFakeClient((fake) => {
    fake.on("evener/launch/getLayer", () => layer);
  });
}

function skillRoots() {
  return {
    homeSkillsDir: "/host/home/.agents/skills",
    userSkillsDir: "/host/config/evener/skills",
  };
}

// The four discovery rows stay in precedence order even if the host can't
// supply the two middle roots. Only the project row has two relative paths.
async function discoveryPaths() {
  const rows = await screen.findAllByRole("term");
  expect(new Set(rows.map((row) => row.textContent.trim()).filter(Boolean)).size).toBe(4);
  return rows.map((row) => Array.from(row.nextElementSibling!.querySelectorAll("code"), (code) => code.textContent));
}

test("renders a heading and the pluginDirs entries, not skillsDirs", async () => {
  const fake = connectDirectories();
  render(<PluginsDirsSection />);
  expect(await screen.findByRole("heading", { level: 2 })).toBeTruthy();
  expect(await screen.findByText("/opt/plugins")).toBeTruthy();
  expect(screen.queryByText("/opt/skills")).toBeNull();
  expect(fake.calls.filter((call) => call.method === "evener/launch/getLayer").map((call) => call.params)).toEqual([
    { cwd: "/", layer: "global" },
  ]);
});

test("renders the full discovery order and the extra skillsDirs entries, not pluginDirs", async () => {
  const fake = connectDirectories();
  fake.on("evener/settings/skillDirs/get", skillRoots);
  render(<SkillsDirsSection />);
  expect(await screen.findByRole("heading", { level: 2 })).toBeTruthy();
  expect(await discoveryPaths()).toEqual([
    [],
    ["/host/home/.agents/skills"],
    ["/host/config/evener/skills"],
    [".agents/skills", "skills/"],
  ]);
  expect(await screen.findByText("/opt/skills")).toBeTruthy();
  expect(document.querySelector("[data-count]")?.getAttribute("data-count")).toBe("1");
  expect(screen.queryByText("/opt/plugins")).toBeNull();
  expect(fake.calls.filter((call) => call.method === "evener/launch/getLayer").map((call) => call.params)).toEqual([
    { cwd: "/", layer: "global" },
  ]);
});

test("a failed built-in read offers a retry that reads the roots again", async () => {
  const fake = connectDirectories({ skillsDirs: [] });
  let reads = 0;
  fake.on("evener/settings/skillDirs/get", () => {
    reads += 1;
    if (reads === 1) throw new Error("temporary read failure");
    return {
      homeSkillsDir: "/recovered/home/.agents/skills",
      userSkillsDir: "/recovered/config/evener/skills",
    };
  });
  const user = userEvent.setup();
  render(<SkillsDirsSection />);
  const retry = await screen.findByRole("button", { name: "Retry" });
  expect(shownReasons()).toContain("refresh-failed");
  expect(await discoveryPaths()).toEqual([[], [], [], [".agents/skills", "skills/"]]);
  await user.click(retry);
  expect(await screen.findByText("/recovered/home/.agents/skills")).toBeTruthy();
  expect(shownReasons()).not.toContain("refresh-failed");
  expect(reads).toBe(2);
});

test("keeps the built-in discovery order visible when an older host lacks the read", async () => {
  const fake = connectDirectories({ skillsDirs: [] });
  fake.on("evener/settings/skillDirs/get", () => {
    throw new WireError("fixture-method-unavailable", -32601);
  });
  render(<SkillsDirsSection />);
  expect(await discoveryPaths()).toEqual([[], [], [], [".agents/skills", "skills/"]]);
  expect(callsTo(fake, "evener/settings/skillDirs/get")).toBe(1);
  expect(shownReasons()).not.toContain("refresh-failed");
  expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
  expect(screen.queryByText("/host/home/.agents/skills")).toBeNull();
});

test.each([
  ["skillsDirs", "pluginDirs", SkillsDirsSection, "/existing-plugin", "/opt/new-skill"],
  ["pluginDirs", "skillsDirs", PluginsDirsSection, "/existing-skill", "/opt/new"],
] as const)("saving a new entry writes it to the %s field, not %s", async (field, other, Section, existing, path) => {
  const fake = connectDirectories({ [field]: [], [other]: [existing] });
  if (field === "skillsDirs") fake.on("evener/settings/skillDirs/get", skillRoots);
  fake.on("evener/path/validate", () => ({ path, valid: true }));
  fake.on("evener/launch/setLayer", () => ({ effective: {}, layers: {}, provenance: {} }));
  fake.on("evener/paths/complete", () => ({ data: [] }));
  const user = userEvent.setup();
  render(<Section />);
  expect((await screen.findByTestId("empty-state")).dataset.reason).toBe("empty");
  await user.click(screen.getByRole("button", { name: /^New directory:/ }));
  const input = await screen.findByRole("textbox", { name: "Path" });
  await user.clear(input);
  await user.type(input, path);
  await user.keyboard("{Enter}");
  await user.click(screen.getByRole("button", { name: "Use this folder" }));
  await user.click(screen.getByRole("button", { name: "Add" }));
  expect(await screen.findByText(path)).toBeTruthy();
  expect(fake.calls.filter((call) => call.method === "evener/launch/setLayer").map((call) => call.params)).toEqual([
    { cwd: "/", layer: "global", config: { [field]: [path], [other]: [existing] } },
  ]);
});
