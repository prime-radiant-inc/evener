# Native branding provenance

For the visual identity inside the app, use [Evener’s visual voice](../docs/product/visual-voice.md). This page covers the Expo app icon and launch artwork.

The native app reuses the existing production Evener PWA mark byte-for-byte:
`assets/evener-icon.png` is copied from
`../cmd/evener-hub/assets/icon-512.png` (SHA-256
`e25c17d290e8302388dee529834d9fd7c7be371073581764bb2a06d5cada1133`).
`app.config.js` points Expo's app icon at this local copy for the Android app. The adaptive
foreground, background and monochrome layers are defined separately. The previous Expo fixture remains at
`assets/icon.png` for history and is no longer referenced.

The root `backgroundColor` and the `expo-splash-screen` config plugin both use
the production mark background (`#0a0a0e`). The launch screen reuses the same
canonical mark at 120 points with contain mode. Review the generated native launch screen after prebuild.
