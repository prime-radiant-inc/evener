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
import { ProvisionDialog } from "./hostProvision";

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

test("an offline host's Connect action attaches before it plans", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [hostRow({ name: "beta", attached: false })] }));
  fake.on("evener/host/attach", () => ({ host: "beta", attached: true }));
  fake.on("evener/host/provision/plan", () => plan({ attached: false }));

  render(<ProvisionDialog row={hostRow({ name: "beta", attached: false })} onDeployHost={vi.fn()} onClose={vi.fn()} />);

  await user.click(await screen.findByTestId("provision-connect"));

  await waitFor(() => {
    const methods = fake.calls.map((call) => call.method);
    const attachIndex = methods.lastIndexOf("evener/host/attach");
    expect(attachIndex).toBeGreaterThanOrEqual(0);
    expect(methods.slice(attachIndex + 1)).toContain("evener/host/provision/plan");
  });
});

test("autoConnect attaches and plans immediately on mount", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [hostRow({ name: "beta", attached: false })] }));
  fake.on("evener/host/attach", () => ({ host: "beta", attached: true }));
  fake.on("evener/host/provision/plan", () => plan());

  render(
    <ProvisionDialog
      row={hostRow({ name: "beta", attached: false })}
      autoConnect
      onDeployHost={vi.fn()}
      onClose={vi.fn()}
    />,
  );

  await waitFor(() => {
    const methods = fake.calls.map((call) => call.method);
    const attachIndex = methods.indexOf("evener/host/attach");
    expect(attachIndex).toBeGreaterThanOrEqual(0);
    expect(methods.indexOf("evener/host/provision/plan")).toBeGreaterThan(attachIndex);
  });
  expect(fake.calls.find((call) => call.method === "evener/host/provision/plan")?.params).toEqual({
    name: "beta",
  });
  expect(screen.queryByTestId("provision-connect")).toBeNull();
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
        item({
          id: "marketplace:bar",
          category: "plugins",
          label: "bar marketplace",
          defaultSelected: false,
        }),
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
  fake.on("evener/host/provision/run", () => ({
    id: "op-1",
    clientOperationId: "client-op-1",
    state: "pending",
  }));

  render(<ProvisionDialog row={hostRow({ name: "beta", attached: true })} onDeployHost={vi.fn()} onClose={vi.fn()} />);

  await screen.findByRole("dialog", { name: "Provision beta" });
  const renderedCategories = [...document.querySelectorAll('[data-testid^="provision-category-"]')].map((element) =>
    element.getAttribute("data-testid"),
  );
  expect(renderedCategories).toEqual([
    "provision-category-providers",
    "provision-category-credentials",
    "provision-category-plugins",
    "provision-category-agentsDoc",
    "provision-category-launchDefaults",
    "provision-category-userFiles",
  ]);

  const jsonSwitch = screen.getByRole("switch", { name: "vertex credential" });
  expect(jsonSwitch.getAttribute("aria-checked")).toBe("false");
  const conflictSwitch = screen.getByRole("switch", { name: "model default" });
  expect(conflictSwitch.getAttribute("aria-checked")).toBe("false");

  await user.click(conflictSwitch);
  expect(conflictSwitch.getAttribute("aria-checked")).toBe("true");

  await user.click(screen.getByTestId("provision-submit"));
  await waitFor(() => expect(runCalls(fake)).toHaveLength(1));
  const selections = runCalls(fake)[0]!.selections;
  expect(selections).toContainEqual({ id: "launch:model", overwrite: true });
  expect(selections.map((selection) => selection.id)).not.toContain("cred:vertex-arc");
});

