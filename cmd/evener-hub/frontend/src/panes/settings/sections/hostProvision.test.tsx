import type {
  HostProvisionPlanResponse,
  HostProvisionRunParams,
  HostRequestParams,
  OperationRecord,
  ProvisionPlanItem,
  ProvisionReport,
} from "@evener/appwire-client";
import { RequestTimeoutError, WireError } from "@evener/appwire-client";
import { type FakeClient, gateSettlements } from "@evener/appwire-client/testing/fakeClient";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, test, vi } from "vitest";
import { resetConnectionStoreForTests } from "../../../stores/connection";
import { hostOpsStore, OPERATION_POLL_MS } from "../../../stores/hostOps";
import { hostsStore } from "../../../stores/hosts";
import { hostRow } from "../../../stores/hostsTestUtils";
import { connectReadyFakeClient } from "../../../testing/connectionTestUtils";
import { useTestDrivenFakeTimers } from "../../../testing/fakeTimers";
import { resetDisclosureStoreForTests } from "../../../widgets/disclosure/disclosureStore";
import { ProvisionDialog, type ProvisionDialogProps } from "./hostProvision";

function item(
  overrides: Partial<ProvisionPlanItem> & Pick<ProvisionPlanItem, "id" | "category" | "label">,
): ProvisionPlanItem {
  return { action: "add", defaultSelected: true, canSelect: true, ...overrides };
}

function plan(overrides: Partial<HostProvisionPlanResponse> = {}): HostProvisionPlanResponse {
  return {
    host: "beta",
    generation: 1,
    incarnationId: "inc-1",
    attached: true,
    remoteSupportsBundle: true,
    remoteHubVersion: "1.5.0",
    items: [],
    ...overrides,
  };
}

function report(overrides: Partial<ProvisionReport> = {}): ProvisionReport {
  return { added: 0, updated: 0, unchanged: 0, skipped: 0, failed: 0, actionNeeded: 0, ...overrides };
}

function seedOperation(overrides: Partial<OperationRecord> = {}): void {
  const record: OperationRecord = {
    id: "op-seeded",
    clientOperationId: "client-op-seeded",
    host: "beta",
    generation: 1,
    incarnationId: "inc-1",
    kind: "provision",
    state: "running",
    progress: [],
    createdAt: "2026-12-03T03:00:00Z",
    updatedAt: "2026-12-03T03:00:00Z",
    hostRemoved: false,
    ...overrides,
  };
  hostOpsStore.setState({
    operations: {
      beta: {
        id: record.id,
        clientOperationId: record.clientOperationId,
        kind: record.kind,
        state: record.state,
        host: record.host,
        generation: record.generation,
        incarnationId: record.incarnationId,
        progress: record.progress ?? [],
        fetched: true,
        ...(record.result === undefined ? {} : { result: record.result }),
        ...(record.provision === undefined ? {} : { provision: record.provision }),
      },
    },
  });
}

function renderDialog(overrides: Partial<ProvisionDialogProps> = {}) {
  const onDeployHost = overrides.onDeployHost ?? vi.fn();
  const onClose = overrides.onClose ?? vi.fn();
  const result = render(
    <ProvisionDialog
      row={overrides.row ?? hostRow({ name: "beta", attached: true })}
      onDeployHost={onDeployHost}
      onClose={onClose}
      {...overrides}
    />,
  );
  return { ...result, onDeployHost, onClose };
}

function stubRunAccepted(fake: FakeClient, id = "op-1"): void {
  fake.on("evener/host/provision/run", () => ({ id, clientOperationId: `client-${id}`, state: "pending" }));
}

function runCalls(fake: FakeClient): HostProvisionRunParams[] {
  return fake.calls
    .filter((call) => call.method === "evener/host/provision/run")
    .map((call) => call.params as HostProvisionRunParams);
}

