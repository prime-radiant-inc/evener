import { WireError } from "@evener/appwire-client";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, expect, test, vi } from "vitest";
import { resetConnectionStoreForTests } from "../../../stores/connection";
import { hostsStore } from "../../../stores/hosts";
import { hostRow } from "../../../stores/hostsTestUtils";
import { resetSettingsHostForTests, setSettingsHost } from "../../../stores/settingsHost";
import { connectReadyFakeClient } from "../../../testing/connectionTestUtils";
import Settings from "../Settings";

const id = "pi";
const pi = {
  id,
  label: "Pi vendor fixture",
  builtIn: true,
  manual: false,
  registered: false,
  installed: false,
  // Current built-in rows always carry the resolved agent's source; a hub on
  // the previous release never sends it.
  agentSource: "path",
  recipe: { packages: ["pi-acp"], versions: ["1.2.3"], sources: ["registry.example"], supported: true },
};
const section = "external-harnesses";
const account = "workspace-account";
const secret = "adapter-private-fixture";
function start(phone: boolean) {
  vi.stubGlobal("matchMedia", () => ({ matches: phone, addEventListener() {}, removeEventListener() {} }));
  window.history.pushState({}, "", `/settings/${section}?host=beta`);
  setSettingsHost("beta");
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({
    hosts: [hostRow({ name: "beta", attached: true }), hostRow({ name: "alpha", attached: true })],
  }));
  return fake;
}
function mount() {
  return render(<Settings params={{ section }} paneId="settings-test" focused />);
}
function row(entry = id) {
  return document.querySelector<HTMLElement>(`[data-harness="${entry}"]`)!;
}
function openDetail(entry = id) {
  const existing = document.querySelector<HTMLElement>(`[data-harness-detail="${entry}"]`);
  if (existing) return existing;
  // Close any open sheet for a different harness first.
  const openSheet = document.querySelector<HTMLElement>("[data-harness-detail]");
  if (openSheet) {
    const dialog = openSheet.closest('[role="dialog"]')!;
    fireEvent.click(within(dialog as HTMLElement).getByRole("button", { name: "Close" }));
  }
  fireEvent.click(within(row(entry)).getByRole("button"));
  return document.querySelector<HTMLElement>(`[data-harness-detail="${entry}"]`)!;
}
function detail(entry = id) {
  return document.querySelector<HTMLElement>(`[data-harness-detail="${entry}"]`);
}
function action(name: string, entry = id) {
  const scope = detail(entry) ?? openDetail(entry);
  return scope.querySelector<HTMLElement>(`[data-action="${name}"]`);
}
function topmostDialog() {
  const dialogs = screen.getAllByRole("dialog");
  return dialogs[dialogs.length - 1]!;
}
// The overlay's dismiss control renders in its own seat after the footer, so
// the footer's confirm verb is the button before it.
function confirmButton() {
  const buttons = within(topmostDialog()).getAllByRole("button");
  return buttons[buttons.length - 2]!;
}
afterEach(() => {
  cleanup();
  resetConnectionStoreForTests();
  hostsStore.getState().resetForTests();
  resetSettingsHostForTests();
  Reflect.deleteProperty(document, "visibilityState");
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: undefined });
  vi.unstubAllGlobals();
  window.history.pushState({}, "", "/");
});

test("list rows are single tappable targets with no inline action button cluster", async () => {
  serve([
    {
      ...pi,
      id: "claude",
      label: "Claude fixture",
      installed: true,
      registered: true,
      mcpMode: "full",
      fullModeSupported: true,
      agent: "claude",
      agentVersion: "2.1.358",
      connector: "/state/harnesses/claude/bin/claude-agent-acp",
      connectorVersion: "0.113.0",
    },
    { ...pi, id: "codex", label: "Codex fixture", installed: false, registered: false },
  ]);
  mount();
  await screen.findByText("Claude fixture");

  for (const harnessId of ["claude", "codex"]) {
    const item = row(harnessId);
    expect(within(item).getAllByRole("button")).toHaveLength(1);
    expect(item.querySelector("[data-action]")).toBeNull();
    expect(item.querySelector("[data-mode-control]")).toBeNull();
  }
  expect(row("claude").querySelector('[data-kind="mode"]')).toBeTruthy();
  expect(row("claude").textContent).toContain("claude 2.1.358");
  expect(row("claude").textContent).toContain("claude-agent-acp 0.113.0");
  expect(detail("claude")).toBeNull();

  openDetail("claude");
  expect(detail("claude")).toBeTruthy();
});

test("closing the sheet returns to the list, and a vanished harness closes its open sheet", async () => {
  const fake = start(false);
  let includeSecond = true;
  fake.on(
    "evener/host/request",
    () =>
      ({
        host: "beta",
        account,
        entries: [pi, ...(includeSecond ? [{ ...pi, id: "second", label: "Second fixture" }] : [])],
      }) as never,
  );
  mount();
  await screen.findByText("Second fixture");

  const opener = within(row("second")).getByRole("button");
  opener.focus();
  fireEvent.click(opener);
  expect(detail("second")).toBeTruthy();

  const sheetDialog = detail("second")!.closest('[role="dialog"]') as HTMLElement;
  fireEvent.click(within(sheetDialog).getByRole("button", { name: "Close" }));
  await waitFor(() => expect(detail("second")).toBeNull());
  expect(screen.queryByRole("dialog")).toBeNull();

  // Reopen and dismiss with Escape.
  openDetail("second");
  expect(detail("second")).toBeTruthy();
  fireEvent.keyDown(detail("second")!.closest('[role="dialog"]')!, { key: "Escape" });
  await waitFor(() => expect(detail("second")).toBeNull());

  // Reopen, then remove the harness from inventory: the open sheet closes cleanly.
  openDetail("second");
  expect(detail("second")).toBeTruthy();
  includeSecond = false;
  revisit();
  await waitFor(() => expect(detail("second")).toBeNull());
  expect(screen.queryByRole("dialog")).toBeNull();
});

