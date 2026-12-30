//go:build unix

package server

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// shellGate holds a shell call open until the test releases it.
type shellGate struct {
	command string
	fifo    *os.File
}

func newShellGate(t *testing.T, dir, name string) shellGate {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	// Open for reading too, so neither the open nor a release waits for the
	// shell, and a released line stays until the shell reads it.
	fifo, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fifo.Close() })
	return shellGate{command: "read line < " + name, fifo: fifo}
}

func (g shellGate) release(t *testing.T) {
	t.Helper()
	if _, err := g.fifo.WriteString("go\n"); err != nil {
		t.Fatal(err)
	}
}

func (g shellGate) call(id string) llm.ContentPart {
	return parityCall(id, "shell", map[string]any{"command": g.command, "intent": "wait"})
}

// callOnScreen is where a client that opens the thread now finds a call: its
// recorded rows, and its live tool states.
type callOnScreen struct {
	rows []appwire.ThreadItem
	live []appwire.OverlayItem
}

func readCall(t *testing.T, ps *paritySession, callID string) callOnScreen {
	t.Helper()
	read := readWholeThread(t, ps.srv, ps.sess.ID())
	var on callOnScreen
	for _, turn := range read.Thread.Turns {
		for _, item := range turn.Items {
			if item.CallID == callID && item.Type == "commandExecution" {
				on.rows = append(on.rows, item)
			}
		}
	}
	for _, item := range read.Overlay {
		if item.Kind == appwire.OverlayTool && item.CallID == callID {
			on.live = append(on.live, item)
		}
	}
	return on
}

// runningRow is the recorded row of a running call, which its one live state
// must name: a client draws a live state that names no row as a second call.
func runningRow(t *testing.T, ps *paritySession, callID string) string {
	t.Helper()
	on := readCall(t, ps, callID)
	if len(on.rows) == 0 || len(on.live) != 1 {
		t.Fatalf("running call %s has %d rows and %d live states, want a row and one live state", callID, len(on.rows), len(on.live))
	}
	row := on.rows[len(on.rows)-1]
	if row.TranscriptKey == "" || on.live[0].HistoryKey != row.TranscriptKey {
		t.Fatalf("running call %s is live as %q, want its row %q", callID, on.live[0].HistoryKey, row.TranscriptKey)
	}
	if row.CompletedAtEntry != 0 {
		t.Fatalf("running call %s has a settled row %+v", callID, row)
	}
	return row.TranscriptKey
}

func TestARunningCallKeepsItsRowThroughACompaction(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// before runs ahead of the round under test's calls.
		before []func(llm.Request) (llm.Response, error)
		// during runs while the first call runs and the second waits for it.
		during func(*testing.T, *agent.Session)
		// rows is how many calls of the turn used the first call's id.
		rows int
	}{{
		name: "asked for while the calls run",
		during: func(t *testing.T, sess *agent.Session) {
			if err := sess.Compact(ctx); err != nil {
				t.Fatal(err)
			}
		},
		rows: 1,
	}, {
		// The session folds on its own only between model calls, so its copies
		// are of settled calls, whose ids a provider can use again.
		name: "automatic, ahead of calls that reuse a settled call's id",
		before: []func(llm.Request) (llm.Response, error){
			step(parityResponse(parityCall("call_0", "shell", map[string]any{"command": "true", "intent": "settle"}))),
			func(llm.Request) (llm.Response, error) {
				return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "blocked by the content filter", nil, nil)
			},
		},
		during: func(*testing.T, *agent.Session) {},
		rows:   2,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			sess, script, workDir, stateDir := newScriptedSession(t)
			ps := bridgeParitySession(t, sess, stateDir)
			t.Cleanup(func() { ps.close(t) })
			for _, text := range []string{"one", "two", "three"} {
				script.script(step(parityCommunicate("comm-"+text, text, true)))
				if _, err := sess.ProcessInput(ctx, text, nil); err != nil {
					t.Fatal(err)
				}
			}

			gates := []shellGate{newShellGate(t, workDir, "gate-0"), newShellGate(t, workDir, "gate-1")}
			script.script(tc.before...)
			script.script(
				step(parityResponse(gates[0].call("call_0"), gates[1].call("call_1"))),
				step(parityCommunicate("comm-done", "done", true)),
			)
			processed := make(chan error, 1)
			go func() {
				_, err := sess.ProcessInput(ctx, "run", nil)
				processed <- err
			}()
			started := func(callID string) {
				ps.await(t, events.EventToolCallStart, func(ev events.SessionEvent) bool {
					data, ok := ev.Data.(events.ToolCallStartData)
					return ok && data.CallID == callID
				})
			}
			for range tc.rows {
				started("call_0")
			}
			first := runningRow(t, ps, "call_0")
			tc.during(t, sess)
			if !hasFoldCopy(t, sess) {
				t.Fatal("the compaction recorded no copies")
			}
			if got := runningRow(t, ps, "call_0"); got != first {
				t.Fatalf("the running call moved from row %q to %q", first, got)
			}
			gates[0].release(t)
			started("call_1")
			second := runningRow(t, ps, "call_1")
			gates[1].release(t)
			if err := <-processed; err != nil {
				t.Fatal(err)
			}
			ps.await(t, events.EventSessionEnd, nil)

			for callID, want := range map[string]struct {
				key  string
				rows int
			}{"call_0": {first, tc.rows}, "call_1": {second, 1}} {
				on := readCall(t, ps, callID)
				if len(on.live) != 0 || len(on.rows) != want.rows {
					t.Fatalf("settled call %s has %d rows and %d live states, want %d and none", callID, len(on.rows), len(on.live), want.rows)
				}
				row := on.rows[len(on.rows)-1]
				if row.TranscriptKey != want.key || row.CompletedAtEntry == 0 || row.Status != appwire.TurnStatusCompleted {
					t.Fatalf("settled call %s is row %q, status %q, completed at %v; want its first row %q completed", callID, row.TranscriptKey, row.Status, row.CompletedAtEntry, want.key)
				}
			}
		})
	}
}

func hasFoldCopy(t *testing.T, sess *agent.Session) bool {
	t.Helper()
	for _, turn := range transcriptTurns(t, sess.TranscriptPath()) {
		if turn.OriginalOrdinal != nil {
			return true
		}
	}
	return false
}
