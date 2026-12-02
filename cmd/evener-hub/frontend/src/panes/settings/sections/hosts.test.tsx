import {
  friendlyErrorMessage,
  HOST_POLL_MS,
  type HostPlan,
  type HostRow,
  type OperationRecord,
  RequestTimeoutError,
  type UpdateCheckResponse,
  WireError,
} from "@evener/appwire-client";
import { type FakeClient, gateSettlements } from "@evener/appwire-client/testing/fakeClient";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, test, vi } from "vitest";
import { connectionStore, resetConnectionStoreForTests } from "../../../stores/connection";
import { hostOpsStore } from "../../../stores/hostOps";
import { hostsStore } from "../../../stores/hosts";
import { hubUpdateStore, resetHubUpdateStoreForTests } from "../../../stores/hubUpdate";
import { connectReadyFakeClient } from "../../../testing/connectionTestUtils";
import { enterText } from "../../../textEntryTestUtils";
import { resetDisclosureStoreForTests } from "../../../widgets/disclosure/disclosureStore";
import { getToasts, resetToastStoreForTests } from "../../../widgets/toast/store";
import { toastKinds } from "../../../widgets/toast/toastTestUtils";
import { HostsSection, OPERATION_POLL_MS } from "./hosts";
import { statusReasons } from "./reasonTestUtils";

function row(overrides: Partial<HostRow> & Pick<HostRow, "name">): HostRow {
  return {
    generation: 1,
    incarnationId: "inc-1",
    origin: "hub.toml",
    attached: false,
    midAttach: false,
    removed: false,
    ...overrides,
  };
}

/** The refusal kind of each alert inside `container`, in document order. */
function refusalReasons(container: HTMLElement): (string | null)[] {
  return [...container.querySelectorAll("[role='alert'][data-reason]")].map((alert) =>
    alert.getAttribute("data-reason"),
  );
}

// openHost opens a host's detail sheet from its list row - every per-host
// action lives in the sheet (design-system §10) - and returns the sheet. The
// row is found by the host's name, the fixture's own data.
async function openHost(name: string): Promise<HTMLElement> {
  const label = await screen.findByText(name, { selector: "button *" });
  fireEvent.click(label.closest("button")!);
  return screen.findByRole("dialog", { name });
}

// planFixture is the controller-minted plan a scripted `evener/host/plan`
// answers with (deploy-pipeline spec 08b §10).
function planFixture(overrides: Partial<HostPlan> = {}): HostPlan {
  return {
    host: "beta",
    generation: 1,
    targetPath: "/srv/evener/evener",
    controllerRevision: "controller-rev-9",
    restartFollows: true,
    factsRevision: "facts-rev-1",
    hubTomlFingerprint: "fp-1",
    factsCapturedAt: "2026-09-28T07:59:00Z",
    factsAgeSec: 42,
    runningVersion: "1.4.2",
    runningHealthy: true,
    ...overrides,
  };
}

beforeEach(() => {
  resetDisclosureStoreForTests();
  resetConnectionStoreForTests();
  resetHubUpdateStoreForTests();
  hostsStore.getState().resetForTests();
  hostOpsStore.getState().resetForTests();
});

test("lists each host as one row that opens its sheet, where the host's actions live", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({
    hosts: [
      row({
        name: "alpha",
        address: "a.example",
        attached: true,
        hubVersion: "1.2.3",
        generation: 1,
        incarnationId: "inc-1",
        origin: "hub.toml",
      }),
      row({ name: "beta", address: "b.example", attached: false }),
    ],
  }));
  render(<HostsSection sectionId="hosts" />);
  expect(await screen.findByText("alpha")).toBeTruthy();
  expect(await screen.findByText("beta")).toBeTruthy();
  // design-system §10: a row is one target and never a cluster of actions.
  const rows = screen.getAllByRole("listitem");
  expect(rows).toHaveLength(2);
  for (const listRow of rows) expect(within(listRow).getAllByRole("button")).toHaveLength(1);
  // Every row shows the address the fixture gave it.
  expect(screen.getByText(/a\.example/)).toBeTruthy();
  // Every live host is editable and removable (the file is machine-managed);
  // only a detached one offers Connect.
  const alphaSheet = await openHost("alpha");
  expect(within(alphaSheet).getByRole("button", { name: "Remove" })).toBeTruthy();
  expect(within(alphaSheet).getByRole("button", { name: "Edit" })).toBeTruthy();
  expect(within(alphaSheet).queryByRole("button", { name: "Connect" })).toBeNull();
  fireEvent.click(within(alphaSheet).getByRole("button", { name: "Close" }));
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "alpha" })).toBeNull());
  const betaSheet = await openHost("beta");
  expect(within(betaSheet).getByRole("button", { name: "Remove" })).toBeTruthy();
  expect(within(betaSheet).getByRole("button", { name: "Connect" })).toBeTruthy();
});

test("a host's sheet closes itself when the host leaves the listing", async () => {
  const fake = connectReadyFakeClient();
  let listed = true;
  fake.on("evener/host/list", () => ({ hosts: listed ? [row({ name: "beta", address: "b.example" })] : [] }));
  render(<HostsSection sectionId="hosts" />);
  await openHost("beta");

  listed = false;
  await act(async () => {
    await hostsStore.getState().refresh();
  });
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "beta" })).toBeNull());

  // A host re-added under the same name is a new host: its sheet stays closed
  // until someone opens it.
  listed = true;
  await act(async () => {
    await hostsStore.getState().refresh();
  });
  expect(await screen.findByText("beta")).toBeTruthy();
  expect(screen.queryByRole("dialog", { name: "beta" })).toBeNull();
});

test("an offline row keeps rendering its retained facts", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({
    hosts: [
      // Offline rows carry the last-known facts the attach machinery retains
      // (HostRow's wire contract); the pane must keep displaying them once
      // the host goes offline instead of dropping version/OS/arch.
      row({ name: "beta", address: "b.example", attached: false, hubVersion: "1.4.2", os: "linux", arch: "arm64" }),
    ],
  }));
  render(<HostsSection sectionId="hosts" />);
  expect(await screen.findByText("beta")).toBeTruthy();
  expect(screen.getByText(/hub 1\.4\.2/)).toBeTruthy();
  expect(screen.getByText(/linux\/arm64/)).toBeTruthy();
});

test("Connect renders the remote build and clears it when a later connection has no metadata", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  connectionStore.setState({
    serverInfo: { name: "controller", version: "package-sentinel", buildVersion: "controller-sentinel" },
  });
  let attached = false;
  let hubVersion: string | undefined = "remote-build-a";
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", attached, hubVersion })] }));
  fake.on("evener/host/attach", () => {
    attached = true;
    return { host: "beta", attached, hubVersion };
  });
  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("beta");
  for (const version of ["remote-build-a", undefined, "remote-build-b"]) {
    attached = false;
    hubVersion = version;
    await act(async () => hostsStore.getState().refresh());
    await user.click(within(sheet).getByRole("button", { name: "Connect" }));
    await waitFor(() => expect(within(sheet).queryByRole("button", { name: "Connect" })).toBeNull());
    await act(async () => hostsStore.getState().refresh());
    const field = sheet.querySelector('[data-field="hub-version"] dd');
    if (version === undefined) expect(field).toBeNull();
    else expect(field?.textContent).toBe(version);
    expect(sheet.textContent).not.toContain("controller-sentinel");
    expect(sheet.textContent).not.toContain("package-sentinel");
  }
  expect(fake.calls.filter((call) => call.method === "evener/host/attach")).toHaveLength(3);
  expect(fake.calls.some((call) => call.method === "evener/host/deploy")).toBe(false);
});

test("the add dialog submits every entry field", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [] }));
  // The registry mutations return the mutation-result union (registry spec 08
  // §11), so a fake answers with the committed arm rather than a bare row.
  fake.on("evener/host/add", () => ({ outcome: "committed", host: row({ name: "gamma", address: "g.example" }) }));
  render(<HostsSection sectionId="hosts" />);
  await user.click(await screen.findByRole("button", { name: "Add host" }));
  await user.type(screen.getByLabelText("Name"), "gamma");
  await enterText(user, screen.getByLabelText("SSH address"), "g.example");
  await enterText(user, screen.getByLabelText("User"), "operator");
  await user.type(screen.getByLabelText("Key path"), "/keys/g");
  await enterText(user, screen.getByLabelText("Evener path"), "/opt/evener");
  await enterText(user, screen.getByLabelText("Hub config path"), "/etc/evener/hub.toml");
  await enterText(user, screen.getByLabelText("Hub address"), "127.0.0.1:9180");
  await enterText(user, screen.getByLabelText("Roots"), "/srv/one\n/srv/two");
  const dialog = screen.getByRole("dialog");
  await user.click(within(dialog).getByRole("button", { name: "Add host" }));
  await waitFor(() => {
    expect(fake.calls.filter((c) => c.method === "evener/host/add")).toHaveLength(1);
  });
  expect(fake.calls.find((c) => c.method === "evener/host/add")?.params).toMatchObject({
    entry: {
      name: "gamma",
      address: "g.example",
      user: "operator",
      keyPath: "/keys/g",
      evenerPath: "/opt/evener",
      configPath: "/etc/evener/hub.toml",
      addr: "127.0.0.1:9180",
      roots: ["/srv/one", "/srv/two"],
    },
  });
});

test("a host row offers Edit, prefills the whole entry, and sends no name input", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "beta", address: "b.example", user: "bob", roots: ["/srv/b"] })],
  }));
  fake.on("evener/host/update", () => ({
    outcome: "committed",
    host: row({ name: "beta", address: "b2.example" }),
  }));
  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("beta");
  await user.click(within(sheet).getByRole("button", { name: "Edit" }));

  const dialog = await screen.findByRole("dialog", { name: "Edit beta" });
  // The prefilled entry, and no name input: the name is the dialog's title.
  expect((within(dialog).getByLabelText("SSH address") as HTMLInputElement).value).toBe("b.example");
  expect((within(dialog).getByLabelText("User") as HTMLInputElement).value).toBe("bob");
  expect((within(dialog).getByLabelText("Roots") as HTMLTextAreaElement).value).toBe("/srv/b");
  expect(within(dialog).queryByLabelText("Name")).toBeNull();

  await user.clear(within(dialog).getByLabelText("SSH address"));
  await enterText(user, within(dialog).getByLabelText("SSH address"), "b2.example");
  await user.click(within(dialog).getByRole("button", { name: "Save" }));
  await waitFor(() => {
    expect(fake.calls.filter((c) => c.method === "evener/host/update")).toHaveLength(1);
  });
  expect(fake.calls.find((c) => c.method === "evener/host/update")?.params).toMatchObject({
    name: "beta",
    entry: { address: "b2.example" },
  });
});

test("a hub.toml row offers Edit and Remove like every other row", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "alpha", address: "a.example", generation: 1, incarnationId: "inc-1", origin: "hub.toml" })],
  }));
  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("alpha");
  expect(within(sheet).getByRole("button", { name: "Edit" })).toBeTruthy();
  expect(within(sheet).getByRole("button", { name: "Remove" })).toBeTruthy();
});

test("a validation refusal lands on the input the hub blamed", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  fake.on("evener/host/update", () => {
    throw new WireError('host "beta": missing ssh destination', -32602, {
      evenerErrorInfo: "invalidHostField",
      field: "address",
    });
  });
  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("beta");
  await user.click(within(sheet).getByRole("button", { name: "Edit" }));
  const dialog = await screen.findByRole("dialog", { name: "Edit beta" });
  await user.clear(within(dialog).getByLabelText("SSH address"));
  await user.click(within(dialog).getByRole("button", { name: "Save" }));

  // The message is the address row's own: the refusal named the wire field the
  // input is labelled for, so the operator sees it where the fix belongs.
  const addressInput = within(dialog).getByLabelText("SSH address");
  const addressLabel = dialog.querySelector(`label[for="${addressInput.id}"]`);
  const addressRow = addressLabel?.parentElement ?? null;
  if (addressRow === null) throw new Error("SSH address label has no FormRow parent");
  expect(within(addressRow).getByLabelText("SSH address")).toBe(addressInput);
  const inlineError = await within(addressRow).findByRole("alert");
  expect(inlineError.textContent).toMatch(/missing ssh destination/);
  expect(inlineError.id).toBe(`${addressInput.id}-error`);
  expect(within(dialog).getAllByRole("alert")).toEqual([inlineError]);
});

test("an edit made while someone else changed the host is refused and never saved over theirs", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let current = row({ name: "beta", address: "b.example", generation: 1, incarnationId: "inc-1" });
  fake.on("evener/host/list", () => ({ hosts: [current] }));
  // The hub's guard: only the current pair may change the entry.
  const sentGenerations: number[] = [];
  fake.on("evener/host/update", (params: { expectedGeneration: number }) => {
    sentGenerations.push(params.expectedGeneration);
    if (params.expectedGeneration !== current.generation) {
      throw new WireError('host "beta": the entry moved', -32013, {
        evenerErrorInfo: "stale-entry",
        binding: "generation",
      });
    }
    return { outcome: "committed", host: current };
  });
  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("beta");
  await user.click(within(sheet).getByRole("button", { name: "Edit" }));
  const dialog = await screen.findByRole("dialog", { name: "Edit beta" });

  // Another client edits beta, and the section's poll brings it in while this
  // dialog is still open on generation 1.
  current = row({ name: "beta", address: "b-other.example", generation: 2, incarnationId: "inc-1" });
  await act(async () => {
    await hostsStore.getState().refresh();
  });

  await user.clear(within(dialog).getByLabelText("SSH address"));
  await enterText(user, within(dialog).getByLabelText("SSH address"), "b2.example");
  await user.click(within(dialog).getByRole("button", { name: "Save" }));

  const alert = await within(dialog).findByRole("alert");
  expect(alert.getAttribute("data-reason")).toBe("stale-entry");
  // One attempt, carrying the pair of the row the dialog opened on.
  expect(sentGenerations).toEqual([1]);
});

test("an edit refusal blaming the unrendered name is form-level", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  fake.on("evener/host/update", () => {
    throw new WireError('host "beta": invalid host name', -32602, {
      evenerErrorInfo: "invalidHostField",
      field: "name",
    });
  });
  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("beta");
  await user.click(within(sheet).getByRole("button", { name: "Edit" }));
  const dialog = await screen.findByRole("dialog", { name: "Edit beta" });
  await user.click(within(dialog).getByRole("button", { name: "Save" }));

  const alert = await within(dialog).findByRole("alert");
  expect(alert.textContent).toMatch(/invalid host name/);
  expect(alert.parentElement?.contains(within(dialog).getByLabelText("SSH address"))).toBe(true);
  expect(alert.parentElement?.contains(within(dialog).getByLabelText("Roots"))).toBe(true);
  expect(within(dialog).queryByLabelText("Name")).toBeNull();
});

test("add validation error renders inline", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [] }));
  fake.on("evener/host/add", () => {
    throw new Error("host gamma: invalid host name");
  });
  render(<HostsSection sectionId="hosts" />);
  await user.click(await screen.findByRole("button", { name: "Add host" }));
  await user.type(screen.getByLabelText("Name"), "gamma");
  await enterText(user, screen.getByLabelText("SSH address"), "g.example");
  const dialog = screen.getByRole("dialog");
  await user.click(within(dialog).getByRole("button", { name: "Add host" }));
  expect(await within(dialog).findByRole("alert")).toBeTruthy();
});

test("Connect drives evener/host/attach and fails with retry intact", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  let attaches = 0;
  fake.on("evener/host/attach", () => {
    attaches += 1;
    throw new Error("dial tcp: connection refused");
  });
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Connect" }));
  await waitFor(() => expect(attaches).toBe(1));
  // Retry affordance: the button is back after the failure.
  await waitFor(() => expect(within(betaSheet).getByRole("button", { name: "Connect" })).toBeTruthy());
});

test("a server-reported midAttach row disables Connect", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "beta", address: "b.example", midAttach: true })],
  }));
  render(<HostsSection sectionId="hosts" />);
  // Connect is disabled while the server-side attach is in flight — the same
  // disabled action the local connecting state gets.
  const betaSheet = await openHost("beta");
  const connect = within(betaSheet).getByRole("button", { name: "Connecting…" }) as HTMLButtonElement;
  expect(connect.disabled).toBe(true);
});

test("an external detach converges via the mounted poll: attached -> Connect offered", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const fake = connectReadyFakeClient();
    let detached = false;
    fake.on("evener/host/list", () => ({
      hosts: [
        detached
          ? row({ name: "beta", address: "b.example", attached: false })
          : row({ name: "beta", address: "b.example", attached: true }),
      ],
    }));
    render(<HostsSection sectionId="hosts" />);
    const betaSheet = await openHost("beta");
    expect(within(betaSheet).queryByRole("button", { name: "Connect" })).toBeNull();

    // The host drops out-of-band — a detach this tab observed no action for
    // (the SSH supervisor gave up, another client's remove). No row is
    // mid-attach, so only the pane's mounted poll re-reads the rows
    // (round-4 M3): without it the row stays "online" with no Connect button.
    detached = true;
    await act(() => vi.advanceTimersByTimeAsync(HOST_POLL_MS));

    await waitFor(() => expect(within(betaSheet).getByRole("button", { name: "Connect" })).toBeTruthy());
  } finally {
    vi.useRealTimers();
  }
});

test("remove confirms then calls evener/host/remove", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  // remove's committed arm carries the dedicated removed row, whose shape
  // spells `attached: false` and `midEnsure: false` explicitly.
  fake.on("evener/host/remove", () => ({
    outcome: "committed",
    host: { ...row({ name: "beta" }), removed: true, attached: false, midEnsure: false },
  }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Remove" }));
  const dialog = await screen.findByRole("dialog", { name: /Remove beta/ });
  await user.click(within(dialog).getByRole("button", { name: "Remove" }));
  await waitFor(() => {
    expect(fake.calls.filter((c) => c.method === "evener/host/remove")).toHaveLength(1);
  });
  expect(fake.calls.find((c) => c.method === "evener/host/remove")?.params).toMatchObject({ name: "beta" });
});

test("shows three skeleton lines while the host registry read is pending", () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => new Promise(() => {}));

  render(<HostsSection sectionId="hosts" />);

  expect(screen.getAllByTestId("skeleton-line")).toHaveLength(3);
});

test("load failure shows retry", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => {
    throw new Error("hub unavailable");
  });
  render(<HostsSection sectionId="hosts" />);
  await waitFor(() => expect(statusReasons(document.body)).toEqual(["unavailable"]));
  expect(screen.queryByTestId("empty-state")).toBeNull();
  const reads = () => fake.calls.filter((call) => call.method === "evener/host/list").length;
  const before = reads();
  fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  // Retry re-reads the registry, and the test ends once that read has failed
  // again rather than letting its update land in the next test.
  await waitFor(() => {
    expect(reads()).toBe(before + 1);
    expect(hostsStore.getState().load.phase).toBe("error");
  });
  expect(statusReasons(document.body)).toEqual(["unavailable"]);
});

// A hub-reported failure keeps its own explanation: the store translates the
// error while it is still a WireError, so the notice is not reduced to the
// generic fallback.
test("a hub-reported WireError load failure shows that error's friendly form", async () => {
  const fake = connectReadyFakeClient();
  const err = new WireError("host registry is rebuilding", -32000);
  fake.on("evener/host/list", () => {
    throw err;
  });
  render(<HostsSection sectionId="hosts" />);
  await waitFor(() => expect(statusReasons(document.body)).toEqual(["unavailable"]));
  const notice = document.querySelector('[role="status"][data-reason="unavailable"]');
  expect(notice?.textContent).toContain(friendlyErrorMessage(err));
});