function forwarded(fake: FakeClient, method: string): HostRequestParams[] {
  return fake.calls
    .filter((call) => call.method === "evener/host/request")
    .map((call) => call.params as HostRequestParams)
    .filter((params) => params.method === method);
}

const DEVICE_START = {
  provider: "oai-jrv",
  flowId: "flow-1",
  userCode: "CODE-1",
  verificationUrl: "https://verify.example/codex",
  intervalSeconds: 60,
};

beforeEach(() => {
  resetDisclosureStoreForTests();
  resetConnectionStoreForTests();
  hostsStore.getState().resetForTests();
  hostOpsStore.getState().resetForTests();
});

test.each([
  { label: "manual connect button", autoConnect: false },
  { label: "autoConnect on mount", autoConnect: true },
])("offline host attaches before planning ($label)", async ({ autoConnect }) => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [hostRow({ name: "beta", attached: false })] }));
  fake.on("evener/host/attach", () => ({ host: "beta", attached: true }));
  fake.on("evener/host/provision/plan", () => plan({ attached: autoConnect }));

  renderDialog({ row: hostRow({ name: "beta", attached: false }), autoConnect });

  if (!autoConnect) {
    await user.click(await screen.findByTestId("provision-connect"));
  }
  await waitFor(() => {
    const methods = fake.calls.map((call) => call.method);
    const attachIndex = methods.lastIndexOf("evener/host/attach");
    expect(attachIndex).toBeGreaterThanOrEqual(0);
    expect(methods.slice(attachIndex + 1)).toContain("evener/host/provision/plan");
  });
  if (autoConnect) {
    expect(fake.calls.find((call) => call.method === "evener/host/provision/plan")?.params).toEqual({ name: "beta" });
    expect(screen.queryByTestId("provision-connect")).toBeNull();
  }
});

test("a live plan renders all six sections, leaves opt-in items unchecked, and sends conflict overwrite", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/provision/plan", () =>
    plan({
      items: [
        item({ id: "provider:lunaroute", category: "providers", label: "lunaroute provider" }),
        item({
          id: "cred:vertex-arc",
          category: "credentials",
          label: "vertex credential",
          kind: "credential-json",
          defaultSelected: true,
        }),
        item({ id: "marketplace:bar", category: "plugins", label: "bar marketplace", defaultSelected: false }),
        item({ id: "agents-doc", category: "agentsDoc", label: "AGENTS.md" }),
        item({
          id: "launch:model",
          category: "launchDefaults",
          label: "model default",
          action: "conflict",
          defaultSelected: true,
          canOverwrite: true,
        }),
        item({ id: "mcp:github", category: "userFiles", label: "github mcp" }),
      ],
    }),
  );
  stubRunAccepted(fake);

  renderDialog();
  await screen.findByRole("dialog", { name: "Provision beta" });
  const renderedCategories = [...document.querySelectorAll('[data-testid^="provision-category-"]')].map((el) =>
    el.getAttribute("data-testid"),
  );
  expect(renderedCategories).toEqual([
    "provision-category-providers",
    "provision-category-credentials",
    "provision-category-plugins",
    "provision-category-agentsDoc",
    "provision-category-launchDefaults",
    "provision-category-userFiles",
  ]);

  expect(screen.getByRole("switch", { name: "vertex credential" }).getAttribute("aria-checked")).toBe("false");
  const conflictSwitch = screen.getByRole("switch", { name: "model default" });
  expect(conflictSwitch.getAttribute("aria-checked")).toBe("false");

  await user.click(conflictSwitch);
  expect(conflictSwitch.getAttribute("aria-checked")).toBe("true");

  await user.click(screen.getByTestId("provision-submit"));
  await waitFor(() => expect(runCalls(fake)).toHaveLength(1));
  const selections = runCalls(fake)[0]!.selections;
  expect(selections).toContainEqual({ id: "launch:model", overwrite: true });
  expect(selections.map((s) => s.id)).not.toContain("cred:vertex-arc");
});

