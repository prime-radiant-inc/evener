package notes_test

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/sessiontest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/appwire"
)

func TestMain(m *testing.M) {
	sessiontest.Main(m)
}

func newNotesSession(t *testing.T, stateDir string) *agent.Session {
	t.Helper()
	client, _ := agenttest.OpenAIClient()
	s, err := agent.NewSession(client, provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), agent.SessionConfig{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestSetHumanNoteClampThenCompares(t *testing.T) {
	t.Parallel()
	s := newNotesSession(t, "")
	long := strings.Repeat("界", 2000)
	for i, tc := range []struct {
		input, want string
		projection  appwire.MutationProjectionState
	}{
		{"  hello   world  ", "hello world", appwire.MutationProjectionPending},
		{"hello world", "hello world", appwire.MutationProjectionRemoved},
		{long, strings.Repeat("界", 1000), appwire.MutationProjectionPending},
		{long, strings.Repeat("界", 1000), appwire.MutationProjectionRemoved},
		{"", "", appwire.MutationProjectionPending},
	} {
		response, err := s.SetHumanNote(fmt.Sprintf("save-%d", i), tc.input)
		if err != nil {
			t.Fatal(err)
		}
		if response.Note != tc.want || response.Receipt.ProjectionState != tc.projection {
			t.Fatalf("save %d = %+v", i, response)
		}
	}
}

// Overlapping writes with distinct IDs serialize through publication, so the
// last emission must match the committed note.
func TestConcurrentNotesDistinctIDsConvergeInStoreOrder(t *testing.T) {
	t.Parallel()
	s := newNotesSession(t, "")
	const writers = 8
	var wg sync.WaitGroup
	for i := range writers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			note := strings.Repeat(string(rune('a'+i)), i+1)
			if _, err := s.SetHumanNote("outer-g1-"+string(rune('a'+i)), note); err != nil {
				t.Errorf("save %q: %v", note, err)
			}
		}(i)
	}
	wg.Wait()
	var payloads []string
drain:
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				t.Fatal("event stream closed during saves")
			}
			if ev.Kind != events.EventNotesUpdated {
				continue
			}
			data, ok := ev.Data.(events.NotesUpdatedData)
			if !ok {
				t.Fatalf("NOTES_UPDATED payload = %T", ev.Data)
			}
			payloads = append(payloads, data.HumanNote)
		default:
			break drain
		}
	}
	current := s.Meta().HumanNote
	if len(payloads) == 0 {
		t.Fatalf("no NOTES_UPDATED events emitted for %d saves", writers)
	}
	last := payloads[len(payloads)-1]
	if last != current {
		t.Fatalf("last emitted note = %q, stored = %q: stale publish won", last, current)
	}
}

// TestRemoveSessionURLUnknownIDRejects verifies an unknown entry id on a
// fresh outer ID stays an InvalidParams error (not a journaled success).
func TestRemoveSessionURLUnknownIDRejects(t *testing.T) {
	t.Parallel()
	s := newNotesSession(t, "")
	if removed, err := s.RemoveSessionURL("outer-fresh", "nonexistent"); removed || err == nil {
		t.Fatalf("unknown remove = %v, %v; want false, error", removed, err)
	} else if wire, ok := errors.AsType[appwire.WireError](err); !ok || wire.Code != appwire.CodeInvalidParams {
		t.Fatalf("unknown remove err = %v, want unknown-ID error", err)
	}
}

// The unknown-id error echoes the caller's id back through the RPC, and the TUI
// renders RPC errors in the transcript, so the echo must not carry control
// sequences either.
func TestUnknownURLRemoveIDErrorCannotDriveATerminal(t *testing.T) {
	t.Parallel()
	s := newNotesSession(t, "")
	const id = "\x1b]0;owned\x07"
	removed, err := s.RemoveSessionURL("outer-control-id", id)
	if removed || err == nil {
		t.Fatalf("unknown remove = %v, %v; want false, error", removed, err)
	}
	if wire, ok := errors.AsType[appwire.WireError](err); !ok || wire.Code != appwire.CodeInvalidParams || !strings.Contains(err.Error(), strconv.Quote(id)) {
		t.Fatalf("error %q does not name the unknown id", err.Error())
	}
	for _, r := range err.Error() {
		if unicode.IsControl(r) {
			t.Fatalf("unknown-id error = %q carries control rune %U", err.Error(), r)
		}
	}
}
