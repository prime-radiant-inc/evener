/** @type {import("expo/config").ExpoConfig} */
const config = {
	expo: {
		name: "Evener",
		slug: "evener-native",
		version: "0.3.18",
		platforms: ["android", "web"],
		// Allow rotation so the Board and conversation can use a wider display.
		orientation: "default",
		icon: "./assets/evener-icon.png",
		userInterfaceStyle: "automatic",
		backgroundColor: "#0a0a0e",
		android: {
			blockedPermissions: ["android.permission.RECORD_AUDIO"],
			adaptiveIcon: {
				backgroundColor: "#E6F4FE",
				foregroundImage: "./assets/android-icon-foreground.png",
				backgroundImage: "./assets/android-icon-background.png",
				monochromeImage: "./assets/android-icon-monochrome.png",
			},
			predictiveBackGestureEnabled: false,
			package: "com.primeradiant.evener.mobile",
		},
		web: {
			favicon: "./assets/favicon.png",
		},
		plugins: [
			"./plugins/with-shared-sources",
			"expo-secure-store",
			[
				"expo-build-properties",
				{
					android: {
						// Local hubs may use plain HTTP. src/connection.ts refuses every
						// non-local http origin before a token reaches a socket, so the
						// platform's cleartext permission stays scoped to the LAN/tailnet.
						usesCleartextTraffic: true,
					},
				},
			],
			"expo-sqlite",
			[
				"expo-font",
				{
					fonts: [
						"./node_modules/@expo-google-fonts/source-serif-4/400Regular/SourceSerif4_400Regular.ttf",
						"./node_modules/@expo-google-fonts/source-serif-4/400Regular_Italic/SourceSerif4_400Regular_Italic.ttf",
						"./node_modules/@expo-google-fonts/source-serif-4/600SemiBold/SourceSerif4_600SemiBold.ttf",
						"./node_modules/@expo-google-fonts/source-serif-4/600SemiBold_Italic/SourceSerif4_600SemiBold_Italic.ttf",
					],
				},
			],
			[
				"expo-image-picker",
				{
					photosPermission: "Choose images to attach to your Evener conversations.",
					cameraPermission:
						"Scan the pairing code shown in Evener on your computer, or take photos to attach to your conversations.",
				},
			],
			[
				"expo-splash-screen",
				{
					backgroundColor: "#0a0a0e",
					image: "./assets/evener-icon.png",
					imageWidth: 120,
					resizeMode: "contain",
				},
			],
			"expo-web-browser",
			[
				"expo-camera",
				{
					cameraPermission:
						"Scan the pairing code shown in Evener on your computer, or take photos to attach to your conversations.",
					recordAudioAndroid: false,
				},
			],
		],
		scheme: "evener-native",
	},
};

module.exports = config;
