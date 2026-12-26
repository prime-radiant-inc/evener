package codeworker_test

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/codemodewire"
)

// builtinFixtureBootstrapJS seeds the minimal Node surface the snapshot and
// restore codec contracts with: a Buffer brand, a require(), and the
// __evenerBuiltinModules__ registry the codec tags module namespaces against.
// The real confined fs/path/Buffer/process surface lives in the session
// bootstrap outside internal/codeworker; this fixture keeps the test
// self-contained inside the package.
const builtinFixtureBootstrapJS = `
(function() {
  class Buffer extends Uint8Array {
    toString() {
      let s = "";
      for (let i = 0; i < this.length; i++) s += String.fromCharCode(this[i]);
      return s;
    }
    static from(x) {
      if (typeof x === "string") {
        const b = new Uint8Array(x.length);
        for (let i = 0; i < x.length; i++) b[i] = x.charCodeAt(i) & 255;
        return new Buffer(b);
      }
      return new Buffer(x);
    }
    static alloc(n) { return new Buffer(new Uint8Array(n)); }
    static isBuffer(v) { return v instanceof Buffer; }
  }
  globalThis.Buffer = Buffer;

  const fs = {
    readFileSync: function (p) { return "fixture:" + p; },
  };
  const fsPromises = {
    readFile: function (p) { return Promise.resolve("fixture:" + p); },
  };
  fs.promises = fsPromises;
  globalThis.fs = fs;

  for (const mod of [fs, fsPromises]) {
    Object.defineProperty(mod, "default", { value: mod, writable: true, enumerable: false, configurable: true });
  }
  const modules = {
    "fs": fs,
    "fs/promises": fsPromises,
  };
  globalThis.__evenerBuiltinModules__ = modules;

  const req = function (name) {
    if (Object.prototype.hasOwnProperty.call(modules, name)) return modules[name];
    throw new Error("unknown module in test fixture: " + name);
  };
  globalThis.require = req;
  globalThis.__evener_imp__ = function (spec) {
    if (arguments.length === 0) {
      return Promise.reject(new TypeError("import() requires a specifier"));
    }
    return Promise.resolve().then(() => req(` + "`${spec}`" + `));
  };
})();
`

// initBuiltinWorker performs the one init handshake a worker accepts, with the
// fixture Node-module bootstrap, a small spill threshold so a multi-KiB Buffer
// exercises the spilled-blob restore path, and the optional snapshot/blobs a
// checkpoint round-trip produced.
func initBuiltinWorker(t *testing.T, h *testHarness, snapshot json.RawMessage, blobs map[string]struct {
	kind string
	data []byte
}) {
	t.Helper()
	h.sendInit(codemodewire.InitPayload{
		ProtocolVersion:         codemodewire.ProtocolVersion,
		BuildID:                 h.buildID,
		BootstrapJS:             builtinFixtureBootstrapJS,
		BlobSpillThresholdBytes: 4096,
		WorkspaceSnapshot:       snapshot,
	}, blobs)
}

