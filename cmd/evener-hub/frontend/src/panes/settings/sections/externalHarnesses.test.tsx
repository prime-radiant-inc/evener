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
function action(name: string, entry = id) {
  return document.querySelector<HTMLButtonElement>(`[data-harness="${entry}"] [data-action="${name}"]`);
}
function row(entry = id) {
  return document.querySelector<HTMLElement>(`[data-harness="${entry}"]`)!;
}
// The overlay's dismiss control renders in its own seat after the footer, so
// the footer's confirm verb is the button before it.
function confirmButton() {
  const buttons = within(screen.getByRole("dialog")).getAllByRole("button");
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
    const dialog = screen.getByRole("dialog");
    for (const value of [account, "beta", ...pi.recipe.packages, ...pi.recipe.versions, ...pi.recipe.sources])
      expect(dialog.textContent).toContain(value);
    expect(mutations).toHaveLength(0);
    fireEvent.click(within(dialog).getByRole("button", { name: install.textContent! }));
    await waitFor(() => expect(document.querySelector('[data-action="refresh"]')).toBeTruthy());
    fireEvent.click(document.querySelector('[data-action="refresh"]')!);
    await waitFor(() => expect(action("enable")).toBeTruthy());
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
  expect(action("check")).toBeTruthy();
  expect(action("disable")).toBeTruthy();
  expect(action("instructions", "refused")).toBeTruthy();
  expect(action("instructions", "manual")).toBeNull();
  expect(action("instructions")).toBeTruthy();
  // A damaged managed publication is removable: Remove is the way out when
  // repair cannot succeed.
  expect(action("remove", "repair")).toBeTruthy();
  fireEvent.click(action("instructions")!);
  expect(document.querySelector(`[data-harness="${id}"] p code`)?.textContent).toBe(loginCommand);
  expect(document.querySelector('[data-connection="opened"]')).toBeTruthy();
  expect(screen.getByText("/srv/acp-harnesses.toml")).toBeTruthy();
  // A hub running the previous release never sends the connector field, so an
  // installed row from that host must not offer Install: the button would only
  // produce the generic host-did-not-confirm notice.
  for (const name of ["manual", "busy", "repair", "unsupported", "legacy"]) expect(action("install", name)).toBeNull();
  // An older hub's install also enables the selection, so the offered action
  // must not carry the connector-only wording a current hub earns.
  expect(action("install", "current")!.textContent).not.toBe(action("install", "older")!.textContent);
  expect(action("remove", "manual")).toBeNull();
  expect(screen.getByText(unsupportedReason)).toBeTruthy();
  expect(row("unsupported").querySelector("[data-installer-note]")?.textContent).toContain(unsupportedReason);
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
  // A native recipe's command is the agent, so its row composes the same facts
  // whether or not a connector catalog exists: there is no installer to report.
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
  expect(row(native.id).querySelector("[data-installer-note]")).toBeNull();
  expect(row(native.id).querySelectorAll("div").length).toBe(row(comparable.id).querySelectorAll("div").length);
});

test("only a blocked selection loses its availability indicator during repair", async () => {
  const fake = start(false);
  const external = { ...pi, installed: true, registered: true, repairRequired: true };
  const entries = [external, { ...external, id: "blocked", label: "Blocked fixture", launchBlocked: true }];
  fake.on("evener/host/request", () => ({ host: "beta", account, entries }) as never);
  mount();
  await waitFor(() => expect(action("check", "blocked")).toBeTruthy());
  expect(document.querySelector(`[data-harness="${id}"] [data-launch-available]`)).toBeTruthy();
  expect(document.querySelector('[data-harness="blocked"] [data-launch-available]')).toBeNull();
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
  const statuses = reasons.map(
    (_, i) =>
      within(document.querySelector<HTMLElement>(`[data-harness="entry${i}"]`)!).getByRole("status").textContent,
  );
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
  for (const state of ["hidden", "visible"]) {
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => state });
    fireEvent(document, new Event("visibilitychange"));
  }
  await waitFor(() => expect(row().querySelector("[data-last-failure]")).toBeTruthy());
  expect(screen.queryByRole("dialog")).toBeTruthy();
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
  for (const state of ["hidden", "visible"]) {
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => state });
    fireEvent(document, new Event("visibilitychange"));
  }
  await waitFor(() => expect(action("install", "second")).toBeTruthy());
  expect(screen.queryByRole("dialog")).toBeTruthy();
});