test("dependency enforcement disables a provider-dependent credential and auto-selects a marketplace", async () => {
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
        item({
          id: "marketplace:bar",
          category: "plugins",
          label: "bar marketplace",
          defaultSelected: false,
        }),
        item({
          id: "plugin:foo@bar",
          category: "plugins",
          label: "foo plugin",
          defaultSelected: false,
          dependsOn: ["marketplace:bar"],
        }),
      ],
    }),
  );
  fake.on("evener/host/provision/run", () => ({
    id: "op-2",
    clientOperationId: "client-op-2",
    state: "pending",
  }));

  render(<ProvisionDialog row={hostRow({ name: "beta", attached: true })} onDeployHost={vi.fn()} onClose={vi.fn()} />);

  const providerSwitch = await screen.findByRole("switch", { name: "lunaroute provider" });
  const credentialSwitch = screen.getByRole("switch", { name: "lunaroute credential" });
  const marketplaceSwitch = screen.getByRole("switch", { name: "bar marketplace" });
  const pluginSwitch = screen.getByRole("switch", { name: "foo plugin" });
  expect(credentialSwitch.getAttribute("aria-checked")).toBe("true");

  await user.click(providerSwitch);
  await waitFor(() => expect(credentialSwitch.getAttribute("aria-checked")).toBe("false"));
  expect((credentialSwitch as HTMLButtonElement).disabled).toBe(true);

  await user.click(pluginSwitch);
  await waitFor(() => expect(pluginSwitch.getAttribute("aria-checked")).toBe("true"));
  expect(marketplaceSwitch.getAttribute("aria-checked")).toBe("true");

  await user.click(marketplaceSwitch);
  await waitFor(() => expect(pluginSwitch.getAttribute("aria-checked")).toBe("false"));
  expect((pluginSwitch as HTMLButtonElement).disabled).toBe(false);

  await user.click(pluginSwitch);
  await waitFor(() => expect(marketplaceSwitch.getAttribute("aria-checked")).toBe("true"));

  await user.click(screen.getByTestId("provision-submit"));
  await waitFor(() => expect(runCalls(fake)).toHaveLength(1));
  expect(runCalls(fake)[0]!.selections.map((selection) => selection.id)).toEqual(["marketplace:bar", "plugin:foo@bar"]);
});

test("an older remote hub offers a deploy action", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/provision/plan", () =>
    plan({
      remoteSupportsBundle: false,
      remoteHubVersion: "0.14.2",
      items: [
        item({
          id: "provider:lunaroute",
          category: "providers",
          label: "lunaroute provider",
          action: "requires-upgrade",
          canSelect: false,
          defaultSelected: false,
        }),
      ],
    }),
  );
  const onDeployHost = vi.fn();

  render(
    <ProvisionDialog row={hostRow({ name: "beta", attached: true })} onDeployHost={onDeployHost} onClose={vi.fn()} />,
  );

  await user.click(await screen.findByTestId("provision-upgrade"));
  expect(onDeployHost).toHaveBeenCalledTimes(1);
});

test("the operation view renders live progress and a loader while the durable run is active", async () => {
  const fake = connectReadyFakeClient();
  const record: OperationRecord = {
    id: "op-running",
    clientOperationId: "client-op-running",
    host: "beta",
    generation: 1,
    incarnationId: "inc-1",
    kind: "provision",
    state: "running",
    progress: [
      { ts: "2026-12-03T03:00:00Z", message: "Providers added" },
      { ts: "2026-12-03T03:00:01Z", message: "Credentials added" },
    ],
    createdAt: "2026-12-03T03:00:00Z",
    updatedAt: "2026-12-03T03:00:01Z",
    hostRemoved: false,
  };
  fake.on("evener/host/operations", () => ({ operations: [record] }));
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
      },
    },
  });

  render(
    <ProvisionDialog
      row={hostRow({ name: "beta", attached: true })}
      initialView="operation"
      onDeployHost={vi.fn()}
      onClose={vi.fn()}
    />,
  );

  expect(await screen.findByText("Providers added")).toBeTruthy();
  expect(screen.getByText("Credentials added")).toBeTruthy();
  expect(screen.getByRole("status")).toBeTruthy();
  expect(fake.calls.some((call) => call.method === "evener/host/provision/plan")).toBe(false);
});