// TestBootstrapSnapshotRestorePreservesBuiltinAliasesAndBufferBrand pins that
// a checkpoint round-trip keeps Node built-in aliases usable: a stored
// `require('fs')` namespace must come back as the live module object (not an
// empty shell whose methods are all undefined), and a stored Buffer must come
// back as a Buffer (isBuffer true, toString decoding UTF-8) both inline and
// through the spilled-blob path.
func TestBootstrapSnapshotRestorePreservesBuiltinAliasesAndBufferBrand(t *testing.T) {
	t.Parallel()

	src := startWorker(t, "test-snap-a", 1)
	initBuiltinWorker(t, src, nil, nil)
	done, blobs := src.evalSimple(1, `
		const fsAlias = require('fs');
		const fspAlias = require('fs/promises');
		const buf = Buffer.from('hi');
		const bigBuf = Buffer.alloc(8192);
		bigBuf[0] = 7;
		bigBuf[8191] = 9;
		return "saved";
	`)
	if !done.OK {
		t.Fatalf("setup cell failed: %s", done.Error)
	}
	if done.CheckpointError != "" {
		t.Fatalf("setup checkpoint failed: %s", done.CheckpointError)
	}
	if len(blobs) == 0 {
		t.Fatal("expected the 8 KiB Buffer to spill into a blob")
	}

	dst := startWorker(t, "test-snap-b", 1)
	initBuiltinWorker(t, dst, done.WorkspaceSnapshot, blobs)
	after, _ := dst.evalSimple(1, `
		return [
			typeof fsAlias.readFileSync,
			fsAlias === fs,
			fspAlias === fs.promises,
			Buffer.isBuffer(buf),
			buf.toString(),
			Buffer.isBuffer(bigBuf),
			bigBuf.length,
			bigBuf[0],
			bigBuf[8191],
		].join("|");
	`)
	if !after.OK {
		t.Fatalf("cell after restore failed: %s", after.Error)
	}
	var got string
	if err := json.Unmarshal(after.Result, &got); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	want := "function|true|true|true|hi|true|8192|7|9"
	if got != want {
		t.Fatalf("restored builtin aliases = %q, want %q\nfailed parts: %s", got, want, strings.Join(mismatchParts(got, want), ", "))
	}
}

func mismatchParts(got, want string) []string {
	g, w := strings.Split(got, "|"), strings.Split(want, "|")
	var out []string
	for i := range w {
		if i < len(g) && g[i] != w[i] {
			out = append(out, "field "+strconv.Itoa(i+1))
		}
	}
	if len(g) != len(w) {
		out = append(out, "field-count")
	}
	return out
}

