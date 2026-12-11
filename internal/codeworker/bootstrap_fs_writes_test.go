package codeworker_test

import (
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// fsWriteCall finds the fs host call a cell made for one op and path.
func fsWriteCall(calls []map[string]any, op, path string) map[string]any {
	for _, c := range calls {
		if c["op"] == op && c["path"] == path {
			return c
		}
	}
	return nil
}

// TestBootstrapFsWriteMethodsDispatch pins that every mutating fs method sends
// the right op and options over the wire, encodes string and ArrayBufferView
// payloads canonically into data_base64, parses octal/numeric/zero modes,
// forwards mkdir/rm options, and preserves Node's undefined return.
func TestBootstrapFsWriteMethodsDispatch(t *testing.T) {
	t.Parallel()
	h := stdlibNodeWorker(t)

	done, calls, _ := evalNodeModuleCellWithOutputs(t, h, 1, `
		const ret = fs.writeFileSync('w.txt', 'hello');
		fs.appendFileSync('a.txt', '+tail');
		fs.writeFileSync('b64url.txt', '-_8', 'base64url');
		fs.mkdirSync('d1/sub', {recursive: true, mode: '0700'});
		fs.mkdirSync('d2', 0o750);
		fs.renameSync('w.txt', 'renamed.txt');
		fs.rmSync('d1', {recursive: true, force: true});
		fs.unlinkSync('a.txt');
		fs.writeFileSync('bin.dat', Buffer.from('binary'));
		const ab = new Uint8Array([0, 65, 66, 67, 0]).buffer;
		fs.writeFileSync('view.dat', new DataView(ab, 1, 3));
		fs.writeFileSync('m.txt', 'mode', {mode: 0o600});
		fs.writeFileSync('m0.txt', 'zero', {mode: 0});
		fs.writeFileSync('moct.txt', 'oct', {mode: '0640'});
		// All 8 flags are accepted on both writeFileSync and appendFileSync.
		fs.writeFileSync('fa.txt', 'x', {flag: 'a+'});
		fs.appendFileSync('fw.txt', 'x', {flag: 'wx+'});
		return [typeof ret, 'done'].join('|');
	`, nil)
	if !done.OK {
		t.Fatalf("cell failed: code=%q error=%q", done.ErrorCode, done.Error)
	}
	var ret string
	if err := json.Unmarshal(done.Result, &ret); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if ret != "undefined|done" {
		t.Fatalf("writeFileSync returned %q, want undefined|done", ret)
	}

	want := []struct {
		op     string
		path   string
		fields map[string]any
	}{
		{"writeFile", "w.txt", map[string]any{"data_base64": base64.StdEncoding.EncodeToString([]byte("hello"))}},
		{"appendFile", "a.txt", map[string]any{"data_base64": base64.StdEncoding.EncodeToString([]byte("+tail"))}},
		{"writeFile", "b64url.txt", map[string]any{"data_base64": base64.StdEncoding.EncodeToString([]byte{0xfb, 0xff})}},
		{"mkdir", "d1/sub", map[string]any{"recursive": true, "mode": float64(0o700)}},
		{"mkdir", "d2", map[string]any{"mode": float64(0o750)}},
		{"rename", "w.txt", map[string]any{"new_path": "renamed.txt"}},
		{"rm", "d1", map[string]any{"recursive": true, "force": true}},
		{"unlink", "a.txt", nil},
		{"writeFile", "bin.dat", map[string]any{"data_base64": base64.StdEncoding.EncodeToString([]byte("binary"))}},
		{"writeFile", "view.dat", map[string]any{"data_base64": base64.StdEncoding.EncodeToString([]byte("ABC"))}},
		{"writeFile", "m.txt", map[string]any{"mode": float64(0o600)}},
		{"writeFile", "m0.txt", map[string]any{"mode": float64(0)}},
		{"writeFile", "moct.txt", map[string]any{"mode": float64(0o640)}},
		{"writeFile", "fa.txt", map[string]any{"flag": "a+"}},
		{"appendFile", "fw.txt", map[string]any{"flag": "wx+"}},
	}
	for _, w := range want {
		call := fsWriteCall(calls, w.op, w.path)
		if call == nil {
			t.Fatalf("fs.%s(%q) never reached the host; calls = %+v", w.op, w.path, calls)
		}
		for k, v := range w.fields {
			if call[k] != v {
				t.Fatalf("fs.%s(%q) %q = %v, want %v (call: %+v)", w.op, w.path, k, call[k], v, call)
			}
		}
	}
	if d, exists := fsWriteCall(calls, "writeFile", "w.txt")["data"]; exists && d != "" {
		t.Fatalf("writeFile sent duplicate text data %v alongside data_base64", d)
	}
}

// TestBootstrapFsWriteFlagValidation pins that unsupported flags, invalid mode
// values, and non-string/non-ArrayBufferView data fail before host dispatch.
func TestBootstrapFsWriteFlagValidation(t *testing.T) {
	t.Parallel()
	h := stdlibNodeWorker(t)

	done, calls, _ := evalNodeModuleCellWithOutputs(t, h, 1, `
		const cases = [
			() => fs.writeFileSync('x.txt', 'x', {flag: 'r+'}),
			() => fs.writeFileSync('x.txt', 'x', {mode: '0999'}),
			() => fs.writeFileSync('x.txt', 'x', {mode: -1}),
			() => fs.writeFileSync('x.txt', 'x', {mode: 0o10000}),
			() => fs.writeFileSync('x.txt', 'x', {mode: 1.5}),
			() => fs.writeFileSync('x.txt', undefined),
			() => fs.writeFileSync('x.txt', null),
			() => fs.writeFileSync('x.txt', 123),
			() => fs.writeFileSync('x.txt', {}),
		];
		return cases.map((fn) => {
			try { fn(); return 'no-throw'; }
			catch (e) { return e.name + ':' + (e.code || ''); }
		}).join('|');
	`, nil)
	if !done.OK {
		t.Fatalf("cell failed: code=%q error=%q", done.ErrorCode, done.Error)
	}
	want := "TypeError:EINVAL|TypeError:EINVAL|TypeError:EINVAL|TypeError:EINVAL|TypeError:EINVAL|TypeError:|TypeError:|TypeError:|TypeError:"
	if got := nodeResultString(t, done); got != want {
		t.Fatalf("validation outcomes = %q, want %q", got, want)
	}
	if len(calls) != 0 {
		t.Fatalf("invalid write dispatched to the host anyway: %+v", calls)
	}
}

// TestBootstrapFsBlindWriteWarningSurfacesOnCellStderr pins that a
// read-before-write warning a host fs write returns is emitted on the cell's
// stderr channel instead of being discarded: writeFileSync keeps Node's
// undefined return, so the reply's warning is the only place it can ride.
func TestBootstrapFsBlindWriteWarningSurfacesOnCellStderr(t *testing.T) {
	t.Parallel()
	h := stdlibNodeWorker(t)
	const warnFixture = "[WARNING] fixture: read it first"

	done, _, outputs := evalNodeModuleCellWithOutputs(t, h, 1, `
		const ret = fs.writeFileSync('blind.txt', 'data');
		return [typeof ret, 'done'].join('|');
	`, func(method string, args map[string]any) any {
		if method == "fs" && args["op"] == "writeFile" {
			return map[string]any{"warning": warnFixture}
		}
		return nil
	})
	if !done.OK {
		t.Fatalf("cell failed: %s", done.Error)
	}
	var ret string
	if err := json.Unmarshal(done.Result, &ret); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if ret != "undefined|done" {
		t.Fatalf("writeFileSync returned %q, want undefined|done", ret)
	}
	var sawWarning bool
	for _, o := range outputs {
		if o.Channel == "stderr" && strings.Contains(o.Data, "fixture: read it first") {
			sawWarning = true
		}
	}
	if !sawWarning {
		t.Fatalf("blind-write warning never reached the cell's stderr; outputs = %+v", outputs)
	}
}

// TestBootstrapFsPromisesWrapWriteOps pins that fs.promises exposes the write
// surface with the same op dispatch as the sync methods.
func TestBootstrapFsPromisesWrapWriteOps(t *testing.T) {
	t.Parallel()
	h := stdlibNodeWorker(t)

	// Verify write ops also work through shadowable require/import bindings.
	done, calls, _ := evalNodeModuleCellWithOutputs(t, h, 1, `
		const fs = require('fs');
		const fsp = await import('node:fs/promises');
		if (fs !== globalThis.fs || fsp !== require('fs/promises') || fsp.default !== fsp) {
			throw new Error('module singleton mismatch');
		}
		await fsp.writeFile('p.txt', 'promised');
		await fs.promises.mkdir('pd/sub', {recursive: true, mode: 0o700});
		await fs.promises.rename('p.txt', 'q.txt');
		await fs.promises.rm('pd', {recursive: true, force: true});
		await fs.promises.unlink('q.txt');
		await fs.promises.appendFile('log.txt', '+1');
		return 'done';
	`, nil)
	if !done.OK {
		t.Fatalf("cell failed: code=%q error=%q", done.ErrorCode, done.Error)
	}
	for _, op := range []string{"writeFile", "mkdir", "rename", "rm", "unlink", "appendFile"} {
		if !slices.ContainsFunc(calls, func(c map[string]any) bool { return c["op"] == op }) {
			t.Fatalf("fs.promises never dispatched %s; calls = %+v", op, calls)
		}
	}
	if c := fsWriteCall(calls, "mkdir", "pd/sub"); c["recursive"] != true || c["mode"] != float64(0o700) {
		t.Fatalf("fs.promises.mkdir call = %+v, want recursive=true mode=0700", c)
	}
	if c := fsWriteCall(calls, "rm", "pd"); c["recursive"] != true || c["force"] != true {
		t.Fatalf("fs.promises.rm call = %+v, want recursive=true force=true", c)
	}
}
