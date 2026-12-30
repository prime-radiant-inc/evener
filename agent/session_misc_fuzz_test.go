//go:build evenerfuzz

package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/turn"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/llm/registry"
)

func FuzzSessionMetadataHelpers(f *testing.F) {
	f.Add("  Fix flaky tests!!!  ", "gpt-5", "GPT-5", byte(0))
	f.Add("\"quoted title\"", " claude ", "CLAUDE", byte(1))
	f.Add(strings.Repeat("界", 100), "", "other", byte(2))

	f.Fuzz(func(t *testing.T, text, model, alternate string, mode byte) {
		if len(text) > 16<<10 {
			text = text[:16<<10]
		}
		if len(model) > 256 {
			model = model[:256]
		}
		if len(alternate) > 256 {
			alternate = alternate[:256]
		}
		gotName := sanitizeSessionName(text)
		if gotName != sanitizeSessionName(gotName) {
			t.Fatalf("session-name sanitizer is not idempotent: %q", gotName)
		}
		if utf8.RuneCountInString(gotName) > sessionNameMaxRunes || gotName != strings.TrimSpace(gotName) {
			t.Fatalf("invalid sanitized session name %q", gotName)
		}
		trimmed := trimForSessionNamer(text)
		if !utf8.ValidString(text) && utf8.ValidString(trimmed) {
			// Invalid input may become valid when truncation drops the bad suffix; no
			// stronger UTF-8 relation is valid here.
		} else if utf8.ValidString(text) && !utf8.ValidString(trimmed) {
			t.Fatal("session-namer trimming corrupted valid UTF-8")
		}
		if !strings.Contains(sessionNamerUserPrompt(string(mode), text, ""), trimForSessionNamer(text)) {
			t.Fatal("namer prompt omitted the bounded source text")
		}
		if sessionNameSourceLabel(string(mode)) != normalizeSessionNameSource(string(mode)) {
			t.Fatal("session-name source helpers disagree")
		}
		if _, err := nameSession(context.Background(), nil, nil, string(mode), text, "", nil); err == nil {
			t.Fatal("session namer accepted a nil client")
		}

		rows := []registry.Resolved{{ModelID: alternate, WireID: "alternate"}, {ModelID: model, WireID: "exact"}}
		row, ok := liveModelFor(rows, model)
		if strings.TrimSpace(model) == "" {
			if ok {
				t.Fatalf("empty model unexpectedly matched %+v", row)
			}
		} else if !ok || row.ModelID != model {
			t.Fatalf("exact model match lost: got=(%+v,%v), model=%q", row, ok, model)
		}
		if row, ok := liveModelFor([]registry.Resolved{{ModelID: " normalized "}}, "normalized"); !ok || row.ModelID != " normalized " {
			t.Fatalf("trimmed exact model match lost: (%+v,%v)", row, ok)
		}
		if resolveLiveModelProfile(context.Background(), nil, nil) != nil {
			t.Fatal("nil live-model profile must remain nil")
		}

		recs := make([]*jobstore.JobRecord, 0, wantDetailedStatusTerminalJobs+4)
		recs = append(recs, &jobstore.JobRecord{JobID: "running", Type: jobstore.JobShell, Status: jobstore.StatusRunning})
		for i := 0; i < wantDetailedStatusTerminalJobs+3; i++ {
			recs = append(recs, &jobstore.JobRecord{JobID: string(rune(i + 1)), Type: jobstore.JobShell, Status: jobstore.StatusCompleted, Reason: text})
		}
		kept := jobview.DetailedStatus(recs)
		if len(kept) != wantDetailedStatusTerminalJobs+1 || kept[0].JobID != "running" {
			t.Fatalf("terminal retention mismatch: kept=%d first=%q", len(kept), kept[0].JobID)
		}
		projected := projectJobStatusInfos(kept)
		if len(projected) != len(kept) || projected[0].Status != string(jobstore.StatusRunning) {
			t.Fatalf("job projection mismatch: records=%d projected=%+v", len(kept), projected)
		}

		warning := warningHookMessage(events.WarningData{Message: text})
		if warning != text {
			t.Fatalf("warning rendering mismatch: %q", warning)
		}
		reminder := formatCurrentTaskSteering(taskpkg.Task{ID: int(mode), Description: text, Prompt: alternate}, mode%2 == 0)
		if !strings.HasPrefix(reminder, "<SYSTEM-REMINDER>") || !strings.HasSuffix(reminder, "</SYSTEM-REMINDER>") {
			t.Fatalf("task reminder envelope missing: %q", reminder)
		}
		if taskReminderAllDone(text) == "" {
			t.Fatal("the all-done task reminder must be non-empty")
		}
		eventCh := make(chan events.SessionEvent)
		if got := (&Session{stream: eventStream{queue: eventCh}}).Events(); got != eventCh {
			t.Fatal("Events returned a different channel")
		}
	})
}