test.each([false, true])(
  "confirms the host recipe and reconciles a lost install reply without replay (phone=%s)",
  async (phone) => {
    const fake = start(phone);
    const mutations: unknown[] = [];
    let reads = 0;
    fake.on("evener/host/request", (p) => {
      if (p.host !== "beta") throw new Error("unexpected target");
      if (p.method === "evener/harness/action") {
        mutations.push(p.params);
        throw new Error(secret);
      }
      if (mutations.length > 0 && ++reads === 1) throw new Error(secret);
      return {
        host: "beta",
        account,
        entries: [
          {
            ...pi,
            installed: reads > 1,
            connector: reads > 1 ? "/state/harnesses/pi/bin/pi-acp" : "",
            diagnostics: secret,
          },
        ],
      } as never;
    });
    mount();
    await screen.findByText(pi.label);
    const install = action("install")!;
    fireEvent.click(install);
    const dialog = topmostDialog();
    for (const value of [account, "beta", ...pi.recipe.packages, ...pi.recipe.versions, ...pi.recipe.sources])
      expect(dialog.textContent).toContain(value);
    expect(mutations).toHaveLength(0);
    fireEvent.click(within(dialog).getByRole("button", { name: install.textContent! }));
    await waitFor(() => expect(document.querySelector('[data-action="refresh"]')).toBeTruthy());
    fireEvent.click(document.querySelector('[data-action="refresh"]')!);
    await screen.findByText(pi.label);
    expect(action("enable")).toBeTruthy();
    expect(action("check")).toBeNull();
    expect(action("install")).toBeNull();
    expect(mutations).toEqual([{ id, action: "install" }]);
    expect(document.body.textContent).not.toContain(secret);
  },
);

test("the inventory wait uses the shared loader", async () => {
  const fake = start(false);
  let finish!: (reply: never) => void;
  const pending = new Promise<never>((resolve) => {
    finish = resolve;
  });
  fake.on("evener/host/request", () => pending);
  mount();
  expect(await screen.findByTestId("loader-grid")).toBeTruthy();
  await act(async () => finish({ host: "beta", account, entries: [] } as never));
  await waitFor(() => expect(screen.queryByTestId("loader-grid")).toBeNull());
});

test("shows independent connection, turn refusal, manual override and operation states", async () => {
  const loginCommand = "'/srv/pi runtime/pi'";
  const unsupportedReason = "Host runtime fixture detail";
  const fake = start(false);
  fake.on(
    "evener/host/request",
    () =>
      ({
        host: "beta",
        account,
        entries: [
          { ...pi, installed: true, registered: true, connection: "opened", loginCommand },
          {
            ...pi,
            id: "refused",
            label: "Refused fixture",
            installed: true,
            registered: true,
            turnLoginRequired: true,
            connection: "opened",
          },
          {
            ...pi,
            id: "manual",
            label: "Manual fixture",
            manual: true,
            registered: true,
            configPath: "/srv/acp-harnesses.toml",
            args: [secret],
          },
          { ...pi, id: "busy", label: "Busy fixture", operation: { id: "op", action: "install", stage: "installing" } },
          { ...pi, id: "repair", label: "Repair fixture", repairRequired: true },
          {
            ...pi,
            id: "unsupported",
            label: "Unsupported fixture",
            recipe: { ...pi.recipe, supported: false, unsupportedReason },
          },
          {
            ...pi,
            id: "legacy",
            label: "Legacy host fixture",
            installed: true,
            agentSource: undefined,
          },
          { ...pi, id: "current", label: "Current host fixture" },
          { ...pi, id: "older", label: "Older host fixture", agentSource: undefined },
        ],
      }) as never,
  );
  mount();
  await screen.findByText(pi.label);

  const piSheet = openDetail(id);
  expect(action("check", id)).toBeTruthy();
  expect(action("disable", id)).toBeTruthy();
  const instructions = action("instructions", id)!;
  expect(instructions).toBeTruthy();
  fireEvent.click(instructions.querySelector("summary")!);
  expect(piSheet.querySelector("pre")?.textContent).toBe(loginCommand);
  expect(piSheet.querySelector('[data-connection="opened"]')).toBeTruthy();

  expect(action("instructions", "refused")).toBeTruthy();

  const manualSheet = openDetail("manual");
  expect(action("instructions", "manual")).toBeNull();
  expect(action("remove", "manual")).toBeNull();
  expect(within(manualSheet).getByText("/srv/acp-harnesses.toml")).toBeTruthy();

  // A damaged managed publication is removable: Remove is the way out when
  // repair cannot succeed.
  expect(action("remove", "repair")).toBeTruthy();

  // A hub running the previous release never sends the connector field, so an
  // installed row from that host must not offer Install: the button would only
  // produce the generic host-did-not-confirm notice.
  for (const name of ["manual", "busy", "repair", "unsupported", "legacy"]) expect(action("install", name)).toBeNull();

  // An older hub's install also enables the selection, so the offered action
  // must not carry the connector-only wording a current hub earns.
  const currentInstallText = action("install", "current")!.textContent;
  const olderInstallText = action("install", "older")!.textContent;
  expect(currentInstallText).not.toBe(olderInstallText);

  const unsupportedSheet = openDetail("unsupported");
  expect(unsupportedSheet.querySelector("[data-installer-note]")?.textContent).toContain(unsupportedReason);
  expect(document.body.textContent).not.toContain(secret);
});

test("an uninstalled native harness reports no installer decision at all", async () => {
  const native = {
    id: "native",
    label: "Native fixture",
    builtIn: true,
    manual: false,
    registered: false,
    installed: false,
  };
  // A native recipe's command is the agent, so its detail composes the same
  // facts whether or not a connector catalog exists: there is no installer to report.
  const comparable = {
    ...native,
    id: "native-comparable",
    label: "Comparable native fixture",
    recipe: { packages: [], versions: [], sources: [], supported: true },
  };
  const fake = start(false);
  fake.on("evener/host/request", () => ({ host: "beta", account, entries: [native, comparable] }) as never);
  mount();
  await screen.findByText(native.label);

  const nativeSheet = openDetail(native.id);
  expect(nativeSheet.querySelector("[data-installer-note]")).toBeNull();
  const nativeSummary = {
    facts: nativeSheet.querySelectorAll("dt").length,
    chips: nativeSheet.querySelectorAll("[data-kind]").length,
    notices: nativeSheet.querySelectorAll("[role='status'], [role='alert'], [data-installer-note]").length,
  };

  const comparableSheet = openDetail(comparable.id);
  expect(comparableSheet.querySelector("[data-installer-note]")).toBeNull();
  expect({
    facts: comparableSheet.querySelectorAll("dt").length,
    chips: comparableSheet.querySelectorAll("[data-kind]").length,
    notices: comparableSheet.querySelectorAll("[role='status'], [role='alert'], [data-installer-note]").length,
  }).toEqual(nativeSummary);
});

