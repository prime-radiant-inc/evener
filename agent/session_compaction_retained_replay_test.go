package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

func seedRetainedFold(t *testing.T, s *Session, prefix string) {
	t.Helper()
	if err := s.Rename("Retained fold fixture"); err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		turn := schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("%s-%d", prefix, i)))
		s.recordTurn(turn, turn)
	}
}

func TestCompactionRetainedNoteOrder(t *testing.T) {
	t.Parallel()
	s := newScriptedSummaryCompactSession(t, "review-note-order", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nopaque-review-summary\n[END SUMMARY]")}
	}, withStateDir(t.TempDir()))
	seedRetainedFold(t, s, "opaque-input")
	s.setPinnedNote("opaque-note-527")
	if err := s.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	live := currentHistory(t, s)
	if retainedNoteCount(live) != 1 {
		t.Fatal("note not retained live")
	}
	entries := transcripttest.ReadPersistedEntries(t, s.stateDir, s.id)
	resumed := ResumeHistory(entries)
	if !reflect.DeepEqual(retainedTailTexts(resumed), retainedTailTexts(live)) {
		t.Fatalf("fold order changed: live=%q resumed=%q", retainedTailTexts(live), retainedTailTexts(resumed))
	}
}

func TestCompactionRetainedRestoreThenFoldKeepsNote(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	summarize := func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nopaque-review-summary\n[END SUMMARY]")}
	}
	s := newScriptedSummaryCompactSession(t, "review-note-repeat", summarize, withStateDir(dir))
	seedRetainedFold(t, s, "opaque-input")
	s.setPinnedNote("opaque-note-527")
	if err := s.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	id := s.ID()
	s.Close()
	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	restored.client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nopaque-review-restored-summary\n[END SUMMARY]")}
	}})
	// Keep the restored six-turn suffix while a real fold replaces its marker.
	restored.contextMgr.PreserveRecentTurns = len(currentHistory(t, restored)) - 1
	markerCount := func() int {
		n := 0
		for _, e := range transcripttest.ReadPersistedEntries(t, dir, id) {
			if e.Turn.Kind == schema.TurnCheckpoint || e.Turn.Kind == schema.TurnSummary {
				n++
			}
		}
		return n
	}
	markersBefore := markerCount()
	before := currentHistory(t, restored)
	if retainedNoteCount(before) != 1 {
		t.Fatal("note missing before refold")
	}
	if err := restored.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if markerCount() <= markersBefore {
		t.Fatal("second fold wrote no new marker")
	}
	live := currentHistory(t, restored)
	if retainedNoteCount(live) != 1 {
		t.Fatalf("scenario did not retain note live: %q", retainedTailTexts(live))
	}
	entries := transcripttest.ReadPersistedEntries(t, dir, id)
	resumed := ResumeHistory(entries)
	if retainedNoteCount(resumed) != 1 {
		t.Fatalf("retained note lost after restore and refold: live=%q resumed=%q", retainedTailTexts(live), retainedTailTexts(resumed))
	}
}

func retainedTailTexts(turns []schema.Turn) []string {
	var out []string
	for _, turn := range turns {
		if turn.Kind != schema.TurnSummary && turn.Kind != schema.TurnCheckpoint {
			out = append(out, turn.Message.Text())
		}
	}
	return out
}

func TestCompactionRetainedSnapshotPrivateIdentity(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newScriptedSummaryCompactSession(t, "review-private-snapshot", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nopaque-summary\n[END SUMMARY]")}
	}, withStateDir(dir))
	seedRetainedFold(t, s, "opaque-padding")
	call := llm.ToolCallData{ID: "opaque-call-551", Name: "read_transcript", Arguments: []byte(`{"transcript_ref":"opaque-ref-551"}`)}
	assistant := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}}})
	s.recordTurn(assistant, assistant)
	toolTurn := func(text string) schema.Turn {
		return schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: call.ID, Name: call.Name, Content: text}}}})
	}
	live := toolTurn("opaque-private-551")
	persisted := live
	persisted.Message = toolTurn("opaque-public-551").Message
	persisted.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{{ToolCallID: call.ID, DeliveryID: "opaque-delivery-551"}}
	s.recordTurn(live, persisted)
	entries := transcripttest.ReadPersistedEntries(t, dir, s.id)
	original := len(entries) - 1
	expected := entries[original].Turn
	check := func(sess *Session) {
		t.Helper()
		entries := transcripttest.ReadPersistedEntries(t, dir, sess.ID())
		for _, entry := range entries {
			for _, text := range toolResultContents([]schema.Turn{entry.Turn}) {
				if text == "opaque-private-551" {
					t.Fatal("private live tool evidence persisted")
				}
			}
		}
		resumed := ResumeHistory(entries)
		n := 0
		for _, turn := range resumed {
			for _, text := range toolResultContents([]schema.Turn{turn}) {
				if text != "opaque-public-551" {
					continue
				}
				n++
				if turn.OriginalOrdinal == nil || *turn.OriginalOrdinal != uint64(original) {
					t.Fatalf("wrong original ordinal: %+v", turn.OriginalOrdinal)
				}
				turn.OriginalOrdinal = nil
				if !reflect.DeepEqual(turn, expected) {
					t.Fatalf("persisted identity or metadata changed: got=%+v want=%+v", turn, expected)
				}
			}
		}
		if n != 1 {
			t.Fatalf("restored persisted tool records=%d, want 1", n)
		}
	}
	for range 2 {
		before := conversation.RetainedFrom(transcript.EntriesOf(transcripttest.ReadPersistedEntries(t, dir, s.ID())))
		if err := s.Compact(context.Background()); err != nil {
			t.Fatal(err)
		}
		if conversation.RetainedFrom(transcript.EntriesOf(transcripttest.ReadPersistedEntries(t, dir, s.ID()))) <= before {
			t.Fatal("fold did not write a new final marker")
		}
		check(s)
	}
	id := s.ID()
	s.Close()
	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	restored.client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nopaque-review-restored-summary\n[END SUMMARY]")}
	}})
	check(restored)
	before := conversation.RetainedFrom(transcript.EntriesOf(transcripttest.ReadPersistedEntries(t, dir, id)))
	if err := restored.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if conversation.RetainedFrom(transcript.EntriesOf(transcripttest.ReadPersistedEntries(t, dir, id))) <= before {
		t.Fatal("restored fold did not write a new final marker")
	}
	check(restored)
}

