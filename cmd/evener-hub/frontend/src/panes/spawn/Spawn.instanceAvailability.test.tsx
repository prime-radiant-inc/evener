import "../session/testing/editorGeometry";
import type {
  HostRequestParams,
  InstanceEntry,
  LaunchConfigLayer,
  LaunchOption,
  ThreadStartResponse,
} from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { hubInstance } from "@evener/appwire-client/testing/hubWireFixtures";
import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { expect, test, vi } from "vitest";
import {
  chooseHost,
  completionDraft,
  completionNavigate,
  effortOptionValues,
  effortSelect,
  fillPrompt,
  installSpawnTestHooks,
  modelListRequests,
  modelTrigger,
  modelValue,
  promptField,
  readyClient,
  renderSpawn,
  routedDiscoveryDefault,
  seedSources,
  settled,
  setupUser,
  setWorkingDir,
  startResponse,
} from "./spawnTestUtils";

installSpawnTestHooks();

async function waitForStartReady(): Promise<void> {
  await waitFor(() => expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(false));
}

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

test("the Advanced switch changes only the current draft", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await user.click(screen.getByText("Advanced"));
  const toggle = await screen.findByRole("switch", { name: "openai" });
  expect(toggle.getAttribute("aria-checked")).toBe("false");
  await user.click(toggle);
  expect(toggle.getAttribute("aria-checked")).toBe("true");
  expect(completionDraft("/tmp/project").fields.getState().sessionInstances).toEqual({
    source: "local",
    enabled: { openai: true },
  });
  expect(fake.calls.filter((call) => call.method === "evener/instance/setDisabled")).toEqual([]);
  await user.click(modelTrigger());
  expect(await screen.findByText("openai/gpt-5")).toBeTruthy();
});

test("an availability toggle reuses the current launch resolution", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("evener/launch/resolve", () => ({
    effective: { model: "anthropic/claude-sonnet-4-5" },
    layers: {},
    provenance: {},
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await waitFor(() => expect(modelValue().textContent).toContain("anthropic/claude-sonnet-4-5"));
  const resolutions = fake.calls.filter((call) => call.method === "evener/launch/resolve").length;

  await user.click(screen.getByText("Advanced"));
  await user.click(await screen.findByRole("switch", { name: "openai" }));
  await act(() => vi.advanceTimersByTimeAsync(300));
  await settled();

  expect(fake.calls.filter((call) => call.method === "evener/launch/resolve")).toHaveLength(resolutions);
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
  expect(completionDraft("/tmp/project").fields.getState().model).toBe("");
});

function singleHubOffClient() {
  return readyClient((fake) => {
    fake.on("evener/instance/list", () => ({
      instances: [{ ...hubInstance("openai"), disabled: true }],
      availableProviders: [],
    }));
    fake.on("model/list", () => ({ data: [{ provider: "openai", model: "gpt-5", instanceDisabled: true }] }));
    fake.on("evener/launch/resolve", () => ({ effective: { model: "openai/gpt-5" }, layers: {}, provenance: {} }));
  });
}

test.each(["pending", "error"] as const)(
  "a %s default resolution never auto-selects a catalog model",
  async (status) => {
    const user = setupUser();
    const resolution = deferred<never>();
    const fake = availabilityClient();
    fake.on("evener/launch/resolve", () => {
      if (status === "error") throw new Error("resolution unavailable");
      return resolution.promise;
    });
    renderSpawn(fake);
    await settled();
    await setWorkingDir(user, "/tmp/project");
    await act(() => vi.advanceTimersByTimeAsync(300));
    await settled();
    await waitForStartReady();
    await user.click(screen.getByTestId("spawn-submit"));
    await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
    const params = fake.calls.find((call) => call.method === "thread/start")?.params as { model?: string };
    expect(params.model).toBeUndefined();
    expect(completionDraft("/tmp/project").fields.getState().model).toBe("");
  },
);

test("a resolve error stays fail-open when toggle state has no actual exclusions", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("evener/launch/resolve", () => {
    throw new Error("resolution unavailable");
  });
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await user.click(screen.getByText("Advanced"));
  const anthropic = await screen.findByRole("switch", { name: "anthropic" });
  await user.click(anthropic);
  await user.click(anthropic);
  await act(() => vi.advanceTimersByTimeAsync(300));
  await settled();
  await waitForStartReady();
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  const params = fake.calls.find((call) => call.method === "thread/start")?.params as { model?: string };
  expect(params.model).toBeUndefined();
});

test("Start waits for the selected host's instance discovery", async () => {
  const user = setupUser();
  const instances = deferred<{ instances: InstanceEntry[]; availableProviders: never[] }>();
  const fake = readyClient((client) => {
    client.on("evener/instance/list", () => instances.promise);
    client.on("model/list", () => ({
      data: [
        { provider: "openai", model: "gpt-5", instanceDisabled: true },
        { provider: "anthropic", model: "claude-sonnet-4-5" },
      ],
    }));
    client.on("evener/launch/resolve", () => ({
      effective: { model: "openai/gpt-5" },
      layers: {},
      provenance: {},
    }));
  });
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await waitFor(() => expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(true));
  fireEvent.keyDown(promptField(), { key: "Enter", ctrlKey: true });
  expect(fake.calls.filter((call) => call.method === "thread/start")).toEqual([]);
});

test("an excluded resolved default cannot start through the button or keyboard", async () => {
  const user = setupUser();
  const fake = singleHubOffClient();
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await waitFor(() => expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(true));
  fireEvent.keyDown(promptField(), { key: "Enter", ctrlKey: true });
  await settled();
  expect(fake.calls.filter((call) => call.method === "thread/start")).toEqual([]);
});

function remoteHubOffClient() {
  return readyClient((client) => {
    client.on("evener/host/request", (params) => {
      const method = (params as HostRequestParams).method;
      if (method === "evener/instance/list") {
        return { instances: [{ ...hubInstance("openai"), disabled: true }], availableProviders: [] };
      }
      if (method === "model/list") {
        return { data: [{ provider: "openai", model: "gpt-5", instanceDisabled: true }] };
      }
      if (method === "evener/launch/resolve") {
        return { effective: { model: "openai/gpt-5" }, layers: {}, provenance: {} };
      }
      return routedDiscoveryDefault(method);
    });
  });
}

test("a remote launch cannot fall through to its excluded default", async () => {
  seedSources([
    { id: "local", label: "Local", kind: "local", online: true },
    { id: "buildbox", label: "buildbox", kind: "ssh", online: true },
  ]);
  const fake = remoteHubOffClient();
  window.history.pushState({}, "", "/new?dir=/tmp/remote-availability");
  renderSpawn(fake);
  await settled();
  await chooseHost("buildbox");
  await waitFor(() => expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(true));
  await fireEvent.keyDown(promptField(), { key: "Enter", ctrlKey: true });
  expect(fake.calls.filter((call) => call.method === "thread/start")).toEqual([]);
});

test("a remote draft launches an explicitly enabled hub-off default", async () => {
  const user = setupUser();
  seedSources([
    { id: "local", label: "Local", kind: "local", online: true },
    { id: "buildbox", label: "buildbox", kind: "ssh", online: true },
  ]);
  const fake = remoteHubOffClient();
  window.history.pushState({}, "", "/new?dir=/tmp/remote-availability");
  renderSpawn(fake);
  await settled();
  await chooseHost("buildbox");
  await user.click(screen.getByText("Advanced"));
  await user.click(await screen.findByRole("switch", { name: "openai" }));
  await waitFor(() => expect(modelValue().textContent).toContain("openai/gpt-5"));
  await waitForStartReady();
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    source: "buildbox",
    model: "openai/gpt-5",
  });
});

