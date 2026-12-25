import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import {
	copyFileSync,
	mkdirSync,
	mkdtempSync,
	readFileSync,
	readdirSync,
	rmSync,
	statSync,
	writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, beforeEach, it } from "node:test";

let root;
let manifest;
const output = () => join(root, "resources/wake-models.json");
const priorOutput = '{"id":"prior-build"}\n';
const MODEL_NAMES = ["melspectrogram", "embedding", "classifier"];

beforeEach(() => {
	root = mkdtempSync(join(process.env.EVENER_SCRATCH_DIR || tmpdir(), "wake-installer-"));
	copyInstaller(root);
	manifest = {
		id: "installer-test",
		phrase: "Hey Evener.",
		settings: { threshold: 0.99, releaseThreshold: 0.5, hopSamples: 1280, holdoffMs: 2500, embeddingFrames: 16 },
	};
	for (const name of MODEL_NAMES) {
		const bytes = Buffer.from(`installer checksum fixture: ${name}`);
		writeFileSync(join(root, `${name}.onnx`), bytes);
		manifest[name] = {
			file: `${name}.onnx`,
			source: `./${name}.onnx`,
			sha256: createHash("sha256").update(bytes).digest("hex"),
		};
	}
});

afterEach(() => rmSync(root, { recursive: true, force: true }));

function copyInstaller(dir) {
	mkdirSync(join(dir, "resources"), { recursive: true });
	// The real installer downloads Silero against a pinned checksum. The suite must
	// not depend on that download or on the checkout's copy, so its copy verifies a
	// fixture asset against the fixture's own checksum.
	const silero = Buffer.from("installer silero fixture");
	writeFileSync(join(dir, "resources/silero_vad.onnx"), silero);
	writeFileSync(
		join(dir, "ensure-model.mjs"),
		readFileSync(new URL("./ensure-model.mjs", import.meta.url), "utf8").replace(
			/6b99cbfd39246b6706f98ec13c7c50c6b299181f2474fa05cbc8046acc274396/,
			createHash("sha256").update(silero).digest("hex"),
		),
	);
}

function runInstaller(dir, args = []) {
	const result = spawnSync(process.execPath, [join(dir, "ensure-model.mjs"), ...args], {
		encoding: "utf8",
		timeout: 10000,
	});
	if (result.error) throw result.error;
	return result;
}

function writeManifest(dir = root) {
	writeFileSync(join(dir, "wake-models.custom.json"), JSON.stringify(manifest));
}

function install() {
	writeManifest();
	return runInstaller(root);
}

// Mirrors the real layout: <app>/modules/evener-voice/ensure-model.mjs reads <app>/package.json.
function appFixture({ exclude, defaultManifest = false } = {}) {
	const app = join(root, "app");
	const moduleDir = join(app, "modules/evener-voice");
	copyInstaller(moduleDir);
	if (exclude !== undefined)
		writeFileSync(join(app, "package.json"), JSON.stringify({ expo: { autolinking: { ios: { exclude } } } }));
	if (defaultManifest) {
		for (const name of MODEL_NAMES)
			copyFileSync(join(root, `${name}.onnx`), join(moduleDir, `${name}.onnx`));
		writeManifest(moduleDir);
	}
	return { moduleDir, run: (...args) => runInstaller(moduleDir, args) };
}

for (const [field, value] of [
	["id", ""],
	["id", "   "],
	["id", null],
	["phrase", ""],
	["phrase", 42],
	["threshold", 0],
	["threshold", 1.01],
	["threshold", "0.99"],
	["threshold", null],
	["releaseThreshold", -0.1],
	["releaseThreshold", 0.99],
	["releaseThreshold", 0.989999999], // Equal to threshold after Swift Float decoding.
	["releaseThreshold", "0.5"],
	["hopSamples", 0],
	["hopSamples", 1281],
	["hopSamples", 16640],
	["hopSamples", "1280"],
	["holdoffMs", -1],
	["holdoffMs", 1.5],
	["holdoffMs", "2500"],
	["embeddingFrames", 0],
	["embeddingFrames", 121],
	["embeddingFrames", 1.5],
])
	it(`rejects invalid ${field}=${JSON.stringify(value)} without replacing the packaged manifest`, () => {
		if (field === "id" || field === "phrase") manifest[field] = value;
		else manifest.settings[field] = value;
		writeFileSync(output(), priorOutput);
		const result = install();
		assert.notEqual(result.status, 0, result.stderr);
		assert.ok(result.stderr.includes("Invalid wake manifest"), result.stderr);
		assert.deepEqual(readFileSync(output(), "utf8"), priorOutput);
		assert.deepEqual(readdirSync(join(root, "resources")), ["silero_vad.onnx", "wake-models.json"]);
	});