func TestCompactionRetainedNoteOrdering(t *testing.T) {
	dir := t.TempDir()
	calls := 0
	s := newScriptedSummaryCompactSession(t, "review-note-order", func(llm.Request) llm.Response {
		calls++
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nopaque-review-summary\n[END SUMMARY]")}
	}, withStateDir(dir))
	seedRetainedFold(t, s, "opaque-padding")
	s.setPinnedNote("opaque-latest-note-927")
	if err := s.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls == 0 {
		t.Fatal("fold did not run")
	}
	sequence := func(h []schema.Turn) []string {
		var result []string
		for _, turn := range h {
			if turn.Kind == schema.TurnUserInput || turn.Kind == schema.TurnSteering {
				result = append(result, turn.Message.Text())
			}
		}
		return result
	}
	live := currentHistory(t, s)
	noteAt, lastInput := -1, -1
	for i, turn := range live {
		if turn.SteeringKind == events.SteeringKindNoteHandoff {
			noteAt = i
		}
		if turn.Kind == schema.TurnUserInput {
			lastInput = i
		}
	}
	if noteAt <= lastInput || lastInput < 0 {
		t.Fatalf("scenario missing later note: note=%d input=%d", noteAt, lastInput)
	}
	t.Logf("live history has note after retained input, note=%d lastInput=%d", noteAt, lastInput)
	want := sequence(live)
	id := s.ID()
	s.Close()
	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	got := sequence(currentHistory(t, restored))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("restored retained input/steering order changed: got %q want %q", got, want)
	}
	checkRetainedProviderOrder(t, restored, want)
}

func TestCompactionRetainedRepeatedConcurrentNote(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart-between-folds=%v", restart), func(t *testing.T) {
			dir := t.TempDir()
			entered, proceed := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			summarize := func(llm.Request) llm.Response {
				if calls.Add(1) == 1 {
					close(entered)
					<-proceed
				}
				return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nopaque-review-summary\n[END SUMMARY]")}
			}
			s := newScriptedSummaryCompactSession(t, "review-repeat-concurrent-note", summarize, withStateDir(dir))
			seedRetainedFold(t, s, "opaque-padding")
			const note = "opaque-latest-note-928"
			s.setPinnedNote(note)
			done := make(chan error, 1)
			go func() { done <- s.Compact(context.Background()) }()
			<-entered
			correction := schema.NewTurn(schema.TurnUserInput, llm.User("opaque-concurrent-correction"))
			s.recordTurn(correction, correction)
			close(proceed)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			findNote := func(h []schema.Turn) int {
				for i, turn := range h {
					if strings.Contains(turn.Message.Text(), note) {
						return i
					}
				}
				return -1
			}
			live := currentHistory(t, s)
			noteAt := findNote(live)
			correctionAt := indexOfTurnText(live, "opaque-concurrent-correction")
			if noteAt < 0 || correctionAt <= noteAt {
				t.Fatalf("missing live sequence: note=%d correction=%d", noteAt, correctionAt)
			}
			t.Logf("first real fold kept note=%d before concurrent correction=%d", noteAt, correctionAt)
			data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(s.stateDir, s.id), "")
			if err != nil {
				t.Fatal(err)
			}
			originalNote, originalCorrection := -1, -1
			for i, entry := range data.Entries {
				if entry.Turn.OriginalOrdinal != nil {
					continue
				}
				if strings.Contains(entry.Turn.Message.Text(), note) {
					originalNote = i
				}
				if entry.Turn.Message.Text() == "opaque-concurrent-correction" {
					originalCorrection = i
				}
			}
			if originalCorrection < 0 || originalNote <= originalCorrection {
				t.Fatalf("missing reversed durable original order: note=%d correction=%d", originalNote, originalCorrection)
			}
			t.Logf("original durable ordinals reverse that order: note=%d correction=%d", originalNote, originalCorrection)
			if restart {
				id := s.ID()
				s.Close()
				s = restoreQueuePersistTestSession(t, dir, id)
				defer s.Close()
				s.client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: summarize})
				s.contextMgr.PreserveRecentTurns = len(currentHistory(t, s)) - 1
			}
			before := calls.Load()
			markerBefore := conversation.RetainedFrom(transcript.EntriesOf(transcripttest.ReadPersistedEntries(t, dir, s.ID())))
			if err := s.Compact(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !restart && calls.Load() <= before {
				t.Fatal("second real fold did not call summarizer")
			}
			if conversation.RetainedFrom(transcript.EntriesOf(transcripttest.ReadPersistedEntries(t, dir, s.ID()))) <= markerBefore {
				t.Fatal("second real fold wrote no new final marker")
			}
			if findNote(currentHistory(t, s)) < 0 {
				t.Fatal("scenario invalid: second fold dropped note from live history")
			}
			t.Log("second real fold kept note in live history")
			want := retainedTailTexts(currentHistory(t, s))
			id := s.ID()
			s.Close()
			restored := restoreQueuePersistTestSession(t, dir, id)
			defer restored.Close()
			if findNote(currentHistory(t, restored)) < 0 {
				t.Fatal("retained pinned-note handoff disappeared after second fold and restore")
			}
			if got := retainedTailTexts(currentHistory(t, restored)); !reflect.DeepEqual(got, want) {
				t.Fatalf("repeated fold changed published order: got %q want %q", got, want)
			}
			checkRetainedProviderOrder(t, restored, want)
		})
	}
}

