import { createHubUpdateController, type HostRow, type OperationRecord, WireError } from "@evener/appwire-client";
import type { NativeStackScreenProps } from "@react-navigation/native-stack";
import { act } from "react-test-renderer";
import { afterEach, expect, it, vi } from "vitest";
import { fonts, palettes, uiType } from "../design/tokens";
import { HostsController } from "../hosts/hostsController";
import { hostRow, liveSession, type ScriptedFleet, scriptedFleet } from "../hosts/hostsTestUtils";
import { LiveSessionsReader } from "../hosts/liveCounts";
import {
	alertRequests,
	render,
	renderedText,
	settle,
	testIDSuffixes,
	textOf,
	unmountMountedTrees,
} from "../renderNative.testkit";
import { Group } from "../sheet/Grouped";
import { HostDetailPage } from "./HostDetailPage";
import { type HubRoutes, type HubSheetContextValue, HubSheetProvider } from "./hubSheetContext";

vi.mock("../ConnectionProvider", () => ({ useConnection: () => ({ state: "ready", fatal: false }) }));
vi.mock("@react-navigation/native", async () => {
	const { useEffect } = await import("react");
	return { useFocusEffect: (effect: () => undefined | (() => void)) => useEffect(effect, [effect]) };
});
vi.mock("react-native", async () => ({
	...(await import("../renderNative.testkit")).nativeModuleMock(),
}));

// Each mount's controllers, disposed after the test's trees unmount, so a
// failing assertion can't leak them into the next test.
const disposers: (() => void)[] = [];
afterEach(() => {
	unmountMountedTrees();
	for (const dispose of disposers.splice(0)) dispose();
});

async function mount(fleet: ScriptedFleet, name: string, options: { ready?: boolean } = {}) {
	const updates = createHubUpdateController({
		client: () => ({
			request: (async () => ({
				channel: "release",
				buildChannel: "release",
				currentVersion: "0.9.412",
				currentCommit: "abc",
				updateAvailable: false,
				applicable: true,
			})) as never,
		}),
		currentIncarnation: async () => null,
		awaitRestart: async () => true,
	});
	await updates.runCheck();
	const hosts = new HostsController(fleet.client, fleet.newMutationId);
	const live = new LiveSessionsReader(fleet.client);
	disposers.push(() => {
		hosts.dispose();
		live.dispose();
	});
	const context: HubSheetContextValue = {
		hubId: "hub-1",
		hubName: "magic-kingdom",
		client: fleet.client as unknown as HubSheetContextValue["client"],
		ready: options.ready ?? true,
		canUseConnection: () => options.ready ?? true,
		updates,
		hosts,
		live,
	};
	const navigation = { goBack: vi.fn(), navigate: vi.fn() };
	const tree = render(
		<HubSheetProvider value={context}>
			<HostDetailPage
				navigation={navigation as unknown as NativeStackScreenProps<HubRoutes, "HostDetail">["navigation"]}
				route={{ key: "HostDetail", name: "HostDetail", params: { hubId: "hub-1", name } }}
			/>
		</HubSheetProvider>,
	);
	await settle();
	const labelled = (label: string) =>
		tree.root.findAll(
			(node) => typeof node.props.accessibilityLabel === "string" && node.props.accessibilityLabel.startsWith(label),
		)[0] ?? null;
	const button = (label: string) =>
		tree.root.findAllByProps({ accessibilityRole: "button" }).find((node) => node.props.accessibilityLabel === label) ??
		null;
	return {
		tree,
		navigation,
		hosts,
		labelled,
		button,
		/** The host's state, as its Status row reports it. */
		status: () => testIDSuffixes(tree, "host-status-"),
		/** Why the page's footer speaks up: drift, or an offline state. */
		footers: () => testIDSuffixes(tree, "host-footer-"),
		lastError: () =>
			tree.root.findAll((node) => typeof node.type === "string" && node.props.testID === "host-last-error"),
	};
}

const drifting: HostRow = hostRow("paradise-park", {
	os: "darwin",
	arch: "arm64",
	hubVersion: "0.9.409",
	roots: ["/Users/jesse/git", "/srv/work"],
});