test("a terminal report lists outcomes, signs in on the host, and retries only failed items", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/request", (params) => {
    if (params.method === "evener/auth/device/start") return DEVICE_START;
    return { state: "pending" };
  });
  fake.on("evener/host/provision/plan", () =>
    plan({
      items: [
        item({ id: "provider:lunaroute", category: "providers", label: "lunaroute provider" }),
        item({ id: "plugin:foo@bar", category: "plugins", label: "foo plugin" }),
      ],
    }),
  );
  const provision = report({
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
  });
  hostOpsStore.setState({
    operations: {
      beta: {
        id: "op-report",
        clientOperationId: "client-op-report",
        kind: "provision",
        state: "complete",
        progress: [],
        fetched: true,
        result: { ok: false, message: "1 item failed" },
        provision,
      },
    },
  });

  render(
    <ProvisionDialog
      row={hostRow({ name: "beta", attached: true })}
      initialView="operation"
      onDeployHost={vi.fn()}
      onClose={vi.fn()}
    />,
  );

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
});

test("Re-inspect is disabled while a provision run is submitting", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/provision/plan", () =>
    plan({ items: [item({ id: "provider:lunaroute", category: "providers", label: "lunaroute provider" })] }),
  );
  const runs = gateSettlements(fake, "evener/host/provision/run");

  render(<ProvisionDialog row={hostRow({ name: "beta", attached: true })} onDeployHost={vi.fn()} onClose={vi.fn()} />);

  await screen.findByRole("switch", { name: "lunaroute provider" });
  await user.click(screen.getByTestId("provision-submit"));
  await waitFor(() => expect(runs).toHaveLength(1));
  expect((screen.getByTestId("provision-reinspect") as HTMLButtonElement).disabled).toBe(true);

  await act(async () => {
    runs[0]!.resolve({ id: "op-1", clientOperationId: "client-op-1", state: "pending" });
  });
});

test("Re-inspect is disabled while an offline host is connecting", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [hostRow({ name: "beta", attached: false })] }));
  const attaches = gateSettlements(fake, "evener/host/attach");
  fake.on("evener/host/provision/plan", () => plan({ attached: false }));

  render(<ProvisionDialog row={hostRow({ name: "beta", attached: false })} onDeployHost={vi.fn()} onClose={vi.fn()} />);

  await user.click(await screen.findByTestId("provision-connect"));
  await waitFor(() => expect(attaches).toHaveLength(1));
  expect(hostOpsStore.getState().provisionPlans.beta?.phase).toBe("connecting");
  expect((screen.getByTestId("provision-reinspect") as HTMLButtonElement).disabled).toBe(true);

  await act(async () => {
    attaches[0]!.resolve({ host: "beta", attached: true });
  });
});

test("the operation view plans afresh when no current-incarnation provision operation is tracked", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/host/provision/plan", () =>
    plan({ items: [item({ id: "provider:lunaroute", category: "providers", label: "lunaroute provider" })] }),
  );
  // A record from a prior incarnation is not this row's work: the dialog plans
  // the host instead of rendering that record or hanging on a loader.
  seedOperation({ generation: 1, incarnationId: "inc-old", state: "complete" });

  render(
    <ProvisionDialog
      row={hostRow({ name: "beta", attached: true, generation: 1, incarnationId: "inc-1" })}
      initialView="operation"
      onDeployHost={vi.fn()}
      onClose={vi.fn()}
    />,
  );

  await waitFor(() => expect(fake.calls.some((call) => call.method === "evener/host/provision/plan")).toBe(true));
  expect(await screen.findByTestId("provision-category-providers")).toBeTruthy();
  expect(fake.calls.some((call) => call.method === "evener/host/operations")).toBe(false);
  expect(screen.queryByTestId("provision-operation-missing")).toBeNull();
});

