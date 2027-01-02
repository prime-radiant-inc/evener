import type { InstanceEntry, InstanceListResponse, ProviderDescriptor } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, fireEvent, screen, waitFor } from "@testing-library/react";
import { expect, test, vi } from "vitest";
import { connectionStore } from "../../../../stores/connection";
import { credentialsStore } from "../../../../stores/credentials";
import { enterText } from "../../../../textEntryTestUtils";
import {
  alertReason,
  apiKeySetCalls,
  authTestCalls,
  azureTeamRow,
  catalogue,
  choose,
  createCalls,
  deferred,
  editCalls,
  endpointConflictError,
  enterName,
  fingerprintList,
  movedList,
  openHostAccess,
  provider,
  reasonShown,
  registerProviderConnectionHooks,
  requiredSetup,
  saved,
  savedList,
  scriptAuthTestSuccess,
  scriptCreate,
  scriptEdit,
  scriptListing,
  scriptSave,
  setup,
  startRecoveredCreate,
  startUnconfirmedSettingsSave,
  supersededCreateFixtures,
  type TestUser,
  unconfirmedCreate,
  unconfirmedEdit,
  unconfirmedEndpointCreate,
} from "./providerConnectionTestUtils";

registerProviderConnectionHooks();

test("a created connection's own provider drives the card rather than the chosen catalogue entry", async () => {
  const { user, client, connected } = setup();
  await choose(user, "Azure");
  await enterName(user, "openai-team");
  await enterText(user, screen.getByLabelText("Endpoint URL"), "https://team.openai.example/v1");
  const row = {
    ...requiredSetup("openai"),
    name: "openai-team",
    implicit: false,
    baseUrl: "https://team.openai.example/v1",
  };
  scriptCreate(client, { instances: [row], availableProviders: structuredClone(catalogue) });
  scriptAuthTestSuccess(client);
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("openai-team"));
  expect(authTestCalls(client)[0]?.params).toMatchObject({ provider: "openai-team" });
});

test("a discarded create listing retains the created name and reloads instead of creating again", async () => {
  const { user, client } = setup();
  await choose(user, "Azure");
  const pending = deferred<InstanceListResponse>();
  client.on("evener/instance/create", () => pending.promise);
  await enterName(user, "retained-name");
  await enterText(user, screen.getByLabelText("Endpoint URL"), "https://team.example/v1");
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  const row = {
    ...requiredSetup("anthropic"),
    name: "retained-name",
    providerId: "azure",
    implicit: false,
    baseUrl: "",
  };
  const listing: InstanceListResponse = { instances: [row], availableProviders: structuredClone(catalogue) };
  await act(async () => {
    await credentialsStore.getState().fetch();
    scriptListing(client, listing);
    pending.resolve(structuredClone(listing));
    await pending.promise;
  });
  expect(await screen.findByRole("button", { name: "Reload" })).toBeTruthy();
  expect(screen.getByRole("dialog", { name: "retained-name" })).toBeTruthy();
  scriptListing(client, {
    instances: [{ ...row, baseUrl: "https://team.example/v1" }],
    availableProviders: structuredClone(catalogue),
  });
  await user.click(screen.getByRole("button", { name: "Reload" }));
  expect(await screen.findByRole("button", { name: "Add key" })).toBeTruthy();
  expect(createCalls(client)).toHaveLength(1);
});

test("a hidden setup row is configurable instead of read-only", async () => {
  const hidden = provider("azure", "Azure", ["apiKey"], { hidden: true, baseUrl: "" });
  const { user, client } = setup({ instances: [], availableProviders: [hidden] });
  await choose(user, "Azure");

  expect(screen.getByRole("dialog", { name: "New connection" })).toBeTruthy();
  expect(document.querySelector('[data-state="writes-refused"]')).toBeNull();
  const endpoint = screen.getByLabelText("Endpoint URL");
  expect(screen.getByLabelText("API key")).toHaveProperty("disabled", true);
  await enterText(user, endpoint, "https://team.azure.example/v1");
  expect(screen.getByLabelText("API key")).toHaveProperty("disabled", false);

  const created: InstanceEntry = {
    ...hidden.setup!,
    base: "azure",
    auth: "api-key",
    implicit: false,
    hidden: false,
    baseUrl: "https://team.azure.example/v1",
    endpointFingerprint: "fp-azure",
  };
  scriptCreate(client, { instances: [created], availableProviders: [hidden] });
  scriptAuthTestSuccess(client);

  await user.click(screen.getByRole("button", { name: "Save and test" }));

  await waitFor(() => expect(createCalls(client)).toHaveLength(1));
  expect(createCalls(client)[0]!.params).toMatchObject({
    name: "azure",
    base: "azure",
    baseUrl: "https://team.azure.example/v1",
  });
});

test("a listed hidden instance is edited instead of created again", async () => {
  const hidden = savedList("anthropic", {
    hidden: true,
    baseUrl: "",
    endpointFingerprint: undefined,
  }).instances[0]!;
  const { user, client } = setup({ instances: [hidden], availableProviders: catalogue });
  await choose(user);
  expect(screen.queryByRole("dialog", { name: "New connection" })).toBeNull();

  await user.click(screen.getByRole("button", { name: "Edit" }));
  await enterText(user, screen.getByLabelText("Endpoint URL"), "https://restored.example/v1");

  const restored: InstanceEntry = {
    ...hidden,
    hidden: false,
    baseUrl: "https://restored.example/v1",
    endpointFingerprint: "fp-restored",
  };
  const listing: InstanceListResponse = { instances: [restored], availableProviders: structuredClone(catalogue) };
  client.on("evener/instance/edit", () => {
    scriptListing(client, listing);
    return structuredClone(listing);
  });

  await user.click(screen.getByRole("button", { name: "Save endpoint" }));

  await waitFor(() => expect(editCalls(client)).toHaveLength(1));
  expect(createCalls(client)).toHaveLength(0);
  expect(await screen.findByText("https://restored.example/v1")).toBeTruthy();
});

test("a host that refuses provider settings shows them read-only", async () => {
  const setupRow = provider("anthropic", "Anthropic", ["apiKey"]);
  const { user, client } = setup({ instances: [], availableProviders: [setupRow], writesRefused: true });
  await choose(user);

  expect(document.querySelector('[data-state="writes-refused"]')).not.toBeNull();
  expect(screen.getByLabelText("API key")).toBeTruthy();
  expect(screen.getByRole("button", { name: "Edit" })).toHaveProperty("disabled", true);
  expect(screen.getByRole("button", { name: "Save and test" })).toHaveProperty("disabled", false);
  expect(authTestCalls(client)).toHaveLength(0);
});

test("read-only provider settings do not disable an existing credential store write", async () => {
  const { user, client, connected } = setup({ instances: [], availableProviders: catalogue, writesRefused: true });
  scriptSave(client);
  await choose(user);
  await user.type(screen.getByLabelText("API key"), "draft");
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic"));
});

test.each([{ kind: "endpoint" }, { kind: "configuration" }] as const)(
  "a discovery-only row saves its $kind by authoring the instance",
  async ({ kind }) => {
    const setupRow = provider("anthropic", "Anthropic", ["apiKey"]);
    const { user, client } = setup({ instances: [], availableProviders: [setupRow] });
    await choose(user);
    let created: InstanceEntry;
    if (kind === "endpoint") {
      await user.click(screen.getByRole("button", { name: "Edit" }));
      const field = screen.getByLabelText("Endpoint URL");
      await user.clear(field);
      await enterText(user, field, "https://proxy.example/v1");
      created = {
        ...setupRow.setup!,
        name: "anthropic",
        implicit: false,
        baseUrl: "https://proxy.example/v1",
        endpointFingerprint: "fp-proxy",
      };
    } else {
      await user.click(screen.getByText("All connection settings"));
      await enterText(user, screen.getByLabelText("API key env"), "TEAM_KEY");
      created = { ...setupRow.setup!, name: "anthropic", implicit: false, apiKeyEnv: "TEAM_KEY" };
    }
    scriptCreate(client, { instances: [created], availableProviders: [setupRow] });
    await user.click(screen.getByRole("button", { name: kind === "endpoint" ? "Save endpoint" : "Save settings" }));

    await waitFor(() => expect(createCalls(client)).toHaveLength(1));
    expect(createCalls(client)[0]!.params).toMatchObject(
      kind === "endpoint"
        ? { name: "anthropic", base: "anthropic", baseUrl: "https://proxy.example/v1" }
        : { name: "anthropic", base: "anthropic", apiKeyEnv: "TEAM_KEY" },
    );
    expect(editCalls(client)).toHaveLength(0);
    if (kind === "endpoint") expect(await screen.findByText("https://proxy.example/v1")).toBeTruthy();
  },
);

test("a Codex connection saves its model-list client version from advanced settings", async () => {
  const setupRow = provider("openai-codex", "OpenAI Codex", ["oauth"], { auth: "oauth-openai-codex" });
  const { user, client } = setup({ instances: [], availableProviders: [setupRow] });
  await choose(user, "OpenAI Codex");
  await user.click(screen.getByText("All connection settings"));
  await enterText(user, screen.getByLabelText("Codex client version"), "0.166.0");

  const created: InstanceEntry = {
    ...setupRow.setup!,
    implicit: false,
    codexClientVersion: "0.166.0",
  };
  scriptCreate(client, { instances: [created], availableProviders: [setupRow] });
  await user.click(screen.getByRole("button", { name: "Save settings" }));

  await waitFor(() => expect(createCalls(client)).toHaveLength(1));
  expect(createCalls(client)[0]!.params).toMatchObject({
    name: "openai-codex",
    base: "openai-codex",
    codexClientVersion: "0.166.0",
  });
  expect(editCalls(client)).toHaveLength(0);
});