it("shows a connected host's facts, its version beside the drift tag, and the drift footer (spec 12)", async () => {
	const page = await mount(
		scriptedFleet([drifting], [liveSession("paradise-park:a", "paradise-park")]),
		"paradise-park",
	);
	expect(page.status()).toEqual(["connected"]);
	expect(page.labelled("Version")?.props.accessibilityLabel).toContain("0.9.409");
	expect(page.labelled("System")?.props.accessibilityLabel).toBe("System, macOS · arm64");
	expect(page.labelled("Sessions")?.props.accessibilityLabel).toBe("Sessions, 1 live");
	expect(page.labelled("Project roots")?.props.accessibilityLabel).toBe("Project roots, /Users/jesse/git\n/srv/work");
	// Spec 12 lists no "Defined in": every host can be edited and removed.
	expect(page.labelled("Defined in")).toBeNull();
	expect(page.footers()).toEqual(["drift"]);
	expect(page.lastError()).toHaveLength(0);
	expect(page.button("Connect")).toBeNull();
});

it("puts an offline host's state in the attention ink, its last error in Menlo, and offers Connect", async () => {
	const page = await mount(
		scriptedFleet([hostRow("attic", { attached: false, origin: "sidecar", lastAttachError: "ssh: connect refused" })]),
		"attic",
	);
	const status = page.tree.root.findAll(
		(node) => node.props.children === "Offline" && typeof node.type === "string",
	)[0];
	expect(Object.assign({}, ...[status?.props.style].flat()).color).toBe(palettes.light.attentionInk);
	expect(page.labelled("Project roots")?.props.accessibilityLabel).toBe("Project roots, None");
	expect(page.status()).toEqual(["offline"]);
	expect(page.lastError().map((node) => node.props.children)).toEqual(["ssh: connect refused"]);
	expect(page.footers()).toEqual(["offline"]);
	expect(page.button("Connect")).not.toBeNull();
});

it("keeps the last error inside its own group, as danger footnote text rather than a mono dump", async () => {
	const page = await mount(
		scriptedFleet([hostRow("attic", { attached: false, origin: "sidecar", lastAttachError: "ssh: connect refused" })]),
		"attic",
	);
	const [error] = page.lastError();
	expect(
		page.tree.root.findAll((node) => node.type === Group && node.findAll((inner) => inner === error).length > 0),
	).toHaveLength(1);
	expect(error?.props.children).toBe("ssh: connect refused");
	const style = Object.assign({}, ...[error?.props.style].flat());
	expect(style.fontFamily).toBeUndefined();
	expect(style.color).toBe(palettes.light.dangerInk);
	// Footnote-sized, as the prototype's 13px, not a 17pt row label.
	expect(style.fontSize).toBe(uiType.footnote.fontSize);
});

function operationRecord(overrides: Partial<OperationRecord> = {}): OperationRecord {
	return {
		id: "op-20",
		clientOperationId: "client-op-20",
		host: "m5max",
		generation: 2,
		incarnationId: "m5max-2",
		kind: "deploy",
		state: "failed",
		createdAt: "2026-09-28T08:00:00Z",
		updatedAt: "2026-09-28T08:05:00Z",
		hostRemoved: false,
		...overrides,
	};
}

it("hides an attach diagnostic's raw detail until Technical details is tapped", async () => {
	const diagnostic = {
		code: "ssh-host-key",
		summary: 'host "attic"\'s SSH host key could not be verified',
		detail: "sshconn: run failed: exit status 255: Host key verification failed.",
	};
	const page = await mount(
		scriptedFleet([
			hostRow("attic", {
				attached: false,
				origin: "sidecar",
				lastAttachError: diagnostic.summary,
				lastAttachDiagnostic: diagnostic,
			}),
		]),
		"attic",
	);
	expect(page.lastError().map((node) => textOf(node))).toEqual([diagnostic.summary]);
	expect(renderedText(page.tree)).not.toContain(diagnostic.detail);

	await act(async () => page.tree.root.findByProps({ testID: "host-last-error-details" }).props.onPress());
	const detail = page.tree.root.findByProps({ testID: "host-last-error-detail" });
	expect(textOf(detail)).toBe(diagnostic.detail);
	expect(Object.assign({}, ...[detail.props.style].flat()).fontFamily).toBe(fonts.mono);
});