// A client-unreachable rejection's own text is AppwireClient's wiring detail;
// the store keeps only its friendly form.
test("a client-unreachable load failure never shows the client's raw wiring message", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => {
    throw new Error('AppwireClient: cannot call "evener/host/list" while state is "closed"');
  });
  render(<HostsSection sectionId="hosts" />);
  await waitFor(() => expect(statusReasons(document.body)).toEqual(["unavailable"]));
  const notice = document.querySelector('[role="status"][data-reason="unavailable"]');
  expect(notice?.textContent).toMatch(/\S/);
  expect(screen.queryByText(/AppwireClient/i)).toBeNull();
});

test("a server-side mid-attach row settles via the poll: in-progress -> failed re-enables Connect", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const fake = connectReadyFakeClient();
    let settled = false;
    fake.on("evener/host/list", () => ({
      hosts: [
        settled
          ? row({ name: "beta", address: "b.example", lastAttachError: "dial tcp: connection refused" })
          : row({ name: "beta", address: "b.example", midAttach: true }),
      ],
    }));
    render(<HostsSection sectionId="hosts" />);
    const betaSheet = await openHost("beta");
    const connecting = within(betaSheet).getByRole("button", { name: "Connecting…" }) as HTMLButtonElement;
    expect(connecting.disabled).toBe(true);

    // The attach settles out-of-band — the SSH supervisor's background
    // reconnect, another client's Connect — so no local action triggers a
    // refresh. The mid-attach poll re-reads the row.
    settled = true;
    await act(() => vi.advanceTimersByTimeAsync(HOST_POLL_MS));

    // The open sheet follows the live row: Connect re-enables in place.
    await waitFor(() => {
      const connect = within(betaSheet).getByRole("button", { name: "Connect" }) as HTMLButtonElement;
      expect(connect.disabled).toBe(false);
    });
    expect(within(betaSheet).queryByRole("button", { name: "Connecting…" })).toBeNull();
    // The settled attach's own error (the fixture's data) is explained in the
    // open sheet, beside the Connect it re-enabled, not only in the list row.
    await waitFor(() =>
      expect(within(betaSheet).getByRole("alert").textContent).toContain("dial tcp: connection refused"),
    );
  } finally {
    vi.useRealTimers();
  }
});

// The sheet opens with Connect focused. Pressing Enter right away disables it
// while the attach runs; the keyboard must stay on a control inside the sheet
// rather than resting on the disabled button (Chrome drops that to <body>).
test("Enter on the sheet's initially focused Connect keeps focus inside the sheet", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  fake.on("evener/host/attach", () => new Promise(() => {}));
  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("beta");
  const connect = within(sheet).getByRole("button", { name: "Connect" });
  await waitFor(() => expect(document.activeElement).toBe(connect));

  await user.keyboard("{Enter}");
  await waitFor(() => expect((connect as HTMLButtonElement).disabled).toBe(true));
  const active = document.activeElement as HTMLButtonElement | null;
  expect(active !== null && sheet.contains(active)).toBe(true);
  expect(active?.disabled).not.toBe(true);
});

// The list row and the sheet agree on the last attach error: a detached host
// shows it in both, and an attached host - whose stale error no longer
// explains anything - in neither.
test("the row and the sheet show the last attach error under the same rule", async () => {
  const fake = connectReadyFakeClient();
  const staleError = "dial tcp: connection refused";
  fake.on("evener/host/list", () => ({
    hosts: [
      row({ name: "alpha", attached: true, lastAttachError: staleError }),
      row({ name: "beta", attached: false, lastAttachError: staleError }),
    ],
  }));
  render(<HostsSection sectionId="hosts" />);
  await screen.findByText("beta");
  expect(listRowFor("alpha").textContent).not.toContain(staleError);
  expect(listRowFor("beta").textContent).toContain(staleError);

  const alphaSheet = await openHost("alpha");
  expect(alphaSheet.textContent).not.toContain(staleError);
  await closeSheet("alpha");
  const betaSheet = await openHost("beta");
  expect(within(betaSheet).getByRole("alert").textContent).toContain(staleError);
});

// §5.3: a structured attach diagnostic leads with its summary everywhere and
// keeps the raw technical text folded behind the sheet's Technical details.
test("a structured attach diagnostic shows its summary and hides the raw detail until expanded", async () => {
  const fake = connectReadyFakeClient();
  const diagnostic = {
    code: "ssh-host-key",
    summary: 'host "beta"\'s SSH host key could not be verified',
    detail: "sshconn: run failed: exit status 255: Host key verification failed.",
  };
  fake.on("evener/host/list", () => ({
    hosts: [
      row({ name: "beta", attached: false, lastAttachError: diagnostic.summary, lastAttachDiagnostic: diagnostic }),
    ],
  }));
  render(<HostsSection sectionId="hosts" />);
  await screen.findByText("beta");
  expect(listRowFor("beta").textContent).toContain(diagnostic.summary);
  expect(listRowFor("beta").textContent).not.toContain("sshconn:");

  const betaSheet = await openHost("beta");
  expect(within(betaSheet).getByRole("alert").textContent).toContain(diagnostic.summary);
  const attachDisclosure = betaSheet.querySelector('[data-testid="host-attach-diagnostic:beta"]') as HTMLDetailsElement;
  expect(attachDisclosure.open).toBe(false);
  expect(betaSheet.querySelector("pre code")).toBeNull();

  fireEvent.click(attachDisclosure.querySelector("summary")!);
  await waitFor(() => expect(betaSheet.querySelector("pre code")?.textContent).toBe(diagnostic.detail));
  expect(betaSheet.querySelector('[data-testid="host-attach-diagnostic:beta"]')?.getAttribute("open")).not.toBeNull();
});

// --- S14: the Deploy/Restart actions, plan confirmation, and refusals --------

test("a live row offers Deploy and Restart; a tombstone row renders both disabled and they never fire", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "beta", address: "b.example" }), row({ name: "gamma", removed: true })],
  }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  const gammaSheet = await openHost("gamma");
  expect(within(betaSheet).getByRole("button", { name: "Deploy" })).toBeTruthy();
  expect(within(betaSheet).getByRole("button", { name: "Restart" })).toBeTruthy();
  // Registry spec 08 §13: on tombstone rows Connect, Deploy, Restart, Edit and
  // Remove render disabled and never fire.
  const deploy = within(gammaSheet).getByRole("button", { name: "Deploy" }) as HTMLButtonElement;
  const restart = within(gammaSheet).getByRole("button", { name: "Restart" }) as HTMLButtonElement;
  expect(deploy.disabled).toBe(true);
  expect(restart.disabled).toBe(true);
  fireEvent.click(deploy);
  fireEvent.click(restart);
  expect(fake.calls.some((c) => c.method === "evener/host/plan" || c.method === "evener/host/restart")).toBe(false);
});

test("Deploy opens the plan confirmation and renders the controller-minted plan", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  fake.on("evener/host/plan", () => ({ outcome: "planned", plan: planFixture(), token: "tok-1" }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Deploy" }));

  const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
  await waitFor(() => expect(within(dialog).getByText("/srv/evener/evener")).toBeTruthy());
  // Registry spec 08 §13: target host, controller revision, resolved remote
  // target path, whether a restart follows, the running build, and facts
  // freshness from the plan's factsCapturedAt/factsAgeSec.
  expect(within(dialog).getByText("beta")).toBeTruthy();
  expect(within(dialog).getByText("controller-rev-9")).toBeTruthy();
  expect(within(dialog).getByText("yes")).toBeTruthy();
  expect(within(dialog).getByText("1.4.2")).toBeTruthy();
  expect(within(dialog).getByText(/42s ago/)).toBeTruthy();
  expect((within(dialog).getByRole("button", { name: "Deploy" }) as HTMLButtonElement).disabled).toBe(false);
});

test("Deploy confirmation distinguishes remote-installer mutable snapshot tip from pinned release and push plans", async () => {
  const planRows = (dialog: HTMLElement): Array<[string, string]> => {
    const terms = Array.from(dialog.querySelectorAll("dt")).map((el) => el.textContent?.trim() ?? "");
    const defs = Array.from(dialog.querySelectorAll("dd")).map((el) => el.textContent?.trim() ?? "");
    return terms.map((label, i) => [label, defs[i] ?? ""]);
  };

  const renderPlanDialog = async (plan: ReturnType<typeof planFixture>) => {
    const user = userEvent.setup();
    const fake = connectReadyFakeClient();
    fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
    fake.on("evener/host/plan", () => ({ outcome: "planned", token: "tok-plan", plan }));
    const view = render(<HostsSection sectionId="hosts" />);
    const betaSheet = await openHost("beta");
    await user.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
    const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
    await waitFor(() => expect(dialog.querySelectorAll("dt").length).toBeGreaterThan(0));
    const rows = planRows(dialog);
    view.unmount();
    return rows;
  };

  const pushRows = await renderPlanDialog(
    planFixture({ controllerRevision: "controller-rev-9", targetRevision: "controller-rev-9", strategy: "push" }),
  );
  const releaseRows = await renderPlanDialog(
    planFixture({
      controllerRevision: "controller-rev-9",
      targetRevision: "v1.2.3",
      channel: "release",
      strategy: "remote-installer",
    }),
  );
  const snapshotRows = await renderPlanDialog(
    planFixture({
      controllerRevision: "controller-rev-9",
      targetRevision: "abcdef1",
      channel: "snapshot",
      strategy: "remote-installer",
    }),
  );

  // Remote-installer plans surface the install method row that push plans omit.
  const pushLabels = new Set(pushRows.map(([l]) => l));
  const releaseExtraLabels = releaseRows.map(([l]) => l).filter((l) => !pushLabels.has(l));
  expect(releaseExtraLabels.length).toBeGreaterThanOrEqual(3); // method, channel, controller revision

  // Pinned release keeps the same revision label as push and shows the exact pinned revision.
  const pushRevRow = pushRows.find(([, v]) => v === "controller-rev-9");
  const releaseRevRow = releaseRows.find(([, v]) => v === "v1.2.3");
  expect(pushRevRow).toBeDefined();
  expect(releaseRevRow).toBeDefined();
  expect(releaseRevRow?.[0]).toBe(pushRevRow?.[0]);

  // Mutable snapshot shows the observed tip, channel, and controller revision, with a distinct
  // revision label and qualified value signaling the tip can advance before install.
  const snapshotRevRow = snapshotRows.find(([, v]) => v.includes("abcdef1"));
  expect(snapshotRevRow).toBeDefined();
  expect(snapshotRevRow?.[0]).not.toBe(releaseRevRow?.[0]);
  expect(snapshotRevRow?.[1]).not.toBe("abcdef1");
  expect(snapshotRows.some(([, v]) => v === "snapshot")).toBe(true);
  expect(snapshotRows.some(([, v]) => v === "controller-rev-9")).toBe(true);
});

test("Deploy dialog offers explicit legacy SSH upgrade for detached, attached handler-absent, and attached endpoint-migration refusals", async () => {
  for (const scenario of [
    "detached-old-binary",
    "detached-lock-failure",
    "attached-handler-absent",
    "attached-endpoint-migration",
  ] as const) {
    const user = userEvent.setup();
    const fake = connectReadyFakeClient();
    const hostRow =
      scenario === "detached-old-binary"
        ? row({
            name: "paradise-park",
            address: "pp.example",
            attached: false,
            lastAttachDiagnostic: {
              code: "old-remote-binary",
              summary: "Remote hub predates managed endpoints.",
              detail: "sshconn: remote hub endpoint migration required",
            },
          })
        : scenario === "detached-lock-failure"
          ? row({
              name: "paradise-park",
              address: "pp.example",
              attached: false,
              lastAttachDiagnostic: {
                code: "ssh-start-failed",
                summary: "Remote hub failed to start.",
                detail: "sshconn: hub start failed: lock already held",
              },
            })
          : row({ name: "paradise-park", address: "pp.example", attached: true });
    fake.on("evener/host/list", () => ({ hosts: [hostRow] }));
    const planParams: Array<{ name: string; allowLegacyUpgrade?: boolean }> = [];
    fake.on("evener/host/plan", (params) => {
      planParams.push(params);
      if (params.allowLegacyUpgrade) {
        return {
          outcome: "planned",
          token: "tok-legacy-1",
          plan: planFixture({
            host: "paradise-park",
            controllerRevision: "controller-rev-9",
            targetRevision: "controller-rev-9",
            targetPath: "/usr/local/bin/evener",
            strategy: "legacy-ssh-upgrade",
          }),
        };
      }
      const isDetached = scenario === "detached-old-binary" || scenario === "detached-lock-failure";
      const reason = isDetached
        ? "unattached"
        : scenario === "attached-endpoint-migration"
          ? "endpoint-migration"
          : "handler-absent";
      return {
        outcome: "no-token",
        terminal: false,
        staleFacts: {
          reason,
          attached: !isDetached,
          message: "upgrade required",
        },
      };
    });
    const deployCalls: Array<{ name: string; token: string }> = [];
    fake.on("evener/host/deploy", (params) => {
      deployCalls.push(params);
      return { id: "op-legacy-1", clientOperationId: "client-legacy-1", state: "pending" };
    });

    const view = render(<HostsSection sectionId="hosts" />);
    const sheet = await openHost("paradise-park");
    await user.click(within(sheet).getByRole("button", { name: "Deploy" }));
    const dialog = await screen.findByRole("dialog", { name: "Deploy paradise-park" });
    const legacyBtn = await within(dialog).findByRole("button", { name: /legacy/i });
    if (scenario === "detached-old-binary" || scenario === "detached-lock-failure") {
      expect(within(dialog).getByRole("button", { name: /connect/i })).toBeTruthy();
    }
    expect(planParams).toHaveLength(1);
    expect(planParams[0]?.allowLegacyUpgrade).toBeUndefined();
    expect(deployCalls).toHaveLength(0);

    await user.click(legacyBtn);
    await waitFor(() => expect(within(dialog).getByText("/usr/local/bin/evener")).toBeTruthy());
    expect(planParams).toHaveLength(2);
    expect(planParams[1]?.allowLegacyUpgrade).toBe(true);
    expect(deployCalls).toHaveLength(0);

    await user.click(within(dialog).getByRole("button", { name: "Deploy" }));
    await waitFor(() => expect(deployCalls).toHaveLength(1));
    expect(deployCalls[0]?.token).toBe("tok-legacy-1");
    view.unmount();
  }
});

test("the confirmation submits exactly the displayed plan's token and operation ID", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  fake.on("evener/host/plan", () => ({ outcome: "planned", plan: planFixture(), token: "tok-1" }));
  fake.on("evener/host/deploy", () => ({ id: "op-1", clientOperationId: "client-op-1", state: "pending" }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
  await waitFor(() => expect(within(dialog).getByText("/srv/evener/evener")).toBeTruthy());
  await user.click(within(dialog).getByRole("button", { name: "Deploy" }));

  await waitFor(() => expect(fake.calls.filter((c) => c.method === "evener/host/deploy")).toHaveLength(1));
  const call = fake.calls.find((c) => c.method === "evener/host/deploy")!;
  expect(call.params).toMatchObject({ name: "beta", token: "tok-1" });
  expect((call.params as { operationId: string }).operationId).not.toBe("");
  // The started operation closes the confirmation.
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "Deploy beta" })).toBeNull());
});

test("a stale token re-plans and re-renders the confirmation before any retry", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  let plans = 0;
  fake.on("evener/host/plan", () => {
    plans += 1;
    return { outcome: "planned", plan: planFixture({ targetPath: `/t${plans}` }), token: `tok-${plans}` };
  });
  let deploys = 0;
  fake.on("evener/host/deploy", () => {
    deploys += 1;
    if (deploys === 1) {
      throw new WireError('host "beta": the confirmation token expired', -32013, { evenerErrorInfo: "token-expired" });
    }
    return { id: "op-2", clientOperationId: "client-op-2", state: "pending" };
  });
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
  await waitFor(() => expect(within(dialog).getByText("/t1")).toBeTruthy());

  await user.click(within(dialog).getByRole("button", { name: "Deploy" }));

  // §13: deploy rejected the token as stale, so the UI re-plans and re-renders
  // the confirmation from the new response before any retry.
  await waitFor(() => expect(plans).toBe(2));
  await waitFor(() => expect(within(dialog).getByText("/t2")).toBeTruthy());
  expect(within(dialog).getByTestId("host-replan-notice")).toBeTruthy();
  expect(fake.calls.filter((c) => c.method === "evener/host/deploy")).toHaveLength(1);

  // The re-rendered confirmation deploys under the fresh token.
  await user.click(within(dialog).getByRole("button", { name: "Deploy" }));
  await waitFor(() => expect(fake.calls.filter((c) => c.method === "evener/host/deploy")).toHaveLength(2));
  expect(fake.calls.filter((c) => c.method === "evener/host/deploy")[1]!.params).toMatchObject({ token: "tok-2" });
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "Deploy beta" })).toBeNull());
});

test("the no-token unattached arm directs Connect first", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  let plans = 0;
  fake.on("evener/host/plan", () => {
    plans += 1;
    if (plans === 1) {
      return {
        outcome: "no-token",
        staleFacts: {
          message: 'host "beta" is not attached; connect it and plan again',
          attached: false,
          reason: "unattached",
        },
        terminal: false,
      };
    }
    return { outcome: "planned", plan: planFixture(), token: "tok-2" };
  });
  fake.on("evener/host/attach", () => ({ attached: true, host: "beta" }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
  await waitFor(() => expect(within(dialog).getByText(/is not attached; connect it and plan again/)).toBeTruthy());
  // No token was minted, so the confirmation cannot proceed.
  expect((within(dialog).getByRole("button", { name: "Deploy" }) as HTMLButtonElement).disabled).toBe(true);

  await user.click(within(dialog).getByRole("button", { name: "Connect and plan" }));
  await waitFor(() => expect(fake.calls.filter((c) => c.method === "evener/host/attach")).toHaveLength(1));
  await waitFor(() => expect(plans).toBe(2));
  await waitFor(() => expect(within(dialog).getByText("/srv/evener/evener")).toBeTruthy());
});

test("a no-token plan's raw sshconn error hides its raw detail until Technical details is expanded", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const rawMessage = "sshconn: run failed: preflight exited: branch main has uncommitted changes";
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  fake.on("evener/host/plan", () => ({
    outcome: "no-token",
    staleFacts: { message: rawMessage, attached: true, reason: "refresh-failed" },
    terminal: false,
  }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });

  await waitFor(() =>
    expect(within(dialog).getByRole("alert").textContent).toContain("branch main has uncommitted changes"),
  );
  expect(within(dialog).getByRole("alert").textContent).not.toContain("sshconn:");
  const noTokenDisclosure = dialog.querySelector(
    '[data-testid="deploy-no-token-diagnostic:beta"]',
  ) as HTMLDetailsElement;
  expect(noTokenDisclosure.open).toBe(false);
  expect(dialog.querySelector("pre code")).toBeNull();
  expect((within(dialog).getByRole("button", { name: "Deploy" }) as HTMLButtonElement).disabled).toBe(true);

  fireEvent.click(noTokenDisclosure.querySelector("summary")!);
  await waitFor(() => expect(dialog.querySelector("pre code")?.textContent).toBe(rawMessage));
});

test("refresh-failed retries the plan and never offers Connect", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  let plans = 0;
  fake.on("evener/host/plan", () => {
    plans += 1;
    if (plans === 1) {
      return {
        outcome: "no-token",
        staleFacts: {
          message: 'refreshing host "beta"\'s preflight facts failed: ssh timeout',
          attached: true,
          reason: "refresh-failed",
        },
        terminal: false,
      };
    }
    return { outcome: "planned", plan: planFixture(), token: "tok-2" };
  });
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
  await waitFor(() => expect(within(dialog).getByText(/preflight facts failed: ssh timeout/)).toBeTruthy());
  expect(within(dialog).queryByRole("button", { name: /Connect/ })).toBeNull();

  await user.click(within(dialog).getByRole("button", { name: "Retry plan" }));
  await waitFor(() => expect(plans).toBe(2));
  await waitFor(() => expect(within(dialog).getByText("/srv/evener/evener")).toBeTruthy());
});