test("only a blocked selection loses its availability indicator during repair", async () => {
  const fake = start(false);
  const external = { ...pi, installed: true, registered: true, repairRequired: true };
  const entries = [external, { ...external, id: "blocked", label: "Blocked fixture", launchBlocked: true }];
  fake.on("evener/host/request", () => ({ host: "beta", account, entries }) as never);
  mount();
  await screen.findByText(pi.label);
  expect(row(id).querySelector("[data-launch-available]")).toBeTruthy();
  expect(row("blocked").querySelector("[data-launch-available]")).toBeNull();
  expect(action("check", "blocked")).toBeTruthy();
});

test("failed installs offer distinct bounded recovery instructions", async () => {
  const reasons = ["disk_full", "download", "verification", "other", secret, "disk_full", "other"];
  const fake = start(false);
  fake.on(
    "evener/host/request",
    () =>
      ({
        host: "beta",
        account,
        entries: reasons.map((failureReason, i) => ({
          ...pi,
          id: `entry${i}`,
          label: `entry${i}`,
          operation: {
            id: "op",
            action: "install",
            stage: "failed",
            failedStage: i < 5 ? "installing" : "enabling",
            failureReason,
          },
        })),
      }) as never,
  );
  mount();
  await screen.findByText("entry0");
  const statuses = reasons.map((_, i) => within(openDetail(`entry${i}`)).getByRole("status").textContent);
  expect(new Set(statuses.slice(0, 4)).size).toBe(4);
  expect(statuses[4]).toBe(statuses[3]);
  expect(statuses[5]).not.toBe(statuses[6]);
  expect(document.body.textContent).not.toContain(secret);
});

test("a late inventory cannot replace the selected host's rows", async () => {
  const fake = start(false);
  let resolve!: (reply: never) => void;
  const late = new Promise<never>((done) => {
    resolve = done;
  });
  fake.on("evener/host/request", (p) =>
    p.host === "beta" ? late : ({ host: "alpha", account, entries: [{ ...pi, label: "alpha fixture" }] } as never),
  );
  mount();
  await waitFor(() => expect(fake.calls.some((c) => c.method === "evener/host/request")).toBe(true));
  act(() => setSettingsHost("alpha"));
  await screen.findByText("alpha fixture");
  await act(async () => resolve({ host: "beta", account, entries: [pi] } as never));
  expect(screen.queryByText(pi.label)).toBeNull();
  expect(screen.getByText("alpha fixture")).toBeTruthy();
});

test("inspection blocks reinstall, coalesces slow progress reads and permits explicit repair checks", async () => {
  const fake = start(false);
  let reads = 0;
  let finish!: (result: never) => void;
  const slow = new Promise<never>((resolve) => {
    finish = resolve;
  });
  const reply = (inspecting: boolean) => ({
    host: "beta",
    account,
    entries: [{ ...pi, inspecting, repairRequired: !inspecting, repairComponent: "runtime" }],
  });
  fake.on("evener/host/request", () => (++reads === 1 ? (reply(true) as never) : slow));
  mount();
  await screen.findByText(pi.label);
  openDetail(id);
  expect(action("install")).toBeNull();
  for (const state of ["hidden", "visible", "hidden", "visible"]) {
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => state });
    fireEvent(document, new Event("visibilitychange"));
  }
  await waitFor(() => expect(reads).toBe(2));
  await act(async () => finish(reply(false) as never));
  expect(action("check")).toBeTruthy();
  expect(action("install")).toBeNull();
});

test("a failure recorded while a confirmation is open leaves it open", async () => {
  const fake = start(false);
  let reads = 0;
  fake.on(
    "evener/host/request",
    () => ({ host: "beta", account, entries: [{ ...pi, ...(++reads > 1 ? { lastFailure: failure } : {}) }] }) as never,
  );
  mount();
  await screen.findByText(pi.label);
  fireEvent.click(action("install")!);
  expect(screen.getAllByRole("dialog")).toHaveLength(2);
  for (const state of ["hidden", "visible"]) {
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => state });
    fireEvent(document, new Event("visibilitychange"));
  }
  await waitFor(() => expect(detail(id)?.querySelector("[data-last-failure]")).toBeTruthy());
  expect(screen.getAllByRole("dialog")).toHaveLength(2);
});

test("finishing another operation does not dismiss an unchanged recipe confirmation", async () => {
  const fake = start(false);
  let reads = 0;
  fake.on(
    "evener/host/request",
    () =>
      ({
        host: "beta",
        account,
        entries: [{ ...pi }, { ...pi, id: "second", label: "Second fixture", inspecting: ++reads === 1 }],
      }) as never,
  );
  mount();
  await screen.findByText(pi.label);
  fireEvent.click(action("install")!);
  expect(screen.getAllByRole("dialog")).toHaveLength(2);
  for (const state of ["hidden", "visible"]) {
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => state });
    fireEvent(document, new Event("visibilitychange"));
  }
  await waitFor(() => expect(row("second").querySelector('[data-kind="operation"]')).toBeNull());
  expect(screen.getAllByRole("dialog")).toHaveLength(2);
});

test("replacing a ready client fences a pending confirmation while new inventory is loading", async () => {
  const first = start(false);
  first.on("evener/host/request", () => ({ host: "beta", account, entries: [pi] }) as never);
  mount();
  await screen.findByText(pi.label);
  fireEvent.click(action("install")!);
  expect(screen.getAllByRole("dialog")).toHaveLength(2);
  await act(async () => {
    connectReadyFakeClient((next) => {
      next.on("evener/host/list", () => ({ hosts: [hostRow({ name: "beta", attached: true })] }));
      next.on("evener/host/request", () => new Promise<never>(() => {}));
    });
  });
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(detail(id)).toBeNull();
});

test("returning to an idle Settings view reads registration changes and ordinary-turn login refusals", async () => {
  const fake = start(false);
  let changed = false;
  fake.on(
    "evener/host/request",
    () =>
      ({
        host: "beta",
        account,
        entries: [
          { ...pi, installed: true, registered: !changed },
          {
            ...pi,
            id: "other",
            label: "Other fixture",
            registered: true,
            installed: true,
            connection: "opened",
            turnLoginRequired: changed,
          },
        ],
      }) as never,
  );
  mount();
  await screen.findByText(pi.label);
  expect(action("disable")).toBeTruthy();
  expect(row("other").querySelector('[data-kind="login"]')).toBeNull();
  changed = true;
  for (const state of ["hidden", "visible"]) {
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => state });
    fireEvent(document, new Event("visibilitychange"));
  }
  await waitFor(() => expect(detail(id)?.querySelector('[data-action="enable"]')).toBeTruthy());
  expect(row("other").querySelector('[data-kind="login"]')).toBeTruthy();
  expect(action("instructions", "other")).toBeTruthy();
});

