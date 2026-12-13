import type { InstanceEntry } from "@evener/appwire-client";
import { hubInstance } from "@evener/appwire-client/testing/hubWireFixtures";
import { act, screen, waitFor } from "@testing-library/react";
import { expect, test } from "vitest";
import {
  completionDraft,
  installSpawnTestHooks,
  modelListRequests,
  modelTrigger,
  modelValue,
  readyClient,
  renderSpawn,
  settled,
  setupUser,
  setWorkingDir,
} from "./spawnTestUtils";

installSpawnTestHooks();

function availabilityClient() {
  return readyClient((fake) => {
    fake.on("evener/instance/list", () => ({
      instances: [
        { ...hubInstance("openai"), disabled: true },
        { ...hubInstance("anthropic"), disabled: false },
      ] satisfies InstanceEntry[],
      availableProviders: [],
    }));
    fake.on("model/list", () => ({
      data: [
        { provider: "openai", model: "gpt-5", displayName: "openai/gpt-5", instanceDisabled: true },
        { provider: "anthropic", model: "claude-sonnet-4-5", displayName: "anthropic/claude-sonnet-4-5" },
      ],
    }));
  });
}

test("every Spawn catalog request opts into the complete usable catalog", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await waitFor(() => expect(modelListRequests(fake).some((params) => params.cwd === "/tmp/project")).toBe(true));
  expect(modelListRequests(fake).length).toBeGreaterThan(0);
  expect(modelListRequests(fake).every((params) => params.includeDisabled === true)).toBe(true);
});

test("a draft can include a hub-off instance in the real model picker", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  act(() => {
    completionDraft("/tmp/project").fields.setState({
      sessionInstances: { source: "local", enabled: { openai: true, anthropic: false } },
    });
  });
  await user.click(modelTrigger());
  const picker = await screen.findByRole("combobox", { name: "Model" });
  expect(picker).toBeTruthy();
  expect(await screen.findByText("openai/gpt-5")).toBeTruthy();
  expect(screen.queryByText("anthropic/claude-sonnet-4-5")).toBeNull();
});

test("automatic default fallback reads only session-enabled instances", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("evener/launch/resolve", () => ({
    effective: { model: "openai/gpt-5" },
    layers: {},
    provenance: {},
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await waitFor(() => expect(modelValue().textContent).toBe("anthropic/claude-sonnet-4-5"));
});

test("a global refresh preserves a model enabled only for this draft", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("model/list", (params) => ({
    data: [
      { provider: "openai", model: "gpt-5", instanceDisabled: true },
      { provider: "anthropic", model: "claude-sonnet-4-5" },
    ].filter((descriptor) => params.includeDisabled === true || !descriptor.instanceDisabled),
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  act(() => {
    completionDraft("/tmp/project").fields.setState({
      model: "openai/gpt-5",
      sessionInstances: { source: "local", enabled: { openai: true } },
    });
  });
  await settled();
  act(() => {
    fake.emitNotification({ method: "evener/auth/updated", params: { originClientId: "another-page" } });
  });
  await settled();
  expect(completionDraft("/tmp/project").fields.getState().model).toBe("openai/gpt-5");
});