// TestBootstrapSnapshotRestorePreservesBuiltinAliases checks that builtin
// module aliases, Buffer brands, Buffer subarray storage sharing, Buffer blob
// spill, and dynamic-import module singletons survive a cold snapshot restore.
func TestBootstrapSnapshotRestorePreservesBuiltinAliases(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name                         string
		srcBuildID                   string
		dstBuildID                   string
		srcCode                      string
		checkSetupCheckpoint         bool
		requireSpilledBlob           bool
		dstCode                      string
		want                         string
		requireMissingBuiltinRefusal bool
	}{
		{
			name:       "aliases_and_buffer_brand",
			srcBuildID: "test-snap-a",
			dstBuildID: "test-snap-b",
			srcCode: `
		const fsAlias = require('fs');
		const fspAlias = require('fs/promises');
		const buf = Buffer.from('hi');
		const bigBuf = Buffer.alloc(8192);
		bigBuf[0] = 7;
		bigBuf[8191] = 9;
		return "saved";
	`,
			checkSetupCheckpoint: true,
			requireSpilledBlob:   true,
			dstCode: `
		return [
			typeof fsAlias.readFileSync,
			fsAlias === fs,
			fspAlias === fs.promises,
			Buffer.isBuffer(buf),
			buf.toString(),
			Buffer.isBuffer(bigBuf),
			bigBuf.length,
			bigBuf[0],
			bigBuf[8191],
		].join("|");
	`,
			want: "function|true|true|true|hi|true|8192|7|9",
		},
		{
			name:       "buffer_subarray_aliasing",
			srcBuildID: "test-alias-a",
			dstBuildID: "test-alias-b",
			srcCode: `
		const buf = Buffer.alloc(64);
		const sub = buf.subarray(8, 16);
		const bigBuf = Buffer.alloc(8192);
		const bigSub = bigBuf.subarray(8100, 8192);
		return "saved";
	`,
			checkSetupCheckpoint: true,
			requireSpilledBlob:   true,
			dstCode: `
		sub[1] = 42;
		bigSub[91] = 43;
		return [
			Buffer.isBuffer(sub),
			sub.buffer === buf.buffer,
			sub.byteOffset,
			sub.length,
			buf[9],
			Buffer.isBuffer(bigSub),
			bigSub.buffer === bigBuf.buffer,
			bigSub.byteOffset,
			bigSub.length,
			bigBuf[8191],
		].join("|");
	`,
			want: "true|true|8|8|42|true|true|8100|92|43",
		},
		{
			name:       "dynamic_import_singleton",
			srcBuildID: "test-esm-ns-a",
			dstBuildID: "test-esm-ns-b",
			srcCode: `
		const fspF = await import('fs/promises');
		return "saved";
	`,
			dstCode: `
		return [
			typeof fspF.readFile,
			fspF.default === fs.promises,
			fspF === fs.promises,
		].join("|");
	`,
			want:                         "function|true|true",
			requireMissingBuiltinRefusal: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := startWorker(t, tc.srcBuildID, 1)
			initBuiltinWorker(t, src, nil, nil)
			done, blobs := src.evalSimple(1, tc.srcCode)
			if !done.OK {
				t.Fatalf("setup cell failed: %s", done.Error)
			}
			if tc.checkSetupCheckpoint && done.CheckpointError != "" {
				t.Fatalf("setup checkpoint failed: %s", done.CheckpointError)
			}
			if tc.requireSpilledBlob && len(blobs) == 0 {
				t.Fatal("expected the 8 KiB Buffer to spill into a blob")
			}
			dst := startWorker(t, tc.dstBuildID, 1)
			initBuiltinWorker(t, dst, done.WorkspaceSnapshot, blobs)
			after, _ := dst.evalSimple(1, tc.dstCode)
			if !after.OK {
				t.Fatalf("cell after restore failed: %s", after.Error)
			}
			var got string
			if err := json.Unmarshal(after.Result, &got); err != nil {
				t.Fatalf("decode result: %v", err)
			}
			if got != tc.want {
				t.Fatalf("restored value = %q, want %q\nfailed parts: %s", got, tc.want, strings.Join(mismatchParts(got, tc.want), ", "))
			}
			if tc.requireMissingBuiltinRefusal {
				noMod := startWorker(t, "test-builtin-missing", 1)
				noMod.send(codemodewire.FrameInit, 0, "init-missing-builtin", codemodewire.InitPayload{
					ProtocolVersion:   codemodewire.ProtocolVersion,
					BuildID:           noMod.buildID,
					BootstrapJS:       `globalThis.__evenerBuiltinModules__ = {};`,
					WorkspaceSnapshot: done.WorkspaceSnapshot,
				})
				frame := noMod.readFrame()
				if frame.Type != codemodewire.FrameReady {
					t.Fatalf("expected FrameReady, got %q", frame.Type)
				}
				var ready codemodewire.ReadyPayload
				if err := codemodewire.DecodePayload(frame, &ready); err != nil {
					t.Fatalf("decode ready payload: %v", err)
				}
				if ready.OK {
					t.Fatal("restore succeeded without fs/promises in __evenerBuiltinModules__, want failure")
				}
			}
		})
	}
}