test("a row reports the resolved connector and agent facts from the wire", async () => {
  const connector = "/state/harnesses/pi/bin/pi-acp-binary";
  const agentPath = "/opt/homebrew/bin/pi-agent-fixture";
  const fake = start(false);
  fake.on(
    "evener/host/request",
    () =>
      ({
        host: "beta",
        account,
        entries: [
          {
            ...pi,
            installed: true,
            registered: true,
            connector,
            connectorVersion: "0.0.35",
            agent: "pi-agent-fixture",
            agentPath,
            agentSource: "path",
            agentVersion: "0.85.1",
          },
        ],
      }) as never,
  );
  mount();
  await screen.findByText(pi.label);
  const facts = openDetail();
  expect(facts.querySelector("[data-connector] code")?.textContent).toBe("pi-acp-binary");
  expect(facts.querySelector("[data-connector-version]")?.textContent).toBe("0.0.35");
  expect(facts.querySelector("[data-agent]")?.textContent).toContain("pi-agent-fixture");
  expect(facts.querySelector("[data-agent-version]")?.textContent).toBe("0.85.1");
  expect(facts.querySelector("[data-agent-path]")?.textContent).toBe(agentPath);
  expect(facts.querySelector("[data-agent-source]")?.textContent).toContain("path");
  expect(facts.querySelector("[data-missing]")).toBeNull();
  expect(action("remove")).toBeTruthy();
});

test("a manual row shows its configured command and reports an agent only when identified", async () => {
  const fake = start(false);
  fake.on(
    "evener/host/request",
    () =>
      ({
        host: "beta",
        account,
        entries: [
          {
            id: "codex",
            label: "Codex manual fixture",
            builtIn: true,
            manual: true,
            registered: true,
            installed: true,
            configuredCommand: "/opt/bin/codex-acp",
            agent: "codex",
            agentPath: "/usr/local/bin/codex",
            agentSource: "manual",
            agentVersion: "1.2.3",
          },
          {
            id: "office",
            label: "Office fixture",
            builtIn: false,
            manual: true,
            registered: true,
            installed: true,
            configuredCommand: "/opt/agents/bin/claude-agent-acp",
            agentSource: "manual",
            configPath: "/srv/acp-harnesses.toml",
          },
        ],
      }) as never,
  );
  mount();
  await screen.findByText("Codex manual fixture");
  const codex = openDetail("codex");
  expect(codex.querySelector("[data-configured-command] code")?.textContent).toBe("/opt/bin/codex-acp");
  expect(codex.querySelector("[data-agent]")?.textContent).toContain("codex");
  expect(codex.querySelector("[data-agent-version]")?.textContent).toBe("1.2.3");
  expect(codex.querySelector("[data-agent-path]")?.textContent).toBe("/usr/local/bin/codex");
  expect(codex.querySelector("[data-agent-source]")?.textContent).toContain("manual");
  const office = openDetail("office");
  expect(office.querySelector("[data-configured-command] code")?.textContent).toBe("/opt/agents/bin/claude-agent-acp");
  expect(office.querySelector("[data-agent]")).toBeNull();
  expect(office.querySelector("[data-agent-path]")).toBeNull();
});

test("a remove operation names its own stage, including the failed stage", async () => {
  const remove = (id: string, stage: string, failedStage?: string) => ({
    ...pi,
    id,
    label: id,
    leftover: true,
    recipe: undefined,
    operation: { id: "op", action: "remove", stage, ...(failedStage === undefined ? {} : { failedStage }) },
  });
  const fake = start(false);
  fake.on(
    "evener/host/request",
    () =>
      ({
        host: "beta",
        account,
        entries: [
          remove("removing", "removing"),
          remove("unknown-stage", "unknown-stage"),
          remove("failed-removing", "failed", "removing"),
          remove("failed-unknown", "failed", "unknown-stage"),
        ],
      }) as never,
  );
  mount();
  await screen.findByText("removing");
  const status = (entryId: string) => within(openDetail(entryId)).getByRole("status").textContent;
  expect(status("removing")).not.toBe(status("unknown-stage"));
  expect(status("failed-removing")).not.toBe(status("failed-unknown"));
});

test("an absent connector still names its expected package and offers Install", async () => {
  const fake = start(false);
  fake.on(
    "evener/host/request",
    () =>
      ({
        host: "beta",
        account,
        entries: [{ ...pi, agent: "pi-agent-fixture", agentPath: "/opt/bin/pi-agent-fixture", agentSource: "path" }],
      }) as never,
  );
  mount();
  await screen.findByText(pi.label);
  const sheet = openDetail();
  expect(action("install")).toBeTruthy();
  expect(sheet.querySelector("[data-connector] code")?.textContent).toBe(pi.recipe.packages[0]);
  expect(sheet.querySelector("[data-missing]")).toBeNull();
  // An agent that was never probed carries no version and no warning.
  expect(sheet.querySelector("[data-agent-version]")).toBeNull();
  expect(action("remove")).toBeNull();
});

test("a present connector with a missing agent shows the program and its install pointer", async () => {
  const program = "pi-agent-fixture";
  const install = "https://vendor.example/pi/install";
  const fake = start(false);
  fake.on(
    "evener/host/request",
    () =>
      ({
        host: "beta",
        account,
        entries: [
          {
            ...pi,
            connector: "/state/harnesses/pi/bin/pi-acp",
            connectorVersion: "0.0.35",
            agent: program,
            missing: { program, install },
          },
        ],
      }) as never,
  );
  mount();
  await screen.findByText(pi.label);
  const sheet = openDetail();
  expect(action("install")).toBeNull();
  const missing = sheet.querySelector("[data-missing]")!;
  expect(missing.textContent).toContain(program);
  expect(missing.textContent).toContain(install);
  expect(missing.querySelector("a")?.getAttribute("href")).toBe(install);
});

test("a missing fact's non-web install pointer renders as text, never a link", async () => {
  const program = "pi-agent-fixture";
  const install = "javascript:alert(1)";
  const fake = start(false);
  fake.on(
    "evener/host/request",
    () =>
      ({
        host: "beta",
        account,
        entries: [
          { ...pi, connector: "/state/harnesses/pi/bin/pi-acp", agent: program, missing: { program, install } },
        ],
      }) as never,
  );
  mount();
  await screen.findByText(pi.label);
  const missing = openDetail().querySelector("[data-missing]")!;
  expect(missing.querySelector("a")).toBeNull();
  expect(missing.querySelector("[data-missing-install]")?.textContent).toBe(install);
});