test("a confirming listing with another Codex client version is not accepted as the save", async () => {
  const list = savedList("openai-codex", {
    auth: "oauth-openai-codex",
    codexClientVersion: "0.888.0",
  });
  const { user, client } = setup(list);
  await choose(user, "OpenAI Codex");
  await user.click(screen.getByText("All connection settings"));
  await enterText(user, screen.getByLabelText("Codex client version"), "0.166.0");

  const savedRow: InstanceEntry = { ...list.instances[0]!, codexClientVersion: "0.166.0" };
  scriptEdit(client, { instances: [savedRow], availableProviders: list.availableProviders });
  scriptListing(client, {
    instances: [{ ...list.instances[0]!, codexClientVersion: "0.999.0" }],
    availableProviders: list.availableProviders,
  });
  await user.click(screen.getByRole("button", { name: "Save settings" }));

  await waitFor(() => expect(reasonShown("endpoint-changed")).toBe(true));
});

test("an unconfirmed create offers only Reload connection, never a second create", async () => {
  const { user, client } = setup();
  const { listing } = await unconfirmedEndpointCreate(client, "https://proxy.example/v1");
  expect(screen.getByLabelText("Endpoint URL")).toHaveProperty("value", "https://proxy.example/v1");
  expect(screen.getByRole("button", { name: "Reload connection" })).toBeTruthy();
  expect(createCalls(client)).toHaveLength(1);
  expect(screen.queryByRole("button", { name: "Save endpoint" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Save and test" })).toBeNull();

  await user.type(screen.getByLabelText("Endpoint URL"), "{Enter}");
  expect(createCalls(client)).toHaveLength(1);

  scriptListing(client, listing);
  await user.click(screen.getByRole("button", { name: "Reload connection" }));

  await waitFor(() => expect(screen.queryByLabelText("Endpoint URL")).toBeNull());
  expect(await screen.findByText("https://proxy.example/v1")).toBeTruthy();
  expect(createCalls(client)).toHaveLength(1);
  expect(editCalls(client)).toHaveLength(0);
});

test("an unconfirmed settings write cannot issue a second edit before a read lands", async () => {
  const { user, client, authoredListing } = await startUnconfirmedSettingsSave();

  expect(screen.getByRole("button", { name: "Save settings" })).toHaveProperty("disabled", true);
  await user.type(screen.getByLabelText("API key env"), "{Enter}");
  expect(editCalls(client)).toHaveLength(1);

  scriptListing(client, authoredListing);
  await user.click(screen.getByRole("button", { name: "Reload connection" }));
  await waitFor(() => expect(screen.queryByLabelText("API key env")).toBeNull());
  expect(editCalls(client)).toHaveLength(1);
});

test("a changed settings field is saved after the reload confirms the row", async () => {
  const { user, client, authored, authoredListing } = await startUnconfirmedSettingsSave();

  const field = screen.getByLabelText("API key env");
  await user.clear(field);
  await enterText(user, field, "OTHER_KEY");
  scriptListing(client, authoredListing);
  await user.click(screen.getByRole("button", { name: "Reload connection" }));
  await waitFor(() => expect(screen.getByRole("button", { name: "Save settings" })).toHaveProperty("disabled", false));

  const second: InstanceEntry = { ...authored, apiKeyEnv: "OTHER_KEY" };
  const secondListing: InstanceListResponse = { instances: [second], availableProviders: structuredClone(catalogue) };
  scriptListing(client, secondListing);
  scriptEdit(client, secondListing);
  await user.click(screen.getByRole("button", { name: "Save settings" }));

  await waitFor(() => expect(editCalls(client)).toHaveLength(2));
  expect(editCalls(client)[1]!.params).toMatchObject({
    name: "anthropic",
    apiKeyEnv: "OTHER_KEY",
    expectedEndpointFingerprint: "fp-anthropic",
  });
});

test("a reload settles an unconfirmed create whose listing already landed", async () => {
  const { user, client } = setup();
  const { listing } = await unconfirmedEndpointCreate(client, "https://proxy.example/v1");

  scriptListing(client, listing);
  await act(async () => {
    await credentialsStore.getState().fetch();
  });
  expect(screen.getByRole("button", { name: "Reload connection" })).toBeTruthy();

  await user.click(screen.getByRole("button", { name: "Reload connection" }));
  await waitFor(() => expect(screen.queryByLabelText("Endpoint URL")).toBeNull());
  expect(createCalls(client)).toHaveLength(1);
  expect(editCalls(client)).toHaveLength(0);
});

test("a reload reviews a moved destination, then the changed settings save against the row", async () => {
  const setupRow = provider("anthropic", "Anthropic", ["apiKey"]);
  const { user, client } = setup({ instances: [], availableProviders: [setupRow] });
  await choose(user);
  await user.click(screen.getByText("All connection settings"));
  await enterText(user, screen.getByLabelText("API key env"), "TEAM_KEY");

  const created: InstanceEntry = {
    ...setupRow.setup!,
    name: "anthropic",
    implicit: false,
    endpointFingerprint: "fp-settings",
    apiKeyEnv: "TEAM_KEY",
  };
  const listing: InstanceListResponse = { instances: [created], availableProviders: [setupRow] };
  await unconfirmedCreate(
    client,
    async () => {
      await user.click(screen.getByRole("button", { name: "Save settings" }));
    },
    listing,
  );

  await user.clear(screen.getByLabelText("API key env"));
  scriptListing(client, listing);
  await user.click(screen.getByRole("button", { name: "Reload connection" }));
  await waitFor(() => expect(reasonShown("endpoint-changed")).toBe(true));
  await waitFor(() => expect(screen.queryByLabelText("API key env")).toBeNull());

  await user.click(screen.getByText("All connection settings"));
  await user.clear(screen.getByLabelText("API key env"));
  const cleared: InstanceEntry = { ...created, apiKeyEnv: undefined };
  const clearedListing: InstanceListResponse = { instances: [cleared], availableProviders: [setupRow] };
  scriptListing(client, clearedListing);
  scriptEdit(client, clearedListing);
  await user.click(screen.getByRole("button", { name: "Save settings" }));

  await waitFor(() => expect(editCalls(client)).toHaveLength(1));
  const params = editCalls(client)[0]!.params as Record<string, unknown>;
  expect(params).toMatchObject({ name: "anthropic", clearApiKeyEnv: true });
  expect(params.apiKeyEnv).toBeUndefined();
  expect(editCalls(client)[0]!.params).toMatchObject({ expectedEndpointFingerprint: "fp-settings" });
  expect(createCalls(client)).toHaveLength(1);
});

test("a reload reviews the moved endpoint, then the seed edits the confirmed row", async () => {
  const { user, client } = setup();
  const { listing } = await unconfirmedEndpointCreate(client, "https://proxy.example/v1");

  const field = screen.getByLabelText("Endpoint URL");
  await user.clear(field);
  await enterText(user, field, "https://anthropic.example/v1");
  scriptListing(client, listing);
  await user.click(screen.getByRole("button", { name: "Reload connection" }));
  await waitFor(() => expect(reasonShown("endpoint-changed")).toBe(true));
  await waitFor(() => expect(screen.queryByLabelText("Endpoint URL")).toBeNull());

  await user.click(screen.getByRole("button", { name: "Edit" }));
  const reopened = screen.getByLabelText("Endpoint URL");
  await user.clear(reopened);
  await enterText(user, reopened, "https://anthropic.example/v1");
  const seed: InstanceEntry = {
    ...listing.instances[0]!,
    baseUrl: "https://anthropic.example/v1",
    endpointFingerprint: "fp-anthropic",
  };
  const seedListing: InstanceListResponse = { instances: [seed], availableProviders: structuredClone(catalogue) };
  client.on("evener/instance/edit", () => {
    scriptListing(client, seedListing);
    return structuredClone(seedListing);
  });
  await user.click(screen.getByRole("button", { name: "Save endpoint" }));

  await waitFor(() => expect(editCalls(client)).toHaveLength(1));
  expect(editCalls(client)[0]!.params).toMatchObject({
    name: "anthropic",
    baseUrl: "https://anthropic.example/v1",
    expectedEndpointFingerprint: "fp-proxy",
  });
  expect(createCalls(client)).toHaveLength(1);
});

test("a sanitized endpoint draft settles on the confirmed display after a lost write", async () => {
  const { user, client } = setup();
  const { listing } = await unconfirmedEndpointCreate(
    client,
    "https://host.example/v1?tenant=a",
    "https://host.example/v1",
    "fp-query",
  );

  const field = screen.getByLabelText("Endpoint URL");
  await user.clear(field);
  await enterText(user, field, "https://host.example/v1");
  scriptListing(client, listing);

  await user.click(screen.getByRole("button", { name: "Reload connection" }));
  await waitFor(() => expect(screen.queryByLabelText("Endpoint URL")).toBeNull());
  expect(createCalls(client)).toHaveLength(1);
  expect(editCalls(client)).toHaveLength(0);
});

test("a failed follow-up after a reload keeps the confirmed claim", async () => {
  const { client } = setup();
  const { listing } = await unconfirmedEndpointCreate(client, "https://proxy.example/v1");

  const field = screen.getByLabelText("Endpoint URL");
  await act(async () => fireEvent.change(field, { target: { value: "https://second.example/v1" } }));
  scriptListing(client, listing);
  await act(async () => fireEvent.click(screen.getByRole("button", { name: "Reload connection" })));
  await waitFor(() => expect(reasonShown("endpoint-changed")).toBe(true));
  await waitFor(() => expect(screen.queryByLabelText("Endpoint URL")).toBeNull());

  await act(async () => fireEvent.click(screen.getByRole("button", { name: "Edit" })));
  const reopened = screen.getByLabelText("Endpoint URL");
  await act(async () => fireEvent.change(reopened, { target: { value: "https://second.example/v1" } }));
  const refusedEditArrived = deferred<void>();
  client.on("evener/instance/edit", () => {
    refusedEditArrived.resolve();
    throw new Error("write refused");
  });
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: "Save endpoint" }));
    await refusedEditArrived.promise;
  });
  expect(editCalls(client)).toHaveLength(1);
  expect(await alertReason()).toBe("save-failed");

  const second: InstanceEntry = {
    ...listing.instances[0]!,
    baseUrl: "https://second.example/v1",
    endpointFingerprint: "fp-second",
  };
  const secondListing: InstanceListResponse = { instances: [second], availableProviders: structuredClone(catalogue) };
  scriptListing(client, secondListing);
  const secondEditArrived = deferred<void>();
  client.on("evener/instance/edit", () => {
    secondEditArrived.resolve();
    return structuredClone(secondListing);
  });
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: "Save endpoint" }));
    await secondEditArrived.promise;
  });
  expect(editCalls(client)).toHaveLength(2);
  expect(editCalls(client)[1]!.params).toMatchObject({
    name: "anthropic",
    baseUrl: "https://second.example/v1",
    expectedEndpointFingerprint: "fp-proxy",
  });
  expect(createCalls(client)).toHaveLength(1);
});

