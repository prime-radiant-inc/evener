// A host's detail in the Hub (spec 12): its state in words, its last-known
// version beside the drift tag, its system, live sessions and project roots;
// the hub's last error reaching it while it is offline, split into its clean
// summary and a Technical details disclosure, and the newest operation's
// failure in the same shape;
// Connect for a host the hub isn't attached to or already retrying; and Edit
// and Remove on every host, hub.toml's included (spec 12), through the guarded
// host mutations.
import {
	friendlyErrorMessage,
	type HostDiagnostic,
	latestOperationFromPage,
	lifecycleStateClass,
	normalizeHostDiagnostic,
	operationShownInIncarnation,
	type OperationRecord,
	resolveAttachDiagnostic,
} from "@evener/appwire-client";
import type { NativeStackScreenProps } from "@react-navigation/native-stack";
import { useEffect, useRef, useState } from "react";
import { Alert, Text } from "react-native";
import { whenReady } from "../connectionDisplay";
import { fonts, scaledType, space, uiType } from "../design/tokens";
import { destructiveButton } from "../haptics";
import { hostStatus, systemLabel, VERSION_DRIFT_FOOTER, versionDriftTag } from "../hosts/hostStatus";
import { liveSessionsText } from "../hosts/liveCounts";
import { Group, GroupedPage, GroupFooter, Row, RowValue } from "../sheet/Grouped";
import { SheetStatus } from "../sheet/SheetStatus";
import { HostsNotListed } from "../hosts/HostsNotListed";
import { allowFontScaling, useColors, useTextScale } from "../ui";
import { type HubRoutes, useHubSheet } from "./hubSheetContext";
import { useHostsOnScreen, useLeavesWithHost } from "./useHostsOnScreen";

interface TechnicalDetailsProps {
	open: boolean;
	onToggle: () => void;
	text: string;
	rowTestID: string;
	textTestID: string;
}

function TechnicalDetails({ open, onToggle, text, rowTestID, textTestID }: TechnicalDetailsProps) {
	const { palette } = useColors();
	const scale = useTextScale();
	return (
		<>
			<Row
				label="Technical details"
				testID={rowTestID}
				accessibilityLabel={open ? "Technical details, expanded" : "Technical details, collapsed"}
				onPress={onToggle}
			/>
			{open ? (
				<Text
					allowFontScaling={allowFontScaling}
					testID={textTestID}
					style={{
						color: palette.dangerInk,
						...scaledType(uiType.footnote, scale),
						fontFamily: fonts.mono,
						paddingHorizontal: space.rowInset,
						paddingVertical: space.rowPadding,
					}}
				>
					{text}
				</Text>
			) : null}
		</>
	);
}