// TestBootstrapSnapshotRestorePreservesBufferSubarrayAliasing pins that a
// restored Buffer subarray keeps sharing its parent's backing storage: the
// restore must rebrand the decoded view in place. Copying through
// Buffer.from would fork every subarray onto its own ArrayBuffer, reset
// byteOffset, and double the peak allocation for spilled Buffers.
func TestBootstrapSnapshotRestorePreservesBufferSubarrayAliasing(t *testing.T) {
	t.Parallel()

	src := startWorker(t, "test-alias-a", 1)
	initBuiltinWorker(t, src, nil, nil)
	done, blobs := src.evalSimple(1, `
		const buf = Buffer.alloc(64);
		const sub = buf.subarray(8, 16);
		const bigBuf = Buffer.alloc(8192);
		const bigSub = bigBuf.subarray(8100, 8192);
		return "saved";
	`)
	if !done.OK {
		t.Fatalf("setup cell failed: %s", done.Error)
	}
	if done.CheckpointError != "" {
		t.Fatalf("setup checkpoint failed: %s", done.CheckpointError)
	}
	if len(blobs) == 0 {
		t.Fatal("expected the 8 KiB Buffer to spill into a blob")
	}

	dst := startWorker(t, "test-alias-b", 1)
	initBuiltinWorker(t, dst, done.WorkspaceSnapshot, blobs)
	after, _ := dst.evalSimple(1, `
		sub[1] = 42;
		bigSub[91] = 43;
		return [
			Buffer.isBuffer(sub),
			sub.buffer === buf.buffer,
			sub.byteOffset,
			sub.length,
			buf[9],
			Buffer.isBuffer(bigSub),
			bigSub.buffer === bigBuf.buffer,
			bigSub.byteOffset,
			bigSub.length,
			bigBuf[8191],
		].join("|");
	`)
	if !after.OK {
		t.Fatalf("cell after restore failed: %s", after.Error)
	}
	var got string
	if err := json.Unmarshal(after.Result, &got); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	want := "true|true|8|8|42|true|true|8100|92|43"
	if got != want {
		t.Fatalf("restored subarray aliasing = %q, want %q\nfailed parts: %s", got, want, strings.Join(mismatchParts(got, want), ", "))
	}
}

// TestBootstrapSnapshotRestorePreservesDynamicImportSingleton pins the fixture
// registry's cold-restore path: a dynamic import()'s module singleton — the
// same object as require(), carrying a non-enumerable .default self-reference
// — restores into a fresh worker intact.
func TestBootstrapSnapshotRestorePreservesDynamicImportSingleton(t *testing.T) {
	t.Parallel()

	src := startWorker(t, "test-esm-ns-a", 1)
	initBuiltinWorker(t, src, nil, nil)
	done, _ := src.evalSimple(1, `
		const fspF = await import('fs/promises');
		return "saved";
	`)
	if !done.OK {
		t.Fatalf("setup cell failed: %s", done.Error)
	}

	dst := startWorker(t, "test-esm-ns-b", 1)
	initBuiltinWorker(t, dst, done.WorkspaceSnapshot, nil)
	after, _ := dst.evalSimple(1, `
		return [
			typeof fspF.readFile,
			fspF.default === fs.promises,
			fspF === fs.promises,
		].join("|");
	`)
	if !after.OK {
		t.Fatalf("cell after restore failed: %s", after.Error)
	}
	var got string
	if err := json.Unmarshal(after.Result, &got); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	want := "function|true|true"
	if got != want {
		t.Fatalf("restored esm namespace = %q, want %q\nfailed parts: %s", got, want, strings.Join(mismatchParts(got, want), ", "))
	}

	// Snapshot restore must fail cleanly when a referenced builtin module is
	// absent from __evenerBuiltinModules__.
	noMod := startWorker(t, "test-builtin-missing", 1)
	noMod.send(codemodewire.FrameInit, 0, "init-missing-builtin", codemodewire.InitPayload{
		ProtocolVersion:   codemodewire.ProtocolVersion,
		BuildID:           noMod.buildID,
		BootstrapJS:       `globalThis.__evenerBuiltinModules__ = {};`,
		WorkspaceSnapshot: done.WorkspaceSnapshot,
	})
	frame := noMod.readFrame()
	if frame.Type != codemodewire.FrameReady {
		t.Fatalf("expected FrameReady, got %q", frame.Type)
	}
	var ready codemodewire.ReadyPayload
	if err := codemodewire.DecodePayload(frame, &ready); err != nil {
		t.Fatalf("decode ready payload: %v", err)
	}
	if ready.OK {
		t.Fatal("restore succeeded without fs/promises in __evenerBuiltinModules__, want failure")
	}
}

