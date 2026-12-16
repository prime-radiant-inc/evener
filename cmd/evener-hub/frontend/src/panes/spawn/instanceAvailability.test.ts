import type { InstanceEntry, ModelDescriptor } from "@evener/appwire-client";
import { hubInstance } from "@evener/appwire-client/testing/hubWireFixtures";
import { describe, expect, test } from "vitest";
import type { ModelCatalog } from "../../widgets";
import {
  filterSessionModels,
  resolveSessionLaunchModel,
  sessionHasDraftExclusions,
  sessionInstanceEnabled,
  sessionInstanceUsable,
  sessionProviderEnabled,
  updateSessionInstance,
} from "./instanceAvailability";

function instance(name: string, overrides: Partial<InstanceEntry> = {}): InstanceEntry {
  return { ...hubInstance("openai"), ...overrides, name };
}

function model(provider: string, instanceDisabled = false): ModelDescriptor {
  return { provider, model: `${provider}-model`, instanceDisabled };
}

function catalog(...models: ModelDescriptor[]): ModelCatalog {
  return {
    models: models.map((entry) => ({
      ...entry,
      displayName: entry.displayName ?? `${entry.provider}/${entry.model}`,
    })),
    recent: [],
    diagnostics: [],
  };
}

function decisionInput(overrides: Partial<Parameters<typeof resolveSessionLaunchModel>[0]> = {}) {
  return {
    slashModel: null,
    overrides: {},
    model: "",
    defaultModel: "OpenAI/gpt-5",
    defaultStatus: "ready" as const,
    catalog: catalog({ provider: "openai", model: "gpt-5" }, { provider: "anthropic", model: "claude" }),
    instances: [instance("openai", { disabled: true })],
    selection: { source: "local", enabled: { openai: true } },
    source: "local",
    settled: true,
    allowAutomaticFallback: true,
    ...overrides,
  };
}

describe("resolveSessionLaunchModel", () => {
  test("explicit slash, Advanced, and picker choices precede the resolved default", () => {
    const input = decisionInput({
      instances: [instance("openai")],
      selection: null,
      model: "picker/model",
      overrides: { model: "advanced/model" },
      slashModel: "slash/model",
    });
    expect(resolveSessionLaunchModel(input).primary).toBe("slash/model");
    expect(resolveSessionLaunchModel({ ...input, slashModel: null }).primary).toBe("advanced/model");
    expect(resolveSessionLaunchModel({ ...input, slashModel: null, overrides: {} }).primary).toBe("picker/model");
  });

  test("an ordinary resolved default remains ambient", () => {
    expect(
      resolveSessionLaunchModel(decisionInput({ instances: [instance("openai")], selection: null })),
    ).toMatchObject({ primary: "openai/gpt-5", automatic: true, submit: false });
  });

  test("an opted-in default canonicalizes its provider and keeps model IDs exact", () => {
    const resolved = resolveSessionLaunchModel(decisionInput());
    expect(resolved.primary).toBe("openai/gpt-5");
    expect(resolved.entry?.provider).toBe("openai");
    expect(resolved.automatic).toBe(true);
    expect(resolved.submit).toBe(true);
    expect(resolveSessionLaunchModel(decisionInput({ defaultModel: "openai/GPT-5" }))).toMatchObject({
      primary: "",
      excluded: true,
    });
  });

  test("an explicit excluded model never falls through to an automatic fallback", () => {
    const resolved = resolveSessionLaunchModel(
      decisionInput({ model: "openai/gpt-5", selection: null, defaultModel: "openai/gpt-5" }),
    );
    expect(resolved.primary).toBe("openai/gpt-5");
    expect(resolved.automatic).toBe(false);
    expect(resolved.excluded).toBe(true);
  });

  test("one complete snapshot derives fallback, restoration, and late availability changes", () => {
    const input = decisionInput({ selection: null });
    const fallback = resolveSessionLaunchModel(input);
    expect(fallback.primary).toBe("anthropic/claude");
    expect(fallback.submit).toBe(true);
    expect(fallback.availableModels?.map((entry) => entry.provider)).toEqual(["anthropic"]);
    const restored = resolveSessionLaunchModel({ ...input, selection: { source: "local", enabled: { openai: true } } });
    expect(restored.primary).toBe("openai/gpt-5");
    const changedAgain = resolveSessionLaunchModel({ ...input, selection: null });
    expect(changedAgain.primary).toBe("anthropic/claude");
    expect(input.catalog?.models.map((entry) => entry.provider)).toEqual(["openai", "anthropic"]);
  });

  test("an opted-in default waits for a snapshot and refuses a confirmed missing row", () => {
    expect(resolveSessionLaunchModel(decisionInput({ catalog: null }))).toMatchObject({
      primary: "OpenAI/gpt-5",
      pending: true,
      availableModels: null,
    });
    expect(
      resolveSessionLaunchModel(decisionInput({ catalog: catalog({ provider: "anthropic", model: "claude" }) })),
    ).toMatchObject({ primary: "", excluded: true, pending: false });
  });

  test("unresolved defaults never derive a fallback", () => {
    for (const defaultStatus of ["pending", "error"] as const) {
      expect(
        resolveSessionLaunchModel(decisionInput({ defaultModel: "", defaultStatus, selection: null })),
      ).toMatchObject({ primary: "", automatic: false, pending: false });
    }
  });

  test("disabling automatic fallback refuses an excluded default instead of switching models", () => {
    const resolved = resolveSessionLaunchModel(decisionInput({ selection: null, allowAutomaticFallback: false }));
    expect(resolved.excluded).toBe(true);
    expect(resolved.primary).not.toBe("anthropic/claude");
  });

  test("a full model ID fallback stays available when the primary instance serves it", () => {
    const input = decisionInput({
      model: "openrouter/anthropic/claude-opus-5",
      overrides: { modelFallbacks: ["anthropic/claude-opus-5"] },
      catalog: catalog({ provider: "openrouter", model: "anthropic/claude-opus-5" }),
      instances: [instance("openrouter"), instance("anthropic", { disabled: true })],
      selection: null,
    });
    expect(resolveSessionLaunchModel(input).secondaryExcluded).toBe(false);
    expect(
      resolveSessionLaunchModel({
        ...input,
        overrides: { modelFallbacks: ["anthropic/claude-sonnet-4-5"] },
      }).secondaryExcluded,
    ).toBe(true);
  });
});