test.each([{ model: "openai/gpt-5" }, { fastCheapModel: "openai/gpt-5" }, { modelFallbacks: ["openai/gpt-5"] }])(
  "an excluded Advanced model field blocks submission: %j",
  async (advancedOverrides) => {
    const user = setupUser();
    const fake = availabilityClient();
    fake.on("evener/launch/resolve", () => ({
      effective: { model: "anthropic/claude-sonnet-4-5" },
      layers: {},
      provenance: {},
    }));
    const wireField = Object.keys(advancedOverrides)[0] as "model" | "fastCheapModel" | "modelFallbacks";
    const option: LaunchOption = {
      field: wireField,
      wireField,
      label: wireField,
      group: "model",
      kind: wireField === "modelFallbacks" ? "modelList" : "modelPicker",
      perLaunch: true,
    };
    fake.on("evener/launch/schema", () => ({ options: [option] }));
    renderSpawn(fake);
    await settled();
    await setWorkingDir(user, "/tmp/project");
    act(() => completionDraft("/tmp/project").fields.setState({ advancedOverrides }));
    await settled();
    await user.click(screen.getByTestId("spawn-submit"));
    await settled();
    expect(fake.calls.filter((call) => call.method === "thread/start")).toEqual([]);
  },
);

test("an Advanced model decision drives display and effort metadata", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("evener/instance/list", () => ({
    instances: [
      { ...hubInstance("openai"), disabled: false },
      { ...hubInstance("anthropic"), disabled: false },
    ],
    availableProviders: [],
  }));
  fake.on("model/list", () => ({
    data: [
      { provider: "openai", model: "gpt-5", supportsReasoning: true, reasoningEffortLevels: ["low"] },
      { provider: "anthropic", model: "claude-sonnet-4-5", supportsReasoning: true, reasoningEffortLevels: ["high"] },
    ],
  }));
  fake.on("evener/launch/resolve", () => ({
    effective: { model: "anthropic/claude-sonnet-4-5" },
    layers: {},
    provenance: {},
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await act(() => vi.advanceTimersByTimeAsync(300));
  await settled();
  act(() =>
    completionDraft("/tmp/project").fields.setState({
      model: "anthropic/claude-sonnet-4-5",
      advancedOverrides: { model: "OpenAI/gpt-5" },
    }),
  );
  await waitFor(() => expect(modelValue().textContent).toContain("openai/gpt-5"));
  expect(effortOptionValues()).toEqual(["", "low", "none"]);
  await waitForStartReady();
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({ model: "openai/gpt-5" });
});

test("a slash model preserves the draft effort for the restored model", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("evener/instance/list", () => ({
    instances: [
      { ...hubInstance("openai"), disabled: false },
      { ...hubInstance("anthropic"), disabled: false },
    ],
    availableProviders: [],
  }));
  fake.on("model/list", () => ({
    data: [
      { provider: "openai", model: "gpt-5", supportsReasoning: true, reasoningEffortLevels: ["low"] },
      { provider: "anthropic", model: "claude-sonnet-4-5", supportsReasoning: true, reasoningEffortLevels: ["high"] },
    ],
  }));
  fake.on("evener/launch/resolve", () => ({
    effective: { model: "anthropic/claude-sonnet-4-5" },
    layers: {},
    provenance: {},
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await act(() => vi.advanceTimersByTimeAsync(300));
  await settled();
  await user.selectOptions(effortSelect(), "high");
  await fillPrompt(user, "/model openai/gpt-5");
  await waitFor(() => expect(modelValue().textContent).toContain("openai/gpt-5"));
  expect(effortOptionValues()).toEqual(["", "low", "none"]);
  expect(effortSelect().value).toBe("");
  expect(completionDraft("/tmp/project").fields.getState().reasoningEffort).toBe("high");
  await waitForStartReady();
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).not.toHaveProperty(
    "reasoningEffort",
    "high",
  );
  await waitFor(() => expect(modelValue().textContent).toContain("anthropic/claude-sonnet-4-5"));
  expect(effortSelect().value).toBe("high");
});

test.each([false, true])(
  "slash effort uses the availability decision (default supports xhigh: %s)",
  async (defaultSupports) => {
    const user = setupUser();
    const fake = availabilityClient();
    fake.on("model/list", () => ({
      data: [
        {
          provider: "openai",
          model: "gpt-5",
          instanceDisabled: true,
          supportsReasoning: true,
          reasoningEffortLevels: defaultSupports ? ["xhigh"] : [],
        },
        {
          provider: "anthropic",
          model: "claude-sonnet-4-5",
          supportsReasoning: true,
          reasoningEffortLevels: ["xhigh"],
        },
      ],
    }));
    fake.on("evener/launch/resolve", () => ({
      effective: { model: "openai/gpt-5" },
      layers: {},
      provenance: {},
    }));
    renderSpawn(fake);
    await settled();
    await setWorkingDir(user, "/tmp/project");
    await act(() => vi.advanceTimersByTimeAsync(300));
    await settled();
    await waitFor(() => expect(modelValue().textContent).toContain("anthropic/claude-sonnet-4-5"));
    await fillPrompt(user, "/reasoning-effort xhigh");
    await waitForStartReady();
    await user.click(screen.getByTestId("spawn-submit"));
    await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
    expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
      model: "anthropic/claude-sonnet-4-5",
      reasoningEffort: "xhigh",
    });
  },
);

test("a valid slash model overrides an excluded Advanced primary model", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("evener/launch/schema", () => ({
    options: [
      {
        field: "model",
        wireField: "model",
        label: "Model",
        group: "model",
        kind: "modelPicker",
        perLaunch: true,
      } satisfies LaunchOption,
    ],
  }));
  fake.on("evener/launch/resolve", () => ({
    effective: { model: "anthropic/claude-sonnet-4-5" },
    layers: {},
    provenance: {},
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  act(() => completionDraft("/tmp/project").fields.setState({ advancedOverrides: { model: "openai/gpt-5" } }));
  await fillPrompt(user, "/model anthropic/claude-sonnet-4-5");
  await waitForStartReady();
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    modelProvider: "anthropic",
    model: "claude-sonnet-4-5",
  });
});

test("a slash display name uses its qualified model for the fast-cheap fallback", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("model/list", () => ({
    data: [
      { provider: "openai", model: "gpt-5", displayName: "GPT-5", instanceDisabled: true },
      { provider: "anthropic", model: "claude-sonnet-4-5", displayName: "Claude Sonnet" },
    ],
  }));
  fake.on("evener/launch/resolve", () => ({
    effective: { model: "openai/gpt-5", fastCheapModel: "openai/gpt-5" },
    layers: {},
    provenance: {},
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await act(() => vi.advanceTimersByTimeAsync(300));
  await settled();
  await fillPrompt(user, "/model Claude Sonnet");
  await waitForStartReady();
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    modelProvider: "anthropic",
    model: "claude-sonnet-4-5",
    launchOverrides: { fastCheapModel: "anthropic/claude-sonnet-4-5" },
  });
});

test("a slash model from an excluded instance cannot start", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("evener/launch/resolve", () => ({
    effective: { model: "anthropic/claude-sonnet-4-5" },
    layers: {},
    provenance: {},
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await fillPrompt(user, "/model openai/gpt-5");
  await user.click(screen.getByTestId("spawn-submit"));
  await settled();
  expect(fake.calls.filter((call) => call.method === "thread/start")).toEqual([]);
});

test("a secondary default resolved during preflight uses the latest availability", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("evener/instance/list", () => ({
    instances: [
      { ...hubInstance("openai"), disabled: false },
      { ...hubInstance("anthropic"), disabled: false },
    ],
    availableProviders: [],
  }));
  const secondary = deferred<{
    effective: { model: string; fastCheapModel: string; modelFallbacks: string[] };
    layers: Record<string, never>;
    provenance: Record<string, never>;
  }>();
  let resolutions = 0;
  fake.on("evener/launch/resolve", () => {
    resolutions += 1;
    if (resolutions === 1) {
      return { effective: { model: "anthropic/claude-sonnet-4-5" }, layers: {}, provenance: {} };
    }
    return secondary.promise;
  });
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await act(() => vi.advanceTimersByTimeAsync(300));
  await settled();
  act(() =>
    completionDraft("/tmp/project").fields.setState({
      model: "anthropic/claude-sonnet-4-5",
      sessionInstances: { source: "local", enabled: { openai: false } },
    }),
  );
  await waitForStartReady();
  const validation = deferred<{ path: string; valid: boolean }>();
  fake.on("evener/path/validate", () => validation.promise);
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.some((call) => call.method === "evener/path/validate")).toBe(true));
  act(() =>
    completionDraft("/tmp/project").fields.setState({
      advancedOverrides: { model: "anthropic/claude-sonnet-4-5" },
    }),
  );
  await act(() => vi.advanceTimersByTimeAsync(300));
  await waitFor(() => expect(resolutions).toBeGreaterThan(1));
  await act(async () =>
    secondary.resolve({
      effective: {
        model: "anthropic/claude-sonnet-4-5",
        fastCheapModel: "openai/gpt-5",
        modelFallbacks: ["openai/gpt-5"],
      },
      layers: {},
      provenance: {},
    }),
  );
  await settled();
  await act(async () => validation.resolve({ path: "/tmp/project", valid: true }));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    launchOverrides: {
      fastCheapModel: "anthropic/claude-sonnet-4-5",
      modelFallbacks: [],
    },
  });
});

