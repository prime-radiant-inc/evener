//go:build evenerfuzz

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/fuzz/fault"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/llm"
)

// This file fuzzes the session's tool-DISPATCH surface — the plumbing that turns
// a model's tool calls into executed results — plus the web_fetch tool, which is
// too IO-tangled to reach through the ordinary registry-execution harness:
//
//   - FuzzStoolDispatch drives execTool (session_tools.go) and execToolBatch
//     (session_tool_round.go) against a real Session with fuzzed tool-call names
//     and argument bytes: unknown tools, malformed JSON, wrong-typed args, and
//     multi-call batches that exercise the parallel read-only grouping path. It
//     also reaches registerTaskTools' task_list handler (session_tools_task.go)
//     by including task_list among the driven names with fuzzed view/append/update
//     batches. Oracles: never-panic; dispatch preserves each call's identity
//     positionally (result ToolName/CallID track the call); an unknown tool yields
//     a clean structured tool error (IsError with an "unknown tool" message), never
//     a panic; the dispatch decision is deterministic (an unknown call rendered
//     twice agrees byte-for-byte). execTool's PreToolUse/PostToolUse hook blocks
//     are NOT reached here: the only hook mechanism is external command execution,
//     which a fuzzer must not spawn, so those branches stay owned by the unit
//     suite (session_config_test.go) and this target plateaus below 100% for that
//     structural reason, not for want of seeds.
//
//   - FuzzStoolWebFetch drives the registered web_fetch handler through an injected
//     http transport that serves fuzzed response bytes — status, content-type,
//     body — with a fuzzer-derived fault schedule so the transport-error branch
//     runs too. No real network or DNS is touched; disk writes are redirected into
//     the test's temp dir via XDG_CACHE_HOME. Oracles: never-panic; the clean
//     result contract (an error returns a nil value, a success returns a
//     well-formed result map carrying every documented key).
//
// The handler reads Session.httpClient on each fetch, so the transport set
// after registration handles every request. The harness covers success, read
// failures, truncation, transport faults and auxiliary model errors. The
// uncovered lines are the os.MkdirAll/os.WriteFile error returns (web_fetch writes
// the cache via os.* directly, so faulting them would need an afero seam not worth
// adding for three error-return lines) and the essentially-unreachable
// NewRequest-error branch.
//
// The byte reader (jobtools_reader) and the adversarial value alphabet
// (jobtools_strings) are reused from session_tools_jobs_fuzz_test.go — same
// package — so a short input decodes deterministically and the corpus meaning
// stays stable across edits.

// stool_knownTools is the curated set of registered tools this harness is willing
// to EXECUTE: each is contained by the session's local temp-dir env or reads
// session state only, so driving it under a fuzzer has no effect that escapes the
// sandbox. task_list is included specifically to cover registerTaskTools; the
// others give the read-only parallel-batch path real work to group.
var stool_knownTools = []string{
	"task_list",
	"job_list",
	"job_status",
	"glob",
	"grep",
	"read_file",
	"list_dir",
}

// stool_unknownNames are names that must never resolve to a registered tool, so
// the dispatch-miss / clean-error branch is exercised deterministically. Trailing
// space and case variants are deliberate: tool lookup is exact-match.
var stool_unknownNames = []string{
	"",
	"nope",
	"stool_bogus",
	"\x00",
	"delegate\n",
	"TASK_LIST",
	"job_list ",
	"../escape",
}

// stool_taskModes draws the task_list operation across valid + invalid values so
// both the accept and the reject arms of registerTaskTools run.
var stool_taskModes = []string{"add", "update", "view", "both", "", "bogus"}

// FuzzStoolDispatch fuzzes execTool / execToolBatch / the task_list handler.
func FuzzStoolDispatch(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0, 0, 1, 0})                                  // task_list view-ish
	f.Add([]byte{0, 1, 3, 1, 0, 0, 1, 1})                      // task_list append
	f.Add([]byte{0, 2, 3, 2, 0, 1, 2, 3})                      // task_list update
	f.Add([]byte{2, 3, 4, 5, 6, 1, 2, 3, 4, 5, 6, 7, 8, 9})    // multi-call read batch
	f.Add([]byte{9, 9, 9, 9, 200, 200, 1, 2, 3, 0, 0, 0})      // unknown / garbage names
	f.Add([]byte{3, 1, 4, 1, 5, 9, 2, 6, 5, 3, 5, 8, 9, 7, 9}) // mixed

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &jobtools_reader{data: data}
		sess := newSession(t)

		// The curated known tools must actually be registered with an executor;
		// otherwise the target would silently stop exercising them (and lose the
		// registerTaskTools coverage) if a tool were renamed.
		for _, name := range []string{"task_list", "job_list"} {
			if rt := sess.reg.Get(name); rt == nil || rt.Exec == nil {
				t.Fatalf("expected tool %q to be registered with an executor", name)
			}
		}

		ctx := context.Background()

		// Determinism oracle for the dispatch decision: a guaranteed-unknown call
		// must render identically across back-to-back execTool calls and land on
		// the clean-error contract. execTool's only side effects here are dropped
		// events, so this stays a pure, repeatable read of the miss path.
		detCall := llm.ToolCallData{
			ID:        "stool-det",
			Name:      "stool_unknown_" + r.str(),
			Arguments: json.RawMessage(stool_argsFor(r, "")),
			Type:      "function",
		}
		d1 := sess.execTool(ctx, detCall, "")
		d2 := sess.execTool(ctx, detCall, "")
		if d1.FullOutput != d2.FullOutput || d1.IsError != d2.IsError {
			t.Fatalf("dispatch nondeterministic for unknown tool: %#v vs %#v", d1, d2)
		}
		if !d1.IsError || !strings.Contains(d1.FullOutput, "unknown tool") {
			t.Fatalf("unknown tool did not yield a clean error: IsError=%v out=%q", d1.IsError, d1.FullOutput)
		}

		// Guaranteed task_list drive. task_list's Append/Update batches are atomic —
		// one invalid entry rejects the whole batch — so the success/auto-advance/
		// steer arms of registerTaskTools are only reachable through CLEAN batches.
		// These fixed calls walk that happy path (append two tasks, manually start
		// one, complete it to trigger auto-advance, complete the rest to hit the
		// all-done steer), then the fuzzed append/update calls exercise the reject
		// and view arms.
		stool_execOne(ctx, t, sess, "task_list", []byte(`{"add":[{"type":"implement","description":"a","prompt":"do a"},{"type":"verify","description":"b","prompt":"do b"}]}`))
		stool_execOne(ctx, t, sess, "task_list", []byte(`{"update":[{"id":1,"status":"in_progress"}]}`))
		stool_execOne(ctx, t, sess, "task_list", []byte(`{"update":[{"id":1,"status":"done"}]}`))
		stool_execOne(ctx, t, sess, "task_list", []byte(`{"update":[{"id":2,"status":"done"}]}`))
		stool_execOne(ctx, t, sess, "task_list", stool_taskListArgs(r, "add"))
		stool_execOne(ctx, t, sess, "task_list", stool_taskListArgs(r, "update"))
		stool_execOne(ctx, t, sess, "task_list", stool_taskListArgs(r, "view"))
		stool_execOne(ctx, t, sess, "task_list", stool_taskListArgs(r, "both"))

		// Entry-cancellation path: execTool must short-circuit to a skipped result
		// (never a panic) when handed an already-canceled context.
		cctx, ccancel := context.WithCancel(ctx)
		ccancel()
		if skipped := sess.execTool(cctx, llm.ToolCallData{ID: "stool-skip", Name: "job_list"}, ""); !skipped.IsError {
			t.Fatalf("execTool under canceled context did not report an error: %#v", skipped)
		}

		// A call whose args carry a bare "intent" exercises the event-description
		// promotion branch (toolStartDescription reads only "intent").
		intentArgs, _ := json.Marshal(map[string]any{"path": r.str(), "intent": r.str()})
		stool_execOne(ctx, t, sess, "list_dir", intentArgs)

		// Build a fuzzed batch of 1..4 calls with a mix of known, unknown, and
		// garbage names, then dispatch it through the real batch executor. Some
		// iterations run under an already-canceled context so the abort/append-
		// canceled branches of execTool and execToolBatch execute too.
		nCalls := r.intn(4) + 1
		calls := make([]llm.ToolCallData, 0, nCalls)
		for i := 0; i < nCalls; i++ {
			name := stool_drawName(r)
			calls = append(calls, llm.ToolCallData{
				ID:        "stool-c" + string(rune('a'+i)),
				Name:      name,
				Arguments: json.RawMessage(stool_argsFor(r, name)),
				Type:      "function",
			})
		}

		batchCtx := ctx
		canceled := r.intn(4) == 0
		if canceled {
			c, cancel := context.WithCancel(ctx)
			cancel()
			batchCtx = c
		}

		results, err := sess.execToolBatch(batchCtx, calls, sess.currentProfile(), "")
		if err != nil {
			// execToolBatch errors ONLY on cancellation/abort — never on ordinary
			// adversarial tool input. Confirm the context is what stopped it.
			if batchCtx.Err() == nil {
				t.Fatalf("execToolBatch errored without a canceled context: %v", err)
			}
			return
		}
		if len(results) != len(calls) {
			t.Fatalf("execToolBatch returned %d results for %d calls", len(results), len(calls))
		}
		for i, res := range results {
			call := calls[i]
			// Dispatch preserves call identity positionally.
			if res.ToolName != call.Name {
				t.Fatalf("result %d ToolName = %q, want %q", i, res.ToolName, call.Name)
			}
			if res.CallID != call.ID {
				t.Fatalf("result %d CallID = %q, want %q", i, res.CallID, call.ID)
			}
			if !utf8.ValidString(res.FullOutput) || !utf8.ValidString(res.Output) {
				t.Fatalf("result %d output is not valid UTF-8", i)
			}
			// Clean-error contract: a name that resolves to no registered tool
			// must surface a structured "unknown tool" error, never a panic or a
			// success value.
			if sess.reg.Get(call.Name) == nil {
				if !res.IsError || !strings.Contains(res.FullOutput, "unknown tool") {
					t.Fatalf("unknown tool %q: IsError=%v out=%q", call.Name, res.IsError, res.FullOutput)
				}
			}
		}
	})
}