test("a settings reload re-anchors the clear on the confirmed row", async () => {
  const { user, client, authored, authoredListing } = await startUnconfirmedSettingsSave();

  await user.clear(screen.getByLabelText("API key env"));
  scriptListing(client, authoredListing);
  await user.click(screen.getByRole("button", { name: "Reload connection" }));
  await waitFor(() => expect(screen.getByRole("button", { name: "Save settings" })).toHaveProperty("disabled", false));

  const cleared: InstanceEntry = { ...authored, apiKeyEnv: undefined };
  const clearedListing: InstanceListResponse = { instances: [cleared], availableProviders: structuredClone(catalogue) };
  scriptListing(client, clearedListing);
  const clearEditArrived = deferred<void>();
  client.on("evener/instance/edit", () => {
    clearEditArrived.resolve();
    return structuredClone(clearedListing);
  });
  await user.click(screen.getByRole("button", { name: "Save settings" }));

  await clearEditArrived.promise;
  expect(editCalls(client)).toHaveLength(2);
  const params = editCalls(client)[1]!.params as Record<string, unknown>;
  expect(params).toMatchObject({ name: "anthropic", clearApiKeyEnv: true });
  expect(params.expectedEndpointFingerprint).toBe("fp-anthropic");
});

test("a query-only endpoint change is reviewed even when the settings draft matches", async () => {
  const { user, client, authored } = await startUnconfirmedSettingsSave();

  const moved: InstanceEntry = { ...authored, endpointFingerprint: "fp-hidden" };
  scriptListing(client, { instances: [moved], availableProviders: structuredClone(catalogue) });
  await user.click(screen.getByRole("button", { name: "Reload connection" }));

  await waitFor(() => expect(reasonShown("endpoint-changed")).toBe(true));
  expect(screen.queryByLabelText("API key env")).toBeNull();
});

test("a variable changed while confirmation is owed keeps its draft", async () => {
  const list = savedList("google-vertex", { vars: { project: "project-a" } });
  const savedRow: InstanceEntry = list.instances[0]!;
  const { user, client } = setup(list);
  await choose(user, "Google Vertex");
  await user.click(screen.getByText("All connection settings"));
  await user.clear(screen.getByLabelText("project"));
  await enterText(user, screen.getByLabelText("project"), "project-b");
  const authored: InstanceEntry = { ...savedRow, vars: { project: "project-b" } };
  const authoredListing: InstanceListResponse = { instances: [authored], availableProviders: list.availableProviders };
  await unconfirmedEdit(
    client,
    async () => {
      await user.click(screen.getByRole("button", { name: "Save settings" }));
    },
    authoredListing,
  );

  const field = screen.getByLabelText("project");
  await user.clear(field);
  await enterText(user, field, "project-c");
  scriptListing(client, authoredListing);
  await user.click(screen.getByRole("button", { name: "Reload connection" }));

  await waitFor(() => expect(screen.getByLabelText("project")).toHaveProperty("value", "project-c"));
});

test("a concurrent variable update is not overwritten by another settings save", async () => {
  const list = savedList("google-vertex", { vars: { project: "project-a" } });
  const savedRow: InstanceEntry = list.instances[0]!;
  const { user, client } = setup(list);
  await choose(user, "Google Vertex");
  await user.click(screen.getByText("All connection settings"));
  const external: InstanceEntry = { ...savedRow, vars: { project: "project-external" } };
  scriptListing(client, { instances: [external], availableProviders: list.availableProviders });
  await act(async () => {
    await credentialsStore.getState().fetch();
  });
  await enterText(user, screen.getByLabelText("API key env"), "TEAM_KEY");

  const edited: InstanceEntry = { ...external, apiKeyEnv: "TEAM_KEY" };
  const editedListing: InstanceListResponse = { instances: [edited], availableProviders: list.availableProviders };
  scriptListing(client, editedListing);
  scriptEdit(client, editedListing);
  await user.click(screen.getByRole("button", { name: "Save settings" }));

  await waitFor(() => expect(editCalls(client)).toHaveLength(1));
  const params = editCalls(client)[0]!.params as Record<string, unknown>;
  expect(params.apiKeyEnv).toBe("TEAM_KEY");
  expect(params.vars).toBeUndefined();
});

test("a whitespace-only API key env clears the override", async () => {
  const list = savedList("anthropic", { apiKeyEnv: "TEAM_KEY" });
  const { user, client } = setup(list);
  await choose(user);
  await user.click(screen.getByText("All connection settings"));
  const field = screen.getByLabelText("API key env");
  await user.clear(field);
  await user.type(field, "   ");

  const cleared: InstanceEntry = { ...list.instances[0]!, apiKeyEnv: undefined };
  const clearedListing: InstanceListResponse = { instances: [cleared], availableProviders: list.availableProviders };
  scriptListing(client, clearedListing);
  scriptEdit(client, clearedListing);
  await user.click(screen.getByRole("button", { name: "Save settings" }));

  await waitFor(() => expect(editCalls(client)).toHaveLength(1));
  const params = editCalls(client)[0]!.params as Record<string, unknown>;
  expect(params).toMatchObject({ name: "anthropic", clearApiKeyEnv: true });
  expect(params.apiKeyEnv).toBeUndefined();
});

test("switching to existing host access does not send the new key or claim authentication is disabled", async () => {
  const { user, client, connected } = setup(
    savedList("anthropic", { activeSource: "env:ANTHROPIC_API_KEY", hasStoredFile: false }),
  );
  await choose(user);
  await enterText(user, screen.getByLabelText("API key"), "unused-draft");
  await openHostAccess(user);
  scriptAuthTestSuccess(client);
  await user.click(screen.getByRole("button", { name: "Test connection" }));
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic"));
  expect(client.calls.some((c) => c.method === "evener/auth/apiKey/set" || c.method === "evener/auth/logout")).toBe(
    false,
  );
});

test("a new connection card does not inherit the previous card's host-access choice", async () => {
  const { user, client, connected } = setup(savedList("anthropic"));
  await choose(user);
  await user.click(screen.getByRole("button", { name: "Replace" }));
  await openHostAccess(user);
  await user.click(screen.getByRole("button", { name: "Change provider" }));
  await choose(user, "Azure");
  await enterName(user, "openai-team");
  await enterText(user, screen.getByLabelText("Endpoint URL"), "https://team.openai.example/v1");
  const row = {
    ...requiredSetup("openai"),
    name: "openai-team",
    implicit: false,
    baseUrl: "https://team.openai.example/v1",
  };
  scriptCreate(client, { instances: [row], availableProviders: structuredClone(catalogue) });
  scriptAuthTestSuccess(client);
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("openai-team"));
  expect(apiKeySetCalls(client)).toHaveLength(0);
});

test("A discarded cross-provider create reloads without the old credential draft", async () => {
  const { user, client } = setup();
  await choose(user, "Anthropic");
  await enterText(user, screen.getByLabelText("API key"), "anthropic-private-draft");
  await user.click(screen.getByRole("button", { name: "Change provider" }));
  await choose(user, "Azure");
  expect(screen.getByLabelText("API key")).toHaveProperty("value", "");
  await enterName(user, "openai-team");
  await enterText(user, screen.getByLabelText("Endpoint URL"), "https://team.openai.example/v1");
  const pending = deferred<InstanceListResponse>();
  const row = { ...requiredSetup("openai"), name: "openai-team", implicit: false, baseUrl: "" };
  const listing: InstanceListResponse = { instances: [row], availableProviders: structuredClone(catalogue) };
  client.on("evener/instance/create", () => pending.promise);
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  await act(async () => {
    await credentialsStore.getState().fetch();
    scriptListing(client, listing);
    pending.resolve(structuredClone(listing));
    await pending.promise;
  });
  expect(await screen.findByRole("button", { name: "Reload" })).toBeTruthy();
  scriptListing(client, {
    instances: [{ ...row, baseUrl: "https://team.openai.example/v1" }],
    availableProviders: structuredClone(catalogue),
  });
  await user.click(screen.getByRole("button", { name: "Reload" }));
  expect(await screen.findByRole("dialog", { name: "openai-team" })).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Add key" }));
  expect(screen.getByLabelText("API key")).toHaveProperty("value", "");
  expect(apiKeySetCalls(client)).toHaveLength(0);
});