func checkRetainedProviderOrder(t *testing.T, s *Session, want []string) {
	t.Helper()
	calls := 0
	s.profile = withTestSessionNamer(s.client, s.profile)
	s.client.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		calls++
		var got []string
		for _, message := range req.Messages {
			for _, part := range message.Content {
				if part.Kind != llm.ContentText {
					continue
				}
				if slices.Contains(want, part.Text) {
					got = append(got, part.Text)
				}
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("actual provider reordered or duplicated retained history: got %q want %q", got, want)
		}
		call := communicateCall("retained-order", "opaque-result-928")
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}}}}
	}))
	if _, err := s.ProcessInput(context.Background(), "opaque-after-restore-928", nil); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("actual provider calls=%d, want 1", calls)
	}
}

// foldTailFaultFS counts Sync calls on the transcript file once armed and
// fails exactly the Nth, one-shot. A fold commits its transcript entries with one write and
// one fsync, so the first sync after arming is the whole commit's.
type foldTailFaultFS struct {
	afero.Fs
	mu         sync.Mutex
	failOnNth  int // 0 disarms
	syncsSince int
}

type foldTailFaultFile struct {
	afero.File
	fs *foldTailFaultFS
}

func (fs *foldTailFaultFS) OpenFile(name string, flag int, mode os.FileMode) (afero.File, error) {
	file, err := fs.Fs.OpenFile(name, flag, mode)
	if err != nil {
		return nil, err
	}
	return &foldTailFaultFile{File: file, fs: fs}, nil
}

// arm fails exactly the nth Sync call made after arming.
func (fs *foldTailFaultFS) arm(nth int) {
	fs.mu.Lock()
	fs.syncsSince = 0
	fs.failOnNth = nth
	fs.mu.Unlock()
}

// syncsSinceArm reports how many Sync calls were made since the last arming.
func (fs *foldTailFaultFS) syncsSinceArm() int {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.syncsSince
}

func (file *foldTailFaultFile) Sync() error {
	file.fs.mu.Lock()
	file.fs.syncsSince++
	nth := file.fs.failOnNth
	if nth > 0 && file.fs.syncsSince == nth {
		file.fs.failOnNth = 0
		file.fs.mu.Unlock()
		return errors.New("opaque staged tail sync failure")
	}
	file.fs.mu.Unlock()
	return file.File.Sync()
}

// Suppress opportunistic syncs so the armed fault lands on the fold commit.
func attachFoldFaultWriter(t *testing.T, s *Session) *foldTailFaultFS {
	t.Helper()
	if err := s.closeAttachedTranscript(); err != nil {
		t.Fatal(err)
	}
	fs := &foldTailFaultFS{Fs: afero.NewOsFs()}
	writer, _, err := transcript.OpenWriterForSessionWithFS(fs, s.TranscriptPath(), s.ID())
	if err != nil {
		t.Fatal(err)
	}
	writer.SyncInterval = time.Hour
	s.attachTranscript(writer, nil)
	return fs
}

// Only the first publication fails. A later request must be able to commit.
func compactWithheldFold(t *testing.T, s *Session) {
	t.Helper()
	fs := attachFoldFaultWriter(t, s)
	var armed bool
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeFoldTranscriptCommit = func() {
			if !armed {
				armed = true
				fs.arm(1)
			}
		}
	})
	if err := s.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if n := fs.syncsSinceArm(); n < 1 {
		t.Fatalf("only %d sync(s) since arming, want the commit's own: the fault hit the wrong write", n)
	}
}

