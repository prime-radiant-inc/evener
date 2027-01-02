import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, test } from "vitest";
import { setSettingsHost } from "../../../stores/settingsHost";
import { Toast } from "../../../widgets";
import {
  cleanupHostScopeForTests,
  connectWithBeta,
  expectForwardedHost,
  hasForwardedMethod,
  resetHostScopeForTests,
} from "./hostScopeTestUtils";
import { SkillsDirsHostScope } from "./skillsDirs";

// The Skills (dirs) settings surface's host scope (component 07b): a remote
// selection shows that host's own skill directories and writes them back
// through evener/host/request, never this hub's launch layer.

beforeEach(() => {
  resetHostScopeForTests("/settings/skills");
});

afterEach(() => {
  cleanupHostScopeForTests();
});

test("with this hub selected the section issues the plain launch calls and never the proxy", async () => {
  const fake = connectWithBeta({
    local: {
      "evener/launch/getLayer": () => ({ skillsDirs: ["/controller/skills"] }),
      "evener/settings/skillDirs/get": () => ({
        homeSkillsDir: "/controller/home/.agents/skills",
        userSkillsDir: "/controller/config/evener/skills",
      }),
    },
  });
  fake.on("evener/host/request", () => {
    throw new Error("the local hub must never route through the proxy");
  });

  render(<SkillsDirsHostScope />);

  expect(await screen.findByText("/controller/skills")).toBeTruthy();
  expect(await screen.findByText("/controller/home/.agents/skills")).toBeTruthy();
  expect(fake.calls.some((call) => call.method === "evener/host/request")).toBe(false);
});

test("a remote selection shows that host's own skill directories, never the controller's", async () => {
  const fake = connectWithBeta({
    local: {
      "evener/launch/getLayer": () => {
        throw new Error("a remote selection must not read this hub's launch layer");
      },
      "evener/settings/skillDirs/get": () => {
        throw new Error("a remote selection must not read this hub's built-in roots");
      },
    },
    beta: {
      "evener/launch/getLayer": () => ({ skillsDirs: ["/beta/skills"] }),
      "evener/settings/skillDirs/get": () => ({
        homeSkillsDir: "/beta/home/.agents/skills",
        userSkillsDir: "/beta/config/evener/skills",
      }),
    },
  });

  setSettingsHost("beta");
  render(<SkillsDirsHostScope />);

  expect(await screen.findByText("/beta/skills")).toBeTruthy();
  expect(await screen.findByText("/beta/home/.agents/skills")).toBeTruthy();
  expect(await screen.findByText("/beta/config/evener/skills")).toBeTruthy();
  expectForwardedHost(fake, "beta");
  expect(fake.calls.filter((call) => call.method.startsWith("evener/launch/"))).toEqual([]);
  expect(fake.calls.some((call) => call.method === "evener/settings/skillDirs/get")).toBe(false);
});

test("adding a skill directory writes that host's layer through the proxy, never this hub's", async () => {
  const fake = connectWithBeta({
    local: {
      "evener/launch/setLayer": () => {
        throw new Error("a remote selection must not write this hub's launch layer");
      },
    },
    beta: {
      "evener/launch/getLayer": () => ({ skillsDirs: [] }),
      "evener/settings/skillDirs/get": () => ({
        homeSkillsDir: "/beta/home/.agents/skills",
        userSkillsDir: "/beta/config/evener/skills",
      }),
      "evener/path/validate": () => ({ path: "/opt/new-skill", valid: true }),
      "evener/launch/setLayer": () => ({ effective: {}, layers: {}, provenance: {} }),
    },
  });

  setSettingsHost("beta");
  render(
    <>
      <Toast />
      <SkillsDirsHostScope />
    </>,
  );

  const user = userEvent.setup();
  await user.click(await screen.findByRole("button", { name: /^New directory:/ }));
  const input = await screen.findByRole("textbox", { name: "Path" });
  await user.clear(input);
  await user.type(input, "/opt/new-skill");
  await user.keyboard("{Enter}");
  await user.click(screen.getByRole("button", { name: "Use this folder" }));
  await user.click(screen.getByRole("button", { name: "Add" }));

  await waitFor(() => expect(hasForwardedMethod(fake, "evener/launch/setLayer")).toBe(true));
  expect(fake.calls.some((call) => call.method === "evener/launch/setLayer")).toBe(false);
});
