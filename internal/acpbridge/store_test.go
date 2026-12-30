package acpbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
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
	if len(win.Candidates) != 2 || win.Candidates[0].Turn.Status != appwire.TurnStatusInterrupted || win.Candidates[0].Item.Text != "hello" {
		t.Fatalf("history: %+v", win.Candidates)
	}
	// The uncertain settle recorded its explanation: the second candidate is
	// the row a reloaded transcript renders for the unconfirmed outcome.
	if item := win.Candidates[1].Item; item.Type != "systemMessage" || item.EventKind != appwire.ThreadItemEventKindTurnUncertain || item.Text == "" {
		t.Fatalf("uncertain explanation row: %+v", item)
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
	if win := indexed(t, s); len(win.Candidates) != 0 {
		t.Fatalf("user already reflected: %+v", win.Candidates)
	}
	meta, err := schema.LoadSessionMeta(dir, "thread")
	if err != nil {
		t.Fatal(err)
	}
	status := func(want appwire.MutationProjectionState) appwire.MutationReceipt {
		t.Helper()
		rows, err := ReadMutationStatus(dir, meta, []string{"m"})
		if err != nil || len(rows) != 1 || rows[0].ClientMutationID != "m" || rows[0].ProjectionState != want {
			t.Fatalf("cold receipt: %+v, %v; want %s", rows, err, want)
		}
		return rows[0]
	}
	pending := status(appwire.MutationProjectionPending)
	s = openStore(t, dir)
	r, send, err := s.Begin("m", "keep this", nil)
	if err != nil || send || r.Status != "interrupted" || r.TurnID != pending.TurnID {
		t.Fatalf("redelivery: %+v %v %v", r, send, err)
	}
	if got := status(appwire.MutationProjectionReflected); got.TurnID != pending.TurnID {
		t.Fatalf("recovery replaced turn: %+v", got)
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
			wantItems := 2
			if crash {
				// The crash-recovered settle recorded its explanation, so the
				// unconfirmed turn adds the row that says why.
				wantItems = 3
			}
			if win := indexed(t, s); len(win.Candidates) != wantItems {
				t.Fatalf("stop introduced history item: %+v", win.Candidates)
			}
		})
	}
}

func TestSettledTurnAdvancesIndexedMetadata(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	atBirth, err := schema.LoadSessionMeta(dir, "thread")
	if err != nil {
		t.Fatal(err)
	}
	r, send, err := s.Begin("m1", "hello", nil)
	if err != nil || !send {
		t.Fatalf("begin: %v %v", send, err)
	}
	// The first durably recorded prompt is the session's title fallback:
	// the journal holds it the moment Begin admits the turn, so the rail and
	// archive lists can name the thread before anything settles.
	if meta, err := schema.LoadSessionMeta(dir, "thread"); err != nil || meta.OriginalPrompt != "hello" {
		t.Fatalf("first prompt as title fallback: %q %v", meta.OriginalPrompt, err)
	}
	if err := s.Append(r.TurnID, schema.NewTurn(schema.TurnAssistant, llm.Assistant("final text"))); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(r.TurnID, StatusCompleted, "end_turn"); err != nil {
		t.Fatal(err)
	}
	meta, err := schema.LoadSessionMeta(dir, "thread")
	if err != nil {
		t.Fatal(err)
	}
	if meta.TurnCount != 1 || meta.AcceptedInputTurns != 1 || !meta.UpdatedAt.After(atBirth.UpdatedAt) {
		t.Fatalf("indexed metadata after first turn: count=%d inputs=%d updated=%v (birth %v)", meta.TurnCount, meta.AcceptedInputTurns, meta.UpdatedAt, atBirth.UpdatedAt)
	}
	if meta.CreatedAt != atBirth.CreatedAt || meta.ProfileID != atBirth.ProfileID || meta.EnvInfo.WorkingDir != atBirth.EnvInfo.WorkingDir {
		t.Fatalf("settlement rewrote identity: %+v", meta)
	}

	// A turn whose owner vanished settles on reopen; that recovery advances
	// the index the same way, so a crashed first turn is never "Not started".
	if _, send, err = s.Begin("m2", "second", nil); err != nil || !send {
		t.Fatalf("begin second: %v %v", send, err)
	}
	settledAt := meta.UpdatedAt
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// The reopen itself settles the active receipt; its cleanup holds the
	// livelock until the test ends.
	openStore(t, dir)
	meta, err = schema.LoadSessionMeta(dir, "thread")
	if err != nil {
		t.Fatal(err)
	}
	if meta.TurnCount != 2 || meta.AcceptedInputTurns != 2 || !meta.UpdatedAt.After(settledAt) {
		t.Fatalf("indexed metadata after recovery: count=%d inputs=%d updated=%v (settled %v)", meta.TurnCount, meta.AcceptedInputTurns, meta.UpdatedAt, settledAt)
	}
	// The first prompt stays the title: later turns never redefine the task.
	if meta.OriginalPrompt != "hello" {
		t.Fatalf("title fallback redefined by a later turn: %q", meta.OriginalPrompt)
	}
}