test("a remove the host refuses for a live session reads as a conflict, not an unknown outcome", async () => {
  const leftover = { ...pi, id: "opencode", label: "Leftover fixture", leftover: true, recipe: undefined };
  let refusal: unknown = new WireError("sentinel conflict", -32013, { evenerErrorInfo: "conflict" });
  const fake = start(false);
  fake.on("evener/host/request", (p) => {
    if (p.method === "evener/harness/action") throw refusal;
    return { host: "beta", account, entries: [leftover] } as never;
  });
  mount();
  await screen.findByText(leftover.label);
  fireEvent.click(action("remove", leftover.id)!);
  fireEvent.click(confirmButton());
  await waitFor(() => expect(document.querySelector('[data-reason="conflict"]')).toBeTruthy());
  expect(document.querySelector('[data-reason="uncertain"]')).toBeNull();

  refusal = new Error("sentinel lost reply");
  fireEvent.click(action("remove", leftover.id)!);
  fireEvent.click(confirmButton());
  await waitFor(() => expect(document.querySelector('[data-reason="uncertain"]')).toBeTruthy());
  expect(document.querySelector('[data-reason="conflict"]')).toBeNull();
});

test("a leftover row notes the managed files and offers Remove behind the confirm", async () => {
  const leftover = { ...pi, id: "opencode", label: "Leftover fixture", leftover: true, recipe: undefined };
  const mutations: unknown[] = [];
  const fake = start(false);
  fake.on("evener/host/request", (p) => {
    if (p.method === "evener/harness/action") mutations.push(p.params);
    return { host: "beta", account, entries: [leftover] } as never;
  });
  mount();
  await screen.findByText(leftover.label);
  const sheet = openDetail(leftover.id);
  expect(action("install", leftover.id)).toBeNull();
  expect(sheet.querySelector("[data-leftover]")).toBeTruthy();
  fireEvent.click(action("remove", leftover.id)!);
  expect(topmostDialog().textContent).toContain(leftover.label);
  expect(mutations).toHaveLength(0);
});

test("confirming Remove sends the remove action for that harness", async () => {
  const leftover = { ...pi, id: "opencode", label: "Leftover fixture", leftover: true, recipe: undefined };
  const mutations: unknown[] = [];
  const fake = start(false);
  fake.on("evener/host/request", (p) => {
    if (p.method === "evener/harness/action") mutations.push(p.params);
    return { host: "beta", account, entries: [leftover] } as never;
  });
  mount();
  await screen.findByText(leftover.label);
  fireEvent.click(action("remove", leftover.id)!);
  fireEvent.click(confirmButton());
  await waitFor(() => expect(mutations).toEqual([{ id: leftover.id, action: "remove" }]));
});

const failure = {
  id,
  time: Date.UTC(2026, 11, 19, 14, 2),
  launcher: "session",
  workingDir: "/work/fixture-dir",
  class: "harness_error",
  headline: "HEADLINE-SENTINEL",
  nextStep: "NEXT-STEP-SENTINEL",
  elapsedMs: 800,
  exit: { code: 1, signal: "", byEvener: false, confirmed: true },
  resolution: {},
};
function serve(entries: unknown[]) {
  const fake = start(false);
  fake.on("evener/host/request", () => ({ host: "beta", account, entries }) as never);
}

test("a shadowed copy and a non-executable copy read differently", async () => {
  const same = { program: "pi", path: "/shadow-fixture/pi" };
  serve([
    { ...pi, shadowed: [{ ...same, state: "shadowed" }] },
    { ...pi, id: "plain", label: "Plain fixture", shadowed: [{ ...same, state: "not_executable" }] },
  ]);
  mount();
  await screen.findByText(pi.label);
  const shadowed = openDetail().querySelector("[data-shadowed]")?.textContent;
  const notExecutable = openDetail("plain").querySelector("[data-shadowed]")?.textContent;
  expect(shadowed).toBeTruthy();
  expect(shadowed).not.toEqual(notExecutable);
});

test("a row lists the shadowed copies of its agent and Node from the wire", async () => {
  serve([
    {
      ...pi,
      shadowed: [
        { program: "pi", path: "/shadow-fixture/pi", state: "shadowed" },
        { program: "node", path: "/shadow-fixture/node", state: "not_executable" },
      ],
    },
    { ...pi, id: "plain", label: "Plain fixture" },
  ]);
  mount();
  await screen.findByText(pi.label);
  const copies = [...openDetail().querySelectorAll("[data-shadowed]")];
  expect(copies.map((c) => c.querySelector("code")?.textContent)).toEqual([
    "/shadow-fixture/pi",
    "/shadow-fixture/node",
  ]);
  expect(copies.map((c) => c.getAttribute("data-shadowed"))).toEqual(["shadowed", "not_executable"]);
  const plainSheet = openDetail("plain");
  expect(plainSheet.querySelector("[data-shadowed]")).toBeNull();
  expect(plainSheet.querySelector("[data-last-failure]")).toBeNull();
});

test("a row shows the latest failure and the doctor command without changing the connection result", async () => {
  serve([{ ...pi, installed: true, registered: true, connection: "opened", lastFailure: failure }]);
  mount();
  await screen.findByText(pi.label);
  const sheet = openDetail();
  const block = sheet.querySelector("[data-last-failure]")!;
  expect(block.getAttribute("data-last-failure")).toBe("harness_error");
  expect(block.querySelector("[data-last-failure-headline]")?.textContent).toBe("HEADLINE-SENTINEL");
  expect(block.querySelector("[data-last-failure-next-step]")?.textContent).toBe("NEXT-STEP-SENTINEL");
  expect(block.textContent).toContain("/work/fixture-dir");
  expect(block.querySelector("[data-last-failure-time]")).toBeTruthy();
  expect(sheet.querySelector("[data-doctor-command] pre")?.textContent).toBe(`evener doctor harnesses --harness ${id}`);
  expect(sheet.querySelector("[data-connection]")?.getAttribute("data-connection")).toBe("opened");
  expect([...sheet.querySelectorAll("[data-action]")].map((a) => a.getAttribute("data-action"))).toEqual([
    "disable",
    "check",
  ]);
});