test("dependency enforcement disables provider-dependent credentials, auto-selects marketplaces, and blocks conflicting dependencies", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/provision/plan", () =>
    plan({
      items: [
        item({ id: "provider:lunaroute", category: "providers", label: "lunaroute provider" }),
        item({
          id: "cred:lunaroute",
          category: "credentials",
          label: "lunaroute credential",
          dependsOn: ["provider:lunaroute"],
        }),
        item({ id: "marketplace:bar", category: "plugins", label: "bar marketplace", defaultSelected: false }),
        item({
          id: "plugin:foo@bar",
          category: "plugins",
          label: "foo plugin",
          defaultSelected: false,
          dependsOn: ["marketplace:bar"],
        }),
        item({
          id: "marketplace:conflict",
          category: "plugins",
          label: "conflict marketplace",
          action: "conflict",
          canOverwrite: true,
          defaultSelected: false,
        }),
        item({
          id: "plugin:c@conflict",
          category: "plugins",
          label: "conflict plugin",
          defaultSelected: true,
          dependsOn: ["marketplace:conflict"],
        }),
      ],
    }),
  );
  stubRunAccepted(fake, "op-2");

  renderDialog();
  const providerSwitch = await screen.findByRole("switch", { name: "lunaroute provider" });
  const credentialSwitch = screen.getByRole("switch", { name: "lunaroute credential" });
  const marketplaceSwitch = screen.getByRole("switch", { name: "bar marketplace" });
  const pluginSwitch = screen.getByRole("switch", { name: "foo plugin" });
  const conflictMkt = screen.getByRole("switch", { name: "conflict marketplace" });
  const conflictPlugin = screen.getByRole("switch", { name: "conflict plugin" });

  expect(credentialSwitch.getAttribute("aria-checked")).toBe("true");
  expect(conflictMkt.getAttribute("aria-checked")).toBe("false");
  expect((conflictPlugin as HTMLButtonElement).disabled).toBe(true);

  await user.click(providerSwitch);
  await waitFor(() => expect(credentialSwitch.getAttribute("aria-checked")).toBe("false"));
  expect((credentialSwitch as HTMLButtonElement).disabled).toBe(true);

  await user.click(pluginSwitch);
  await waitFor(() => expect(marketplaceSwitch.getAttribute("aria-checked")).toBe("true"));
  await user.click(marketplaceSwitch);
  await waitFor(() => expect(pluginSwitch.getAttribute("aria-checked")).toBe("false"));
  expect((pluginSwitch as HTMLButtonElement).disabled).toBe(false);
  await user.click(pluginSwitch);
  await waitFor(() => expect(marketplaceSwitch.getAttribute("aria-checked")).toBe("true"));

  await user.click(conflictMkt);
  await waitFor(() => expect((conflictPlugin as HTMLButtonElement).disabled).toBe(false));
  expect(conflictPlugin.getAttribute("aria-checked")).toBe("true");

  await user.click(screen.getByTestId("provision-submit"));
  await waitFor(() => expect(runCalls(fake)).toHaveLength(1));
  expect(runCalls(fake)[0]!.selections).toEqual([
    { id: "marketplace:bar" },
    { id: "plugin:foo@bar" },
    { id: "marketplace:conflict", overwrite: true },
    { id: "plugin:c@conflict" },
  ]);
});

test("an older remote hub hides empty categories and submit while offering deploy", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/provision/plan", () =>
    plan({
      remoteSupportsBundle: false,
      remoteHubVersion: "0.14.2",
      items: [],
      warnings: ["host requires upgrade"],
    }),
  );

  const { onDeployHost } = renderDialog();
  const upgrade = await screen.findByTestId("provision-upgrade");
  expect(document.querySelectorAll('[data-testid^="provision-category-"]')).toHaveLength(0);
  expect(screen.queryByTestId("provision-submit")).toBeNull();
  expect(screen.getByTestId("provision-reinspect")).toBeTruthy();

  await user.click(upgrade);
  expect(onDeployHost).toHaveBeenCalledTimes(1);
});

