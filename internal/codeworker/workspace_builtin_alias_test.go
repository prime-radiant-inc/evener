package codeworker_test

import (
	"encoding/base64"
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

  const modules = {
    "fs": fs,
    "fs/promises": fsPromises,
  };
  globalThis.__evenerBuiltinModules__ = modules;

  globalThis.require = function (name) {
    if (Object.prototype.hasOwnProperty.call(modules, name)) return modules[name];
    throw new Error("unknown module in test fixture: " + name);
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
	var blobIDs []string
	for id := range blobs {
		blobIDs = append(blobIDs, id)
	}
	h.send(codemodewire.FrameInit, 0, "init-builtin", codemodewire.InitPayload{
		ProtocolVersion:         codemodewire.ProtocolVersion,
		BuildID:                 h.buildID,
		BootstrapJS:             builtinFixtureBootstrapJS,
		BlobSpillThresholdBytes: 4096,
		WorkspaceSnapshot:       snapshot,
		BlobIDs:                 blobIDs,
	})
	for _, id := range blobIDs {
		b := blobs[id]
		const chunkSize = 64 << 10
		data := b.data
		seq := 0
		for len(data) > 0 || seq == 0 {
			n := min(len(data), chunkSize)
			chunk := data[:n]
			data = data[n:]
			h.send(codemodewire.FrameBlobChunk, 0, "init-builtin", codemodewire.BlobChunkPayload{
				BlobID:     id,
				Kind:       b.kind,
				Seq:        seq,
				DataBase64: base64.StdEncoding.EncodeToString(chunk),
				TotalBytes: len(b.data),
				EOF:        len(data) == 0,
			})
			seq++
		}
	}
	f := h.readFrame()
	if f.Type != codemodewire.FrameReady {
		t.Fatalf("expected ready, got %q", f.Type)
	}
	var ready codemodewire.ReadyPayload
	if err := codemodewire.DecodePayload(f, &ready); err != nil {
		t.Fatalf("decode ready: %v", err)
	}
	if !ready.OK {
		t.Fatalf("ready failed: code=%q err=%q", ready.ErrorCode, ready.Error)
	}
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
