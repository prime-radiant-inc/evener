package attentionfold

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

func newAttentionFoldTranscript(t *testing.T) (string, string, *transcript.Writer) {
	t.Helper()
	const sessionID = "attention-fold-cursor"
	path := schema.SessionTranscriptPath(t.TempDir(), sessionID)
	writer, err := transcript.NewWriter(path, transcript.Header{
		SessionID: sessionID, CreatedAt: time.Unix(1700000000, 0).UTC(), ProfileID: "openai", Model: "gpt-5",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	return path, sessionID, writer
}

func attentionSteeringTurn(attentionID, text string) schema.Turn {
	turn := schema.NewTurn(schema.TurnSteering, llm.User(text))
	turn.AttentionID = attentionID
	return turn
}

func attentionCommitTurn(toolCallID, deliveryID string) schema.Turn {
	turn := schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed(toolCallID, "delegate", "report", false))
	turn.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{{ToolCallID: toolCallID, DeliveryID: deliveryID}}
	return turn
}

func appendAttentionTurns(t *testing.T, w *transcript.Writer, turns ...schema.Turn) {
	t.Helper()
	for _, turn := range turns {
		if _, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
			t.Fatal(err)
		}
	}
}

// requireCursorMatchesFullFold reads path through cursor and through a full
// fold from byte zero and requires the same decision from both: the same fold,
// or the same error.
func requireCursorMatchesFullFold(t *testing.T, cursor *Cursor, path, sessionID, step string) Fold {
	t.Helper()
	got, gotErr := cursor.Read(path, sessionID)
	want, wantErr := Read(path, sessionID)
	if fmt.Sprint(gotErr) != fmt.Sprint(wantErr) {
		t.Fatalf("%s: cursor error %v, full fold error %v", step, gotErr, wantErr)
	}
	if wantErr == nil && !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: cursor fold\n%#v\nfull fold\n%#v", step, got, want)
	}
	return got
}

func TestDelegateAttentionFoldCursorMatchesFullFoldAcrossAppends(t *testing.T) {
	path, sessionID, writer := newAttentionFoldTranscript(t)
	var cursor Cursor
	requireCursorMatchesFullFold(t, &cursor, path, sessionID, "header only")
	steps := []struct {
		name string
		turn schema.Turn
	}{
		{"steering a", attentionSteeringTurn("delegate:a", "alpha")},
		{"unrelated assistant turn", schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("x", 8*1024)))},
		{"steering b", attentionSteeringTurn("delegate:b", "bravo")},
		{"replayed steering a", attentionSteeringTurn("delegate:a", "alpha")},
		{"delivery commit", attentionCommitTurn("call-1", "delivery-1")},
		{"consume a", resolutionTurn("delegate:a", Consumed, 7)},
		{"discard b", resolutionTurn("delegate:b", Discarded, 0)},
		{"replayed discard b", resolutionTurn("delegate:b", Discarded, 0)},
		{"steering c", attentionSteeringTurn("delegate:c", "charlie")},
	}
	for _, step := range steps {
		appendAttentionTurns(t, writer, step.turn)
		requireCursorMatchesFullFold(t, &cursor, path, sessionID, step.name)
		requireCursorMatchesFullFold(t, &cursor, path, sessionID, step.name+" unchanged")
	}
	var restarted Cursor
	requireCursorMatchesFullFold(t, &restarted, path, sessionID, "fresh cursor after restart")
}

// A fold returned earlier stays what it was: extending the cursor must not
// write through into maps or slices a caller still holds.
func TestDelegateAttentionFoldCursorNeverMutatesAReturnedFold(t *testing.T) {
	path, sessionID, writer := newAttentionFoldTranscript(t)
	appendAttentionTurns(t, writer, attentionSteeringTurn("delegate:a", "alpha"))
	var cursor Cursor
	before := requireCursorMatchesFullFold(t, &cursor, path, sessionID, "steering a")
	appendAttentionTurns(t, writer,
		attentionSteeringTurn("delegate:b", "bravo"),
		resolutionTurn("delegate:a", Consumed, 0),
		attentionCommitTurn("call-1", "delivery-1"),
	)
	requireCursorMatchesFullFold(t, &cursor, path, sessionID, "after appends")
	if got := before.PendingIDs(); !reflect.DeepEqual(got, []string{"delegate:a"}) {
		t.Fatalf("earlier fold pending = %v, want [delegate:a]", got)
	}
	if len(before.Order) != 1 || len(before.Content) != 1 || len(before.Turns) != 1 || len(before.DeliveryCommits) != 0 {
		t.Fatalf("earlier fold changed after a later read: %#v", before)
	}
}