test("handler-absent surfaces the one-time migration step, never Connect", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  fake.on("evener/host/plan", () => ({
    outcome: "no-token",
    staleFacts: {
      message:
        "host \"beta\"'s hub does not serve the deploy pipeline's running probe yet, so nothing could be probed; upgrade the host's build before planning",
      attached: true,
      reason: "handler-absent",
    },
    terminal: false,
  }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
  await waitFor(() => expect(within(dialog).getByText(/upgrade the host's build before planning/)).toBeTruthy());
  expect(within(dialog).queryByRole("button", { name: /Connect/ })).toBeNull();
  expect(within(dialog).getByRole("button", { name: "Retry plan" })).toBeTruthy();
});

test("handler-absent with nested RPC method-not-found keeps the upgrade explanation inline and folds raw RPC detail", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const rawRefusal =
    "host \"beta\"'s hub predates the deploy pipeline's running probe: remote host does not implement evener/host/running (evener/host/running answered: rpc error -32601: method not found: evener/host/running)";
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  fake.on("evener/host/plan", () => ({
    outcome: "no-token",
    staleFacts: {
      message: rawRefusal,
      attached: true,
      reason: "handler-absent",
    },
    terminal: false,
  }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
  await waitFor(() => expect(within(dialog).getByText(/upgrade the host's build before planning/i)).toBeTruthy());
  expect(dialog.textContent).not.toContain("rpc error -32601");
  expect(within(dialog).queryByText("evener/host/running)")).toBeNull();
  expect(within(dialog).queryByRole("button", { name: /Connect/ })).toBeNull();
  expect(within(dialog).getByRole("button", { name: "Retry plan" })).toBeTruthy();

  await user.click(within(dialog).getByText("Technical details"));
  await waitFor(() => expect(dialog.querySelector("pre code")?.textContent).toBe(rawRefusal));
});

test("remnant-open names the blocking remnant and offers teardown-retry, never Connect or re-plan", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let plans = 0;
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  fake.on("evener/host/plan", () => {
    plans += 1;
    return {
      outcome: "no-token",
      staleFacts: {
        message: 'host "beta" is fenced by an open teardown remnant',
        attached: true,
        reason: "remnant-open",
      },
      terminal: false,
      remnantId: "remnant-7",
    };
  });
  fake.on("evener/host/teardown-retry", () => ({
    outcome: "teardown-complete",
    hostKind: "live",
    host: row({ name: "beta", address: "b.example" }),
    remnantId: "remnant-7",
  }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
  // §13: surfaces the blocking remnantId with a teardown-retry affordance;
  // never Connect, never re-plan (a re-plan mints nothing while the remnant is
  // open).
  await waitFor(() => expect(within(dialog).getByText(/remnant-7/)).toBeTruthy());
  expect(within(dialog).getByText(/fenced by an open teardown remnant/)).toBeTruthy();
  expect(within(dialog).queryByRole("button", { name: /Connect/ })).toBeNull();
  expect(within(dialog).queryByRole("button", { name: /Retry plan/ })).toBeNull();
  expect((within(dialog).getByRole("button", { name: "Deploy" }) as HTMLButtonElement).disabled).toBe(true);

  // Submitting the repair calls teardown-retry with exactly the remnant id and
  // renders the arm it answers.
  await user.click(within(dialog).getByRole("button", { name: "Teardown retry" }));
  await waitFor(() => expect(fake.calls.filter((c) => c.method === "evener/host/teardown-retry")).toHaveLength(1));
  expect(fake.calls.find((c) => c.method === "evener/host/teardown-retry")?.params).toEqual({ remnantId: "remnant-7" });
  await waitFor(() =>
    expect(within(dialog).getByText(/Teardown completed; remnant remnant-7 is resolved\./)).toBeTruthy(),
  );
  // Resolved: re-planning is the allowed next step, and only now.
  await user.click(within(dialog).getByRole("button", { name: "Plan again" }));
  await waitFor(() => expect(plans).toBe(2));
});

test("a terminal no-token reason disables the deploy button and offers no retry", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  fake.on("evener/host/plan", () => ({
    outcome: "no-token",
    staleFacts: {
      message: "the controller is dirty; rebuild from a clean tree before deploying",
      attached: true,
      reason: "controller-dirty",
    },
    terminal: true,
  }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
  await waitFor(() => expect(within(dialog).getByText(/rebuild from a clean tree/)).toBeTruthy());
  // Terminal refusals disable the confirmation; there is no retry affordance.
  expect((within(dialog).getByRole("button", { name: "Deploy" }) as HTMLButtonElement).disabled).toBe(true);
  expect(within(dialog).queryByRole("button", { name: /Retry plan/ })).toBeNull();
  expect(within(dialog).queryByRole("button", { name: /Connect/ })).toBeNull();
});

test("host-busy-operation renders the running operation and offers no bare retry", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  fake.on("evener/host/plan", () => ({ outcome: "planned", plan: planFixture(), token: "tok-1" }));
  fake.on("evener/host/deploy", () => {
    throw new WireError("busy", -32013, { evenerErrorInfo: "host-busy-operation", operationId: "op-42" });
  });
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
  await waitFor(() => expect(within(dialog).getByText("/srv/evener/evener")).toBeTruthy());
  await user.click(within(dialog).getByRole("button", { name: "Deploy" }));

  await waitFor(() =>
    expect(within(dialog).getByText(/Another operation is running on this host \(op-42\)\./)).toBeTruthy(),
  );
  // The open/wait affordance is S15's; this slice shows the concrete refusal
  // and never a bare retry.
  expect(within(dialog).queryByRole("button", { name: "Retry deploy" })).toBeNull();
  expect((within(dialog).getByRole("button", { name: "Deploy" }) as HTMLButtonElement).disabled).toBe(true);
});

test("host-detached offers Connect and re-plan", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  let plans = 0;
  fake.on("evener/host/plan", () => {
    plans += 1;
    return { outcome: "planned", plan: planFixture(), token: `tok-${plans}` };
  });
  fake.on("evener/host/deploy", () => {
    throw new WireError("no live attached channel", -32014, { evenerErrorInfo: "host-detached" });
  });
  fake.on("evener/host/attach", () => ({ attached: true, host: "beta" }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
  await waitFor(() => expect(within(dialog).getByText("/srv/evener/evener")).toBeTruthy());
  await user.click(within(dialog).getByRole("button", { name: "Deploy" }));

  await waitFor(() => expect(refusalReasons(dialog)).toEqual(["host-detached"]));
  await user.click(within(dialog).getByRole("button", { name: "Connect and plan" }));
  await waitFor(() => expect(fake.calls.filter((c) => c.method === "evener/host/attach")).toHaveLength(1));
  await waitFor(() => expect(plans).toBe(2));
});

test("a lost response can be retried under the same operation ID", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  fake.on("evener/host/plan", () => ({ outcome: "planned", plan: planFixture(), token: "tok-1" }));
  let deploys = 0;
  fake.on("evener/host/deploy", () => {
    deploys += 1;
    if (deploys === 1) throw new RequestTimeoutError("no response");
    return { id: "op-1", clientOperationId: "client-op-1", state: "pending" };
  });
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
  await waitFor(() => expect(within(dialog).getByText("/srv/evener/evener")).toBeTruthy());
  await user.click(within(dialog).getByRole("button", { name: "Deploy" }));

  await waitFor(() => expect(refusalReasons(dialog)).toEqual(["unknown"]));
  await user.click(within(dialog).getByRole("button", { name: "Retry deploy" }));
  await waitFor(() => expect(fake.calls.filter((c) => c.method === "evener/host/deploy")).toHaveLength(2));
  const calls = fake.calls.filter((c) => c.method === "evener/host/deploy");
  // §13: a retry after a lost response reuses the same operation ID.
  expect((calls[0]!.params as { operationId: string }).operationId).toBe(
    (calls[1]!.params as { operationId: string }).operationId,
  );
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "Deploy beta" })).toBeNull());
});

test("Restart confirms then submits the intended pair and a client operation ID", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  fake.on("evener/host/restart", () => ({ id: "op-9", clientOperationId: "client-op-9", state: "pending" }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Restart" }));
  const dialog = await screen.findByRole("dialog", { name: "Restart beta?" });
  await user.click(within(dialog).getByRole("button", { name: "Restart" }));

  await waitFor(() => expect(fake.calls.filter((c) => c.method === "evener/host/restart")).toHaveLength(1));
  const call = fake.calls.find((c) => c.method === "evener/host/restart")!;
  const params = call.params as { operationId: string; generation: number; incarnationId: string };
  expect(call.params).toMatchObject({ name: "beta", generation: 1, incarnationId: "inc-1" });
  expect(params.operationId).not.toBe("");
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "Restart beta?" })).toBeNull());
});

test("a restart busy refusal renders concretely and disables its retry", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  fake.on("evener/host/restart", () => {
    throw new WireError("busy", -32013, { evenerErrorInfo: "host-busy-operation", operationId: "op-42" });
  });
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Restart" }));
  const dialog = await screen.findByRole("dialog", { name: "Restart beta?" });
  await user.click(within(dialog).getByRole("button", { name: "Restart" }));

  await waitFor(() =>
    expect(within(dialog).getByText(/Another operation is running on this host \(op-42\)\./)).toBeTruthy(),
  );
  expect((within(dialog).getByRole("button", { name: "Restart" }) as HTMLButtonElement).disabled).toBe(true);
});

test("a restart stale-entry re-reads and retries once with the fresh pair", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "beta", address: "b.example", generation: 4, incarnationId: "inc-4" })],
  }));
  let restarts = 0;
  fake.on("evener/host/restart", () => {
    restarts += 1;
    if (restarts === 1) {
      throw new WireError('host "beta": registration moved; retry', -32013, { evenerErrorInfo: "stale-entry" });
    }
    return { id: "op-10", clientOperationId: "client-op-10", state: "pending" };
  });
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Restart" }));
  const dialog = await screen.findByRole("dialog", { name: "Restart beta?" });
  await user.click(within(dialog).getByRole("button", { name: "Restart" }));

  await waitFor(() => expect(fake.calls.filter((c) => c.method === "evener/host/restart")).toHaveLength(2));
  const calls = fake.calls.filter((c) => c.method === "evener/host/restart");
  expect(calls[1]!.params as { generation: number; incarnationId: string }).toMatchObject({
    generation: 4,
    incarnationId: "inc-4",
  });
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "Restart beta?" })).toBeNull());
});

test("a host-detached restart offers Connect and restart, never a bare repeat", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let advanced = false;
  fake.on("evener/host/list", () => ({
    hosts: [
      {
        ...row({ name: "beta", address: "b.example" }),
        generation: advanced ? 4 : 1,
        incarnationId: advanced ? "inc-4" : "inc-1",
      },
    ],
  }));
  let restarts = 0;
  fake.on("evener/host/restart", () => {
    restarts += 1;
    if (restarts === 1) {
      throw new WireError("no live attached channel", -32014, { evenerErrorInfo: "host-detached" });
    }
    return { id: "op-13", clientOperationId: "client-op-13", state: "pending" };
  });
  fake.on("evener/host/attach", () => ({ attached: true, host: "beta" }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Restart" }));
  const dialog = await screen.findByRole("dialog", { name: "Restart beta?" });
  await user.click(within(dialog).getByRole("button", { name: "Restart" }));

  await waitFor(() => expect(refusalReasons(dialog)).toEqual(["host-detached"]));
  // No bare repeat: the confirm is disabled and the supported recovery is the
  // Connect action.
  expect((within(dialog).getByRole("button", { name: "Restart" }) as HTMLButtonElement).disabled).toBe(true);

  // The registration moved while the host was detached.
  advanced = true;
  await user.click(within(dialog).getByRole("button", { name: "Connect and restart" }));
  await waitFor(() => expect(fake.calls.filter((c) => c.method === "evener/host/attach")).toHaveLength(1));
  // The confirmation is re-seeded against the current pair.
  const confirm = await within(dialog).findByRole("button", { name: "Restart" });
  await waitFor(() => expect((confirm as HTMLButtonElement).disabled).toBe(false));
  await user.click(confirm);

  await waitFor(() => expect(fake.calls.filter((c) => c.method === "evener/host/restart")).toHaveLength(2));
  const second = fake.calls.filter((c) => c.method === "evener/host/restart")[1]!;
  expect(second.params as { generation: number; incarnationId: string }).toMatchObject({
    generation: 4,
    incarnationId: "inc-4",
  });
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "Restart beta?" })).toBeNull());
});

test("the Deploy confirmation cannot submit before a plan is rendered", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  const plans = gateSettlements(fake, "evener/host/plan");
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });

  // The plan is still in flight: there is no confirmed plan to submit.
  await waitFor(() => expect(plans.length).toBe(1));
  expect((within(dialog).getByRole("button", { name: "Deploy" }) as HTMLButtonElement).disabled).toBe(true);

  plans[0]!.resolve({ outcome: "planned", plan: planFixture(), token: "tok-1" });
  await waitFor(() =>
    expect((within(dialog).getByRole("button", { name: "Deploy" }) as HTMLButtonElement).disabled).toBe(false),
  );
});

test("the Restart confirm is disabled while no attempt is seeded, so it can never no-op", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  fake.on("evener/host/restart", () => ({ id: "op-15", clientOperationId: "client-op-15", state: "pending" }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Restart" }));
  const dialog = await screen.findByRole("dialog", { name: "Restart beta?" });
  // No attempt to submit: the confirm is inert (restart() is a no-op without
  // one), exactly as it is on the first frame before the seeding effect runs.
  act(() => {
    hostOpsStore.getState().discardRestart("beta");
  });
  await waitFor(() =>
    expect((within(dialog).getByRole("button", { name: "Restart" }) as HTMLButtonElement).disabled).toBe(true),
  );
  fireEvent.click(within(dialog).getByRole("button", { name: "Restart" }));
  expect(fake.calls.filter((c) => c.method === "evener/host/restart")).toHaveLength(0);
});

test("a surfaced restart stale-entry names the operation, not a plan", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  // The pair never moves, so the single automatic retry refuses stale-entry
  // again and the refusal surfaces in the dialog.
  fake.on("evener/host/restart", () => {
    throw new WireError('host "beta": registration moved; retry', -32013, { evenerErrorInfo: "stale-entry" });
  });
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Restart" }));
  const dialog = await screen.findByRole("dialog", { name: "Restart beta?" });
  await user.click(within(dialog).getByRole("button", { name: "Restart" }));

  await waitFor(() => expect(refusalReasons(dialog)).toEqual(["stale-entry"]));
});

// --- S15: operations polling, progress/terminal render, replay ---------------

// operationRecord is one `evener/host/operations` record (deploy-pipeline spec
// 08b §10).
function operationRecord(overrides: Partial<OperationRecord> = {}): OperationRecord {
  return {
    id: "op-1",
    clientOperationId: "client-op-1",
    host: "beta",
    generation: 1,
    incarnationId: "inc-1",
    kind: "deploy",
    state: "running",
    progress: [],
    createdAt: "2026-09-28T08:00:00Z",
    updatedAt: "2026-09-28T08:00:05Z",
    hostRemoved: false,
    ...overrides,
  };
}

// startDeploy drives one Deploy dialog to a started operation, the row the
// operations poll then tracks.
async function startDeploy(fake: FakeClient): Promise<{ betaSheet: HTMLElement; view: ReturnType<typeof render> }> {
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  fake.on("evener/host/plan", () => ({ outcome: "planned", plan: planFixture(), token: "tok-1" }));
  fake.on("evener/host/deploy", () => ({ id: "op-1", clientOperationId: "client-op-1", state: "pending" }));
  const view = render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  fireEvent.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
  await waitFor(() => expect(within(dialog).getByText("/srv/evener/evener")).toBeTruthy());
  fireEvent.click(within(dialog).getByRole("button", { name: "Deploy" }));
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "Deploy beta" })).toBeNull());
  return { betaSheet, view };
}

/** The `data-state` of the operation a host row shows, or null when it shows none. */
function operationState(hostRow: HTMLElement): string | null {
  return hostRow.querySelector("[data-testid='host-operation']")?.getAttribute("data-state") ?? null;
}

// operationReads counts mounted detail-poll reads (`{name, id}`), excluding
// the one-shot `{latest: true}` hydration read when a host sheet opens.
const operationReads = (fake: FakeClient): number =>
  fake.calls.filter(
    (call) =>
      call.method === "evener/host/operations" && (call.params as { id?: string } | undefined)?.id !== undefined,
  ).length;

/** What the host list's own polite status region announces, as "host:reason"
 * pairs: the list states a host's trouble without the sheet being open. */
function listAnnouncements(): string[] {
  return [...document.querySelectorAll("[role='status'] [data-host][data-reason]")].map(
    (entry) => `${entry.getAttribute("data-host")}:${entry.getAttribute("data-reason")}`,
  );
}

/** The host's row in the list (not its sheet), found by the host's name. */
function listRowFor(name: string): HTMLElement {
  const item = screen.getAllByRole("listitem").find((candidate) => within(candidate).queryByText(name) !== null);
  if (item === undefined) throw new Error(`no list row for ${name}`);
  return item;
}

async function closeSheet(name: string): Promise<void> {
  fireEvent.click(within(screen.getByRole("dialog", { name })).getByRole("button", { name: "Close" }));
  await waitFor(() => expect(screen.queryByRole("dialog", { name })).toBeNull());
}

test("a failed deploy states its reason on the list row and announces it, sheet closed", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const fake = connectReadyFakeClient();
    let record = operationRecord({ state: "running", progress: [{ ts: "t", message: "installing" }] });
    fake.on("evener/host/operations", () => ({ operations: [record] }));
    await startDeploy(fake);
    await closeSheet("beta");
    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS));
    expect(listAnnouncements()).toEqual([]);

    const verbatim = "deploy failed: the remote evener service exited with status 1 after the swap";
    record = operationRecord({ state: "failed", result: { ok: false, message: verbatim } });
    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS));
    await waitFor(() => expect(listAnnouncements()).toEqual(["beta:operation-failed"]));
    expect(listRowFor("beta").textContent).toContain(verbatim);
  } finally {
    vi.useRealTimers();
  }
});

test("reopening a host sheet after journal retention clears the cached failure everywhere", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta" })] }));
  fake.on("evener/host/operations", () => ({ operations: [] }));
  // The failure the store loaded before journal retention passed the record and
  // its tombstone: the sheet's own re-hydrate is the only reader left to ask.
  hostOpsStore.setState({
    operations: {
      beta: {
        id: "op-1",
        clientOperationId: "client-op-1",
        kind: "deploy",
        state: "failed",
        generation: 1,
        incarnationId: "inc-1",
        progress: [],
        fetched: true,
        result: { ok: false, message: "deploy failed" },
      },
    },
  });
  render(<HostsSection sectionId="hosts" />);
  await waitFor(() => expect(listAnnouncements()).toEqual(["beta:operation-failed"]));

  const sheet = await openHost("beta");
  await waitFor(() => expect(listAnnouncements()).toEqual(["beta:operation-unavailable"]));
  // Neither the row's meta line nor the sheet still presents the outcome the
  // hub no longer answers for.
  expect(listRowFor("beta").textContent).not.toContain("deploy failed");
  expect(within(sheet).queryByText("deploy failed")).toBeNull();
});

test("a stopped operation read is announced at the list level, sheet closed", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const fake = connectReadyFakeClient();
    fake.on("evener/host/operations", () => ({
      operations: [operationRecord({ state: "running", progress: [{ ts: "t", message: "installing" }] })],
    }));
    await startDeploy(fake);
    await closeSheet("beta");
    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS));
    await waitFor(() => expect(listRowFor("beta").textContent).toContain("installing"));

    connectionStore.setState({ client: null });
    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS));
    await waitFor(() => expect(listAnnouncements()).toEqual(["beta:operation-unavailable"]));
  } finally {
    vi.useRealTimers();
  }
});