test("a conflicting marketplace dependency stays unchecked until the operator selects it", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/provision/plan", () =>
    plan({
      items: [
        item({
          id: "marketplace:m",
          category: "plugins",
          label: "m marketplace",
          action: "conflict",
          canOverwrite: true,
          defaultSelected: false,
        }),
        item({
          id: "plugin:p@m",
          category: "plugins",
          label: "p plugin",
          defaultSelected: true,
          dependsOn: ["marketplace:m"],
        }),
      ],
    }),
  );
  fake.on("evener/host/provision/run", () => ({
    id: "op-1",
    clientOperationId: "client-op-1",
    state: "pending",
  }));

  render(<ProvisionDialog row={hostRow({ name: "beta", attached: true })} onDeployHost={vi.fn()} onClose={vi.fn()} />);

  const marketplace = await screen.findByRole("switch", { name: "m marketplace" });
  const plugin = screen.getByRole("switch", { name: "p plugin" });
  expect(marketplace.getAttribute("aria-checked")).toBe("false");
  expect((plugin as HTMLButtonElement).disabled).toBe(true);

  await user.click(marketplace);
  await waitFor(() => expect((plugin as HTMLButtonElement).disabled).toBe(false));
  expect(plugin.getAttribute("aria-checked")).toBe("true");

  await user.click(screen.getByTestId("provision-submit"));
  await waitFor(() => expect(runCalls(fake)).toHaveLength(1));
  expect(runCalls(fake)[0]!.selections).toEqual([{ id: "marketplace:m", overwrite: true }, { id: "plugin:p@m" }]);
});

test("Retry leaves a re-planned conflicting item unchecked until the operator selects it", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/provision/plan", () =>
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
  );
  fake.on("evener/host/provision/run", () => ({
    id: "op-1",
    clientOperationId: "client-op-1",
    state: "pending",
  }));
  seedOperation({
    state: "failed",
    provision: report({
      failed: 1,
      items: [{ id: "plugin:foo@bar", category: "plugins", label: "foo plugin", action: "failed" }],
    }),
  });

  render(
    <ProvisionDialog
      row={hostRow({ name: "beta", attached: true })}
      initialView="operation"
      onDeployHost={vi.fn()}
      onClose={vi.fn()}
    />,
  );

  await user.click(await screen.findByTestId("provision-retry-failed"));
  const conflictSwitch = await screen.findByRole("switch", { name: "foo plugin" });
  expect(conflictSwitch.getAttribute("aria-checked")).toBe("false");

  await user.click(conflictSwitch);
  await waitFor(() => expect(conflictSwitch.getAttribute("aria-checked")).toBe("true"));
  await user.click(screen.getByTestId("provision-submit"));
  await waitFor(() => expect(runCalls(fake)).toHaveLength(1));
  expect(runCalls(fake)[0]!.selections).toEqual([{ id: "plugin:foo@bar", overwrite: true }]);
});

test("submitting carries an action-needed sign-in row once its provider is selected", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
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
  fake.on("evener/host/provision/run", () => ({
    id: "op-1",
    clientOperationId: "client-op-1",
    state: "pending",
  }));

  render(<ProvisionDialog row={hostRow({ name: "beta", attached: true })} onDeployHost={vi.fn()} onClose={vi.fn()} />);

  const provider = await screen.findByRole("switch", { name: "oai-jrv provider" });
  await user.click(provider);
  expect((screen.getByTestId("provision-submit") as HTMLButtonElement).disabled).toBe(true);
  await user.click(provider);
  expect((screen.getByTestId("provision-submit") as HTMLButtonElement).disabled).toBe(false);

  await user.click(screen.getByTestId("provision-submit"));
  await waitFor(() => expect(runCalls(fake)).toHaveLength(1));
  expect(runCalls(fake)[0]!.selections).toEqual([{ id: "provider:oai-jrv" }, { id: "cred:oai-jrv" }]);
});

