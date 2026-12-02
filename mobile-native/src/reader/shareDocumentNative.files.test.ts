// What the explicit Download's private copy does over its lifetime, measured on
// real files: readable and byte-identical while the sheet is open, reclaimed
// when that sheet settles either way, and gone only for the copy it made.
// expo-sharing stays a controlled sheet at the native boundary.
import { existsSync, mkdirSync, readFileSync, readdirSync, rmSync, statSync, writeFileSync } from "node:fs";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { afterAll, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";

/** The cache directory production writes into; harness.root is that directory. */
const CACHE_URI = "file:///cache";

const harness = vi.hoisted(() => ({
	root: "",
	/** One scripted download body per transfer, in order. */
	bodies: [] as (Uint8Array | Error)[],
	downloads: [] as { url: string; destination: string }[],
	shared: [] as string[],
	sheets: [] as { resolve: () => void; reject: (error: Error) => void }[],
	/** Resolved when the next controlled sheet is ready to be dismissed. */
	presented: [] as (() => void)[],
	deleteThrows: false,
}));

function local(uri: string): string {
	return join(harness.root, uri.slice(`${CACHE_URI}/`.length));
}

/** Resolves when the share reaches the native sheet, replacing a timer. */
function sheetPresented(): Promise<void> {
	return new Promise((resolve) => harness.presented.push(resolve));
}

vi.mock("expo-file-system", () => {
	class DiskDirectory {
		uri: string;
		constructor(base: { uri: string }, name?: string) {
			this.uri = name === undefined ? base.uri : `${base.uri}/${name}`;
		}
		get exists(): boolean {
			try {
				return statSync(local(this.uri)).isDirectory();
			} catch {
				return false;
			}
		}
		create(): void {
			mkdirSync(local(this.uri), { recursive: true });
		}
		list(): unknown[] {
			return readdirSync(local(this.uri)).map((entry) =>
				statSync(join(local(this.uri), entry)).isDirectory()
					? new DiskDirectory({ uri: this.uri }, entry)
					: new DiskFile({ uri: this.uri }, entry),
			);
		}
		delete(): void {
			if (harness.deleteThrows) throw new Error("directory is busy");
			rmSync(local(this.uri), { recursive: true });
		}
	}
	class DiskFile {
		uri: string;
		constructor(base: { uri: string }, name?: string) {
			this.uri = name === undefined ? base.uri : `${base.uri}/${name}`;
		}
		get exists(): boolean {
			try {
				return statSync(local(this.uri)).isFile();
			} catch {
				return false;
			}
		}
		delete(): void {
			if (harness.deleteThrows) throw new Error("file is busy");
			rmSync(local(this.uri));
		}
		static async downloadFileAsync(url: string, destination: { uri: string }): Promise<{ uri: string }> {
			harness.downloads.push({ url, destination: destination.uri });
			const body = harness.bodies.shift();
			if (!body) throw new Error("no scripted download");
			if (body instanceof Error) throw body;
			writeFileSync(local(destination.uri), body);
			return destination;
		}
	}
	return { Paths: { cache: { uri: CACHE_URI } }, Directory: DiskDirectory, File: DiskFile };
});

vi.mock("expo-sharing", () => ({
	isAvailableAsync: async () => true,
	shareAsync: async (url: string) => {
		harness.shared.push(url);
		await new Promise<void>((resolve, reject) => {
			harness.sheets.push({ resolve, reject });
			harness.presented.shift()?.();
		});
	},
}));

const target = (path: string, extra: Record<string, unknown> = {}) => ({
	origin: "https://hub.test",
	token: "secret",
	sessionRef: "local:abc",
	path,
	...extra,
});

const body = (seed: number): Uint8Array =>
	Uint8Array.from({ length: 700_000 }, (_, index) => (index * 31 + seed) % 256);

beforeAll(async () => {
	harness.root = await mkdtemp(join(tmpdir(), "evener-share-lifetime-"));
});

afterAll(async () => {
	await rm(harness.root, { recursive: true, force: true });
});

beforeEach(() => {
	harness.bodies = [];
	harness.downloads = [];
	harness.shared = [];
	harness.sheets = [];
	harness.presented = [];
	harness.deleteThrows = false;
	// harness.root is the cache directory itself, so resetting it resets every
	// path production, the sentinels, and the saved copy share.
	rmSync(harness.root, { recursive: true, force: true });
	mkdirSync(harness.root, { recursive: true });
	vi.resetModules();
});

describe("shareSessionDocument private-copy lifetime", () => {
	it("keeps the explicit Download's complete original bytes readable under its display name while the sheet is open", async () => {
		const bytes = body(1);
		harness.bodies.push(bytes);
		const { shareSessionDocument } = await import("./shareDocumentNative");

		const presented = sheetPresented();
		const sharing = shareSessionDocument(
			target("uploads/report-cfb8a6b9.csv", { namePath: "report.csv", explicitDownload: true }),
		);
		await presented;

		const offered = local(harness.downloads[0]?.destination ?? "");
		expect(harness.shared).toEqual([harness.downloads[0]?.destination]);
		expect(offered).toBe(join(dirname(offered), "report.csv"));
		expect(readFileSync(offered).equals(Buffer.from(bytes))).toBe(true);

		harness.sheets.shift()?.resolve();
		await sharing;
		expect(existsSync(offered)).toBe(false);
	});

	it("reclaims only its own copy after a save, leaving the separately saved bytes intact", async () => {
		const bytes = body(2);
		harness.bodies.push(bytes);
		const { shareSessionDocument } = await import("./shareDocumentNative");

		const presented = sheetPresented();
		const sharing = shareSessionDocument(target("reports/quarterly.pdf", { explicitDownload: true }));
		await presented;
		const offered = local(harness.downloads[0]?.destination ?? "");
		const saved = join(harness.root, "saved", "quarterly.pdf");
		mkdirSync(dirname(saved), { recursive: true });
		writeFileSync(saved, readFileSync(offered));

		harness.sheets.shift()?.resolve();
		await sharing;

		expect(existsSync(offered)).toBe(false);
		expect(readFileSync(saved).equals(Buffer.from(bytes))).toBe(true);
	});

	it("reclaims its copy when the sheet is cancelled", async () => {
		const bytes = body(3);
		harness.bodies.push(bytes);
		const { shareSessionDocument } = await import("./shareDocumentNative");

		const presented = sheetPresented();
		const sharing = shareSessionDocument(target("reports/summary.pdf", { explicitDownload: true }));
		await presented;
		const offered = local(harness.downloads[0]?.destination ?? "");

		harness.sheets.shift()?.resolve();
		await sharing;

		expect(existsSync(offered)).toBe(false);
	});

	it("reclaims its copy when the platform rejects the presentation", async () => {
		const bytes = body(4);
		const failure = new Error("presentation rejected");
		harness.bodies.push(bytes);
		const { shareSessionDocument } = await import("./shareDocumentNative");

		const presented = sheetPresented();
		const sharing = shareSessionDocument(target("reports/late.pdf", { explicitDownload: true }));
		await presented;
		const offered = local(harness.downloads[0]?.destination ?? "");

		harness.sheets.shift()?.reject(failure);
		await expect(sharing).rejects.toBe(failure);

		expect(existsSync(offered)).toBe(false);
	});

	it("lets a queued share progress with its own bytes and reclaims each copy", async () => {
		const firstBytes = body(5);
		const secondBytes = body(6);
		harness.bodies.push(firstBytes, secondBytes);
		const { shareSessionDocument } = await import("./shareDocumentNative");

		const firstPresented = sheetPresented();
		const first = shareSessionDocument(target("a.mp4", { explicitDownload: true }));
		const second = shareSessionDocument(target("b.mp4", { explicitDownload: true }));
		await firstPresented;
		expect(harness.downloads).toHaveLength(1);
		const firstOffered = local(harness.downloads[0]?.destination ?? "");
		expect(readFileSync(firstOffered).equals(Buffer.from(firstBytes))).toBe(true);

		const secondPresented = sheetPresented();
		harness.sheets.shift()?.resolve();
		await first;
		await secondPresented;

		expect(harness.downloads).toHaveLength(2);
		const secondOffered = local(harness.downloads[1]?.destination ?? "");
		expect(readFileSync(secondOffered).equals(Buffer.from(secondBytes))).toBe(true);
		expect(existsSync(firstOffered)).toBe(false);

		harness.sheets.shift()?.resolve();
		await second;
		expect(existsSync(secondOffered)).toBe(false);
	});

	it("keeps the ordinary Open in… copy and its URL after the sheet closes", async () => {
		const bytes = body(7);
		harness.bodies.push(bytes);
		const { shareSessionDocument } = await import("./shareDocumentNative");

		const presented = sheetPresented();
		const sharing = shareSessionDocument({
			...target("out/chart.png", { namePath: "chart.png" }),
			sessionRef: "elsewhere:abc",
		});
		await presented;
		const offered = local(harness.downloads[0]?.destination ?? "");

		harness.sheets.shift()?.resolve();
		await sharing;

		expect(harness.shared).toEqual([harness.downloads[0]?.destination]);
		expect(readFileSync(offered).equals(Buffer.from(bytes))).toBe(true);
	});

	it("never sweeps an unrelated cache sibling or another transfer's file", async () => {
		const shareRoot = local(`${CACHE_URI}/evener-share`);
		const sibling = join(shareRoot, "sibling.bin");
		const other = join(shareRoot, "downloads", "another-key", "keep.bin");
		expect(sibling.startsWith(shareRoot)).toBe(true);
		expect(other.startsWith(join(shareRoot, "downloads"))).toBe(true);
		mkdirSync(shareRoot, { recursive: true });
		writeFileSync(sibling, "sibling");
		mkdirSync(dirname(other), { recursive: true });
		writeFileSync(other, "keep");

		const bytes = body(8);
		harness.bodies.push(bytes);
		const { shareSessionDocument } = await import("./shareDocumentNative");
		const presented = sheetPresented();
		const sharing = shareSessionDocument(target("reports/owned.pdf", { explicitDownload: true }));
		await presented;
		const offered = local(harness.downloads[0]?.destination ?? "");
		const unrelated = join(dirname(offered), "unrelated.bin");
		writeFileSync(unrelated, "unrelated");

		harness.sheets.shift()?.resolve();
		await sharing;

		expect(existsSync(offered)).toBe(false);
		expect(readFileSync(sibling, "utf8")).toBe("sibling");
		expect(readFileSync(other, "utf8")).toBe("keep");
		expect(readFileSync(unrelated, "utf8")).toBe("unrelated");
	});

	it("does not remove a file the failed transfer never wrote", async () => {
		const failure = new Error("transfer failed");
		harness.bodies.push(failure);
		const { shareSessionDocument } = await import("./shareDocumentNative");
		const destination = join(
			local(`${CACHE_URI}/evener-share`),
			"downloads",
			"local_abc-reports-owned.pdf",
			"owned.pdf",
		);
		mkdirSync(dirname(destination), { recursive: true });
		writeFileSync(destination, "someone else's");

		const sharing = shareSessionDocument(target("reports/owned.pdf", { explicitDownload: true }));
		await expect(sharing).rejects.toBe(failure);

		expect(local(harness.downloads[0]?.destination ?? "")).toBe(destination);
		expect(readFileSync(destination, "utf8")).toBe("someone else's");
	});

	it("reports the sheet's rejection even when cleanup also fails", async () => {
		const bytes = body(9);
		const failure = new Error("sheet rejected");
		harness.bodies.push(bytes);
		harness.deleteThrows = true;
		const { shareSessionDocument } = await import("./shareDocumentNative");

		const presented = sheetPresented();
		const sharing = shareSessionDocument(target("reports/busy.pdf", { explicitDownload: true }));
		await presented;
		harness.sheets.shift()?.reject(failure);

		await expect(sharing).rejects.toBe(failure);
	});

	it("does not turn a finished share into a failed download when cleanup fails", async () => {
		const bytes = body(10);
		harness.bodies.push(bytes);
		harness.deleteThrows = true;
		const { shareSessionDocument } = await import("./shareDocumentNative");

		const presented = sheetPresented();
		const sharing = shareSessionDocument(target("reports/stuck.pdf", { explicitDownload: true }));
		await presented;
		harness.sheets.shift()?.resolve();

		await expect(sharing).resolves.toBeUndefined();
	});
});