test("replacing a ready client fences a pending confirmation while new inventory is loading", async () => {
  const first = start(false);
  first.on("evener/host/request", () => ({ host: "beta", account, entries: [pi] }) as never);
  mount();
  await screen.findByText(pi.label);
  fireEvent.click(action("install")!);
  await act(async () => {
    connectReadyFakeClient((next) => {
      next.on("evener/host/list", () => ({ hosts: [hostRow({ name: "beta", attached: true })] }));
      next.on("evener/host/request", () => new Promise<never>(() => {}));
    });
  });
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(action("install")).toBeNull();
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
  expect(action("instructions", "other")).toBeNull();
  changed = true;
  for (const state of ["hidden", "visible"]) {
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => state });
    fireEvent(document, new Event("visibilitychange"));
  }
  await waitFor(() => expect(action("enable")).toBeTruthy());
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
  const facts = row();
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
  const codex = row("codex");
  expect(codex.querySelector("[data-configured-command] code")?.textContent).toBe("/opt/bin/codex-acp");
  expect(codex.querySelector("[data-agent]")?.textContent).toContain("codex");
  expect(codex.querySelector("[data-agent-version]")?.textContent).toBe("1.2.3");
  expect(codex.querySelector("[data-agent-path]")?.textContent).toBe("/usr/local/bin/codex");
  expect(codex.querySelector("[data-agent-source]")?.textContent).toContain("manual");
  const office = row("office");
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
  const status = (id: string) =>
    within(document.querySelector<HTMLElement>(`[data-harness="${id}"]`)!).getByRole("status").textContent;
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
  expect(action("install")).toBeTruthy();
  expect(row().querySelector("[data-connector] code")?.textContent).toBe(pi.recipe.packages[0]);
  expect(row().querySelector("[data-missing]")).toBeNull();
  // An agent that was never probed carries no version and no warning.
  expect(row().querySelector("[data-agent-version]")).toBeNull();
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
  expect(action("install")).toBeNull();
  const missing = row().querySelector("[data-missing]")!;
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
  const missing = row().querySelector("[data-missing]")!;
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
  expect(action("install", leftover.id)).toBeNull();
  expect(row(leftover.id).querySelector("[data-leftover]")).toBeTruthy();
  fireEvent.click(action("remove", leftover.id)!);
  expect(screen.getByRole("dialog").textContent).toContain(leftover.label);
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
  const shadowed = row().querySelector("[data-shadowed]")?.textContent;
  const notExecutable = row("plain").querySelector("[data-shadowed]")?.textContent;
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
  const copies = [...row().querySelectorAll("[data-shadowed]")];
  expect(copies.map((c) => c.querySelector("code")?.textContent)).toEqual([
    "/shadow-fixture/pi",
    "/shadow-fixture/node",
  ]);
  expect(copies.map((c) => c.getAttribute("data-shadowed"))).toEqual(["shadowed", "not_executable"]);
  expect(row("plain").querySelector("[data-shadowed]")).toBeNull();
  expect(row("plain").querySelector("[data-last-failure]")).toBeNull();
});