test("final reconciliation catches an instance excluded during preflight", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("evener/launch/resolve", () => ({
    effective: { model: "anthropic/claude-sonnet-4-5" },
    layers: {},
    provenance: {},
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  const validation = deferred<{ path: string; valid: boolean }>();
  fake.on("evener/path/validate", () => validation.promise);
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.some((call) => call.method === "evener/path/validate")).toBe(true));
  act(() => {
    completionDraft("/tmp/project").fields.setState({
      sessionInstances: { source: "local", enabled: { anthropic: false } },
    });
  });
  await act(async () => validation.resolve({ path: "/tmp/project", valid: true }));
  await settled();
  expect(fake.calls.filter((call) => call.method === "thread/start")).toEqual([]);
});

test("a credential change during preflight cannot validate a stale slash model", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("evener/launch/resolve", () => ({
    effective: { model: "anthropic/claude-sonnet-4-5" },
    layers: {},
    provenance: {},
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await act(() => vi.advanceTimersByTimeAsync(300));
  await settled();
  await fillPrompt(user, "/model anthropic/claude-sonnet-4-5");
  await waitForStartReady();
  const validation = deferred<{ path: string; valid: boolean }>();
  fake.on("evener/path/validate", () => validation.promise);
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.some((call) => call.method === "evener/path/validate")).toBe(true));
  act(() => fake.emitNotification({ method: "evener/auth/updated", params: { originClientId: "another-page" } }));
  await settled();
  await act(async () => validation.resolve({ path: "/tmp/project", valid: true }));
  expect(fake.calls.filter((call) => call.method === "thread/start")).toEqual([]);
});