func TestWorkerDoesNotLeakUnusedBase64Globals(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "test-no-b64-globals", 1)
	h.initOK(nil, nil)
	done, _ := h.evalSimple(1, `return typeof globalThis.__evenerU8ToBase64__ + "|" + typeof globalThis.__evenerBase64ToU8__;`)
	if !done.OK {
		t.Fatalf("cell failed: %s", done.Error)
	}
	var got string
	if err := json.Unmarshal(done.Result, &got); err != nil || got != "undefined|undefined" {
		t.Fatalf("base64 globals = %q (err=%v), want \"undefined|undefined\"", got, err)
	}
}

func TestCompileCellBlankedImportPreservesStatementBoundaryBeforeArrayLiteral(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "test-import-asi", 1)
	initBuiltinWorker(t, h, nil, nil)
	done, _ := h.evalSimple(1, "const out = []\nout.push('start')\nimport f from 'fs';\n[typeof f.readFileSync].forEach(v => out.push(v))\nreturn out.join('|')")
	if !done.OK {
		t.Fatalf("ASI import cell failed: code=%q err=%q", done.ErrorCode, done.Error)
	}
	var got string
	if err := json.Unmarshal(done.Result, &got); err != nil || got != "start|function" {
		t.Fatalf("ASI import result = %q (err=%v), want %q", got, err, "start|function")
	}
}

func TestDefaultWorkerKeepsNodeGlobalNamesUsableForDeclarationsStoreAndRestore(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "test-default-no-node-globals", 1)
	h.initOK(nil, nil)

	done1, blobs := h.evalSimple(1, `
		const path = 'reports/summary.txt';
		const fs = 42;
		store('Buffer', 'raw');
		return [path, fs, load('Buffer')].join('|');
	`)
	if !done1.OK {
		t.Fatalf("default worker rejected Node global names without BootstrapJS: code=%q err=%q", done1.ErrorCode, done1.Error)
	}
	var got1 string
	if err := json.Unmarshal(done1.Result, &got1); err != nil || got1 != "reports/summary.txt|42|raw" {
		t.Fatalf("cell 1 result = %q (err=%v), want %q", got1, err, "reports/summary.txt|42|raw")
	}

	h2 := startWorker(t, "test-default-no-node-globals", 2)
	h2.initOK(done1.WorkspaceSnapshot, blobs)
	done2, _ := h2.evalSimple(2, `return [path, fs, load('Buffer')].join('|');`)
	if !done2.OK {
		t.Fatalf("restored default worker cell failed: code=%q err=%q", done2.ErrorCode, done2.Error)
	}
	var got2 string
	if err := json.Unmarshal(done2.Result, &got2); err != nil || got2 != "reports/summary.txt|42|raw" {
		t.Fatalf("restored cell result = %q (err=%v), want %q", got2, err, "reports/summary.txt|42|raw")
	}
}