// TestCompactionWithholdsMarkerWhenRetainedTailWriteFails pins the durability
// contract of issue #1158: a fold whose staged retained-tail copies cannot
// all be written durably must not publish its compaction marker. The marker
// is what a resume anchors on to discard every entry before it, so a marker
// whose replacement copies never landed silently loses the turns it folded
// away. Here the commit's sync fails: the original entries must stay readable
// through a resume, each exactly once, the fold's records must never reach a
// recorded-entry or published-length consumer, and the in-memory fold still
// stands (the live history is compacted and Compact succeeds).
func TestCompactionWithholdsMarkerWhenRetainedTailWriteFails(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newScriptedSummaryCompactSession(t, "withhold-marker-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nopaque-withhold-summary\n[END SUMMARY]")}
	}, withStateDir(dir))
	if err := s.Rename("Withheld fold fixture"); err != nil {
		t.Fatal(err)
	}
	const inputs = 20
	for i := range inputs {
		turn := schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("opaque-withhold-input-%d", i)))
		s.recordTurn(turn, turn)
	}

	fs := attachFoldFaultWriter(t, s)
	boundaryLength := s.TranscriptRecordedLength()

	// The wired consumers a served session projects through: the recorded
	// entry hook and the published-length handoff. A withheld fold must not
	// deliver a single record or a length past the pre-fold boundary to
	// either.
	var recordedMu sync.Mutex
	var recorded []transcript.Record
	publishedLengths := make(chan int64, 16)
	s.SetTranscriptRecordedFunc(func(rec transcript.Record) {
		recordedMu.Lock()
		recorded = append(recorded, rec)
		recordedMu.Unlock()
	})
	s.SetTranscriptPublishedFunc(func(length int64, _ *appwire.ConversationProvenanceState) {
		select {
		case publishedLengths <- length:
		default:
		}
	})
	// SetTranscriptPublishedFunc seeds the handoff at install time with one
	// publication of the current length: discard it, so every length the
	// assertions below judge is one the fold itself published.
	select {
	case <-publishedLengths:
	default:
		t.Fatal("the installation published no length before the fold ran")
	}
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeFoldTranscriptCommit = func() {
			fs.arm(1) // the commit's one sync fails
		}
	})

	if err := s.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	// The scenario really ran: the armed fault hit the commit's sync.
	if n := fs.syncsSinceArm(); n < 1 {
		t.Fatalf("only %d sync(s) since arming, want the commit's own: the fault hit the wrong write", n)
	}

	entries := transcripttest.ReadPersistedEntries(t, dir, s.ID())
	markers := 0
	for _, entry := range entries {
		if entry.Turn.Kind == schema.TurnCheckpoint || entry.Turn.Kind == schema.TurnSummary {
			markers++
		}
	}
	if markers != 0 {
		t.Fatalf("fold published %d compaction marker(s) whose staged retained-tail copy write failed; the marker a resume anchors on must be withheld", markers)
	}

	// The original transcript must survive a resume: every original input is
	// readable exactly once — neither folded away by a half-applied marker nor
	// duplicated by a copy the failed fold left behind.
	resumed := ResumeHistory(entries)
	for i := range inputs {
		want := fmt.Sprintf("opaque-withhold-input-%d", i)
		n := 0
		for _, turn := range resumed {
			if turn.Message.Text() == want {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("resumed history holds input %d %d times, want exactly 1: the original must stay readable and no copy may stand", i, n)
		}
	}

	// Nothing the transaction wrote reached a consumer: no recorded entry was
	// delivered, and the settled published length is the pre-fold boundary.
	recordedMu.Lock()
	delivered := recorded
	recordedMu.Unlock()
	if len(delivered) != 0 {
		t.Fatalf("the withheld fold delivered %d recorded entr(ies) to the consumer hook, want none: the first is %+v", len(delivered), delivered[0])
	}
	// Collect every publication the fold itself made: the hold must have
	// suppressed each transient per-record length, and the settled publication
	// must land exactly on the pre-fold boundary.
	var published []int64
	for done := false; !done; {
		select {
		case length := <-publishedLengths:
			published = append(published, length)
		default:
			done = true
		}
	}
	if len(published) == 0 {
		t.Fatal("the withheld fold published no settled length to the consumer")
	}
	for _, length := range published {
		if length > boundaryLength {
			t.Fatalf("the withheld fold published transient length %d past the pre-fold boundary %d to a consumer: a held record's length must never reach one", length, boundaryLength)
		}
	}
	if !slices.Contains(published, boundaryLength) {
		t.Fatalf("the withheld fold's publications = %v, want the settled pre-fold boundary %d among them", published, boundaryLength)
	}

	// The fold still published in memory: the live history is compacted and
	// the folded-away turns are gone from it, while the readable transcript
	// keeps them for the next resume.
	live := currentHistory(t, s)
	if at := indexOfTurnText(live, "opaque-withhold-input-0"); at >= 0 {
		t.Fatalf("live history was not compacted: folded-away input still at %d", at)
	}
	if at := indexOfTurnText(live, "opaque-withhold-input-19"); at < 0 {
		t.Fatal("live history lost its retained tail: the in-memory fold must stand")
	}
}

// TestWithheldFoldKeepsTheConversationCovered pins the conversation side of a
// withheld fold: the fold's live marker references the conversation frontier
// its transaction minted — the marker's record was that node's durable
// carrier, and the retract took it back out. The next model request must
// still resolve the marker's coverage, so the folded inputs stay carried and
// the conversation stays authoritative, and a reply recorded after the
// withheld fold must remain eligible for voice output instead of failing
// ConversationOutputEligible until a restart.
func TestWithheldFoldKeepsTheConversationCovered(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newScriptedSummaryCompactSession(t, "withhold-coverage-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nopaque-withhold-coverage-summary\n[END SUMMARY]")}
	}, withConfig(minimalTestSessionConfig(t)), withStateDir(dir))
	response := func(llm.Request) llm.Response {
		call := communicateCall("withheld-fold-result", "result")
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}}}}
	}
	s.client.Register(newFakeAdapter("openai", agenttest.RepeatSteps(response, 12)...))
	const rounds = 8
	for i := range rounds {
		if _, err := s.ProcessInput(context.Background(), fmt.Sprintf("opaque-withhold-coverage-input-%d", i), nil); err != nil {
			t.Fatal(err)
		}
	}
	original := s.ConversationProvenance().AdmittedInputs
	if len(original) != rounds {
		t.Fatalf("admitted inputs before the fold = %v, want %d", original, rounds)
	}

	compactWithheldFold(t, s)
	for _, entry := range transcripttest.ReadPersistedEntries(t, dir, s.ID()) {
		if entry.Turn.Kind == schema.TurnCheckpoint || entry.Turn.Kind == schema.TurnSummary {
			t.Fatal("the withheld fold published a compaction marker whose staged retained-tail copy write failed")
		}
	}

	// A full round after the withheld fold: its model request stages the
	// folded conversation, and its reply is the output voice eligibility
	// judges.
	if _, err := s.ProcessInput(context.Background(), "opaque-withhold-coverage-after", nil); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	prepared := slices.Clone(s.conversation.PreparedInputs)
	s.mu.Unlock()
	for _, id := range original {
		if !slices.Contains(prepared, id) {
			t.Fatalf("the request after the withheld fold lost the folded input %s: prepared=%v", id, prepared)
		}
	}
	state := s.ConversationProvenance()
	if !state.Authoritative {
		t.Fatalf("the withheld fold left the conversation non-authoritative: state=%+v", state)
	}
	var output *appwire.ConversationOutputProvenance
	for index, entry := range transcripttest.ReadPersistedEntries(t, dir, s.ID()) {
		if item, ok := apptranscript.CommunicateItem(entry.Turn.TurnID, index, entry.Turn); ok {
			output = item.ConversationProvenance
		}
	}
	if !appwire.ConversationOutputEligible(state, output) {
		t.Fatalf("the reply after the withheld fold is not eligible for voice output: state=%+v output=%+v", state, output)
	}
}

