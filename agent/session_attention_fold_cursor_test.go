package agent

import (
	"bytes"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// appendBulkHistory grows w by pairs of assistant and tool-result turns until
// the file holds at least minBytes of history, the shape a long root session's
// transcript takes.
func appendBulkHistory(tb testing.TB, w *transcript.Writer, minBytes int) {
	tb.Helper()
	assistant := strings.Repeat("a", 2*1024)
	output := strings.Repeat("o", 20*1024)
	written := 0
	for index := 0; written < minBytes; index++ {
		callID := fmt.Sprintf("call-%d", index)
		batch := []schema.Turn{
			schema.NewTurn(schema.TurnAssistant, llm.Assistant(assistant)),
			schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed(callID, "read_file", output, false)),
		}
		for _, turn := range batch {
			if _, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
				tb.Fatalf("append bulk history: %v", err)
			}
		}
		written += len(assistant) + len(output)
	}
}

// deliverAndConsumeRootAttention runs one delegate report's whole attention
// lifecycle on root: the durable append, the wake arm, and the consumed
// resolution.
func deliverAndConsumeRootAttention(tb testing.TB, root *Session, attentionID string) {
	tb.Helper()
	if _, err := root.appendDelegateNotificationDurably(attentionID, "<delegate-notification>done</delegate-notification>"); err != nil {
		tb.Fatalf("append %s: %v", attentionID, err)
	}
	if err := root.armDelegateAttention(attentionID); err != nil {
		tb.Fatalf("arm %s: %v", attentionID, err)
	}
	if err := root.resolveAttentionDurably([]string{attentionID}, attentionfold.Consumed); err != nil {
		tb.Fatalf("resolve %s: %v", attentionID, err)
	}
}

// BenchmarkRootDelegateAttentionDelivery measures one delegate report's whole
// attention lifecycle on a root whose transcript already holds ~95 MB of
// history: the durable append (check and verify), the wake arm, and the
// consumed resolution (check and verify). One delivery runs before the timer,
// so the loop measures a session that has already read its transcript once.
func BenchmarkRootDelegateAttentionDelivery(b *testing.B) {
	stateDir := b.TempDir()
	root, err := NewSession(benchClient(), provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(b.TempDir()), SessionConfig{
		MaxSubagentDepth: 1,
		StateDir:         stateDir,
	})
	if err != nil {
		b.Fatalf("NewSession: %v", err)
	}
	b.Cleanup(root.Close)
	appendBulkHistory(b, root.attachedTranscript(), 95<<20)
	delivery := 0
	deliver := func() {
		delivery++
		deliverAndConsumeRootAttention(b, root, fmt.Sprintf("delegate:dlg_bench/delivery/%d", delivery))
	}
	deliver()
	for b.Loop() {
		deliver()
	}
}

// A delivery must not re-decode the receiver's whole transcript. The probe is
// an in-place rewrite of the first history entry, far from the tail, that
// keeps the file's identity and length: any read that decodes the transcript
// from byte zero fails on it, while a fold that resumes from where the last
// one stopped never looks at those bytes again.
func TestRootDelegateAttentionDeliveryDoesNotRedecodeTranscriptPrefix(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	root := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
	)
	appendBulkHistory(t, root.attachedTranscript(), 256<<10)
	deliverAndConsumeRootAttention(t, root, "delegate:dlg_prefix/delivery/1")

	corruptAttentionPrefix(t, transcriptPath(stateDir, root.ID()), root.ID(), root.attachedTranscript())

	deliverAndConsumeRootAttention(t, root, "delegate:dlg_prefix/delivery/2")
}

func corruptAttentionPrefix(t *testing.T, path, sessionID string, w *transcript.Writer) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	firstEntry := int64(bytes.IndexByte(raw, '\n') + 1)
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("X"), firstEntry); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	// Grow the file so the cursor sees a real append. An unchanged length
	// with a new change identity instead requires a full refold.
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("next")), transcript.RecordOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := attentionfold.Read(path, sessionID); err == nil {
		t.Fatal("a full fold decoded the rewritten first entry; the probe proves nothing")
	}
}

func newResolutionWriter(t *testing.T) (string, string, *transcript.Writer) {
	t.Helper()
	const sessionID = "attention-resolution"
	path := transcriptPath(t.TempDir(), sessionID)
	writer, err := transcript.NewWriter(path, transcript.Header{SessionID: sessionID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	return path, sessionID, writer
}

func recordAttention(t *testing.T, w *transcript.Writer, id, text string) {
	t.Helper()
	turn := delivery.AttentionTurn(id, llm.User(text), time.Unix(1700000000, 0))
	if _, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
		t.Fatal(err)
	}
}

// A resolution writer must leave the cursor's fold unchanged. The verify read
// must decide from the file alone, so a write to another transcript cannot
// resolve this transcript's attention.
func TestDelegateAttentionFoldCursorIgnoresChangesToAReturnedFold(t *testing.T) {
	path, sessionID, writer := newResolutionWriter(t)
	recordAttention(t, writer, "delegate:a", "alpha")
	_, _, elsewhere := newResolutionWriter(t)
	var cursor attentionfold.Cursor
	verify := func() attentionfold.Fold {
		t.Helper()
		got, err := cursor.Read(path, sessionID)
		if err != nil {
			t.Fatal(err)
		}
		want, err := attentionfold.Read(path, sessionID)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("cursor fold\n%#v\nfull fold\n%#v", got, want)
		}
		return got
	}
	fold := verify()
	if err := appendDelegateAttentionResolutions(elsewhere, transcript.PlaceDelivery, "", fold, []string{"delegate:a"}, attentionfold.Consumed, 0); err != nil {
		t.Fatal(err)
	}
	verified := verify()
	if _, resolved := verified.Resolutions["delegate:a"]; resolved {
		t.Fatal("verify read reports a resolution this transcript never recorded")
	}
	recordAttention(t, writer, "delegate:b", "bravo")
	verify()
}

// An ID repeated within one resolution call is appended once.
func TestAppendDelegateAttentionResolutionsAppendsARepeatedIDOnce(t *testing.T) {
	path, sessionID, writer := newResolutionWriter(t)
	recordAttention(t, writer, "delegate:a", "alpha")
	fold, err := attentionfold.Read(path, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := appendDelegateAttentionResolutions(writer, transcript.PlaceAsync, "", fold, []string{"delegate:a", "delegate:a"}, attentionfold.Consumed, 0); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// One header, one steering entry, one resolution.
	if lines := bytes.Count(raw, []byte("\n")); lines != 3 {
		t.Fatalf("transcript has %d lines, want 3:\n%s", lines, raw)
	}
}