// TestUpgradedWorkerPreservesLegacyOptionalNodeBindings pins upgrade recovery
// under the shadowable globals model: a checkpoint saved before Node globals
// existed keeps its user-saved values across restore into a bootstrapped
// worker, allows updating or storing any Node global name via store() or
// declarations, lets require()/import() rebind module access, and uncovers
// globalThis built-ins on workspace.reset().
func TestUpgradedWorkerPreservesLegacyOptionalNodeBindings(t *testing.T) {
	t.Parallel()
	// Step 1: Pre-upgrade worker (no BootstrapJS) saves user values under path, process, and Buffer.
	legacy := startWorker(t, "test-legacy-upgrade", 1)
	legacy.initOK(nil, nil)
	done1, blobs1 := legacy.evalSimple(1, `
		const path = '/saved/dir';
		store('process', { custom: 1 });
		store('Buffer', 'legacy-buffer');
		return [path, load('path'), load('process').custom].join('|');
	`)
	if !done1.OK {
		t.Fatalf("legacy cell failed: code=%q err=%q", done1.ErrorCode, done1.Error)
	}

	// Step 2: Upgraded worker restores the legacy snapshot after bootstrap.js installs globals.
	upgraded := startWorker(t, "test-legacy-upgrade", 2)
	upgraded.sendInit(codemodewire.InitPayload{
		ProtocolVersion:   codemodewire.ProtocolVersion,
		BuildID:           upgraded.buildID,
		BootstrapJS:       readEmbeddedBootstrapForWorkerTest(t),
		WorkspaceSnapshot: done1.WorkspaceSnapshot,
	}, blobs1)
	done2, _ := upgraded.evalSimple(1, `
		const loadedPath = load('path');
		const shadowedPath = path;
		const loadedProcess = load('process');
		const reqPathJoin = require('path').join('a', 'b');
		const impPathJoin = (await import('path')).join('c', 'd');
		const impFsSame = (await import('node:fs')) === require('fs');
		const impFspSame = (await import('fs/promises')) === require('fs/promises');
		store('path', '/updated/dir');
		process = { custom: 2 };
		store('fs', 'custom-fs');
		return JSON.stringify([loadedPath, shadowedPath, loadedProcess && loadedProcess.custom, reqPathJoin, impPathJoin, impFsSame, impFspSame, load('path'), process.custom, load('fs')]);
	`)
	if !done2.OK {
		t.Fatalf("upgraded cell failed: code=%q err=%q", done2.ErrorCode, done2.Error)
	}
	var got2 string
	if err := json.Unmarshal(done2.Result, &got2); err != nil {
		t.Fatalf("decode upgraded result: %v", err)
	}
	want2 := `["/saved/dir","/saved/dir",1,"a/b","c/d",true,true,"/updated/dir",2,"custom-fs"]`
	if got2 != want2 {
		t.Fatalf("upgraded worker bindings = %s, want %s", got2, want2)
	}

	// Step 3: Next checkpoint preserves updated user bindings across cold restore.
	next := startWorker(t, "test-legacy-upgrade", 3)
	next.sendInit(codemodewire.InitPayload{
		ProtocolVersion:   codemodewire.ProtocolVersion,
		BuildID:           next.buildID,
		BootstrapJS:       readEmbeddedBootstrapForWorkerTest(t),
		WorkspaceSnapshot: done2.WorkspaceSnapshot,
	}, nil)
	done3, _ := next.evalSimple(1, `
		const summary = [path, load('path'), load('process').custom, load('Buffer'), load('fs')].join('|');
		const path = require('path');
		return summary + '|' + path.join('x', 'y');
	`)
	if !done3.OK {
		t.Fatalf("re-checkpointed cell failed: code=%q err=%q", done3.ErrorCode, done3.Error)
	}
	var got3 string
	if err := json.Unmarshal(done3.Result, &got3); err != nil || got3 != "/updated/dir|/updated/dir|2|legacy-buffer|custom-fs|x/y" {
		t.Fatalf("re-checkpointed bindings = %q (err=%v), want %q", got3, err, "/updated/dir|/updated/dir|2|legacy-buffer|custom-fs|x/y")
	}

	// Step 4: After cold restore, rebound path stays live and workspace.reset() uncovers all globals.
	clean := startWorker(t, "test-legacy-upgrade", 4)
	clean.sendInit(codemodewire.InitPayload{
		ProtocolVersion:   codemodewire.ProtocolVersion,
		BuildID:           clean.buildID,
		BootstrapJS:       readEmbeddedBootstrapForWorkerTest(t),
		WorkspaceSnapshot: done3.WorkspaceSnapshot,
	}, nil)
	done4, _ := clean.evalSimple(1, `
		{
			const before = path === globalThis.path && path.join('a', 'b') === 'a/b';
			workspace.reset();
			return JSON.stringify([before, fs === globalThis.fs, path === globalThis.path, process === globalThis.process, Buffer === globalThis.Buffer]);
		}
	`)
	var got4 string
	if !done4.OK || json.Unmarshal(done4.Result, &got4) != nil || got4 != `[true,true,true,true,true]` {
		t.Fatalf("restored + reset check = (ok=%v res=%s err=%q), want [true,true,true,true,true]", done4.OK, string(done4.Result), done4.Error)
	}
}
