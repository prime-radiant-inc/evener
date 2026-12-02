package acpbridge

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
)

func openStore(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir, "thread", "pi", "/work")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func TestCrashBoundaryKeepsOneSendAndProjectsInterruption(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	if other, err := Open(dir, "thread", "pi", "/work"); err == nil {
		other.Close()
		t.Fatal("second owner acquired thread")
	}
	if err := s.SetVendorID("external-42"); err != nil {
		t.Fatal(err)
	}
	meta, err := schema.LoadSessionMeta(dir, "thread")
	if err != nil || meta.ProfileID != "pi" || meta.EnvInfo.WorkingDir != "/work" {
		t.Fatalf("meta: %+v %v", meta, err)
	}
	id := s.BootGeneration()
	r, send, err := s.Begin("m1", "hello", []byte("same"))
	if err != nil || !send || r.Status != "dispatching" {
		t.Fatalf("first admission: %+v %v %v", r, send, err)
	}
	if _, send, err := s.Begin("m2", "second", nil); !errors.Is(err, ErrBusy) || send {
		t.Fatalf("competing admission: %v %v", send, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, dir)
	if s.VendorID() != "external-42" || id == s.BootGeneration() {
		t.Fatal("owner identity did not survive replacement")
	}
	got, send, err := s.Begin("m1", "hello", []byte("same"))
	if err != nil || send || got.TurnID != r.TurnID || got.Status != "uncertain" {
		t.Fatalf("redelivery: %+v %v %v", got, send, err)
	}
	if rec, ok := s.Lookup("m1"); !ok || rec != got {
		t.Fatalf("lookup: %+v %v", rec, ok)
	}
	for _, args := range [][2]string{{"changed", "same"}, {"hello", "changed"}} {
		if _, send, err := s.Begin("m1", args[0], []byte(args[1])); !errors.Is(err, ErrConflict) || send {
			t.Fatalf("conflicting mutation: %v %v", send, err)
		}
	}
	win := indexed(t, s)
	if len(win.Candidates) != 1 || win.Candidates[0].Turn.Status != appwire.TurnStatusInterrupted || win.Candidates[0].Item.Text != "hello" {
		t.Fatalf("history: %+v", win.Candidates)
	}
}

func indexed(t *testing.T, s *Store) transcriptindex.Window {
	t.Helper()
	x, err := transcriptindex.Open(s.TranscriptPath(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()
	win, err := x.Latest(40)
	if err != nil {
		t.Fatal(err)
	}
	return win
}

func TestHistoryToolResultAndFinalReplyReachNativeIndex(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	var records []transcript.Record
	var published []int64
	s.SetHistoryHooks(func(r transcript.Record) { records = append(records, r) }, func(n int64, _ *appwire.ConversationProvenanceState) { published = append(published, n) })
	r, send, err := s.Begin("m1", "inspect", nil)
	if err != nil || !send {
		t.Fatalf("begin: %v %v", send, err)
	}
	start := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "vendor-call", Name: "vendor-tool"}}}}
	for _, turn := range []schema.Turn{schema.NewTurn(schema.TurnAssistant, start), schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("vendor-call", "vendor-tool", "observed output", false)), schema.NewTurn(schema.TurnAssistant, llm.Assistant("final text"))} {
		if err := s.Append(r.TurnID, turn); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Finish(r.TurnID, "completed", "end_turn"); err != nil {
		t.Fatal(err)
	}
	if len(records) != 5 || len(published) != 6 || published[5] != s.RecordedLength() {
		t.Fatalf("records=%d published=%v", len(records), published)
	}
	for i, rec := range records {
		if !rec.Recorded || rec.Turn.TurnID != r.TurnID || rec.Offset+rec.Length != published[i+1] {
			t.Fatalf("record %d: %+v", i, rec)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, dir)
	if rec, ok := s.Lookup("m1"); !ok || rec.Status != "completed" || rec.Reason != "end_turn" {
		t.Fatalf("receipt: %+v %v", rec, ok)
	}
	var user, assistant, tool bool
	for _, c := range indexed(t, s).Candidates {
		if c.TurnID != r.TurnID || c.Turn.Status != appwire.TurnStatusCompleted {
			t.Fatalf("turn: %+v", c.Turn)
		}
		user = user || c.Item.Text == "inspect"
		assistant = assistant || c.Item.Text == "final text"
		tool = tool || c.Item.CallID == "vendor-call" && c.Item.ToolName == "vendor-tool" && c.Item.Output == "observed output" && !c.Item.InFlight
	}
	if !user || !assistant || !tool {
		t.Fatalf("projection missing user=%v assistant=%v tool=%v", user, assistant, tool)
	}
	if err := s.Append(r.TurnID, schema.NewTurn(schema.TurnAssistant, llm.Assistant("late"))); err == nil {
		t.Fatal("accepted late update")
	}
}

func TestConcurrentRedeliveryClaimsDispatchOnlyOnce(t *testing.T) {
	s := openStore(t, t.TempDir())
	const n = 8
	results := make(chan bool, n)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			_, send, err := s.Begin("m", "x", nil)
			if err != nil {
				t.Error(err)
			}
			results <- send
		})
	}
	wg.Wait()
	close(results)
	var count int
	for send := range results {
		if send {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("dispatch claims: %d", count)
	}
}