test("a failure without a time renders no time", async () => {
  serve([{ ...pi, lastFailure: { ...failure, time: undefined } }]);
  mount();
  await screen.findByText(pi.label);
  const sheet = openDetail();
  expect(sheet.querySelector("[data-last-failure]")).toBeTruthy();
  expect(sheet.querySelector("[data-last-failure-time]")).toBeNull();
});

type DiagnosticCall = { host: string; params: unknown };
function serveDiagnostic(
  reply: (call: number) => unknown,
  listed: () => unknown = () => ({ ...pi, lastFailure: failure }),
) {
  const fake = start(false);
  const calls: DiagnosticCall[] = [];
  fake.on("evener/host/request", (p) => {
    if (p.method === "evener/harness/diagnostic") {
      calls.push({ host: p.host, params: p.params });
      return reply(calls.length) as never;
    }
    return { host: "beta", account, entries: [listed()] } as never;
  });
  return calls;
}
function installClipboard() {
  const writeText = vi.fn(async (_text: string) => {});
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText } });
  return writeText;
}
function toggleOutput() {
  fireEvent.click(screen.getByTestId(`harness-output-${id}`).querySelector("summary")!);
}
function diagnosticState(state: string) {
  return document.querySelector<HTMLElement>(`[data-diagnostic-state="${state}"]`);
}
function revisit() {
  for (const state of ["hidden", "visible"]) {
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => state });
    fireEvent(document, new Event("visibilitychange"));
  }
}
const diagnosticText = "DIAGNOSTIC-TEXT-SENTINEL\nsecond line";

test("expanding the harness output reads the selected host's diagnostic once and copies its text", async () => {
  const writeText = installClipboard();
  const calls = serveDiagnostic(() => ({ diagnostic: failure, text: diagnosticText }));
  mount();
  await screen.findByText(pi.label);
  openDetail();
  revisit();
  await waitFor(() => expect(detail()?.querySelector("[data-last-failure]")).toBeTruthy());
  expect(calls).toEqual([]);
  toggleOutput();
  await waitFor(() => expect(diagnosticState("ready")).toBeTruthy());
  expect(calls).toEqual([{ host: "beta", params: { id } }]);
  const buttons = diagnosticState("ready")!.querySelectorAll("button");
  expect(buttons).toHaveLength(1);
  fireEvent.click(buttons[0]!);
  await waitFor(() => expect(writeText).toHaveBeenCalledTimes(1));
  expect(writeText).toHaveBeenCalledWith(diagnosticText);
  toggleOutput();
  expect(diagnosticState("ready")).toBeNull();
  toggleOutput();
  expect(diagnosticState("ready")).toBeTruthy();
  expect(calls).toHaveLength(1);
});

test("a failed diagnostic read reports in place and retries on the next expand", async () => {
  installClipboard();
  const calls = serveDiagnostic((call) => {
    if (call === 1) throw new Error(secret);
    return { diagnostic: failure, text: diagnosticText };
  });
  mount();
  await screen.findByText(pi.label);
  openDetail();
  toggleOutput();
  await waitFor(() => expect(diagnosticState("unavailable")).toBeTruthy());
  expect(diagnosticState("unavailable")!.querySelector("button")).toBeNull();
  expect(detail()?.querySelector("[data-last-failure]")).toBeTruthy();
  expect(document.body.textContent).not.toContain(secret);
  toggleOutput();
  toggleOutput();
  await waitFor(() => expect(diagnosticState("ready")).toBeTruthy());
  expect(calls).toHaveLength(2);
});

test("a cleared record reads as cleared, with nothing to copy", async () => {
  const writeText = installClipboard();
  serveDiagnostic(() => ({}));
  mount();
  await screen.findByText(pi.label);
  openDetail();
  toggleOutput();
  await waitFor(() => expect(diagnosticState("cleared")).toBeTruthy());
  expect(diagnosticState("cleared")!.querySelector("button")).toBeNull();
  expect(writeText).not.toHaveBeenCalled();
});

test("a new failure replaces the expanded output with its own", async () => {
  installClipboard();
  let later = false;
  const calls = serveDiagnostic(
    () => ({ diagnostic: failure, text: later ? "TEXT-B-SENTINEL" : "TEXT-A-SENTINEL" }),
    () => ({ ...pi, lastFailure: { ...failure, time: failure.time + (later ? 60_000 : 0) } }),
  );
  mount();
  await screen.findByText(pi.label);
  openDetail();
  toggleOutput();
  await waitFor(() => expect(diagnosticState("ready")?.textContent).toContain("TEXT-A-SENTINEL"));
  later = true;
  revisit();
  await waitFor(() => expect(document.querySelector("[data-diagnostic-state]")).toBeNull());
  toggleOutput();
  await waitFor(() => expect(diagnosticState("ready")?.textContent).toContain("TEXT-B-SENTINEL"));
  expect(calls).toHaveLength(2);
});

test("a reply for an earlier failure that lands after a newer failure never shows", async () => {
  installClipboard();
  let later = false;
  let releaseA!: (reply: unknown) => void;
  const calls = serveDiagnostic(
    (call) =>
      call === 1
        ? new Promise((resolve) => {
            releaseA = resolve;
          })
        : { diagnostic: failure, text: "TEXT-B-SENTINEL" },
    () => ({ ...pi, lastFailure: { ...failure, time: failure.time + (later ? 60_000 : 0) } }),
  );
  mount();
  await screen.findByText(pi.label);
  openDetail();
  toggleOutput();
  await waitFor(() => expect(calls).toHaveLength(1));
  later = true;
  revisit();
  await waitFor(() => expect(document.querySelector("[data-diagnostic-state]")).toBeNull());
  await act(async () => {
    releaseA({ diagnostic: failure, text: "TEXT-A-SENTINEL" });
  });
  expect(document.body.textContent).not.toContain("TEXT-A-SENTINEL");
  toggleOutput();
  await waitFor(() => expect(diagnosticState("ready")?.textContent).toContain("TEXT-B-SENTINEL"));
  expect(document.body.textContent).not.toContain("TEXT-A-SENTINEL");
  expect(calls).toHaveLength(2);
});