describe("session instance availability", () => {
  test("hub defaults and draft overrides remain independent per instance", () => {
    const off = instance("off", { disabled: true });
    const on = instance("on");
    expect(sessionInstanceEnabled(off, null, "local")).toBe(false);
    expect(sessionInstanceEnabled(on, null, "local")).toBe(true);
    let selection = updateSessionInstance(null, "local", "off", true);
    selection = updateSessionInstance(selection, "local", "on", false);
    expect(sessionInstanceEnabled(off, selection, "local")).toBe(true);
    expect(sessionInstanceEnabled(on, selection, "local")).toBe(false);
    expect(off.disabled).toBe(true);
    expect(on.disabled).toBeFalsy();
  });

  test("a host change derives defaults instead of reusing same-named overrides", () => {
    const off = instance("shared", { disabled: true });
    const selection = updateSessionInstance(null, "local", "shared", true);
    expect(sessionInstanceEnabled(off, selection, "remote")).toBe(false);
  });

  test("broken and missing-credential instances cannot be enabled", () => {
    for (const unusable of [
      instance("broken", { loadError: "invalid" }),
      instance("hidden", { hidden: true }),
      instance("missing", { activeSource: "none", credentialRequired: true }),
    ]) {
      expect(sessionInstanceUsable(unusable)).toBe(false);
      const selection = updateSessionInstance(null, "local", unusable.name, true);
      expect(sessionInstanceEnabled(unusable, selection, "local")).toBe(false);
    }
    for (const usable of [
      instance("none", { auth: "none", activeSource: "none", credentialRequired: false }),
      instance("optional", { auth: "optional-bearer", activeSource: "none", credentialRequired: false }),
    ]) {
      expect(sessionInstanceUsable(usable)).toBe(true);
    }
  });

  test("complete catalogs filter by the draft while loading retains hub defaults", () => {
    const instances = [instance("off", { disabled: true }), instance("on")];
    let selection = updateSessionInstance(null, "local", "off", true);
    selection = updateSessionInstance(selection, "local", "on", false);
    const models = [model("off", true), model("on")];
    expect(filterSessionModels(models, instances, selection, "local", true)).toEqual([models[0]]);
    expect(filterSessionModels(models, instances, selection, "local", false)).toEqual([models[1]]);
  });

  test("fresh hub-off markers override stale enabled listings without a draft opt-in", () => {
    const marked = { ...model("on"), instanceDisabled: true };
    expect(filterSessionModels([marked], [instance("on")], null, "local", true)).toEqual([]);
    const optedIn = updateSessionInstance(null, "local", "on", true);
    expect(filterSessionModels([marked], [instance("on")], optedIn, "local", true)).toEqual([marked]);
  });

  test("only an explicit hub-on exclusion counts as a draft exclusion", () => {
    const instances = [instance("on"), instance("off", { disabled: true })];
    expect(sessionHasDraftExclusions(instances, updateSessionInstance(null, "local", "on", true), "local")).toBe(false);
    expect(sessionHasDraftExclusions(instances, updateSessionInstance(null, "local", "off", false), "local")).toBe(
      false,
    );
    expect(sessionHasDraftExclusions(instances, updateSessionInstance(null, "local", "on", false), "local")).toBe(true);
  });

  test("submission checks qualified providers only after instances settle", () => {
    const off = instance("off", { disabled: true });
    expect(sessionProviderEnabled("off/model", [off], null, "local", true)).toBe(false);
    expect(sessionProviderEnabled("off/model", [off], null, "local", false)).toBe(true);
    expect(sessionProviderEnabled("model", [off], null, "local", true)).toBe(true);
    expect(sessionProviderEnabled(" OpenAI/gpt-5.6 ", [{ ...off, name: "openai" }], null, "local", true)).toBe(false);
  });
});