// An open remnant blocks Deploy, so the list has to say so before anyone opens
// the host: the row carries a state the remnant-free twin does not, and the
// list announces it.
test("an open remnant shows on its list row and is announced, without opening the sheet", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "alpha" }), row({ name: "beta", openRemnantId: "remnant-7" })],
  }));
  render(<HostsSection sectionId="hosts" />);
  await screen.findByText("beta");
  await waitFor(() => expect(listAnnouncements()).toEqual(["beta:remnant-open"]));
  const rowState = (name: string) => listRowFor(name).textContent?.replace(name, "");
  expect(rowState("beta")).not.toBe(rowState("alpha"));
});

test("an operation's progress renders on its host row, then its failure renders verbatim", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const fake = connectReadyFakeClient();
    let record = operationRecord({
      state: "running",
      progress: [{ ts: "2026-09-28T08:00:05Z", message: "pushing evener to /srv/evener/evener" }],
    });
    fake.on("evener/host/operations", () => ({ operations: [record] }));
    const { betaSheet } = await startDeploy(fake);

    // The pane's mounted poll reads the started operation and renders its
    // progress on the operation's own row (registry spec 08 §13).
    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS));
    await waitFor(() => expect(within(betaSheet).getByText("pushing evener to /srv/evener/evener")).toBeTruthy());
    expect(operationState(betaSheet)).toBe("running");

    // The operation fails with the worker's 04b error: the row surfaces it
    // VERBATIM — never a rewritten or generic message.
    const verbatim = "deploy failed: the remote evener service exited with status 1 after the swap";
    record = operationRecord({ state: "failed", result: { ok: false, message: verbatim } });
    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS));
    await waitFor(() => expect(within(betaSheet).getByText(verbatim)).toBeTruthy());
    expect(operationState(betaSheet)).toBe("failed");
  } finally {
    vi.useRealTimers();
  }
});

test("a failed operation's structured diagnostic hides its raw detail until Technical details is expanded", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const fake = connectReadyFakeClient();
    const diagnostic = {
      code: "restart-failed",
      summary: 'restarting the hub on host "beta" failed',
      detail: "sshconn: hub restart failed: exit status 1: the process did not come back",
    };
    fake.on("evener/host/operations", () => ({
      operations: [
        operationRecord({ state: "failed", result: { ok: false, message: diagnostic.summary, diagnostic } }),
      ],
    }));
    const { betaSheet } = await startDeploy(fake);
    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS));

    await waitFor(() => expect(within(betaSheet).getByRole("alert").textContent).toContain(diagnostic.summary));
    expect(listRowFor("beta").textContent).toContain(diagnostic.summary);
    expect(listRowFor("beta").textContent).not.toContain("sshconn:");
    const operationDisclosure = betaSheet.querySelector(
      '[data-testid="host-operation-diagnostic:beta"]',
    ) as HTMLDetailsElement;
    expect(operationDisclosure.open).toBe(false);
    expect(betaSheet.querySelector("pre code")).toBeNull();

    fireEvent.click(operationDisclosure.querySelector("summary")!);
    await waitFor(() => expect(betaSheet.querySelector("pre code")?.textContent).toBe(diagnostic.detail));
  } finally {
    vi.useRealTimers();
  }
});

test("a replacement failure starts its Technical details collapsed and an identical re-render keeps it open", async () => {
  const fake = connectReadyFakeClient();
  const first = {
    code: "restart-failed",
    summary: 'restarting the hub on host "beta" failed',
    detail: "sshconn: hub restart failed: exit status 1: the process did not come back",
  };
  const second = {
    code: "ssh-host-key",
    summary: 'host "beta"\'s SSH host key could not be verified',
    detail: "sshconn: run failed: exit status 255: Host key verification failed.",
  };
  let diagnostic = first;
  let address = "b.example";
  fake.on("evener/host/list", () => ({
    hosts: [
      row({
        name: "beta",
        address,
        attached: false,
        lastAttachError: diagnostic.summary,
        lastAttachDiagnostic: diagnostic,
      }),
    ],
  }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  const disclosure = () => betaSheet.querySelector('[data-testid="host-attach-diagnostic:beta"]') as HTMLDetailsElement;
  await waitFor(() => expect(within(betaSheet).getByRole("alert").textContent).toContain(first.summary));
  fireEvent.click(disclosure().querySelector("summary")!);
  await waitFor(() => expect(betaSheet.querySelector("pre code")?.textContent).toBe(first.detail));
  expect(disclosure().open).toBe(true);

  diagnostic = second;
  await act(async () => hostsStore.getState().refresh());
  await waitFor(() => expect(within(betaSheet).getByRole("alert").textContent).toContain(second.summary));
  expect(disclosure().open).toBe(false);
  expect(betaSheet.querySelector("pre code")).toBeNull();

  fireEvent.click(disclosure().querySelector("summary")!);
  await waitFor(() => expect(betaSheet.querySelector("pre code")?.textContent).toBe(second.detail));
  address = "b2.example";
  await act(async () => hostsStore.getState().refresh());
  await waitFor(() => expect(betaSheet.querySelector('[data-field="address"] dd')?.textContent).toBe("b2.example"));
  expect(disclosure().open).toBe(true);
});

test("a legacy raw operation message folds behind Technical details without a structured diagnostic", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const fake = connectReadyFakeClient();
    const raw = 'command "uname -s": run failed: exit status 255: Host key verification failed.';
    fake.on("evener/host/operations", () => ({
      operations: [operationRecord({ state: "failed", result: { ok: false, message: raw } })],
    }));
    const { betaSheet } = await startDeploy(fake);
    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS));

    await waitFor(() =>
      expect(within(betaSheet).getByRole("alert").textContent).toContain("Host key verification failed."),
    );
    expect(listRowFor("beta").textContent).toContain("Host key verification failed.");
    expect(listRowFor("beta").textContent).not.toContain("exit status");
    const operationDisclosure = betaSheet.querySelector(
      '[data-testid="host-operation-diagnostic:beta"]',
    ) as HTMLDetailsElement;
    expect(operationDisclosure.open).toBe(false);
    expect(betaSheet.querySelector("pre code")).toBeNull();

    fireEvent.click(operationDisclosure.querySelector("summary")!);
    await waitFor(() => expect(betaSheet.querySelector("pre code")?.textContent).toBe(raw));
  } finally {
    vi.useRealTimers();
  }
});

test("a replayed operation renders its past terminal outcome, never a fresh Deploying row", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const fake = connectReadyFakeClient();
    fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
    fake.on("evener/host/plan", () => ({ outcome: "planned", plan: planFixture(), token: "tok-1" }));
    // The dedup hit answers the existing record (08b §10): the retry reuses the
    // client operation ID and the hub returns this operation, not a new one.
    fake.on("evener/host/deploy", () => ({ id: "op-1", clientOperationId: "client-op-1", state: "failed" }));
    const verbatim = "deploy failed: the remote service did not come back healthy";
    // A tombstoned replay (S6's `compacted` marker) carries the retained result.
    fake.on("evener/host/operations", () => ({
      operations: [
        {
          ...operationRecord({ state: "failed", result: { ok: false, message: verbatim } }),
          compacted: true,
        } as unknown as OperationRecord,
      ],
    }));
    render(<HostsSection sectionId="hosts" />);
    const betaSheet = await openHost("beta");
    fireEvent.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
    const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
    await waitFor(() => expect(within(dialog).getByText("/srv/evener/evener")).toBeTruthy());
    fireEvent.click(within(dialog).getByRole("button", { name: "Deploy" }));
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Deploy beta" })).toBeNull());

    // The terminal seed is read once for its retained body: the row renders the
    // past outcome, marked as the compacted replay — not a running operation.
    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS));
    await waitFor(() => expect(within(betaSheet).getByText(verbatim)).toBeTruthy());
    expect(operationState(betaSheet)).toBe("failed");
    expect(within(betaSheet).getByTestId("host-operation-replay")).toBeTruthy();
  } finally {
    vi.useRealTimers();
  }
});

test("the mounted poll stops reading once the record is terminal", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const fake = connectReadyFakeClient();
    fake.on("evener/host/operations", () => ({
      operations: [operationRecord({ state: "complete", result: { ok: true, message: "deployed 1.5.0" } })],
    }));
    const { betaSheet } = await startDeploy(fake);

    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS));
    await waitFor(() => expect(within(betaSheet).getByText("Deploy complete")).toBeTruthy());
    const reads = operationReads(fake);
    expect(reads).toBe(1);

    // A terminal record ends the loop: further ticks issue no reads.
    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS * 3));
    expect(operationReads(fake)).toBe(reads);
  } finally {
    vi.useRealTimers();
  }
});

test("unmounting the section stops the operation poll", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const fake = connectReadyFakeClient();
    fake.on("evener/host/operations", () => ({
      operations: [operationRecord({ state: "running", progress: [{ ts: "t", message: "installing" }] })],
    }));
    const { view } = await startDeploy(fake);
    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS));
    await waitFor(() => expect(screen.getByText("installing")).toBeTruthy());

    const reads = operationReads(fake);
    view.unmount();
    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS * 3));
    expect(operationReads(fake)).toBe(reads);
  } finally {
    vi.useRealTimers();
  }
});

test("a stopped read renders a visible progress state on the row, never a silent stall", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const fake = connectReadyFakeClient();
    fake.on("evener/host/operations", () => ({
      operations: [operationRecord({ state: "running", progress: [{ ts: "t", message: "installing" }] })],
    }));
    const { betaSheet } = await startDeploy(fake);
    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS));
    await waitFor(() => expect(within(betaSheet).getByText("installing")).toBeTruthy());

    // The connection drops: the last-known progress stays, and the row says the
    // updates stopped instead of pretending the operation is still reporting.
    connectionStore.setState({ client: null });
    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS));
    await waitFor(() => expect(within(betaSheet).getByRole("alert")).toBeTruthy());
    expect(within(betaSheet).getByText("installing")).toBeTruthy();
  } finally {
    vi.useRealTimers();
  }
});

test("a slow read is not re-issued by later ticks, and still publishes when it lands", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const fake = connectReadyFakeClient();
    fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
    fake.on("evener/host/plan", () => ({ outcome: "planned", plan: planFixture(), token: "tok-1" }));
    fake.on("evener/host/deploy", () => ({ id: "op-1", clientOperationId: "client-op-1", state: "pending" }));
    const settlements: Array<{
      resolve: (value: { operations: OperationRecord[] }) => void;
      reject: (err: unknown) => void;
    }> = [];
    fake.on("evener/host/operations", (params) => {
      if ((params as { latest?: boolean } | undefined)?.latest === true) {
        return { operations: [] };
      }
      return new Promise<{ operations: OperationRecord[] }>((resolve, reject) => {
        settlements.push({ resolve, reject });
      });
    });
    render(<HostsSection sectionId="hosts" />);
    const betaSheet = await openHost("beta");
    fireEvent.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
    const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
    await waitFor(() => expect(within(dialog).getByText("/srv/evener/evener")).toBeTruthy());
    fireEvent.click(within(dialog).getByRole("button", { name: "Deploy" }));
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Deploy beta" })).toBeNull());

    // The first tick's read hangs. Later ticks must not pile more reads on top
    // of it (one outstanding read per operation)...
    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS * 4));
    expect(operationReads(fake)).toBe(1);

    // ...and when it lands, its record still publishes: the tick never issued a
    // newer read that would have starved this one.
    await act(async () => {
      settlements[0]!.resolve({
        operations: [operationRecord({ state: "complete", result: { ok: true, message: "deployed 1.5.0" } })],
      });
    });
    await waitFor(() => expect(within(betaSheet).getByText("deployed 1.5.0")).toBeTruthy());
    expect(within(betaSheet).getByText("Deploy complete")).toBeTruthy();
  } finally {
    vi.useRealTimers();
  }
});

test("an operation from a previous incarnation is not rendered, and still settles", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const fake = connectReadyFakeClient();
    let reCreated = false;
    let record = operationRecord({
      state: "running",
      progress: [{ ts: "t", message: "old incarnation work" }],
    });
    fake.on("evener/host/list", () => ({
      hosts: [
        reCreated
          ? row({ name: "beta", address: "b.example", generation: 9, incarnationId: "inc-9" })
          : row({ name: "beta", address: "b.example" }),
      ],
    }));
    fake.on("evener/host/plan", () => ({ outcome: "planned", plan: planFixture(), token: "tok-1" }));
    fake.on("evener/host/deploy", () => ({ id: "op-1", clientOperationId: "client-op-1", state: "pending" }));
    fake.on("evener/host/operations", () => ({ operations: [record] }));
    render(<HostsSection sectionId="hosts" />);
    const betaSheet = await openHost("beta");
    fireEvent.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
    const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
    await waitFor(() => expect(within(dialog).getByText("/srv/evener/evener")).toBeTruthy());
    fireEvent.click(within(dialog).getByRole("button", { name: "Deploy" }));
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Deploy beta" })).toBeNull());

    // The operation runs on the incarnation the row displays (generation 1):
    // its progress renders.
    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS));
    await waitFor(() => expect(hostOpsStore.getState().operations.beta?.fetched).toBe(true));
    expect(within(betaSheet).getByText("old incarnation work")).toBeTruthy();

    // The name is removed and re-added (a new generation): the old operation
    // no longer belongs to the row and stops rendering...
    reCreated = true;
    await act(() => vi.advanceTimersByTimeAsync(HOST_POLL_MS));
    await waitFor(() => expect(within(betaSheet).queryByText("old incarnation work")).toBeNull());
    expect(operationState(betaSheet)).toBeNull();

    // ...but it is still polled to its terminal state, so the ref can settle
    // and never lingers non-terminal while the name exists.
    record = operationRecord({ state: "failed", result: { ok: false, message: "push failed" } });
    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS));
    await waitFor(() => expect(hostOpsStore.getState().operations.beta?.state).toBe("failed"));
    expect(within(betaSheet).queryByText("old incarnation work")).toBeNull();
    expect(operationState(betaSheet)).toBeNull();
  } finally {
    vi.useRealTimers();
  }
});

test("a dedup hit that is still running does not toast a fresh start", async () => {
  resetToastStoreForTests();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  fake.on("evener/host/plan", () => ({ outcome: "planned", plan: planFixture(), token: "tok-1" }));
  // 08b §10: a fresh create reports `pending`; a dedup hit answers the existing
  // record's actual state — a still-running operation is a replay too.
  fake.on("evener/host/deploy", () => ({ id: "op-1", clientOperationId: "client-op-1", state: "running" }));
  fake.on("evener/host/operations", () => ({ operations: [operationRecord({ state: "running" })] }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  fireEvent.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
  await waitFor(() => expect(within(dialog).getByText("/srv/evener/evener")).toBeTruthy());
  fireEvent.click(within(dialog).getByRole("button", { name: "Deploy" }));
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "Deploy beta" })).toBeNull());

  // An informational replay notice, never the success toast of a fresh start.
  expect(toastKinds()).toEqual(["info"]);
  // The row renders the running operation it adopted.
  expect(operationState(betaSheet)).toBe("running");
});

// --- S16: remnant retry/recover ----------------------------------------------

test("a remnant-gated row carries the teardown-retry affordance and submits its remnantId", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "alpha", address: "a.example" }), row({ name: "beta", openRemnantId: "remnant-7" })],
  }));
  fake.on("evener/host/teardown-retry", () => ({
    outcome: "teardown-complete",
    hostKind: "live",
    host: row({ name: "beta" }),
    remnantId: "remnant-7",
  }));
  render(<HostsSection sectionId="hosts" />);
  const alphaSheet = await openHost("alpha");
  // Only a row whose name holds an open remnant carries the repair.
  expect(within(alphaSheet).queryByRole("button", { name: "Teardown retry" })).toBeNull();

  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Teardown retry" }));
  const dialog = await screen.findByRole("dialog", { name: "Repair remnant remnant-7" });
  await user.click(within(dialog).getByRole("button", { name: "Teardown retry" }));

  await waitFor(() => expect(fake.calls.filter((c) => c.method === "evener/host/teardown-retry")).toHaveLength(1));
  expect(fake.calls.find((c) => c.method === "evener/host/teardown-retry")?.params).toEqual({ remnantId: "remnant-7" });
  await waitFor(() =>
    expect(within(dialog).getByText(/Teardown completed; remnant remnant-7 is resolved\./)).toBeTruthy(),
  );
});

test("a live-attempt busy refusal renders the typed busy with retry-later, never a silent no-op", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", openRemnantId: "remnant-7" })] }));
  fake.on("evener/host/teardown-retry", () => {
    throw new WireError('host "beta" is busy: a live teardown attempt owns the remnant', -32014, {
      evenerErrorInfo: "host-busy-transient",
    });
  });
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Teardown retry" }));
  const dialog = await screen.findByRole("dialog", { name: "Repair remnant remnant-7" });
  await user.click(within(dialog).getByRole("button", { name: "Teardown retry" }));

  await waitFor(() => expect(refusalReasons(dialog)).toEqual(["host-busy-transient"]));
  expect(within(dialog).getByText(/a live teardown attempt owns the remnant/)).toBeTruthy();
  // Retry later is the affordance the busy class earns.
  expect(within(dialog).getByRole("button", { name: "Retry teardown" })).toBeTruthy();
});

test("an escalated row offers the audited recover and collects its attestation", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "beta", openRemnantId: "remnant-7", escalationAgeSec: 7200 })],
  }));
  fake.on("evener/host/teardown-recover", (params) => ({
    outcome: "recovered-cleared",
    remnantId: params.remnantId,
    clearedName: "beta",
    clearedAt: "2026-09-28T09:30:00Z",
    hostKind: "live",
  }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  // §13: past the escalation bound the row carries the recover affordance.
  await user.click(within(betaSheet).getByRole("button", { name: "Recover remnant" }));
  const dialog = await screen.findByRole("dialog", { name: "Repair remnant remnant-7" });

  // The wire's attestation fields, field-for-field (registry spec 08 §11).
  expect((within(dialog).getByLabelText("Statement") as HTMLInputElement).value).toBe("teardown-verified-absent");
  await user.type(within(dialog).getByLabelText("Operator"), "operator-1");
  await user.click(within(dialog).getByRole("button", { name: "Recover remnant" }));

  await waitFor(() => expect(fake.calls.filter((c) => c.method === "evener/host/teardown-recover")).toHaveLength(1));
  const call = fake.calls.find((c) => c.method === "evener/host/teardown-recover")!;
  expect(call.params).toMatchObject({
    remnantId: "remnant-7",
    attestation: { operator: "operator-1", statement: "teardown-verified-absent" },
  });
  // observedAt is prefilled with the operator's current instant (RFC3339).
  expect((call.params as { attestation: { observedAt: string } }).attestation.observedAt).not.toBe("");
  await waitFor(() =>
    expect(
      within(dialog).getByText(/Recovered: cleared remnant remnant-7 for beta at 2026-09-28T09:30:00Z\./),
    ).toBeTruthy(),
  );
});

test("a tombstone row with an open remnant carries the retry affordance while live actions stay disabled", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "beta", removed: true, openRemnantId: "remnant-7", retainedRows: 0 })],
  }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");

  // §13: a tombstone row's live-host actions render disabled (never firing);
  // the remnant repair is its one action.
  expect((within(betaSheet).getByRole("button", { name: "Deploy" }) as HTMLButtonElement).disabled).toBe(true);
  expect((within(betaSheet).getByRole("button", { name: "Restart" }) as HTMLButtonElement).disabled).toBe(true);
  expect(within(betaSheet).queryByRole("button", { name: "Edit" })).toBeNull();
  expect(within(betaSheet).queryByRole("button", { name: "Remove" })).toBeNull();
  expect(within(betaSheet).queryByRole("button", { name: "Connect" })).toBeNull();
  expect(within(betaSheet).getByRole("button", { name: "Teardown retry" })).toBeTruthy();
});