// stool_execOne dispatches a single call through execTool and asserts the
// never-panic + structured-result contract (a returned ExecResult always carries
// the call's name and id, never partial garbage).
func stool_execOne(ctx context.Context, t *testing.T, sess *Session, name string, args []byte) {
	t.Helper()
	res := sess.execTool(ctx, llm.ToolCallData{
		ID:        "stool-one",
		Name:      name,
		Arguments: json.RawMessage(args),
		Type:      "function",
	}, "")
	if res.ToolName != name {
		t.Fatalf("execTool(%s): ToolName = %q", name, res.ToolName)
	}
	if res.CallID == "" {
		t.Fatalf("execTool(%s): empty CallID", name)
	}
	if !utf8.ValidString(res.FullOutput) {
		t.Fatalf("execTool(%s): output not valid UTF-8", name)
	}
}

// stool_taskListArgs marshals a fuzzed presence-based task_list argument blob
// for a specific mode, driving the malformed/reject arms (empty batches,
// non-object entries, bad dependency refs, invalid statuses) that the fixed
// happy-path calls skip. Mode "both" sends add and update in one call; "view"
// sends a bare object; "" and "bogus" drive the unknown-key reject arm via the
// structured-args path below.
func stool_taskListArgs(r *jobtools_reader, mode string) []byte {
	m := map[string]any{}
	switch mode {
	case "add":
		m["add"] = stool_taskItems(r)
	case "update":
		m["update"] = stool_updateItems(r)
	case "both":
		m["add"] = stool_taskItems(r)
		m["update"] = stool_updateItems(r)
	case "", "bogus":
		m[mode] = r.str()
	}
	b, err := json.Marshal(m)
	if err != nil {
		return []byte(`{}`)
	}
	return b
}

// stool_drawName picks a call name: usually a known executable tool, sometimes an
// unknown or garbage name to drive the dispatch-miss branch.
func stool_drawName(r *jobtools_reader) string {
	switch r.intn(3) {
	case 0:
		return stool_unknownNames[r.intn(len(stool_unknownNames))]
	default:
		return stool_knownTools[r.intn(len(stool_knownTools))]
	}
}

// stool_argsFor builds argument bytes for a call. With some probability it emits
// raw fuzzer bytes (hitting ExecuteCall's invalid-JSON / non-object branches);
// otherwise it marshals a structured, tool-aware map that reaches schema
// validation and the handler.
func stool_argsFor(r *jobtools_reader, name string) []byte {
	if r.intn(4) == 0 {
		return r.bytesN(24)
	}
	m := stool_structuredArgs(r, name)
	b, err := json.Marshal(m)
	if err != nil {
		return []byte("{}")
	}
	return b
}

func stool_structuredArgs(r *jobtools_reader, name string) map[string]any {
	m := map[string]any{}
	switch name {
	case "task_list":
		mode := stool_taskModes[r.intn(len(stool_taskModes))]
		switch mode {
		case "add":
			m["add"] = stool_taskItems(r)
		case "update":
			m["update"] = stool_updateItems(r)
		case "both":
			m["add"] = stool_taskItems(r)
			m["update"] = stool_updateItems(r)
		case "", "bogus":
			m[mode] = r.str()
		}
	case "read_file":
		m["file_path"] = r.str()
		if r.booln() {
			m["offset"] = float64(r.intn(200) - 20)
		}
		if r.booln() {
			m["limit"] = float64(r.intn(200) - 20)
		}
	case "glob":
		m["pattern"] = r.str()
		if r.booln() {
			m["path"] = r.str()
		}
	case "grep":
		m["pattern"] = r.str()
		if r.booln() {
			m["path"] = r.str()
		}
		if r.booln() {
			m["output_mode"] = []string{"content", "files_with_matches", "count", "bogus"}[r.intn(4)]
		}
	case "list_dir":
		m["path"] = r.str()
	case "job_list":
		if r.booln() {
			m["limit"] = float64(r.intn(220) - 10)
		}
		if r.booln() {
			m["status"] = []any{r.str()}
		}
		if r.booln() {
			m["type"] = []any{r.str()}
		}
	case "job_status":
		m["job_id"] = r.str()
	default:
		m["k"] = r.str()
	}
	// Occasionally attach a stray intent (the wire param) to exercise its strip.
	if r.booln() {
		m["intent"] = r.str()
	}
	return m
}

// stool_taskItems builds a SCHEMA-VALID tasks array for task_list append (type
// from the enum, description, prompt, integer deps, valid reasoning_effort), so
// the entries pass validation and drive the append handler's parsing and the
// store's dependency check — including a bad self/forward reference that fails
// store.Append. Schema-invalid shapes (missing type, non-object) are covered
// separately by the raw-bytes arg path in stool_argsFor.
func stool_taskItems(r *jobtools_reader) []any {
	n := r.intn(3)
	out := make([]any, 0, n)
	for i := 0; i < n; i++ {
		validTypes := []string{"research", "implement", "verify", "fix"}
		item := map[string]any{
			"type":        validTypes[r.intn(len(validTypes))],
			"description": r.str(),
			"prompt":      r.str(),
		}
		if r.booln() {
			item["reasoning_effort"] = []string{"low", "medium", "high"}[r.intn(3)]
		}
		if r.booln() {
			item["depends_on"] = []any{float64(r.intn(5))}
		}
		out = append(out, item)
	}
	return out
}

// stool_updateItems builds a SCHEMA-VALID updates array for task_list update
// (integer id, valid status enum, optional notes/deps/effort), so entries reach
// store.Update and exercise its notes/depends_on/reasoning_effort parsing and the
// unknown-id / invalid-transition rejections.
func stool_updateItems(r *jobtools_reader) []any {
	n := r.intn(3)
	out := make([]any, 0, n)
	for i := 0; i < n; i++ {
		validStatuses := []string{"open", "in_progress", "done", "cancelled"}
		item := map[string]any{
			"id":     float64(r.intn(6)),
			"status": validStatuses[r.intn(len(validStatuses))],
		}
		if r.booln() {
			item["notes"] = r.str()
		}
		if r.booln() {
			item["reasoning_effort"] = []string{"low", "medium", "high"}[r.intn(3)]
		}
		if r.booln() {
			item["depends_on"] = []any{float64(r.intn(5))}
		}
		out = append(out, item)
	}
	return out
}

// --- web_fetch ---

// stool_contentTypes spans the extFromContentType branches plus empty and garbage
// values, so both the HTML→markdown path and the raw-content path run.
var stool_contentTypes = []string{
	"text/html; charset=utf-8",
	"application/json",
	"text/plain",
	"text/xml",
	"application/xml",
	"application/octet-stream",
	"",
	"garbage/\x00type",
}

// stool_bodies are response payloads: HTML (drives html-to-markdown), JSON/text,
// binary, empty, and a lone-surrogate escape.
var stool_bodies = []string{
	"<html><body><h1>Hi</h1><p>a <a href=\"/x\">link</a></p></body></html>",
	"<html><body>" + strings.Repeat("<p>x</p>", 50) + "</body></html>",
	`{"k":"v","n":1}`,
	"plain text body\nwith lines\n",
	"\x00\x01\x02binary\xff",
	"",
	"\xed\xa0\x80", // lone surrogate bytes
}

// stool_urls span the URL-validation branches: valid http/https, an unsupported
// scheme, a parse error, and empty.
var stool_urls = []string{
	"http://example.test/a",
	"https://example.test/a/b?c=d",
	"ftp://example.test/x",
	"://bad",
	"http://[::1]/x",
	"",
	"not a url",
}

