package codeworker_test

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/internal/codeworker"
)

func TestCompileCellRejectsReservedRuntimeGlobals(t *testing.T) {
	rejected := []struct {
		name string
		code string
	}{
		{"const destructure tools", "const [hdr, tools] = [1, 2];"},
		{"const tools", "const tools = { shell: 1 };"},
		{"let object shorthand llm", "let { llm } = { llm: 1 };"},
		{"var artifacts", "var artifacts = {};"},
		{"nested object rename to agents", "const { a: agents } = { a: 1 };"},
		{"rest binding workspace", "const [...workspace] = [1, 2];"},
		{"function phase", "function phase() { return 1; }"},
		{"class console", "class console {}"},
		{"communicate binding", "const communicate = 1;"},
		{"internal ws ident", "const __evener_ws__ = {};"},
		{"internal evener prefix", "const __evenerFoo = 1;"},
	}

	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := codeworker.CompileCellMapped(tc.code); err == nil {
				t.Fatalf("CompileCellMapped(%q) succeeded, want error rejecting reserved global binding", tc.code)
			}
		})
	}

	allowed := []struct {
		name string
		code string
	}{
		{"ordinary lines var", "const lines = ['a', 'b'];"},
		{"ordinary text var", "const text = 'hello';"},
		{"ordinary log var", "const log = [];"},
		{"object property named tools renamed", "const { tools: tooling } = { tools: 1 };"},
		{"function-local tools shadow", "function helper() { const tools = 1; return tools; }"},
		{"normal identifier with tools prefix", "const toolsInfo = { gcc: true };"},
	}

	for _, tc := range allowed {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := codeworker.CompileCellMapped(tc.code); err != nil {
				t.Fatalf("CompileCellMapped(%q) unexpected error: %v", tc.code, err)
			}
		})
	}
}

func TestWorkerProtectsReservedGlobalsAcrossCellsStoreAndRestore(t *testing.T) {
	h := startWorker(t, "test-reserved", 1)
	h.initOK(nil, nil)

	// Install a marker globalThis.tools function representing the runtime proxy.
	done, _ := h.evalSimple(1, `globalThis.tools = { shell: () => "ok" }; return tools.shell();`)
	if !done.OK {
		t.Fatalf("setup cell failed: %s", done.Error)
	}

	// Attempting to shadow tools via top-level destructuring must fail before mutating workspace.
	bad, _ := h.evalSimple(2, `const [hdr, tools] = ["h", { broken: true }]; return hdr;`)
	if bad.OK {
		t.Fatalf("expected top-level destructuring of reserved global tools to fail")
	}

	// Next cell must still resolve the runtime tools object untouched.
	afterBad, _ := h.evalSimple(3, `return { call: tools.shell(), keys: workspace.keys() };`)
	if !afterBad.OK {
		t.Fatalf("cell after rejected shadow failed: %s", afterBad.Error)
	}
	var got struct {
		Call string   `json:"call"`
		Keys []string `json:"keys"`
	}
	if err := json.Unmarshal(afterBad.Result, &got); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if got.Call != "ok" {
		t.Fatalf("tools.shell() = %q, want %q", got.Call, "ok")
	}
	for _, k := range got.Keys {
		if k == "tools" || k == "hdr" {
			t.Fatalf("rejected cell mutated workspace keys: %v", got.Keys)
		}
	}

	// store("tools", ...) must also refuse to poison __evener_ws__.
	badStore, _ := h.evalSimple(4, `store("tools", { broken: true });`)
	if badStore.OK {
		t.Fatalf("expected store('tools', ...) to fail")
	}
	afterStore, _ := h.evalSimple(5, `return { call: tools.shell(), loaded: load("tools") === undefined };`)
	if !afterStore.OK {
		t.Fatalf("cell after rejected store failed: %s", afterStore.Error)
	}
	var gotStore struct {
		Call   string `json:"call"`
		Loaded bool   `json:"loaded"`
	}
	if err := json.Unmarshal(afterStore.Result, &gotStore); err != nil {
		t.Fatalf("unmarshal store result: %v", err)
	}
	if gotStore.Call != "ok" || !gotStore.Loaded {
		t.Fatalf("after rejected store got %+v, want call=ok and load('tools')===undefined", gotStore)
	}

	// Restoring a poisoned checkpoint snapshot must drop reserved global keys while preserving user keys.
	poisoned := json.RawMessage(`{"schema_version":1,"bindings":[["tools",{"$t":"obj","id":1,"e":[["broken",true]]}],["ok",42]]}`)
	h2 := startWorker(t, "test-reserved-restore", 2)
	ready := h2.initOK(poisoned, nil)
	for _, entry := range ready.Manifest {
		if entry.Name == "tools" {
			t.Fatalf("restored manifest still contains reserved global 'tools': %+v", ready.Manifest)
		}
	}
	restored, _ := h2.evalSimple(1, `globalThis.tools = { shell: () => "alive" }; return { ok, call: tools.shell(), keys: workspace.keys() };`)
	if !restored.OK {
		t.Fatalf("cell after poisoned restore failed: %s", restored.Error)
	}
	var gotRestored struct {
		OK   int      `json:"ok"`
		Call string   `json:"call"`
		Keys []string `json:"keys"`
	}
	if err := json.Unmarshal(restored.Result, &gotRestored); err != nil {
		t.Fatalf("unmarshal restored result: %v", err)
	}
	if gotRestored.OK != 42 || gotRestored.Call != "alive" {
		t.Fatalf("restored cell got %+v, want ok=42 call=alive", gotRestored)
	}
	for _, k := range gotRestored.Keys {
		if k == "tools" {
			t.Fatalf("restored workspace keys contain reserved 'tools': %v", gotRestored.Keys)
		}
	}
}