func TestAdmittedButUnwrittenInputRecoversWithoutDispatch(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	// Close the real native writer while the owner still holds its OS lock.
	if err := s.writer.Close(); err != nil {
		t.Fatal(err)
	}
	if _, send, err := s.Begin("m", "keep this", nil); err == nil || send {
		t.Fatalf("unrecorded user handed off: %v %v", send, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, dir)
	r, send, err := s.Begin("m", "keep this", nil)
	if err != nil || send || r.Status != "interrupted" {
		t.Fatalf("redelivery: %+v %v %v", r, send, err)
	}
	win := indexed(t, s)
	if len(win.Candidates) != 1 || win.Candidates[0].Item.Text != "keep this" {
		t.Fatalf("unwritten input lost: %+v", win.Candidates)
	}
}

func TestDeadOwnerReconcilesPublishedEntryOnlyOnce(t *testing.T) {
	const cutEnv = "EVENER_TEST_ACP_EXIT_ENTRY"
	const dirEnv = "EVENER_TEST_ACP_STORE_DIR"
	if at := os.Getenv(cutEnv); at != "" {
		s := openStore(t, os.Getenv(dirEnv))
		var kind schema.TurnKind
		s.SetHistoryHooks(func(r transcript.Record) { kind = r.Turn.Kind }, func(_ int64, _ *appwire.ConversationProvenanceState) {
			if string(kind) == at {
				os.Exit(77)
			}
		})
		r, _, err := s.Begin("m", "user", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Finish(r.TurnID, "completed", "end_turn"); err != nil {
			t.Fatal(err)
		}
		t.Fatal("owner failed to exit at requested boundary")
	}
	for _, tc := range []struct {
		kind   schema.TurnKind
		status ReceiptStatus
	}{{schema.TurnUserInput, "interrupted"}, {schema.TurnCompletion, "completed"}} {
		t.Run(string(tc.kind), func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDeadOwnerReconcilesPublishedEntryOnlyOnce$")
			cmd.Env = append(os.Environ(), cutEnv+"="+string(tc.kind), dirEnv+"="+dir)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 77 {
				t.Fatalf("process exit: %s %v", out, err)
			}
			s := openStore(t, dir)
			r, send, err := s.Begin("m", "user", nil)
			if err != nil || send || r.Status != tc.status {
				t.Fatalf("recovered: %+v %v %v", r, send, err)
			}
			b, err := os.ReadFile(s.TranscriptPath())
			if err != nil {
				t.Fatal(err)
			}
			if lines := bytes.Count(b, []byte{'\n'}); lines != 3 {
				t.Fatalf("transcript lines: %d (want header, user, stop)", lines)
			}
		})
	}
}

func TestNativeSessionFilesNeverClaimed(t *testing.T) {
	dir := t.TempDir()
	if err := schema.SaveSessionMeta(dir, schema.SessionMeta{ID: "thread", ProfileID: "native"}); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(dir, "thread", "pi", "/work"); err == nil {
		s.Close()
		t.Fatal("claimed native conversation")
	}
	if _, err := os.Stat(filepath.Join(schema.SessionWorkDir(dir, "thread"), "acp.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("created foreign identity: %v", err)
	}
}

func TestProfileForSessionDistinguishesAbsentFromDamagedOwner(t *testing.T) {
	dir := t.TempDir()
	profile, err := ProfileForSession(dir, schema.SessionMeta{ID: "thread"})
	if err != nil || profile != "" {
		t.Fatalf("absent: %q %v", profile, err)
	}
	native := schema.SessionMeta{ID: "native", ProfileID: "pi"}
	if err := schema.SaveSessionMeta(dir, native); err != nil {
		t.Fatal(err)
	}
	if profile, err := ProfileForSession(dir, native); profile != "" || err != nil {
		t.Fatalf("native with same profile: %q %v", profile, err)
	}
	s := openStore(t, dir)
	if _, _, err := s.Begin("m", "hello", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	meta, err := schema.LoadSessionMeta(dir, "thread")
	if err != nil {
		t.Fatal(err)
	}
	profile, err = ProfileForSession(dir, meta)
	if err != nil || profile != "pi" {
		t.Fatalf("owned: %q %v", profile, err)
	}
	meta.ACPHarness = "other"
	if err := schema.SaveSessionMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	if _, err := ProfileForSession(dir, meta); err == nil {
		t.Fatal("accepted conflicting harness")
	}
	meta.ACPHarness = "pi"
	meta.ProfileID = "native"
	if err := schema.SaveSessionMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	if _, err := ProfileForSession(dir, meta); err == nil {
		t.Fatal("accepted conflicting metadata")
	}
	meta.ProfileID = "pi"
	if err := schema.SaveSessionMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(schema.SessionWorkDir(dir, "thread"), "acp.json")
	bytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, damage := range []func(*journal){func(j *journal) { j.ThreadID = "other" }, func(j *journal) { j.Receipts["m"] = nil }, func(j *journal) { j.Receipts["m"].Status = "unknown" }, func(j *journal) { j.Active = "" }} {
		var j journal
		if err := json.Unmarshal(bytes, &j); err != nil {
			t.Fatal(err)
		}
		damage(&j)
		b, err := json.Marshal(j)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ProfileForSession(dir, meta); err == nil {
			t.Fatal("damaged owner classified as usable")
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if profile, err := ProfileForSession(dir, meta); profile != "pi" || err == nil {
		t.Fatalf("partial foreign restore: profile=%q err=%v", profile, err)
	}
	if store, err := Open(dir, "thread", "pi", "/work"); err == nil {
		_ = store.Close()
		t.Fatal("reopened archive without its vendor receipts")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing journal replaced: %v", err)
	}
}

func TestInterruptRedeliveryNeverTargetsLaterPrompt(t *testing.T) {
	for _, crash := range []bool{false, true} {
		t.Run(map[bool]string{false: "observed", true: "uncertain"}[crash], func(t *testing.T) {
			dir := t.TempDir()
			s := openStore(t, dir)
			r, _, err := s.Begin("first", "first", nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, send, err := s.Interrupt("first", r.TurnID); !errors.Is(err, ErrConflict) || send {
				t.Fatalf("start ID allowed stop: %v %v", send, err)
			}
			for _, wrong := range []string{"", "other"} {
				if _, send, err := s.Interrupt("stop", wrong); !errors.Is(err, ErrConflict) || send {
					t.Fatalf("wrong turn allowed stop: %v %v", send, err)
				}
			}
			cancel, send, err := s.Interrupt("stop", r.TurnID)
			if err != nil || !send || cancel.TurnID != r.TurnID || cancel.Status != "dispatching" {
				t.Fatalf("initial stop: %+v %v %v", cancel, send, err)
			}
			if _, send, err := s.Begin("stop", "first", nil); !errors.Is(err, ErrConflict) || send {
				t.Fatalf("stop ID allowed start: %v %v", send, err)
			}
			var want ReceiptStatus = "uncertain"
			if !crash {
				if err := s.Finish(r.TurnID, "interrupted", "cancelled"); err != nil {
					t.Fatal(err)
				}
				want = "completed"
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s = openStore(t, dir)
			got, ok := s.Lookup("stop")
			if !ok || got.TurnID != r.TurnID || got.Status != want || got.Method != appwire.MethodTurnInterrupt {
				t.Fatalf("stored stop: %+v %v", got, ok)
			}
			if _, send, err := s.Interrupt("fresh", ""); !errors.Is(err, ErrConflict) || send {
				t.Fatalf("idle stop: %v %v", send, err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s = openStore(t, dir)
			if _, ok := s.Lookup("fresh"); ok {
				t.Fatal("rejected stop has an acceptance receipt")
			}
			second, _, err := s.Begin("second", "second", nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, target := range []string{"", second.TurnID} {
				if replay, send, err := s.Interrupt("stop", target); err != nil || send || replay != got {
					t.Fatalf("retargeted stop: %+v %v %v", replay, send, err)
				}
			}
			if replay, send, err := s.Interrupt("fresh", second.TurnID); !errors.Is(err, ErrConflict) || send {
				t.Fatalf("retargeted idle stop: %+v %v %v", replay, send, err)
			}
			if win := indexed(t, s); len(win.Candidates) != 2 {
				t.Fatalf("stop introduced history item: %+v", win.Candidates)
			}
		})
	}
}

// sessionProgress is the durable view the hub's rail reads to tell a thread
// that has answered from one that has never been given a prompt.
func sessionProgress(t *testing.T, dir string) schema.SessionMeta {
	t.Helper()
	meta, err := schema.LoadSessionMeta(dir, "thread")
	if err != nil {
		t.Fatal(err)
	}
	return meta
}

func assertProgress(t *testing.T, dir string, accepted, responses int) schema.SessionMeta {
	t.Helper()
	meta := sessionProgress(t, dir)
	if meta.AcceptedInputTurns != accepted || meta.TurnCount != responses {
		t.Fatalf("progress = accepted:%d responses:%d, want accepted:%d responses:%d",
			meta.AcceptedInputTurns, meta.TurnCount, accepted, responses)
	}
	return meta
}

// admitTurn admits one fresh prompt and returns its receipt.
func admitTurn(t *testing.T, s *Store, mutation, text string) Receipt {
	t.Helper()
	r, send, err := s.Begin(mutation, text, []byte("same"))
	if err != nil || !send {
		t.Fatalf("begin %s: %v %v", mutation, send, err)
	}
	return r
}

// completeTurn admits one prompt, records one response, and settles it.
func completeTurn(t *testing.T, s *Store, mutation, text string) {
	t.Helper()
	r := admitTurn(t, s, mutation, text)
	if err := s.Append(r.TurnID, schema.NewTurn(schema.TurnAssistant, llm.Assistant("hi"))); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(r.TurnID, "completed", "end_turn"); err != nil {
		t.Fatal(err)
	}
}

// failProgressWrites makes session-metadata publication fail until the test
// restores schema.SetSessionTurnProgress itself.
func failProgressWrites(t *testing.T) {
	t.Helper()
	setTurnProgress = func(string, string, int, int) error { return errors.New("metadata write failed") }
	t.Cleanup(func() { setTurnProgress = schema.SetSessionTurnProgress })
}

func TestSessionProgressStartsIdleBeforeAnyPrompt(t *testing.T) {
	dir := t.TempDir()
	openStore(t, dir)
	assertProgress(t, dir, 0, 0)
}

func TestFirstPromptPublishesTurnProgress(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	// Another metadata writer's fields must survive every progress write.
	meta := sessionProgress(t, dir)
	meta.Name = "Named by the hub"
	if err := schema.SaveSessionMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	r := admitTurn(t, s, "m1", "hello")
	assertProgress(t, dir, 1, 0)
	for _, text := range []string{"hi", "and more"} {
		if err := s.Append(r.TurnID, schema.NewTurn(schema.TurnAssistant, llm.Assistant(text))); err != nil {
			t.Fatal(err)
		}
	}
	// Each assistant record is one observed model response.
	assertProgress(t, dir, 1, 2)
	if err := s.Finish(r.TurnID, "completed", "end_turn"); err != nil {
		t.Fatal(err)
	}
	meta = assertProgress(t, dir, 1, 2)
	if meta.Name != "Named by the hub" || meta.ACPHarness != "pi" || meta.ProfileID != "pi" {
		t.Fatalf("progress write clobbered other metadata: %+v", meta)
	}
}

func TestRedeliveredMutationDoesNotDoubleCountProgress(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	completeTurn(t, s, "m1", "hello")
	for range 3 {
		if _, send, err := s.Begin("m1", "hello", []byte("same")); err != nil || send {
			t.Fatalf("redelivery: %v %v", send, err)
		}
	}
	assertProgress(t, dir, 1, 1)
	// A replacement owner recovers the same turn from the transcript; replaying
	// the mutation against it must still count the turn once.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, dir)
	if _, send, err := s.Begin("m1", "hello", []byte("same")); err != nil || send {
		t.Fatalf("redelivery after restart: %v %v", send, err)
	}
	assertProgress(t, dir, 1, 1)
}

func TestSettlementRepublishesProgressAfterAFailedWrite(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	r := admitTurn(t, s, "m1", "hello")
	failProgressWrites(t)
	if err := s.Append(r.TurnID, schema.NewTurn(schema.TurnAssistant, llm.Assistant("hi"))); err != nil {
		t.Fatal(err)
	}
	assertProgress(t, dir, 1, 0)
	setTurnProgress = schema.SetSessionTurnProgress
	if err := s.Finish(r.TurnID, "completed", "end_turn"); err != nil {
		t.Fatal(err)
	}
	assertProgress(t, dir, 1, 1)
}

func TestOwnerStillOpensWhenProgressPublicationFails(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	r := admitTurn(t, s, "m1", "hello")
	if err := s.Finish(r.TurnID, "completed", "end_turn"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	meta := sessionProgress(t, dir)
	meta.AcceptedInputTurns, meta.TurnCount = 0, 0
	if err := schema.SaveSessionMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	failProgressWrites(t)
	// A cosmetic counter must never keep a saved thread from being prompted.
	s = openStore(t, dir)
	next, send, err := s.Begin("m2", "again", nil)
	if err != nil || !send {
		t.Fatalf("begin after failed publication: %v %v", send, err)
	}
	setTurnProgress = schema.SetSessionTurnProgress
	if err := s.Append(next.TurnID, schema.NewTurn(schema.TurnAssistant, llm.Assistant("hi"))); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(next.TurnID, "completed", "end_turn"); err != nil {
		t.Fatal(err)
	}
	assertProgress(t, dir, 2, 1)
}

func TestSessionProgressRecoversFromTranscriptAfterRestart(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	completeTurn(t, s, "m1", "hello")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// A metadata file written without the counters, by an older owner or a
	// writer that only rewrote its own fields, must not erase a thread's history.
	meta := sessionProgress(t, dir)
	meta.AcceptedInputTurns, meta.TurnCount = 0, 0
	if err := schema.SaveSessionMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	openStore(t, dir)
	assertProgress(t, dir, 1, 1)
}