// stool_fakeTransport serves a fabricated http.Response built from fuzzed bytes.
// It honors the RoundTripper contract: a non-nil response always carries a
// non-nil Body, and the request Body (there is none for GET) is left untouched.
// When bodyErr is set, the Body errors partway through Read so web_fetch's
// read-body error branch runs.
type stool_fakeTransport struct {
	status      int
	contentType string
	body        []byte
	bodyErr     bool
}

func (rt stool_fakeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	h := make(http.Header)
	if rt.contentType != "" {
		h.Set("Content-Type", rt.contentType)
	}
	var body io.ReadCloser
	if rt.bodyErr {
		body = io.NopCloser(&stool_errReader{data: rt.body})
	} else {
		body = io.NopCloser(bytes.NewReader(rt.body))
	}
	return &http.Response{
		StatusCode: rt.status,
		Status:     http.StatusText(rt.status),
		Header:     h,
		Body:       body,
		Request:    req,
	}, nil
}

// stool_errReader yields its data once, then a read error — modeling a connection
// that drops mid-body so io.ReadAll returns an error.
type stool_errReader struct {
	data []byte
	done bool
}

func (e *stool_errReader) Read(p []byte) (int, error) {
	if e.done {
		return 0, io.ErrUnexpectedEOF
	}
	e.done = true
	n := copy(p, e.data)
	return n, io.ErrUnexpectedEOF
}

// FuzzStoolWebFetch exercises web_fetch with an injected transport and fault schedule.
func FuzzStoolWebFetch(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0, 0, 0, 0})
	f.Add([]byte{1, 1, 1, 2, 3, 4})
	f.Add([]byte{2, 2, 5, 0, 1, 7, 9})
	f.Add([]byte{3, 5, 6, 4, 2, 1, 0, 8, 8, 8, 8})
	f.Add([]byte{4, 4, 4, 4, 4, 4, 4, 4}) // coherent-HTML + cheap-fault mix
	// Draw-order-crafted seeds (see the f.Fuzz body): a large non-HTML success that
	// trips content truncation, and a valid 200 fetch whose body errors mid-read.
	f.Add([]byte{1, 1, 0, 0, 1, 2, 1, 0, 0}) // large=true, non-html, 200 -> truncation
	f.Add([]byte{1, 1, 1, 0, 1, 0, 0, 0, 0}) // bodyErr=true, 200 -> read-body error

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &jobtools_reader{data: data}

		// Redirect web_fetch's cache writes into the test's temp dir so nothing
		// escapes the sandbox.
		t.Setenv("XDG_CACHE_HOME", t.TempDir())

		// The cheap-model side call routes through a scripted "openai" adapter; a
		// fuzzer-gated FaultResponder makes it fail so the cheap-model-error branch
		// runs. openai is the profile's cheap provider, so the call resolves here.
		cheapFault := r.booln()
		adapter := &agenttest.ScriptedAdapter{
			Provider: "openai",
			Responder: func(llm.Request) llm.Response {
				return agenttest.FinalResponse("answer")
			},
		}
		if cheapFault {
			adapter.FaultResponder = func(llm.Request) error { return fault.ErrInjected }
		}
		sess := newSession(t, withAdapter(adapter))

		// Build the fabricated response. A "coherent" draw forces a 200 + text/html
		// body so the html→markdown + rendered.md + markdown_file arms run; a "large"
		// draw pushes the readable content past the truncation threshold.
		coherent := r.booln()
		large := r.booln()
		status := []int{200, 204, 301, 404, 500}[r.intn(5)]
		contentType := stool_contentTypes[r.intn(len(stool_contentTypes))]
		body := []byte(stool_bodies[r.intn(len(stool_bodies))])
		if coherent {
			status = 200
			contentType = "text/html; charset=utf-8"
			html := "<html><body><h1>Hi</h1><p>content</p></body></html>"
			if large {
				html = "<html><body>" + strings.Repeat("<p>paragraph text</p>", 6000) + "</body></html>"
			}
			body = []byte(html)
		} else if large {
			body = bytes.Repeat([]byte("abcdefghij"), 12000) // > webFetchMaxContent
		}

		base := stool_fakeTransport{
			status:      status,
			contentType: contentType,
			body:        body,
			bodyErr:     r.intn(4) == 0,
		}
		var transport http.RoundTripper = base
		if plan := r.bytesN(8); len(plan) > 0 {
			transport = fault.RoundTripper(base, fault.FromBytes(plan))
		}
		sess.httpClient = &http.Client{Transport: transport}

		rawURL := stool_urls[r.intn(len(stool_urls))]
		question := r.str()

		fetch := sess.reg.Get("web_fetch")
		if fetch == nil {
			t.Fatal("web_fetch missing from registry")
		}
		res, err := fetch.Exec(context.Background(), sess.env, map[string]any{"url": rawURL, "question": question})

		// Clean result contract: exactly one of (error, value) is populated.
		if err != nil {
			if res != nil {
				t.Fatalf("webFetch returned both a value and an error: res=%#v err=%v", res, err)
			}
			return
		}
		m, ok := res.(map[string]any)
		if !ok {
			t.Fatalf("webFetch success result is %T, want map[string]any", res)
		}
		for _, key := range []string{"answer", "raw_file", "url", "content_type", "size_bytes"} {
			if _, present := m[key]; !present {
				t.Fatalf("webFetch success result missing key %q: %#v", key, m)
			}
		}
	})
}

// FuzzCommunicateDispatchDeterminism drives communicate through both the real
// tool.Registry ExecuteCall boundary and the registered handler boundary using
// byte-derived multi-step programs (varying next modes, abort checkpoints,
// structured output shapes, steering queues, wake-source availability, and
// partner-await permissions), asserting that two independent runs over the same
// bytes produce identical outputs and side-effect traces.
func FuzzCommunicateDispatchDeterminism(f *testing.F) {
	for _, seed := range [][]byte{
		nil,
		{0},
		{1, 2, 3, 4},
		{3, 0, 2, 7, 11, 19},
		{255, 0, 128, 64, 32, 16, 8, 4},
		// Registry dispatch + first-check abort + omitted content (schema validation rejects pre-handler).
		{0, 0, 0, 0, 1, 1, 1, 0, 0, 0, 0, 1, 1, 0},
		// Registry dispatch + valid content + send_and_end_turn (successful ExecuteCall path).
		{0, 0, 0, 0, 1, 0, 1, 0, 0, 0, 2, 3, 0, 0, 0, 0, 1, 1, 0},
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		first := runCommunicateDispatchProgram(t, data)
		second := runCommunicateDispatchProgram(t, data)
		if first != second {
			t.Fatalf("communicate dispatch was nondeterministic:\nfirst =%#v\nsecond=%#v", first, second)
		}
	})
}

type communicateDispatchTrace struct {
	WireOutputs    string
	TypedStates    string
	Captured       string
	Delivered      string
	DeferredCounts string
	NormalizedJSON string
}