it("suppresses a stale attach error on an attached host while still showing its failed operation", async () => {
	const stale = {
		code: "ssh-unreachable",
		summary: 'host "m5max" could not be reached',
		detail: "sshconn: run failed: exit status 255: no route to host",
	};
	const current = {
		code: "deploy-failed",
		summary: 'deploying to "m5max" failed',
		detail: "sshconn: deploy failed: exit status 1: push failed",
	};
	const fleet = scriptedFleet([
		hostRow("m5max", {
			attached: true,
			generation: 2,
			incarnationId: "m5max-2",
			lastAttachError: stale.summary,
			lastAttachDiagnostic: stale,
		}),
	]);
	fleet.client.on("evener/host/operations", () => ({
		operations: [
			operationRecord({
				state: "failed",
				result: { ok: false, message: current.summary, diagnostic: current },
			}),
		],
	}));
	const page = await mount(fleet, "m5max");

	expect(page.lastError()).toHaveLength(0);
	expect(renderedText(page.tree)).not.toContain(stale.summary);
	expect(textOf(page.tree.root.findByProps({ testID: "host-last-operation" }))).toBe(current.summary);
});

it("reads the newest operation for an online host and shows its failure behind Technical details", async () => {
	const diagnostic = {
		code: "evener-path-mismatch",
		summary: 'host "m5max" runs a different evener binary than the configured path',
		detail: "sshconn: hub restart failed: exit status 1: /opt/evener/evener",
	};
	const fleet = scriptedFleet([hostRow("m5max", { generation: 2, incarnationId: "m5max-2" })]);
	fleet.client.on("evener/host/operations", () => ({
		operations: [
			operationRecord({
				state: "failed",
				result: { ok: false, message: diagnostic.summary, diagnostic },
			}),
		],
	}));
	const page = await mount(fleet, "m5max");

	expect(fleet.calls.find((call) => call.method === "evener/host/operations")?.params).toEqual({
		name: "m5max",
		latest: true,
		limit: 200,
	});
	expect(textOf(page.tree.root.findByProps({ testID: "host-last-operation" }))).toBe(diagnostic.summary);
	expect(renderedText(page.tree)).not.toContain(diagnostic.detail);

	await act(async () => page.tree.root.findByProps({ testID: "host-operation-details" }).props.onPress());
	expect(textOf(page.tree.root.findByProps({ testID: "host-operation-detail" }))).toBe(diagnostic.detail);
});

it("falls back to the newest current-incarnation record when an older hub ignores latest", async () => {
	const older = {
		code: "deploy-failed",
		summary: "the previous incarnation's deploy failed",
		detail: "sshconn: exit status 1: previous incarnation",
	};
	const current = {
		code: "restart-failed",
		summary: "the current incarnation's restart failed",
		detail: "sshconn: exit status 1: current incarnation",
	};
	const fleet = scriptedFleet([hostRow("m5max", { generation: 2, incarnationId: "m5max-2" })]);
	fleet.client.on("evener/host/operations", () => ({
		operations: [
			operationRecord({
				id: "op-1",
				generation: 1,
				incarnationId: "m5max-1",
				state: "failed",
				result: { ok: false, message: older.summary, diagnostic: older },
			}),
			operationRecord({ id: "op-2", generation: 2, incarnationId: "m5max-2", state: "complete" }),
			operationRecord({
				id: "op-3",
				generation: 2,
				incarnationId: "m5max-2",
				state: "failed",
				result: { ok: false, message: current.summary, diagnostic: current },
			}),
		],
	}));
	const page = await mount(fleet, "m5max");

	expect(textOf(page.tree.root.findByProps({ testID: "host-last-operation" }))).toBe(current.summary);
	expect(renderedText(page.tree)).not.toContain(older.summary);
});

it("offers no Connect while the hub is already reaching for the host", async () => {
	const page = await mount(scriptedFleet([hostRow("studio", { attached: false, midAttach: true })]), "studio");
	expect(page.status()).toEqual(["reconnecting"]);
	expect(page.button("Connect")).toBeNull();
	expect(page.footers()).toEqual(["reconnecting"]);
});

