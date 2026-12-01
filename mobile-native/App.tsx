import {
	createNavigationContainerRef,
	DarkTheme,
	DefaultTheme,
	NavigationContainer,
	type NavigationState,
	StackActions,
} from "@react-navigation/native";
import { createNativeStackNavigator } from "@react-navigation/native-stack";
import { StatusBar } from "expo-status-bar";
import { useEffect, useRef, useState } from "react";
import { ActivityIndicator, useColorScheme, View } from "react-native";
import { SafeAreaProvider } from "react-native-safe-area-context";
import { AlertBannerHost } from "./src/alerts/AlertBannerHost";
import { AlertsProvider } from "./src/alerts/AlertsProvider";
import { useReportRoutes } from "./src/alerts/alertsContext";
import { ConnectionProvider, useConnection } from "./src/ConnectionProvider";
import { HubSheet } from "./src/hub/HubSheet";
import { FirstRunScreen } from "./src/hubs/FirstRunScreen";
import { locationForRoute, phoneLaunchStack, routeToSave } from "./src/location";
import { locations } from "./src/nativeLocation";
import { stackRoutes } from "./src/navigationRoutes";
import { useRootStackOptions } from "./src/rootStack";
import type { Routes } from "./src/screens";
import { appGroupSharePort } from "./src/share/appGroupSharePort";
import type { SharedPayload, SharePort, WorkspaceShare } from "./src/share/sharePayload";
import { ShareTargetSheet } from "./src/share/ShareTargetSheet";
import { useShareIntake } from "./src/share/useShareIntake";
import { ErrorMessage, useColors } from "./src/ui";
import { WorkspaceScreen } from "./src/WorkspaceScreen";

const Stack = createNativeStackNavigator<Routes>();
const navigationRef = createNavigationContainerRef<Routes>();

export default function App() {
	return (
		<SafeAreaProvider>
			<ConnectionProvider>
				<AlertsProvider>
					<Navigation />
				</AlertsProvider>
			</ConnectionProvider>
		</SafeAreaProvider>
	);
}