test("a row shows the latest failure and the doctor command without changing the connection result", async () => {
  serve([{ ...pi, installed: true, registered: true, connection: "opened", lastFailure: failure }]);
  mount();
  await screen.findByText(pi.label);
  const block = row().querySelector("[data-last-failure]")!;
  expect(block.getAttribute("data-last-failure")).toBe("harness_error");
  expect(block.querySelector("[data-last-failure-headline]")?.textContent).toBe("HEADLINE-SENTINEL");
  expect(block.querySelector("[data-last-failure-next-step]")?.textContent).toBe("NEXT-STEP-SENTINEL");
  expect(block.textContent).toContain("/work/fixture-dir");
  expect(block.querySelector("[data-last-failure-time]")).toBeTruthy();
  expect(row().querySelector("[data-doctor-command] pre")?.textContent).toBe(`evener doctor harnesses --harness ${id}`);
  expect(row().querySelector("[data-connection]")?.getAttribute("data-connection")).toBe("opened");
  expect([...row().querySelectorAll("[data-action]")].map((a) => a.getAttribute("data-action"))).toEqual([
    "disable",
    "check",
  ]);
});

test("a failure without a time renders no time", async () => {
  serve([{ ...pi, lastFailure: { ...failure, time: undefined } }]);
  mount();
  await screen.findByText(pi.label);
  expect(row().querySelector("[data-last-failure]")).toBeTruthy();
  expect(row().querySelector("[data-last-failure-time]")).toBeNull();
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
  revisit();
  await waitFor(() => expect(row().querySelector("[data-last-failure]")).toBeTruthy());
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
  toggleOutput();
  await waitFor(() => expect(diagnosticState("unavailable")).toBeTruthy());
  expect(diagnosticState("unavailable")!.querySelector("button")).toBeNull();
  expect(row().querySelector("[data-last-failure]")).toBeTruthy();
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

  expect(row("codex").querySelector("[data-mode-control]")).toBeNull();

  // Each supported row exposes a distinct accessible radiogroup name.
  const claudeGroup = within(row("claude")).getByRole("radiogroup");
  const piGroup = within(row("pi")).getByRole("radiogroup");
  const accessibleName = (el: HTMLElement) => {
    const labelledBy = el.getAttribute("aria-labelledby");
    return labelledBy ? document.getElementById(labelledBy)?.textContent : el.getAttribute("aria-label");
  };
  expect(accessibleName(claudeGroup)).toBeTruthy();
  expect(accessibleName(piGroup)).toBeTruthy();
  expect(accessibleName(claudeGroup)).not.toBe(accessibleName(piGroup));

  const claudeControl = row("claude").querySelector<HTMLElement>("[data-mode-control]")!;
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
  expect(mutations).toEqual([{ id: "claude", mode: "full" }]);

  // Switching back sends traditional.
  fireEvent.click(radios[0]!);
  await waitFor(() => expect(claudeControl.getAttribute("data-mcp-mode")).toBe("traditional"));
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

  const warning = row("pi").querySelector<HTMLElement>("[data-full-mode-error]")!;
  const alert = within(warning).getByRole("alert");
  expect(alert.textContent).toContain(fullModeError);
  expect(alert.id).toBeTruthy();
  expect(within(row("pi")).getByRole("radiogroup").getAttribute("aria-describedby")).toBe(alert.id);

  for (const disabledId of ["busy-pi", "inspecting-pi"]) {
    const radios = within(row(disabledId).querySelector<HTMLElement>("[data-mode-control]")!).getAllByRole("radio");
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

  const claudeControl = row("claude").querySelector<HTMLElement>("[data-mode-control]")!;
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

  const radios = within(row("claude").querySelector<HTMLElement>("[data-mode-control]")!).getAllByRole("radio");
  fireEvent.click(radios[1]!);
  await waitFor(() => expect(failBeta).toBeTypeOf("function"));

  act(() => setSettingsHost("alpha"));
  await screen.findByText("Alpha Claude");

  await act(async () => failBeta(new Error(secret)));
  expect(document.querySelector('[data-reason="uncertain"]')).toBeNull();
  expect(screen.getByText("Alpha Claude")).toBeTruthy();
  expect(document.body.textContent).not.toContain(secret);
});
