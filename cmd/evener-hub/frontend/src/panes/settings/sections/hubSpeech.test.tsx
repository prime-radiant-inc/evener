import { type SpeechSettings, WireError } from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, test } from "vitest";
import { resetConnectionStoreForTests } from "../../../stores/connection";
import { resetCredentialsStoreForTests } from "../../../stores/credentials";
import { resetDaemonResidentsStoreForTests } from "../../../stores/daemonResidents";
import { resetSettingsOverviewStoreForTests } from "../../../stores/settingsOverview";
import { connectReadyFakeClient } from "../../../testing/connectionTestUtils";
import { instance } from "./credentials/credentialsTestUtils";
import { HubSection } from "./hub";
import { statusReasons } from "./reasonTestUtils";

const off: SpeechSettings = { revision: 0, provider: "", model: "", available: false };
const enabled: SpeechSettings = { revision: 1, provider: "lunaroute", model: "custom-speech", available: true };

beforeEach(() => {
  resetConnectionStoreForTests();
  resetCredentialsStoreForTests();
  resetSettingsOverviewStoreForTests();
  resetDaemonResidentsStoreForTests();
});

async function openHub(speech: SpeechSettings) {
  const fake = connectReadyFakeClient();
  fake.on("evener/settings/overview", () => ({ hub: { daemonIdleTimeoutMillis: 0, speech } }));
  fake.on("evener/daemon/list", () => ({ defaultTimeoutMillis: 0, daemons: [] }));
  fake.on("evener/instance/list", () => ({
    instances: [
      instance({
        name: "mixed",
        providerId: "openai-compatible",
        protocol: "anthropic",
        isDefault: true,
        activeSource: "file",
      }),
      instance({ name: "disabled", providerId: "openai-compatible", disabled: true }),
      instance({ name: "hidden", providerId: "openai-compatible", hidden: true }),
      instance({ name: "lunaroute", providerId: "openai-compatible", activeSource: "file" }),
    ],
    availableProviders: [],
  }));
  render(<HubSection />);
  const region = await screen.findByRole("region", { name: "Dictation" });
  const ui = within(region);
  const provider = ui.getByRole<HTMLSelectElement>("combobox");
  await waitFor(() => expect(Array.from(provider.options, (opt) => opt.value)).toContain("lunaroute"));
  const save = ui.getByRole<HTMLButtonElement>("button", { name: "Save dictation" });
  return { fake, region, ui, provider, save, user: userEvent.setup() };
}

test("a reconnect refreshes the provider list once while editing the model", async () => {
  const { fake, ui, user } = await openHub(enabled);
  const model = ui.getByRole<HTMLInputElement>("textbox");
  await user.type(model, "-2");
  const listings = () => fake.calls.filter((call) => call.method === "evener/instance/list").length;
  const before = listings();
  await act(async () => fake.emitStateChange("reconnecting"));
  await act(async () => fake.emitStateChange("ready"));
  expect(listings() - before).toBe(1);
  expect(ui.getByRole<HTMLInputElement>("textbox").value).toBe("custom-speech-2");
});

test("a gateway with a different default chat protocol can send a speech model choice for Hub validation", async () => {
  const { fake, ui, provider, save, user } = await openHub(off);
  expect(new Set(Array.from(provider.options, (opt) => opt.value))).toEqual(new Set(["", "mixed", "lunaroute"]));
  fake.on("evener/settings/speech/set", () => ({ ...enabled, provider: "mixed" }));
  await user.selectOptions(provider, "mixed");
  await user.type(ui.getByRole("textbox"), enabled.model);
  await user.click(save);
  expect(fake.calls.at(-1)).toEqual({
    method: "evener/settings/speech/set",
    params: { expectedRevision: 0, provider: "mixed", model: enabled.model },
  });
});

test("saves a custom speech model only on request, then turns dictation off with both fields empty", async () => {
  const { fake, region, ui, provider, save, user } = await openHub(off);
  const saved = deferred<SpeechSettings>();
  fake.on("evener/settings/speech/set", () => saved.promise);
  expect(provider.value).toBe("");
  expect(save.disabled).toBe(true);

  await user.selectOptions(provider, "lunaroute");
  const model = ui.getByRole<HTMLInputElement>("textbox");
  expect(model.value).toBe("whisper-large-v3");
  await user.clear(model);
  expect(save.disabled).toBe(true);
  await user.type(model, enabled.model);
  expect(fake.calls.some((call) => call.method === "evener/settings/speech/set")).toBe(false);
  await user.click(save);
  expect(fake.calls.at(-1)).toEqual({
    method: "evener/settings/speech/set",
    params: { expectedRevision: 0, provider: "lunaroute", model: "custom-speech" },
  });
  expect(provider.disabled && model.disabled && save.disabled).toBe(true);
  await act(async () => saved.resolve({ ...enabled, wireModel: "custom-wire-01" }));
  expect(statusReasons(region)).toContain("speech-configured");
  expect(ui.getByRole("status").textContent).toContain("custom-wire-01");

  fake.on("evener/settings/speech/set", () => ({ ...off, revision: 2 }));
  await user.selectOptions(provider, "");
  await user.click(save);
  await waitFor(() => expect(statusReasons(region)).toContain("speech-off"));
  expect(fake.calls.at(-1)?.params).toEqual({ expectedRevision: 1, provider: "", model: "" });
});