func TestCompletedTurnSurvivesIndexWriteFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	s := openStore(t, dir)
	r, send, err := s.Begin("m1", "hello", nil)
	if err != nil || !send {
		t.Fatalf("begin: %v %v", send, err)
	}
	if err := s.Append(r.TurnID, schema.NewTurn(schema.TurnAssistant, llm.Assistant("final text"))); err != nil {
		t.Fatal(err)
	}
	// The meta file lives beside the session directory, so a read-only
	// sessions directory blocks only the index advance, not the journal or
	// transcript writes the settlement itself needs.
	if err := os.Chmod(schema.SessionsDir(dir), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(schema.SessionsDir(dir), 0o700) })
	if err := s.Finish(r.TurnID, StatusCompleted, "end_turn"); err != nil {
		t.Fatalf("completed turn reported failure because the index could not advance: %v", err)
	}
}

func TestOpenWaitsForPublicationBeforeTakingOwnership(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir, replacement := t.TempDir(), t.TempDir()
		seed := openStore(t, replacement)
		if err := seed.SetVendorID("current"); err != nil {
			t.Fatal(err)
		}
		if err := seed.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(schema.SessionsDir(dir), 0o700); err != nil {
			t.Fatal(err)
		}
		publish, err := schema.TryPublishTranscript(dir, "thread")
		if err != nil {
			t.Fatal(err)
		}
		defer publish()
		unlock, applied, err := schema.AcquireSessionLivelock(dir, "thread")
		if err != nil || !applied {
			t.Fatalf("publisher livelock: applied=%t err=%v", applied, err)
		}
		unlock = sync.OnceFunc(unlock)
		defer unlock()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var store *Store
		done := make(chan error, 1)
		go func() {
			var err error
			store, err = Open(dir, "thread", "pi", "/work", WithAdmissionContext(ctx))
			done <- err
		}()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("Open returned during publication: %v", err)
		default:
		}
		if err := os.Rename(schema.SessionsDir(dir), filepath.Join(dir, "old")); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(schema.SessionsDir(replacement), schema.SessionsDir(dir)); err != nil {
			t.Fatal(err)
		}
		unlock()
		publish()
		if err := testwait.Receive(t, "ACP admission", done); err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		cancel()
		synctest.Wait()
		if got := store.VendorID(); got != "current" {
			t.Fatalf("resumed vendor ID: %q", got)
		}
		if held, _, err := schema.SessionLivelockHeld(dir, "thread"); err != nil || !held {
			t.Fatalf("current livelock: held=%t err=%v", held, err)
		}
		if release, err := schema.TryPublishTranscript(dir, "thread"); err == nil {
			release()
			t.Fatal("publication entered while the store was open")
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		assertPublishable(t, dir, "thread")
	})
}

func assertPublishable(t *testing.T, dir, id string) {
	t.Helper()
	release, err := schema.TryPublishTranscript(dir, id)
	if err != nil {
		t.Fatalf("publication after releasing %q: %v", id, err)
	}
	release()
}

// A resumed worker mints the session livelock before opening the archive.
// A refusal must name the session and keep contention inspectable.
func TestOpenNamesSessionWhoseLivelockIsHeld(t *testing.T) {
	dir := t.TempDir()
	release, applied, err := schema.AcquireSessionLivelock(dir, "contended-thread")
	if err != nil || !applied {
		t.Fatalf("take livelock: applied=%t err=%v", applied, err)
	}
	defer release()
	_, err = Open(dir, "contended-thread", "pi", "/work")
	if err == nil {
		t.Fatal("open succeeded while the session livelock was held elsewhere")
	}
	if !strings.Contains(err.Error(), "contended-thread") {
		t.Fatalf("refusal does not name the contended session: %v", err)
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("refusal hides the underlying lock contention: %v", err)
	}
	assertPublishable(t, dir, "contended-thread")
}

func TestOpenRefusesTombstonedSessionWithoutCreatingArtifacts(t *testing.T) {
	dir := t.TempDir()
	id := "tombstoned-thread"
	if err := os.MkdirAll(schema.SessionsDir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := schema.TombstoneSessionMeta(dir, id, nil); err != nil {
		t.Fatalf("tombstone session: %v", err)
	}
	if _, err := Open(dir, id, "pi", "/work"); !errors.Is(err, schema.ErrSessionDeleted) {
		t.Fatalf("Open of tombstoned session = %v, want ErrSessionDeleted", err)
	}
	sessionDir, err := schema.SessionDir(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sessionDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Open recreated tombstoned session dir: %v", err)
	}
	// The refused Open must not leave the session's ownership lock held.
	if _, err := Open(dir, id, "pi", "/work"); !errors.Is(err, schema.ErrSessionDeleted) {
		t.Fatalf("second Open of tombstoned session = %v, want ErrSessionDeleted", err)
	}
	assertPublishable(t, dir, id)
}