test("a plan whose only remaining work is sign-in offers sign-in from the plan view", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/request", (params) => {
    if (params.method === "evener/auth/device/start") return DEVICE_START;
    return { state: "pending" };
  });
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

  render(<ProvisionDialog row={hostRow({ name: "beta", attached: true })} onDeployHost={vi.fn()} onClose={vi.fn()} />);

  const signIn = await screen.findByRole("button", { name: "Sign in on oai-jrv" });
  expect((signIn as HTMLButtonElement).disabled).toBe(false);
  await user.click(signIn);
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
    fake.on("evener/host/request", (params) => {
      if (params.method === "evener/auth/device/start") return { ...DEVICE_START, intervalSeconds: 5 };
      return { state: "pending" };
    });
    seedOperation({
      state: "running",
      provision: report({
        actionNeeded: 1,
        items: [
          {
            id: "cred:oai-jrv",
            category: "credentials",
            label: "oai-jrv credential",
            action: "action-needed",
            instanceName: "oai-jrv",
          },
        ],
      }),
    });

    render(
      <ProvisionDialog
        row={hostRow({ name: "beta", attached: true })}
        initialView="operation"
        onDeployHost={vi.fn()}
        onClose={vi.fn()}
      />,
    );

    await user.click(await screen.findByRole("button", { name: "Sign in on oai-jrv" }));
    await waitFor(() => expect(forwarded(fake, "evener/auth/device/start")).toHaveLength(1));
    await screen.findByRole("dialog", { name: "Sign in to oai-jrv on beta" });

    // The hosts section republishes the tracked operation once a second; each
    // update re-renders the provision dialog underneath the open sign-in flow.
    for (let second = 1; second <= 6; second += 1) {
      await act(async () => {
        hostOpsStore.setState((state) => {
          const held = state.operations.beta;
          if (held === undefined) return state;
          return {
            operations: {
              ...state.operations,
              beta: {
                ...held,
                progress: [...held.progress, { ts: `t${second}`, message: `progress ${second}` }],
              },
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

test("ProvisionDialog alone never polls the operation interval", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const fake = connectReadyFakeClient();
    const record: OperationRecord = {
      id: "op-running",
      clientOperationId: "client-op-running",
      host: "beta",
      generation: 1,
      incarnationId: "inc-1",
      kind: "provision",
      state: "running",
      progress: [{ ts: "2026-12-03T03:00:00Z", message: "Providers added" }],
      createdAt: "2026-12-03T03:00:00Z",
      updatedAt: "2026-12-03T03:00:00Z",
      hostRemoved: false,
    };
    fake.on("evener/host/operations", () => ({ operations: [record] }));
    seedOperation({ state: "running", progress: record.progress });

    render(
      <ProvisionDialog
        row={hostRow({ name: "beta", attached: true })}
        initialView="operation"
        onDeployHost={vi.fn()}
        onClose={vi.fn()}
      />,
    );

    await screen.findByText("Providers added");
    const pollsBefore = fake.calls.filter((call) => call.method === "evener/host/operations").length;
    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS * 3));
    expect(fake.calls.filter((call) => call.method === "evener/host/operations")).toHaveLength(pollsBefore);
  } finally {
    vi.useRealTimers();
  }
});

test("inspection warnings render in the plan while healthy items stay submittable", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/provision/plan", () =>
    plan({
      warnings: ["mcp.json: invalid character '}'"],
      items: [item({ id: "provider:lunaroute", category: "providers", label: "lunaroute provider" })],
    }),
  );
  fake.on("evener/host/provision/run", () => ({
    id: "op-1",
    clientOperationId: "client-op-1",
    state: "pending",
  }));

  render(<ProvisionDialog row={hostRow({ name: "beta", attached: true })} onDeployHost={vi.fn()} onClose={vi.fn()} />);

  const warnings = await screen.findByTestId("provision-warnings");
  expect(warnings.textContent).toContain("mcp.json: invalid character '}'");
  await user.click(screen.getByTestId("provision-submit"));
  await waitFor(() => expect(runCalls(fake)).toHaveLength(1));
  expect(runCalls(fake)[0]!.selections).toContainEqual({ id: "provider:lunaroute" });
});

test("Retry failed appears only once the provision run settles", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/host/operations", () => ({ operations: [] }));
  seedOperation({
    state: "running",
    provision: report({
      failed: 1,
      items: [{ id: "plugin:foo@bar", category: "plugins", label: "foo plugin", action: "failed" }],
    }),
  });

  render(
    <ProvisionDialog
      row={hostRow({ name: "beta", attached: true })}
      initialView="operation"
      onDeployHost={vi.fn()}
      onClose={vi.fn()}
    />,
  );

  await screen.findByRole("dialog", { name: "Provision beta" });
  expect(screen.queryByTestId("provision-retry-failed")).toBeNull();

  act(() => seedOperation({ state: "failed", provision: report({ failed: 1 }) }));
  expect(await screen.findByTestId("provision-retry-failed")).toBeTruthy();
});