export function HostDetailPage({ navigation, route }: NativeStackScreenProps<HubRoutes, "HostDetail">) {
	const { name } = route.params;
	const { hubId, hubName, ready, canUseConnection, hosts, client } = useHubSheet();
	const [removing, setRemoving] = useState(false);
	const [removeError, setRemoveError] = useState<string | null>(null);
	const [lastOperation, setLastOperation] = useState<OperationRecord | null>(null);
	const [operationRefreshSeq, setOperationRefreshSeq] = useState(0);
	const [connectBaselineDiagnostic, setConnectBaselineDiagnostic] = useState<HostDiagnostic | null>(null);
	const [attachDetailsOpen, setAttachDetailsOpen] = useState(false);
	const [operationDetailsOpen, setOperationDetailsOpen] = useState(false);
	const { palette } = useColors();
	const scale = useTextScale();
	const { state, loadError, liveCount, hubVersion } = useHostsOnScreen();
	const row = state?.rows?.find((candidate) => candidate.name === name);
	const generation = row?.generation;
	const incarnationId = row?.incarnationId;
	const attached = row?.attached;
	const rows = state?.rows;
	const rowsRef = useRef(rows);
	const operationInFlight =
		lastOperation !== null && lifecycleStateClass("hostOperation", lastOperation.state) === "active";
	// Reset per-host disclosure state only when switching hosts or incarnations.
	useEffect(() => {
		setLastOperation(null);
		setConnectBaselineDiagnostic(null);
		setAttachDetailsOpen(false);
		setOperationDetailsOpen(false);
	}, [name, generation, incarnationId]);
	// While an operation is observed in flight (for example startup reconnect
	// provisioning a detached host), follow it on each focused host refresh
	// until it settles so a terminal failure surfaces without reopening.
	useEffect(() => {
		if (rows === rowsRef.current) return;
		rowsRef.current = rows;
		if (operationInFlight) {
			setOperationRefreshSeq((n) => n + 1);
		}
	}, [rows, operationInFlight]);
	// The newest operation for the row's current incarnation. `latest: true`
	// asks the controller for one record; an older hub ignores the flag and
	// answers an ascending page up to the 200-record cap, whose tail is the
	// newest. Re-runs when attachment changes or Connect settles so a
	// successful provisioning clears a prior failure without reopening.
	useEffect(() => {
		if (!ready || client === null || generation === undefined || incarnationId === undefined) return;
		let cancelled = false;
		void (async () => {
			try {
				const response = await client.request("evener/host/operations", { name, latest: true, limit: 200 });
				if (cancelled) return;
				setLastOperation(
					latestOperationFromPage(
						response.operations.filter((operation) =>
							operationShownInIncarnation(operation, { generation, incarnationId }),
						),
					) ?? null,
				);
			} catch {
				// The attach diagnostic, when there is one, is still the page's truth.
			}
		})();
		return () => {
			cancelled = true;
		};
	}, [ready, client, name, generation, incarnationId, attached, operationRefreshSeq]);
	useLeavesWithHost(state ? !!row : null, navigation.goBack);
	if (!state || !row || !hosts) return <HostsNotListed hubName={hubName} error={loadError} />;
	const connecting = state.connecting.has(name);
	const status = hostStatus(row, connecting);
	const drift = versionDriftTag(row, hubVersion);
	const system = systemLabel(row);
	const roots = row.roots ?? [];
	const connectError = state.connectErrors.get(name);
	// The last attach's failure explains why the host is detached; once it is
	// attached, that error is stale and the page drops it (same rule as web).
	// When Connect just failed, resolveAttachDiagnostic prefers the row's
	// refreshed structured diagnostic when it describes that failure and
	// otherwise surfaces the normalized fresh Connect refusal so a stale row
	// error never hides a new refusal (for example a client timeout).
	const attachDiagnostic = row.attached ? null : resolveAttachDiagnostic(row, connectError, connectBaselineDiagnostic);
	const failedOperation =
		lastOperation !== null && (lastOperation.state === "failed" || lastOperation.state === "interrupted")
			? lastOperation
			: null;
	const operationDiagnostic =
		failedOperation === null || failedOperation.result === undefined
			? null
			: normalizeHostDiagnostic(failedOperation.result.message, failedOperation.result.diagnostic);
	const connect = async () => {
		setConnectBaselineDiagnostic(row.lastAttachDiagnostic ?? null);
		try {
			await hosts.connect(name);
		} finally {
			setOperationRefreshSeq((n) => n + 1);
		}
	};
	const remove = async () => {
		setRemoving(true);
		setRemoveError(null);
		try {
			// The host then leaves the list, and the page goes back with it.
			await hosts.remove(name);
		} catch (refusal) {
			setRemoveError(friendlyErrorMessage(refusal));
		} finally {
			setRemoving(false);
		}
	};
	const confirmRemove = () =>
		Alert.alert(`Remove ${name}?`, "The hub forgets this host. Add it again from the web app.", [
			{ text: "Cancel", style: "cancel" },
			// The alert can outlive the connection it opened on.
			destructiveButton(
				"Remove",
				whenReady(canUseConnection, () => void remove()),
			),
		]);
	return (
		<GroupedPage>
			<SheetStatus />
			<Group>
				<Row
					label="Status"
					value={<RowValue text={status.word} tone={status.tone === "attention" ? "attention" : "normal"} />}
					accessibilityLabel={`Status, ${status.word}`}
					testID={`host-status-${status.state}`}
				/>
				<Row
					label="Version"
					value={<RowValue text={row.hubVersion ?? "Unknown"} tag={drift ? { text: drift, tone: "gray" } : null} />}
					accessibilityLabel={["Version", row.hubVersion ?? "Unknown", drift].filter(Boolean).join(", ")}
				/>
				<Row label="System" value={system ?? "Unknown"} />
				<Row label="Sessions" value={liveSessionsText(liveCount(name), !row.attached)} />
				{roots.length > 0 ? (
					<Row label="Project roots" sub={roots.join("\n")} machineSub />
				) : (
					<Row label="Project roots" value="None" />
				)}
			</Group>
			{attachDiagnostic !== null ? (
				<Group label="Last error">
					<Text
						allowFontScaling={allowFontScaling}
						testID="host-last-error"
						style={{
							color: palette.dangerInk,
							...scaledType(uiType.footnote, scale),
							paddingHorizontal: space.rowInset,
							paddingVertical: space.rowPadding,
						}}
					>
						{attachDiagnostic.summary}
					</Text>
					{attachDiagnostic.detail !== null ? (
						<TechnicalDetails
							open={attachDetailsOpen}
							onToggle={() => setAttachDetailsOpen((open) => !open)}
							text={attachDiagnostic.detail}
							rowTestID="host-last-error-details"
							textTestID="host-last-error-detail"
						/>
					) : null}
				</Group>
			) : null}
			{failedOperation !== null && operationDiagnostic !== null ? (
				<Group label={failedOperation.kind === "restart" ? "Last restart" : "Last deploy"}>
					<Text
						allowFontScaling={allowFontScaling}
						testID="host-last-operation"
						style={{
							color: palette.dangerInk,
							...scaledType(uiType.footnote, scale),
							paddingHorizontal: space.rowInset,
							paddingVertical: space.rowPadding,
						}}
					>
						{operationDiagnostic.summary}
					</Text>
					{operationDiagnostic.detail !== null ? (
						<TechnicalDetails
							open={operationDetailsOpen}
							onToggle={() => setOperationDetailsOpen((open) => !open)}
							text={operationDiagnostic.detail}
							rowTestID="host-operation-details"
							textTestID="host-operation-detail"
						/>
					) : null}
				</Group>
			) : null}
			<Group>
				{!row.attached && (status.canConnect || connecting) ? (
					<Row
						label={connecting ? "Connecting…" : "Connect"}
						tone="accent"
						disabled={connecting || !ready}
						onPress={() => void connect()}
					/>
				) : null}
				<Row
					label="Edit"
					tone="accent"
					chevron
					disabled={!ready || removing}
					onPress={() => navigation.navigate("HostEdit", { hubId, name })}
				/>
				<Row
					label={removing ? "Removing…" : "Remove"}
					accessibilityLabel="Remove"
					tone="danger"
					disabled={!ready || removing}
					onPress={confirmRemove}
				/>
			</Group>
			{row.attached && drift ? (
				<GroupFooter testID="host-footer-drift">{VERSION_DRIFT_FOOTER}</GroupFooter>
			) : status.footer ? (
				<GroupFooter testID={`host-footer-${status.state}`}>{status.footer}</GroupFooter>
			) : null}
			{removeError ? <GroupFooter tone="danger">{removeError}</GroupFooter> : null}
		</GroupedPage>
	);
}
