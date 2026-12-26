package codeworker_test

import (
	"encoding/json"
	"testing"
)

// TestWorker_OwnProtoPropertySurvivesColdRestoreWithoutMutatingPrototype checks
// that an own __proto__ property restored from a snapshot remains an own
// property without polluting the shared prototype.
func TestWorker_OwnProtoPropertySurvivesColdRestoreWithoutMutatingPrototype(t *testing.T) {
	t.Parallel()
	h1 := startWorker(t, "build-proto", 1)
	h1.initOK(nil, nil)
	done1, blobs := h1.evalSimple(1, `
		const parsed = JSON.parse('{"__proto__":{"polluted":1},"ok":2}');
		return Object.prototype.hasOwnProperty.call(parsed, "__proto__");
	`)
	if !done1.OK || string(done1.Result) != "true" {
		t.Fatalf("cell 1 = ok:%v result:%s err:%q", done1.OK, string(done1.Result), done1.Error)
	}

	h2 := startWorker(t, "build-proto", 2)
	h2.initOK(done1.WorkspaceSnapshot, blobs)
	done2, _ := h2.evalSimple(2, `
		return {
			has_own: Object.prototype.hasOwnProperty.call(parsed, "__proto__"),
			polluted: parsed["__proto__"] && parsed["__proto__"].polluted,
			same_proto: Object.getPrototypeOf(parsed) === Object.prototype,
			ok: parsed.ok,
		};
	`)
	if !done2.OK {
		t.Fatalf("cell 2 failed: %+v", done2)
	}
	var got struct {
		HasOwn    bool `json:"has_own"`
		Polluted  int  `json:"polluted"`
		SameProto bool `json:"same_proto"`
		OK        int  `json:"ok"`
	}
	if err := json.Unmarshal(done2.Result, &got); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, string(done2.Result))
	}
	if !got.HasOwn || got.Polluted != 1 || !got.SameProto || got.OK != 2 {
		t.Fatalf("restored __proto__ object = %+v, want hasOwn=true polluted=1 sameProto=true ok=2", got)
	}
}

// TestWorker_Uint8ArraySubarraySharesBackingStorageAfterRestore checks that a
// restored Uint8Array subarray still shares its parent's backing storage while
// independent arrays remain isolated.
func TestWorker_Uint8ArraySubarraySharesBackingStorageAfterRestore(t *testing.T) {
	t.Parallel()
	h1 := startWorker(t, "build-subarr", 1)
	h1.initOK(nil, nil)
	done1, blobs := h1.evalSimple(1, `
		const base = new Uint8Array([10, 20, 30, 40, 50]);
		const view = base.subarray(1, 4);
		const indep = new Uint8Array([10, 20, 30, 40, 50]);
		return [base.length, view.length, indep.length];
	`)
	if !done1.OK {
		t.Fatalf("cell 1 failed: %+v", done1)
	}

	h2 := startWorker(t, "build-subarr", 2)
	h2.initOK(done1.WorkspaceSnapshot, blobs)
	done2, _ := h2.evalSimple(2, `
		view[0] = 99;
		indep[1] = 77;
		return {
			same_buf: view.buffer === base.buffer,
			base_at_1: base[1],
			indep_at_1: indep[1],
			view_offset: view.byteOffset,
			view_len: view.byteLength,
		};
	`)
	if !done2.OK {
		t.Fatalf("cell 2 failed: %+v", done2)
	}
	var got struct {
		SameBuf    bool `json:"same_buf"`
		BaseAt1    int  `json:"base_at_1"`
		IndepAt1   int  `json:"indep_at_1"`
		ViewOffset int  `json:"view_offset"`
		ViewLen    int  `json:"view_len"`
	}
	if err := json.Unmarshal(done2.Result, &got); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, string(done2.Result))
	}
	if !got.SameBuf || got.BaseAt1 != 99 || got.IndepAt1 != 77 || got.ViewOffset != 1 || got.ViewLen != 3 {
		t.Fatalf("restored subarray state = %+v, want same_buf=true base_at_1=99 indep_at_1=77 offset=1 len=3", got)
	}
}