func FuzzSessionGoalCompactState(f *testing.F) {
	f.Add(-1, uint8(0), "preserve this")
	f.Add(0, uint8(1), "")
	f.Add(1000, uint8(2), "new instructions")

	f.Fuzz(func(t *testing.T, configured int, kindByte uint8, instructions string) {
		if len(instructions) > 4096 {
			instructions = instructions[:4096]
		}
		kind := EntryKind(int(kindByte) % int(entryKindCount))
		wantCap := configured
		if kind.isContinuation() && (configured < 0 || configured >= goal.GoalTurnMaxRounds) {
			wantCap = goal.GoalTurnMaxRounds
		}
		if got := turn.NewRounds(kind.isContinuation(), configured, 0).Finish(false).Limit; got != configured {
			t.Fatalf("reported limit=%d, want the configured %d", got, configured)
		}
		checkRounds := func(spent, wantCalls int) {
			t.Helper()
			rounds := turn.NewRounds(kind.isContinuation(), configured, spent)
			calls := 0
			_, atLimit, err := rounds.Run(func() turn.RoundResult {
				calls++
				if calls > wantCalls {
					t.Fatalf("extra round with cap=%d spent=%d", wantCap, spent)
				}
				if wantCap < 0 && calls == wantCalls {
					return turn.End("", nil)
				}
				return turn.NextRound()
			})
			if calls != wantCalls || atLimit != (wantCap >= 0) || err != nil {
				t.Fatalf("cap=%d spent=%d: calls=%d want=%d atLimit=%t err=%v", wantCap, spent, calls, wantCalls, atLimit, err)
			}
		}
		if wantCap < 0 {
			checkRounds(0, 4)
		} else {
			checkRounds(wantCap, 0)
			if wantCap > 0 {
				checkRounds(wantCap-1, 1)
			}
		}

		s := &Session{}
		s.setPinnedNote(instructions)
		if got := s.pinnedNote(); got != instructions {
			t.Fatalf("pinned note=%q, want %q", got, instructions)
		}
		_, gen := s.pinnedNoteSnapshot()
		s.mu.Lock()
		s.claimPinnedNoteLocked(gen)
		s.mu.Unlock()
		if got := s.pinnedNote(); got != "" {
			t.Fatalf("claimPinnedNoteLocked left %q", got)
		}

		if err := s.requestForceCompact(instructions); err != nil {
			t.Fatalf("first force request failed: %v", err)
		}
		if err := s.requestForceCompact("second"); err == nil {
			t.Fatal("second force request must be rejected until the first is consumed")
		}
		got, ok := s.takeForceRequest()
		if !ok || got != instructions {
			t.Fatalf("force request consume=(%q,%v), want (%q,true)", got, ok, instructions)
		}
		if got, ok := s.takeForceRequest(); ok || got != "" {
			t.Fatalf("consumed force request repeated as (%q,%v)", got, ok)
		}

		if goalRootShutdown(context.Background(), errors.New("other")) {
			t.Fatal("non-cancellation error classified as root shutdown")
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if goalRootShutdown(ctx, context.Canceled) {
			t.Fatal("ordinary canceled context classified as queued root shutdown")
		}

		goalSession := &Session{}
		kicks := 0
		goalSession.SetKickFunc(func(prompt string) {
			if strings.TrimSpace(prompt) == "" {
				t.Fatal("goal kick prompt is empty")
			}
			kicks++
		})
		started, err := goalSession.SetGoal(context.Background(), instructions)
		if strings.TrimSpace(instructions) == "" {
			if err == nil || started || kicks != 0 {
				t.Fatalf("empty goal result=(%v,%v,kicks=%d)", started, err, kicks)
			}
		} else {
			if err != nil || !started || kicks != 1 {
				t.Fatalf("non-empty goal result=(%v,%v,kicks=%d)", started, err, kicks)
			}
			status, iterations, ok := goalSession.GoalStatus()
			if !ok || status != "active" || iterations != 0 || len(goalSession.getOrCreateGoalStore().CompactionSteering()) != 1 {
				t.Fatalf("active goal projection=(%q,%d,%v)", status, iterations, ok)
			}
			if prompt, ok := goalSession.getOrCreateGoalStore().CurrentContinuation(); !ok || strings.TrimSpace(prompt) == "" {
				t.Fatalf("active continuation=(%q,%v)", prompt, ok)
			}
			if err := goalSession.ClearGoal(); err != nil {
				t.Error(err)
			}
			if _, _, ok := goalSession.GoalStatus(); ok {
				t.Fatal("cleared goal remained visible")
			}
		}
	})
}