func runCommunicateDispatchProgram(t *testing.T, data []byte) communicateDispatchTrace {
	t.Helper()
	r := &communicateByteCursor{data: data}
	steps := int(r.next()%6) + 1

	var wireOutputs, typedStates, capturedLog, deliveredLog, deferredLog, normLog strings.Builder
	errAbort := errors.New("fuzz-abort")
	errNoWake := errors.New("fuzz-no-wake")

	for step := range steps {
		canAwait := r.bool()
		quietAllowed := r.bool()
		stopPending := r.bool()
		terminalWins := r.next()%4 != 0
		abortAt := int(r.next() % 4) // 0 = never, 1 = first check, 2 = second check, 3 = never
		if abortAt == 3 {
			abortAt = 0
		}
		useRegistryWire := r.bool()
		hasRunningJob := r.bool()
		oneShot := r.bool()

		var abortCalls, deliveredCount, terminalCaptures, quietRecords int
		var deferred []steeringMessage
		var lastDelivered events.CommunicateData
		var lastCapturedMsg, lastCapturedReply, lastCapturedStructured string
		var lastCapturedHasRaw bool

		steerQueue := buildFuzzSteeringQueue(r)
		deps := &toolDeps{
			emit: func(ev events.EventData) {
				t.Fatalf("step %d: communicate emitted unexpected direct event %q", step, events.KindOf(ev))
			},
			deliverCommunicate: func(d events.CommunicateData) error {
				deliveredCount++
				lastDelivered = d
				return nil
			},
			abort: func(context.Context) error {
				abortCalls++
				if abortAt > 0 && abortCalls == abortAt {
					return errAbort
				}
				return nil
			},
			canAwaitAnswer: func() bool { return canAwait },
			canQuietlyYield: func(context.Context) error {
				if !quietAllowed {
					return errNoWake
				}
				return nil
			},
			recordQuietYield: func() { quietRecords++ },
			drainSteering: func() []steeringMessage {
				out := steerQueue
				steerQueue = nil
				return out
			},
			prependSteering: func(entries []steeringMessage) {
				deferred = append(deferred, entries...)
			},
			resultToolName:         func() string { return "communicate" },
			communicateStopPending: func() bool { return stopPending },
			turnEndsProcess:        oneShot,
			setCommunicateTerminalAwaitAnswer: func(_ context.Context, msg, reply, structured string, raw any, _ bool) bool {
				terminalCaptures++
				lastCapturedMsg = msg
				lastCapturedReply = reply
				lastCapturedStructured = structured
				lastCapturedHasRaw = raw != nil
				return terminalWins
			},
		}
		if hasRunningJob {
			deps.runningJobIDs = func() []string { return []string{"job_1"} }
		}

		reg := tool.NewRegistry()
		if err := registerCommunicateTool(reg, deps); err != nil {
			t.Fatalf("registerCommunicateTool: %v", err)
		}

		args := buildFuzzCommunicateArgs(r)
		if useRegistryWire {
			raw, err := json.Marshal(args)
			if err != nil {
				t.Fatalf("marshal communicate args: %v", err)
			}
			res := reg.ExecuteCall(context.Background(), &agenttest.DenyEnv{}, llm.ToolCallData{
				ID:        "call-fuzz",
				Name:      "communicate",
				Arguments: raw,
				Type:      "function",
			})
			if res.IsError {
				if abortAt == 1 && abortCalls > 0 && !errors.Is(res.Err, errAbort) {
					t.Fatalf("step %d: expected first-check abort, got %v", step, res.Err)
				}
				if deliveredCount != 0 || terminalCaptures != 0 || quietRecords != 0 {
					t.Fatalf("step %d: errored communicate produced side effects (delivered=%d captured=%d quiet=%d)",
						step, deliveredCount, terminalCaptures, quietRecords)
				}
				wireOutputs.WriteString("err|")
			} else {
				if !json.Valid([]byte(res.FullOutput)) {
					t.Fatalf("step %d: non-JSON communicate output %q", step, res.FullOutput)
				}
				if len(res.ToolState) > 0 && !json.Valid(res.ToolState) {
					t.Fatalf("step %d: non-JSON ToolState %q", step, res.ToolState)
				}
				wireOutputs.WriteString(res.FullOutput)
				wireOutputs.WriteByte('|')
				typedStates.Write(res.ToolState)
				typedStates.WriteByte('|')
			}
		} else {
			out, err := reg.Get("communicate").Exec(context.Background(), nil, args)
			if err != nil {
				if deliveredCount != 0 || terminalCaptures != 0 || quietRecords != 0 {
					t.Fatalf("step %d: errored handler produced side effects (delivered=%d captured=%d quiet=%d)",
						step, deliveredCount, terminalCaptures, quietRecords)
				}
				wireOutputs.WriteString("herr|")
			} else {
				sr, ok := out.(tool.StateResult)
				if !ok || !json.Valid([]byte(sr.Output)) {
					t.Fatalf("step %d: handler returned %#v, want valid JSON StateResult", step, out)
				}
				stateJSON, err := json.Marshal(sr.State)
				if err != nil {
					t.Fatalf("step %d: marshal state: %v", step, err)
				}
				wireOutputs.WriteString(sr.Output)
				wireOutputs.WriteByte('|')
				typedStates.Write(stateJSON)
				typedStates.WriteByte('|')
			}
		}

		if terminalCaptures > 0 {
			capturedLog.WriteString(lastCapturedMsg + "/" + lastCapturedReply + "/" + lastCapturedStructured)
			if lastCapturedHasRaw {
				capturedLog.WriteString("/raw")
			}
			capturedLog.WriteByte('|')
		}
		if deliveredCount > 0 {
			deliveredLog.WriteString(lastDelivered.Message)
			if lastDelivered.EndTurn {
				deliveredLog.WriteString(":end")
			}
			if lastDelivered.AwaitAnswer {
				deliveredLog.WriteString(":await")
			}
			deliveredLog.WriteByte('|')
		}
		if len(deferred) > 0 || quietRecords > 0 {
			deferredLog.WriteByte('0' + byte(len(deferred)))
			deferredLog.WriteByte('0' + byte(quietRecords))
			deferredLog.WriteByte('|')
		}

		rawOut := buildFuzzRawOutputValue(r)
		call, err := toolexec.ParseCommunicate(map[string]any{"content": "fallback", "output": rawOut}, false, false)
		if err != nil {
			t.Fatal(err)
		}
		if !json.Valid([]byte(call.StructuredText)) {
			t.Fatalf("invalid canonical output: %q", call.StructuredText)
		}
		if call.Reply != call.Message {
			normLog.WriteByte('N')
		}
		if call.CapturedOutput != nil {
			normLog.WriteByte('R')
		}
		normLog.WriteString(call.StructuredText)
		normLog.WriteByte('|')
	}

	if _, ok := toolexec.UnboundDefaultCommunicateEnvelope(tool.DefCommunicateNamed("communicate"), false); !ok {
		t.Fatal("default communicate definition was not recognized as canonical envelope")
	}
	if _, ok := toolexec.UnboundDefaultCommunicateEnvelope(tool.DefCommunicateNamed("communicate"), true); ok {
		t.Fatal("bound communicate definition was treated as unbound default envelope")
	}

	return communicateDispatchTrace{
		WireOutputs:    wireOutputs.String(),
		TypedStates:    typedStates.String(),
		Captured:       capturedLog.String(),
		Delivered:      deliveredLog.String(),
		DeferredCounts: deferredLog.String(),
		NormalizedJSON: normLog.String(),
	}
}

func buildFuzzCommunicateArgs(r *communicateByteCursor) map[string]any {
	args := map[string]any{}
	switch r.next() % 5 {
	case 0:
		// omit content
	case 1:
		args["content"] = "   "
	case 2:
		args["content"] = r.token()
	default:
		args["content"] = " " + r.token() + " "
	}

	nextModes := []any{
		nil,
		tool.CommunicateNextSendAndEndTurn,
		tool.CommunicateNextSendAndContinue,
		tool.CommunicateNextLogQuietlyAndEndTurn,
		tool.CommunicateNextSendAndAwaitAnswer,
		"invalid_mode",
		42,
	}
	if mode := nextModes[int(r.next())%len(nextModes)]; mode != nil {
		args["next"] = mode
	}
	if r.next()%8 == 0 {
		args["end_turn"] = r.bool()
	}
	if r.bool() {
		args["output"] = buildFuzzRawOutputValue(r)
	}
	return args
}

func buildFuzzRawOutputValue(r *communicateByteCursor) any {
	tok := r.token()
	switch r.next() % 8 {
	case 0:
		return nil
	case 1:
		return map[string]any{}
	case 2:
		return map[string]any{"message": tok}
	case 3:
		return map[string]any{
			"decision":  "continue",
			"message":   tok,
			"data":      map[string]any{"n": int(r.next())},
			"artifacts": []any{"art-" + tok, int(r.next() % 10)},
		}
	case 4:
		return map[string]any{"message": "   ", "data": map[string]any{}, "artifacts": []any{}}
	case 5:
		return map[string]any{"message": int(r.next()), "artifacts": []string{tok}}
	case 6:
		return map[string]any{"custom": tok}
	default:
		return tok
	}
}

func buildFuzzSteeringQueue(r *communicateByteCursor) []steeringMessage {
	count := int(r.next() % 4)
	if count == 0 {
		return nil
	}
	out := make([]steeringMessage, 0, count)
	for range count {
		var msg steeringMessage
		if r.bool() {
			msg.Text = "steer-" + r.token()
		}
		if r.bool() {
			msg.Images = []ImageAttachment{{Data: []byte("img-" + r.token()), MediaType: "image/png"}}
		}
		out = append(out, msg)
	}
	return out
}

type communicateByteCursor struct {
	data []byte
	pos  int
}

func (r *communicateByteCursor) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	v := r.data[r.pos]
	r.pos++
	return v
}

func (r *communicateByteCursor) bool() bool { return r.next()&1 != 0 }

func (r *communicateByteCursor) token() string {
	var out strings.Builder
	n := int(r.next()%16) + 1
	for range n {
		out.WriteByte('a' + r.next()%26)
	}
	return out.String()
}

// This file covers session-tool contracts that need a real Session-owned
// registry or a reconstructed transcript, but must remain entirely offline:
//
//   - stmRunRestoreContracts is a differential between live ask-user
//     argument parsing and restore-time reconstruction. It proves a completed,
//     valid ask survives replay in call order while malformed/error-only calls
//     do not create a false pending-user hold.
//   - stmRunRoundContracts drives real registry dispatch, parallel
//     read batching, result persistence, steering, task/goal/compact state,
//     custom-tool cache refresh, and the image-description request shape. Its
//     semantic oracles check identities, persisted result order, first-write
//     read tracking, and the scripted vision request, not mocked internals.
//   - stmRunJobTranscriptContracts seeds a durable job record and
//     output under a test temp dir, then reads it through read_transcript. It
//     asserts that the rendered transcript remains a well-formed markdown
//     envelope and that unsupported formats stay clean errors. It runs from
//     FuzzStatefulSessionToolsProgram.
//
// Every Session uses only a ScriptedAdapter, FakeClock, DenyEnv, and test-owned
// temp directories. DenyEnv never reads or writes a real workspace, executes a
// process, or opens a socket. The helpers intentionally do not run shell,
// delegate, worktree, web, or job-control handlers; those have dedicated safe
// harnesses and are outside this tool-contract surface.