test("a refused retry keeps the retry plan and its refusal visible", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/provision/plan", () =>
    plan({
      items: [item({ id: "plugin:foo@bar", category: "plugins", label: "foo plugin" })],
    }),
  );
  fake.on("evener/host/provision/run", () => {
    throw new WireError('host "beta": another provision is running', -32013, {
      evenerErrorInfo: "host-busy-operation",
      operationId: "op-other",
    });
  });
  seedOperation({
    state: "failed",
    provision: report({
      failed: 1,
      items: [{ id: "plugin:foo@bar", category: "plugins", label: "foo plugin", action: "failed" }],
    }),
  });

  render(
    <ProvisionDialog
      row={hostRow({ name: "beta", attached: true })}
      initialView="operation"
      onDeployHost={vi.fn()}
      onClose={vi.fn()}
    />,
  );

  await user.click(await screen.findByTestId("provision-retry-failed"));
  await screen.findByRole("switch", { name: "foo plugin" });
  await user.click(screen.getByTestId("provision-submit"));
  await waitFor(() => expect(runCalls(fake)).toHaveLength(1));

  expect(screen.getByRole("switch", { name: "foo plugin" })).toBeTruthy();
  expect(screen.queryByTestId("provision-report-item-plugin:foo@bar")).toBeNull();
  const alert = await screen.findByRole("alert");
  expect(alert.textContent).toContain("another provision is running");
});

test("a lost admission reply switches the open dialog to the recovered provision operation", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/provision/plan", () =>
    plan({ items: [item({ id: "provider:lunaroute", category: "providers", label: "lunaroute provider" })] }),
  );
  const runs = gateSettlements(fake, "evener/host/provision/run");

  render(<ProvisionDialog row={hostRow({ name: "beta", attached: true })} onDeployHost={vi.fn()} onClose={vi.fn()} />);

  await user.click(await screen.findByTestId("provision-submit"));
  await waitFor(() => expect(runs).toHaveLength(1));
  await act(async () => {
    runs[0]!.reject(new RequestTimeoutError("admission reply lost"));
  });

  const planned = hostOpsStore.getState().provisionPlans.beta;
  expect(planned?.phase).toBe("planned");
  const pendingId = planned?.phase === "planned" ? planned.pendingOperationId : undefined;
  expect(pendingId).toBeTruthy();

  act(() =>
    seedOperation({
      clientOperationId: pendingId!,
      state: "running",
      progress: [{ ts: "2026-12-03T03:00:05Z", message: "Recovered progress" }],
    }),
  );

  expect(await screen.findByText("Recovered progress")).toBeTruthy();
  expect(screen.queryByTestId("provision-submit")).toBeNull();
});

test("a recovered operation under another client operation ID leaves the plan and its refusal visible", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/provision/plan", () =>
    plan({ items: [item({ id: "provider:lunaroute", category: "providers", label: "lunaroute provider" })] }),
  );
  const runs = gateSettlements(fake, "evener/host/provision/run");

  render(<ProvisionDialog row={hostRow({ name: "beta", attached: true })} onDeployHost={vi.fn()} onClose={vi.fn()} />);

  await user.click(await screen.findByTestId("provision-submit"));
  await waitFor(() => expect(runs).toHaveLength(1));
  await act(async () => {
    runs[0]!.reject(new RequestTimeoutError("admission reply lost"));
  });

  act(() =>
    seedOperation({
      clientOperationId: "client-op-other",
      state: "running",
      progress: [{ ts: "2026-12-03T03:00:05Z", message: "Someone else's run" }],
    }),
  );

  expect(await screen.findByTestId("provision-submit")).toBeTruthy();
  expect(screen.getByRole("switch", { name: "lunaroute provider" })).toBeTruthy();
  expect(screen.queryByText("Someone else's run")).toBeNull();
  expect(await screen.findByRole("alert")).toBeTruthy();
});