it("connects a host, reading Connecting… while the hub attaches it", async () => {
	const fleet = scriptedFleet([hostRow("attic", { attached: false })]);
	fleet.attach.hold = true;
	const page = await mount(fleet, "attic");
	await act(async () => page.button("Connect")?.props.onPress());
	expect(page.button("Connecting…")?.props.accessibilityState.disabled).toBe(true);
	expect(fleet.calls.some((call) => call.method === "evener/host/attach")).toBe(true);
	expect(page.status()).toEqual(["connecting"]);
	await act(async () => fleet.releaseAttach());
	await settle();
	expect(page.status()).toEqual(["connected"]);
	expect(page.button("Connect")).toBeNull();
});

it("drops Connecting… as soon as the rows say the host is attached", async () => {
	const fleet = scriptedFleet([hostRow("attic", { attached: false })]);
	fleet.attach.hold = true;
	const page = await mount(fleet, "attic");
	await act(async () => page.button("Connect")?.props.onPress());
	// The hub's supervisor attaches it while the Connect is still out.
	fleet.hosts = [hostRow("attic")];
	await act(async () => page.hosts.read());
	expect(page.status()).toEqual(["connected"]);
	expect(page.button("Connecting…")).toBeNull();
	await act(async () => fleet.releaseAttach());
});

it("keeps the remote build separate from the controller through Connect and refresh", async () => {
	const fleet = scriptedFleet([hostRow("attic", { attached: false })]);
	const page = await mount(fleet, "attic");
	for (const hubVersion of ["remote-build-a", undefined, "remote-build-b"]) {
		fleet.hosts = [hostRow("attic", { attached: false, hubVersion })];
		await act(async () => page.hosts.read());
		await act(async () => page.button("Connect")?.props.onPress());
		await settle();
		await act(async () => page.hosts.read());
		expect(page.status()).toEqual(["connected"]);
		expect(page.hosts.getSnapshot().rows?.[0]?.hubVersion).toBe(hubVersion);
		const [valueNode] = page.labelled("Version")?.findAllByProps({ testID: "row-value" }) ?? [];
		if (!valueNode) throw new Error("version value missing");
		// RowValue renders the host value before its separate controller tag.
		const [versionText] = valueNode.findAll((node) => node.type === ("Text" as never));
		if (!versionText) throw new Error("version text missing");
		if (hubVersion !== undefined) expect(textOf(versionText)).toBe(hubVersion);
		else {
			expect(textOf(versionText)).not.toContain("remote-build-a");
			expect(page.footers()).not.toContain("drift");
		}
		expect(textOf(versionText)).not.toContain("0.9.412");
	}
	expect(fleet.calls.filter((call) => call.method === "evener/host/attach")).toHaveLength(3);
	expect(fleet.calls.some((call) => call.method === "evener/host/deploy")).toBe(false);
});

it("says why the hub refused to connect a host", async () => {
	const fleet = scriptedFleet([hostRow("attic", { attached: false })]);
	fleet.attach.refuse = "host key mismatch";
	const page = await mount(fleet, "attic");
	await act(async () => page.button("Connect")?.props.onPress());
	await settle();
	expect(renderedText(page.tree)).toContain("host key mismatch");
	expect(page.button("Connect")).not.toBeNull();
});

it("drops a refused Connect's message once the hub attaches the host on its own", async () => {
	const fleet = scriptedFleet([hostRow("attic", { attached: false })]);
	fleet.attach.refuse = "host key mismatch";
	const page = await mount(fleet, "attic");
	await act(async () => page.button("Connect")?.props.onPress());
	await settle();
	fleet.hosts = [hostRow("attic")];
	await act(async () => page.hosts.read());
	expect(page.status()).toEqual(["connected"]);
	expect(renderedText(page.tree)).not.toContain("host key mismatch");
});

it("says a host's version is unknown when the hub doesn't know it", async () => {
	const page = await mount(scriptedFleet([hostRow("attic", { os: "linux", arch: "x86_64" })]), "attic");
	// The row still says something, with no version and no drift tag.
	const [valueNode] = page.labelled("Version")?.findAllByProps({ testID: "row-value" }) ?? [];
	if (!valueNode) throw new Error("no Version value");
	const value = textOf(valueNode);
	expect(value).not.toBe("");
	expect(value).not.toMatch(/\d/);
});