test("a failed retry arm past the escalation bound escalates to the recover affordance", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  // The row was stamped inside the bound (escalationAgeSec absent); the retry
  // arm itself reports the remnant past it, so the escalation must still show.
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", openRemnantId: "remnant-7" })] }));
  fake.on("evener/host/teardown-retry", () => ({
    outcome: "committed-with-teardown-failure",
    hostKind: "live",
    host: row({ name: "beta", openRemnantId: "remnant-7" }),
    remnantId: "remnant-7",
    seam: "update-host",
    escalationAgeSec: 7200,
  }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  expect(within(betaSheet).queryByRole("button", { name: "Recover remnant" })).toBeNull();

  await user.click(within(betaSheet).getByRole("button", { name: "Teardown retry" }));
  const dialog = await screen.findByRole("dialog", { name: "Repair remnant remnant-7" });
  await user.click(within(dialog).getByRole("button", { name: "Teardown retry" }));

  await waitFor(() =>
    expect(
      within(dialog).getByText(/Teardown failed again at update-host; remnant remnant-7 is still open\./),
    ).toBeTruthy(),
  );
  // The failure arm is a result, not a refusal: retry again or escalate.
  expect(within(dialog).getByRole("button", { name: "Retry teardown" })).toBeTruthy();
  expect(within(dialog).getByRole("button", { name: "Recover remnant" })).toBeTruthy();
});

// --- S16 round-1 review fixes -------------------------------------------------

test("a failed retry arm converges the row, so the row-level recover affordance appears", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let escalation: number | undefined;
  fake.on("evener/host/list", () => ({
    hosts: [
      {
        ...row({ name: "beta", openRemnantId: "remnant-7" }),
        ...(escalation === undefined ? {} : { escalationAgeSec: escalation }),
      },
    ],
  }));
  fake.on("evener/host/teardown-retry", () => ({
    outcome: "committed-with-teardown-failure",
    hostKind: "live",
    host: row({ name: "beta", openRemnantId: "remnant-7" }),
    remnantId: "remnant-7",
    seam: "update-host",
  }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  expect(within(betaSheet).queryByRole("button", { name: "Recover remnant" })).toBeNull();

  // The retry ran past the escalation bound: the hub stamps the row the next
  // list read answers, and the FAILURE arm must converge it — otherwise the
  // row-level recover affordance never appears.
  escalation = 7200;
  await user.click(within(betaSheet).getByRole("button", { name: "Teardown retry" }));
  const dialog = await screen.findByRole("dialog", { name: "Repair remnant remnant-7" });
  await user.click(within(dialog).getByRole("button", { name: "Teardown retry" }));

  await waitFor(() => expect(within(betaSheet).getByRole("button", { name: "Recover remnant" })).toBeTruthy());
});

test("the repair dialog follows the live row: an escalation lands while it is open", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let escalation: number | undefined;
  fake.on("evener/host/list", () => ({
    hosts: [
      {
        ...row({ name: "beta", openRemnantId: "remnant-7" }),
        ...(escalation === undefined ? {} : { escalationAgeSec: escalation }),
      },
    ],
  }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Teardown retry" }));
  const dialog = await screen.findByRole("dialog", { name: "Repair remnant remnant-7" });
  expect(within(dialog).queryByRole("button", { name: "Recover remnant" })).toBeNull();

  // The pane's poll learns the remnant passed the escalation bound: the dialog
  // renders the LIVE row, never the click-time snapshot.
  escalation = 7200;
  await act(async () => {
    await hostsStore.getState().refresh();
  });
  await waitFor(() => expect(within(dialog).getByRole("button", { name: "Recover remnant" })).toBeTruthy());
});

test("a different remnant on the name renders neutral, never the previous remnant's refusal", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let remnant = "remnant-7";
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", openRemnantId: remnant })] }));
  fake.on("evener/host/teardown-retry", () => {
    throw new WireError('host "beta" is busy: a live teardown attempt owns the remnant', -32014, {
      evenerErrorInfo: "host-busy-transient",
    });
  });
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Teardown retry" }));
  const first = await screen.findByRole("dialog", { name: "Repair remnant remnant-7" });
  await user.click(within(first).getByRole("button", { name: "Teardown retry" }));
  await waitFor(() => expect(refusalReasons(first)).toEqual(["host-busy-transient"]));

  // A NEW remnant replaces the name's remnant while the dialog is open: the
  // old refusal belongs to the old remnant, and the dialog follows the live row.
  remnant = "remnant-8";
  await act(async () => {
    await hostsStore.getState().refresh();
  });
  const second = await screen.findByRole("dialog", { name: "Repair remnant remnant-8" });
  await waitFor(() => expect(within(second).getByRole("button", { name: "Teardown retry" })).toBeTruthy());
  expect(refusalReasons(second)).toEqual([]);
});

test("the repair dialog closes honestly when the remnant disappears", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let showRemnant = true;
  fake.on("evener/host/list", () => ({
    hosts: [showRemnant ? row({ name: "beta", openRemnantId: "remnant-7" }) : row({ name: "beta" })],
  }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Teardown retry" }));
  expect(await screen.findByRole("dialog", { name: "Repair remnant remnant-7" })).toBeTruthy();

  showRemnant = false;
  await act(async () => {
    await hostsStore.getState().refresh();
  });
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "Repair remnant remnant-7" })).toBeNull());
});

test("the restart surface continues after the remnant resolves, against a fresh pair", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  let fenced = true;
  fake.on("evener/host/restart", () => {
    if (fenced) {
      throw new WireError('host "beta" is fenced by an open teardown remnant', -32013, {
        evenerErrorInfo: "remnant-open",
        remnantId: "remnant-7",
      });
    }
    return { id: "op-9", clientOperationId: "client-op-9", state: "pending" };
  });
  fake.on("evener/host/teardown-retry", () => ({
    outcome: "teardown-complete",
    hostKind: "live",
    host: row({ name: "beta" }),
    remnantId: "remnant-7",
  }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Restart" }));
  const dialog = await screen.findByRole("dialog", { name: "Restart beta?" });
  await user.click(within(dialog).getByRole("button", { name: "Restart" }));
  await waitFor(() => expect(within(dialog).getByText(/remnant-7/)).toBeTruthy());
  expect((within(dialog).getByRole("button", { name: "Restart" }) as HTMLButtonElement).disabled).toBe(true);

  await user.click(within(dialog).getByRole("button", { name: "Teardown retry" }));
  await waitFor(() =>
    expect(within(dialog).getByText(/Teardown completed; remnant remnant-7 is resolved\./)).toBeTruthy(),
  );

  // The continuation re-seeds the confirmation against a freshly read pair,
  // under a fresh operation ID — never an empty action row.
  fenced = false;
  await user.click(within(dialog).getByRole("button", { name: "Continue restart" }));
  await waitFor(() =>
    expect((within(dialog).getByRole("button", { name: "Restart" }) as HTMLButtonElement).disabled).toBe(false),
  );
  await user.click(within(dialog).getByRole("button", { name: "Restart" }));
  await waitFor(() => expect(fake.calls.filter((c) => c.method === "evener/host/restart")).toHaveLength(2));
  const calls = fake.calls.filter((c) => c.method === "evener/host/restart");
  expect((calls[0]!.params as { operationId: string }).operationId).not.toBe(
    (calls[1]!.params as { operationId: string }).operationId,
  );
});

test("a row whose remnant id is empty carries no repair affordance", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", openRemnantId: "" })] }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  expect(within(betaSheet).queryByRole("button", { name: "Teardown retry" })).toBeNull();
  expect(within(betaSheet).queryByRole("button", { name: "Recover remnant" })).toBeNull();
});

test("closing the repair dialog drops its refusal, so a later opening starts clean", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", openRemnantId: "remnant-7" })] }));
  fake.on("evener/host/teardown-retry", () => {
    throw new WireError('host "beta" is busy: a live teardown attempt owns the remnant', -32014, {
      evenerErrorInfo: "host-busy-transient",
    });
  });
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Teardown retry" }));
  let dialog = await screen.findByRole("dialog", { name: "Repair remnant remnant-7" });
  await user.click(within(dialog).getByRole("button", { name: "Teardown retry" }));
  await waitFor(() => expect(refusalReasons(dialog)).toEqual(["host-busy-transient"]));

  // The dialog renders its panel close control and the footer Close: both call
  // the same onClose, which owns the repair-state clear.
  const closes = within(dialog).getAllByRole("button", { name: "Close" });
  await user.click(closes[closes.length - 1]!);
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "Repair remnant remnant-7" })).toBeNull());
  expect(hostOpsStore.getState().repairs.beta).toBeUndefined();

  await user.click(within(betaSheet).getByRole("button", { name: "Teardown retry" }));
  dialog = await screen.findByRole("dialog", { name: "Repair remnant remnant-7" });
  expect(refusalReasons(dialog)).toEqual([]);
  expect(within(dialog).getByRole("button", { name: "Teardown retry" })).toBeTruthy();
});

test("closing the deploy dialog drops its remnant repair state", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  fake.on("evener/host/plan", () => ({
    outcome: "no-token",
    staleFacts: {
      message: 'host "beta" is fenced by an open teardown remnant',
      attached: true,
      reason: "remnant-open",
    },
    terminal: false,
    remnantId: "remnant-7",
  }));
  fake.on("evener/host/teardown-retry", () => {
    throw new WireError('host "beta" is busy: a live teardown attempt owns the remnant', -32014, {
      evenerErrorInfo: "host-busy-transient",
    });
  });
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
  await waitFor(() => expect(within(dialog).getByText(/remnant-7/)).toBeTruthy());
  await user.click(within(dialog).getByRole("button", { name: "Teardown retry" }));
  await waitFor(() => expect(refusalReasons(dialog)).toEqual(["host-busy-transient"]));
  expect(hostOpsStore.getState().repairs.beta).toBeDefined();

  await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "Deploy beta" })).toBeNull());
  expect(hostOpsStore.getState().repairs.beta).toBeUndefined();
});

// --- S16 round-2 review fixes -------------------------------------------------

test("a resolved remnant's state never suppresses a new remnant's repair", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let remnant = "remnant-7";
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", openRemnantId: remnant })] }));
  fake.on("evener/host/teardown-retry", () => ({
    outcome: "teardown-complete",
    hostKind: "live",
    host: row({ name: "beta" }),
    remnantId: "remnant-7",
  }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Teardown retry" }));
  const dialog = await screen.findByRole("dialog", { name: "Repair remnant remnant-7" });
  await user.click(within(dialog).getByRole("button", { name: "Teardown retry" }));
  await waitFor(() =>
    expect(within(dialog).getByText(/Teardown completed; remnant remnant-7 is resolved\./)).toBeTruthy(),
  );

  // A NEW remnant opens on the name while the resolved arm is still stored:
  // the controls must render the new remnant's own state, never the stale arm.
  remnant = "remnant-8";
  await act(async () => {
    await hostsStore.getState().refresh();
  });
  const second = await screen.findByRole("dialog", { name: "Repair remnant remnant-8" });
  expect(within(second).queryByText(/remnant-7 is resolved/)).toBeNull();
  expect(within(second).getByRole("button", { name: "Teardown retry" })).toBeTruthy();
});

test("a dialog whose remnant disappeared does not auto-open for a later remnant", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let remnant: string | undefined = "remnant-7";
  fake.on("evener/host/list", () => ({
    hosts: [remnant === undefined ? row({ name: "beta" }) : row({ name: "beta", openRemnantId: remnant })],
  }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Teardown retry" }));
  expect(await screen.findByRole("dialog", { name: "Repair remnant remnant-7" })).toBeTruthy();

  // The remnant disappears: the dialog unmounts and must not stay armed.
  remnant = undefined;
  await act(async () => {
    await hostsStore.getState().refresh();
  });
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "Repair remnant remnant-7" })).toBeNull());

  // A later remnant on the name must not re-open the dialog by itself.
  remnant = "remnant-8";
  await act(async () => {
    await hostsStore.getState().refresh();
  });
  await waitFor(() => expect(within(betaSheet).getByRole("button", { name: "Teardown retry" })).toBeTruthy());
  expect(screen.queryByRole("dialog", { name: /Repair remnant/ })).toBeNull();
});

test("a resolved remnant's inline state never suppresses a new remnant's repair", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  let plans = 0;
  fake.on("evener/host/plan", () => {
    plans += 1;
    return {
      outcome: "no-token",
      staleFacts: {
        message: 'host "beta" is fenced by an open teardown remnant',
        attached: true,
        reason: "remnant-open",
      },
      terminal: false,
      remnantId: plans === 1 ? "remnant-7" : "remnant-8",
    };
  });
  fake.on("evener/host/teardown-retry", () => ({
    outcome: "teardown-complete",
    hostKind: "live",
    host: row({ name: "beta" }),
    remnantId: "remnant-7",
  }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
  await waitFor(() => expect(within(dialog).getByText(/remnant-7/)).toBeTruthy());
  await user.click(within(dialog).getByRole("button", { name: "Teardown retry" }));
  await waitFor(() =>
    expect(within(dialog).getByText(/Teardown completed; remnant remnant-7 is resolved\./)).toBeTruthy(),
  );

  // The re-plan answers a NEW remnant while the resolved arm is still stored:
  // the inline controls must render the new remnant's own state, never the
  // stale arm (which would show "resolved" and offer nothing to do).
  await user.click(within(dialog).getByRole("button", { name: "Plan again" }));
  await waitFor(() => expect(within(dialog).getByText(/remnant-8/)).toBeTruthy());
  expect(within(dialog).queryByText(/remnant-7 is resolved/)).toBeNull();
  expect(within(dialog).getByRole("button", { name: "Teardown retry" })).toBeTruthy();
});

test("a refusal that forbids recovery never offers the recover escalation", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "beta", openRemnantId: "remnant-7", escalationAgeSec: 7200 })],
  }));
  fake.on("evener/host/teardown-retry", () => {
    throw new WireError('teardown remnant "remnant-7" is unknown or purged', -32001, {
      evenerErrorInfo: "teardown-unknown-key",
      remnantId: "remnant-7",
    });
  });
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Teardown retry" }));
  const dialog = await screen.findByRole("dialog", { name: "Repair remnant remnant-7" });
  await user.click(within(dialog).getByRole("button", { name: "Teardown retry" }));

  await waitFor(() => expect(within(dialog).getByText(/does not know teardown remnant remnant-7/)).toBeTruthy());
  // Both repairs name an id the hub has already refused: neither is offered.
  expect(within(dialog).queryByRole("button", { name: "Retry teardown" })).toBeNull();
  expect(within(dialog).queryByRole("button", { name: "Recover remnant" })).toBeNull();
});

test("a successful recovery leaves the attestation form and shows the continuation", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "beta", address: "b.example", openRemnantId: "remnant-7", escalationAgeSec: 7200 })],
  }));
  fake.on("evener/host/restart", () => {
    throw new WireError('host "beta" is fenced by an open teardown remnant', -32013, {
      evenerErrorInfo: "remnant-open",
      remnantId: "remnant-7",
    });
  });
  fake.on("evener/host/teardown-recover", (params) => ({
    outcome: "recovered-cleared",
    remnantId: params.remnantId,
    clearedName: "beta",
    clearedAt: "2026-09-28T09:30:00Z",
    hostKind: "live",
  }));
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Restart" }));
  const dialog = await screen.findByRole("dialog", { name: "Restart beta?" });
  await user.click(within(dialog).getByRole("button", { name: "Restart" }));
  await waitFor(() => expect(within(dialog).getByText(/remnant-7/)).toBeTruthy());

  await user.click(within(dialog).getByRole("button", { name: "Recover remnant" }));
  await user.type(within(dialog).getByLabelText("Operator"), "operator-1");
  await user.click(within(dialog).getByRole("button", { name: "Recover remnant" }));
  await waitFor(() =>
    expect(
      within(dialog).getByText(/Recovered: cleared remnant remnant-7 for beta at 2026-09-28T09:30:00Z\./),
    ).toBeTruthy(),
  );

  // The form is gone and the continuation is offered, not a stuck form.
  expect(within(dialog).queryByLabelText("Statement")).toBeNull();
  expect(within(dialog).getByRole("button", { name: "Continue restart" })).toBeTruthy();
});

test("a refused recovery resumes the recovery with its attestation, never a bare teardown retry", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "beta", openRemnantId: "remnant-7", escalationAgeSec: 7200 })],
  }));
  let recovers = 0;
  fake.on("evener/host/teardown-recover", (params) => {
    recovers += 1;
    if (recovers === 1) {
      throw new WireError('host "beta" is busy: a live teardown attempt owns the remnant', -32014, {
        evenerErrorInfo: "host-busy-transient",
      });
    }
    return {
      outcome: "recovered-cleared",
      remnantId: params.remnantId,
      clearedName: "beta",
      clearedAt: "2026-09-28T09:30:00Z",
      hostKind: "live",
    };
  });
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Recover remnant" }));
  const dialog = await screen.findByRole("dialog", { name: "Repair remnant remnant-7" });
  await user.type(within(dialog).getByLabelText("Operator"), "operator-1");
  await user.click(within(dialog).getByRole("button", { name: "Recover remnant" }));
  await waitFor(() => expect(refusalReasons(dialog)).toEqual(["host-busy-transient"]));

  // Cancel the form: the retry affordance resumes the RECOVERY (with the
  // attestation it already collected), never a bare teardown retry.
  await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
  expect(within(dialog).queryByRole("button", { name: "Retry teardown" })).toBeNull();
  await user.click(within(dialog).getByRole("button", { name: "Retry recovery" }));
  await waitFor(() => expect(recovers).toBe(2));
  await waitFor(() => expect(within(dialog).getByText(/Recovered: cleared remnant remnant-7 for beta/)).toBeTruthy());
  expect(fake.calls.filter((c) => c.method === "evener/host/teardown-retry")).toHaveLength(0);
});

// --- S16 round-3 review fixes -------------------------------------------------

test("a resolved repair still offers its continuation after a later poll", async () => {
  vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
  try {
    const fake = connectReadyFakeClient();
    let plans = 0;
    fake.on("evener/host/list", () => ({
      hosts: [row({ name: "beta", address: "b.example", openRemnantId: "remnant-7" })],
    }));
    fake.on("evener/host/operations", () => ({
      operations: [operationRecord({ state: "running" })],
    }));
    fake.on("evener/host/plan", () => {
      plans += 1;
      if (plans === 1) return { outcome: "planned", plan: planFixture(), token: "tok-1" };
      return {
        outcome: "no-token",
        staleFacts: {
          message: 'host "beta" is fenced by an open teardown remnant',
          attached: true,
          reason: "remnant-open",
        },
        terminal: false,
        remnantId: "remnant-7",
      };
    });
    fake.on("evener/host/deploy", () => ({ id: "op-1", clientOperationId: "client-op-1", state: "pending" }));
    fake.on("evener/host/teardown-retry", () => ({
      outcome: "teardown-complete",
      hostKind: "live",
      host: row({ name: "beta" }),
      remnantId: "remnant-7",
    }));
    render(<HostsSection sectionId="hosts" />);
    const betaSheet = await openHost("beta");

    // A tracked operation exists (the deploy the row's dialog started).
    fireEvent.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
    let dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
    await waitFor(() => expect(within(dialog).getByText("/srv/evener/evener")).toBeTruthy());
    fireEvent.click(within(dialog).getByRole("button", { name: "Deploy" }));
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Deploy beta" })).toBeNull());
    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS));
    await waitFor(() => expect(hostOpsStore.getState().operations.beta?.fetched).toBe(true));

    // The next plan refuses on the remnant: repair it from the inline controls.
    fireEvent.click(within(betaSheet).getByRole("button", { name: "Deploy" }));
    dialog = await screen.findByRole("dialog", { name: "Deploy beta" });
    await waitFor(() => expect(within(dialog).getByText(/remnant-7/)).toBeTruthy());
    fireEvent.click(within(dialog).getByRole("button", { name: "Teardown retry" }));
    await waitFor(() =>
      expect(within(dialog).getByText(/Teardown completed; remnant remnant-7 is resolved\./)).toBeTruthy(),
    );
    expect(within(dialog).getByRole("button", { name: "Plan again" })).toBeTruthy();

    await act(() => vi.advanceTimersByTimeAsync(OPERATION_POLL_MS));
    expect(within(dialog).getByRole("button", { name: "Plan again" })).toBeTruthy();
  } finally {
    vi.useRealTimers();
  }
});