// TestWorker_ArrayBufferAndViewSurviveRestoreWithSharedStorage checks that a
// standalone ArrayBuffer, its Uint8Array view, and a spilled large ArrayBuffer
// plus view survive restore while independent arrays stay isolated.
func TestWorker_ArrayBufferAndViewSurviveRestoreWithSharedStorage(t *testing.T) {
	t.Parallel()
	h1 := startWorker(t, "build-ab", 1)
	h1.initOK(nil, nil)
	done1, blobs := h1.evalSimple(1, `
		const buffer = new ArrayBuffer(8);
		const view = new Uint8Array(buffer, 2, 4);
		view.set([11, 22, 33, 44]);
		const bigBuffer = new ArrayBuffer(300 * 1024);
		const bigView = new Uint8Array(bigBuffer);
		bigView[0] = 0x11;
		bigView[bigView.length - 1] = 0x22;
		const indep = new Uint8Array([11, 22, 33, 44]);
		return [buffer.byteLength, view.length, bigView.length];
	`)
	if !done1.OK {
		t.Fatalf("cell 1 failed: %+v", done1)
	}
	if len(blobs) != 1 {
		t.Fatalf("expected the 300 KiB ArrayBuffer to spill into one blob, got %d", len(blobs))
	}

	h2 := startWorker(t, "build-ab", 2)
	h2.initOK(done1.WorkspaceSnapshot, blobs)
	done2, _ := h2.evalSimple(2, `
		const full = new Uint8Array(buffer);
		view[1] = 88;
		indep[1] = 55;
		bigView[1] = 0x33;
		return {
			is_ab: buffer instanceof ArrayBuffer,
			same_buf: view.buffer === buffer,
			full_at_3: full[3],
			view_bytes: Array.from(view),
			indep_at_1: indep[1],
			is_big_ab: bigBuffer instanceof ArrayBuffer,
			big_same_buf: bigView.buffer === bigBuffer,
			big_bytes: [new Uint8Array(bigBuffer)[0], new Uint8Array(bigBuffer)[1], bigView[bigView.length - 1], bigBuffer.byteLength],
		};
	`)
	if !done2.OK {
		t.Fatalf("cell 2 failed: %+v", done2)
	}
	var got struct {
		IsAB       bool  `json:"is_ab"`
		SameBuf    bool  `json:"same_buf"`
		FullAt3    int   `json:"full_at_3"`
		ViewBytes  []int `json:"view_bytes"`
		IndepAt1   int   `json:"indep_at_1"`
		IsBigAB    bool  `json:"is_big_ab"`
		BigSameBuf bool  `json:"big_same_buf"`
		BigBytes   []int `json:"big_bytes"`
	}
	if err := json.Unmarshal(done2.Result, &got); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, string(done2.Result))
	}
	if !got.IsAB || !got.SameBuf || got.FullAt3 != 88 || got.IndepAt1 != 55 || len(got.ViewBytes) != 4 || got.ViewBytes[0] != 11 || got.ViewBytes[1] != 88 {
		t.Fatalf("restored ArrayBuffer+view = %+v", got)
	}
	if !got.IsBigAB || !got.BigSameBuf || len(got.BigBytes) != 4 ||
		got.BigBytes[0] != 0x11 || got.BigBytes[1] != 0x33 || got.BigBytes[2] != 0x22 || got.BigBytes[3] != 300*1024 {
		t.Fatalf("restored spilled ArrayBuffer = %+v", got)
	}
}