test("the operation view renders live progress, never polls on its own, and plans afresh for stale incarnations", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const fake = connectReadyFakeClient();
    fake.on("evener/host/operations", () => ({ operations: [] }));
    seedOperation({
      state: "running",
      progress: [
        { ts: "2026-12-03T03:00:00Z", message: "Providers added" },
        { ts: "2026-12-03T03:00:01Z", message: "Credentials added" },
      ],
    });

    const { unmount } = renderDialog({ initialView: "operation" });
    expect(await screen.findByText("Providers added")).toBeTruthy();
    expect(screen.getByText("Credentials added")).toBeTruthy();
    expect(screen.getByRole("status")).toBeTruthy();
    expect(fake.calls.some((call) => call.method === "evener/host/provision/plan")).toBe(false);

    const pollsBefore = fake.calls.filter((call) => call.method === "evener/host/operations").length;
    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS * 3));
    expect(fake.calls.filter((call) => call.method === "evener/host/operations")).toHaveLength(pollsBefore);
    unmount();

    // A record from a prior incarnation triggers a fresh plan instead of rendering stale work.
    fake.on("evener/host/provision/plan", () =>
      plan({ items: [item({ id: "provider:lunaroute", category: "providers", label: "lunaroute provider" })] }),
    );
    seedOperation({ generation: 1, incarnationId: "inc-old", state: "complete" });
    renderDialog({
      row: hostRow({ name: "beta", attached: true, generation: 1, incarnationId: "inc-1" }),
      initialView: "operation",
    });
    await waitFor(() => expect(fake.calls.some((call) => call.method === "evener/host/provision/plan")).toBe(true));
    expect(await screen.findByTestId("provision-category-providers")).toBeTruthy();
  } finally {
    vi.useRealTimers();
  }
});

test("a terminal report lists outcomes, signs in on host, retries only failed items, and keeps conflicts opt-in", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/request", (params) =>
    params.method === "evener/auth/device/start" ? DEVICE_START : { state: "pending" },
  );
  const planResponses = [
    plan({
      items: [
        item({ id: "provider:lunaroute", category: "providers", label: "lunaroute provider" }),
        item({ id: "plugin:foo@bar", category: "plugins", label: "foo plugin" }),
      ],
    }),
    plan({
      items: [
        item({
          id: "plugin:foo@bar",
          category: "plugins",
          label: "foo plugin",
          action: "conflict",
          canOverwrite: true,
          defaultSelected: true,
        }),
      ],
    }),
  ];
  fake.on("evener/host/provision/plan", () => planResponses.shift()!);
  stubRunAccepted(fake);
  seedOperation({
    state: "complete",
    result: { ok: false, message: "1 item failed" },
    provision: report({
      added: 1,
      failed: 1,
      actionNeeded: 1,
      items: [
        {
          id: "plugin:foo@bar",
          category: "plugins",
          label: "foo plugin",
          action: "failed",
          reason: "git clone timed out",
        },
        {
          id: "cred:oai-jrv",
          category: "credentials",
          label: "oai-jrv",
          action: "action-needed",
          instanceName: "oai-jrv",
          reason: "Sign in on the host",
        },
      ],
    }),
  });

  const { unmount } = renderDialog({ initialView: "operation" });
  const failedRow = await screen.findByTestId("provision-report-item-plugin:foo@bar");
  expect(within(failedRow).getByText("git clone timed out")).toBeTruthy();

  await user.click(screen.getByRole("button", { name: "Sign in on oai-jrv" }));
  await waitFor(() =>
    expect(forwarded(fake, "evener/auth/device/start")).toEqual([
      { host: "beta", method: "evener/auth/device/start", params: { provider: "oai-jrv" } },
    ]),
  );
  const signInDialog = await screen.findByRole("dialog", { name: "Sign in to oai-jrv on beta" });
  await user.click(within(signInDialog).getByRole("button", { name: "Cancel" }));
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "Sign in to oai-jrv on beta" })).toBeNull());

  await user.click(screen.getByTestId("provision-retry-failed"));
  const failedSwitch = await screen.findByRole("switch", { name: "foo plugin" });
  await waitFor(() => expect(failedSwitch.getAttribute("aria-checked")).toBe("true"));
  expect(screen.getByRole("switch", { name: "lunaroute provider" }).getAttribute("aria-checked")).toBe("false");
  await user.click(screen.getByTestId("provision-submit"));
  await waitFor(() => expect(runCalls(fake)).toHaveLength(1));
  expect(runCalls(fake)[0]!.selections).toEqual([{ id: "plugin:foo@bar" }]);
  unmount();

  // Retrying a re-planned conflicting item leaves it unchecked until opted in.
  hostOpsStore.getState().resetForTests();
  seedOperation({
    state: "failed",
    provision: report({
      failed: 1,
      items: [{ id: "plugin:foo@bar", category: "plugins", label: "foo plugin", action: "failed" }],
    }),
  });
  renderDialog({ initialView: "operation" });
  await user.click(await screen.findByTestId("provision-retry-failed"));
  const conflictSwitch = await screen.findByRole("switch", { name: "foo plugin" });
  expect(conflictSwitch.getAttribute("aria-checked")).toBe("false");
  await user.click(conflictSwitch);
  await user.click(screen.getByTestId("provision-submit"));
  await waitFor(() => expect(runCalls(fake)).toHaveLength(2));
  expect(runCalls(fake)[1]!.selections).toEqual([{ id: "plugin:foo@bar", overwrite: true }]);
});