test("a teardown-unknown-key refusal offers a re-read path out, not a dead end", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let lists = 0;
  fake.on("evener/host/list", () => {
    lists += 1;
    return { hosts: [row({ name: "beta", openRemnantId: "remnant-7" })] };
  });
  fake.on("evener/host/teardown-retry", () => {
    throw new WireError('teardown remnant "remnant-7" is unknown or purged', -32001, {
      evenerErrorInfo: "teardown-unknown-key",
      remnantId: "remnant-7",
    });
  });
  render(<HostsSection sectionId="hosts" />);
  const betaSheet = await openHost("beta");
  await user.click(within(betaSheet).getByRole("button", { name: "Teardown retry" }));
  const dialog = await screen.findByRole("dialog", { name: "Repair remnant remnant-7" });
  await user.click(within(dialog).getByRole("button", { name: "Teardown retry" }));
  await waitFor(() => expect(within(dialog).getByText(/does not know teardown remnant remnant-7/)).toBeTruthy());

  const before = lists;
  await user.click(within(dialog).getByRole("button", { name: "Re-read host list" }));
  await waitFor(() => expect(lists).toBeGreaterThan(before));
  // The refusal is dropped with the re-read, so the operator can retry the id
  // the list still names instead of closing and reopening into it.
  await waitFor(() => expect(within(dialog).getByRole("button", { name: "Teardown retry" })).toBeTruthy());
});

// The row's meta is one truncated line, so the sheet carries the host's facts
// in full: a long address must be readable once the host is opened.
test("the host sheet lists the host's retained facts in full", async () => {
  const fake = connectReadyFakeClient();
  const longAddress = `deploy-target-${"x".repeat(80)}.internal.example:2222`;
  fake.on("evener/host/list", () => ({
    hosts: [
      row({ name: "beta", address: longAddress, hubVersion: "9.9.9", os: "linux", arch: "arm64", origin: "hub.toml" }),
    ],
  }));
  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("beta");
  const field = (name: string) => sheet.querySelector(`[data-field="${name}"] dd`)?.textContent;
  expect(field("address")).toBe(longAddress);
  expect(field("hub-version")).toContain("9.9.9");
  expect(field("platform")).toContain("linux");
  expect(field("platform")).toContain("arm64");
  expect(field("origin")).toBe("hub.toml");
});

test("opening a host sheet without a locally tracked operation loads the host's saved latest failure", async () => {
  const fake = connectReadyFakeClient();
  const detail = "sshconn: hub restart failed: selected owner evidence missing";
  const summary = 'host "m5max" runs a different binary than configured';
  const opCalls: unknown[] = [];
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "m5max", address: "m5max.example", attached: true, generation: 2, incarnationId: "inc-2" })],
  }));
  fake.on("evener/host/operations", (params) => {
    opCalls.push(params);
    return {
      operations: [
        {
          id: "op-20",
          clientOperationId: "client-20",
          host: "m5max",
          generation: 2,
          incarnationId: "inc-2",
          kind: "deploy",
          state: "failed",
          progress: [],
          result: {
            ok: false,
            message: summary,
            diagnostic: {
              code: "evener-path-mismatch",
              summary,
              detail,
            },
          },
          createdAt: "2026-11-28T08:00:00Z",
          updatedAt: "2026-11-28T08:05:00Z",
          hostRemoved: false,
        },
      ],
    };
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("m5max");

  await waitFor(() => expect(within(sheet).getByTestId("host-operation")).toBeTruthy());
  expect(opCalls).toContainEqual({ name: "m5max", latest: true, limit: 200 });
  expect(within(sheet).getByRole("alert").textContent).toBe(summary);
  const disclosure = sheet.querySelector('[data-testid="host-operation-diagnostic:m5max"]') as HTMLDetailsElement;
  expect(disclosure.open).toBe(false);
  expect(sheet.querySelector("pre code")).toBeNull();

  fireEvent.click(disclosure.querySelector("summary")!);
  await waitFor(() => expect(sheet.querySelector("pre code")?.textContent).toBe(detail));
});

test("a Connect refusal inside DeployDialog folds raw sshconn details behind Technical details", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const rawAttachError =
    'host attach deploy failed: sshconn: deployed build is not stamped by this controller: host "flower-garden" still reports version "oldsha" after this controller deployed its build, want "newsha"; the build the host now holds was not built from this controller\'s tree — set -deploy-binary <path>';
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "flower-garden", address: "fg.example", attached: false })],
  }));
  fake.on("evener/host/plan", () => ({
    outcome: "no-token",
    staleFacts: { message: 'host "flower-garden" is not attached', attached: false, reason: "unattached" },
    terminal: false,
  }));
  fake.on("evener/host/attach", () => {
    throw new WireError(rawAttachError, -32001, { evenerErrorInfo: "hub-launch-failed" });
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("flower-garden");
  await user.click(within(sheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy flower-garden" });
  await waitFor(() => expect(within(dialog).getByRole("button", { name: "Connect and plan" })).toBeTruthy());

  await user.click(within(dialog).getByRole("button", { name: "Connect and plan" }));
  await waitFor(() => expect(within(dialog).getByRole("alert").textContent).not.toContain("sshconn:"));
  expect(within(dialog).getByRole("alert").textContent).not.toContain("set -deploy-binary");
  expect(within(dialog).getByRole("alert").getAttribute("data-reason")).toBe("unknown");
  const disclosure = dialog.querySelector(
    '[data-testid="deploy-error-diagnostic:flower-garden"]',
  ) as HTMLDetailsElement;
  expect(disclosure).not.toBeNull();
  expect(disclosure.open).toBe(false);
  expect(dialog.querySelector("pre code")).toBeNull();
  expect(within(dialog).getByRole("button", { name: "Connect and plan" })).toBeTruthy();

  fireEvent.click(disclosure.querySelector("summary")!);
  await waitFor(() => expect(dialog.querySelector("pre code")?.textContent).toBe(rawAttachError));
});

test("connecting a detached host replaces a previously loaded failed operation with the newer persisted record", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let attached = false;
  let latestRecord = operationRecord({
    id: "op-1",
    host: "m5max",
    generation: 2,
    incarnationId: "inc-2",
    state: "failed",
    result: {
      ok: false,
      message: "old provisioning failure",
      diagnostic: { code: "deploy-failed", summary: "old provisioning failure", detail: "raw old detail" },
    },
  });
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "m5max", address: "m5max.example", attached, generation: 2, incarnationId: "inc-2" })],
  }));
  fake.on("evener/host/operations", () => ({ operations: [latestRecord] }));
  fake.on("evener/host/attach", () => {
    attached = true;
    latestRecord = operationRecord({
      id: "op-2",
      host: "m5max",
      generation: 2,
      incarnationId: "inc-2",
      state: "complete",
      result: { ok: true, message: "operation complete" },
    });
    return { attached: true, host: "m5max" };
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("m5max");
  await waitFor(() => expect(within(sheet).getByRole("alert").textContent).toBe("old provisioning failure"));

  await user.click(within(sheet).getByRole("button", { name: "Connect" }));
  await waitFor(() => expect(operationState(sheet)).toBe("complete"));
  expect(within(sheet).queryByText("old provisioning failure")).toBeNull();
});

test("a failed Connect toast on HostSheet shows only the concise summary, not the raw sshconn refusal", async () => {
  resetToastStoreForTests();
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const rawAttachError =
    'host attach deploy failed: sshconn: deployed build is not stamped by this controller: host "flower-garden" still reports version "oldsha" after this controller deployed its build, want "newsha"; set -deploy-binary <path>';
  const canonicalSummary = "host build verification failed after deploy";
  let listCalls = 0;
  fake.on("evener/host/list", () => {
    listCalls += 1;
    return {
      hosts: [
        row({
          name: "flower-garden",
          address: "fg.example",
          attached: false,
          ...(listCalls > 1
            ? {
                lastAttachError: canonicalSummary,
                lastAttachDiagnostic: {
                  code: "deploy-failed",
                  summary: canonicalSummary,
                  detail: rawAttachError,
                },
              }
            : {}),
        }),
      ],
    };
  });
  fake.on("evener/host/attach", () => {
    throw new WireError(rawAttachError, -32001, { evenerErrorInfo: "hub-launch-failed" });
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("flower-garden");
  await user.click(within(sheet).getByRole("button", { name: "Connect" }));
  await waitFor(() => expect(toastKinds()).toEqual(["error"]));
  const toastText = getToasts()[0]?.text ?? "";
  expect(toastText).toContain("flower-garden");
  expect(toastText).toContain(canonicalSummary);
  expect(toastText).not.toContain("host attach deploy failed");
  expect(toastText).not.toContain("set -deploy-binary");
  // The refreshed sheet renders the canonical summary inline and keeps raw
  // text folded behind Technical details.
  expect(within(sheet).getByText(canonicalSummary)).toBeTruthy();
  expect(sheet.textContent).not.toContain("set -deploy-binary");
});

test("a failed Connect toast falls back to normalizing the raw RPC refusal when the row carries no diagnostic", async () => {
  resetToastStoreForTests();
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const rawAttachError =
    'host attach deploy failed: sshconn: deployed build is not stamped by this controller: host "flower-garden" still reports version "oldsha" after this controller deployed its build, want "newsha"; set -deploy-binary <path>';
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "flower-garden", address: "fg.example", attached: false })],
  }));
  fake.on("evener/host/attach", () => {
    throw new WireError(rawAttachError, -32001, { evenerErrorInfo: "hub-launch-failed" });
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("flower-garden");
  await user.click(within(sheet).getByRole("button", { name: "Connect" }));
  await waitFor(() => expect(toastKinds()).toEqual(["error"]));
  const toastText = getToasts()[0]?.text ?? "";
  expect(toastText).toContain("flower-garden");
  expect(toastText).not.toContain("host attach deploy failed");
  expect(toastText).not.toContain("set -deploy-binary");
});

test("HostSheet reissues latest-operation hydration when a reconnecting connection recovers", async () => {
  const fake = connectReadyFakeClient();
  const savedSummary = "saved deploy failure on m5max";
  const savedDetail = 'sshconn: deploy failed: host "m5max" push /opt/evener: exit status 1: disk full';
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "m5max", address: "m5.example", attached: true, generation: 2, incarnationId: "inc-2" })],
  }));
  let allowOperations = false;
  fake.on("evener/host/operations", () => {
    if (!allowOperations) throw new Error("socket reconnecting");
    return {
      operations: [
        operationRecord({
          id: "op-9",
          host: "m5max",
          generation: 2,
          incarnationId: "inc-2",
          state: "failed",
          result: {
            ok: false,
            message: savedSummary,
            diagnostic: { code: "deploy-failed", summary: savedSummary, detail: savedDetail },
          },
        }),
      ],
    };
  });

  render(<HostsSection sectionId="hosts" />);
  await screen.findByText("m5max");

  // Drop into reconnecting before opening the host sheet.
  act(() => {
    connectionStore.setState({ state: "reconnecting" });
  });
  const sheet = await openHost("m5max");
  expect(within(sheet).queryByTestId("host-operation")).toBeNull();

  // Recover the connection without changing the host's registration pair.
  allowOperations = true;
  act(() => {
    connectionStore.setState({ state: "ready" });
  });
  await waitFor(() => expect(within(sheet).getByTestId("host-operation")).toBeTruthy());
  expect(within(sheet).getByRole("alert").textContent).toBe(savedSummary);
  expect(sheet.textContent).not.toContain("disk full");
});

test("DeployDialog Connect-and-plan folds raw sshconn deploy push failures behind Technical details", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const rawPushFailure =
    'host attach deploy failed: sshconn: deploy failed: host "m5max" push /opt/evener/evener: run failed: exit status 1: mv: permission denied';
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "m5max", address: "m5.example", attached: false })],
  }));
  fake.on("evener/host/plan", () => ({
    outcome: "no-token",
    staleFacts: { message: 'host "m5max" is not attached', attached: false, reason: "unattached" },
    terminal: false,
  }));
  fake.on("evener/host/attach", () => {
    throw new WireError(rawPushFailure, -32001, { evenerErrorInfo: "hub-launch-failed" });
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("m5max");
  await user.click(within(sheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy m5max" });
  await user.click(await within(dialog).findByRole("button", { name: "Connect and plan" }));

  const alert = await within(dialog).findByRole("alert");
  expect(alert.textContent).toContain("push /opt/evener/evener");
  expect(alert.textContent).not.toContain("deploy failed:");
  expect(alert.textContent).not.toContain("exit status 1");
  expect(alert.textContent).not.toContain("permission denied");
  expect(within(dialog).getByRole("button", { name: "Connect and plan" })).toBeTruthy();

  const disclosure = dialog.querySelector('[data-testid="deploy-error-diagnostic:m5max"]') as HTMLDetailsElement;
  expect(disclosure).not.toBeNull();
  expect(disclosure.open).toBe(false);
  fireEvent.click(disclosure.querySelector("summary")!);
  await waitFor(() => expect(dialog.querySelector("pre code")?.textContent).toBe(rawPushFailure));
});

test("DeployDialog Connect-and-plan surfaces the refreshed row's structured ssh-host-key diagnostic inline", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const rawHostKeyErr =
    'remote hub unavailable: m5max: sshconn: ssh channel start failed: host "m5max" preflight: exit status 255: Host key verification failed.';
  const structuredSummary =
    'SSH host key for "m5max" could not be verified; verify the server key and update the controller account\'s known_hosts.';
  const structuredDiag = {
    code: "ssh-host-key",
    summary: structuredSummary,
    detail: rawHostKeyErr,
  };
  let attachFailed = false;
  fake.on("evener/host/list", () => ({
    hosts: [
      row({
        name: "m5max",
        address: "m5.example",
        attached: false,
        ...(attachFailed ? { lastAttachError: rawHostKeyErr, lastAttachDiagnostic: structuredDiag } : {}),
      }),
    ],
  }));
  fake.on("evener/host/plan", () => ({
    outcome: "no-token",
    staleFacts: { message: 'host "m5max" is not attached', attached: false, reason: "unattached" },
    terminal: false,
  }));
  fake.on("evener/host/attach", () => {
    attachFailed = true;
    throw new WireError(rawHostKeyErr, -32001, { evenerErrorInfo: "hub-launch-failed" });
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("m5max");
  await user.click(within(sheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy m5max" });
  await user.click(await within(dialog).findByRole("button", { name: "Connect and plan" }));

  const alert = await within(dialog).findByRole("alert");
  expect(alert.textContent).toBe(structuredSummary);
  expect(within(dialog).getByRole("button", { name: "Connect and plan" })).toBeTruthy();

  const disclosure = dialog.querySelector('[data-testid="deploy-error-diagnostic:m5max"]') as HTMLDetailsElement;
  expect(disclosure).not.toBeNull();
  expect(disclosure.open).toBe(false);
  fireEvent.click(disclosure.querySelector("summary")!);
  await waitFor(() => expect(dialog.querySelector("pre code")?.textContent).toBe(rawHostKeyErr));
});

test("DeployDialog Connect-and-plan ignores an unchanged stale row diagnostic and falls back to the fresh refusal", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const staleDiag = {
    code: "ssh-unreachable",
    summary: "stale network timeout from an earlier attempt",
    detail: "sshconn: dial timeout",
  };
  const freshRefusal = "sshconn: ssh channel start failed: exit status 255: Permission denied (publickey).";
  fake.on("evener/host/list", () => ({
    hosts: [
      row({
        name: "m5max",
        address: "m5.example",
        attached: false,
        lastAttachError: staleDiag.detail,
        lastAttachDiagnostic: staleDiag,
      }),
    ],
  }));
  fake.on("evener/host/plan", () => ({
    outcome: "no-token",
    staleFacts: { message: 'host "m5max" is not attached', attached: false, reason: "unattached" },
    terminal: false,
  }));
  fake.on("evener/host/attach", () => {
    throw new WireError(freshRefusal, -32001, { evenerErrorInfo: "hub-launch-failed" });
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("m5max");
  await user.click(within(sheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy m5max" });
  await user.click(await within(dialog).findByRole("button", { name: "Connect and plan" }));

  const alert = await within(dialog).findByRole("alert");
  expect(alert.textContent).toBe("Permission denied (publickey).");
  expect(alert.textContent).not.toContain("stale network timeout");
});

test("DeployDialog refresh-failed with Go %q-escaped preflight command keeps the SSH failure inline and Retry plan visible", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const rawRefusal = `refreshing host "beta"'s facts failed: sshconn: ssh channel start failed: host "beta" command "case \\"\${HOME-}\${XDG_STATE_HOME-}\${XDG_CONFIG_HOME-}\\" in *'\\n'*) exit 1 ;; esac; printf '%s\\\\n' \\"HOME=\${HOME-}\\" \\"XDG_STATE_HOME=\${XDG_STATE_HOME-}\\" \\"XDG_CONFIG_HOME=\${XDG_CONFIG_HOME-}\\"": run failed: exit status 255: Connection closed by remote host`;
  fake.on("evener/host/list", () => ({ hosts: [row({ name: "beta", address: "b.example" })] }));
  fake.on("evener/host/plan", () => ({
    outcome: "no-token",
    staleFacts: {
      message: rawRefusal,
      attached: true,
      reason: "refresh-failed",
    },
    terminal: false,
  }));

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("beta");
  await user.click(within(sheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy beta" });

  const alert = await within(dialog).findByRole("alert");
  expect(alert.textContent).toBe("Connection closed by remote host");
  expect(dialog.textContent).not.toContain("XDG_STATE_HOME");
  expect(within(dialog).getByRole("button", { name: "Retry plan" })).toBeTruthy();

  const disclosure = dialog.querySelector('[data-testid="deploy-no-token-diagnostic:beta"]') as HTMLDetailsElement;
  expect(disclosure).not.toBeNull();
  expect(disclosure.open).toBe(false);
  fireEvent.click(disclosure.querySelector("summary")!);
  await waitFor(() => expect(dialog.querySelector("pre code")?.textContent).toBe(rawRefusal));
});

test("HostSheet shows a retryable Connect SSH refusal behind Technical details and clears it on retry and attach", async () => {
  resetToastStoreForTests();
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const rawHostKeyErr = "sshconn: ssh channel start failed: exit status 255: Host key verification failed.";
  let attached = false;
  let shouldFail = true;
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "flower-garden", address: "fg.example", attached })],
  }));
  fake.on("evener/host/attach", () => {
    if (shouldFail) {
      throw new WireError(rawHostKeyErr, -32001, { evenerErrorInfo: "session-unavailable" });
    }
    attached = true;
    return { attached: true, host: "flower-garden" };
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("flower-garden");
  await user.click(within(sheet).getByRole("button", { name: "Connect" }));

  // Toast stays concise; the sheet renders the normalized summary inline with
  // the verbatim SSH refusal folded behind Technical details.
  await waitFor(() => expect(toastKinds()).toEqual(["error"]));
  expect(getToasts()[0]?.text).not.toContain("sshconn:");
  expect(within(sheet).getByRole("alert").textContent).toBe("Host key verification failed.");
  const disclosure = sheet.querySelector('[data-testid="host-attach-diagnostic:flower-garden"]') as HTMLDetailsElement;
  expect(disclosure).not.toBeNull();
  expect(disclosure.open).toBe(false);
  fireEvent.click(disclosure.querySelector("summary")!);
  await waitFor(() => expect(sheet.querySelector("pre code")?.textContent).toBe(rawHostKeyErr));

  // Retrying Connect clears the refusal and attaching keeps it cleared.
  shouldFail = false;
  await user.click(within(sheet).getByRole("button", { name: "Connect" }));
  await waitFor(() => expect(within(sheet).queryByTestId("host-attach-diagnostic:flower-garden")).toBeNull());
  expect(within(sheet).queryByRole("alert")).toBeNull();
});

test("Connect and plan refreshes HostSheet's saved operation failure when Connect provisions the host", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let attached = false;
  let latestRecord = operationRecord({
    id: "op-old-fail",
    host: "flower-garden",
    generation: 2,
    incarnationId: "inc-2",
    state: "failed",
    result: {
      ok: false,
      message: "old provisioning failure",
      diagnostic: {
        code: "deploy-failed",
        summary: "old provisioning failure",
        detail: "sshconn: deploy failed: old stderr",
      },
    },
  });
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "flower-garden", address: "fg.example", attached, generation: 2, incarnationId: "inc-2" })],
  }));
  fake.on("evener/host/operations", () => ({ operations: [latestRecord] }));
  fake.on("evener/host/plan", () => {
    if (!attached) {
      return {
        outcome: "no-token",
        staleFacts: { message: 'host "flower-garden" is not attached', attached: false, reason: "unattached" },
        terminal: false,
      };
    }
    return { outcome: "planned", plan: planFixture(), token: "tok-1" };
  });
  fake.on("evener/host/attach", () => {
    attached = true;
    latestRecord = operationRecord({
      id: "op-new-ok",
      host: "flower-garden",
      generation: 2,
      incarnationId: "inc-2",
      state: "complete",
      result: { ok: true, message: "operation complete" },
    });
    return { attached: true, host: "flower-garden" };
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("flower-garden");
  await waitFor(() => expect(within(sheet).getByText("old provisioning failure")).toBeTruthy());

  await user.click(within(sheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy flower-garden" });
  await user.click(await within(dialog).findByRole("button", { name: "Connect and plan" }));
  await waitFor(() => expect(within(dialog).getByText("/srv/evener/evener")).toBeTruthy());
  await user.click(within(dialog).getByRole("button", { name: "Cancel" }));

  await waitFor(() => expect(operationState(sheet)).toBe("complete"));
  expect(within(sheet).queryByText("old provisioning failure")).toBeNull();
});

test("HostSheet refreshes the latest operation when a detached host attaches in the background", async () => {
  const fake = connectReadyFakeClient();
  let attached = false;
  let latestRecord = operationRecord({
    id: "op-bg-fail",
    host: "flower-garden",
    generation: 2,
    incarnationId: "inc-2",
    state: "failed",
    result: {
      ok: false,
      message: "old background failure",
      diagnostic: {
        code: "deploy-failed",
        summary: "old background failure",
        detail: "sshconn: deploy failed: old stderr",
      },
    },
  });
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "flower-garden", address: "fg.example", attached, generation: 2, incarnationId: "inc-2" })],
  }));
  fake.on("evener/host/operations", () => ({ operations: [latestRecord] }));

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("flower-garden");
  await waitFor(() => expect(within(sheet).getByText("old background failure")).toBeTruthy());

  // Hub attaches the host out-of-band without changing generation/incarnationId.
  attached = true;
  latestRecord = operationRecord({
    id: "op-bg-ok",
    host: "flower-garden",
    generation: 2,
    incarnationId: "inc-2",
    state: "complete",
    result: { ok: true, message: "operation complete" },
  });
  await act(async () => {
    await hostsStore.getState().refresh();
  });

  await waitFor(() => expect(operationState(sheet)).toBe("complete"));
  expect(within(sheet).queryByText("old background failure")).toBeNull();
});