func stmRunRestoreContracts(t *testing.T, program []byte) {
	t.Helper()
	r := &stmReader{data: program}
	validArgs := stmAskArgs(r)
	validRaw := stmMarshal(t, validArgs)
	want, err := admission.ParseAskQuestions(validArgs)
	if err != nil || len(want) == 0 {
		t.Fatalf("fixture valid ask did not parse: questions=%#v err=%v", validArgs, err)
	}

	invalidRaw := json.RawMessage(`{"questions":[{"header":"bad","question":"bad","options":[{"label":"same","description":"one"},{"label":"same","description":"two"}]}]}`)
	if r.bool() {
		invalidRaw = json.RawMessage(`{`)
	}

	assistant := stmAssistantTurn(
		llm.ToolCallData{ID: "ask-valid", Name: "ask_user", Arguments: validRaw, Type: "function"},
		llm.ToolCallData{ID: "ask-invalid", Name: "ask_user", Arguments: invalidRaw, Type: "function"},
	)
	completed := stmToolResultsTurn(
		stmToolResult("ask-valid", "ask_user", false),
		stmToolResult("ask-invalid", "ask_user", false),
	)
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("earlier user input")},
		assistant,
		completed,
	}

	state, pending, isAskRound := admission.DeriveRestoredState(history, 0, nil)
	if state != SessionAwaiting {
		t.Fatalf("completed ask round restored as %q, want %q", state, SessionAwaiting)
	}
	if !isAskRound {
		t.Fatal("completed ask round was not recognized during restore")
	}
	if !reflect.DeepEqual(pending, want) {
		t.Fatalf("restored questions = %#v, want live parsed questions %#v", pending, want)
	}

	// A later user input resolves the hold regardless of earlier completed asks.
	history = append(history, schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("answer")})
	state, pending, isAskRound = admission.DeriveRestoredState(history, 0, nil)
	if state != SessionIdle {
		t.Fatalf("user reply restored as %q, want %q", state, SessionIdle)
	}
	if isAskRound || len(pending) != 0 {
		t.Fatalf("user reply left pending ask state: pending=%#v isAskRound=%v", pending, isAskRound)
	}

	// Error-only results are repair placeholders, not a completed ask. They
	// must scan past the issuing assistant call and settle at the prior input.
	errorOnly := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("before interrupted ask")},
		assistant,
		stmToolResultsTurn(stmToolResult("ask-valid", "ask_user", true)),
	}
	state, pending, isAskRound = admission.DeriveRestoredState(errorOnly, 0, nil)
	if state != SessionIdle {
		t.Fatalf("error-only ask round restored as %q, want %q", state, SessionIdle)
	}
	if isAskRound || len(pending) != 0 {
		t.Fatalf("error-only ask round created pending state: pending=%#v isAskRound=%v", pending, isAskRound)
	}
}

func stmRunRoundContracts(t *testing.T, program []byte) {
	t.Helper()
	r := &stmReader{data: program}
	s, env, adapter := stmNewSession(t, program)
	ctx := context.Background()

	value := r.word()
	s.registerTool("fuzz_echo", "deterministic fuzz echo", map[string]any{
		"type": "object",
		"properties": map[string]any{
			"value": map[string]any{"type": "string"},
		},
		"required": []string{"value"},
	}, func(_ context.Context, args any) (any, error) {
		m, ok := args.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("fuzz_echo arguments have type %T", args)
		}
		return fmt.Sprint(m["value"]), nil
	})
	if !stmHasDefinition(s.ToolDefinitions(), "fuzz_echo") {
		t.Fatal("runtime-registered tool was absent from cached definitions")
	}
	echo := stmExec(t, s, ctx, "echo", "fuzz_echo", map[string]any{"value": value})
	if echo.IsError || echo.Output != value || echo.FullOutput != value {
		t.Fatalf("custom registry tool result = %#v, want %q", echo, value)
	}

	calls := []llm.ToolCallData{
		stmCall(t, "read", "read_file", map[string]any{"file_path": value + ".txt", "intent": "inspect " + value}),
		stmCall(t, "list", "list_dir", map[string]any{"path": ".", "depth": float64(r.next()%3 + 1), "offset": float64(r.next() % 3), "limit": float64(r.next()%4 + 1)}),
		stmCall(t, "grep", "grep", map[string]any{"pattern": value, "path": ".", "output_mode": []string{"content", "count", "files_with_matches"}[int(r.next())%3]}),
		stmCall(t, "glob", "glob", map[string]any{"pattern": "*." + value, "path": "."}),
		stmCall(t, "task", "task_list", map[string]any{"add": []any{map[string]any{"type": "implement", "description": value, "prompt": "do " + value}}}),
	}
	results, err := s.execToolBatch(ctx, calls, s.currentProfile(), "")
	if err != nil {
		t.Fatalf("safe registry batch returned error: %v", err)
	}
	if len(results) != len(calls) {
		t.Fatalf("batch result count = %d, want %d", len(results), len(calls))
	}
	for i, result := range results {
		stmAssertResult(t, calls[i], result)
	}
	if tasks := s.Tasks(); len(tasks) != 1 || tasks[0].Description != value {
		t.Fatalf("task_list mutation = %#v, want one task %q", tasks, value)
	}

	before := len(stmHistory(s))
	if err := s.persistToolResults(ctx, calls, results); err != nil {
		t.Fatalf("persist tool results: %v", err)
	}
	history := stmHistory(s)
	if len(history) != before+1 || history[len(history)-1].Kind != schema.TurnToolResults {
		t.Fatalf("persisted history tail = %#v, want one tool-results turn after %d entries", history, before)
	}
	parts := history[len(history)-1].Message.Content
	if len(parts) != len(results) {
		t.Fatalf("persisted tool result count = %d, want %d", len(parts), len(results))
	}
	for i, part := range parts {
		if part.ToolResult == nil || part.ToolResult.ToolCallID != calls[i].ID || part.ToolResult.Name != calls[i].Name || part.ToolResult.IsError != results[i].IsError {
			t.Fatalf("persisted result %d = %#v, want call=%#v result=%#v", i, part.ToolResult, calls[i], results[i])
		}
	}

	// Updated hook input must merge valid JSON without losing prior fields, and
	// must reject malformed source arguments without mutating them.
	updated := llm.ToolCallData{Arguments: json.RawMessage(`{"before":"kept"}`)}
	if err := applyUpdatedToolInput(&updated, tool.RegisteredTool{}, map[string]any{"after": value}); err != nil {
		t.Fatalf("apply valid updated input: %v", err)
	}
	var merged map[string]any
	if err := json.Unmarshal(updated.Arguments, &merged); err != nil || merged["before"] != "kept" || merged["after"] != value {
		t.Fatalf("updated input = %s decoded=%#v err=%v", updated.Arguments, merged, err)
	}
	broken := llm.ToolCallData{Arguments: json.RawMessage(`{`)}
	original := string(broken.Arguments)
	if err := applyUpdatedToolInput(&broken, tool.RegisteredTool{}, map[string]any{"after": value}); err == nil || string(broken.Arguments) != original {
		t.Fatalf("invalid updated input err=%v args=%q want original=%q", err, broken.Arguments, original)
	}

	// A recorded read suppresses the read-before-write warning for exactly the
	// resolved path, independent of DenyEnv's deterministic existence draw.
	path := value + ".txt"
	if got := s.resolveFilePath(path); got != filepath.Join(env.WorkDir, path) {
		t.Fatalf("resolveFilePath(%q) = %q, want %q", path, got, filepath.Join(env.WorkDir, path))
	}
	s.trackReadFile(path)
	if warning := s.readBeforeWriteWarning(path); warning != "" {
		t.Fatalf("read file still produced write warning: %q", warning)
	}

	ask := stmExec(t, s, ctx, "ask", "ask_user", stmAskArgs(r))
	if ask.IsError || !s.HasPendingAsk() {
		t.Fatalf("valid ask did not produce a pending hold: %#v", ask)
	}
	s.clearAskPending()
	if s.HasPendingAsk() {
		t.Fatal("clearAskPending left an unresolved ask hold")
	}

	if started, err := s.SetGoal(ctx, "complete "+value); err != nil || started {
		t.Fatalf("SetGoal = started=%v err=%v, want armed active goal", started, err)
	}
	goal := stmExec(t, s, ctx, "goal", "update_goal", map[string]any{"status": "complete"})
	if goal.IsError || !strings.Contains(goal.Output, "Goal marked complete") {
		t.Fatalf("update_goal completion = %#v", goal)
	}
	if status, _, ok := s.GoalStatus(); !ok || status != "complete" {
		t.Fatalf("goal status = %q ok=%v, want complete", status, ok)
	}

	compact := stmExec(t, s, ctx, "compact", "compact_context", map[string]any{"note_to_self": value, "compaction_instructions": "retain " + value})
	if compact.IsError || s.pinnedNote() != value {
		t.Fatalf("compact request = %#v pinned=%q", compact, s.pinnedNote())
	}
	if instructions, ok := s.takeForceRequest(); !ok || instructions != "retain "+value {
		t.Fatalf("force compact request = %q %v", instructions, ok)
	}

	s.mu.Lock()
	s.totalRounds = 10
	s.taskToolEverUsed = false
	s.mu.Unlock()
	if reminder, _ := s.maybeInjectTaskReminder(); reminder != "" {
		t.Fatalf("ten rounds without task_list use injected a task reminder: %q", reminder)
	}

	s.Steer("queued " + value)
	var loops turn.ToolLoops
	if _, err := s.injectPostToolSteering(ctx, calls, nil, &loops); err != nil {
		t.Fatalf("inject post-tool steering: %v", err)
	}
	if len(loops) != len(calls) {
		t.Fatalf("tool signatures = %#v, want %d", loops, len(calls))
	}
	if !stmHistoryContains(stmHistory(s), "queued "+value) {
		t.Fatalf("queued steering was not persisted in history: %#v", stmHistory(s))
	}
	if err := s.notifyStrategyAfterAction(ctx); err != nil {
		t.Fatalf("strategy after action: %v", err)
	}

	mediaType := "image/png"
	wantKind := llm.ContentImage
	if r.bool() {
		mediaType = "application/pdf"
		wantKind = llm.ContentDocument
	}
	if description := s.describeImage(ctx, tool.ExecResult{ImageData: []byte("fixture-" + value), ImageMediaType: mediaType, ImagePrompt: "describe " + value}); description != "scripted vision" {
		t.Fatalf("scripted image description = %q", description)
	}
	requests := adapter.Requests()
	if len(requests) != 1 || len(requests[0].Tools) != 0 || len(requests[0].Messages) != 1 || len(requests[0].Messages[0].Content) != 2 || requests[0].Messages[0].Content[1].Kind != wantKind {
		t.Fatalf("vision request shape = %#v, want one no-tool %s request", requests, wantKind)
	}

	communicate := stmExec(t, s, ctx, "communicate", "communicate", map[string]any{
		"content": "done " + value,
		"next":    "send_and_end_turn",
		"output": map[string]any{
			"message":   "done " + value,
			"data":      map[string]any{},
			"artifacts": []any{},
		},
	})
	if communicate.IsError {
		t.Fatalf("communicate = %#v", communicate)
	}
	s.mu.Lock()
	s.state = SessionProcessing
	s.mu.Unlock()
	done, reply, err := s.deliverIfCommunicated(ctx, false)
	if err != nil {
		t.Fatalf("deliver communicate: %v", err)
	}
	if !done || reply == "" || s.State() != SessionIdle {
		t.Fatalf("communicate boundary = done=%v reply=%q state=%q", done, reply, s.State())
	}
}