test("Re-inspect is disabled while submitting or connecting", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/provision/plan", () =>
    plan({ items: [item({ id: "provider:lunaroute", category: "providers", label: "lunaroute provider" })] }),
  );
  const runs = gateSettlements(fake, "evener/host/provision/run");

  const { unmount } = renderDialog();
  await screen.findByRole("switch", { name: "lunaroute provider" });
  await user.click(screen.getByTestId("provision-submit"));
  await waitFor(() => expect(runs).toHaveLength(1));
  expect((screen.getByTestId("provision-reinspect") as HTMLButtonElement).disabled).toBe(true);
  await act(async () => {
    runs[0]!.resolve({ id: "op-1", clientOperationId: "client-op-1", state: "pending" });
  });
  unmount();

  hostOpsStore.getState().resetForTests();
  fake.on("evener/host/list", () => ({ hosts: [hostRow({ name: "beta", attached: false })] }));
  const attaches = gateSettlements(fake, "evener/host/attach");
  fake.on("evener/host/provision/plan", () => plan({ attached: false }));
  renderDialog({ row: hostRow({ name: "beta", attached: false }) });
  await user.click(await screen.findByTestId("provision-connect"));
  await waitFor(() => expect(attaches).toHaveLength(1));
  expect(hostOpsStore.getState().provisionPlans.beta?.phase).toBe("connecting");
  expect((screen.getByTestId("provision-reinspect") as HTMLButtonElement).disabled).toBe(true);
  await act(async () => {
    attaches[0]!.resolve({ host: "beta", attached: true });
  });
});