func TestWithheldFoldSnapshotKeepsCoverageAfterAnotherFold(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newScriptedSummaryCompactSession(t, "withhold-snapshot-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	}, withConfig(minimalTestSessionConfig(t)), withStateDir(dir))
	response := func(llm.Request) llm.Response {
		call := communicateCall("withheld-snapshot-result", "result")
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}}}}
	}
	steps := agenttest.RepeatSteps(response, 8)
	s.client.Register(newFakeAdapter("openai", steps...))
	for i := range steps {
		if _, err := s.ProcessInput(context.Background(), fmt.Sprintf("snapshot-input-%d", i), nil); err != nil {
			t.Fatal(err)
		}
	}
	original := slices.Clone(s.ConversationProvenance().AdmittedInputs)
	if len(original) != len(steps) {
		t.Fatalf("admitted inputs = %d, want %d", len(original), len(steps))
	}
	compactWithheldFold(t, s)
	s.mu.Lock()
	oldFrontier := s.conversation.RetractedFrontierID
	oldBase := s.conversation.FrontierID
	s.mu.Unlock()
	if oldFrontier == "" {
		t.Fatal("withheld fold did not retain a live coverage frontier")
	}
	foundOldRef := false
	for _, turn := range currentHistory(t, s) {
		foundOldRef = foundOldRef || turn.ConversationCoverageRef == oldFrontier
	}
	if !foundOldRef {
		t.Fatal("history has no withheld fold marker referencing its live frontier")
	}
	var publishedSecond bool
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.afterModelHistorySnapshot = func() {
			if err := s.Compact(context.Background()); err != nil {
				t.Fatalf("competing Compact: %v", err)
			}
			s.mu.Lock()
			publishedSecond = s.conversation.FrontierID != oldBase && s.conversation.RetractedFrontierID == ""
			s.mu.Unlock()
		}
	})
	var timings events.RoundTimings
	if _, err := s.prepareModelRequestWithError(context.Background(), 0, &timings); err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	if !publishedSecond {
		t.Fatal("second fold did not replace the withheld frontier after the history snapshot")
	}
	s.mu.Lock()
	prepared := slices.Clone(s.conversation.PreparedInputs)
	s.mu.Unlock()
	for _, id := range original {
		if !slices.Contains(prepared, id) {
			t.Fatalf("history snapshot lost folded input %s: prepared=%v", id, prepared)
		}
	}
	if state := s.ConversationProvenance(); !state.Authoritative {
		t.Fatalf("history snapshot made conversation coverage unknown: state=%+v", state)
	}
}

// TestWithheldFoldReEmitsNotesContextOnTheNextRequest pins the projection side
// of a withheld fold: the in-memory fold stands, so the NOTES_CONTEXT turn the
// fold folded away is gone from what the model sees, and the notes projection's
// change gate must forget the last projected block — the next model request
// re-emits the current notes rather than staying silent on state the model can
// no longer see. The marker's event and naming stay suppressed (the retract
// took the announcing record back out); the resets are fold-dependent, so they
// run.
func TestWithheldFoldReEmitsNotesContextOnTheNextRequest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newScriptedSummaryCompactSession(t, "withhold-notes-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nopaque-withhold-notes-summary\n[END SUMMARY]")}
	}, withStateDir(dir))
	if err := s.Rename("Withheld fold notes fixture"); err != nil {
		t.Fatal(err)
	}
	// Project the notes first, so the NOTES_CONTEXT turn lands early and the
	// fold folds it away with the rest of the pre-fold span.
	if _, changed := s.setAgentNote("opaque-withheld-fold-note"); !changed {
		t.Fatal("note set not reported as change")
	}
	s.maybeAppendNotesContext()
	const inputs = 20
	for i := range inputs {
		turn := schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("opaque-withhold-notes-input-%d", i)))
		s.recordTurn(turn, turn)
	}

	compactWithheldFold(t, s)
	for _, entry := range transcripttest.ReadPersistedEntries(t, dir, s.ID()) {
		if entry.Turn.Kind == schema.TurnCheckpoint || entry.Turn.Kind == schema.TurnSummary {
			t.Fatal("the withheld fold published a compaction marker whose staged retained-tail copy write failed")
		}
	}
	// The fold really took the projected NOTES_CONTEXT turn out of the live
	// history: only a re-emitted projection can carry the note to the model.
	for _, turn := range currentHistory(t, s) {
		if turn.Kind == schema.TurnNotesContext {
			t.Fatal("the folded history still holds the NOTES_CONTEXT turn: the fold did not take it, and the re-emit oracle below would prove nothing")
		}
	}

	var timings events.RoundTimings
	prepared, err := s.prepareModelRequestWithError(context.Background(), 0, &timings)
	req := prepared.request
	if err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	found := false
	for _, m := range req.Messages {
		if strings.Contains(m.Text(), "opaque-withheld-fold-note") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("the request after the withheld fold omits the notes the fold projected away: the change gate must forget the last projected block so the next request re-emits it")
	}
}

