// Inspect the Android permissions Expo generates from source.
import { mkdtempSync, rmdirSync, symlinkSync, unlinkSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { getPrebuildConfigAsync } from "@expo/prebuild-config";
import { compileModsAsync } from "expo/config-plugins";
import { expect, it } from "vitest";

it("generates camera permissions and blocks microphone access on Android", async () => {
	const root = join(__dirname, "..");
	const { exp } = await getPrebuildConfigAsync(root, { platforms: ["android"] });
	const projectRoot = mkdtempSync(join(process.env.EVENER_SCRATCH_DIR ?? tmpdir(), "camera-permission-"));
	try {
		symlinkSync(join(root, "node_modules"), join(projectRoot, "node_modules"), "dir");
		try {
			const config = await compileModsAsync(exp, { projectRoot, platforms: ["android"], introspect: true });
			const permissions = config._internal?.modResults.android.manifest.manifest["uses-permission"];
			expect(permissions).toContainEqual({
				$: { "android:name": "android.permission.RECORD_AUDIO", "tools:node": "remove" },
			});
			expect(permissions).toContainEqual({ $: { "android:name": "android.permission.CAMERA" } });
		} finally {
			unlinkSync(join(projectRoot, "node_modules"));
		}
	} finally {
		rmdirSync(projectRoot);
	}
}, 60_000);
