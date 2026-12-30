// InstanceSheet.test.tsx builds its InstanceEntry values by hand. This
// file is the other half: the sheet's affordances are keyed on literal
// authModes and activeSource values (spec §11.3), and every instance here is
// one the hub actually sent — cmd/evener-hub's
// TestAuthWireFixturesMatchTheHubHandler drives the real
// evener/instance/list handler and re-verifies the corpus on every run.

import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { hubInstance } from "@evener/appwire-client/testing/hubWireFixtures";
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { connectionStore, resetConnectionStoreForTests } from "../../../../stores/connection";
import { credentialsStore, resetCredentialsStoreForTests } from "../../../../stores/credentials";
import { InstanceSheet } from "./InstanceSheet";

function renderHubInstance(name: string) {
  credentialsStore.setState({ instances: [hubInstance(name)] });
  render(
    <InstanceSheet
      name={name}
      onClose={vi.fn()}
      onTestCredentials={vi.fn()}
      onSetApiKey={vi.fn()}
      onSetCredentialJson={vi.fn()}
      onOAuthStart={vi.fn()}
      onRenamed={vi.fn()}
      onClear={vi.fn()}
      onClearStoredKey={vi.fn()}
      onRemove={vi.fn()}
      onSetDefault={vi.fn()}
      onToggleModel={vi.fn()}
      onRefreshModels={vi.fn()}
    />,
  );
}

beforeEach(() => {
  resetConnectionStoreForTests();
  resetCredentialsStoreForTests();
  connectionStore.getState().connect(new FakeClient("ready"));
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("the sheet's affordances follow the hub's own answers", () => {
  test.each([
    // name, key action, OAuth action, Clear
    ["openai", true, false, false],
    ["openai-codex", false, true, true],
    ["anthropic", true, false, true],
    ["vertexish", false, false, false],
    // gateway is auth = "none": nothing to set, nothing to clear.
    ["gateway", false, false, false],
    // headered is an optional-bearer gateway, so a key is still offered.
    ["headered", true, false, false],
    ["unkeyed", true, false, false],
  ] as const)("%s", (name, wantKey, wantOAuth, wantClear) => {
    renderHubInstance(name);
    expect(screen.queryByRole("button", { name: /(set|replace) key/i }) !== null).toBe(wantKey);
    expect(screen.queryByRole("button", { name: /(sign in|refresh oauth)/i }) !== null).toBe(wantOAuth);
    expect(screen.queryByRole("button", { name: /^clear/i }) !== null).toBe(wantClear);
  });

  test("the key button says Replace only when the hub reports a stored file key", () => {
    renderHubInstance("anthropic"); // activeSource "store", hasStoredFile true
    expect(screen.getByRole("button", { name: /replace key/i })).toBeTruthy();
    cleanup();
    renderHubInstance("unkeyed"); // nothing stored
    expect(screen.getByRole("button", { name: /set key/i })).toBeTruthy();
  });
});