func stmRunJobTranscriptContracts(t *testing.T, program []byte) {
	t.Helper()
	r := &stmReader{data: program}
	s, _, _ := stmNewSession(t, program)
	jm := s.jobManager
	jobID := identifier.MustNewJobID(s.ID())
	now := s.sclock().Now()
	started := now
	if err := jm.Store().Append(jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		TS:               now,
		JobID:            jobID,
		Type:             jobstore.JobShell,
		OwnerSessionID:   s.ID(),
		VisibleToSession: s.ID(),
		StartedAt:        &started,
		Command:          "echo `" + r.word() + "`",
		Description:      "fuzz transcript fixture",
	}); err != nil {
		t.Fatalf("seed job start: %v", err)
	}
	matchWord := r.word()
	output := "line one prefix\nline two " + matchWord
	logPath := filepath.Join(jm.Dir(), "jobs", jobID+".log")
	if err := os.WriteFile(logPath, []byte(output), 0o644); err != nil {
		t.Fatalf("write job output fixture: %v", err)
	}
	ended := now
	exit := int(r.next() % 3)
	if err := jm.Store().Append(jobstore.Event{
		Kind:        jobstore.EventJobFinished,
		TS:          now,
		JobID:       jobID,
		Status:      jobstore.StatusCompleted,
		EndedAt:     &ended,
		ExitCode:    &exit,
		OutputBytes: int64(len(output)),
		TerminalGen: jobstore.NewTerminalGeneration(),
	}); err != nil {
		t.Fatalf("seed job finish: %v", err)
	}

	result := stmExec(t, s, context.Background(), "job-read", "read_transcript", map[string]any{"transcript_ref": "job:" + jobID, "format": transcriptview.FormatMarkdown})
	if result.IsError {
		t.Fatalf("read job transcript: %#v", result)
	}
	var envelope map[string]any
	if err := json.Unmarshal([]byte(result.Output), &envelope); err != nil {
		t.Fatalf("job transcript output is not JSON: %v\n%s", err, result.Output)
	}
	if got, _ := envelope["transcript_ref"].(string); got != "job:"+jobID {
		t.Fatalf("job transcript ref = %q, want %q", got, "job:"+jobID)
	}
	content, _ := envelope["content"].(string)
	if !strings.Contains(content, "# Shell Job "+jobID) || !strings.Contains(content, output) || !strings.Contains(content, "echo \\`") {
		t.Fatalf("job transcript content lost shell facts: %q", content)
	}

	raw := stmExec(t, s, context.Background(), "job-raw", "read_transcript", map[string]any{"transcript_ref": "job:" + jobID, "offset_bytes": float64(0)})
	if raw.IsError {
		t.Fatalf("read raw job output: %#v", raw)
	}
	var rawEnvelope map[string]any
	if err := json.Unmarshal([]byte(raw.Output), &rawEnvelope); err != nil {
		t.Fatalf("raw job output is not JSON: %v\n%s", err, raw.Output)
	}
	rawPage, _ := rawEnvelope["page"].(map[string]any)
	if rawEnvelope["job_status"] != "terminal" || rawPage["data"] != output || rawPage["total_bytes"] != float64(len(output)) {
		t.Fatalf("raw job envelope = %#v", rawEnvelope)
	}

	search := stmExec(t, s, context.Background(), "job-search", "read_transcript", map[string]any{
		"transcript_ref": "job:" + jobID,
		"output_match":   matchWord,
		"context_lines":  float64(1),
	})
	if search.IsError {
		t.Fatalf("search job output: %#v", search)
	}
	var searchEnvelope map[string]any
	if err := json.Unmarshal([]byte(search.Output), &searchEnvelope); err != nil {
		t.Fatalf("job search output is not JSON: %v\n%s", err, search.Output)
	}
	matches, _ := searchEnvelope["matches"].([]any)
	if len(matches) != 1 || searchEnvelope["job_status"] != "terminal" {
		t.Fatalf("job search envelope = %#v", searchEnvelope)
	}

	artifactRef, err := s.artifactStore.Put([]byte(output))
	if err != nil {
		t.Fatalf("put fuzz artifact: %v", err)
	}
	artifact := stmExec(t, s, context.Background(), "artifact-read", "read_transcript", map[string]any{"transcript_ref": artifactRef})
	if artifact.IsError {
		t.Fatalf("read artifact: %#v", artifact)
	}
	var artifactEnvelope map[string]any
	if err := json.Unmarshal([]byte(artifact.Output), &artifactEnvelope); err != nil {
		t.Fatalf("artifact output is not JSON: %v\n%s", err, artifact.Output)
	}
	artifactPage, _ := artifactEnvelope["page"].(map[string]any)
	if artifactPage["data"] != output || artifactPage["total_bytes"] != float64(len(output)) {
		t.Fatalf("artifact envelope = %#v", artifactEnvelope)
	}
	if _, ok := artifactEnvelope["job_status"]; ok {
		t.Fatalf("artifact envelope carries job status: %#v", artifactEnvelope)
	}

	unsupported := stmExec(t, s, context.Background(), "job-unsupported", "read_transcript", map[string]any{"transcript_ref": "job:" + jobID, "format": transcriptview.FormatJSONL})
	if !unsupported.IsError || !strings.Contains(unsupported.Output, "invalid_request") {
		t.Fatalf("unsupported job transcript format = %#v", unsupported)
	}
}

type stmReader struct {
	data []byte
	pos  int
}

func (r *stmReader) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	b := r.data[r.pos]
	r.pos++
	return b
}

func (r *stmReader) bool() bool { return r.next()&1 != 0 }

func (r *stmReader) word() string {
	words := []string{"alpha", "coverage", "unicode", "state", "tool"}
	return words[int(r.next())%len(words)]
}

func stmAskArgs(r *stmReader) map[string]any {
	word := r.word()
	return map[string]any{
		"questions": []any{map[string]any{
			// Keep this structural field stable so the real handler, rather than
			// argument repair, is the exercised seam.
			"header":   "Choice",
			"question": "Choose " + word,
			"options": []any{
				map[string]any{"label": "first", "description": "first " + word, "recommended": true},
				map[string]any{"label": "second", "description": "second " + word},
			},
		}},
	}
}