test("a superseded reload read does not baseline a same-named row the store still holds", async () => {
  const { user, client } = setup();
  await choose(user, "Azure");
  const pending = deferred<InstanceListResponse>();
  client.on("evener/instance/create", () => pending.promise);
  await enterName(user, "retained-name");
  await enterText(user, screen.getByLabelText("Endpoint URL"), "https://team.example/v1");
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  const notReadyRow: InstanceEntry = {
    ...requiredSetup("anthropic"),
    name: "retained-name",
    implicit: false,
    baseUrl: "",
  };
  const notReadyList: InstanceListResponse = {
    instances: [notReadyRow],
    availableProviders: structuredClone(catalogue),
  };
  vi.useFakeTimers();
  await act(async () => {
    await credentialsStore.getState().fetch();
    scriptListing(client, notReadyList);
    pending.resolve(structuredClone(notReadyList));
    await pending.promise;
    await vi.runOnlyPendingTimersAsync();
  });
  vi.useRealTimers();
  expect(await screen.findByRole("button", { name: "Reload" })).toBeTruthy();
  const staleRow: InstanceEntry = {
    ...requiredSetup("anthropic"),
    name: "retained-name",
    implicit: false,
    hidden: true,
    baseUrl: "",
  };
  scriptListing(client, {
    instances: [structuredClone(staleRow)],
    availableProviders: structuredClone(catalogue),
  });
  await act(async () => {
    await credentialsStore.getState().fetch();
  });

  const reloadRead = deferred<InstanceListResponse>();
  const retryRead = deferred<InstanceListResponse>();
  const retryIssued = deferred<void>();
  let reads = 0;
  client.on("evener/instance/list", () => {
    if (reads++ === 0) return reloadRead.promise;
    retryIssued.resolve();
    return retryRead.promise;
  });
  const reload = screen.getByRole("button", { name: "Reload" });
  expect(reload).toHaveProperty("disabled", false);
  await user.click(reload);
  expect(reads).toBe(1);
  client.on("evener/instance/setDefault", () => {
    throw new Error("write refused");
  });
  await act(async () => {
    await expect(credentialsStore.getState().setDefault("retained-name")).rejects.toThrow("write refused");
  });
  await act(async () => {
    reloadRead.resolve({ instances: [], availableProviders: structuredClone(catalogue) });
    await retryIssued.promise;
  });
  await act(async () => {
    await expect(credentialsStore.getState().setDefault("retained-name")).rejects.toThrow("write refused");
  });
  await act(async () => {
    retryRead.resolve({ instances: [], availableProviders: structuredClone(catalogue) });
    await retryRead.promise;
  });

  expect(await alertReason()).toBe("reload-failed");
  expect(screen.getByRole("button", { name: "Reload" })).toBeTruthy();
  expect(screen.queryByLabelText("API key")).toBeNull();
});

test.each([
  { label: "a same-fingerprint", rowFp: "fp-authored", writes: true },
  { label: "a different-fingerprint", rowFp: "fp-other", writes: false },
  { label: "a missing-fingerprint", rowFp: undefined, writes: false },
])(
  "A superseded create writes its draft only to the authored destination after $label reconciliation",
  async ({ rowFp, writes }) => {
    const { user, client } = setup({ instances: [], availableProviders: catalogue });
    await startRecoveredCreate(user);
    const pending = deferred<InstanceListResponse>();
    const { authored, reconciled } = supersededCreateFixtures(rowFp);
    client.on("evener/instance/create", () => pending.promise);
    client.on("evener/auth/apiKey/set", () => ({ ...saved, provider: "recovered-team" }));
    scriptAuthTestSuccess(client);
    await user.click(screen.getByRole("button", { name: "Save and test" }));
    await act(async () => {
      await credentialsStore.getState().fetch();
      scriptListing(client, reconciled);
      pending.resolve(structuredClone(authored));
      await pending.promise;
    });
    expect(await screen.findByRole("dialog", { name: "recovered-team" })).toBeTruthy();
    const sets = apiKeySetCalls(client);
    expect(sets).toHaveLength(writes ? 1 : 0);
    if (writes) {
      expect(sets[0]!.params).toMatchObject({
        provider: "recovered-team",
        value: "add-card-key",
        expectedEndpointFingerprint: "fp-authored",
      });
    }
    expect(authTestCalls(client)).toHaveLength(0);
    expect(
      client.calls.some(
        (call) =>
          call.method === "evener/auth/apiKey/set" &&
          (call.params as { value?: string } | undefined)?.value === "old-draft",
      ),
    ).toBe(false);
    expect(createCalls(client)).toHaveLength(1);
    if (!writes) {
      await user.click(screen.getByRole("button", { name: "Add key" }));
      expect(screen.getByLabelText("API key")).toHaveProperty("value", "add-card-key");
    }
  },
);

test("a retained unclaimed draft can be replaced and saved against the row on screen", async () => {
  const { user, client } = setup({ instances: [], availableProviders: catalogue });
  await startRecoveredCreate(user);

  const pending = deferred<InstanceListResponse>();
  const { authored, reconciled } = supersededCreateFixtures("fp-other");
  client.on("evener/instance/create", () => pending.promise);
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  await act(async () => {
    await credentialsStore.getState().fetch();
    scriptListing(client, reconciled);
    pending.resolve(structuredClone(authored));
    await pending.promise;
  });
  expect(await screen.findByRole("dialog", { name: "recovered-team" })).toBeTruthy();
  expect(apiKeySetCalls(client)).toHaveLength(0);

  await user.click(screen.getByRole("button", { name: "Add key" }));
  const field = screen.getByLabelText("API key");
  expect(field).toHaveProperty("value", "add-card-key");
  fireEvent.change(field, { target: { value: "retyped-key" } });
  scriptSave(client, reconciled);
  await user.click(screen.getByRole("button", { name: /^(Save and test|Test again|Test connection)$/ }));

  await waitFor(() => expect(apiKeySetCalls(client)).toHaveLength(1));
  expect(apiKeySetCalls(client)[0]?.params).toMatchObject({
    provider: "recovered-team",
    value: "retyped-key",
    expectedEndpointFingerprint: "fp-other",
  });
});

test.each([
  { label: "with distinct fingerprints", initialFp: "fp-original", createdFp: "fp-created", replaceFirst: false },
  { label: "with no fingerprints on either side", initialFp: undefined, createdFp: undefined, replaceFirst: true },
] as const)(
  "a previous credential draft is never written to a created connection $label",
  async ({ initialFp, createdFp, replaceFirst }) => {
    const initialList = initialFp
      ? fingerprintList(initialFp)
      : savedList("anthropic", { endpointFingerprint: undefined });
    const { user, client, connected } = setup(initialList);
    await choose(user, "Anthropic");
    if (replaceFirst) await user.click(screen.getByRole("button", { name: "Replace" }));
    await enterText(user, screen.getByLabelText("API key"), "old-endpoint-key");
    await user.click(screen.getByRole("button", { name: "Change provider" }));
    await choose(user, "Azure");
    expect(screen.getByLabelText("API key")).toHaveProperty("value", "");

    const created: InstanceEntry = {
      ...requiredSetup("anthropic"),
      name: "anthropic-team",
      baseUrl: "https://moved.example/v1",
      implicit: false,
      activeSource: replaceFirst ? "store" : "none",
      endpointFingerprint: createdFp,
    };
    scriptCreate(client, { instances: [created], availableProviders: structuredClone(catalogue) });
    if (createdFp) scriptAuthTestSuccess(client);

    await enterName(user, "anthropic-team");
    await enterText(user, screen.getByLabelText("Endpoint URL"), "https://moved.example/v1");
    await user.click(screen.getByRole("button", { name: "Save and test" }));

    if (createdFp) {
      await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic-team"));
      expect(createCalls(client)).toHaveLength(1);
    } else {
      expect(await screen.findByRole("dialog", { name: "anthropic-team" })).toBeTruthy();
    }
    expect(apiKeySetCalls(client)).toHaveLength(0);
  },
);

test("saving the endpoint row edits with the row's fingerprint and clears the test result", async () => {
  const { user, client } = setup(savedList());
  client.on("evener/auth/test", ({ provider: id }) => ({ provider: id, status: "unsupported", message: "" }));
  await choose(user);
  await user.click(screen.getByRole("button", { name: "Test again" }));
  expect(await screen.findByRole("button", { name: "Continue without verification" })).toBeTruthy();

  const edited = { ...savedList().instances[0]!, baseUrl: "https://moved.example/v1" };
  client.on("evener/instance/edit", () => {
    const listing: InstanceListResponse = { instances: [edited], availableProviders: structuredClone(catalogue) };
    scriptListing(client, listing);
    return structuredClone(listing);
  });
  await user.click(screen.getByRole("button", { name: "Edit" }));
  const field = screen.getByLabelText("Endpoint URL");
  await user.clear(field);
  await enterText(user, field, "https://moved.example/v1");
  await user.click(screen.getByRole("button", { name: "Save endpoint" }));

  await waitFor(() => expect(editCalls(client)).toHaveLength(1));
  expect(editCalls(client)[0]!.params).toEqual({
    name: "anthropic",
    baseUrl: "https://moved.example/v1",
    expectedEndpointFingerprint: "fp-anthropic",
    originClientId: "test-tab",
  });
  expect(screen.queryByRole("button", { name: "Continue without verification" })).toBeNull();
  expect(screen.getByText("https://moved.example/v1")).toBeTruthy();
});