test("final reconciliation applies an Advanced primary chosen during preflight", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("evener/launch/resolve", () => ({
    effective: { model: "anthropic/claude-sonnet-4-5" },
    layers: {},
    provenance: {},
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await act(() => vi.advanceTimersByTimeAsync(300));
  await settled();
  act(() => {
    completionDraft("/tmp/project").fields.setState({ model: "anthropic/claude-sonnet-4-5" });
  });
  await waitForStartReady();
  const validation = deferred<{ path: string; valid: boolean }>();
  fake.on("evener/path/validate", () => validation.promise);
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.some((call) => call.method === "evener/path/validate")).toBe(true));
  const catalogRequests = modelListRequests(fake).length;
  act(() => {
    completionDraft("/tmp/project").fields.setState({
      advancedOverrides: { model: "openai/gpt-5" },
      sessionInstances: { source: "local", enabled: { openai: true } },
    });
  });
  await act(() => vi.advanceTimersByTimeAsync(300));
  expect(modelListRequests(fake)).toHaveLength(catalogRequests);
  await act(async () => validation.resolve({ path: "/tmp/project", valid: true }));

  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    model: "openai/gpt-5",
  });
});

test("repair navigation preserves the in-progress draft and host", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("evener/instance/list", () => ({
    instances: [
      { ...hubInstance("openai"), disabled: true },
      { ...hubInstance("anthropic"), name: "broken", loadError: "invalid" },
    ],
    availableProviders: [],
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await fillPrompt(user, "repair-draft-sentinel");
  await user.click(screen.getByText("Advanced"));
  const broken = screen.getByRole("switch", { name: "broken" }).closest("li");
  if (!broken) throw new Error("missing broken instance row");
  await user.click(within(broken).getByRole("link", { name: "disabled" }));
  await waitFor(() => expect(window.location.pathname).toBe("/settings/credentials"));
  expect(completionDraft("/tmp/project").fields.getState().prompt).toBe("repair-draft-sentinel");
  await completionNavigate("/new?dir=/tmp/project");
  expect(promptField().textContent).toBe("repair-draft-sentinel");
});

test("an accepted launch clears only the availability selection it consumed", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  const selection = { source: "local", enabled: { openai: true } };
  act(() => completionDraft("/tmp/project").fields.setState({ sessionInstances: selection, model: "openai/gpt-5" }));
  await waitForStartReady();
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.some((call) => call.method === "thread/start")).toBe(true));
  await waitFor(() => expect(completionDraft("/tmp/project").fields.getState().sessionInstances).toBeNull());
});

test("a launch preserves a newer availability change made while start is pending", async () => {
  const user = setupUser();
  const started = deferred<ThreadStartResponse>();
  const fake = availabilityClient();
  fake.on("thread/start", () => started.promise);
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  const original = { source: "local", enabled: { openai: true } };
  act(() => completionDraft("/tmp/project").fields.setState({ sessionInstances: original, model: "openai/gpt-5" }));
  await waitForStartReady();
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.some((call) => call.method === "thread/start")).toBe(true));
  const newer = { source: "local", enabled: { openai: false } };
  act(() => completionDraft("/tmp/project").fields.setState({ sessionInstances: newer }));
  await act(async () => started.resolve(startResponse("local:newer")));
  expect(completionDraft("/tmp/project").fields.getState().sessionInstances).toBe(newer);
});