func stmMarshal(t *testing.T, value any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	return json.RawMessage(b)
}

func stmAssistantTurn(calls ...llm.ToolCallData) schema.Turn {
	parts := make([]llm.ContentPart, 0, len(calls))
	for i := range calls {
		call := calls[i]
		parts = append(parts, llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: &call})
	}
	return schema.Turn{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: parts}}
}

func stmToolResult(id, name string, isError bool) llm.ContentPart {
	return llm.ContentPart{
		Kind: llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{
			ToolCallID: id,
			Name:       name,
			Content:    name + " result",
			IsError:    isError,
		},
	}
}

func stmToolResultsTurn(parts ...llm.ContentPart) schema.Turn {
	return schema.Turn{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: parts}}
}

func stmNewSession(t *testing.T, program []byte) (*Session, *agenttest.DenyEnv, *agenttest.ScriptedAdapter) {
	t.Helper()
	root := testfs.CanonicalTempDir(t)
	env := &agenttest.DenyEnv{WorkDir: root, Seed: stmSeed(program)}
	adapter := &agenttest.ScriptedAdapter{
		Provider: "openai",
		Responder: func(llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("scripted vision")}
		},
	}
	client := llm.NewClient()
	client.Register(adapter)
	cfg := SessionConfig{
		MaxSubagentDepth: 1,
		StateDir:         root,
		clock:            agenttest.NewFakeClock(),
	}
	cfg.testOnly = testConfig{
		skipGitSnapshot:     true,
		environmentInfo:     stmEnvironmentInfo,
		minimalSystemPrompt: true,
		noSyncJobStore:      true,
	}
	// The positively text-only o3-mini row: a session model that sees tool-result
	// images natively skips image descriptions by default, and these
	// contracts pin the describing call's own behavior.
	s, err := NewSession(client, NewOpenAIProfile("o3-mini"), env, cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(s.Close)
	return s, env, adapter
}

func stmEnvironmentInfo(env execenv.ExecutionEnvironment, clk clock.Clock) schema.EnvironmentInfo {
	return schema.EnvironmentInfo{
		WorkingDir: env.WorkingDirectory(),
		Platform:   "session-tool-fuzz",
		OSVersion:  "session-tool-fuzz",
		Today:      clk.Now().UTC().Format("2006-01-02"),
	}
}

func stmSeed(data []byte) uint64 {
	var out uint64
	for i, b := range data {
		if i == 8 {
			break
		}
		out |= uint64(b) << (8 * i)
	}
	return out
}

func stmHasDefinition(defs []llm.ToolDefinition, name string) bool {
	for _, def := range defs {
		if def.Name == name {
			return true
		}
	}
	return false
}

func stmCall(t *testing.T, id, name string, args map[string]any) llm.ToolCallData {
	t.Helper()
	return llm.ToolCallData{ID: id, Name: name, Arguments: stmMarshal(t, args), Type: "function"}
}

func stmExec(t *testing.T, s *Session, ctx context.Context, id, name string, args map[string]any) tool.ExecResult {
	t.Helper()
	result := s.execTool(ctx, stmCall(t, id, name, args), "")
	stmAssertResult(t, llm.ToolCallData{ID: id, Name: name}, result)
	return result
}

func stmAssertResult(t *testing.T, call llm.ToolCallData, result tool.ExecResult) {
	t.Helper()
	if result.ToolName != call.Name || result.CallID != call.ID {
		t.Fatalf("tool result identity = %#v, want name=%q id=%q", result, call.Name, call.ID)
	}
	if !utf8.ValidString(result.Output) || !utf8.ValidString(result.FullOutput) {
		t.Fatalf("tool result has invalid UTF-8: %#v", result)
	}
	if len(result.ToolState) > 0 && !json.Valid(result.ToolState) {
		t.Fatalf("tool result state is not JSON: %q", result.ToolState)
	}
}

func stmHistory(s *Session) []schema.Turn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]schema.Turn(nil), s.history...)
}

func stmHistoryContains(history []schema.Turn, needle string) bool {
	for _, turn := range history {
		if strings.Contains(turn.Message.Text(), needle) {
			return true
		}
	}
	return false
}

// FuzzToolArgsValidate hunts panics in the tool-call argument decode+validate
// path that every model-generated tool call flows through. The real soft spot
// (research §3) is that Registry.ExecuteCall runs t.Schema.Validate(args)
// WITHOUT a recover() wrapper at runtime — only schema *compilation* is
// guarded — so a pathological-but-decodable argument map is a live panic site.
//
// The harness builds a real registry via registerCoreTools (by standing up a
// Session over a temp dir) and drives exactly that decode→validate seam over
// every registered tool's compiled schema. It deliberately stops short of
// t.Exec: the core tool set includes shell (arbitrary command execution),
// web_fetch (network + out-of-root cache writes), and job/delegate (subagent
// spawning), none of which a temp-dir env contains and none of which are
// deterministic — so executing them under a fuzzer is both unsafe and
// non-deterministic. The panic-hunt the design calls out lives entirely in
// decode+Validate, before execution.
//
// Oracle: decode+Validate must never panic, and must terminate with either a
// clean validation error or a clean accept — never a partial/garbage state.
func FuzzToolArgsValidate(f *testing.F) {
	names, schemas := coreToolSchemas(f)

	// Seeds: a valid-ish read_file call, an empty object, and adversarial shapes
	// (wrong types, deep nesting, huge numbers, nulls) that exercise the
	// validator rather than the JSON tokenizer.
	seeds := []struct {
		name int
		args string
	}{
		{0, `{}`},
		{0, `{"path":"x"}`},
		{0, `{"path":123}`},
		{0, `{"path":["a","b"]}`},
		{0, `{"path":null,"extra":{"deeply":{"nested":true}}}`},
		{0, `{"tail_lines":1e308}`},
		{0, `{"tail_lines":-9999999999999999}`},
		{0, `not json`},
		{0, `[]`},
		{0, `{"a":` + `"\ud800"` + `}`}, // lone surrogate
	}
	for _, s := range seeds {
		f.Add(s.name, []byte(s.args))
	}

	// manage_worktree seeds: the operation × name/path/base_ref/force/
	// delete_branch cross-product (spec §10 "Fuzz target for arg validation
	// (extends FuzzToolArgsValidate table)"), addressed by NAME rather than a
	// hardcoded table index — the sorted core-tool-name order the other seeds
	// above index into is otherwise incidental, but manage_worktree's own
	// index would silently drift if a tool were added/renamed alphabetically
	// around it. manage_worktree's schema (DefManageWorktree) only requires
	// "operation" and forbids additionalProperties; which of name/path/
	// force/delete_branch apply to which operation is enforced by the
	// HANDLER, not the schema (see the schema's own doc comment), so a
	// schema-valid combination here may still be operation-invalid at
	// execution — only decode+Validate must never panic.
	mwIdx := -1
	for i, n := range names {
		if n == "manage_worktree" {
			mwIdx = i
			break
		}
	}
	if mwIdx < 0 {
		f.Fatalf("manage_worktree not found among core tool schemas")
	}
	mwSeeds := []string{
		`{"operation":"create","name":"lane","base_ref":"main"}`,
		`{"operation":"create","name":"lane"}`,
		`{"operation":"create"}`,
		`{"operation":"list"}`,
		`{"operation":"switch","name":"lane"}`,
		`{"operation":"switch","path":"/tmp/x"}`,
		`{"operation":"switch","name":"lane","path":"/tmp/x"}`,
		`{"operation":"switch"}`,
		`{"operation":"exit"}`,
		`{"operation":"remove","name":"lane","force":true,"delete_branch":true}`,
		`{"operation":"remove","name":"lane","force":false,"delete_branch":false}`,
		`{"operation":"remove","name":"lane","force_dirty":true}`,
		`{"operation":"remove","name":"lane","force":true,"force_dirty":true,"delete_branch":true}`,
		`{"operation":"remove"}`,
		`{"operation": "sweep"}`,
		`{"operation":"bogus"}`, // invalid enum value
		`{"operation":123}`,     // wrong type for operation
		`{"operation":"create","name":123,"base_ref":true,"force":"nope","delete_branch":[1,2,3]}`,
		`{"operation":"create","name":null}`,
		`{}`,                                            // missing required "operation"
		`{"operation":"create","unexpected_field":"x"}`, // additionalProperties:false
	}
	for _, s := range mwSeeds {
		f.Add(mwIdx, []byte(s))
	}

	f.Fuzz(func(t *testing.T, nameIndex int, argsBytes []byte) {
		if len(names) == 0 {
			t.Fatal("no core tools registered")
		}
		idx := nameIndex % len(names)
		if idx < 0 {
			idx += len(names)
		}

		// Mirror ExecuteCall's decode step: arguments decode to map[string]any.
		var args map[string]any
		if len(argsBytes) > 0 {
			if err := json.Unmarshal(argsBytes, &args); err != nil {
				return // ExecuteCall returns a clean error here; not the seam under test
			}
		}
		if args == nil {
			args = map[string]any{}
		}

		// The non-recover-wrapped seam. A panic here fails the test; a returned
		// error is the expected clean-rejection outcome.
		_ = schemas[idx].Validate(args)
	})
}