// TestWorker_ArraysWithNamedPropertiesPreservePropsHolesAndSharedRefsAcrossRestore
// checks that enumerable named properties, holes, and self references on
// arrays survive a cold restore.
func TestWorker_ArraysWithNamedPropertiesPreservePropsHolesAndSharedRefsAcrossRestore(t *testing.T) {
	t.Parallel()
	h1 := startWorker(t, "build-arr-props", 1)
	h1.initOK(nil, nil)
	done1, blobs := h1.evalSimple(1, `
		const rows = [10, 20];
		rows.source = "db";
		const sparse = [1, , 3];
		sparse.meta = sparse;
		return [rows.length, rows.source];
	`)
	if !done1.OK {
		t.Fatalf("cell 1 failed: %+v", done1)
	}

	h2 := startWorker(t, "build-arr-props", 2)
	h2.initOK(done1.WorkspaceSnapshot, blobs)
	done2, _ := h2.evalSimple(2, `
		return {
			rows_is_arr: Array.isArray(rows),
			rows_len: rows.length,
			rows_vals: [rows[0], rows[1]],
			rows_source: rows.source,
			sparse_is_arr: Array.isArray(sparse),
			sparse_len: sparse.length,
			sparse_has_hole: !(1 in sparse),
			sparse_self: sparse.meta === sparse,
		};
	`)
	if !done2.OK {
		t.Fatalf("cell 2 failed: %+v", done2)
	}
	var got struct {
		RowsIsArr     bool   `json:"rows_is_arr"`
		RowsLen       int    `json:"rows_len"`
		RowsVals      []int  `json:"rows_vals"`
		RowsSource    string `json:"rows_source"`
		SparseIsArr   bool   `json:"sparse_is_arr"`
		SparseLen     int    `json:"sparse_len"`
		SparseHasHole bool   `json:"sparse_has_hole"`
		SparseSelf    bool   `json:"sparse_self"`
	}
	if err := json.Unmarshal(done2.Result, &got); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, string(done2.Result))
	}
	if !got.RowsIsArr || got.RowsLen != 2 || len(got.RowsVals) != 2 || got.RowsVals[0] != 10 || got.RowsVals[1] != 20 || got.RowsSource != "db" || !got.SparseIsArr || got.SparseLen != 3 || !got.SparseHasHole || !got.SparseSelf {
		t.Fatalf("restored arrays with props = %+v", got)
	}
}

// TestWorker_LargeManifestTrimsBeforeDroppingWorkspaceSnapshot checks that an
// oversized manifest is trimmed while the workspace snapshot remains intact
// and restorable.
func TestWorker_LargeManifestTrimsBeforeDroppingWorkspaceSnapshot(t *testing.T) {
	t.Parallel()
	h1 := startWorker(t, "build-manifest-trim", 1)
	h1.initOK(nil, nil)
	// 2,000 bindings pointing to one object with 5 long keys produce a ~55 KiB
	// snapshot (shared ref) and a >5 MiB manifest (> 4 MiB wire frame limit).
	// Trimming the manifest first keeps the snapshot intact across idle eviction.
	done1, blobs := h1.evalSimple(1, `
		const shared = {};
		for (let j = 0; j < 5; j++) {
			shared["k" + j + "_" + "x".repeat(500)] = j;
		}
		for (let i = 0; i < 2000; i++) {
			store("b" + i, shared);
		}
		store("flag", true);
		return workspace.keys().length;
	`)
	if !done1.OK {
		t.Fatalf("cell 1 failed: %+v", done1)
	}
	if done1.CheckpointError != "" || len(done1.WorkspaceSnapshot) == 0 {
		t.Fatalf("snapshot dropped before trimming manifest: checkpoint_error=%q snap_bytes=%d manifest_entries=%d",
			done1.CheckpointError, len(done1.WorkspaceSnapshot), len(done1.Manifest))
	}
	if len(done1.Manifest) >= 2001 {
		t.Fatalf("expected manifest to be trimmed below 2001 entries, got %d", len(done1.Manifest))
	}

	h2 := startWorker(t, "build-manifest-trim", 2)
	h2.initOK(done1.WorkspaceSnapshot, blobs)
	done2, _ := h2.evalSimple(2, `return [load("b0") === load("b1999"), load("flag")];`)
	if !done2.OK || string(done2.Result) != `[true,true]` {
		t.Fatalf("restored cell 2 = ok:%v result:%s err:%q", done2.OK, string(done2.Result), done2.Error)
	}
}