test("supported rows toggle MCP tool mode via evener/harness/setMode and unsupported rows omit it", async () => {
  const fake = start(false);
  let mode: "traditional" | "full" = "traditional";
  const mutations: unknown[] = [];
  let releaseSetMode: (() => void) | null = null;
  fake.on("evener/host/request", (p) => {
    if (p.host !== "beta") throw new Error("unexpected target");
    if (p.method === "evener/harness/setMode") {
      mutations.push(p.params);
      const next = (p.params as { mode: "traditional" | "full" }).mode;
      mode = next;
      if (mutations.length === 1) {
        return new Promise<never>((resolve) => {
          releaseSetMode = () => resolve({ id: "claude", mcpMode: next } as never);
        });
      }
      return { id: "claude", mcpMode: next } as never;
    }
    return {
      host: "beta",
      account,
      entries: [
        {
          ...pi,
          id: "claude",
          label: "Claude fixture",
          installed: true,
          registered: true,
          mcpMode: mode,
          fullModeSupported: true,
        },
        {
          ...pi,
          id: "pi",
          label: "Pi fixture",
          installed: true,
          registered: true,
          mcpMode: "traditional",
          fullModeSupported: true,
        },
        {
          ...pi,
          id: "codex",
          label: "Codex fixture",
          installed: true,
          registered: true,
          mcpMode: "traditional",
          fullModeSupported: false,
        },
      ],
    } as never;
  });
  mount();
  await screen.findByText("Claude fixture");

  expect(openDetail("codex").querySelector("[data-mode-control]")).toBeNull();

  // Each supported harness exposes a distinct accessible radiogroup name in its detail sheet.
  const accessibleName = (el: HTMLElement) => {
    const labelledBy = el.getAttribute("aria-labelledby");
    return labelledBy ? document.getElementById(labelledBy)?.textContent : el.getAttribute("aria-label");
  };
  const piGroupName = accessibleName(within(openDetail("pi")).getByRole("radiogroup"));
  const claudeSheet = openDetail("claude");
  const claudeGroupName = accessibleName(within(claudeSheet).getByRole("radiogroup"));
  expect(claudeGroupName).toBeTruthy();
  expect(piGroupName).toBeTruthy();
  expect(claudeGroupName).not.toBe(piGroupName);

  const claudeControl = claudeSheet.querySelector<HTMLElement>("[data-mode-control]")!;
  expect(claudeControl).toBeTruthy();
  expect(claudeControl.getAttribute("data-mcp-mode")).toBe("traditional");

  const radios = within(claudeControl).getAllByRole("radio");
  expect(radios).toHaveLength(2);
  expect(radios[0]!.getAttribute("aria-checked")).toBe("true");
  expect(radios[1]!.getAttribute("aria-checked")).toBe("false");

  // While setMode is in flight, mode radios stay disabled until reconciliation completes.
  fireEvent.click(radios[1]!);
  await waitFor(() => expect((radios[0] as HTMLButtonElement).disabled).toBe(true));
  expect((radios[1] as HTMLButtonElement).disabled).toBe(true);
  await act(async () => releaseSetMode?.());

  await waitFor(() => expect(claudeControl.getAttribute("data-mcp-mode")).toBe("full"));
  expect(radios[1]!.getAttribute("aria-checked")).toBe("true");
  expect(row("claude").querySelector('[data-kind="mode"]')).toBeTruthy();
  expect(mutations).toEqual([{ id: "claude", mode: "full" }]);

  // Switching back sends traditional.
  fireEvent.click(radios[0]!);
  await waitFor(() => expect(claudeControl.getAttribute("data-mcp-mode")).toBe("traditional"));
  expect(row("claude").querySelector('[data-kind="mode"]')).toBeNull();
  expect(mutations).toEqual([
    { id: "claude", mode: "full" },
    { id: "claude", mode: "traditional" },
  ]);
});

test("a row with fullModeError links an alert notice via aria-describedby and disables switching while active or inspecting", async () => {
  const fullModeError = "FULL-MODE-VERSION-SENTINEL";
  serve([
    {
      ...pi,
      id: "pi",
      label: "Pi fixture",
      installed: true,
      registered: true,
      mcpMode: "full",
      fullModeSupported: true,
      fullModeError,
    },
    {
      ...pi,
      id: "busy-pi",
      label: "Busy Pi fixture",
      installed: true,
      registered: true,
      mcpMode: "traditional",
      fullModeSupported: true,
      operation: { id: "op-1", action: "check", stage: "checking" },
    },
    {
      ...pi,
      id: "inspecting-pi",
      label: "Inspecting Pi fixture",
      installed: true,
      registered: true,
      mcpMode: "traditional",
      fullModeSupported: true,
      inspecting: true,
    },
  ]);
  mount();
  await screen.findByText("Pi fixture");
  expect(row("pi").querySelector('[data-kind="full-mode-error"]')).toBeTruthy();

  const piSheet = openDetail("pi");
  const warning = piSheet.querySelector<HTMLElement>("[data-full-mode-error]")!;
  const alert = within(warning).getByRole("alert");
  expect(alert.textContent).toContain(fullModeError);
  expect(alert.id).toBeTruthy();
  expect(within(piSheet).getByRole("radiogroup").getAttribute("aria-describedby")).toBe(alert.id);

  for (const disabledId of ["busy-pi", "inspecting-pi"]) {
    const radios = within(openDetail(disabledId).querySelector<HTMLElement>("[data-mode-control]")!).getAllByRole(
      "radio",
    );
    expect(radios.every((radio) => (radio as HTMLButtonElement).disabled)).toBe(true);
  }
});

test("a lost setMode reply shows uncertain refusal and reconciles from refresh without replay", async () => {
  const fake = start(false);
  let mode: "traditional" | "full" = "traditional";
  const mutations: unknown[] = [];
  fake.on("evener/host/request", (p) => {
    if (p.host !== "beta") throw new Error("unexpected target");
    if (p.method === "evener/harness/setMode") {
      mutations.push(p.params);
      // Host applied the change before the response was lost.
      mode = (p.params as { mode: "traditional" | "full" }).mode;
      throw new Error(secret);
    }
    return {
      host: "beta",
      account,
      entries: [
        {
          ...pi,
          id: "claude",
          label: "Claude fixture",
          installed: true,
          registered: true,
          mcpMode: mode,
          fullModeSupported: true,
        },
      ],
    } as never;
  });
  mount();
  await screen.findByText("Claude fixture");

  const claudeControl = openDetail("claude").querySelector<HTMLElement>("[data-mode-control]")!;
  const radios = within(claudeControl).getAllByRole("radio");
  fireEvent.click(radios[1]!);

  await waitFor(() => expect(claudeControl.getAttribute("data-mcp-mode")).toBe("full"));
  expect(document.querySelector('[data-reason="uncertain"]')).toBeTruthy();
  expect(mutations).toEqual([{ id: "claude", mode: "full" }]);
  expect(document.body.textContent).not.toContain(secret);
});