test("saving an unchanged endpoint sends no edit", async () => {
  const { user, client } = setup(savedList());
  await choose(user);
  await user.click(screen.getByRole("button", { name: "Edit" }));
  expect(screen.getByLabelText("Endpoint URL")).toHaveProperty("value", "https://anthropic.example/v1");

  await user.click(screen.getByRole("button", { name: "Save endpoint" }));
  await waitFor(() => expect(screen.queryByLabelText("Endpoint URL")).toBeNull());
  expect(editCalls(client)).toHaveLength(0);
});

test("All connection settings saves protocol, surface, API key env and credential header through one edit", async () => {
  const { user, client } = setup(savedList());
  const edited: InstanceEntry = {
    ...savedList().instances[0]!,
    protocol: "anthropic",
    surface: "generic",
    apiKeyEnv: "TEAM_KEY",
    credentialHeader: "Authorization=Bearer $TEAM_KEY",
  };
  client.on("evener/instance/edit", () => {
    const listing: InstanceListResponse = { instances: [edited], availableProviders: structuredClone(catalogue) };
    scriptListing(client, listing);
    return structuredClone(listing);
  });
  await choose(user);
  await user.click(screen.getByText("All connection settings"));
  await user.selectOptions(screen.getByLabelText("Protocol"), "anthropic");
  await user.selectOptions(screen.getByLabelText("Surface"), "generic");
  await enterText(user, screen.getByLabelText("API key env"), "TEAM_KEY");
  await enterText(user, screen.getByLabelText("Credential header"), "Authorization=Bearer $TEAM_KEY");
  await user.click(screen.getByRole("button", { name: "Save settings" }));

  await waitFor(() => expect(editCalls(client)).toHaveLength(1));
  expect(editCalls(client)[0]!.params).toEqual({
    name: "anthropic",
    protocol: "anthropic",
    clearProtocol: false,
    surface: "generic",
    clearSurface: false,
    apiKeyEnv: "TEAM_KEY",
    clearApiKeyEnv: false,
    credentialHeader: "Authorization=Bearer $TEAM_KEY",
    clearCredentialHeader: false,
    expectedEndpointFingerprint: "fp-anthropic",
    originClientId: "test-tab",
  });
  await waitFor(() => expect(screen.queryByLabelText("Protocol")).toBeNull());
});

test("saving settings clears a typed draft when the destination moved under it", async () => {
  const { user, client } = setup(savedList());
  await choose(user);
  await user.click(screen.getByRole("button", { name: "Replace" }));
  await enterText(user, screen.getByLabelText("API key"), "typed-for-anthropic");

  const moved: InstanceEntry = {
    ...savedList().instances[0]!,
    baseUrl: "https://moved.example/v1",
    endpointFingerprint: "fp-moved",
  };
  client.on("evener/instance/edit", () => structuredClone(savedList()));
  scriptListing(client, {
    instances: [moved],
    availableProviders: structuredClone(catalogue),
  });

  await user.click(screen.getByText("All connection settings"));
  await user.click(screen.getByRole("button", { name: "Save settings" }));

  await waitFor(() => expect(editCalls(client)).toHaveLength(1));
  expect(await alertReason()).toBe("endpoint-changed");
  expect(screen.getByLabelText("API key")).toHaveProperty("value", "");
  await user.click(screen.getByRole("button", { name: /^(Save and test|Test again|Test connection)$/ }));
  expect(apiKeySetCalls(client)).toHaveLength(0);
});

test("settings saved then key failed repairs the actual named connection without duplicate create", async () => {
  const { user, client, connected } = setup();
  await choose(user, "Azure");
  const row = azureTeamRow();
  const created = { instances: [row], availableProviders: catalogue };
  scriptCreate(client, created);
  client.on("evener/auth/apiKey/set", () => {
    throw new Error("write failed");
  });
  await enterName(user, "azure-team");
  await enterText(user, screen.getByLabelText("Endpoint URL"), "https://team.azure.example/v1");
  await enterText(user, screen.getByLabelText("API key"), "retained-draft");
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  expect(await screen.findByRole("alert")).toBeTruthy();
  expect(screen.getByRole("dialog", { name: "azure-team" })).toBeTruthy();
  expect(screen.queryByTestId("credential-saved")).toBeNull();
  client.on("evener/auth/apiKey/set", () => {
    scriptListing(client, {
      ...created,
      instances: [{ ...row, activeSource: "store", hasStoredFile: true }],
    });
    return { ...saved, provider: "azure-team" };
  });
  scriptAuthTestSuccess(client);
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("azure-team"));
  expect(createCalls(client)).toHaveLength(1);
  expect(apiKeySetCalls(client).map((c) => c.params)).toEqual([
    {
      provider: "azure-team",
      value: "retained-draft",
      expectedEndpointFingerprint: "fp-azure-team",
      originClientId: "test-tab",
    },
    {
      provider: "azure-team",
      value: "retained-draft",
      expectedEndpointFingerprint: "fp-azure-team",
      originClientId: "test-tab",
    },
  ]);
});

test("the add card creates with the typed name and base URL, then writes the key and tests", async () => {
  const { user, client, connected } = setup();
  await choose(user, "Azure");
  const row = azureTeamRow();
  scriptCreate(client, { instances: [row], availableProviders: structuredClone(catalogue) });
  client.on("evener/auth/apiKey/set", () => {
    row.activeSource = "store";
    row.hasStoredFile = true;
    return { ...saved, provider: "azure-team" };
  });
  scriptAuthTestSuccess(client);

  await enterName(user, "azure-team");
  await enterText(user, screen.getByLabelText("Endpoint URL"), "https://team.azure.example/v1");
  await enterText(user, screen.getByLabelText("API key"), "azure-secret");
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("azure-team"));

  expect(client.calls.filter((call) => call.method !== "evener/instance/list").map((call) => call.method)).toEqual([
    "evener/instance/create",
    "evener/auth/apiKey/set",
    "evener/auth/test",
  ]);
  expect(createCalls(client)[0]?.params).toEqual({
    name: "azure-team",
    base: "azure",
    baseUrl: "https://team.azure.example/v1",
    originClientId: "test-tab",
  });
  expect(apiKeySetCalls(client)[0]?.params).toEqual({
    provider: "azure-team",
    value: "azure-secret",
    expectedEndpointFingerprint: "fp-azure-team",
    originClientId: "test-tab",
  });
  expect(authTestCalls(client)[0]?.params).toEqual({
    provider: "azure-team",
    expectedEndpointFingerprint: "fp-azure-team",
  });
});

test("manual retry after creating a connection keeps the stored source and does not review unchanged access", async () => {
  const { user, client, connected } = setup();
  await choose(user, "Azure");
  const created = azureTeamRow();
  let stored = false;
  client.on("evener/instance/list", () => ({
    instances: stored ? [{ ...created, activeSource: "store", hasStoredFile: true }] : [],
    availableProviders: structuredClone(catalogue),
  }));
  client.on("evener/instance/create", () => ({
    instances: [structuredClone(created)],
    availableProviders: structuredClone(catalogue),
  }));
  client.on("evener/auth/apiKey/set", () => {
    stored = true;
    return { ...saved, provider: "azure-team" };
  });
  let probes = 0;
  client.on("evener/auth/test", ({ provider: id }) => {
    probes += 1;
    return { provider: id, status: probes === 1 ? "auth_rejected" : "success", message: "" };
  });

  await enterName(user, "azure-team");
  await enterText(user, screen.getByLabelText("Endpoint URL"), "https://team.azure.example/v1");
  await enterText(user, screen.getByLabelText("API key"), "azure-secret");
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  expect(await alertReason()).toBe("check-failed");
  await user.click(screen.getByRole("button", { name: "Test again" }));
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("azure-team"));
  expect(screen.queryByTestId("access-review")).toBeNull();
  expect(authTestCalls(client)).toHaveLength(2);
});

test("an add card provider with template variables carries them on the created instance", async () => {
  const baseVertex = provider("google-vertex", "Google Vertex", ["credentialJson"]);
  const vertex: ProviderDescriptor = {
    ...baseVertex,
    setup: { ...baseVertex.setup!, baseUrl: "" },
    vars: { project: "GOOGLE_VERTEX_PROJECT", location: "GOOGLE_VERTEX_LOCATION" },
  };
  const { user, client, connected } = setup({ instances: [], availableProviders: [vertex] });
  await choose(user, "Google Vertex");
  await enterName(user, "vertex-team");
  await enterText(user, screen.getByLabelText("Endpoint URL"), "https://us-central1-aiplatform.googleapis.com/v1");
  await enterText(user, screen.getByLabelText("GOOGLE_VERTEX_PROJECT"), "my-project");
  await enterText(user, screen.getByLabelText("GOOGLE_VERTEX_LOCATION"), "us-central1");
  await enterText(user, screen.getByLabelText("Credential JSON"), '{"type":"service_account"}');

  const created: InstanceEntry = {
    ...vertex.setup!,
    name: "vertex-team",
    implicit: false,
    baseUrl: "https://us-central1-aiplatform.googleapis.com/v1",
    endpointFingerprint: "fp-vertex",
    vars: { project: "my-project", location: "us-central1" },
  };
  const listing: InstanceListResponse = { instances: [created], availableProviders: [vertex] };
  let createdNow = false;
  let stored = false;
  client.on("evener/instance/list", () =>
    structuredClone({
      instances: createdNow ? [{ ...created, activeSource: stored ? "store" : "none", hasStoredFile: stored }] : [],
      availableProviders: [vertex],
    }),
  );
  client.on("evener/instance/create", () => {
    createdNow = true;
    return structuredClone(listing);
  });
  client.on("evener/auth/credentialJson/set", () => {
    stored = true;
    return { ...saved, provider: "google-vertex" };
  });
  scriptAuthTestSuccess(client);

  await user.click(screen.getByRole("button", { name: "Save and test" }));

  await waitFor(() => expect(createCalls(client)).toHaveLength(1));
  expect(createCalls(client)[0]!.params).toMatchObject({
    name: "vertex-team",
    vars: { project: "my-project", location: "us-central1" },
  });
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("vertex-team"));
});