test("action-needed sign-in rows travel with selected providers and offer inline sign-in when ready on host", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/request", (params) =>
    params.method === "evener/auth/device/start" ? DEVICE_START : { state: "pending" },
  );
  fake.on("evener/host/provision/plan", () =>
    plan({
      items: [
        item({ id: "provider:oai-jrv", category: "providers", label: "oai-jrv provider" }),
        item({
          id: "cred:oai-jrv",
          category: "credentials",
          label: "oai-jrv credential",
          action: "action-needed",
          canSelect: false,
          defaultSelected: false,
          instanceName: "oai-jrv",
          dependsOn: ["provider:oai-jrv"],
        }),
      ],
    }),
  );
  stubRunAccepted(fake);

  const { unmount } = renderDialog();
  const provider = await screen.findByRole("switch", { name: "oai-jrv provider" });
  await user.click(provider);
  expect((screen.getByTestId("provision-submit") as HTMLButtonElement).disabled).toBe(true);
  await user.click(provider);
  expect((screen.getByTestId("provision-submit") as HTMLButtonElement).disabled).toBe(false);
  await user.click(screen.getByTestId("provision-submit"));
  await waitFor(() => expect(runCalls(fake)).toHaveLength(1));
  expect(runCalls(fake)[0]!.selections).toEqual([{ id: "provider:oai-jrv" }, { id: "cred:oai-jrv" }]);
  unmount();

  hostOpsStore.getState().resetForTests();
  fake.on("evener/host/provision/plan", () =>
    plan({
      items: [
        item({
          id: "cred:oai-jrv",
          category: "credentials",
          label: "oai-jrv credential",
          action: "action-needed",
          canSelect: false,
          defaultSelected: false,
          instanceName: "oai-jrv",
        }),
      ],
    }),
  );
  renderDialog();
  await user.click(await screen.findByRole("button", { name: "Sign in on oai-jrv" }));
  await waitFor(() =>
    expect(forwarded(fake, "evener/auth/device/start")).toEqual([
      { host: "beta", method: "evener/auth/device/start", params: { provider: "oai-jrv" } },
    ]),
  );
  expect(await screen.findByRole("dialog", { name: "Sign in to oai-jrv on beta" })).toBeTruthy();
});

test("provision progress updates never cancel and reschedule the open sign-in poll", async () => {
  useTestDrivenFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval"] });
  try {
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    const fake = connectReadyFakeClient();
    fake.on("evener/host/request", (params) =>
      params.method === "evener/auth/device/start" ? { ...DEVICE_START, intervalSeconds: 5 } : { state: "pending" },
    );
    seedOperation({
      state: "running",
      provision: report({
        actionNeeded: 1,
        items: [
          {
            id: "cred:oai-jrv",
            category: "credentials",
            label: "oai-jrv",
            action: "action-needed",
            instanceName: "oai-jrv",
          },
        ],
      }),
    });

    renderDialog({ initialView: "operation" });
    await user.click(await screen.findByRole("button", { name: "Sign in on oai-jrv" }));
    await screen.findByRole("dialog", { name: "Sign in to oai-jrv on beta" });

    for (let second = 1; second <= 6; second += 1) {
      await act(async () => {
        hostOpsStore.setState((state) => {
          const held = state.operations.beta;
          if (held === undefined) return state;
          return {
            operations: {
              ...state.operations,
              beta: { ...held, progress: [...held.progress, { ts: `t${second}`, message: `progress ${second}` }] },
            },
          };
        });
        vi.advanceTimersByTime(1000);
      });
    }
    expect(forwarded(fake, "evener/auth/device/poll").length).toBeGreaterThanOrEqual(1);
  } finally {
    vi.useRealTimers();
  }
});

