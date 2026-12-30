package delivery

import (
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

func TestCovDelegateTranscriptPathFromRef(t *testing.T) {
	t.Parallel()
	// Valid ref with empty projectID.
	stateDir := t.TempDir()
	path, sessionID, err := DelegateTranscriptPathFromRef(stateDir, "local:SESS123")
	if err != nil {
		t.Fatalf("valid ref: %v", err)
	}
	if sessionID != "SESS123" {
		t.Fatalf("sessionID = %q", sessionID)
	}
	wantPath := filepath.Join(stateDir, "sessions", "SESS123.transcript.jsonl")
	if path != wantPath {
		t.Fatalf("path = %q, want %q", path, wantPath)
	}

	// Invalid ref.
	_, _, err = DelegateTranscriptPathFromRef(stateDir, "not-a-ref")
	if err == nil {
		t.Fatal("invalid ref should error")
	}

	// Ref with non-empty projectID → error.
	_, _, err = DelegateTranscriptPathFromRef(stateDir, "proj:project1:SESS123")
	if err == nil {
		t.Fatal("non-empty projectID should error")
	}
}

// TestCovNewQueueEntryID covers NewQueueEntryID.
func TestCovNewQueueEntryID(t *testing.T) {
	t.Parallel()
	id1 := NewQueueEntryID()
	id2 := NewQueueEntryID()
	if id1 == id2 {
		t.Fatal("two IDs should be different")
	}
	if !strings.HasPrefix(id1, "q_") {
		t.Fatalf("id should start with q_, got %q", id1)
	}
}

// Each invalid input is refused before the transcript is opened.
func TestAppendColdDelegateAttentionMessageDurablyWithOpen_InvalidInputs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, sessionID, attentionID string
		message                      llm.Message
	}{
		{"no session ID", "", "attn_1", llm.User("hi")},
		{"no attention ID", "s1", "", llm.User("hi")},
		{"non-user role", "s1", "attn_1", llm.System("hi")},
		{"no content", "s1", "attn_1", llm.Message{Role: llm.RoleUser}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opened := false
			open := func(string, string) (*transcript.Writer, []transcript.Entry, error) {
				opened = true
				return nil, nil, errors.New("opened")
			}
			if _, err := AppendColdAttentionMessage("path", tc.sessionID, tc.attentionID, tc.message, time.Unix(1000, 0).UTC(), open); err == nil || opened {
				t.Fatalf("append = %v, opened the transcript = %t; want a refusal before opening", err, opened)
			}
		})
	}
	if _, err := AppendColdAttentionMessage("path", "s1", "attn_1", llm.User("hi"), time.Unix(1000, 0).UTC(), nil); err == nil {
		t.Fatal("nil opener should error")
	}
}

// A prior release saved a delegate notice durably and lost the delivery
// event; after an upgrade, replay regenerates the notice with new wording
// under the same stable attention ID. The durable notice wins: the append
// reuses it instead of erroring, so restore fills the gap the lost event
// left rather than refusing to boot.
func TestAppendColdDelegateNotificationReusesDurableNoticeOnContentDrift(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const childID = "child"
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: childID})
	const attentionID = "watch:content-drift:reuse"
	childPath := schema.SessionTranscriptPath(dir, childID)
	now := time.Unix(1_700_000_400, 0).UTC()
	if appended, err := AppendColdNotification(childPath, childID, attentionID, "former release wording", now, transcript.OpenWriterForSession); err != nil || !appended {
		t.Fatalf("first append = appended:%t err:%v", appended, err)
	}
	if appended, err := AppendColdNotification(childPath, childID, attentionID, "upgraded release wording", now.Add(time.Minute), transcript.OpenWriterForSession); err != nil || appended {
		t.Fatalf("drifted re-append = appended:%t err:%v, want the durable notice reused", appended, err)
	}
	fold, err := attentionfold.Read(childPath, childID)
	if err != nil {
		t.Fatalf("read drifted attention fold: %v", err)
	}
	if persisted, ok := fold.Content[attentionID]; !ok || !reflect.DeepEqual(persisted, llm.User("former release wording")) {
		t.Fatalf("the durable notice's wording must win over the regenerated one: %+v", persisted)
	}
}