test("keeps edits on a foreign change, and ignores delayed notifications for older revisions", async () => {
  const { fake, region, ui, provider, save, user } = await openHub(enabled);
  const model = ui.getByRole<HTMLInputElement>("textbox");
  await user.type(model, "-2");
  act(() => fake.emitNotification({ method: "evener/settings/speech/changed", params: { ...off, revision: 2 } }));
  expect(model.value).toBe("custom-speech-2");
  expect(statusReasons(region)).toContain("speech-changed");
  expect(save.disabled).toBe(true);
  await user.click(ui.getByRole("button", { name: "Use saved settings" }));
  expect(provider.value).toBe("");
  act(() => fake.emitNotification({ method: "evener/settings/speech/changed", params: enabled }));
  expect(provider.value).toBe("");
  expect(save.disabled).toBe(true);
});

test("reconciles a failed save without losing the draft and requires review before overwriting a newer choice", async () => {
  const { fake, region, ui, user, save } = await openHub(enabled);
  const model = ui.getByRole<HTMLInputElement>("textbox");
  await user.type(model, "-3");
  fake.on("evener/settings/speech/set", () => {
    throw new WireError("STALE", -32013);
  });
  fake.on("evener/settings/overview", () => ({ hub: { daemonIdleTimeoutMillis: 0, speech: { ...off, revision: 2 } } }));
  await user.click(save);
  await waitFor(() => expect(statusReasons(region)).toContain("speech-changed"));
  expect(model.value).toBe("custom-speech-3");
  expect(save.disabled).toBe(true);
  await user.click(ui.getByRole("button", { name: "Keep my edits" }));
  fake.on("evener/settings/speech/set", () => ({ ...enabled, model: "custom-speech-3", revision: 3 }));
  await user.click(save);
  await waitFor(() => expect(statusReasons(region)).toContain("speech-configured"));
  expect(fake.calls.at(-1)?.params).toEqual({ expectedRevision: 2, provider: "lunaroute", model: "custom-speech-3" });
});

test("a credential change refreshes availability without changing the selected model", async () => {
  const { fake, region, ui } = await openHub(enabled);
  fake.on("evener/settings/overview", () => ({
    hub: { daemonIdleTimeoutMillis: 0, speech: { ...enabled, available: false } },
  }));
  act(() => fake.emitNotification({ method: "evener/auth/updated", params: {} }));
  await waitFor(() => expect(statusReasons(region)).toContain("speech-unavailable"));
  expect(ui.getByRole<HTMLInputElement>("textbox").value).toBe(enabled.model);
});

test("a slow overview read cannot undo a newer speech notification", async () => {
  const { fake, provider } = await openHub(enabled);
  const read = deferred<SpeechSettings>();
  fake.on("evener/settings/overview", async () => ({
    hub: { daemonIdleTimeoutMillis: 0, speech: await read.promise },
  }));
  act(() => fake.emitNotification({ method: "evener/auth/updated", params: {} }));
  act(() => fake.emitNotification({ method: "evener/settings/speech/changed", params: { ...off, revision: 2 } }));
  expect(provider.value).toBe("");
  await act(async () => read.resolve(enabled));
  expect(provider.value).toBe("");
});

test("an edit that lands despite an error stops shadowing later choices", async () => {
  const { fake, ui, provider, user, save } = await openHub(enabled);
  const model = ui.getByRole<HTMLInputElement>("textbox");
  await user.type(model, "-4");
  fake.on("evener/settings/speech/set", () => {
    throw new WireError("SYNC", -32603);
  });
  fake.on("evener/settings/overview", () => ({
    hub: { daemonIdleTimeoutMillis: 0, speech: { ...enabled, revision: 2, model: "custom-speech-4" } },
  }));
  await user.click(save);
  await waitFor(() => expect(provider.disabled).toBe(false));
  expect(ui.getByRole("alert")).toBeTruthy();
  act(() => fake.emitNotification({ method: "evener/settings/speech/changed", params: { ...off, revision: 3 } }));
  expect(provider.value).toBe("");
});