test("a discovery-only provider sends template variables from the settings editor", async () => {
  const baseVertex = provider("google-vertex", "Google Vertex", ["credentialJson"]);
  const vertex: ProviderDescriptor = {
    ...baseVertex,
    vars: { project: "GOOGLE_VERTEX_PROJECT" },
  };
  const { user, client } = setup({ instances: [], availableProviders: [vertex] });
  await choose(user, "Google Vertex");
  await user.click(screen.getByText("All connection settings"));
  await enterText(user, screen.getByLabelText("GOOGLE_VERTEX_PROJECT"), "my-project");

  const created: InstanceEntry = {
    ...vertex.setup!,
    name: "google-vertex",
    implicit: false,
    activeSource: "none",
    vars: { project: "my-project" },
  };
  scriptCreate(client, { instances: [created], availableProviders: [vertex] });

  await user.click(screen.getByRole("button", { name: "Save settings" }));

  await waitFor(() => expect(createCalls(client)).toHaveLength(1));
  expect(createCalls(client)[0]!.params).toMatchObject({
    name: "google-vertex",
    vars: { project: "my-project" },
  });
});

test("a created endpoint with a query is confirmed by fingerprint, not by its sanitized URL", async () => {
  const { user, client, connected } = setup();
  await choose(user, "Azure");
  const row: InstanceEntry = {
    name: "query-team",
    providerId: "azure",
    base: "azure",
    baseUrl: "https://team.azure.example/v1",
    endpointFingerprint: "fp-query-team",
    protocol: "openai-chat",
    auth: "api-key",
    authModes: ["apiKey"],
    implicit: false,
    isDefault: false,
    activeSource: "none",
    hasStoredOAuth: false,
    credentialRequired: true,
  };
  scriptCreate(client, { instances: [row], availableProviders: structuredClone(catalogue) });
  client.on("evener/auth/apiKey/set", () => {
    row.activeSource = "store";
    row.hasStoredFile = true;
    return { ...saved, provider: "query-team" };
  });
  scriptAuthTestSuccess(client);

  await enterName(user, "query-team");
  await enterText(user, screen.getByLabelText("Endpoint URL"), "https://team.azure.example/v1?tenant=a");
  await enterText(user, screen.getByLabelText("API key"), "query-secret");
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("query-team"));

  expect(screen.queryByTestId("access-review")).toBeNull();
  expect(apiKeySetCalls(client)[0]?.params).toEqual({
    provider: "query-team",
    value: "query-secret",
    expectedEndpointFingerprint: "fp-query-team",
    originClientId: "test-tab",
  });
  expect(authTestCalls(client)[0]?.params).toEqual({
    provider: "query-team",
    expectedEndpointFingerprint: "fp-query-team",
  });
});

test.each([
  {
    state: "an endpoint conflict",
    reason: "endpoint-changed",
    script(client: FakeClient) {
      client.on("evener/instance/edit", () => {
        throw endpointConflictError("anthropic");
      });
    },
  },
  {
    state: "a replaced connection",
    reason: "connection-replaced",
    script(_client: FakeClient) {
      act(() => credentialsStore.setState({ listingFromPreviousConnection: true }));
    },
  },
])("a refused endpoint edit under $state reports it and leaves no stale result", async ({ reason, script }) => {
  const { user, client } = setup(savedList());
  client.on("evener/auth/test", ({ provider: id }) => ({ provider: id, status: "unsupported", message: "" }));
  await choose(user);
  await user.click(screen.getByRole("button", { name: "Test again" }));
  expect(await screen.findByRole("button", { name: "Continue without verification" })).toBeTruthy();
  script(client);

  await user.click(screen.getByRole("button", { name: "Edit" }));
  const field = screen.getByLabelText("Endpoint URL");
  await user.clear(field);
  await enterText(user, field, "https://moved.example/v1");
  await user.click(screen.getByRole("button", { name: "Save endpoint" }));

  expect(await alertReason()).toBe(reason);
  expect(screen.queryByRole("button", { name: "Continue without verification" })).toBeNull();
  expect(screen.getByRole("button", { name: "Save endpoint" })).toBeTruthy();
});

test("dismissing during the free-name read does not create the connection", async () => {
  const { user, client, close } = setup();
  await choose(user, "Azure");
  await enterName(user, "late-team");
  await enterText(user, screen.getByLabelText("Endpoint URL"), "https://late.example/v1");
  const read = deferred<InstanceListResponse>();
  client.on("evener/instance/list", () => read.promise);

  await user.click(screen.getByRole("button", { name: "Save and test" }));
  await user.click(screen.getByRole("button", { name: "Cancel" }));
  expect(close).toHaveBeenCalledTimes(1);

  await act(async () => {
    read.resolve({ instances: [], availableProviders: structuredClone(catalogue) });
    await read.promise;
  });
  expect(createCalls(client)).toHaveLength(0);
});

test("an unconfirmed create keeps its name and offers reload", async () => {
  const { user, client } = setup();
  await choose(user, "Azure");
  await enterName(user, "unconfirmed-team");
  await enterText(user, screen.getByLabelText("Endpoint URL"), "https://unconfirmed.example/v1");
  scriptCreate(client, { instances: [], availableProviders: structuredClone(catalogue) });

  await user.click(screen.getByRole("button", { name: "Save and test" }));

  expect(await alertReason()).toBe("reload-failed");
  expect(screen.getByRole("button", { name: "Reload" })).toBeTruthy();
  expect(createCalls(client)).toHaveLength(1);
});

test.each(["endpoint", "settings"] as const)(
  "starting a %s save drops the previous unsupported result",
  async (kind) => {
    const { user, client } = setup(savedList());
    client.on("evener/auth/test", ({ provider: id }) => ({ provider: id, status: "unsupported", message: "" }));
    await choose(user);
    await user.click(screen.getByRole("button", { name: "Test again" }));
    expect(await screen.findByRole("button", { name: "Continue without verification" })).toBeTruthy();
    const save = deferred<InstanceListResponse>();
    client.on("evener/instance/edit", () => save.promise);
    if (kind === "endpoint") {
      await user.click(screen.getByRole("button", { name: "Edit" }));
      const field = screen.getByLabelText("Endpoint URL");
      await user.clear(field);
      await enterText(user, field, "https://moved.example/v1");
      await user.click(screen.getByRole("button", { name: "Save endpoint" }));
    } else {
      await user.click(screen.getByText("All connection settings"));
      await user.click(screen.getByRole("button", { name: "Save settings" }));
    }
    expect(screen.queryByRole("button", { name: "Continue without verification" })).toBeNull();
    await act(async () => {
      save.resolve(kind === "endpoint" ? savedList("anthropic", { baseUrl: "https://moved.example/v1" }) : savedList());
      await save.promise;
    });
  },
);

test("canceling a replacement restores the saved key row", async () => {
  const { user } = setup(savedList());
  await choose(user);
  await user.click(screen.getByRole("button", { name: "Replace" }));
  await enterText(user, screen.getByLabelText("API key"), "replacement-draft");

  await user.click(screen.getByRole("button", { name: "Cancel edit" }));

  expect(screen.getByTestId("credential-saved")).toBeTruthy();
  expect(screen.getByRole("button", { name: "Test again" })).toBeTruthy();
});

test("typing a credential after choosing host access saves it", async () => {
  const { user, client, connected } = setup(
    savedList("anthropic", { activeSource: "env:ANTHROPIC_API_KEY", hasStoredFile: false }),
  );
  scriptSave(client);
  await choose(user);
  await openHostAccess(user);
  await enterText(user, screen.getByLabelText("API key"), "typed-key");

  await user.click(screen.getByRole("button", { name: /^(Save and test|Test connection)$/ }));

  await waitFor(() => expect(connected).toHaveBeenCalledExactlyOnceWith("anthropic"));
  expect(apiKeySetCalls(client)[0]?.params).toEqual({
    provider: "anthropic",
    value: "typed-key",
    expectedEndpointFingerprint: "fp-anthropic",
    originClientId: "test-tab",
  });
});

test("saving one settings field leaves an externally changed field alone", async () => {
  const { user, client } = setup(savedList());
  await choose(user);
  await user.click(screen.getByText("All connection settings"));
  const external = { ...savedList().instances[0]!, protocol: "anthropic" };
  scriptListing(client, {
    instances: [external],
    availableProviders: structuredClone(catalogue),
  });
  await act(async () => {
    await credentialsStore.getState().fetch();
  });
  const edited = { ...external, apiKeyEnv: "TEAM_KEY" };
  client.on("evener/instance/edit", () => {
    const listing: InstanceListResponse = {
      instances: [edited],
      availableProviders: structuredClone(catalogue),
    };
    scriptListing(client, listing);
    return structuredClone(listing);
  });
  await enterText(user, screen.getByLabelText("API key env"), "TEAM_KEY");

  await user.click(screen.getByRole("button", { name: "Save settings" }));

  await waitFor(() => expect(editCalls(client)).toHaveLength(1));
  expect(editCalls(client)[0]!.params).toEqual({
    name: "anthropic",
    apiKeyEnv: "TEAM_KEY",
    clearApiKeyEnv: false,
    expectedEndpointFingerprint: "fp-anthropic",
    originClientId: "test-tab",
  });
});