test("a valid Advanced primary overrides an excluded top-level model", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("evener/launch/schema", () => ({
    options: [
      {
        field: "model",
        wireField: "model",
        label: "Model",
        group: "model",
        kind: "modelPicker",
        perLaunch: true,
      } satisfies LaunchOption,
    ],
  }));
  fake.on("evener/launch/resolve", () => ({
    effective: { model: "anthropic/claude-sonnet-4-5" },
    layers: {},
    provenance: {},
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  act(() =>
    completionDraft("/tmp/project").fields.setState({
      model: "openai/gpt-5",
      advancedOverrides: { model: "anthropic/claude-sonnet-4-5" },
    }),
  );
  await waitForStartReady();
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
});

test("an excluded inherited fallback is filtered while the valid primary launches", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("evener/launch/resolve", () => ({
    effective: { model: "anthropic/claude-sonnet-4-5", modelFallbacks: ["openai/gpt-5"] },
    layers: {},
    provenance: {},
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await waitFor(() => expect(modelValue().textContent).toContain("anthropic/claude-sonnet-4-5"));
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    launchOverrides: { modelFallbacks: [] },
  });
});

// The openrouter primary serves the full-ID model (anthropic/claude-opus-5)
// while the disabled anthropic instance stays in the list, so a full-ID
// inherited model resolves through that primary.
function openRouterClient(options: {
  effective: LaunchConfigLayer;
  configure?: (client: FakeClient) => void;
}): FakeClient {
  return readyClient((client) => {
    client.on("evener/instance/list", () => ({
      instances: [
        { ...hubInstance("anthropic"), name: "openrouter", providerId: "openrouter", disabled: false },
        { ...hubInstance("anthropic"), disabled: true },
      ] satisfies InstanceEntry[],
      availableProviders: [],
    }));
    client.on("model/list", () => ({
      data: [
        { provider: "openrouter", model: "anthropic/claude-opus-5", displayName: "OpenRouter Claude Opus" },
        { provider: "anthropic", model: "claude-sonnet-4-5", displayName: "Anthropic Claude", instanceDisabled: true },
      ],
    }));
    client.on("evener/launch/resolve", () => ({
      effective: options.effective,
      layers: {},
      provenance: {},
    }));
    options.configure?.(client);
  });
}

test("an inherited full-ID fallback stays when the primary instance serves it", async () => {
  const user = setupUser();
  const fake = readyClient((client) => {
    client.on("evener/instance/list", () => ({
      instances: [
        { ...hubInstance("anthropic"), name: "openrouter", providerId: "openrouter", disabled: false },
        { ...hubInstance("anthropic"), disabled: true },
      ] satisfies InstanceEntry[],
      availableProviders: [],
    }));
    client.on("model/list", () => ({
      data: [
        { provider: "openrouter", model: "anthropic/claude-opus-5", displayName: "OpenRouter Claude Opus" },
        { provider: "anthropic", model: "claude-sonnet-4-5", displayName: "Anthropic Claude", instanceDisabled: true },
      ],
    }));
    client.on("evener/launch/resolve", () => ({
      effective: {
        model: "openrouter/anthropic/claude-opus-5",
        modelFallbacks: ["anthropic/claude-opus-5", "anthropic/claude-sonnet-4-5"],
      },
      layers: {},
      provenance: {},
    }));
  });
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await waitFor(() => expect(modelValue().textContent).toContain("openrouter/anthropic/claude-opus-5"));
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    launchOverrides: { modelFallbacks: ["anthropic/claude-opus-5"] },
  });
});

test("an inherited full-ID fast-cheap model is qualified to the primary instance", async () => {
  const user = setupUser();
  const fake = readyClient((client) => {
    client.on("evener/instance/list", () => ({
      instances: [
        { ...hubInstance("anthropic"), name: "openrouter", providerId: "openrouter", disabled: false },
        { ...hubInstance("anthropic"), disabled: true },
      ] satisfies InstanceEntry[],
      availableProviders: [],
    }));
    client.on("model/list", () => ({
      data: [
        { provider: "openrouter", model: "anthropic/claude-opus-5", displayName: "OpenRouter Claude Opus" },
        { provider: "anthropic", model: "claude-sonnet-4-5", displayName: "Anthropic Claude", instanceDisabled: true },
      ],
    }));
    client.on("evener/launch/resolve", () => ({
      effective: {
        model: "openrouter/anthropic/claude-opus-5",
        fastCheapModel: "anthropic/claude-opus-5",
      },
      layers: {},
      provenance: {},
    }));
  });
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await waitFor(() => expect(modelValue().textContent).toContain("openrouter/anthropic/claude-opus-5"));
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    launchOverrides: { fastCheapModel: "openrouter/anthropic/claude-opus-5" },
  });
});

const openRouterRows: Array<{
  outcome: string;
  effective: LaunchConfigLayer;
  expected: Record<string, unknown>;
}> = [
  {
    outcome: "an inherited full-ID fallback stays when the primary instance serves it",
    effective: {
      model: "openrouter/anthropic/claude-opus-5",
      modelFallbacks: ["anthropic/claude-opus-5", "anthropic/claude-sonnet-4-5"],
    },
    expected: { modelFallbacks: ["anthropic/claude-opus-5"] },
  },
  {
    outcome: "an inherited full-ID fast-cheap model is qualified to the primary instance",
    effective: {
      model: "openrouter/anthropic/claude-opus-5",
      fastCheapModel: "anthropic/claude-opus-5",
    },
    expected: { fastCheapModel: "openrouter/anthropic/claude-opus-5" },
  },
];
test.each(openRouterRows)("$outcome", async ({ effective, expected }) => {
  const user = setupUser();
  const fake = openRouterClient({ effective });
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await waitFor(() => expect(modelValue().textContent).toContain("openrouter/anthropic/claude-opus-5"));
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    launchOverrides: expected,
  });
});

test("an explicit full-ID fast-cheap override is qualified to the primary instance", async () => {
  const user = setupUser();
  const fake = readyClient((client) => {
    client.on("evener/instance/list", () => ({
      instances: [
        { ...hubInstance("anthropic"), name: "openrouter", providerId: "openrouter", disabled: false },
        { ...hubInstance("anthropic"), disabled: true },
      ] satisfies InstanceEntry[],
      availableProviders: [],
    }));
    client.on("model/list", () => ({
      data: [
        { provider: "openrouter", model: "anthropic/claude-opus-5", displayName: "OpenRouter Claude Opus" },
        { provider: "anthropic", model: "claude-sonnet-4-5", displayName: "Anthropic Claude", instanceDisabled: true },
      ],
    }));
    client.on("evener/launch/resolve", () => ({
      effective: { model: "openrouter/anthropic/claude-opus-5" },
      layers: {},
      provenance: {},
    }));
    client.on("evener/launch/schema", () => ({
      options: [
        {
          field: "fastCheapModel",
          wireField: "fastCheapModel",
          label: "Fast cheap model",
          group: "model",
          kind: "modelPicker",
          perLaunch: true,
        } satisfies LaunchOption,
      ],
    }));
  });
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  act(() =>
    completionDraft("/tmp/project").fields.setState({
      advancedOverrides: { fastCheapModel: "anthropic/claude-opus-5" },
    }),
  );
  await act(() => vi.advanceTimersByTimeAsync(300));
  await settled();
  await waitFor(() => expect(modelValue().textContent).toContain("openrouter/anthropic/claude-opus-5"));
  await waitForStartReady();
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    launchOverrides: { fastCheapModel: "openrouter/anthropic/claude-opus-5" },
  });
});