it("rejects missing settings before installing wake assets", () => {
	delete manifest.settings;
	const result = install();
	assert.notEqual(result.status, 0, result.stderr);
	assert.ok(result.stderr.includes("Invalid wake manifest"), result.stderr);
	assert.deepEqual(readdirSync(join(root, "resources")), ["silero_vad.onnx"]);
});

for (const embeddingFrames of [1, 120])
	it(`accepts boundary settings with ${embeddingFrames} embedding frames`, () => {
		manifest.settings = { threshold: 1, releaseThreshold: 0, hopSamples: 15360, holdoffMs: 0, embeddingFrames };
		const result = install();
		assert.equal(result.status, 0, result.stderr);
		const packaged = JSON.parse(readFileSync(output(), "utf8"));
		assert.deepEqual(packaged.settings, manifest.settings);
		assert.deepEqual(packaged.classifier, { file: "classifier.onnx", sha256: manifest.classifier.sha256 });
	});

it("replaces a truncated output atomically and leaves no temporary file", () => {
	writeFileSync(output(), '{"id":');
	const oldInode = statSync(output()).ino;
	const result = install();
	assert.equal(result.status, 0, result.stderr);
	assert.deepEqual(JSON.parse(readFileSync(output(), "utf8")).id, manifest.id);
	assert.notEqual(statSync(output()).ino, oldInode);
	assert.deepEqual(readdirSync(join(root, "resources")).sort(), [
		"classifier.onnx",
		"embedding.onnx",
		"melspectrogram.onnx",
		"silero_vad.onnx",
		"wake-models.json",
	]);
	const repeated = install();
	assert.equal(repeated.status, 0, repeated.stderr);
});

it("still refuses a corrupt cached model without replacing the build input", () => {
	writeFileSync(output(), priorOutput);
	writeFileSync(join(root, "resources/classifier.onnx"), "corrupt");
	const result = install();
	assert.notEqual(result.status, 0, result.stderr);
	assert.ok(result.stderr.includes("Existing classifier.onnx checksum mismatch; refusing to replace it"), result.stderr);
	assert.deepEqual(readFileSync(output(), "utf8"), priorOutput);
});

it("skips the postinstall install while the app excludes evener-voice", () => {
	// A nonexistent source makes any install attempt fail, so exit 0 proves the manifest was not read.
	for (const name of ["melspectrogram", "embedding", "classifier"]) manifest[name].source = `./missing-${name}.onnx`;
	const app = appFixture({ exclude: ["evener-voice"], defaultManifest: true });
	const result = app.run("--skip-if-excluded");
	assert.equal(result.status, 0, result.stderr);
	assert.deepEqual(readdirSync(join(app.moduleDir, "resources")), ["silero_vad.onnx"]);
});

for (const [label, options] of [
	["without an exclusion entry", { exclude: [] }],
	["without an app package", {}],
])
	it(`still installs with --skip-if-excluded ${label}`, () => {
		writeManifest();
		const app = appFixture(options);
		const result = app.run("--skip-if-excluded", "--wake-manifest", join(root, "wake-models.custom.json"));
		assert.equal(result.status, 0, result.stderr);
		assert.deepEqual(JSON.parse(readFileSync(join(app.moduleDir, "resources/wake-models.json"), "utf8")).id, manifest.id);
	});

it("installs the default manifest while the app excludes evener-voice when the flag is absent", () => {
	const app = appFixture({ exclude: ["evener-voice"], defaultManifest: true });
	const result = app.run();
	assert.equal(result.status, 0, result.stderr);
	assert.deepEqual(JSON.parse(readFileSync(join(app.moduleDir, "resources/wake-models.json"), "utf8")).id, manifest.id);
});