// TestConsecutiveWithheldFoldsKeepTheConversationCovered pins the retracted
// frontier's lifetime across two withheld folds. The first fold mints a node
// and keeps it in the chain as the live-only head. A later fold whose folded
// coverage equals the durable frontier's inputs mints no replacement, and its
// marker references the standing frontier instead — so its withhold must
// leave the first fold's retraction in place. Clearing it would orphan the
// first node in the chain, and the next record's node, extending the same
// predecessor, would fork the chain — frontier resolution then rejects every
// node and voice output goes ineligible until restart. Here two consecutive
// withheld folds are followed by a new input, and the reply must stay
// eligible.
func TestConsecutiveWithheldFoldsKeepTheConversationCovered(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newScriptedSummaryCompactSession(t, "double-withhold-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nopaque-double-withhold-summary\n[END SUMMARY]")}
	}, withConfig(minimalTestSessionConfig(t)), withStateDir(dir))
	final := func(llm.Request) llm.Response { return agenttest.FinalResponse("opaque-double-withhold-result") }
	s.client.Register(newFakeAdapter("openai", agenttest.RepeatSteps(final, 3)...))
	if _, err := s.ProcessInput(context.Background(), "opaque-double-withhold-input-1", nil); err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		turn := schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("opaque-double-withhold-filler-a-%d", i)))
		s.recordTurn(turn, turn)
	}
	if _, err := s.ProcessInput(context.Background(), "opaque-double-withhold-input-2", nil); err != nil {
		t.Fatal(err)
	}

	fs := attachFoldFaultWriter(t, s)

	// The first fold folds the first input's turn and mints the node its
	// withheld marker leaves as the chain's live-only head.
	fs.arm(1)
	if err := s.Compact(context.Background()); err != nil {
		t.Fatalf("first Compact: %v", err)
	}
	if n := fs.syncsSinceArm(); n < 1 {
		t.Fatalf("only %d sync(s) since arming, want the commit's own: the fault hit the wrong write", n)
	}
	s.mu.Lock()
	firstRetracted := s.conversation.RetractedFrontierID
	s.mu.Unlock()
	if firstRetracted == "" {
		t.Fatal("the first withheld fold minted no live coverage frontier")
	}
	live := currentHistory(t, s)
	if at := indexOfTurnText(live, "opaque-double-withhold-input-1"); at >= 0 {
		t.Fatalf("the first fold retained the turn it was to fold (at %d); the second fold would then mint a replacement and the pinned interleaving would not run", at)
	}
	if at := indexOfTurnText(live, "opaque-double-withhold-input-2"); at < 0 {
		t.Fatal("the first fold folded the remaining input's turn: the retained tail must keep it so the second fold's coverage can equal the frontier's inputs")
	}
	for _, entry := range transcripttest.ReadPersistedEntries(t, dir, s.ID()) {
		if entry.Turn.Kind == schema.TurnCheckpoint || entry.Turn.Kind == schema.TurnSummary {
			t.Fatal("the first withheld fold published a compaction marker whose staged retained-tail copy write failed")
		}
	}

	// Additional recorded rounds move the remaining input's turn outside the
	// retained tail, so the second fold's folded coverage equals the durable
	// frontier's inputs and it mints no replacement node.
	for i := range 6 {
		turn := schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("opaque-double-withhold-filler-b-%d", i)))
		s.recordTurn(turn, turn)
	}
	fs.arm(1)
	if err := s.Compact(context.Background()); err != nil {
		t.Fatalf("second Compact: %v", err)
	}
	if n := fs.syncsSinceArm(); n < 1 {
		t.Fatalf("only %d sync(s) since the second arming, want the commit's own: the fault hit the wrong write", n)
	}
	for _, entry := range transcripttest.ReadPersistedEntries(t, dir, s.ID()) {
		if entry.Turn.Kind == schema.TurnCheckpoint || entry.Turn.Kind == schema.TurnSummary {
			t.Fatal("the second withheld fold published a compaction marker whose staged retained-tail copy write failed")
		}
	}
	if at := indexOfTurnText(currentHistory(t, s), "opaque-double-withhold-input-2"); at >= 0 {
		t.Fatalf("the second fold retained the remaining input's turn (at %d); its folded coverage must instead equal the frontier's inputs to mint no replacement", at)
	}
	s.mu.Lock()
	secondRetracted := s.conversation.RetractedFrontierID
	secondFrontier := s.conversation.FrontierID
	s.mu.Unlock()
	if secondFrontier == "" {
		t.Fatal("the second withheld fold lost the durable conversation frontier")
	}
	// The first fold's node must still be the chain's live-only head: the
	// second fold minted no node to replace it, and the first fold's live
	// marker still references it for coverage.
	if secondRetracted != firstRetracted {
		t.Fatalf("the second withheld fold moved the retracted frontier from %q to %q while minting no replacement node", firstRetracted, secondRetracted)
	}

	// The reply after both withheld folds is the output voice eligibility
	// judges: its node must replace the retracted head in the chain, not fork
	// beside it.
	if _, err := s.ProcessInput(context.Background(), "opaque-double-withhold-input-3", nil); err != nil {
		t.Fatal(err)
	}
	state := s.ConversationProvenance()
	var output *appwire.ConversationOutputProvenance
	for index, entry := range transcripttest.ReadPersistedEntries(t, dir, s.ID()) {
		if item, ok := apptranscript.CommunicateItem(entry.Turn.TurnID, index, entry.Turn); ok {
			output = item.ConversationProvenance
		}
	}
	if !appwire.ConversationOutputEligible(state, output) {
		t.Fatalf("the reply after two consecutive withheld folds is not eligible for voice output: state=%+v output=%+v", state, output)
	}
}

