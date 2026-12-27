// @vitest-environment node

import { describe, expect, test } from "vitest";
import { decodeInitializeResponse } from "./client";
import { FAKE_INITIALIZE_RESULT } from "./testing/fakeSocket";

describe("decodeInitializeResponse", () => {
  test("accepts and preserves the exact typed handshake identity", () => {
    expect(decodeInitializeResponse(FAKE_INITIALIZE_RESULT)).toEqual(FAKE_INITIALIZE_RESULT);
  });

  test("accepts and preserves known optional navigation and feature fields", () => {
    const response = {
      ...FAKE_INITIALIZE_RESULT,
      features: { ...FAKE_INITIALIZE_RESULT.features, transcriptDisplaySettings: true },
      navigation: { version: 1, generationId: "test-navigation-generation", sequence: 0 },
    };
    expect(decodeInitializeResponse(response)).toEqual(response);
  });

  test.each([
    "transcriptDisplaySettings",
    "keybindingsSettings",
    "threadStartIdempotency",
    "threadForkIdempotency",
    "fileInput",
    "mutationStatusV1",
    "historyOutlineV1",
  ] as const)("accepts the %s capability as a boolean or rejects a non-boolean", (key) => {
    for (const value of [true, false]) {
      const response = {
        ...FAKE_INITIALIZE_RESULT,
        features: { ...FAKE_INITIALIZE_RESULT.features, [key]: value },
      };
      expect(decodeInitializeResponse(response)).toEqual(response);
    }
    expect(() =>
      decodeInitializeResponse({
        ...FAKE_INITIALIZE_RESULT,
        features: { ...FAKE_INITIALIZE_RESULT.features, [key]: "yes" },
      }),
    ).toThrow("invalid initialize response");
  });

  test("leaves historyOutlineV1 undefined when an older handshake omits it", () => {
    const decoded = decodeInitializeResponse(FAKE_INITIALIZE_RESULT);
    expect(decoded.features.historyOutlineV1).toBeUndefined();
    expect(decoded.features.historyOutlineV1).not.toBe(false);
  });

  // Additive wire changes need no version bump: a hub that advertises a feature
  // this build has never heard of must not fail the handshake. The decoder
  // ignores unknown feature keys (and preserves them) while staying strict
  // about the keys it does know.
  test("accepts and preserves an additive feature flag the client has never seen", () => {
    const response = {
      ...FAKE_INITIALIZE_RESULT,
      features: { ...FAKE_INITIALIZE_RESULT.features, someFutureFeature: true },
    };
    expect(decodeInitializeResponse(response)).toEqual(response);
  });

  test("still requires the known feature keys to be present", () => {
    const { tasks: _omitted, ...withoutTasks } = FAKE_INITIALIZE_RESULT.features;
    expect(() => decodeInitializeResponse({ ...FAKE_INITIALIZE_RESULT, features: withoutTasks })).toThrow(
      "invalid initialize response",
    );
  });

  // A newer hub may add fields to serverInfo or navigation: additive, so the
  // handshake goes on, and the fields the client knows stay strictly checked
  // (#3226). The top level stays exact (see the "extra top-level key" row of
  // the malformed initialize reply table).
  test("ignores a serverInfo or navigation field this client doesn't know", () => {
    const response = {
      ...FAKE_INITIALIZE_RESULT,
      serverInfo: { ...FAKE_INITIALIZE_RESULT.serverInfo, build: "2026.09.29" },
      navigation: { version: 1, generationId: "generation", sequence: 0, somethingLater: { shape: "any" } },
    };
    // Passed through untouched, as features' unknown flags are (#3218).
    expect(decodeInitializeResponse(response)).toEqual(response);
  });

  test.each([
    [
      "serverInfo.version missing",
      "serverInfo",
      { ...FAKE_INITIALIZE_RESULT, serverInfo: { name: "hub", build: "x" } },
    ],
    [
      "navigation.sequence missing",
      "navigation",
      { ...FAKE_INITIALIZE_RESULT, navigation: { version: 1, generationId: "generation", somethingLater: true } },
    ],
    [
      "navigation.readVersions malformed",
      "navigation.readVersions",
      {
        ...FAKE_INITIALIZE_RESULT,
        navigation: { version: 1, generationId: "generation", sequence: 0, readVersions: [0], somethingLater: true },
      },
    ],
  ])("still refuses %s beside an unknown field", (_case, field, value) => {
    expect(() => decodeInitializeResponse(value)).toThrow(`invalid initialize response at ${field}`);
  });

  test("accepts and preserves maximum safe navigation integers", () => {
    const response = {
      ...FAKE_INITIALIZE_RESULT,
      navigation: {
        version: Number.MAX_SAFE_INTEGER,
        generationId: "maximum-safe-navigation-generation",
        sequence: Number.MAX_SAFE_INTEGER,
      },
    };
    expect(decodeInitializeResponse(response)).toEqual(response);
  });

  test.each([
    ["serverInfo", "serverInfo", { ...FAKE_INITIALIZE_RESULT, serverInfo: { name: "hub" } }],
    ["protocolVersion", "protocolVersion", { ...FAKE_INITIALIZE_RESULT, protocolVersion: "" }],
    ["sourceId", "sourceId", { ...FAKE_INITIALIZE_RESULT, sourceId: "" }],
    [
      "features",
      "features",
      { ...FAKE_INITIALIZE_RESULT, features: { ...FAKE_INITIALIZE_RESULT.features, tasks: "yes" } },
    ],
    ["navigation", "navigation", { ...FAKE_INITIALIZE_RESULT, navigation: null }],
    [
      "navigation.readVersions",
      "navigation.readVersions",
      {
        ...FAKE_INITIALIZE_RESULT,
        navigation: { version: 1, generationId: "generation", sequence: 0, readVersions: [0] },
      },
    ],
    ["extra top-level key", "response", { ...FAKE_INITIALIZE_RESULT, bearerToken: "never" }],
    [
      "incomplete navigation",
      "navigation",
      { ...FAKE_INITIALIZE_RESULT, navigation: { version: 1, generationId: "generation" } },
    ],
    [
      "malformed navigation",
      "navigation",
      { ...FAKE_INITIALIZE_RESULT, navigation: { version: "1", generationId: "generation", sequence: 0 } },
    ],
  ])("reports malformed initialize reply %s without payload values", (_case, field, value) => {
    let error: unknown;
    try {
      decodeInitializeResponse(value);
    } catch (caught) {
      error = caught;
    }
    expect(error).toMatchObject({ field, name: "InitializeValidationError" });
    expect(error).toHaveProperty("message", `invalid initialize response at ${field}`);
  });
});