test("broken provider files preserve draft filtering and make switches read-only", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("evener/launch/resolve", () => ({
    effective: { model: "anthropic/claude-sonnet-4-5" },
    layers: {},
    provenance: {},
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await user.click(screen.getByText("Advanced"));
  const toggle = await screen.findByRole("switch", { name: "anthropic" });
  await user.click(toggle);
  expect(toggle.getAttribute("aria-checked")).toBe("false");
  fake.on("evener/instance/list", () => ({
    instances: [{ ...hubInstance("openai"), disabled: true }, hubInstance("anthropic")],
    availableProviders: [],
    writesRefused: true,
  }));
  act(() => fake.emitNotification({ method: "evener/auth/updated", params: { originClientId: "another-page" } }));
  await act(() => vi.advanceTimersByTimeAsync(300));
  await settled();
  const restored = await screen.findByRole("switch", { name: "anthropic" });
  expect(restored.getAttribute("aria-checked")).toBe("false");
  await waitFor(() => expect((restored as HTMLButtonElement).disabled).toBe(true));
  fireEvent.keyDown(promptField(), { key: "Enter", ctrlKey: true });
  await settled();
  expect(fake.calls.filter((call) => call.method === "thread/start")).toEqual([]);
});

test("a host change clears the old host's availability overrides", async () => {
  seedSources([
    { id: "local", label: "Local", kind: "local", online: true },
    { id: "buildbox", label: "buildbox", kind: "ssh", online: true },
  ]);
  const fake = availabilityClient();
  renderSpawn(fake);
  await settled();
  await setWorkingDir(setupUser(), "/tmp/project");
  act(() =>
    completionDraft("/tmp/project").fields.setState({
      sessionInstances: { source: "local", enabled: { openai: true } },
    }),
  );
  await chooseHost("buildbox");
  await chooseHost("Local");
  expect(completionDraft("/tmp/project").fields.getState().sessionInstances).toBeNull();
});

test("opting into a hub-off default submits it without saving a sticky default", async () => {
  const user = setupUser();
  const fake = singleHubOffClient();
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await user.click(screen.getByText("Advanced"));
  await user.click(await screen.findByRole("switch", { name: "openai" }));
  await waitFor(() => expect(modelValue().textContent).toContain("openai/gpt-5"));
  await waitForStartReady();
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    model: "openai/gpt-5",
  });
  expect(localStorage.getItem("evener-hub.spawn-defaults.global.model")).toBeNull();
  expect(JSON.parse(localStorage.getItem("evener-hub.spawn-defaults./tmp/project") ?? "{}")).not.toHaveProperty(
    "model",
  );
});

test("an opted-in default launches explicitly during the catalog debounce", async () => {
  const user = setupUser();
  const fake = singleHubOffClient();
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await act(() => vi.advanceTimersByTimeAsync(300));
  await settled();
  await user.click(screen.getByText("Advanced"));
  await user.click(await screen.findByRole("switch", { name: "openai" }));
  await waitForStartReady();
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    model: "openai/gpt-5",
  });
});