test.each([
  { surface: "the endpoint editor" },
  { surface: "a connection setting" },
  { surface: "the add card" },
] as const)("Enter in $surface submits that editor instead of testing", async ({ surface }) => {
  if (surface === "the endpoint editor") {
    const { user, client } = setup(savedList());
    await choose(user);
    await user.click(screen.getByRole("button", { name: "Edit" }));
    const field = screen.getByLabelText("Endpoint URL");
    await user.clear(field);
    await enterText(user, field, "https://moved.example/v1");
    const save = deferred<InstanceListResponse>();
    client.on("evener/instance/edit", () => save.promise);
    await user.keyboard("{Enter}");
    await waitFor(() => expect(editCalls(client)).toHaveLength(1));
    expect(authTestCalls(client)).toHaveLength(0);
    await act(async () => {
      save.resolve(savedList("anthropic", { baseUrl: "https://moved.example/v1" }));
      await save.promise;
    });
    return;
  }
  if (surface === "a connection setting") {
    const { user, client } = setup(savedList());
    await choose(user);
    await user.click(screen.getByText("All connection settings"));
    const edited = { ...savedList().instances[0]!, apiKeyEnv: "TEAM_KEY" };
    client.on("evener/instance/edit", () => {
      const listing: InstanceListResponse = {
        instances: [edited],
        availableProviders: structuredClone(catalogue),
      };
      scriptListing(client, listing);
      return structuredClone(listing);
    });
    await enterText(user, screen.getByLabelText("API key env"), "TEAM_KEY");
    await user.keyboard("{Enter}");
    await waitFor(() => expect(editCalls(client)).toHaveLength(1));
    expect(editCalls(client)[0]!.params).toMatchObject({ name: "anthropic", apiKeyEnv: "TEAM_KEY" });
    expect(authTestCalls(client)).toHaveLength(0);
    return;
  }
  const { user, client } = setup();
  await choose(user, "Azure");
  await enterName(user, "enter-team");
  await enterText(user, screen.getByLabelText("Endpoint URL"), "https://enter.example/v1");
  const row: InstanceEntry = {
    ...requiredSetup("anthropic"),
    name: "enter-team",
    providerId: "azure",
    implicit: false,
    baseUrl: "https://enter.example/v1",
  };
  scriptCreate(client, { instances: [row], availableProviders: structuredClone(catalogue) });
  scriptAuthTestSuccess(client);
  await user.keyboard("{Enter}");
  await waitFor(() => expect(createCalls(client)).toHaveLength(1));
});

test.each([{ label: "a disclosure or link" }, { label: "IME composition" }, { label: "a settings picker" }] as const)(
  "Enter on $label keeps native behavior without saving or testing",
  async ({ label }) => {
    const { user, client } = setup(savedList());
    await choose(user);
    if (label === "a disclosure or link") {
      await user.click(screen.getByText("All connection settings"));
      await user.click(screen.getByText("All connection settings"));
      fireEvent.keyDown(screen.getByText("All connection settings"), { key: "Enter" });
      expect(editCalls(client)).toHaveLength(0);
      expect(authTestCalls(client)).toHaveLength(0);
      fireEvent.keyDown(screen.getByRole("link", { name: "Get an API key" }), { key: "Enter" });
    } else if (label === "IME composition") {
      await user.click(screen.getByRole("button", { name: "Edit" }));
      const field = screen.getByLabelText("Endpoint URL");
      await user.clear(field);
      await enterText(user, field, "https://composed.example/v1");
      fireEvent.keyDown(field, { key: "Enter", isComposing: true, keyCode: 229 });
    } else {
      await user.click(screen.getByText("All connection settings"));
      fireEvent.keyDown(screen.getByLabelText("Protocol"), { key: "Enter" });
    }
    expect(editCalls(client)).toHaveLength(0);
    expect(authTestCalls(client)).toHaveLength(0);
  },
);

test("a superseded create never writes its draft against the reconciled endpoint", async () => {
  const { user, client } = setup();
  await choose(user, "Azure");
  await enterName(user, "raced-team");
  await enterText(user, screen.getByLabelText("Endpoint URL"), "https://authored.example/v1");
  await enterText(user, screen.getByLabelText("API key"), "authored-key");

  const authored: InstanceEntry = {
    ...requiredSetup("anthropic"),
    name: "raced-team",
    providerId: "azure",
    implicit: false,
    baseUrl: "https://authored.example/v1",
    endpointFingerprint: "fp-authored",
    activeSource: "none",
  };
  const repointed: InstanceEntry = { ...authored, endpointFingerprint: "fp-repointed" };
  const create = deferred<InstanceListResponse>();
  client.on("evener/instance/create", () => create.promise);

  await user.click(screen.getByRole("button", { name: "Save and test" }));
  await waitFor(() => expect(createCalls(client)).toHaveLength(1));
  scriptListing(client, { instances: [repointed], availableProviders: structuredClone(catalogue) });
  await act(async () => {
    await credentialsStore.getState().fetchSelf();
  });
  await act(async () => {
    create.resolve({ instances: [authored], availableProviders: structuredClone(catalogue) });
    await create.promise;
  });

  expect(apiKeySetCalls(client)).toHaveLength(0);
  expect(authTestCalls(client)).toHaveLength(0);
  expect(await screen.findByRole("dialog", { name: "raced-team" })).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Add key" }));
  expect(screen.getByLabelText("API key")).toHaveProperty("value", "authored-key");
});

test("a client replaced during the superseded-create confirmation cannot revive the old card", async () => {
  const { user, client } = setup();
  await choose(user, "Azure");
  await enterName(user, "stale-team");
  await enterText(user, screen.getByLabelText("Endpoint URL"), "https://stale.example/v1");

  const authored: InstanceEntry = {
    ...requiredSetup("anthropic"),
    name: "stale-team",
    providerId: "azure",
    implicit: false,
    baseUrl: "https://stale.example/v1",
    endpointFingerprint: "fp-stale",
    activeSource: "none",
  };
  const create = deferred<InstanceListResponse>();
  client.on("evener/instance/create", () => create.promise);
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  await waitFor(() => expect(createCalls(client)).toHaveLength(1));

  scriptListing(client, { instances: [], availableProviders: structuredClone(catalogue) });
  await act(async () => {
    await credentialsStore.getState().fetch();
  });
  const confirming = deferred<InstanceListResponse>();
  client.on("evener/instance/list", () => confirming.promise);
  await act(async () => {
    create.resolve({ instances: [authored], availableProviders: structuredClone(catalogue) });
    await create.promise;
  });

  const replacement = new FakeClient("ready");
  scriptListing(replacement, { instances: [], availableProviders: structuredClone(catalogue) });
  act(() => connectionStore.getState().connect(replacement));
  await act(async () => {
    confirming.resolve({ instances: [], availableProviders: structuredClone(catalogue) });
    await confirming.promise;
  });

  expect(reasonShown("reload-failed")).toBe(false);
});

test.each([
  {
    path: "a credential save",
    async stage(user: TestUser) {
      await choose(user);
      await user.click(screen.getByRole("button", { name: "Replace" }));
      await enterText(user, screen.getByLabelText("API key"), "typed-for-anthropic");
    },
    async attempt(user: TestUser) {
      await user.click(screen.getByRole("button", { name: "Test again" }));
    },
  },
  {
    path: "an endpoint save",
    async stage(user: TestUser) {
      await choose(user);
      await user.click(screen.getByRole("button", { name: "Edit" }));
      const field = screen.getByLabelText("Endpoint URL");
      await user.clear(field);
      await enterText(user, field, "https://authored.example/v1");
    },
    async attempt(user: TestUser) {
      await user.click(screen.getByRole("button", { name: "Save endpoint" }));
    },
  },
  {
    path: "a settings save",
    async stage(user: TestUser) {
      await choose(user);
      await user.click(screen.getByRole("button", { name: "Replace" }));
      await enterText(user, screen.getByLabelText("API key"), "typed-for-anthropic");
    },
    async attempt(user: TestUser) {
      await user.click(screen.getByText("All connection settings"));
      await user.click(screen.getByRole("button", { name: "Save settings" }));
      await user.click(screen.getByRole("button", { name: /^(Save and test|Test again|Test connection)$/ }));
    },
  },
])("destination integrity: $path never writes a draft to a replacement", async ({ stage, attempt }) => {
  const { user, client } = setup(savedList());
  await stage(user);

  const movedListing = movedList();
  scriptListing(client, movedListing);
  scriptEdit(client, movedListing);
  await act(async () => {
    await credentialsStore.getState().fetch();
  });

  await attempt(user);

  expect(apiKeySetCalls(client)).toHaveLength(0);
  const keyField = screen.queryByLabelText("API key");
  if (keyField) expect(keyField).toHaveProperty("value", "");
});

test("a settings adoption cannot retain a key typed for the replaced destination", async () => {
  const { user, client } = setup(savedList());
  await choose(user);
  await user.click(screen.getByRole("button", { name: "Replace" }));
  await enterText(user, screen.getByLabelText("API key"), "typed-for-anthropic");

  const movedListing = movedList();
  scriptListing(client, movedListing);
  scriptEdit(client, movedListing);
  await act(async () => {
    await credentialsStore.getState().fetchSelf();
  });
  expect(screen.getByLabelText("API key")).toHaveProperty("value", "typed-for-anthropic");

  await user.click(screen.getByText("All connection settings"));
  await user.click(screen.getByRole("button", { name: "Save settings" }));
  await waitFor(() => expect(editCalls(client)).toHaveLength(1));

  await user.click(screen.getByRole("button", { name: /^(Save and test|Test again|Test connection)$/ }));
  expect(apiKeySetCalls(client)).toHaveLength(0);
  expect(screen.getByLabelText("API key")).toHaveProperty("value", "");
});

