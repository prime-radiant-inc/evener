import type { InstanceEntry, ModelDescriptor } from "@evener/appwire-client";
import { hubInstance } from "@evener/appwire-client/testing/hubWireFixtures";
import { describe, expect, test } from "vitest";
import {
  filterSessionModels,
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

  test("submission checks qualified providers only after instances settle", () => {
    const off = instance("off", { disabled: true });
    expect(sessionProviderEnabled("off/model", [off], null, "local", true)).toBe(false);
    expect(sessionProviderEnabled("off/model", [off], null, "local", false)).toBe(true);
    expect(sessionProviderEnabled("model", [off], null, "local", true)).toBe(true);
    expect(sessionProviderEnabled(" OpenAI/gpt-5.6 ", [{ ...off, name: "openai" }], null, "local", true)).toBe(false);
  });
});