test("RestartDialog folds a raw sshconn refusal behind Technical details", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const rawRestartRefusal =
    'sshconn: ssh channel start failed: host "m5max" command "uname -s": run failed: exit status 255: Host key verification failed.';
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "m5max", address: "m5.example", attached: true })],
  }));
  fake.on("evener/host/restart", () => {
    throw new WireError(rawRestartRefusal, -32001);
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("m5max");
  await user.click(within(sheet).getByRole("button", { name: "Restart" }));
  const dialog = await screen.findByRole("dialog", { name: "Restart m5max?" });
  await user.click(within(dialog).getByRole("button", { name: "Restart" }));

  const alert = await within(dialog).findByRole("alert");
  expect(alert.textContent).toBe("Host key verification failed.");
  const disclosure = dialog.querySelector('[data-testid="restart-refusal-diagnostic:m5max"]') as HTMLDetailsElement;
  expect(disclosure).not.toBeNull();
  expect(disclosure.open).toBe(false);
  fireEvent.click(disclosure.querySelector("summary")!);
  await waitFor(() => expect(dialog.querySelector("pre code")?.textContent).toBe(rawRestartRefusal));
});

test("HostSheet and DeployDialog wire adopt-running-path, edit-host, and upgrade-legacy-binary heals", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const adoptedPath = "/Users/jesse/.local/bin/evener";
  let currentPath = "/Users/jesse/git/evener/evener";
  let currentGeneration = 2;
  const updateEntries: Array<{ evenerPath?: string; user?: string; keyPath?: string }> = [];
  const planCalls: Array<{ name: string; allowLegacyUpgrade?: boolean }> = [];

  fake.on("evener/host/list", () => ({
    hosts: [
      row({
        name: "m5max",
        address: "m5max.ts.net",
        user: "jesse",
        keyPath: "/home/jesse/.ssh/id_ed25519",
        evenerPath: currentPath,
        generation: currentGeneration,
        incarnationId: "inc-2",
        attached: true,
      }),
    ],
  }));
  fake.on("evener/host/update", (params) => {
    updateEntries.push(params.entry);
    currentPath = params.entry.evenerPath ?? "";
    currentGeneration += 1;
    return {
      outcome: "committed",
      host: row({
        name: "m5max",
        address: params.entry.address,
        user: params.entry.user,
        keyPath: params.entry.keyPath,
        evenerPath: currentPath,
        generation: currentGeneration,
        incarnationId: "inc-2",
        attached: true,
      }),
    };
  });
  fake.on("evener/host/operations", () => ({
    operations:
      currentPath !== adoptedPath
        ? [
            {
              id: "op-mismatch-1",
              clientOperationId: "client-mismatch-1",
              host: "m5max",
              kind: "deploy",
              state: "failed",
              generation: currentGeneration,
              incarnationId: "inc-2",
              hostRemoved: false,
              createdAt: "2026-11-30T10:00:00Z",
              updatedAt: "2026-11-30T10:01:00Z",
              result: {
                ok: false,
                message: "path mismatch",
                diagnostic: {
                  code: "evener-path-mismatch",
                  summary: "path mismatch",
                  heal: { kind: "adopt-running-path", targetPath: adoptedPath },
                },
              },
            },
          ]
        : [],
  }));
  fake.on("evener/host/attach", () => ({ attached: true, host: "m5max" }));
  fake.on("evener/host/plan", (params) => {
    planCalls.push(params);
    return {
      outcome: "planned",
      token: "tok-healed",
      plan: planFixture({ host: "m5max", targetPath: adoptedPath, strategy: "push" }),
    };
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("m5max");

  const adoptBtn = await within(sheet).findByRole("button", { name: "Adopt running path" });
  await user.click(adoptBtn);

  await waitFor(() => expect(updateEntries).toHaveLength(1));
  expect(updateEntries[0]).toMatchObject({
    evenerPath: adoptedPath,
    user: "jesse",
    keyPath: "/home/jesse/.ssh/id_ed25519",
  });
  await user.click(within(sheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy m5max" });
  await waitFor(() => expect(within(dialog).getByText(adoptedPath)).toBeTruthy());
  expect(planCalls).toHaveLength(1);
});

test("HostSheet upgrade-legacy-binary heal opens DeployDialog admitting legacy upgrade without deploying unconfirmed", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const planCalls: Array<{ name: string; allowLegacyUpgrade?: boolean }> = [];
  const deployCalls: unknown[] = [];

  fake.on("evener/host/list", () => ({
    hosts: [
      row({
        name: "paradise-park",
        address: "pp.ts.net",
        attached: false,
        lastAttachDiagnostic: {
          code: "old-remote-binary",
          summary: "Remote hub predates managed endpoints.",
          detail: "sshconn: endpoint migration required",
          heal: { kind: "upgrade-legacy-binary" },
        },
      }),
    ],
  }));
  fake.on("evener/host/plan", (params) => {
    planCalls.push(params);
    return {
      outcome: "planned",
      token: "tok-legacy-2",
      plan: planFixture({
        host: "paradise-park",
        strategy: "legacy-ssh-upgrade",
        channel: "release",
        targetRevision: "v0.4.0",
        targetPath: "/usr/local/bin/evener",
      }),
    };
  });
  fake.on("evener/host/deploy", (params) => {
    deployCalls.push(params);
    return { id: "op-1", clientOperationId: "cid-1", state: "pending" };
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("paradise-park");
  const legacyHeal = await within(sheet).findByRole("button", { name: /legacy/i });
  await user.click(legacyHeal);

  const dialog = await screen.findByRole("dialog", { name: "Deploy paradise-park" });
  await waitFor(() => expect(within(dialog).getByText("release")).toBeTruthy());
  expect(planCalls).toEqual([{ name: "paradise-park", allowLegacyUpgrade: true }]);
  expect(deployCalls).toHaveLength(0);
});

test("DeployDialog edit-host heal closes DeployDialog and opens Edit dialog for the host", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "m5max", address: "m5max.ts.net", evenerPath: "/opt/custom/my-hub", attached: true })],
  }));
  fake.on("evener/host/plan", () => ({
    outcome: "no-token",
    terminal: true,
    staleFacts: { reason: "target-missing-prereq", attached: true, message: "custom basename refused" },
    diagnostic: {
      code: "invalid-host-config",
      summary: "custom basename refused",
      heal: { kind: "edit-host" },
    },
  }));

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("m5max");
  await user.click(within(sheet).getByRole("button", { name: "Deploy" }));
  const deployDialog = await screen.findByRole("dialog", { name: "Deploy m5max" });
  await user.click(await within(deployDialog).findByRole("button", { name: "Edit host" }));

  expect(await screen.findByRole("dialog", { name: "Edit m5max" })).toBeTruthy();
  expect(screen.queryByRole("dialog", { name: "Deploy m5max" })).toBeNull();
});