// A daemon can die at any byte of the write that records a compaction. Whatever
// is left of it, a restart resumes either the complete compaction or the
// history from before it, and records the next entry behind that history.
func TestCompactionCutShortByACrashResumesWholeOrNotAtAll(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newScriptedSummaryCompactSession(t, "crash-in-commit-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nopaque-crash-summary\n[END SUMMARY]")}
	}, withStateDir(dir))
	if err := s.Rename("Crash fixture"); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		for _, turn := range []schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.User("opaque question")),
			schema.NewTurn(schema.TurnAssistant, llm.Assistant("opaque answer")),
		} {
			s.recordTurn(turn, turn)
		}
	}
	s.setPinnedNote("opaque note")

	path := s.TranscriptPath()
	read := func() []byte {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Error(err)
		}
		return data
	}
	var before, whole []byte
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeFoldTranscriptCommit = func() { before = read() }
		cfg.beforeFoldSideEffectsFlush = func() { whole = read() }
	})
	if err := s.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(before) == 0 || len(whole) <= len(before) {
		t.Fatalf("the fold committed %d bytes behind %d", len(whole)-len(before), len(before))
	}

	cut := filepath.Join(t.TempDir(), "transcript.jsonl")
	// resume restarts on the first n bytes, records one entry and restarts
	// again: the histories both restarts see.
	resume := func(n int) (first, second []string) {
		t.Helper()
		if err := os.WriteFile(cut, whole[:n], 0o600); err != nil {
			t.Fatal(err)
		}
		texts := func(entries []transcript.Entry) []string {
			var out []string
			for _, turn := range ResumeHistory(entries) {
				out = append(out, string(turn.Kind)+turn.Message.Text())
			}
			return out
		}
		w, entries, err := transcript.OpenWriterForSession(cut, s.ID())
		if err != nil {
			t.Fatalf("cut at %d: %v", n, err)
		}
		next := schema.NewTurn(schema.TurnAssistant, llm.Assistant("opaque next"))
		if _, err := w.Record(next, transcript.RecordOptions{Door: transcript.DoorDeferred}); err != nil {
			t.Fatalf("cut at %d: %v", n, err)
		}
		_ = w.Close()
		w, reread, err := transcript.OpenWriterForSession(cut, s.ID())
		if err != nil {
			t.Fatalf("cut at %d: %v", n, err)
		}
		_ = w.Close()
		return texts(entries), texts(reread)
	}
	old, _ := resume(len(before))
	compacted, _ := resume(len(whole))
	if len(compacted) >= len(old) || !slices.Contains(compacted, old[len(old)-1]) {
		t.Fatalf("the fixture's fold kept no tail: %q of %q", compacted, old)
	}
	next := string(schema.TurnAssistant) + "opaque next"
	for n := len(before) + 1; n < len(whole); n++ {
		if whole[n-1] == '\n' {
			continue // looks the same as a commit that ends here
		}
		first, second := resume(n)
		if !slices.Equal(first, old) {
			t.Fatalf("cut %d bytes into a commit of %d: resumed %d turns %q, want the %d from before the compaction", n-len(before), len(whole)-len(before), len(first), first, len(old))
		}
		if !slices.Equal(second, append(slices.Clone(old), next)) {
			t.Fatalf("cut %d bytes into the commit: the entry recorded after the restart resumes behind %d turns, want %d", n-len(before), len(second)-1, len(old))
		}
	}
}

// countTurnText returns how many turns in turns have exactly want as their
// message text.
func countTurnText(turns []schema.Turn, want string) int {
	n := 0
	for _, t := range turns {
		if t.Message.Text() == want {
			n++
		}
	}
	return n
}

// The original record must land after the fold takes its snapshot and before
// it publishes a marker. Only a published marker makes a replay copy necessary.
func recordDuringRequestFold(t *testing.T, s *Session, entered <-chan struct{}, proceed chan<- struct{}, text string) {
	t.Helper()
	roundErr := make(chan error, 1)
	go func() {
		var rt events.RoundTimings
		_, err := s.prepareModelRequestWithError(context.Background(), 1, &rt)
		roundErr <- err
	}()
	<-entered
	turn := schema.NewTurn(schema.TurnUserInput, llm.User(text))
	s.recordTurn(turn, turn)
	close(proceed)
	if err := <-roundErr; err != nil {
		t.Fatalf("prepareModelRequestWithError (fold round): %v", err)
	}
}