test("inspection warnings and action chips render while unchanged stays disabled and healthy items stay submittable", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/provision/plan", () =>
    plan({
      warnings: ["mcp.json: invalid character '}'"],
      items: [
        item({
          id: "provider:lunaroute",
          category: "providers",
          label: "lunaroute provider",
          action: "unchanged",
          defaultSelected: false,
          canSelect: false,
        }),
        item({ id: "plugin:new", category: "plugins", label: "new plugin", action: "add" }),
        item({
          id: "agents-doc",
          category: "agentsDoc",
          label: "AGENTS.md",
          action: "conflict",
          canOverwrite: true,
          defaultSelected: false,
        }),
      ],
    }),
  );
  stubRunAccepted(fake);

  renderDialog();
  const warnings = await screen.findByTestId("provision-warnings");
  expect(warnings.textContent).toContain("mcp.json: invalid character '}'");

  const unchangedRow = screen.getByTestId("provision-plan-item-provider:lunaroute");
  expect(within(unchangedRow).getByText("unchanged").getAttribute("data-kind")).toBe("provision-action");
  expect((within(unchangedRow).getByRole("switch") as HTMLButtonElement).disabled).toBe(true);

  expect(within(screen.getByTestId("provision-plan-item-plugin:new")).getByText("add").getAttribute("data-kind")).toBe(
    "provision-action",
  );
  const conflictRow = screen.getByTestId("provision-plan-item-agents-doc");
  expect(within(conflictRow).getByText("conflict").getAttribute("data-kind")).toBe("provision-action");
  const conflictSwitch = within(conflictRow).getByRole("switch");
  expect(conflictSwitch.getAttribute("aria-checked")).toBe("false");
  await user.click(conflictSwitch);
  expect(conflictSwitch.getAttribute("aria-checked")).toBe("true");

  await user.click(screen.getByTestId("provision-submit"));
  await waitFor(() => expect(runCalls(fake)).toHaveLength(1));
  expect(runCalls(fake)[0]!.selections).toEqual([{ id: "plugin:new" }, { id: "agents-doc", overwrite: true }]);
});

test("Retry failed waits for settlement, preserves refused retry plans, and retains retry IDs across offline reconnect", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/operations", () => ({ operations: [] }));
  seedOperation({
    state: "running",
    provision: report({
      failed: 1,
      items: [{ id: "plugin:foo@bar", category: "plugins", label: "foo plugin", action: "failed" }],
    }),
  });

  const { unmount } = renderDialog({ initialView: "operation" });
  await screen.findByRole("dialog", { name: "Provision beta" });
  expect(screen.queryByTestId("provision-retry-failed")).toBeNull();

  act(() =>
    seedOperation({
      state: "failed",
      provision: report({
        failed: 1,
        items: [{ id: "plugin:foo@bar", category: "plugins", label: "foo plugin", action: "failed" }],
      }),
    }),
  );
  expect(await screen.findByTestId("provision-retry-failed")).toBeTruthy();

  fake.on("evener/host/provision/plan", () =>
    plan({ items: [item({ id: "plugin:foo@bar", category: "plugins", label: "foo plugin" })] }),
  );
  fake.on("evener/host/provision/run", () => {
    throw new WireError('host "beta": another provision is running', -32013, {
      evenerErrorInfo: "host-busy-operation",
      operationId: "op-other",
    });
  });
  await user.click(screen.getByTestId("provision-retry-failed"));
  await screen.findByRole("switch", { name: "foo plugin" });
  await user.click(screen.getByTestId("provision-submit"));
  await waitFor(() => expect(runCalls(fake)).toHaveLength(1));
  expect(screen.getByRole("switch", { name: "foo plugin" })).toBeTruthy();
  expect(screen.queryByTestId("provision-report-item-plugin:foo@bar")).toBeNull();
  expect(await screen.findByRole("alert")).toBeTruthy();
  unmount();

  // Retrying failed items on an offline host preserves retry IDs through connect + re-plan.
  hostOpsStore.getState().resetForTests();
  fake.on("evener/host/list", () => ({ hosts: [hostRow({ name: "beta", attached: false })] }));
  fake.on("evener/host/attach", () => ({ host: "beta", attached: true }));
  const responses = [
    plan({ attached: false, items: [] }),
    plan({
      items: [
        item({ id: "provider:lunaroute", category: "providers", label: "lunaroute provider" }),
        item({ id: "plugin:foo@bar", category: "plugins", label: "foo plugin" }),
        item({
          id: "agents-doc",
          category: "agentsDoc",
          label: "AGENTS.md",
          action: "conflict",
          canOverwrite: true,
          defaultSelected: false,
        }),
      ],
    }),
  ];
  fake.on("evener/host/provision/plan", () => responses.shift()!);
  stubRunAccepted(fake);
  seedOperation({
    state: "failed",
    provision: report({
      failed: 1,
      items: [
        { id: "plugin:foo@bar", category: "plugins", label: "foo plugin", action: "failed" },
        { id: "provider:lunaroute", category: "providers", label: "lunaroute provider", action: "added" },
      ],
    }),
  });
  renderDialog({ initialView: "operation" });
  await user.click(await screen.findByTestId("provision-retry-failed"));
  await user.click(await screen.findByTestId("provision-connect"));
  expect((await screen.findByRole("switch", { name: "foo plugin" })).getAttribute("aria-checked")).toBe("true");
  expect(screen.getByRole("switch", { name: "lunaroute provider" }).getAttribute("aria-checked")).toBe("false");
  expect(screen.getByRole("switch", { name: "AGENTS.md" }).getAttribute("aria-checked")).toBe("false");
  await user.click(screen.getByTestId("provision-submit"));
  await waitFor(() => expect(runCalls(fake)).toHaveLength(2));
  expect(runCalls(fake)[1]!.selections).toEqual([{ id: "plugin:foo@bar" }]);
});