it("holds Connect while the phone's connection is down", async () => {
	const page = await mount(scriptedFleet([hostRow("attic", { attached: false })]), "attic", { ready: false });
	expect(page.button("Connect")?.props.accessibilityState.disabled).toBe(true);
});

it("goes back when the host leaves the hub's list", async () => {
	const fleet = scriptedFleet([hostRow("attic")]);
	const page = await mount(fleet, "attic");
	expect(page.navigation.goBack).not.toHaveBeenCalled();
	fleet.hosts = [];
	await act(async () => page.hosts.read());
	expect(page.navigation.goBack).toHaveBeenCalledTimes(1);
});

const confirmRemove = async () => {
	const alert = alertRequests.at(-1);
	await act(async () => alert?.buttons?.find((button) => button.text === "Remove")?.onPress?.());
	await settle();
};

it.each([
	["a host the app or web added", "sidecar"],
	["a host from hub.toml", "hub.toml"],
])("offers Edit and Remove on %s (spec 12)", async (_name, origin) => {
	const page = await mount(scriptedFleet([hostRow("attic", { origin })]), "attic");
	// Edit pushes its own page, so it carries a chevron.
	expect(
		page.button("Edit")?.findAll((node) => String(node.type) === "SymbolView" && node.props.name === "chevron.right"),
	).toHaveLength(1);
	await act(async () => page.button("Edit")?.props.onPress());
	expect(page.navigation.navigate).toHaveBeenCalledWith("HostEdit", { hubId: "hub-1", name: "attic" });
	expect(page.button("Remove")).not.toBeNull();
});

it("removes a host once confirmed, then goes back as it leaves the list", async () => {
	alertRequests.length = 0;
	const fleet = scriptedFleet([hostRow("attic")]);
	const page = await mount(fleet, "attic");
	await act(async () => page.button("Remove")?.props.onPress());
	expect(alertRequests.at(-1)?.title).toContain("attic");
	expect(alertRequests.at(-1)?.buttons?.find((button) => button.text === "Remove")?.style).toBe("destructive");
	expect(fleet.calls.some((call) => call.method === "evener/host/remove")).toBe(false);
	await confirmRemove();
	expect(fleet.calls.some((call) => call.method === "evener/host/remove")).toBe(true);
	expect(page.navigation.goBack).toHaveBeenCalledTimes(1);
});

it("says why the hub refused to remove a host, and stays", async () => {
	alertRequests.length = 0;
	const fleet = scriptedFleet([hostRow("attic")]);
	fleet.refuse.remove = new WireError('host "attic" has live sessions', -32000);
	const page = await mount(fleet, "attic");
	await act(async () => page.button("Remove")?.props.onPress());
	await confirmRemove();
	expect(renderedText(page.tree)).toContain('host "attic" has live sessions');
	expect(page.navigation.goBack).not.toHaveBeenCalled();
});

it("holds Edit and Remove while the phone's connection is down", async () => {
	const page = await mount(scriptedFleet([hostRow("attic")]), "attic", { ready: false });
	expect(page.button("Edit")?.props.accessibilityState.disabled).toBe(true);
	expect(page.button("Remove")?.props.accessibilityState.disabled).toBe(true);
});

it("refreshes the latest operation when Connect succeeds and clears the old failure", async () => {
	const fleet = scriptedFleet([hostRow("attic", { attached: false, generation: 2, incarnationId: "inc-2" })]);
	let operations: OperationRecord[] = [
		operationRecord({
			id: "op-1",
			generation: 2,
			incarnationId: "inc-2",
			state: "failed",
			result: {
				ok: false,
				message: "old provisioning failure",
				diagnostic: { code: "deploy-failed", summary: "old provisioning failure", detail: "raw old detail" },
			},
		}),
	];
	fleet.client.on("evener/host/operations", () => ({ operations }));
	const page = await mount(fleet, "attic");
	await settle();
	expect(renderedText(page.tree)).toContain("old provisioning failure");

	operations = [
		operationRecord({
			id: "op-2",
			generation: 2,
			incarnationId: "inc-2",
			state: "complete",
			result: { ok: true, message: "operation complete" },
		}),
	];
	fleet.hosts = [hostRow("attic", { attached: true, generation: 2, incarnationId: "inc-2" })];
	await act(async () => page.button("Connect")?.props.onPress());
	await settle();
	expect(renderedText(page.tree)).not.toContain("old provisioning failure");
});