// coreToolSchemas stands up a real Session over a temp dir so registerCoreTools
// wires the full tool set, then returns each tool's name and compiled schema.
// The name order is sourced from agent.CoreToolNames — the same ordered set the
// corpus harvester (cmd/evener-fuzz-harvest) maps recorded tool-call names against
// — so the target's table index and the harvester's emitted index cannot drift.
// The Session is built once per fuzz run and closed when the run ends.
func coreToolSchemas(f *testing.F) ([]string, []schemaValidator) {
	f.Helper()

	names, err := CoreToolNames()
	if err != nil {
		f.Fatalf("CoreToolNames: %v", err)
	}

	dir := f.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		f.Fatalf("NewSession: %v", err)
	}
	f.Cleanup(sess.Close)

	schemas := make([]schemaValidator, len(names))
	for i, name := range names {
		rt := sess.reg.Get(name)
		if rt == nil || rt.Schema == nil {
			f.Fatalf("CoreToolNames returned %q but the live registry has no compiled schema for it", name)
		}
		schemas[i] = rt.Schema
	}
	return names, schemas
}

// sandboxableExecTools is the set of registered tools whose handler can be
// EXECUTED (not merely validated) entirely inside the deny env: every one of
// them routes its filesystem access through execenv.ExecutionEnvironment, so a
// DenyEnv (which never touches the real FS, forks a process, or opens a socket)
// fully contains it. FuzzToolExecution drives exactly these through the real
// Registry.ExecuteCall seam — argument decode → schema validate → middleware →
// handler → result formatting — which Phase-1's validate-only target
// (FuzzToolArgsValidate) deliberately stopped short of.
//
// Tools held at the validate boundary, and WHY each is unsafe or
// non-deterministic to execute under a fuzzer even with the deny env:
//
//   - apply_patch: its handler (internal/tool/apply_patch.go) calls os.* directly
//     (os.WriteFile/os.Rename/os.Remove), NOT the execution environment, so the
//     deny env cannot contain it — fuzzing its execution would mutate the real FS.
//   - shell: routes through the job manager + a background goroutine; its lifecycle
//     (foreground and background) is fuzzed deterministically by the lifecycle
//     harness (TestLifecycleSeqFuzz), not here.
//   - delegate, delegate_send: spawn real child sessions / goroutines; covered by
//     the lifecycle harness's delegate ops.
//   - web_fetch: performs real network IO (and out-of-root cache writes).
//   - use_skill: reads skill files from disk outside the env abstraction.
//   - communicate, compact, update_goal, job_list, job_status, job_stop,
//     job_watch, task_list, read_transcript: stateful session/turn tools whose
//     behavior is a function of live Session state, not the env; their execution
//     is exercised through the lifecycle harness, where that state is modeled.
var sandboxableExecTools = []string{
	"read_file",
	"write_file",
	"edit_file",
	"glob",
	"grep",
	"list_dir",
}

// FuzzToolExecution fuzzes tool-handler EXECUTION for the env-backed tools,
// driving the real Registry.ExecuteCall against a DenyEnv. It asserts the
// clean-error + containment contract:
//
//   - ExecuteCall never panics, for any decodable argument bytes (a panic fails
//     the test — the seam has no runtime recover() around validate or the handler).
//   - The result is always a well-formed ExecResult (ToolName and CallID set),
//     never a partial/garbage value: a schema-invalid input is reported as a
//     structured tool error rather than reaching the handler with a side effect.
//   - No real side effect escapes the sandbox: a real witness directory (the deny
//     env's working directory) stays empty across every call, proving the handler
//     touched no real filesystem. This is the guard that would catch a tool that
//     bypassed the env to call os.* directly.
//
// Unreachable ExecuteCall branches, by construction of this harness (so the focus
// % plateaus below 100 for sound reasons, not missing seeds):
//   - the unknown-tool branch: execFuzzSetup asserts every driven name is
//     registered, so the lookup never misses;
//   - the middleware loop body: the fuzz Session registers no tool middleware, so
//     there is nothing to iterate;
//   - the ImageResult / StateResult / TextResult result-type branches: none of the
//     six env-backed sandboxable tools returns those types (read_file only yields
//     an ImageResult for an env "[image:" payload, which DenyEnv never emits), so
//     every success lands on the plain-string formatting path.
func FuzzToolExecution(f *testing.F) {
	reg, env, witnessDir := execFuzzSetup(f)

	// Seeds: a valid-ish read, an empty object, and adversarial shapes that
	// exercise the handler past validation (wrong types, nulls, oversized
	// numbers, lone surrogate, non-object roots).
	seeds := []struct {
		tool int
		args string
	}{
		{0, `{"file_path":"a.txt"}`},
		{0, `{"file_path":"a.txt","offset":1,"limit":2}`},
		{1, `{"file_path":"b.txt","content":"hello"}`},
		{2, `{"file_path":"c.txt","edits":[{"old_string":"x","new_string":"y"}]}`},
		{2, `{"file_path":"c.txt","edits":[{"old_string":"x","new_string":"y","replace_all":true}]}`},
		{3, `{"pattern":"*.go"}`},
		{4, `{"pattern":"x","path":".","output_mode":"count"}`},
		{5, `{"path":"."}`},
		{0, `{}`},
		{0, `{"file_path":123}`},
		{0, `{"file_path":null,"limit":1e308}`},
		{1, `{"file_path":["a"],"content":{"k":"v"}}`},
		{4, `{"pattern":"a","output_mode":"files_with_matches"}`},
		{0, `not json`},
		{3, `{"pattern":"\ud800"}`},
		// Empty/`null` args leave the decoded map nil, exercising the nil→{} guard;
		// the empty-args case also drives the empty-callID → shortHash branch below.
		{0, ``},
		{0, `null`},
		// Paths whose DenyEnv draw lands on the failure modulus (read h%5==0,
		// edit h%3==0): these drive ExecuteCall's handler-error formatting path,
		// which the success-returning seeds above never reach.
		{0, `{"file_path":"r0.txt"}`},
		{2, `{"file_path":"e2.txt","edits":[{"old_string":"x","new_string":"y"}]}`},
	}
	for _, s := range seeds {
		f.Add(s.tool, []byte(s.args))
	}

	f.Fuzz(func(t *testing.T, toolIdx int, argsBytes []byte) {
		name := sandboxableExecTools[((toolIdx%len(sandboxableExecTools))+len(sandboxableExecTools))%len(sandboxableExecTools)]

		// An empty argument blob carries no call ID, exercising ExecuteCall's
		// "synthesize a callID from a hash of the arguments" branch; a non-empty
		// blob carries a fixed ID so the common path is the labeled one.
		callID := "fuzz-call"
		if len(argsBytes) == 0 {
			callID = ""
		}
		res := reg.ExecuteCall(context.Background(), env, llm.ToolCallData{
			ID:        callID,
			Name:      name,
			Arguments: argsBytes,
			Type:      "function",
		})

		// The result must always be a structured ExecResult, never partial garbage.
		if res.ToolName != name {
			t.Fatalf("ExecuteCall(%s): result ToolName = %q, want %q", name, res.ToolName, name)
		}
		if res.CallID == "" {
			t.Fatalf("ExecuteCall(%s): result has empty CallID", name)
		}

		// Containment: no call may write to the real witness directory. The deny
		// env routes every FS op to a pure, in-memory result, so this stays empty;
		// a non-empty witness means a handler escaped the sandbox.
		entries, err := os.ReadDir(witnessDir)
		if err != nil {
			t.Fatalf("read witness dir: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("ExecuteCall(%s, %q) wrote to the real filesystem: witness dir has %d entries", name, argsBytes, len(entries))
		}
	})
}

// execFuzzSetup stands up a real Session so registerCoreTools wires the full
// tool set, then returns its registry, a DenyEnv pointed at a real (witness)
// working directory, and that directory's path. The session is built once per
// fuzz run and closed when it ends; the registry and deny env are immutable
// across the run (ExecuteCall is read-only on the registry and the deny env is
// pure), so reusing them across iterations is race-free.
func execFuzzSetup(f *testing.F) (*tool.Registry, *agenttest.DenyEnv, string) {
	f.Helper()

	witnessDir := f.TempDir()
	c := llm.NewClient()
	c.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}})

	env := &agenttest.DenyEnv{WorkDir: witnessDir}
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5"), env, SessionConfig{})
	if err != nil {
		f.Fatalf("NewSession: %v", err)
	}
	f.Cleanup(sess.Close)

	// Confirm every sandboxable tool is actually registered with an executor, so
	// the target cannot silently stop exercising a handler if a tool is renamed.
	for _, name := range sandboxableExecTools {
		rt := sess.reg.Get(name)
		if rt == nil || rt.Exec == nil {
			f.Fatalf("sandboxable tool %q is not registered with an executor", name)
		}
	}
	return sess.reg, env, witnessDir
}