test("lost admission and acknowledged runs report only when tracked operation matches row and client operation ID", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/provision/plan", () =>
    plan({ items: [item({ id: "provider:lunaroute", category: "providers", label: "lunaroute provider" })] }),
  );
  const runs = gateSettlements(fake, "evener/host/provision/run");

  const { unmount } = renderDialog();
  await user.click(await screen.findByTestId("provision-submit"));
  await waitFor(() => expect(runs).toHaveLength(1));
  await act(async () => {
    runs[0]!.reject(new RequestTimeoutError("admission reply lost"));
  });

  const planned = hostOpsStore.getState().provisionPlans.beta;
  const pendingId = planned?.phase === "planned" ? planned.pendingOperationId : undefined;
  expect(pendingId).toBeTruthy();

  // Another client operation ID leaves the plan and refusal visible.
  act(() =>
    seedOperation({
      clientOperationId: "client-op-other",
      state: "running",
      progress: [{ ts: "2026-12-03T03:00:05Z", message: "Someone else's run" }],
    }),
  );
  expect(await screen.findByTestId("provision-submit")).toBeTruthy();
  expect(screen.queryByText("Someone else's run")).toBeNull();
  expect(await screen.findByRole("alert")).toBeTruthy();

  // Matching client operation ID switches to the recovered run.
  act(() =>
    seedOperation({
      clientOperationId: pendingId!,
      state: "running",
      progress: [{ ts: "2026-12-03T03:00:05Z", message: "Recovered progress" }],
    }),
  );
  expect(await screen.findByText("Recovered progress")).toBeTruthy();
  expect(screen.queryByTestId("provision-submit")).toBeNull();
  unmount();

  // An acknowledged run suppresses reporting when incarnation or clientOperationId drifts.
  hostOpsStore.getState().resetForTests();
  const runs2 = gateSettlements(fake, "evener/host/provision/run");
  renderDialog();
  await user.click(await screen.findByTestId("provision-submit"));
  await waitFor(() => expect(runs2).toHaveLength(1));
  const submitted = runCalls(fake).at(-1)!;
  await act(async () => {
    runs2[0]!.resolve({ id: "op-1", clientOperationId: submitted.operationId, state: "running" });
  });
  expect(screen.queryByTestId("provision-submit")).toBeNull();

  act(() => seedOperation({ id: "op-1", clientOperationId: submitted.operationId, incarnationId: "inc-other" }));
  expect(screen.getByTestId("provision-submit")).toBeTruthy();

  act(() => seedOperation({ id: "op-1", clientOperationId: "client-op-other" }));
  expect(screen.getByTestId("provision-submit")).toBeTruthy();
});