test("an endpoint save asserts the destination the editor was opened on", async () => {
  const { user, client } = setup(savedList());
  await choose(user);
  await user.click(screen.getByRole("button", { name: "Edit" }));
  const field = screen.getByLabelText("Endpoint URL");
  await user.clear(field);
  await enterText(user, field, "https://authored.example/v1");

  scriptListing(client, movedList());
  await act(async () => {
    await credentialsStore.getState().fetch();
  });

  await user.click(screen.getByRole("button", { name: "Save endpoint" }));

  expect(editCalls(client)).toHaveLength(0);
  expect(await alertReason()).toBe("endpoint-changed");
  expect(screen.queryByLabelText("Endpoint URL")).toBeNull();
});

test("dropping a replacement draft restores the saved key state", async () => {
  const { user, client } = setup(savedList());
  await choose(user);
  await user.click(screen.getByRole("button", { name: "Replace" }));
  await enterText(user, screen.getByLabelText("API key"), "replacement-for-anthropic");
  await user.click(screen.getByRole("button", { name: "Edit" }));
  const field = screen.getByLabelText("Endpoint URL");
  await user.clear(field);
  await enterText(user, field, "https://moved.example/v1");

  const moved = savedList("anthropic", {
    baseUrl: "https://moved.example/v1",
    endpointFingerprint: "fp-moved",
    activeSource: "store",
  });
  client.on("evener/instance/edit", () => {
    scriptListing(client, moved);
    return structuredClone(moved);
  });
  scriptAuthTestSuccess(client);

  await user.click(screen.getByRole("button", { name: "Save endpoint" }));

  expect(await screen.findByRole("button", { name: "Test again" })).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Test again" }));
  await waitFor(() => expect(authTestCalls(client)).toHaveLength(1));
  expect(authTestCalls(client)[0]?.params).toMatchObject({
    provider: "anthropic",
    expectedEndpointFingerprint: "fp-moved",
  });
  expect(apiKeySetCalls(client)).toHaveLength(0);
});

test("saving settings keeps a pending replacement unsaved", async () => {
  const { user, client } = setup(savedList());
  await choose(user);
  await user.click(screen.getByRole("button", { name: "Replace" }));
  await enterText(user, screen.getByLabelText("API key"), "replacement-key");

  scriptEdit(client, savedList());
  await user.click(screen.getByText("All connection settings"));
  await user.click(screen.getByRole("button", { name: "Save settings" }));
  await waitFor(() => expect(editCalls(client)).toHaveLength(1));

  scriptSave(client);
  await user.click(screen.getByRole("button", { name: /^(Save and test|Test again|Test connection)$/ }));

  await waitFor(() => expect(apiKeySetCalls(client)).toHaveLength(1));
  expect(apiKeySetCalls(client)[0]?.params).toMatchObject({
    provider: "anthropic",
    value: "replacement-key",
    expectedEndpointFingerprint: "fp-anthropic",
  });
});

test("canceling a replacement keeps a save whose refresh failed", async () => {
  const { user, client } = setup(savedList("anthropic", { activeSource: "none", hasStoredFile: false }));
  await choose(user);
  await enterText(user, screen.getByLabelText("API key"), "first-key");

  client.on("evener/auth/apiKey/set", () => ({ ...saved, provider: "anthropic" }));
  client.on("evener/instance/list", () => {
    throw new Error("listing unavailable");
  });
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  await waitFor(() => expect(apiKeySetCalls(client)).toHaveLength(1));

  await user.click(screen.getByRole("button", { name: "Replace" }));
  await user.click(screen.getByRole("button", { name: "Cancel edit" }));

  expect(await screen.findByRole("button", { name: "Test again" })).toBeTruthy();
  scriptListing(client, savedList("anthropic", { activeSource: "store", hasStoredFile: true }));
  scriptAuthTestSuccess(client);
  await user.click(screen.getByRole("button", { name: "Test again" }));

  await waitFor(() => expect(authTestCalls(client)).toHaveLength(1));
  expect(apiKeySetCalls(client)).toHaveLength(1);
});

test("a refused replacement whose recovery row has stored access keeps saved testing", async () => {
  const { user, client } = setup(fingerprintList("fp-2024", "store"));
  await choose(user);
  await user.click(screen.getByRole("button", { name: "Replace" }));
  await enterText(user, screen.getByLabelText("API key"), "replacement");
  client.on("evener/auth/apiKey/set", () => {
    throw endpointConflictError("anthropic");
  });
  scriptListing(client, fingerprintList("fp-2024", "store"));

  await user.click(screen.getByRole("button", { name: "Save and test" }));

  expect(await screen.findByRole("button", { name: "Test again" })).toBeTruthy();
  scriptAuthTestSuccess(client);
  await user.click(screen.getByRole("button", { name: "Test again" }));
  await waitFor(() => expect(authTestCalls(client)).toHaveLength(1));
  expect(apiKeySetCalls(client)).toHaveLength(1);
});

test("a superseded settings edit stays open until a listing confirms it", async () => {
  const { user, client } = setup(savedList());
  await choose(user);
  await user.click(screen.getByText("All connection settings"));
  await enterText(user, screen.getByLabelText("API key env"), "TEAM_KEY");

  const edit = deferred<InstanceListResponse>();
  client.on("evener/instance/edit", () => edit.promise);
  await user.click(screen.getByRole("button", { name: "Save settings" }));
  await waitFor(() => expect(editCalls(client)).toHaveLength(1));

  const newer = deferred<InstanceListResponse>();
  let reads = 0;
  client.on("evener/instance/list", () => {
    reads += 1;
    if (reads === 1) return newer.promise;
    throw new Error("listing unavailable");
  });
  let pending!: Promise<boolean>;
  await act(async () => {
    pending = credentialsStore.getState().fetchSelf();
  });
  const edited = { ...savedList().instances[0]!, apiKeyEnv: "TEAM_KEY" };
  await act(async () => {
    edit.resolve({ instances: [edited], availableProviders: structuredClone(catalogue) });
    await edit.promise;
  });

  expect(await alertReason()).toBe("save-unconfirmed");
  expect(screen.getByLabelText("API key env")).toHaveProperty("value", "TEAM_KEY");
  expect(screen.getByRole("button", { name: "Save settings" })).toBeTruthy();

  await act(async () => {
    newer.resolve(savedList());
    await pending.catch(() => false);
  });
});

test("an unsaved endpoint blocks switching to credentials until explicitly discarded", async () => {
  const { user, client } = setup();
  await choose(user);
  await user.click(screen.getByRole("button", { name: "Edit" }));
  const field = screen.getByLabelText("Endpoint URL");
  fireEvent.change(field, { target: { value: "https://local.example/v1" } });
  const add = screen.getByRole("button", { name: "Add key" });
  expect(add).toHaveProperty("disabled", true);
  await user.click(add);
  expect(field).toHaveProperty("value", "https://local.example/v1");
  expect(screen.queryByLabelText("API key")).toBeNull();
  expect(screen.getByRole("button", { name: "Save endpoint" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
  await user.click(screen.getByRole("button", { name: "Discard edit" }));
  await user.click(screen.getByRole("button", { name: "Add key" }));
  expect(screen.getByLabelText("API key")).toBeTruthy();
  expect(editCalls(client)).toHaveLength(0);
});

test.each([true, false])(
  "leaving an endpoint unchanged restores the pending key editor (discard=%s)",
  async (discard) => {
    const { user, client } = setup(fingerprintList("fp-original"));
    await choose(user);
    await enterText(user, screen.getByLabelText("API key"), "draft-original");
    await user.click(screen.getByRole("button", { name: "Edit" }));
    if (discard) {
      fireEvent.change(screen.getByLabelText("Endpoint URL"), { target: { value: "https://other.example" } });
      await user.click(screen.getByRole("button", { name: "Discard edit" }));
    } else {
      await user.click(screen.getByRole("button", { name: "Save endpoint" }));
    }
    expect(screen.getByLabelText("API key")).toHaveProperty("value", "draft-original");
    expect(client.calls.filter((call) => call.method !== "evener/instance/list")).toHaveLength(0);
    await user.click(screen.getByRole("button", { name: "Cancel edit" }));
    await user.click(screen.getByRole("button", { name: "Save and test" }));
    expect(apiKeySetCalls(client)).toHaveLength(0);
  },
);

test("changing a new endpoint cannot carry its previous credential to the new URL", async () => {
  const { user, client } = setup();
  await choose(user, "Azure");
  await enterName(user, "azure-team");
  const url = screen.getByLabelText("Endpoint URL");
  fireEvent.change(url, { target: { value: "https://previous.example/v1" } });
  await enterText(user, screen.getByLabelText("API key"), "draft-original");
  fireEvent.change(url, { target: { value: "https://team.azure.example/v1" } });
  expect(screen.getByLabelText("API key")).toHaveProperty("value", "");
  scriptCreate(client, { instances: [azureTeamRow()], availableProviders: catalogue });
  scriptAuthTestSuccess(client);
  await user.click(screen.getByRole("button", { name: "Save and test" }));
  await waitFor(() => expect(authTestCalls(client)).toHaveLength(1));
  expect(apiKeySetCalls(client)).toHaveLength(0);
});