// A torn trailing line is not consumed: the cursor resumes at its start once
// it completes, exactly as a full fold picks it up.
func TestDelegateAttentionFoldCursorResumesAtATornTail(t *testing.T) {
	path, sessionID, writer := newAttentionFoldTranscript(t)
	appendAttentionTurns(t, writer, attentionSteeringTurn("delegate:a", "alpha"))
	var cursor Cursor
	requireCursorMatchesFullFold(t, &cursor, path, sessionID, "steering a")
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	line := encodeAttentionEntryLine(t, 1, attentionSteeringTurn("delegate:b", "bravo"))
	appendRaw(t, path, line[:len(line)/2])
	requireCursorMatchesFullFold(t, &cursor, path, sessionID, "torn tail")
	appendRaw(t, path, line[len(line)/2:])
	fold := requireCursorMatchesFullFold(t, &cursor, path, sessionID, "completed tail")
	if !reflect.DeepEqual(fold.PendingIDs(), []string{"delegate:a", "delegate:b"}) {
		t.Fatalf("completed tail pending = %v", fold.PendingIDs())
	}
}

// Each change a pure append cannot produce sends the cursor back to byte
// zero. Every case below is built so a cursor that resumed anyway would
// return a different fold than the full one.
func TestDelegateAttentionFoldCursorRefoldsWhenTheFileIsNotAnAppend(t *testing.T) {
	filler := schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("f", 8*1024)))
	cases := []struct {
		name   string
		mutate func(t *testing.T, path string, dropFrom int64)
	}{
		{"truncated", func(t *testing.T, path string, dropFrom int64) {
			truncateTo(t, path, dropFrom)
		}},
		{"truncated and regrown past the cursor", func(t *testing.T, path string, dropFrom int64) {
			truncateTo(t, path, dropFrom)
			appendRaw(t, path, encodeAttentionEntryLine(t, 2, attentionSteeringTurn("delegate:replacement", strings.Repeat("r", 512))))
		}},
		{"replaced by a file with a rewritten prefix", func(t *testing.T, path string, _ int64) {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			rewritten := bytes.Replace(raw, []byte("alpha"), []byte("alphz"), 1)
			rewritten = append(rewritten, encodeAttentionEntryLine(t, 9, attentionSteeringTurn("delegate:later", "later"))...)
			replacement := path + ".replacement"
			if err := os.WriteFile(replacement, rewritten, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(replacement, path); err != nil {
				t.Fatal(err)
			}
		}},
		{"rewritten prefix with unchanged size and mtime", func(t *testing.T, path string, _ int64) {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, bytes.Replace(data, []byte("alpha"), []byte("alphz"), 1), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
		}},
		{"removed", func(t *testing.T, path string, _ int64) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path, sessionID, writer := newAttentionFoldTranscript(t)
			appendAttentionTurns(t, writer, attentionSteeringTurn("delegate:a", "alpha"), filler)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			dropFrom := info.Size()
			appendAttentionTurns(t, writer, attentionSteeringTurn("delegate:b", "bravo"))
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			var cursor Cursor
			requireCursorMatchesFullFold(t, &cursor, path, sessionID, "before")
			tc.mutate(t, path, dropFrom)
			requireCursorMatchesFullFold(t, &cursor, path, sessionID, "after")
			appendRaw(t, path, encodeAttentionEntryLine(t, 10, attentionSteeringTurn("delegate:next", "next")))
			requireCursorMatchesFullFold(t, &cursor, path, sessionID, "appended after")
		})
	}
}

// Errors are the full fold's errors: a foreign session never resumes, and a
// bad appended entry fails the resumed read just as it fails a full one.
func TestDelegateAttentionFoldCursorReportsTheFullFoldsErrors(t *testing.T) {
	path, sessionID, writer := newAttentionFoldTranscript(t)
	appendAttentionTurns(t, writer, attentionSteeringTurn("delegate:a", "alpha"))
	var cursor Cursor
	requireCursorMatchesFullFold(t, &cursor, path, sessionID, "steering a")
	requireCursorMatchesFullFold(t, &cursor, path, "another-session", "foreign session")
	requireCursorMatchesFullFold(t, &cursor, path, sessionID, "back to the owner")

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	appendAttentionTurns(t, writer, attentionSteeringTurn("delegate:a", "conflicting"))
	requireCursorMatchesFullFold(t, &cursor, path, sessionID, "conflicting content")
	requireCursorMatchesFullFold(t, &cursor, path, sessionID, "conflicting content again")
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	truncateTo(t, path, info.Size())
	requireCursorMatchesFullFold(t, &cursor, path, sessionID, "conflict removed")
	appendRaw(t, path, []byte("{not json}\n"))
	requireCursorMatchesFullFold(t, &cursor, path, sessionID, "undecodable entry")
}

func encodeAttentionEntryLine(t *testing.T, seq int, turn schema.Turn) []byte {
	t.Helper()
	line, err := json.Marshal(transcript.Entry{Kind: "entry", MachineryFlagged: true, Seq: seq, Turn: turn})
	if err != nil {
		t.Fatal(err)
	}
	return append(line, '\n')
}

func appendRaw(t *testing.T, path string, data []byte) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func truncateTo(t *testing.T, path string, size int64) {
	t.Helper()
	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}
}