// TestCompactionReplay_RealRoundWritesReplayTailAndResumes drives the fold
// through a real model request (prepareModelRequestWithError) rather than the
// ForceCompact seam: forced pressure makes the round's ManageContext summarize
// layer fold through its cheap model. A turn recorded while that fold is in
// flight is the pair the publication carries past the marker as a replay copy —
// the marked copy is the only record ResumeHistory can reach, because the
// original sits before the marker it anchors on. A second request follows, so
// the assertions hold on the folded history the live session actually
// continues from.
func TestCompactionReplay_RealRoundWritesReplayTailAndResumes(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	proceed := make(chan struct{})
	var calls atomic.Int32
	s := newScriptedSummaryCompactSession(t, "real-round-replay-cheap", func(llm.Request) llm.Response {
		if calls.Add(1) == 1 {
			close(entered)
			<-proceed
		}
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	}, withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir()}))
	forceRealRoundSummaryFold(t, s, 0.5, 0.85)
	const duringFold = "recorded while the real round's fold was in flight"
	recordDuringRequestFold(t, s, entered, proceed, duringFold)

	// The next request continues from the folded history; nothing here should
	// fold again, so the transcript run the first round wrote is what it is.
	var rt2 events.RoundTimings
	if _, err := s.prepareModelRequestWithError(context.Background(), 2, &rt2); err != nil {
		t.Fatalf("prepareModelRequestWithError (next round): %v", err)
	}

	live := currentHistory(t, s)
	if got := countTurnText(live, duringFold); got != 1 {
		t.Fatalf("the merged-back turn appears %d times in live history, want exactly 1", got)
	}

	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(s.stateDir, s.id), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}

	// The marker: the fold landed a checkpoint/summary anchor ResumeHistory
	// reads, and it carries the fold's typed publication tag.
	markerIndex := -1
	for i, e := range data.Entries {
		if e.Turn.Kind != schema.TurnCheckpoint && e.Turn.Kind != schema.TurnSummary {
			continue
		}
		markerIndex = i
		state := e.Turn.SkillState
		if state == nil || state.Compaction == nil || state.Compaction.Operation.PublicationID == "" {
			t.Fatalf("compaction marker at %d carries no publication tag: %#v", i, state)
		}
	}
	if markerIndex < 0 {
		t.Fatal("the real-round fold wrote no compaction marker to the transcript")
	}

	// The copy: the pair recorded during the fold is re-appended after the
	// marker, tagged as a copy with its original entry ordinal.
	copyIndex := -1
	for i, e := range data.Entries {
		if e.Turn.Message.Text() == duringFold && e.Turn.OriginalOrdinal != nil {
			copyIndex = i
		}
	}
	if copyIndex < 0 {
		t.Fatal("the pair recorded during the real-round fold has no replay copy in the transcript: the merged-tail rewrite did not reach the production path")
	}
	if copyIndex <= markerIndex {
		t.Fatalf("the replay copy at %d sits at or before the marker at %d; ResumeHistory's last-marker anchor would discard it", copyIndex, markerIndex)
	}

	// Resume: the last-marker anchor keeps the copy, not the pre-marker
	// original, so the fold's turns survive and rebuild the live history.
	resumed := ResumeHistory(data.Entries)
	if got := countTurnText(resumed, duringFold); got != 1 {
		t.Fatalf("resumed history holds the during-fold turn %d times, want exactly 1 (the post-marker copy)", got)
	}
	for _, turn := range resumed {
		if turn.Message.Text() == duringFold && turn.OriginalOrdinal == nil {
			t.Fatalf("resumed history kept the un-tagged turn for %q; it should resume the post-marker copy", duringFold)
		}
	}
	if got, want := turnTexts(resumed), turnTexts(live); !slices.Equal(got, want) {
		t.Fatalf("ResumeHistory rebuilt a different history than the live session had:\n resumed=%v\n live=%v", got, want)
	}
}

// TestCompactionReplay_RealRoundMarkerLessFoldWritesNoReplayTail is the other
// half of the same rule, reached through a real model request: the per-request
// fold publishes whenever a strategy is configured, even when no layer folded
// anything. A fold that landed no marker moved no anchor, so the pairs recorded
// while it ran are already on the surviving side of ResumeHistory and a replay
// copy is a pure duplicate. This drives a real round whose summarize layer
// fails (so no marker lands) with a turn recorded mid-fold and asserts the
// transcript holds the turn exactly once, unchanged.
func TestCompactionReplay_RealRoundMarkerLessFoldWritesNoReplayTail(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	proceed := make(chan struct{})
	var calls atomic.Int32
	cheap := &agenttest.ScriptedAdapter{
		Provider: "real-round-nomarker-cheap",
		FaultResponder: func(llm.Request) error {
			if calls.Add(1) == 1 {
				close(entered)
				<-proceed
				return errors.New("summarizer unavailable")
			}
			return nil
		},
		Responder: func(llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
		},
	}
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	client.Register(cheap)
	stateDir := t.TempDir()
	s := newSession(t,
		withClient(client),
		withProfile(WithCheapModel(NewOpenAIProfile("gpt-5.2"), "real-round-nomarker-cheap/model")),
		withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: stateDir}),
	)
	forceRealRoundSummaryFold(t, s, 0.25, 0.3)
	const duringFold = "recorded while the real round's marker-less fold was in flight"
	recordDuringRequestFold(t, s, entered, proceed, duringFold)

	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(s.stateDir, s.id), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	markers, copies, originals := 0, 0, 0
	for _, e := range data.Entries {
		switch {
		case e.Turn.Kind == schema.TurnCheckpoint || e.Turn.Kind == schema.TurnSummary:
			markers++
		case e.Turn.OriginalOrdinal != nil:
			copies++
		case e.Turn.Message.Text() == duringFold:
			originals++
		}
	}
	if markers != 0 {
		t.Fatalf("test setup: the fold landed %d replacement markers, so this is not the marker-less path", markers)
	}
	if originals != 1 {
		t.Fatalf("the durable pair reached the transcript %d times, want once", originals)
	}
	if copies != 0 {
		t.Fatalf("a marker-less real-round fold wrote %d replay copies; nothing discards the originals, so each is a duplicate", copies)
	}
}