test("an opted-in default canonicalizes provider casing through the catalog", async () => {
  const user = setupUser();
  const fake = singleHubOffClient();
  fake.on("evener/launch/resolve", () => ({
    effective: { model: "OpenAI/gpt-5" },
    layers: {},
    provenance: {},
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await user.click(screen.getByText("Advanced"));
  await user.click(await screen.findByRole("switch", { name: "openai" }));
  await act(() => vi.advanceTimersByTimeAsync(300));
  await settled();
  await waitForStartReady();
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    model: "openai/gpt-5",
  });
  expect(completionDraft("/tmp/project").fields.getState().model).toBe("");
  expect(localStorage.getItem("evener-hub.spawn-defaults.global.model")).toBeNull();
});

test("an opted-in hub-off default absent from the filtered catalog is not adopted", async () => {
  const user = setupUser();
  const fake = readyClient((client) => {
    client.on("evener/instance/list", () => ({
      instances: [{ ...hubInstance("openai"), disabled: true }],
      availableProviders: [],
    }));
    client.on("model/list", () => ({
      data: [{ provider: "openai", model: "gpt-5", instanceDisabled: true }],
    }));
    client.on("evener/launch/resolve", () => ({
      effective: { model: "openai/gpt-4.1" },
      layers: {},
      provenance: {},
    }));
  });
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await user.click(screen.getByText("Advanced"));
  await user.click(await screen.findByRole("switch", { name: "openai" }));
  await act(() => vi.advanceTimersByTimeAsync(300));
  await settled();

  expect(completionDraft("/tmp/project").fields.getState().model).not.toBe("openai/gpt-4.1");
  await waitFor(() => expect((screen.getByTestId("spawn-submit") as HTMLButtonElement).disabled).toBe(true));
});

test("a fallback caused by draft availability does not save a sticky default", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("evener/launch/resolve", () => ({
    effective: { model: "anthropic/claude-sonnet-4-5" },
    layers: {},
    provenance: {},
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await waitFor(() => expect(modelValue().textContent).toContain("anthropic/claude-sonnet-4-5"));
  await user.click(screen.getByText("Advanced"));
  await user.click(await screen.findByRole("switch", { name: "openai" }));
  await user.click(screen.getByRole("switch", { name: "anthropic" }));
  await waitFor(() => expect(modelValue().textContent).toContain("openai/gpt-5"));
  expect(completionDraft("/tmp/project").fields.getState().model).toBe("");
  await waitForStartReady();
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({ model: "openai/gpt-5" });
  expect(localStorage.getItem("evener-hub.spawn-defaults.global.model")).toBeNull();
  expect(JSON.parse(localStorage.getItem("evener-hub.spawn-defaults./tmp/project") ?? "{}")).not.toHaveProperty(
    "model",
  );
  await waitFor(() => expect(completionDraft("/tmp/project").fields.getState().model).toBe(""));
});

test("restoring a default instance retires its automatic fallback", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("evener/launch/resolve", () => ({
    effective: { model: "anthropic/claude-sonnet-4-5" },
    layers: {},
    provenance: {},
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await waitFor(() => expect(modelValue().textContent).toContain("anthropic/claude-sonnet-4-5"));
  await user.click(screen.getByText("Advanced"));
  await user.click(await screen.findByRole("switch", { name: "openai" }));
  await user.click(screen.getByRole("switch", { name: "anthropic" }));
  await waitFor(() => expect(modelValue().textContent).toContain("openai/gpt-5"));
  expect(completionDraft("/tmp/project").fields.getState().model).toBe("");
  await user.click(screen.getByRole("switch", { name: "anthropic" }));
  await waitFor(() => expect(modelValue().textContent).toContain("anthropic/claude-sonnet-4-5"));
  expect(completionDraft("/tmp/project").fields.getState().model).toBe("");
});

test("an automatic fallback preserves and restores the chosen effort", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("model/list", () => ({
    data: [
      {
        provider: "openai",
        model: "gpt-5",
        displayName: "openai/gpt-5",
        instanceDisabled: true,
        supportsReasoning: true,
        reasoningEffortLevels: ["low"],
      },
      {
        provider: "anthropic",
        model: "claude-sonnet-4-5",
        displayName: "anthropic/claude-sonnet-4-5",
        supportsReasoning: true,
        reasoningEffortLevels: ["low", "high"],
      },
    ],
  }));
  fake.on("evener/launch/resolve", () => ({
    effective: { model: "anthropic/claude-sonnet-4-5" },
    layers: {},
    provenance: {},
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await waitFor(() => expect(modelValue().textContent).toContain("anthropic/claude-sonnet-4-5"));
  await user.selectOptions(effortSelect(), "high");
  await user.click(screen.getByText("Advanced"));
  await user.click(await screen.findByRole("switch", { name: "openai" }));
  await user.click(screen.getByRole("switch", { name: "anthropic" }));
  await waitFor(() => expect(modelValue().textContent).toContain("openai/gpt-5"));
  await waitFor(() => expect(effortSelect().value).toBe(""));
  expect(completionDraft("/tmp/project").fields.getState().model).toBe("");
  expect(completionDraft("/tmp/project").fields.getState().reasoningEffort).toBe("high");

  await user.click(screen.getByRole("switch", { name: "anthropic" }));
  await waitFor(() => expect(modelValue().textContent).toContain("anthropic/claude-sonnet-4-5"));
  expect(effortSelect().value).toBe("high");

  await user.click(screen.getByRole("switch", { name: "anthropic" }));
  await waitFor(() => expect(modelValue().textContent).toContain("openai/gpt-5"));
  await waitForStartReady();
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({ model: "openai/gpt-5" });
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).not.toHaveProperty(
    "reasoningEffort",
    "high",
  );
  await waitFor(() => expect(modelValue().textContent).toContain("anthropic/claude-sonnet-4-5"));
  expect(effortSelect().value).toBe("high");
});

test.each(["advanced", "slash"] as const)(
  "an automatic fallback suppresses unsupported %s effort without changing the choice",
  async (source) => {
    const user = setupUser();
    const fake = availabilityClient();
    fake.on("model/list", () => ({
      data: [
        {
          provider: "openai",
          model: "gpt-5",
          instanceDisabled: true,
          supportsReasoning: true,
          reasoningEffortLevels: ["low"],
        },
        {
          provider: "anthropic",
          model: "claude-sonnet-4-5",
          supportsReasoning: true,
          reasoningEffortLevels: ["low", "high"],
        },
      ],
    }));
    fake.on("evener/launch/resolve", () => ({
      effective: { model: "anthropic/claude-sonnet-4-5", reasoningEffort: "high" },
      layers: {},
      provenance: {},
    }));
    renderSpawn(fake);
    await settled();
    await setWorkingDir(user, "/tmp/project");
    await waitFor(() => expect(modelValue().textContent).toContain("anthropic/claude-sonnet-4-5"));
    if (source === "advanced") {
      act(() => completionDraft("/tmp/project").fields.setState({ advancedOverrides: { reasoningEffort: "high" } }));
    } else {
      await fillPrompt(user, "/reasoning-effort high");
    }
    await user.click(screen.getByText("Advanced"));
    await user.click(await screen.findByRole("switch", { name: "openai" }));
    await user.click(screen.getByRole("switch", { name: "anthropic" }));
    await waitFor(() => expect(modelValue().textContent).toContain("openai/gpt-5"));
    expect(screen.getByTestId("spawn-effort-value").textContent).not.toContain("high");
    await waitForStartReady();
    await user.click(screen.getByTestId("spawn-submit"));
    await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
    const params = fake.calls.find((call) => call.method === "thread/start")?.params;
    expect(params).toMatchObject({ model: "openai/gpt-5" });
    expect(params).not.toHaveProperty("reasoningEffort", "high");
    expect(params).not.toHaveProperty("launchOverrides.reasoningEffort", "high");
    if (source === "advanced") {
      expect(completionDraft("/tmp/project").fields.getState().advancedOverrides.reasoningEffort).toBe("high");
    }
  },
);

test("a draft-enabled inherited fast-cheap model is explicit for that launch", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("evener/launch/resolve", () => ({
    effective: { model: "anthropic/claude-sonnet-4-5", fastCheapModel: "openai/gpt-5" },
    layers: {},
    provenance: {},
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await user.click(screen.getByText("Advanced"));
  await user.click(await screen.findByRole("switch", { name: "openai" }));
  await act(() => vi.advanceTimersByTimeAsync(300));
  await settled();
  await waitForStartReady();
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    launchOverrides: { fastCheapModel: "openai/gpt-5" },
  });
});

test("an inherited model's per-model credential override survives instance credential status", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("evener/instance/list", () => ({
    instances: [
      { ...hubInstance("openai"), disabled: false, credentialRequired: true, activeSource: "none" },
      { ...hubInstance("anthropic"), disabled: false },
    ],
    availableProviders: [],
  }));
  fake.on("evener/launch/resolve", () => ({
    effective: { model: "anthropic/claude-sonnet-4-5", fastCheapModel: "openai/gpt-5" },
    layers: {},
    provenance: {},
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await act(() => vi.advanceTimersByTimeAsync(300));
  await settled();
  await waitForStartReady();
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).not.toHaveProperty(
    "launchOverrides.fastCheapModel",
    "anthropic/claude-sonnet-4-5",
  );
});

test("a draft-excluded inherited fast-cheap model falls back to the primary", async () => {
  const user = setupUser();
  const fake = availabilityClient();
  fake.on("evener/launch/resolve", () => ({
    effective: { model: "anthropic/claude-sonnet-4-5", fastCheapModel: "openai/gpt-5" },
    layers: {},
    provenance: {},
  }));
  renderSpawn(fake);
  await settled();
  await setWorkingDir(user, "/tmp/project");
  await waitFor(() => expect(modelValue().textContent).toContain("anthropic/claude-sonnet-4-5"));
  await user.click(screen.getByTestId("spawn-submit"));
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/start")).toHaveLength(1));
  expect(fake.calls.find((call) => call.method === "thread/start")?.params).toMatchObject({
    launchOverrides: { fastCheapModel: "anthropic/claude-sonnet-4-5" },
  });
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

type CreateFlowResolution = { model: string; fastCheapModel?: string; modelFallbacks?: string[] };

function createFlowClient(resolveAfterCreate: CreateFlowResolution) {
  let created = false;
  return readyClient((client) => {
    client.on("evener/instance/list", () => ({
      instances: [
        { ...hubInstance("openai"), disabled: false },
        { ...hubInstance("anthropic"), disabled: false },
      ] satisfies InstanceEntry[],
      availableProviders: [],
    }));
    client.on("model/list", () => ({
      data: [
        { provider: "openai", model: "gpt-5", displayName: "openai/gpt-5" },
        { provider: "anthropic", model: "claude-sonnet-4-5", displayName: "anthropic/claude-sonnet-4-5" },
      ],
    }));
    client.on("evener/path/validate", (params) =>
      created
        ? { path: params.path, valid: true }
        : { path: params.path, valid: false, error: "stat: no such file or directory" },
    );
    client.on("evener/dirs/create", (params) => {
      created = true;
      return { path: params.path, created: true };
    });
    client.on("evener/launch/resolve", () => {
      if (!created) throw new Error("directory does not exist");
      return { effective: resolveAfterCreate, layers: {}, provenance: {} };
    });
  });
}

test("Create & start recomputes resolution and applies the draft exclusion before thread/start", async () => {
  const user = setupUser();
  const fake = createFlowClient({
    model: "openai/gpt-5",
    fastCheapModel: "openai/gpt-5-mini",
    modelFallbacks: ["openai/gpt-5", "anthropic/claude-sonnet-4-5"],
  });
  window.history.pushState({}, "", "/new?dir=/tmp/new-availability");
  renderSpawn(fake);
  await settled();

  await user.click(screen.getByText("Advanced"));
  const openai = await screen.findByRole("switch", { name: "openai" });
  expect(openai.getAttribute("aria-checked")).toBe("true");
  await user.click(openai);
  expect(openai.getAttribute("aria-checked")).toBe("false");
  await act(() => vi.advanceTimersByTimeAsync(300));
  await settled();

  await waitForStartReady();
  await user.click(screen.getByTestId("spawn-submit"));
  fireEvent.click(await screen.findByRole("button", { name: "Create & start" }));
  await waitFor(() => expect(window.location.pathname).toBe("/s/local%3Aabc123"));

  const createIndex = fake.calls.findIndex((call) => call.method === "evener/dirs/create");
  expect(createIndex).toBeGreaterThanOrEqual(0);
  const resolveIndex = fake.calls.findIndex(
    (call, index) => index > createIndex && call.method === "evener/launch/resolve",
  );
  expect(resolveIndex).toBeGreaterThan(createIndex);
  const startIndex = fake.calls.findIndex((call) => call.method === "thread/start");
  expect(startIndex).toBeGreaterThan(resolveIndex);
  expect(fake.calls[startIndex]?.params).toMatchObject({
    cwd: "/tmp/new-availability",
    model: "anthropic/claude-sonnet-4-5",
    launchOverrides: {
      fastCheapModel: "anthropic/claude-sonnet-4-5",
      modelFallbacks: ["anthropic/claude-sonnet-4-5"],
    },
  });
});

test("Create & start still blocks thread/start when every provider is excluded", async () => {
  const user = setupUser();
  const fake = createFlowClient({ model: "openai/gpt-5" });
  window.history.pushState({}, "", "/new?dir=/tmp/new-all-excluded");
  renderSpawn(fake);
  await settled();

  await user.click(screen.getByText("Advanced"));
  for (const name of ["openai", "anthropic"]) {
    const toggle = await screen.findByRole("switch", { name });
    await user.click(toggle);
    expect(toggle.getAttribute("aria-checked")).toBe("false");
  }
  await act(() => vi.advanceTimersByTimeAsync(300));
  await settled();

  await waitForStartReady();
  await user.click(screen.getByTestId("spawn-submit"));
  fireEvent.click(await screen.findByRole("button", { name: "Create & start" }));
  await waitFor(() => expect(completionDraft("/tmp/new-all-excluded").fields.getState().busy).toBe(false));
  expect(screen.queryByRole("dialog")).toBeNull();

  const createIndex = fake.calls.findIndex((call) => call.method === "evener/dirs/create");
  expect(createIndex).toBeGreaterThanOrEqual(0);
  expect(fake.calls.some((call, index) => index > createIndex && call.method === "evener/launch/resolve")).toBe(true);
  expect(fake.calls.filter((call) => call.method === "thread/start")).toEqual([]);
});