test("an acknowledged run reports only while the tracked operation matches this row's identity", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/provision/plan", () =>
    plan({ items: [item({ id: "provider:lunaroute", category: "providers", label: "lunaroute provider" })] }),
  );
  const runs = gateSettlements(fake, "evener/host/provision/run");

  render(<ProvisionDialog row={hostRow({ name: "beta", attached: true })} onDeployHost={vi.fn()} onClose={vi.fn()} />);

  await user.click(await screen.findByTestId("provision-submit"));
  await waitFor(() => expect(runs).toHaveLength(1));
  const submitted = fake.calls.find((call) => call.method === "evener/host/provision/run")
    ?.params as HostProvisionRunParams;
  await act(async () => {
    runs[0]!.resolve({ id: "op-1", clientOperationId: submitted.operationId, state: "running" });
  });
  expect(screen.queryByTestId("provision-submit")).toBeNull();

  // The tracked record moving to another incarnation suppresses the report.
  act(() => seedOperation({ id: "op-1", clientOperationId: submitted.operationId, incarnationId: "inc-other" }));
  expect(screen.getByTestId("provision-submit")).toBeTruthy();

  // So does a same-incarnation record under another client operation ID.
  act(() => seedOperation({ id: "op-1", clientOperationId: "client-op-other" }));
  expect(screen.getByTestId("provision-submit")).toBeTruthy();
});

test("retrying failed items on an offline host keeps the retry IDs through the attached plan", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [hostRow({ name: "beta", attached: false })] }));
  fake.on("evener/host/attach", () => ({ host: "beta", attached: true }));
  const responses = [
    plan({ attached: false, items: [] }),
    plan({
      items: [
        item({ id: "provider:lunaroute", category: "providers", label: "lunaroute provider", defaultSelected: true }),
        item({ id: "plugin:foo@bar", category: "plugins", label: "foo plugin", defaultSelected: true }),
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
  fake.on("evener/host/provision/run", () => ({
    id: "op-1",
    clientOperationId: "client-op-1",
    state: "pending",
  }));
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

  render(
    <ProvisionDialog
      row={hostRow({ name: "beta", attached: true })}
      initialView="operation"
      onDeployHost={vi.fn()}
      onClose={vi.fn()}
    />,
  );

  await user.click(await screen.findByTestId("provision-retry-failed"));
  await user.click(await screen.findByTestId("provision-connect"));

  const plugin = await screen.findByRole("switch", { name: "foo plugin" });
  expect(plugin.getAttribute("aria-checked")).toBe("true");
  expect(screen.getByRole("switch", { name: "lunaroute provider" }).getAttribute("aria-checked")).toBe("false");
  expect(screen.getByRole("switch", { name: "AGENTS.md" }).getAttribute("aria-checked")).toBe("false");

  await user.click(screen.getByTestId("provision-submit"));
  await waitFor(() => expect(runCalls(fake)).toHaveLength(1));
  expect(runCalls(fake)[0]!.selections).toEqual([{ id: "plugin:foo@bar" }]);
});

test("plan rows carry their action chip while unchanged stays disabled and conflicts stay opt-in", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/provision/plan", () =>
    plan({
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

  render(<ProvisionDialog row={hostRow({ name: "beta", attached: true })} onDeployHost={vi.fn()} onClose={vi.fn()} />);

  const unchangedRow = await screen.findByTestId("provision-plan-item-provider:lunaroute");
  expect(within(unchangedRow).getByText("unchanged").getAttribute("data-kind")).toBe("provision-action");
  const unchangedSwitch = within(unchangedRow).getByRole("switch");
  expect(unchangedSwitch.getAttribute("aria-checked")).toBe("false");
  expect((unchangedSwitch as HTMLButtonElement).disabled).toBe(true);

  const addRow = screen.getByTestId("provision-plan-item-plugin:new");
  expect(within(addRow).getByText("add").getAttribute("data-kind")).toBe("provision-action");

  const conflictRow = screen.getByTestId("provision-plan-item-agents-doc");
  expect(within(conflictRow).getByText("conflict").getAttribute("data-kind")).toBe("provision-action");
  const conflictSwitch = within(conflictRow).getByRole("switch");
  expect(conflictSwitch.getAttribute("aria-checked")).toBe("false");
  await user.click(conflictSwitch);
  expect(conflictSwitch.getAttribute("aria-checked")).toBe("true");
});