test("update-controller heal runs evener/update/check before installing in a fresh session", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const rpcOrder: string[] = [];

  resetHubUpdateStoreForTests({
    fetchImpl: (async () => ({
      ok: true,
      json: async () => ({ version: "0.4.0", started_at: "2026-11-30T16:00:00Z" }),
    })) as unknown as typeof fetch,
    reload: vi.fn(),
  });

  fake.on("evener/host/list", () => ({
    hosts: [
      row({
        name: "newer-host",
        address: "newer.ts.net",
        attached: false,
        lastAttachDiagnostic: {
          code: "protocol-newer",
          summary: "Host speaks a newer protocol than this controller.",
          heal: { kind: "update-controller" },
        },
      }),
    ],
  }));
  fake.on("evener/update/check", () => {
    rpcOrder.push("check");
    return {
      channel: "release",
      buildChannel: "release",
      currentVersion: "0.3.15",
      currentCommit: "aaa1111",
      startedAt: "2026-11-30T15:00:00Z",
      latestVersion: "0.4.0",
      latestCommit: "bbb2222",
      updateAvailable: true,
      installAvailable: true,
      applicable: true,
      restartSupported: true,
      restartPending: false,
      installTargetMatchesLaunch: true,
    };
  });
  fake.on("evener/upgrade", () => {
    rpcOrder.push("upgrade");
    return {
      release: "v0.4.0",
      channel: "release",
      url: "https://example.test/evener.tar.gz",
      archive: "evener.tar.gz",
      prefix: "/usr/local",
      binDir: "/usr/local/bin",
      shareBinDir: "/usr/local/share/evener/bin",
      installed: ["/usr/local/bin/evener"],
      restartMessage: "installed",
    };
  });
  fake.on("evener/hub/restart", () => {
    rpcOrder.push("restart");
    return {
      restarting: true,
      incarnation: "inc-old",
      currentVersion: "0.3.15",
      targetVersion: "0.4.0",
    };
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("newer-host");
  await user.click(await within(sheet).findByRole("button", { name: "Update this hub" }));

  await waitFor(() => expect(rpcOrder).toEqual(["check", "upgrade", "restart"]));
  // Dispose the in-flight restart poll so no timer outlives the test.
  act(() => resetHubUpdateStoreForTests());
});

test("update-controller heal surfaces already-up-to-date refusal on the host sheet", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const rpcOrder: string[] = [];

  fake.on("evener/host/list", () => ({
    hosts: [
      row({
        name: "newer-host",
        address: "newer.ts.net",
        attached: false,
        lastAttachDiagnostic: {
          code: "protocol-newer",
          summary: "Host speaks a newer protocol than this controller.",
          heal: { kind: "update-controller" },
        },
      }),
    ],
  }));
  fake.on("evener/update/check", () => {
    rpcOrder.push("check");
    return {
      channel: "release",
      buildChannel: "release",
      currentVersion: "0.3.15",
      currentCommit: "aaa1111",
      startedAt: "2026-11-30T15:00:00Z",
      latestVersion: "0.3.15",
      latestCommit: "aaa1111",
      updateAvailable: false,
      installAvailable: false,
      applicable: true,
      restartSupported: true,
      restartPending: false,
      installTargetMatchesLaunch: true,
    };
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("newer-host");
  await user.click(await within(sheet).findByRole("button", { name: "Update this hub" }));

  await waitFor(() => expect(rpcOrder).toEqual(["check"]));
  await waitFor(() => expect(refusalReasons(sheet)).toContain("unknown"));
});

test("update-controller heal surfaces response checkError and restarts only when staged build matches latest", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const rpcOrder: string[] = [];
  let checkResponse: UpdateCheckResponse = {
    channel: "release",
    buildChannel: "release",
    currentVersion: "0.3.15",
    currentCommit: "aaa1111",
    startedAt: "2026-11-30T15:00:00Z",
    updateAvailable: false,
    installAvailable: false,
    applicable: true,
    restartSupported: true,
    restartPending: false,
    checkError: "update channel unreachable: dial tcp timeout",
    installTargetMatchesLaunch: true,
  };

  resetHubUpdateStoreForTests({
    fetchImpl: (async () => ({
      ok: true,
      json: async () => ({ version: "0.4.0", started_at: "2026-11-30T16:00:00Z" }),
    })) as unknown as typeof fetch,
    reload: vi.fn(),
  });

  fake.on("evener/host/list", () => ({
    hosts: [
      row({
        name: "newer-host",
        address: "newer.ts.net",
        attached: false,
        lastAttachDiagnostic: {
          code: "protocol-newer",
          summary: "Host speaks a newer protocol than this controller.",
          heal: { kind: "update-controller" },
        },
      }),
    ],
  }));
  fake.on("evener/update/check", () => {
    rpcOrder.push("check");
    return checkResponse;
  });
  fake.on("evener/hub/restart", () => {
    rpcOrder.push("restart");
    return {
      restarting: true,
      incarnation: "inc-old",
      currentVersion: "0.3.15",
      targetVersion: "0.4.0",
    };
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("newer-host");
  await user.click(await within(sheet).findByRole("button", { name: "Update this hub" }));

  await waitFor(() => expect(rpcOrder).toEqual(["check"]));
  await waitFor(() => expect(within(sheet).getByText("update channel unreachable: dial tcp timeout")).toBeTruthy());

  // When checkError is set, an unverified staged build must not auto-restart.
  rpcOrder.length = 0;
  checkResponse = { ...checkResponse, restartPending: true, onDiskCommit: "0001111" };
  await user.click(await within(sheet).findByRole("button", { name: "Update this hub" }));
  await waitFor(() => expect(rpcOrder).toEqual(["check"]));
  await waitFor(() => expect(within(sheet).getByText("update channel unreachable: dial tcp timeout")).toBeTruthy());

  // When an older build is staged on disk (onDiskCommit != latestCommit) and auto-install is unavailable, do not exec the older build.
  rpcOrder.length = 0;
  checkResponse = {
    ...checkResponse,
    checkError: "",
    updateAvailable: true,
    installAvailable: false,
    installTargetMatchesLaunch: false,
    restartPending: true,
    latestCommit: "bbb2222deadbeef",
    onDiskCommit: "0001111",
  };
  await user.click(await within(sheet).findByRole("button", { name: "Update this hub" }));
  await waitFor(() => expect(rpcOrder).toEqual(["check"]));
  await waitFor(() => expect(refusalReasons(sheet)).toContain("unknown"));

  // When the check succeeds and confirms the staged on-disk commit matches the latest build, restart directly without re-downloading.
  rpcOrder.length = 0;
  checkResponse = {
    ...checkResponse,
    checkError: "",
    updateAvailable: true,
    installAvailable: false,
    installTargetMatchesLaunch: true,
    restartPending: true,
    latestCommit: "bbb2222deadbeef",
    onDiskCommit: "bbb2222",
  };
  await user.click(await within(sheet).findByRole("button", { name: "Update this hub" }));
  await waitFor(() => expect(rpcOrder).toEqual(["check", "restart"]));
  act(() => resetHubUpdateStoreForTests());
});

test("update-controller heal explains launch-path mismatch when updateAvailable is true but installAvailable is false", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const rpcOrder: string[] = [];

  fake.on("evener/host/list", () => ({
    hosts: [
      row({
        name: "newer-host",
        address: "newer.ts.net",
        attached: false,
        lastAttachDiagnostic: {
          code: "protocol-newer",
          summary: "Host speaks a newer protocol than this controller.",
          heal: { kind: "update-controller" },
        },
      }),
    ],
  }));
  fake.on("evener/update/check", () => {
    rpcOrder.push("check");
    return {
      channel: "release",
      buildChannel: "release",
      currentVersion: "dev",
      currentCommit: "aaa1111",
      startedAt: "2026-11-30T15:00:00Z",
      latestVersion: "0.4.0",
      latestCommit: "bbb2222",
      updateAvailable: true,
      installAvailable: false,
      applicable: true,
      restartSupported: true,
      restartPending: false,
      installTarget: "/Users/jesse/.local/bin/evener",
      installTargetMatchesLaunch: false,
    };
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("newer-host");
  await user.click(await within(sheet).findByRole("button", { name: "Update this hub" }));

  await waitFor(() => expect(rpcOrder).toEqual(["check"]));
  await waitFor(() => expect(within(sheet).getByText(/\/Users\/jesse\/\.local\/bin\/evener/)).toBeTruthy());
  expect(within(sheet).queryByText(/already up to date/i)).toBeNull();
});

test("update-controller heal reconciles a dropped upgrade on reconnect and offers Restart this hub if staged", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const rpcOrder: string[] = [];
  let checkCount = 0;

  resetHubUpdateStoreForTests({
    fetchImpl: (async () => ({
      ok: true,
      json: async () => ({ version: "0.4.0", started_at: "2026-11-30T16:00:00Z" }),
    })) as unknown as typeof fetch,
    reload: vi.fn(),
  });

  fake.on("evener/host/list", () => ({
    hosts: [
      row({
        name: "newer-host",
        address: "newer.ts.net",
        attached: false,
        lastAttachDiagnostic: {
          code: "protocol-newer",
          summary: "Host speaks a newer protocol than this controller.",
          heal: { kind: "update-controller" },
        },
      }),
    ],
  }));
  fake.on("evener/update/check", () => {
    checkCount += 1;
    rpcOrder.push("check");
    const landed = checkCount >= 2;
    return {
      channel: "release",
      buildChannel: "release",
      currentVersion: "0.3.15",
      currentCommit: "aaa1111",
      startedAt: "2026-11-30T15:00:00Z",
      latestVersion: "0.4.0",
      latestCommit: "bbb2222",
      onDiskCommit: landed ? "bbb2222" : "aaa1111",
      updateAvailable: !landed,
      installAvailable: !landed,
      applicable: true,
      restartSupported: true,
      restartPending: landed,
      installTargetMatchesLaunch: true,
    };
  });
  fake.on("evener/upgrade", () => {
    rpcOrder.push("upgrade");
    // Simulate WebSocket dropping while evener/upgrade is in flight.
    connectionStore.setState({ state: "reconnecting", client: null });
    throw new RequestTimeoutError("evener/upgrade timed out");
  });
  fake.on("evener/hub/restart", () => {
    rpcOrder.push("restart");
    return {
      restarting: true,
      incarnation: "inc-old",
      currentVersion: "0.3.15",
      targetVersion: "0.4.0",
    };
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("newer-host");
  await user.click(await within(sheet).findByRole("button", { name: "Update this hub" }));

  // Uncertain outcome is surfaced inline immediately; upgrade was single-shot.
  await waitFor(() => expect(rpcOrder).toEqual(["check", "upgrade"]));
  await waitFor(() => expect(refusalReasons(sheet)).toContain("unknown"));
  expect(hubUpdateStore.getState().installReconcile).toBe(true);

  // Reconnecting triggers exactly one reconciliation check (no duplicate upgrade).
  act(() => {
    connectionStore.setState({ state: "ready", client: fake });
  });
  await waitFor(() => expect(rpcOrder).toEqual(["check", "upgrade", "check"]));
  expect(hubUpdateStore.getState().installReconcile).toBe(false);

  // Host surface now offers Restart this hub for the landed staged build.
  const restartBtn = await within(sheet).findByRole("button", { name: "Restart this hub" });
  await user.click(restartBtn);
  await waitFor(() => expect(rpcOrder).toEqual(["check", "upgrade", "check", "restart"]));
  act(() => resetHubUpdateStoreForTests());
});

test("hubUpdateStore reconciles a dropped upgrade even while HostSheet is closed and lets a failed check be retried on the same connection", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const rpcOrder: string[] = [];
  let checkAttempt = 0;

  resetHubUpdateStoreForTests({
    fetchImpl: (async () => ({
      ok: true,
      json: async () => ({ version: "0.4.0", started_at: "2026-11-30T16:00:00Z" }),
    })) as unknown as typeof fetch,
    reload: vi.fn(),
  });

  fake.on("evener/host/list", () => ({
    hosts: [
      row({
        name: "newer-host",
        address: "newer.ts.net",
        attached: false,
        lastAttachDiagnostic: {
          code: "protocol-newer",
          summary: "Host speaks a newer protocol than this controller.",
          heal: { kind: "update-controller" },
        },
      }),
    ],
  }));
  fake.on("evener/update/check", () => {
    checkAttempt += 1;
    rpcOrder.push(`check#${checkAttempt}`);
    if (checkAttempt === 2) {
      // First reconciliation check after reconnect fails with an RPC error.
      throw new WireError("temporary check failure", -32000);
    }
    const landed = checkAttempt >= 3;
    return {
      channel: "release",
      buildChannel: "release",
      currentVersion: "0.3.15",
      currentCommit: "aaa1111",
      startedAt: "2026-11-30T15:00:00Z",
      latestVersion: "0.4.0",
      latestCommit: "bbb2222",
      onDiskCommit: landed ? "bbb2222" : "aaa1111",
      updateAvailable: !landed,
      installAvailable: !landed,
      applicable: true,
      restartSupported: true,
      restartPending: landed,
      installTargetMatchesLaunch: true,
    };
  });
  fake.on("evener/upgrade", () => {
    rpcOrder.push("upgrade");
    connectionStore.setState({ state: "reconnecting", client: null });
    throw new RequestTimeoutError("evener/upgrade timed out");
  });
  fake.on("evener/hub/restart", () => {
    rpcOrder.push("restart");
    return {
      restarting: true,
      incarnation: "inc-old",
      currentVersion: "0.3.15",
      targetVersion: "0.4.0",
    };
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("newer-host");
  await user.click(await within(sheet).findByRole("button", { name: "Update this hub" }));
  await waitFor(() => expect(rpcOrder).toEqual(["check#1", "upgrade"]));

  // Close HostSheet BEFORE reconnect (unmounting HealActionButton).
  await user.click(within(sheet).getByRole("button", { name: "Close" }));
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "newer-host" })).toBeNull());

  // Reconnect while HostSheet is closed: hubUpdateStore itself runs check#2 (which fails).
  act(() => {
    connectionStore.setState({ state: "ready", client: fake });
  });
  await waitFor(() => expect(rpcOrder).toEqual(["check#1", "upgrade", "check#2"]));
  expect(hubUpdateStore.getState().installReconcile).toBe(true);

  // Reopen HostSheet after the failed reconciliation check: error is visible inline
  // and Retry update check is enabled on the same connection (never stuck disabled,
  // never repeats evener/upgrade).
  const reopened = await openHost("newer-host");
  await waitFor(() => expect(within(reopened).getByText("temporary check failure")).toBeTruthy());
  const retryBtn = await within(reopened).findByRole("button", { name: "Retry update check" });
  expect((retryBtn as HTMLButtonElement).disabled).toBe(false);

  await user.click(retryBtn);
  await waitFor(() => expect(rpcOrder).toEqual(["check#1", "upgrade", "check#2", "check#3"]));
  expect(hubUpdateStore.getState().installReconcile).toBe(false);

  const restartBtn = await within(reopened).findByRole("button", { name: "Restart this hub" });
  await user.click(restartBtn);
  await waitFor(() => expect(rpcOrder).toEqual(["check#1", "upgrade", "check#2", "check#3", "restart"]));
  act(() => resetHubUpdateStoreForTests());
});

test("restart-controller heal invokes evener/hub/restart and surfaces restart refusal on DeployDialog", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const rpcOrder: string[] = [];

  fake.on("evener/host/list", () => ({
    hosts: [row({ name: "m5max", address: "m5max.ts.net", attached: true })],
  }));
  fake.on("evener/host/plan", () => ({
    outcome: "no-token",
    terminal: false,
    staleFacts: { reason: "controller-restart-required", attached: true, message: "controller drifted" },
    diagnostic: {
      code: "controller-restart-required",
      summary: "controller drifted",
      heal: { kind: "restart-controller" },
    },
  }));
  fake.on("evener/update/check", () => {
    rpcOrder.push("check");
    return {
      channel: "release",
      buildChannel: "release",
      currentVersion: "0.3.15",
      currentCommit: "aaa1111",
      startedAt: "2026-11-30T15:00:00Z",
      updateAvailable: false,
      installAvailable: false,
      applicable: true,
      restartSupported: false,
      restartPending: true,
      installTargetMatchesLaunch: true,
    };
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("m5max");
  await user.click(within(sheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy m5max" });
  await user.click(await within(dialog).findByRole("button", { name: "Restart this hub" }));

  await waitFor(() => expect(rpcOrder).toEqual(["check"]));
  await waitFor(() => expect(refusalReasons(dialog)).toContain("unknown"));
});

test("restart-controller heal surfaces inline refusal when another hub update or restart is already in flight", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({
    hosts: [
      row({
        name: "m5max",
        address: "m5max.ts.net",
        attached: false,
        lastAttachDiagnostic: {
          code: "controller-restart-required",
          summary: "Controller binary drifted on disk.",
          heal: { kind: "restart-controller" },
        },
      }),
    ],
  }));
  hubUpdateStore.setState({ restarting: true });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("m5max");
  await user.click(await within(sheet).findByRole("button", { name: "Restart this hub" }));

  await waitFor(() => expect(refusalReasons(sheet)).toContain("unknown"));
});

test("DeployDialog surfaces the attach diagnostic heal action after Connect and plan fails with protocol-newer", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let attachFailed = false;
  let updateCheckCalled = 0;

  fake.on("evener/host/list", () => ({
    hosts: [
      row({
        name: "m5max",
        address: "m5max.ts.net",
        attached: false,
        lastAttachDiagnostic: attachFailed
          ? {
              code: "protocol-newer",
              summary: 'host "m5max" speaks a newer AppWire protocol than this controller',
              detail: "sshconn: protocol newer",
              heal: { kind: "update-controller" },
            }
          : undefined,
      }),
    ],
  }));
  fake.on("evener/host/plan", () => ({
    outcome: "no-token",
    terminal: false,
    staleFacts: { reason: "unattached", attached: false, message: 'host "m5max" is not attached' },
  }));
  fake.on("evener/host/attach", () => {
    attachFailed = true;
    throw new WireError("sshconn: protocol newer", -32001);
  });
  fake.on("evener/update/check", () => {
    updateCheckCalled += 1;
    return {
      channel: "release",
      buildChannel: "release",
      currentVersion: "0.3.34",
      currentCommit: "aaa1111",
      latestVersion: "0.3.34",
      latestCommit: "aaa1111",
      updateAvailable: false,
      installAvailable: false,
      applicable: true,
      restartPending: false,
      restartSupported: true,
      startedAt: "2026-11-30T00:00:00Z",
      installTargetMatchesLaunch: true,
    };
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("m5max");
  await user.click(within(sheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy m5max" });

  await user.click(await within(dialog).findByRole("button", { name: "Connect and plan" }));

  const updateBtn = await within(dialog).findByRole("button", { name: "Update this hub" });
  expect(within(dialog).getByRole("button", { name: "Connect and plan" })).toBeTruthy();

  await user.click(updateBtn);
  await waitFor(() => expect(updateCheckCalled).toBe(1));
  await waitFor(() => expect(refusalReasons(dialog)).toContain("unknown"));
});

test("DeployDialog offers Connect and plan alongside Plan legacy SSH upgrade for detached endpoint-migration", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let attached = false;
  let attachCalls = 0;

  fake.on("evener/host/list", () => ({
    hosts: [
      row({
        name: "m5max",
        address: "m5max.ts.net",
        attached,
        lastAttachDiagnostic: attached
          ? undefined
          : {
              code: "old-remote-binary",
              summary: 'host "m5max" runs an older binary that predates managed endpoints',
              heal: { kind: "upgrade-legacy-binary" },
            },
      }),
    ],
  }));
  fake.on("evener/host/plan", () => {
    if (!attached) {
      return {
        outcome: "no-token",
        terminal: false,
        staleFacts: {
          reason: "endpoint-migration",
          attached: false,
          message: 'host "m5max" last attach failed because its binary predates managed endpoints',
        },
        diagnostic: {
          code: "old-remote-binary",
          summary: 'host "m5max" last attach failed because its binary predates managed endpoints',
          heal: { kind: "upgrade-legacy-binary" },
        },
      };
    }
    return {
      outcome: "planned",
      token: "tok-after-manual-upgrade",
      plan: planFixture({ host: "m5max", targetPath: "/Users/jesse/.local/bin/evener", strategy: "push" }),
    };
  });
  fake.on("evener/host/attach", () => {
    attachCalls += 1;
    attached = true;
    return { attached: true, host: "m5max" };
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("m5max");
  await user.click(within(sheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy m5max" });

  expect(await within(dialog).findByRole("button", { name: "Plan legacy SSH upgrade" })).toBeTruthy();
  const connectBtn = await within(dialog).findByRole("button", { name: "Connect and plan" });
  await user.click(connectBtn);

  await waitFor(() => expect(attachCalls).toBe(1));
  await waitFor(() => expect(within(dialog).getByText("/Users/jesse/.local/bin/evener")).toBeTruthy());
});

test("update-controller heal uses the controller default channel even after selecting another channel in Updates", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const checkChannels: string[] = [];
  const upgradeRequested: string[] = [];

  // Simulate an operator inspecting Release in Settings -> Hub -> Updates on a snapshot controller.
  hubUpdateStore.getState().setChannel("release");

  fake.on("evener/host/list", () => ({
    hosts: [
      row({
        name: "m5max",
        address: "m5max.ts.net",
        attached: false,
        lastAttachDiagnostic: {
          code: "protocol-newer",
          summary: 'host "m5max" speaks a newer AppWire protocol than this controller',
          heal: { kind: "update-controller" },
        },
      }),
    ],
  }));
  fake.on("evener/update/check", (params) => {
    checkChannels.push(params.channel ?? "");
    return {
      channel: "snapshot",
      buildChannel: "snapshot",
      currentVersion: "0.3.34",
      currentCommit: "aaa1111",
      latestVersion: "0.3.35-dev",
      latestCommit: "bbb2222",
      updateAvailable: true,
      installAvailable: true,
      applicable: true,
      restartPending: false,
      restartSupported: true,
      startedAt: "2026-11-30T00:00:00Z",
      installTargetMatchesLaunch: true,
    };
  });
  fake.on("evener/upgrade", (params) => {
    upgradeRequested.push(params.requested ?? "");
    return {
      release: "v0.3.35-dev",
      channel: "snapshot",
      url: "https://example.test/evener.tar.gz",
      archive: "evener.tar.gz",
      prefix: "/usr/local",
      binDir: "/usr/local/bin",
      shareBinDir: "/usr/local/share/evener/bin",
      installed: ["/usr/local/bin/evener"],
      restartMessage: "installed",
    };
  });
  fake.on("evener/hub/restart", () => ({
    restarting: true,
    incarnation: "inc-old",
    currentVersion: "0.3.34",
    targetVersion: "0.3.35-dev",
  }));

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("m5max");
  await user.click(await within(sheet).findByRole("button", { name: "Update this hub" }));

  await waitFor(() => expect(upgradeRequested).toEqual([""]));
  expect(checkChannels).toEqual([""]);
});

test("removed host sheet keeps its historical failure summary visible without rendering heal buttons", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/host/list", () => ({
    hosts: [
      row({
        name: "m5max",
        address: "m5max.ts.net",
        attached: false,
        removed: true,
        generation: 4,
        incarnationId: "inc-4",
      }),
    ],
  }));
  fake.on("evener/host/operations", () => ({
    operations: [
      {
        id: "op-removed-mismatch",
        clientOperationId: "client-removed-mismatch",
        host: "m5max",
        kind: "restart",
        state: "failed",
        generation: 4,
        incarnationId: "inc-4",
        hostRemoved: true,
        createdAt: "2026-11-30T10:00:00Z",
        updatedAt: "2026-11-30T10:01:00Z",
        result: {
          ok: false,
          message: "path mismatch before removal",
          diagnostic: {
            code: "evener-path-mismatch",
            summary: "path mismatch before removal",
            heal: { kind: "adopt-running-path", targetPath: "/Users/jesse/.local/bin/evener" },
          },
        },
      },
    ],
  }));

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("m5max");
  await waitFor(() => expect(within(sheet).getByText("path mismatch before removal")).toBeTruthy());
  expect(within(sheet).queryByRole("button", { name: "Adopt running path" })).toBeNull();
});

test("update-controller heal keeps Update this hub and installs latest when an older build is staged on disk", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  const rpcOrder: string[] = [];

  resetHubUpdateStoreForTests({
    fetchImpl: (async () => ({
      ok: true,
      json: async () => ({ version: "0.4.0", started_at: "2026-11-30T16:00:00Z" }),
    })) as unknown as typeof fetch,
    reload: vi.fn(),
  });
  const olderStagedCheck: UpdateCheckResponse = {
    channel: "release",
    buildChannel: "release",
    currentVersion: "0.3.15",
    currentCommit: "aaa1111",
    startedAt: "2026-11-30T15:00:00Z",
    latestTag: "v0.4.0",
    latestCommit: "bbb2222deadbeef",
    onDiskCommit: "0001111",
    updateAvailable: true,
    installAvailable: true,
    applicable: true,
    restartSupported: true,
    restartPending: true,
    installTargetMatchesLaunch: true,
  };
  hubUpdateStore.setState({
    channel: null,
    check: olderStagedCheck,
  });

  fake.on("evener/host/list", () => ({
    hosts: [
      row({
        name: "newer-host",
        address: "newer.ts.net",
        attached: false,
        lastAttachDiagnostic: {
          code: "protocol-newer",
          summary: "Host speaks a newer protocol than this controller.",
          heal: { kind: "update-controller" },
        },
      }),
    ],
  }));
  fake.on("evener/update/check", () => {
    rpcOrder.push("check");
    return olderStagedCheck;
  });
  fake.on("evener/upgrade", () => {
    rpcOrder.push("upgrade");
    return {
      release: "v0.4.0",
      channel: "release",
      url: "https://example.test/evener.tar.gz",
      archive: "evener.tar.gz",
      prefix: "/home/dev/.local",
      binDir: "/home/dev/.local/bin",
      shareBinDir: "/home/dev/.local/share/evener/bin",
      installed: ["/home/dev/.local/share/evener/bin/evener"],
      target: "linux/amd64",
      restartMessage: "restart to switch to the updated binary",
    };
  });
  fake.on("evener/hub/restart", () => {
    rpcOrder.push("restart");
    return {
      restarting: true,
      incarnation: "inc-old",
      currentVersion: "0.3.15",
      targetVersion: "0.4.0",
    };
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("newer-host");
  expect(within(sheet).queryByRole("button", { name: "Restart this hub" })).toBeNull();
  await user.click(await within(sheet).findByRole("button", { name: "Update this hub" }));
  await waitFor(() => expect(rpcOrder).toEqual(["check", "upgrade", "restart"]));
  act(() => resetHubUpdateStoreForTests());
});

test("plan target-path-mismatch offers one-click Adopt running path and re-plans after updating evener_path", async () => {
  const user = userEvent.setup();
  const fake = connectReadyFakeClient();
  let evenerPath = "/Users/jesse/git/prime-radiant/evener/evener";
  let currentGeneration = 1;
  let updatedEvenerPath: string | undefined;

  fake.on("evener/host/list", () => ({
    hosts: [
      row({
        name: "m5max",
        address: "m5max.ts.net",
        attached: true,
        generation: currentGeneration,
        evenerPath,
      }),
    ],
  }));
  fake.on("evener/host/operations", () => ({ operations: [] }));
  fake.on("evener/host/attach", () => ({ attached: true, host: "m5max" }));
  fake.on("evener/host/plan", () => {
    if (evenerPath !== "/Users/jesse/.local/bin/evener") {
      return {
        outcome: "no-token",
        staleFacts: {
          reason: "target-path-mismatch",
          attached: true,
          message:
            'host "m5max" is running a hub from "/Users/jesse/.local/bin/evener", but its configured evener_path is "/Users/jesse/git/prime-radiant/evener/evener"',
        },
        terminal: false,
        diagnostic: {
          code: "evener-path-mismatch",
          summary:
            'host "m5max" is running a hub from "/Users/jesse/.local/bin/evener", but its configured evener_path is "/Users/jesse/git/prime-radiant/evener/evener"',
          heal: {
            kind: "adopt-running-path",
            targetPath: "/Users/jesse/.local/bin/evener",
          },
        },
      };
    }
    return {
      outcome: "planned",
      token: "tok-adopted",
      plan: planFixture({
        host: "m5max",
        generation: currentGeneration,
        targetPath: evenerPath,
        strategy: "remote-installer",
        channel: "release",
      }),
    };
  });
  fake.on("evener/host/update", (params) => {
    updatedEvenerPath = params.entry.evenerPath;
    evenerPath = params.entry.evenerPath ?? "";
    currentGeneration += 1;
    return {
      outcome: "committed",
      host: row({
        name: "m5max",
        address: params.entry.address,
        attached: true,
        generation: currentGeneration,
        evenerPath,
      }),
    };
  });

  render(<HostsSection sectionId="hosts" />);
  const sheet = await openHost("m5max");
  await user.click(within(sheet).getByRole("button", { name: "Deploy" }));
  const dialog = await screen.findByRole("dialog", { name: "Deploy m5max" });
  const adoptButton = await within(dialog).findByRole("button", { name: "Adopt running path" });
  await user.click(adoptButton);

  await waitFor(() => expect(updatedEvenerPath).toBe("/Users/jesse/.local/bin/evener"));
  await within(dialog).findByText("/Users/jesse/.local/bin/evener");
  await within(dialog).findByRole("button", { name: "Deploy" });
});