test("switching host while setMode is in flight fences the stale rejection", async () => {
  const fake = start(false);
  let failBeta!: (err: Error) => void;
  fake.on("evener/host/request", (p) => {
    if (p.host === "beta" && p.method === "evener/harness/setMode") {
      return new Promise<never>((_, reject) => {
        failBeta = reject;
      });
    }
    if (p.host === "alpha") {
      return {
        host: "alpha",
        account,
        entries: [{ ...pi, id: "claude", label: "Alpha Claude", mcpMode: "traditional", fullModeSupported: true }],
      } as never;
    }
    return {
      host: "beta",
      account,
      entries: [{ ...pi, id: "claude", label: "Beta Claude", mcpMode: "traditional", fullModeSupported: true }],
    } as never;
  });
  mount();
  await screen.findByText("Beta Claude");

  const radios = within(openDetail("claude").querySelector<HTMLElement>("[data-mode-control]")!).getAllByRole("radio");
  fireEvent.click(radios[1]!);
  await waitFor(() => expect(failBeta).toBeTypeOf("function"));

  act(() => setSettingsHost("alpha"));
  await screen.findByText("Alpha Claude");

  await act(async () => failBeta(new Error(secret)));
  expect(document.querySelector('[data-reason="uncertain"]')).toBeNull();
  expect(screen.getByText("Alpha Claude")).toBeTruthy();
  expect(document.body.textContent).not.toContain(secret);
});

test("canceling or pressing Escape on a stacked confirmation closes only the dialog and keeps the sheet open", async () => {
  serve([{ ...pi, installed: true, registered: true, connector: "/state/harnesses/pi/bin/pi-acp" }]);
  mount();
  await screen.findByText(pi.label);

  fireEvent.click(action("remove")!);
  expect(screen.getAllByRole("dialog")).toHaveLength(2);

  fireEvent.keyDown(topmostDialog(), { key: "Escape" });
  await waitFor(() => expect(screen.getAllByRole("dialog")).toHaveLength(1));
  expect(detail(id)).toBeTruthy();

  fireEvent.click(action("remove")!);
  expect(screen.getAllByRole("dialog")).toHaveLength(2);
  fireEvent.click(within(topmostDialog()).getByRole("button", { name: "Cancel" }));
  await waitFor(() => expect(screen.getAllByRole("dialog")).toHaveLength(1));
  expect(detail(id)).toBeTruthy();
});

test("focus stays inside the sheet dialog when an action disables and unmounts its controls", async () => {
  const fake = start(false);
  let resolveAction!: () => void;
  let checking = false;
  fake.on("evener/host/request", (p) => {
    if (p.method === "evener/harness/action") {
      checking = true;
      return new Promise((resolve) => {
        resolveAction = () => resolve({ ok: true } as never);
      });
    }
    return {
      host: "beta",
      account,
      entries: [
        {
          id: "codex",
          label: "Codex fixture",
          builtIn: true,
          manual: false,
          installed: true,
          registered: false,
          agentSource: "path",
          operation: checking ? { action: "enable", stage: "enabling" } : undefined,
        },
      ],
    } as never;
  });
  mount();
  await screen.findByText("Codex fixture");

  const sheetBody = openDetail("codex");
  const sheetDialog = sheetBody.closest('[role="dialog"]') as HTMLElement;
  const enableBtn = action("enable", "codex")!;
  enableBtn.focus();
  expect(document.activeElement).toBe(enableBtn);

  fireEvent.click(enableBtn);
  await waitFor(() => expect(enableBtn.hasAttribute("disabled")).toBe(true));
  expect(sheetDialog.contains(document.activeElement)).toBe(true);

  await act(async () => resolveAction());
  await waitFor(() => expect(sheetBody.querySelector('[data-action="enable"]')).toBeNull());
  expect(sheetDialog.contains(document.activeElement)).toBe(true);
});

test("an in-flight refusal from one harness does not appear inside another harness's detail sheet", async () => {
  const fake = start(false);
  let rejectAction!: (err: Error) => void;
  fake.on("evener/host/request", (p) => {
    if (p.method === "evener/harness/action") {
      return new Promise<never>((_, reject) => {
        rejectAction = reject;
      });
    }
    return {
      host: "beta",
      account,
      entries: [
        { ...pi, id: "claude", label: "Claude fixture", installed: true, registered: true, connector: "/c" },
        { ...pi, id: "codex", label: "Codex fixture", installed: true, registered: true, connector: "/x" },
      ],
    } as never;
  });
  mount();
  await screen.findByText("Claude fixture");

  fireEvent.click(action("remove", "claude")!);
  fireEvent.click(confirmButton());
  await waitFor(() => expect(rejectAction).toBeTypeOf("function"));

  // Switch to Codex's sheet while Claude's remove is still in flight.
  const codexSheet = openDetail("codex");
  await act(async () => rejectAction(new WireError("sentinel conflict", -32013, { evenerErrorInfo: "conflict" })));
  await waitFor(() => expect(action("remove", "codex")?.hasAttribute("disabled")).toBe(false));
  expect(codexSheet.querySelector('[data-reason="conflict"]')).toBeNull();

  // Reopening Claude's sheet surfaces Claude's refusal.
  const claudeSheet = openDetail("claude");
  expect(claudeSheet.querySelector('[data-reason="conflict"]')).toBeTruthy();
});

test("a transient unavailable refresh clears an open confirmation instead of resurrecting it on recovery", async () => {
  const fake = start(false);
  let failList = false;
  fake.on("evener/host/request", () => {
    if (failList) throw new Error("host unreachable");
    return {
      host: "beta",
      account,
      entries: [{ ...pi, installed: true, registered: true, connector: "/state/harnesses/pi/bin/pi-acp" }],
    } as never;
  });
  mount();
  await screen.findByText(pi.label);

  fireEvent.click(action("remove")!);
  expect(screen.getAllByRole("dialog")).toHaveLength(2);

  failList = true;
  revisit();
  const retryBtn = await screen.findByRole("button", { name: /refresh inventory/i });
  expect(screen.queryAllByRole("dialog")).toHaveLength(0);

  failList = false;
  fireEvent.click(retryBtn);
  await screen.findByText(pi.label);
  expect(screen.queryAllByRole("dialog")).toHaveLength(0);
});