it("normalizes a raw Connect RPC refusal and hides raw details behind Technical details", async () => {
	const raw =
		'host attach deploy failed: sshconn: deployed build is not stamped by this controller: host "flower-garden" still reports version "oldsha" after deploy, want "newsha"; set -deploy-binary <path>';
	// Even when the row itself carries no structured diagnostic yet, the Connect
	// RPC refusal is normalized so raw transport prefixes stay folded behind
	// Technical details instead of printing inline in the footer.
	const fleet = scriptedFleet([hostRow("flower-garden", { attached: false })]);
	fleet.attach.refuse = raw;
	const page = await mount(fleet, "flower-garden");
	await act(async () => page.button("Connect")?.props.onPress());
	await settle();
	expect(renderedText(page.tree)).not.toContain("host attach deploy failed");
	expect(renderedText(page.tree)).not.toContain("set -deploy-binary");
	const detailsToggle = page.tree.root.findByProps({ testID: "host-last-error-details" });
	await act(async () => detailsToggle.props.onPress());
	expect(renderedText(page.tree)).toContain(raw);
});

it("surfaces a fresh Connect refusal even when the detached row already carried an older attach error", async () => {
	const oldDiagnostic = {
		code: "ssh-host-key",
		summary: "old host key failure",
		detail: "sshconn: run failed: Host key verification failed.",
	};
	const fleet = scriptedFleet([
		hostRow("attic", {
			attached: false,
			lastAttachError: oldDiagnostic.summary,
			lastAttachDiagnostic: oldDiagnostic,
		}),
	]);
	fleet.attach.refuse = "request timed out waiting for host gate";
	const page = await mount(fleet, "attic");
	expect(renderedText(page.tree)).toContain(oldDiagnostic.summary);

	await act(async () => page.button("Connect")?.props.onPress());
	await settle();
	expect(renderedText(page.tree)).toContain("request timed out waiting for host gate");
	expect(renderedText(page.tree)).not.toContain(oldDiagnostic.summary);
});

it("follows an in-flight operation across focused host refreshes until it settles and reveals its failure", async () => {
	const fleet = scriptedFleet([hostRow("attic", { attached: false, generation: 2, incarnationId: "inc-2" })]);
	let currentOp = operationRecord({
		id: "op-prov-1",
		generation: 2,
		incarnationId: "inc-2",
		kind: "deploy",
		state: "pending",
	});
	fleet.client.on("evener/host/operations", () => ({ operations: [currentOp] }));

	const page = await mount(fleet, "attic");
	await settle();
	const callsAfterMount = fleet.calls.filter((call) => call.method === "evener/host/operations").length;
	expect(callsAfterMount).toBe(1);
	expect(renderedText(page.tree)).not.toContain("push binary failed");

	// The provisioning push fails while the host remains detached on the same
	// generation/incarnation with no row attach diagnostic.
	currentOp = operationRecord({
		id: "op-prov-1",
		generation: 2,
		incarnationId: "inc-2",
		kind: "deploy",
		state: "failed",
		result: {
			ok: false,
			message: 'deploying the build to host "attic" failed',
			diagnostic: {
				code: "deploy-failed",
				summary: 'deploying the build to host "attic" failed',
				detail: "sshconn: deploy failed: push binary failed: exit status 1",
			},
		},
	});
	await act(async () => page.hosts.read());
	await settle();

	expect(textOf(page.tree.root.findByProps({ testID: "host-last-operation" }))).toBe(
		'deploying the build to host "attic" failed',
	);
	// Technical details stays collapsed by default until tapped.
	expect(renderedText(page.tree)).not.toContain("push binary failed");
	await act(async () => page.tree.root.findByProps({ testID: "host-operation-details" }).props.onPress());
	expect(renderedText(page.tree)).toContain("push binary failed");

	// Once settled, subsequent focused host refreshes do not keep polling operations.
	const callsAfterSettle = fleet.calls.filter((call) => call.method === "evener/host/operations").length;
	await act(async () => page.hosts.read());
	await settle();
	expect(fleet.calls.filter((call) => call.method === "evener/host/operations").length).toBe(callsAfterSettle);
});