function Navigation() {
	const { loading, initialLocation, activeProfile, restorationError, state: connectionState } = useConnection();
	const hubId = activeProfile?.id;
	const [state, setState] = useState<NavigationState>();
	const [saveError, setSaveError] = useState<string | null>(null);
	const [offer, setOffer] = useState<SharedPayload | null>(null);
	const [share, setShare] = useState<WorkspaceShare>();
	const picker = useRef<string | null>(null);
	// Shares the live workspace holds: assigned until their receipt commits
	// them, so the intake skips them and a later share can still be offered.
	const assignedShares = useRef(new Map<string, { hubId: string; path: string }>());
	// One App Group directory for the app's life: the intake reads shares from
	// it and the workspace streams the files beside them from the same place.
	const [sharePort] = useState<SharePort>(() => appGroupSharePort());
	const intake = useShareIntake({
		ready: connectionState === "ready",
		onShare: setOffer,
		port: sharePort,
		skip: (id) => assignedShares.current.has(id),
	});
	const reportRoutes = useReportRoutes();
	const colors = useColors();
	const rootStackOptions = useRootStackOptions();
	const dark = useColorScheme() === "dark";

	useEffect(() => {
		if (!offer || !hubId || !state?.routes.some((route) => route.name === "Workspace")) return;
		picker.current = offer.id;
		navigationRef.navigate("ShareTarget", { item: offer });
		setOffer(null);
	}, [offer, hubId, state]);

	const route = state && routeToSave(state);
	useEffect(() => {
		if (!route || loading) return;
		try {
			locations.save(locationForRoute(route, hubId ?? null));
			setSaveError(null);
		} catch {
			setSaveError("This screen could not be saved for reopening after restart.");
		}
	}, [route, hubId, loading]);

	useEffect(() => {
		for (const [id, entry] of assignedShares.current) {
			if (!hubId || entry.hubId !== hubId) assignedShares.current.delete(id);
		}
		if (!share || hubId === share.hubId) return;
		setShare(undefined);
		intake.release();
	}, [share, hubId, intake]);

	/** Whether this receipt finished the share, so its caller can close a picker
	 * it opened for it. */
	function finishShare(id: string, placedPath?: string): boolean {
		// One share has one owner at a time: the destination its files stream
		// into. A superseded destination's receipt is a no-op while a newer
		// destination still owns the share, so a conversation the person sent
		// earlier cannot abort the stream a later one is reading.
		const owner = (share?.id === id ? share.path : undefined) ?? assignedShares.current.get(id)?.path;
		if (placedPath !== undefined && owner !== undefined && owner !== placedPath) return false;
		if (picker.current === id) picker.current = null;
		assignedShares.current.delete(id);
		setShare((current) => (current?.id === id ? undefined : current));
		setOffer((current) => (current?.id === id ? null : current));
		intake.forget(id);
		void intake.advance(id);
		return true;
	}

	function report(next: NavigationState | undefined) {
		setState(next);
		if (!next) return;
		reportRoutes(stackRoutes(next));
		// A navigation dispatch may render before its state-change notification.
		// Release shares only when leaving the destination they actually reached.
		if (route?.name !== "Workspace") return;
		const leftPath = (route.params as Routes["Workspace"])?.path;
		if (!leftPath) return;
		const front = routeToSave(next);
		const frontPath = front?.name === "Workspace" ? (front.params as Routes["Workspace"])?.path : undefined;
		if (frontPath === leftPath) return;
		for (const [id, entry] of assignedShares.current) {
			if (entry.path === leftPath) assignedShares.current.delete(id);
		}
		if (share && share.path === leftPath) {
			setShare(undefined);
			intake.release();
		}
	}

	if (loading) {
		return (
			<View style={{ flex: 1, justifyContent: "center", backgroundColor: colors.background }}>
				<ActivityIndicator accessibilityLabel="Loading saved hubs" />
			</View>
		);
	}
	return (
		<View style={{ flex: 1, backgroundColor: colors.background }}>
			<ErrorMessage message={saveError || restorationError} />
			<NavigationContainer
				ref={navigationRef}
				initialState={phoneLaunchStack(initialLocation)}
				onReady={() => report(navigationRef.getRootState())}
				onStateChange={report}
				theme={dark ? DarkTheme : DefaultTheme}
			>
				<StatusBar style={dark ? "light" : "dark"} />
				<Stack.Navigator screenOptions={rootStackOptions}>
					<Stack.Screen name="Hubs" component={FirstRunScreen} options={{ headerShown: false }} />
					<Stack.Screen name="Workspace" options={{ headerShown: false, gestureEnabled: false }}>
						{(props) => (
							<WorkspaceScreen
								{...props}
								share={share}
								sharePort={sharePort}
								onSharePlaced={(id, path) => {
									const front = navigationRef.getCurrentRoute();
									if (!finishShare(id, path)) return;
									if (front?.name === "ShareTarget" && (front.params as Routes["ShareTarget"]).item.id === id) {
										navigationRef.goBack();
									}
								}}
							/>
						)}
					</Stack.Screen>
					<Stack.Screen name="Hub" component={HubSheet} options={{ presentation: "modal", headerShown: false }} />
					<Stack.Screen name="ShareTarget" options={{ presentation: "modal", title: "Share to Evener" }}>
						{({ navigation, route: target }) => (
							<ShareTargetSheet
								navigation={navigation}
								route={target}
								onChoose={(destinationHub, path, item) => {
									if (!hubId || destinationHub !== hubId || picker.current !== item.id) return;
									picker.current = null;
									assignedShares.current.set(item.id, { hubId: destinationHub, path });
									// Release the picker slot now so another share arriving before this
									// draft sends can still be offered; assignedShares keeps this share
									// out of the next scan until it settles or the user leaves its target.
									intake.release();
									navigation.dispatch(StackActions.popTo("Workspace", { hubId, path }));
									setShare({ ...item, hubId, path });
								}}
								onDiscarded={(item) => finishShare(item.id)}
								onClosed={() => {
									if (picker.current === target.params.item.id) {
										picker.current = null;
										intake.release();
									}
								}}
							/>
						)}
					</Stack.Screen>
				</Stack.Navigator>
				<AlertBannerHost navigation={navigationRef} />
			</NavigationContainer>
		</View>
	);
}
