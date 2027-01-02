package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/frontmatter"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/workspace"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/internal/bundled"
	"primeradiant.com/evener/internal/commitprovenance"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
)

func bareTextResponse(text string, reason string) llm.Response {
	return llm.Response{Message: llm.Assistant(text), Finish: llm.FinishReason{Reason: reason}}
}

func communicateEventsIn(evs []events.SessionEvent) []events.CommunicateData {
	var out []events.CommunicateData
	for _, ev := range evs {
		if ev.Kind == events.EventCommunicate {
			if d, ok := ev.Data.(events.CommunicateData); ok {
				out = append(out, d)
			}
		}
	}
	return out
}

func countAgentMessages(t *testing.T, transcriptPath, turnID string) (total int, texts []string) {
	t.Helper()
	idx, err := transcriptindex.Open(transcriptPath, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := idx.Close(); err != nil {
			t.Error(err)
		}
	}()
	window, err := idx.Latest(40)
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range window.Candidates {
		if candidate.Item.Type != "agentMessage" {
			continue
		}
		if turnID != "" && candidate.Item.TurnID != turnID {
			continue
		}
		total++
		texts = append(texts, candidate.Item.Text)
	}
	return total, texts
}

func TestRootBareTextFallback(t *testing.T) {
	t.Parallel()
	structured, err := provider.WithCommunicateOutputSchema(NewOpenAIProfile("gpt-5.2"), map[string]any{"type": "object", "additionalProperties": true})
	if err != nil {
		t.Fatal(err)
	}
	base := tool.DefCommunicateNamed("communicate")
	defaultOutput := base.Parameters["properties"].(map[string]any)["output"].(map[string]any)
	boundDefault, err := provider.WithCommunicateOutputSchema(NewOpenAIProfile("gpt-5.2"), defaultOutput)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, text   string
		finish       string
		kind         EntryKind
		profile      *provider.Profile
		parent       bool
		liveJob      bool
		wantFallback bool
		wantQuiet    bool
	}{
		{name: "natural stop", text: "Root answer", finish: llm.FinishReasonStop, kind: EntryUserInput, wantFallback: true},
		{name: "truncated", text: "Partial answer", finish: llm.FinishReasonLength, kind: EntryUserInput},
		{name: "empty", finish: llm.FinishReasonStop, kind: EntryUserInput},
		{name: "idle root notification steers", text: "Final notification answer", finish: llm.FinishReasonStop, kind: EntryNotification},
		{name: "root notification with live owned job steers", text: "Waiting on remaining job", finish: llm.FinishReasonStop, kind: EntryNotification, liveJob: true},
		{name: "typed root notification steers", text: "Untyped notification answer", finish: llm.FinishReasonStop, kind: EntryNotification, profile: structured},
		{name: "goal continuation", text: "Continuation prose", finish: llm.FinishReasonStop, kind: EntryContinuation},
		{name: "idle subagent", text: "Idle subagent answer", finish: llm.FinishReasonStop, kind: EntryUserInput, parent: true, wantFallback: true},
		{name: "root user input round 0 with prior live job", text: "Direct answer", finish: llm.FinishReasonStop, kind: EntryUserInput, liveJob: true, wantFallback: true},
		{name: "typed root user input with prior live job steers", text: "Waiting on job", finish: llm.FinishReasonStop, kind: EntryUserInput, profile: structured, liveJob: true},
		{name: "subagent with live owned job", text: "Waiting on job", finish: llm.FinishReasonStop, kind: EntryUserInput, parent: true, liveJob: true, wantQuiet: true},
		{name: "subagent with output schema", text: "Unstructured answer", finish: llm.FinishReasonStop, kind: EntryUserInput, profile: structured, parent: true},
		{name: "explicit default envelope", text: "Untyped answer", finish: llm.FinishReasonStop, kind: EntryUserInput, profile: boundDefault},
		{name: "output schema", text: "Untyped answer", finish: llm.FinishReasonStop, kind: EntryUserInput, profile: structured},
		{name: "allowed decisions", text: "No decision", finish: llm.FinishReasonStop, kind: EntryUserInput, profile: provider.WithAllowedDecisions(NewOpenAIProfile("gpt-5.2"), []string{"approve"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls int
			s := newSession(t, withProfile(tc.profile), withStateDir(t.TempDir()), withSteps(func(llm.Request) llm.Response {
				calls++
				return bareTextResponse(tc.text, tc.finish)
			}, func(llm.Request) llm.Response {
				calls++
				switch tc.name {
				case "explicit default envelope":
					return quietYieldResponse("recovered", `{"content":"Explicit answer","output":{}}`)
				case "output schema", "allowed decisions", "subagent with output schema":
					return quietYieldResponse("recovered", `{"content":"Explicit answer","output":{"decision":"approve"}}`)
				default:
					return agenttest.FinalResponse("Explicit answer")
				}
			}))
			evs, evMu, evDone := collectEvents(s)
			if tc.parent {
				s.cfg.spawn.parentSessionID = "parent"
			}
			if tc.liveJob {
				jobID := "job_live_owned"
				s.jobManager.mu.Lock()
				s.jobManager.runs.Put(job.NewRun(&jobstore.JobRecord{
					JobID:          jobID,
					Type:           jobstore.JobShell,
					Status:         jobstore.StatusRunning,
					OwnerSessionID: s.ID(),
				}, nil, nil))
				s.jobManager.mu.Unlock()
				t.Cleanup(func() {
					s.jobManager.mu.Lock()
					s.jobManager.runs.Remove(jobID)
					s.jobManager.mu.Unlock()
				})
			}
			input := "Question"
			if tc.kind == EntryNotification {
				input = ""
				enqueueCompletedJobNotification(t, s, "last-job")
			}
			got, err := s.ProcessInputKind(tripwireCtx(t), input, nil, tc.kind)
			if tc.wantFallback {
				if err != nil || got != tc.text || calls != 1 || s.State() != SessionIdle {
					t.Fatalf("reply=%q calls=%d state=%v err=%v", got, calls, s.State(), err)
				}
				s.Close()
				<-evDone
				evMu.Lock()
				commEvs := communicateEventsIn(*evs)
				evMu.Unlock()
				if len(commEvs) != 1 || !commEvs[0].EndTurn || commEvs[0].Message != tc.text {
					t.Fatalf("EventCommunicate = %+v, want 1 EndTurn=%q", commEvs, tc.text)
				}
				return
			}
			if tc.wantQuiet {
				if err != nil || got != "" || calls != 1 || s.State() != SessionIdle || !s.quietlyYielded() || s.communicated() {
					t.Fatalf("quiet park reply=%q calls=%d state=%v quiet=%t communicated=%t err=%v",
						got, calls, s.State(), s.quietlyYielded(), s.communicated(), err)
				}
				s.Close()
				<-evDone
				evMu.Lock()
				commEvs := communicateEventsIn(*evs)
				evMu.Unlock()
				if len(commEvs) != 0 {
					t.Fatalf("bare-text quiet park emitted EventCommunicate: %+v", commEvs)
				}
				var sawQuietTurn bool
				for _, turn := range transcriptTurnsOf(t, s) {
					if turn.Kind == schema.TurnAssistant && turn.QuietYield {
						sawQuietTurn = true
					}
				}
				if !sawQuietTurn {
					t.Fatal("bare-text quiet park did not persist QuietYield=true on TurnAssistant")
				}
				return
			}
			if calls != 2 || err != nil || s.State() != SessionIdle {
				t.Fatalf("ineligible reply=%q calls=%d state=%v err=%v", got, calls, s.State(), err)
			}
			if tc.name == "output schema" || tc.name == "allowed decisions" || tc.name == "subagent with output schema" {
				var reply struct{ Message, Decision string }
				if err := json.Unmarshal([]byte(got), &reply); err != nil || reply.Message != "Explicit answer" || reply.Decision != "approve" {
					t.Fatalf("structured reply=%q decode=%v", got, err)
				}
			} else if got != "Explicit answer" {
				t.Fatalf("reply=%q, want the explicit reply", got)
			}
			s.Close()
			<-evDone
			evMu.Lock()
			commEvs := communicateEventsIn(*evs)
			evMu.Unlock()
			if len(commEvs) != 1 || !commEvs[0].EndTurn || commEvs[0].Message != "Explicit answer" {
				t.Fatalf("ineligible bare text leaked or missed EventCommunicate: %+v", commEvs)
			}
		})
	}

	t.Run("steering carrier", func(t *testing.T) {
		t.Parallel()
		var s *Session
		steered := false
		carrierSawSteer := false
		s = newSession(t, withStateDir(t.TempDir()), withSteps(func(llm.Request) llm.Response {
			if !steered {
				steered = true
				if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
					ClientMutationID: "bare-fallback-carrier",
					Input:            []appwire.InputItem{{Type: "text", Text: "CARRIER_STEER_SENTINEL"}},
				}); err != nil {
					t.Errorf("AcceptClientMutationSteer: %v", err)
				}
			}
			return agenttest.FinalResponse("Initial reply")
		}, func(req llm.Request) llm.Response {
			carrierSawSteer = requestContainsText(req, "CARRIER_STEER_SENTINEL")
			return bareTextResponse("Carrier bare answer", llm.FinishReasonStop)
		}, func(llm.Request) llm.Response {
			return agenttest.FinalResponse("Unexpected bare-text retry")
		}))
		if err := s.ensureClientMutationStore(); err != nil {
			t.Fatal(err)
		}
		evs, evMu, evDone := collectEvents(s)
		got, err := s.ProcessInput(tripwireCtx(t), "Question", nil)
		if err != nil || !carrierSawSteer || got != "Initial reply\nCarrier bare answer" || s.State() != SessionIdle {
			t.Fatalf("reply=%q sawSteer=%t state=%v err=%v", got, carrierSawSteer, s.State(), err)
		}
		s.Close()
		<-evDone
		evMu.Lock()
		commEvs := communicateEventsIn(*evs)
		evMu.Unlock()
		if len(commEvs) != 2 || !commEvs[1].EndTurn || commEvs[1].Message != "Carrier bare answer" {
			t.Fatalf("EventCommunicate = %+v, want carrier bare answer emitted", commEvs)
		}
	})

	t.Run("post-quiet notification wake steers", func(t *testing.T) {
		t.Parallel()
		env := newHeldJobEnvironment(t.TempDir())
		var calls int
		s := newSession(t, withEnv(env), withStateDir(t.TempDir()), withSteps(
			func(llm.Request) llm.Response {
				calls++
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "bg-shell",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`),
				})
			},
			func(llm.Request) llm.Response {
				calls++
				return quietYieldResponse("quiet-wait", `{"content":"waiting on go test","next":"log_quietly_and_end_turn"}`)
			},
			func(llm.Request) llm.Response {
				calls++
				return bareTextResponse("Background job completed: summary", llm.FinishReasonStop)
			},
			func(llm.Request) llm.Response {
				calls++
				return agenttest.FinalResponse("Background job completed: summary")
			},
		))
		t.Cleanup(env.releaseJob)
		evs, evMu, evDone := collectEvents(s)
		ctx := tripwireCtx(t)

		got1, err := s.ProcessInput(ctx, "Start background job", nil)
		if err != nil || got1 != "" || !s.quietlyYielded() || s.State() != SessionIdle {
			t.Fatalf("turn 1: reply=%q quiet=%t state=%v err=%v", got1, s.quietlyYielded(), s.State(), err)
		}
		env.releaseJob()
		testwait.Until(t, "background job notification enqueued", func() bool {
			return s.peekNotifications() > 0
		})

		got2, err := s.ProcessInputKind(ctx, "", nil, EntryNotification)
		if err != nil || calls != 4 || got2 != "Background job completed: summary" || s.quietlyYielded() || !s.communicated() || s.State() != SessionIdle {
			t.Fatalf("turn 2: reply=%q calls=%d quiet=%t communicated=%t state=%v err=%v", got2, calls, s.quietlyYielded(), s.communicated(), s.State(), err)
		}
		s.Close()
		<-evDone
		evMu.Lock()
		commEvs := communicateEventsIn(*evs)
		evMu.Unlock()
		if len(commEvs) != 1 || !commEvs[0].EndTurn || commEvs[0].Message != "Background job completed: summary" {
			t.Fatalf("EventCommunicate = %+v, want 1 EndTurn=\"Background job completed: summary\"", commEvs)
		}
		turns := transcriptTurnsOf(t, s)
		noToolSteers := 0
		for _, turn := range turns {
			if turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindNoToolCalls {
				noToolSteers++
			}
			if turn.Kind == schema.TurnAssistant && turn.QuietYield {
				t.Fatalf("unexpected QuietYield on final-notification bare reply: %q", lastAgentText(turn.Message))
			}
		}
		if noToolSteers != 1 {
			t.Fatalf("noToolSteers = %d, want 1", noToolSteers)
		}
	})
}

func TestRootBareTextFallbackNotifiesCommunicateWatches(t *testing.T) {
	t.Parallel()
	t.Run("watch_parent observer receives EventCommunicate", func(t *testing.T) {
		t.Parallel()
		adapter := newMessagingAdapter("OBSERVER-BRIEF")
		allowObserverArm := make(chan struct{})
		observerFrameReq := make(chan llm.Request, 1)
		var rootTurnCount int
		adapter.script("root",
			func(llm.Request) llm.Response {
				rootTurnCount++
				return delegateToolCall("spawn-obs", map[string]any{
					"prompt":       "OBSERVER-BRIEF: watch parent communicate events.",
					"watch_parent": true,
				})
			},
			func(llm.Request) llm.Response {
				rootTurnCount++
				return agenttest.FinalResponse("Observer starting")
			},
			func(llm.Request) llm.Response {
				rootTurnCount++
				return quietYieldResponse("ack-obs-ready", `{"content":"observer ready","next":"log_quietly_and_end_turn"}`)
			},
			func(llm.Request) llm.Response {
				rootTurnCount++
				return bareTextResponse("Root bare answer", llm.FinishReasonStop)
			},
			func(llm.Request) llm.Response {
				rootTurnCount++
				return agenttest.FinalResponse("Unexpected retry")
			},
		)
		adapter.script("OBSERVER-BRIEF",
			func(llm.Request) llm.Response {
				awaitSignal(t, allowObserverArm, "root turn 1 finished")
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "arm-watch",
					Name:      "job_watch",
					Arguments: json.RawMessage(`{"operation":"create","source":"parent","events":["communicate"]}`),
				})
			},
			func(llm.Request) llm.Response {
				return agenttest.FinalResponse("Observer armed")
			},
			func(req llm.Request) llm.Response {
				select {
				case observerFrameReq <- req:
				default:
				}
				return quietYieldResponse("obs-ack", `{"content":"noted","next":"log_quietly_and_end_turn"}`)
			},
		)
		root := newMessagingRoot(t, adapter, nil)
		evs, evMu, evDone := collectEvents(root)
		ctx := tripwireCtx(t)

		if _, err := root.ProcessInput(ctx, "Start observer", nil); err != nil {
			t.Fatalf("setup turn: %v", err)
		}
		close(allowObserverArm)
		testwait.Until(t, "observer watch armed and initial generation idle", func() bool {
			if root.jobManager.watchCount() != 1 || len(rootPendingAttention(root)) != 1 {
				return false
			}
			root.delegateController.mu.Lock()
			defer root.delegateController.mu.Unlock()
			for _, agg := range root.delegateController.durable {
				return !agg.CurrentRunOpen
			}
			return false
		})
		if _, err := root.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
			t.Fatalf("ack observer ready: %v", err)
		}

		got, err := root.ProcessInput(ctx, "Question", nil)
		if err != nil || got != "Root bare answer" || rootTurnCount != 4 || root.State() != SessionIdle {
			t.Fatalf("bare reply=%q calls=%d state=%v err=%v", got, rootTurnCount, root.State(), err)
		}

		var obsReq llm.Request
		select {
		case obsReq = <-observerFrameReq:
		case <-ctx.Done():
			t.Fatal("watch_parent=true observer did not receive watch frame for root bare-text reply")
		}
		if !requestContainsText(obsReq, "kind: communicate") || !requestContainsText(obsReq, "message: Root bare answer") || !requestContainsText(obsReq, "end_turn: true") {
			t.Fatalf("observer request did not carry communicate frame for bare-text reply: %+v", obsReq.Messages)
		}

		testwait.Until(t, "observer attention turn idle", func() bool {
			root.delegateController.mu.Lock()
			defer root.delegateController.mu.Unlock()
			for _, agg := range root.delegateController.durable {
				return !agg.CurrentRunOpen
			}
			return false
		})
		root.Close()
		<-evDone

		evMu.Lock()
		commEvs := communicateEventsIn(*evs)
		evMu.Unlock()
		if len(commEvs) != 2 ||
			!commEvs[0].EndTurn || commEvs[0].Message != "Observer starting" ||
			!commEvs[1].EndTurn || commEvs[1].Message != "Root bare answer" {
			t.Fatalf("EventCommunicate = %+v, want setup reply \"Observer starting\" followed by one EndTurn=\"Root bare answer\"", commEvs)
		}

		var turn2ID string
		turns := transcriptTurnsOf(t, root)
		for _, turn := range turns {
			if turn.Kind == schema.TurnUserInput && strings.Contains(turn.Message.Text(), "Question") {
				turn2ID = turn.TurnID
			}
		}
		if turn2ID == "" {
			t.Fatal("missing TurnUserInput for Question")
		}
		var turn2CommEntries, turn2AcceptedAssistant int
		for _, turn := range turns {
			if turn.TurnID != turn2ID {
				continue
			}
			if turn.Kind == schema.TurnCommunicate {
				turn2CommEntries++
			}
			if turn.Kind == schema.TurnAssistant && turn.AcceptedReply {
				turn2AcceptedAssistant++
			}
		}
		if turn2CommEntries != 0 || turn2AcceptedAssistant != 1 {
			t.Fatalf("Turn 2 TurnCommunicate=%d TurnAssistant{AcceptedReply}=%d, want 0 and 1", turn2CommEntries, turn2AcceptedAssistant)
		}
		msgCount, msgTexts := countAgentMessages(t, root.TranscriptPath(), turn2ID)
		if msgCount != 1 || msgTexts[0] != "Root bare answer" {
			t.Fatalf("transcriptindex Turn 2 agentMessages = %q (count=%d), want [\"Root bare answer\"]", msgTexts, msgCount)
		}
	})

	t.Run("self watch fires and single-turn transcript has zero TurnCommunicate", func(t *testing.T) {
		t.Parallel()
		var watchReq llm.Request
		var calls int
		s := newSession(t, withStateDir(t.TempDir()), withSteps(
			func(llm.Request) llm.Response {
				calls++
				return bareTextResponse("Root bare answer", llm.FinishReasonStop)
			},
			func(req llm.Request) llm.Response {
				calls++
				watchReq = req
				return quietYieldResponse("ack-self-watch", `{"content":"noted","next":"log_quietly_and_end_turn"}`)
			},
		))
		watchRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
			ID:        "watch-self",
			Name:      "job_watch",
			Arguments: json.RawMessage(`{"operation":"create","source":"self","events":["communicate"]}`),
		})
		if watchRes.IsError {
			t.Fatalf("job_watch self: %s", watchRes.Output)
		}
		evs, evMu, evDone := collectEvents(s)
		got, err := s.ProcessInput(tripwireCtx(t), "Question", nil)
		if err != nil || got != "Root bare answer" || s.State() != SessionIdle {
			t.Fatalf("reply=%q err=%v state=%v", got, err, s.State())
		}
		s.Close()
		<-evDone
		evMu.Lock()
		commEvs := communicateEventsIn(*evs)
		evMu.Unlock()
		if len(commEvs) != 1 || !commEvs[0].EndTurn || commEvs[0].Message != "Root bare answer" {
			t.Fatalf("EventCommunicate = %+v, want 1 EndTurn=\"Root bare answer\"", commEvs)
		}
		if calls != 2 || !requestContainsText(watchReq, `reason="event: `+string(events.EventCommunicate)+`"`) {
			t.Fatalf("calls=%d, self watch notification request missing event: %s: %+v", calls, events.EventCommunicate, watchReq.Messages)
		}
		turns := transcriptTurnsOf(t, s)
		if gotComm := len(entriesOfKind(turns, schema.TurnCommunicate)); gotComm != 0 {
			t.Fatalf("TurnCommunicate entries = %d, want 0", gotComm)
		}
		var acceptedAssistants int
		for _, turn := range entriesOfKind(turns, schema.TurnAssistant) {
			if turn.AcceptedReply {
				acceptedAssistants++
			}
		}
		if acceptedAssistants != 1 {
			t.Fatalf("TurnAssistant{AcceptedReply: true} entries = %d, want 1", acceptedAssistants)
		}
		msgCount, msgTexts := countAgentMessages(t, s.TranscriptPath(), "")
		if msgCount != 1 || msgTexts[0] != "Root bare answer" {
			t.Fatalf("transcriptindex agentMessages = %q (count=%d), want [\"Root bare answer\"]", msgTexts, msgCount)
		}
	})

	t.Run("watch provenance preserved for classifySelfInfluenceLocked", func(t *testing.T) {
		t.Parallel()
		s := newSession(t, withStateDir(t.TempDir()), withSteps(
			func(llm.Request) llm.Response {
				return bareTextResponse("Root bare answer", llm.FinishReasonStop)
			},
			func(llm.Request) llm.Response {
				return quietYieldResponse("ack-self-watch", `{"content":"noted","next":"log_quietly_and_end_turn"}`)
			},
		))
		installWatchBelowValidation(t, s.jobManager, watch.Request{
			Target: watch.Caller,
			Events: []string{"communicate"},
			Send:   &watch.Send{To: watch.Caller},
		})
		cfg := onlyWatchConfigForTest(t, s.jobManager)
		const priorDeliveryID = "wd_prior_1"
		s.jobManager.mu.Lock()
		s.jobManager.watchSends.MarkDelivered(priorDeliveryID)
		s.jobManager.mu.Unlock()

		inputProv := provenance.WithWatch(nil, cfg.watchID, cfg.generation, priorDeliveryID, s.ID(), watch.Caller)
		evs, evMu, evDone := collectEvents(s)
		got, err := s.processInputKindWithProvenance(tripwireCtx(t), "Watch follow-up", nil, EntryUserInput, inputProv)
		if err != nil || got != "Root bare answer" {
			t.Fatalf("reply=%q err=%v", got, err)
		}
		s.Close()
		<-evDone

		evMu.Lock()
		var commEv *events.SessionEvent
		for i := range *evs {
			if (*evs)[i].Kind == events.EventCommunicate {
				ev := (*evs)[i]
				commEv = &ev
				break
			}
		}
		evMu.Unlock()
		if commEv == nil {
			t.Fatal("EventCommunicate was not emitted for bare-text reply")
		}
		if !reflect.DeepEqual(commEv.Provenance, inputProv) {
			t.Fatalf("EventCommunicate provenance = %#v, want exact input provenance %#v", commEv.Provenance, inputProv)
		}
		s.jobManager.mu.Lock()
		influence := s.jobManager.classifySelfInfluenceLocked(cfg, commEv.Provenance)
		s.jobManager.mu.Unlock()
		if !influence.self || influence.gradientDepth != 1 || influence.fuseDepth != 1 {
			t.Fatalf("classifySelfInfluenceLocked = %+v, want self=true gradientDepth=1 fuseDepth=1", influence)
		}
		var pendingDepths []int
		for _, jEv := range loadJobStoreEvents(t, s.jobManager) {
			if jEv.Kind == jobstore.EventWatchSendPending && jEv.WatchSend != nil {
				pendingDepths = append(pendingDepths, jEv.WatchSend.SelfInfluenceDepth)
			}
		}
		if len(pendingDepths) == 0 || pendingDepths[0] != 1 {
			t.Fatalf("watch send pending SelfInfluenceDepth = %v, want 1", pendingDepths)
		}
	})
}

func TestRootBareTextFallbackStopHook(t *testing.T) {
	for _, tc := range []struct {
		name, firstResult, want string
		wantCalls               int
		wantAccepted            string
		wantRetrySubstrings     []string
	}{
		{"allow", `{}`, "First draft", 1, "First draft", nil},
		{
			"block",
			`{"decision":"block","reason":"Try again","hookSpecificOutput":{"hookEventName":"Stop","additionalContext":"REQUIRED_NEXT_ACTION_SENTINEL"}}`,
			"Second draft",
			2,
			"Second draft",
			[]string{"REQUIRED_NEXT_ACTION_SENTINEL"},
		},
		{"replace", `{"continue":false,"stopReason":"Replacement"}`, "Replacement", 1, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var retryReq llm.Request
			s := newSession(t, withSteps(func(llm.Request) llm.Response {
				return bareTextResponse("First draft", llm.FinishReasonStop)
			}, func(req llm.Request) llm.Response {
				retryReq = req
				return bareTextResponse("Second draft", llm.FinishReasonStop)
			}, func(llm.Request) llm.Response { return agenttest.FinalResponse("Unexpected retry") }), withStateDir(t.TempDir()))
			stops := 0
			installCommunicateStopHook(s, func() string {
				stops++
				if stops == 1 {
					return tc.firstResult
				}
				return `{}`
			})
			ctx := tripwireCtx(t)
			got, err := s.ProcessInput(ctx, "Question", nil)
			for _, sub := range tc.wantRetrySubstrings {
				if !requestContainsText(retryReq, sub) {
					t.Fatalf("blocked bare-text retry request omitted Stop hook instruction %q (messages=%d)", sub, len(retryReq.Messages))
				}
			}
			if err != nil || got != tc.want || stops != tc.wantCalls || s.State() != SessionIdle {
				t.Fatalf("reply=%q stop calls=%d state=%v err=%v", got, stops, s.State(), err)
			}
			var marked, communicated []string
			raw, err := os.ReadFile(s.TranscriptPath())
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n"))[1:] { // skip header
				entry, err := transcript.DecodeEntry(line)
				if err != nil {
					t.Fatal(err)
				}
				turn := entry.Turn
				if turn.Kind == schema.TurnAssistant && turn.AcceptedReply {
					marked = append(marked, lastAgentText(turn.Message))
				}
				if turn.Kind == schema.TurnCommunicate && turn.Communicate != nil && turn.AcceptedReply {
					communicated = append(communicated, turn.Communicate.Message)
				}
			}
			if tc.wantAccepted != "" && (len(marked) != 1 || marked[0] != tc.wantAccepted || len(communicated) != 0) {
				t.Fatalf("assistant acceptance=%q, communicate=%q", marked, communicated)
			}
			if tc.wantAccepted == "" && (len(marked) != 0 || len(communicated) != 1 || communicated[0] != tc.want) {
				t.Fatalf("assistant acceptance=%q, communicate=%q", marked, communicated)
			}
			if tc.wantCalls == 1 {
				var steerSess *Session
				steered := false
				carrierSawSteer := make(chan struct{})
				steerSess = newSession(t, withSteps(func(llm.Request) llm.Response {
					if !steered {
						steered = true
						if _, err := steerSess.AcceptClientMutationSteer(appwire.TurnSteerParams{
							ClientMutationID: "bare-stop-" + tc.name,
							Input:            []appwire.InputItem{{Type: "text", Text: "BARE_CARRIER_STEER_" + tc.name}},
						}); err != nil {
							t.Errorf("AcceptClientMutationSteer: %v", err)
						}
					}
					return bareTextResponse("First draft", llm.FinishReasonStop)
				}, func(req llm.Request) llm.Response {
					if requestContainsText(req, "BARE_CARRIER_STEER_"+tc.name) {
						close(carrierSawSteer)
					}
					return agenttest.FinalResponse("Carrier handled steer")
				}), withStateDir(t.TempDir()))
				if err := steerSess.ensureClientMutationStore(); err != nil {
					t.Fatal(err)
				}
				steerStops := 0
				installCommunicateStopHook(steerSess, func() string {
					steerStops++
					if steerStops == 1 {
						return tc.firstResult
					}
					return `{}`
				})
				if _, err := steerSess.ProcessInput(ctx, "Question", nil); err != nil {
					t.Fatalf("steerSess ProcessInput: %v", err)
				}
				select {
				case <-carrierSawSteer:
				case <-ctx.Done():
					t.Fatalf("client steer queued during %s bare-text reply did not reach carrier turn", tc.name)
				}
			}
			if tc.name == "replace" {
				var followUpReq llm.Request
				stateDir := t.TempDir()
				repSess := newSession(t, withConfig(SessionConfig{StateDir: stateDir, OpenAIResponsesContinuation: "auto"}), withSteps(func(llm.Request) llm.Response {
					r := bareTextResponse("First draft", llm.FinishReasonStop)
					r.ID = "resp_vetoed_draft"
					return r
				}, func(req llm.Request) llm.Response {
					followUpReq = req
					return bareTextResponse("Follow-up answer", llm.FinishReasonStop)
				}))
				repStops := 0
				installCommunicateStopHook(repSess, func() string {
					repStops++
					if repStops == 1 {
						return `{"continue":false,"stopReason":"Replacement"}`
					}
					return `{}`
				})
				if got, err := repSess.ProcessInput(tripwireCtx(t), "Question", nil); err != nil || got != "Replacement" {
					t.Fatalf("replace setup reply=%q err=%v", got, err)
				}
				if _, err := repSess.ProcessInput(tripwireCtx(t), "What did I receive?", nil); err != nil {
					t.Fatalf("follow-up ProcessInput: %v", err)
				}
				if followUpReq.PreviousResponseID != "" || !requestContainsText(followUpReq, "Replacement") {
					t.Fatalf("follow-up PreviousResponseID=%q hasReplacement=%t, want empty anchor and Replacement in messages", followUpReq.PreviousResponseID, requestContainsText(followUpReq, "Replacement"))
				}
				meta := repSess.Meta()
				repSess.Close()

				var resumedReq llm.Request
				resumedClient := llm.NewClient()
				resumedClient.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
					resumedReq = req
					return bareTextResponse("After resume", llm.FinishReasonStop)
				}))
				resumed, err := RestoreSessionFromMetaWithConfig(resumedClient, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{StateDir: stateDir})
				if err != nil {
					t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
				}
				defer resumed.Close()
				if _, err := resumed.ProcessInput(tripwireCtx(t), "Check after resume", nil); err != nil {
					t.Fatalf("resumed ProcessInput: %v", err)
				}
				if !requestContainsText(resumedReq, "Replacement") {
					t.Fatalf("resumed follow-up omitted Replacement from model history: %+v", resumedReq.Messages)
				}
			}
		})
	}
}

func TestRootBareTextFallbackHookContextFailureIsNotTerminal(t *testing.T) {
	s := newSession(t, withSteps(func(llm.Request) llm.Response {
		return bareTextResponse("Unaccepted draft", llm.FinishReasonStop)
	}), withStateDir(t.TempDir()))
	controller := newRetiringRetirementController(t)
	installCommunicateStopHook(s, func() string {
		// Deny subsequent hook-context admission, not the inbound user turn.
		s.retirementController.Store(controller.retirementController)
		return `{"hookSpecificOutput":{"hookEventName":"Stop","additionalContext":"Required context"}}`
	})
	got, err := s.ProcessInput(tripwireCtx(t), "Question", nil)
	s.retirementController.Store(nil)
	if !errors.Is(err, ErrRetirementUnavailable) || got != "" || s.communicated() {
		t.Fatalf("reply=%q, accepted=%t, error=%v", got, s.communicated(), err)
	}
	idx, err := transcriptindex.Open(s.TranscriptPath(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := idx.Close(); err != nil {
			t.Error(err)
		}
	}()
	window, err := idx.Latest(40)
	if err != nil {
		t.Fatal(err)
	}
	var draft bool
	for _, candidate := range window.Candidates {
		if candidate.Item.Type != "agentMessage" || candidate.Item.Text != "Unaccepted draft" {
			continue
		}
		draft = true
		obs := candidate.Item.Observation
		if obs != nil && obs.TerminalAccepted != nil && *obs.TerminalAccepted {
			t.Error("replay accepted a failed draft")
		}
	}
	if !draft {
		t.Fatal("failed draft was not recorded")
	}
}

func TestRootBareTextFallbackAfterSubagentReportSteers(t *testing.T) {
	t.Parallel()
	adapter := newMessagingAdapter("SUM_CHILD")
	childEntered, releaseChild := make(chan struct{}), make(chan struct{})
	var closeRelease atomic.Bool
	release := func() {
		if closeRelease.CompareAndSwap(false, true) {
			close(releaseChild)
		}
	}
	t.Cleanup(release)
	adapter.script("root",
		func(llm.Request) llm.Response {
			return delegateToolResponse("spawn-1", "SUM_CHILD: compute sum")
		},
		func(llm.Request) llm.Response {
			return quietYieldResponse("quiet-wait", `{"content":"Waiting on subagent","next":"log_quietly_and_end_turn"}`)
		},
		func(llm.Request) llm.Response {
			return bareTextResponse("SUB_SUM=78", llm.FinishReasonStop)
		},
		func(llm.Request) llm.Response {
			return agenttest.FinalResponse("SUB_SUM=78")
		},
	)
	adapter.script("SUM_CHILD", func(llm.Request) llm.Response {
		close(childEntered)
		<-releaseChild
		return agenttest.FinalResponse("SUB_SUM=78")
	})
	s := newMessagingRoot(t, adapter, func(c *SessionConfig) {
		*c = minimalTestSessionConfig(t)
		c.StateDir = t.TempDir()
		c.MaxSubagentDepth = 1
	})
	evs, evMu, evDone := collectEvents(s)
	defer func() {
		release()
		s.Close()
		<-evDone
	}()

	ctx := tripwireCtx(t)
	select {
	case <-func() <-chan struct{} {
		ch := make(chan struct{})
		go func() {
			defer close(ch)
			if out, err := s.ProcessInput(ctx, "Compute sum", nil); err != nil || out != "" || !s.quietlyYielded() {
				t.Errorf("initial turn = (%q, %v) quiet=%t, want quiet yield", out, err, s.quietlyYielded())
			}
		}()
		return ch
	}():
	case <-ctx.Done():
		t.Fatal("initial root turn timed out")
	}
	select {
	case <-childEntered:
	case <-ctx.Done():
		t.Fatal("subagent never started")
	}
	release()
	testwait.Until(t, "subagent completion attention ready for root notification turn", func() bool {
		return !s.hasWorkingSubagent() && s.pendingRootDelegateAttention()
	})

	got, err := s.ProcessInputKind(ctx, "", nil, EntryNotification)
	if err != nil {
		t.Fatalf("notification ProcessInputKind: %v", err)
	}
	if got != "SUB_SUM=78" || s.quietlyYielded() || !s.communicated() || len(adapter.requestsFor("root")) != 4 {
		t.Fatalf("notification outcome got=%q quiet=%t communicated=%t rootReqs=%d, want SUB_SUM=78 / false / true / 4",
			got, s.quietlyYielded(), s.communicated(), len(adapter.requestsFor("root")))
	}

	s.Close()
	<-evDone
	evMu.Lock()
	commEvs := communicateEventsIn(*evs)
	evMu.Unlock()
	if len(commEvs) != 1 || !commEvs[0].EndTurn || commEvs[0].Message != "SUB_SUM=78" {
		t.Fatalf("EventCommunicate = %+v, want 1 EndTurn=\"SUB_SUM=78\"", commEvs)
	}

	var quietAssistants, noToolSteers int
	for _, turn := range transcriptTurnsOf(t, s) {
		switch turn.Kind {
		case schema.TurnAssistant:
			if turn.QuietYield {
				quietAssistants++
			}
		case schema.TurnSteering:
			if turn.SteeringKind == events.SteeringKindNoToolCalls {
				noToolSteers++
			}
		}
	}
	if quietAssistants != 0 || noToolSteers != 1 {
		t.Fatalf("transcript quietAssistants=%d noToolSteers=%d, want 0/1",
			quietAssistants, noToolSteers)
	}
}

func TestRootBareTextFallbackArmedWatchSteers(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	s := newSession(t, withStateDir(t.TempDir()), withSteps(
		func(llm.Request) llm.Response {
			calls.Add(1)
			return bareTextResponse("Checking watch status", llm.FinishReasonStop)
		},
		func(llm.Request) llm.Response {
			calls.Add(1)
			return agenttest.FinalResponse("Done")
		},
	))
	if _, err := s.jobManager.configureWatch(watch.Request{Target: watch.Caller, Source: "self", AfterSeconds: 3600}); err != nil {
		t.Fatal(err)
	}
	enqueueCompletedJobNotification(t, s, "watch-wake-job")

	got, err := s.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification)
	if err != nil {
		t.Fatalf("ProcessInputKind: %v", err)
	}
	if got != "Done" || calls.Load() != 2 || s.quietlyYielded() {
		t.Fatalf("got=%q calls=%d quiet=%t, want Done / 2 / false", got, calls.Load(), s.quietlyYielded())
	}
	var quietAssistants, noToolSteers int
	for _, turn := range transcriptTurnsOf(t, s) {
		switch turn.Kind {
		case schema.TurnAssistant:
			if turn.QuietYield {
				quietAssistants++
			}
		case schema.TurnSteering:
			if turn.SteeringKind == events.SteeringKindNoToolCalls {
				noToolSteers++
			}
		}
	}
	if quietAssistants != 0 || noToolSteers != 1 {
		t.Fatalf("quietAssistants=%d noToolSteers=%d, want 0/1", quietAssistants, noToolSteers)
	}
}

func TestRootBareTextFallbackOneShotPostReplyDrainNotificationParksQuietly(t *testing.T) {
	t.Parallel()
	for _, viaTool := range []bool{true, false} {
		name := "after_bare_reply"
		if viaTool {
			name = "after_communicate_reply"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			adapter := newMessagingAdapter("DRAIN_CHILD")
			childEntered, releaseChild := make(chan struct{}), make(chan struct{})
			var closeRelease atomic.Bool
			release := func() {
				if closeRelease.CompareAndSwap(false, true) {
					close(releaseChild)
				}
			}
			t.Cleanup(release)
			if viaTool {
				adapter.script("root",
					func(llm.Request) llm.Response {
						return delegateToolResponse("spawn-1", "DRAIN_CHILD: background work")
					},
					func(llm.Request) llm.Response {
						return agenttest.FinalResponse("REPORT_A")
					},
					func(llm.Request) llm.Response {
						return bareTextResponse("housekeeping", llm.FinishReasonStop)
					},
				)
			} else {
				adapter.script("root",
					func(llm.Request) llm.Response {
						return bareTextResponse("REPORT_A", llm.FinishReasonStop)
					},
					func(llm.Request) llm.Response {
						return bareTextResponse("housekeeping", llm.FinishReasonStop)
					},
				)
			}
			adapter.script("DRAIN_CHILD", func(llm.Request) llm.Response {
				close(childEntered)
				<-releaseChild
				return agenttest.FinalResponse("child finished")
			})
			s := newMessagingRoot(t, adapter, func(c *SessionConfig) {
				*c = minimalTestSessionConfig(t)
				c.StateDir = t.TempDir()
				c.MaxSubagentDepth = 1
				c.TurnEndsProcess = true
			})
			evs, evMu, evDone := collectEvents(s)
			defer func() {
				release()
				s.Close()
				<-evDone
			}()

			ctx := tripwireCtx(t)
			if out, err := s.ProcessInput(ctx, "Start work and reply", nil); err != nil || out != "REPORT_A" {
				t.Fatalf("initial turn = (%q, %v), want REPORT_A", out, err)
			}
			if viaTool {
				select {
				case <-childEntered:
				case <-ctx.Done():
					t.Fatal("subagent never started")
				}
				release()
				testwait.Until(t, "subagent completion attention ready for root notification turn", func() bool {
					return !s.hasWorkingSubagent() && s.pendingRootDelegateAttention()
				})
			} else {
				enqueueCompletedJobNotification(t, s, "trailing-job")
			}

			got, err := s.ProcessInputKind(ctx, "", nil, EntryNotification)
			if err != nil {
				t.Fatalf("notification ProcessInputKind: %v", err)
			}
			if got != "" || !s.quietlyYielded() || s.communicated() {
				t.Fatalf("post-reply notification got=%q quiet=%t communicated=%t, want \"\" / true / false",
					got, s.quietlyYielded(), s.communicated())
			}

			s.Close()
			<-evDone
			evMu.Lock()
			commEvs := communicateEventsIn(*evs)
			evMu.Unlock()
			if len(commEvs) != 1 || commEvs[0].Message != "REPORT_A" {
				t.Fatalf("EventCommunicate = %+v, want only REPORT_A", commEvs)
			}
		})
	}
}

func TestRootBareTextFallbackInteractivePostReplyNotificationSteers(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	s := newSession(t, withStateDir(t.TempDir()), withSteps(
		func(llm.Request) llm.Response {
			calls.Add(1)
			return agenttest.FinalResponse("Scheduled.")
		},
		func(llm.Request) llm.Response {
			calls.Add(1)
			return bareTextResponse("Reminder: check deploy", llm.FinishReasonStop)
		},
		func(llm.Request) llm.Response {
			calls.Add(1)
			return agenttest.FinalResponse("Reminder: check deploy")
		},
	))
	evs, evMu, evDone := collectEvents(s)
	ctx := tripwireCtx(t)
	if out, err := s.ProcessInput(ctx, "Remind me in a bit", nil); err != nil || out != "Scheduled." {
		t.Fatalf("initial confirmation = (%q, %v), want Scheduled.", out, err)
	}

	// A one-shot timer or completed notification fires and retires before the
	// wake runs, leaving zero wakeable work at the notification boundary.
	enqueueCompletedJobNotification(t, s, "one-shot-timer")
	got, err := s.ProcessInputKind(ctx, "", nil, EntryNotification)
	if err != nil {
		t.Fatalf("notification ProcessInputKind: %v", err)
	}
	if got != "Reminder: check deploy" || calls.Load() != 3 || s.quietlyYielded() || !s.communicated() {
		t.Fatalf("interactive notification got=%q calls=%d quiet=%t communicated=%t, want Reminder: check deploy / 3 / false / true",
			got, calls.Load(), s.quietlyYielded(), s.communicated())
	}

	s.Close()
	<-evDone
	evMu.Lock()
	commEvs := communicateEventsIn(*evs)
	evMu.Unlock()
	if len(commEvs) != 2 || commEvs[0].Message != "Scheduled." || commEvs[1].Message != "Reminder: check deploy" {
		t.Fatalf("EventCommunicate = %+v, want [Scheduled., Reminder: check deploy]", commEvs)
	}
	for _, turn := range transcriptTurnsOf(t, s) {
		if turn.Kind == schema.TurnAssistant && turn.QuietYield {
			t.Fatalf("interactive post-reply reminder was misparked as QuietYield")
		}
	}
}

func TestRootBareTextFallbackUserInputRound0WithEarlierBackgroundJob(t *testing.T) {
	t.Parallel()
	t.Run("round_0_unrelated_user_input_delivers_reply", func(t *testing.T) {
		t.Parallel()
		env := newHeldJobEnvironment(t.TempDir())
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "bg-shell",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`),
				})
			},
			func(llm.Request) llm.Response {
				return quietYieldResponse("quiet-1", `{"content":"waiting on background shell","next":"log_quietly_and_end_turn"}`)
			},
			func(llm.Request) llm.Response {
				return bareTextResponse("4", llm.FinishReasonStop)
			},
		)
		s := newSession(t, withEnv(env), withAdapter(adapter), withStateDir(t.TempDir()))
		t.Cleanup(func() { releaseHeldJobs(t, env, s) })
		evs, evMu, evDone := collectEvents(s)
		ctx := tripwireCtx(t)

		if out, err := s.ProcessInput(ctx, "Start long build", nil); err != nil || out != "" || !s.quietlyYielded() {
			t.Fatalf("turn 1 = (%q, %v) quiet=%t, want quiet yield", out, err, s.quietlyYielded())
		}
		got, err := s.ProcessInput(ctx, "What is 2+2?", nil)
		if err != nil || got != "4" || !s.communicated() || s.quietlyYielded() || len(adapter.Requests()) != 3 {
			t.Fatalf("turn 2 got=%q communicated=%t quiet=%t reqs=%d err=%v, want \"4\" / true / false / 3 / nil",
				got, s.communicated(), s.quietlyYielded(), len(adapter.Requests()), err)
		}
		releaseHeldJobs(t, env, s)
		s.Close()
		<-evDone
		evMu.Lock()
		commEvs := communicateEventsIn(*evs)
		evMu.Unlock()
		if len(commEvs) != 1 || !commEvs[0].EndTurn || commEvs[0].Message != "4" {
			t.Fatalf("EventCommunicate = %+v, want [EndTurn=\"4\"]", commEvs)
		}
		var sawAccepted, sawQuiet bool
		for _, turn := range transcriptTurnsOf(t, s) {
			if turn.Kind == schema.TurnAssistant {
				if turn.AcceptedReply && lastAgentText(turn.Message) == "4" {
					sawAccepted = true
				}
				if turn.QuietYield && lastAgentText(turn.Message) == "4" {
					sawQuiet = true
				}
			}
		}
		if !sawAccepted || sawQuiet {
			t.Fatalf("turn 2 assistant flags sawAccepted=%t sawQuiet=%t, want true/false", sawAccepted, sawQuiet)
		}
	})

	t.Run("round_1_after_starting_job_delivers_reply", func(t *testing.T) {
		t.Parallel()
		env := newHeldJobEnvironment(t.TempDir())
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "bg-shell",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`),
				})
			},
			func(llm.Request) llm.Response {
				return bareTextResponse("Started job_123", llm.FinishReasonStop)
			},
		)
		s := newSession(t, withEnv(env), withAdapter(adapter), withStateDir(t.TempDir()))
		t.Cleanup(func() { releaseHeldJobs(t, env, s) })
		evs, evMu, evDone := collectEvents(s)
		ctx := tripwireCtx(t)

		got, err := s.ProcessInput(ctx, "Start a background build and tell me its job ID", nil)
		if err != nil || got != "Started job_123" || !s.communicated() || s.quietlyYielded() || len(adapter.Requests()) != 2 {
			t.Fatalf("got=%q communicated=%t quiet=%t reqs=%d err=%v, want \"Started job_123\" / true / false / 2 / nil",
				got, s.communicated(), s.quietlyYielded(), len(adapter.Requests()), err)
		}
		releaseHeldJobs(t, env, s)
		s.Close()
		<-evDone
		evMu.Lock()
		commEvs := communicateEventsIn(*evs)
		evMu.Unlock()
		if len(commEvs) != 1 || !commEvs[0].EndTurn || commEvs[0].Message != "Started job_123" {
			t.Fatalf("EventCommunicate = %+v, want [EndTurn=\"Started job_123\"]", commEvs)
		}
		var sawAccepted, sawQuiet bool
		for _, turn := range transcriptTurnsOf(t, s) {
			if turn.Kind == schema.TurnAssistant && lastAgentText(turn.Message) == "Started job_123" {
				sawAccepted = turn.AcceptedReply
				sawQuiet = turn.QuietYield
			}
		}
		if !sawAccepted || sawQuiet {
			t.Fatalf("assistant flags sawAccepted=%t sawQuiet=%t, want true/false", sawAccepted, sawQuiet)
		}
	})

	t.Run("round_1_foreground_tool_with_earlier_job_delivers_reply", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.txt")
		if err := os.WriteFile(cfgPath, []byte("port=9180\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		env := newHeldJobEnvironment(dir)
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "bg-shell",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`),
				})
			},
			func(llm.Request) llm.Response {
				return quietYieldResponse("quiet-1", `{"content":"waiting on background shell","next":"log_quietly_and_end_turn"}`)
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "read-cfg",
					Name:      "read_file",
					Arguments: json.RawMessage(`{"file_path":` + mustJSONString(cfgPath) + `,"intent":"Reading config"}`),
				})
			},
			func(llm.Request) llm.Response {
				return bareTextResponse("Port 9180.", llm.FinishReasonStop)
			},
		)
		s := newSession(t, withEnv(env), withAdapter(adapter), withStateDir(t.TempDir()))
		t.Cleanup(func() { releaseHeldJobs(t, env, s) })
		evs, evMu, evDone := collectEvents(s)
		ctx := tripwireCtx(t)

		if out, err := s.ProcessInput(ctx, "Start long build", nil); err != nil || out != "" || !s.quietlyYielded() {
			t.Fatalf("turn 1 = (%q, %v) quiet=%t, want quiet yield", out, err, s.quietlyYielded())
		}
		got, err := s.ProcessInput(ctx, "Which port is configured?", nil)
		if err != nil || got != "Port 9180." || !s.communicated() || s.quietlyYielded() || len(adapter.Requests()) != 4 {
			t.Fatalf("turn 2 got=%q communicated=%t quiet=%t reqs=%d err=%v, want \"Port 9180.\" / true / false / 4 / nil",
				got, s.communicated(), s.quietlyYielded(), len(adapter.Requests()), err)
		}
		releaseHeldJobs(t, env, s)
		s.Close()
		<-evDone
		evMu.Lock()
		commEvs := communicateEventsIn(*evs)
		evMu.Unlock()
		if len(commEvs) != 1 || !commEvs[0].EndTurn || commEvs[0].Message != "Port 9180." {
			t.Fatalf("EventCommunicate = %+v, want [EndTurn=\"Port 9180.\"]", commEvs)
		}
		var sawAccepted, sawQuiet bool
		for _, turn := range transcriptTurnsOf(t, s) {
			if turn.Kind == schema.TurnAssistant && lastAgentText(turn.Message) == "Port 9180." {
				sawAccepted = turn.AcceptedReply
				sawQuiet = turn.QuietYield
			}
		}
		if !sawAccepted || sawQuiet {
			t.Fatalf("turn 2 assistant flags sawAccepted=%t sawQuiet=%t, want true/false", sawAccepted, sawQuiet)
		}
	})

	t.Run("typed_root_foreground_tool_with_earlier_job_steers", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.txt")
		if err := os.WriteFile(cfgPath, []byte("port=9180\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		structured, err := provider.WithCommunicateOutputSchema(NewOpenAIProfile("gpt-5.2"), map[string]any{"type": "object", "additionalProperties": true})
		if err != nil {
			t.Fatal(err)
		}
		env := newHeldJobEnvironment(dir)
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "bg-shell",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`),
				})
			},
			func(llm.Request) llm.Response {
				return quietYieldResponse("quiet-1", `{"content":"waiting on background shell","next":"log_quietly_and_end_turn"}`)
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "read-cfg",
					Name:      "read_file",
					Arguments: json.RawMessage(`{"file_path":` + mustJSONString(cfgPath) + `,"intent":"Reading config"}`),
				})
			},
			func(llm.Request) llm.Response {
				return bareTextResponse("Port 9180.", llm.FinishReasonStop)
			},
			func(llm.Request) llm.Response {
				return quietYieldResponse("typed-reply", `{"content":"Port 9180.","output":{"port":9180}}`)
			},
		)
		s := newSession(t, withProfile(structured), withEnv(env), withAdapter(adapter), withStateDir(t.TempDir()))
		t.Cleanup(func() { releaseHeldJobs(t, env, s) })
		ctx := tripwireCtx(t)

		if out, err := s.ProcessInput(ctx, "Start long build", nil); err != nil || out != "" || !s.quietlyYielded() {
			t.Fatalf("turn 1 = (%q, %v) quiet=%t, want quiet yield", out, err, s.quietlyYielded())
		}
		got, err := s.ProcessInput(ctx, "Which port is configured?", nil)
		if err != nil || !strings.Contains(got, "9180") || !s.communicated() || s.quietlyYielded() || len(adapter.Requests()) != 5 {
			t.Fatalf("turn 2 got=%q communicated=%t quiet=%t reqs=%d err=%v, want port 9180 / true / false / 5 / nil",
				got, s.communicated(), s.quietlyYielded(), len(adapter.Requests()), err)
		}
		var noToolSteers int
		for _, turn := range transcriptTurnsOf(t, s) {
			if turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindNoToolCalls {
				noToolSteers++
			}
			if turn.Kind == schema.TurnAssistant && turn.QuietYield && lastAgentText(turn.Message) == "Port 9180." {
				t.Fatal("typed root foreground reply was wrongly parked as QuietYield")
			}
		}
		if noToolSteers != 1 {
			t.Fatalf("noToolSteers = %d, want 1", noToolSteers)
		}
	})

	t.Run("round_1_starts_second_job_while_first_runs_delivers_reply", func(t *testing.T) {
		t.Parallel()
		env := newTwoShellDrainEnvironment(t.TempDir())
		adapter := newFakeAdapter("openai",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "bg-shell-1",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"go test ./agent","mode":"background"}`),
				})
			},
			func(llm.Request) llm.Response {
				return quietYieldResponse("quiet-1", `{"content":"waiting on first shell","next":"log_quietly_and_end_turn"}`)
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "bg-shell-2",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"go test ./server","mode":"background"}`),
				})
			},
			func(llm.Request) llm.Response {
				return bareTextResponse("Started second job.", llm.FinishReasonStop)
			},
		)
		s := newSession(t, withEnv(env), withAdapter(adapter), withStateDir(t.TempDir()))
		releaseJobs := func() {
			env.finishFirst()
			env.finishSecond()
			waitForAllJobsSettled(t, s.jobManager)
		}
		t.Cleanup(releaseJobs)
		evs, evMu, evDone := collectEvents(s)
		ctx := tripwireCtx(t)

		if out, err := s.ProcessInput(ctx, "Start first build", nil); err != nil || out != "" || !s.quietlyYielded() {
			t.Fatalf("turn 1 = (%q, %v) quiet=%t, want quiet yield", out, err, s.quietlyYielded())
		}
		got, err := s.ProcessInput(ctx, "Start second build", nil)
		if err != nil || got != "Started second job." || s.quietlyYielded() || !s.communicated() || len(adapter.Requests()) != 4 {
			t.Fatalf("turn 2 got=%q quiet=%t communicated=%t reqs=%d err=%v, want \"Started second job.\" / false / true / 4 / nil",
				got, s.quietlyYielded(), s.communicated(), len(adapter.Requests()), err)
		}
		releaseJobs()
		s.Close()
		<-evDone
		evMu.Lock()
		commEvs := communicateEventsIn(*evs)
		evMu.Unlock()
		if len(commEvs) != 1 || !commEvs[0].EndTurn || commEvs[0].Message != "Started second job." {
			t.Fatalf("EventCommunicate = %+v, want [EndTurn=\"Started second job.\"]", commEvs)
		}
	})
}

func TestQuietYieldRenamedResultToolHasNoProjectedToolCard(t *testing.T) {
	const name = "respond"
	s := newSession(t, withConfig(SessionConfig{ResultToolName: name}), withSteps(func(llm.Request) llm.Response {
		call := rawCommunicateCall("quiet", `{"content":"waiting on watch","next":"log_quietly_and_end_turn"}`)
		call.Name = name
		return agenttest.ToolCallResponse(call)
	}), withStateDir(t.TempDir()))
	if _, err := s.jobManager.configureWatch(watch.Request{Target: watch.Caller, Source: "self", AfterSeconds: 3600}); err != nil {
		t.Fatal(err)
	}
	if out, err := s.ProcessInput(tripwireCtx(t), "Wait for work", nil); err != nil || out != "" || !s.quietlyYielded() {
		t.Fatalf("reply=%q, quiet=%t, error=%v", out, s.quietlyYielded(), err)
	}
	requireQuietToolResult(t, s, "quiet")
	reg := apptranscript.NewToolCallRegistry()
	proj, err := apptranscript.ItemTurnProjectionFromFile(s.TranscriptPath(), transcript.DefaultMaxLineBytes, func(entry schema.Turn, id string, i int) []appwire.ThreadItem {
		items, _ := apptranscript.ProjectEntryParts(id, i, entry, reg, nil, nil)
		return items
	})
	if err != nil {
		t.Fatal(err)
	}
	check := func(source string, item appwire.ThreadItem) {
		if item.Type == "commandExecution" || item.Type == "agentMessage" {
			t.Errorf("%s: quiet call projected %s (call=%q status=%q)", source, item.Type, item.CallID, item.Status)
		}
	}
	for _, turn := range proj.Turns {
		for _, item := range turn.Items {
			check("whole transcript", item)
		}
	}
	idx, err := transcriptindex.Open(s.TranscriptPath(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := idx.Close(); err != nil {
			t.Error(err)
		}
	}()
	window, err := idx.Latest(40)
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range window.Candidates {
		check("index", candidate.Item)
	}
}

// Opaque sentinels for the operator inputs the prompt must carry. They prove
// an input crossed into the rendered prompt without pinning any prose.
const (
	sentinelProjectDoc       = "SENTINEL-PROJECT-DOC-3c1f"
	sentinelPersonalDoc      = "SENTINEL-PERSONAL-DOC-8e20"
	sentinelSkill            = "SENTINEL-SKILL-5a7d"
	sentinelAgent            = "SENTINEL-AGENT-91b4"
	sentinelRole             = "SENTINEL-ROLE-2f6e"
	sentinelActivatedSkill   = "SENTINEL-ACTIVATED-SKILL-d03a"
	sentinelBaseInstructions = "SENTINEL-BASE-INSTRUCTIONS-4f1c"
	sentinelUserInstructions = "SENTINEL-USER-INSTRUCTIONS-7b3d"
	sentinelAppend           = "SENTINEL-APPEND-9a2e"
)

// promptConfig is one real session whose system prompt the assembly tests
// render. Together the configurations execute every body in the prompt
// template; a new template branch needs a configuration that runs it. check
// pins the typed inputs that send the configuration down its branches (see the
// branch map in the collapse plan).
type promptConfig struct {
	name  string
	build func(t *testing.T) *Session
	check func(t *testing.T, d promptData)
}

func promptConfigs() []promptConfig {
	return []promptConfig{
		{"root interactive anthropic", buildRootInteractiveAnthropicSession, func(t *testing.T, d promptData) {
			checkPromptInput(t, "BaseInstructionsOverride", d.BaseInstructionsOverride, "")
			checkPromptInput(t, "HasAskUser", d.HasAskUser, true)
			checkPromptInput(t, "CanDelegate", d.CanDelegate, true)
			checkPromptInput(t, "NonInteractive", d.NonInteractive, false)
			checkPromptInput(t, "TurnEndsProcess", d.TurnEndsProcess, false)
			checkPromptInput(t, "IsSubagent", d.IsSubagent, false)
			checkPromptInput(t, "InteractiveEntityLinks", d.InteractiveEntityLinks, true)
			checkPromptInput(t, "Surface is anthropic", d.Surface == "anthropic", true)
			checkPromptInput(t, "Role empty for the default agent", d.Role == "", true)
			checkPromptInput(t, "HasUseSkill", d.HasUseSkill, true)
			checkPromptInput(t, "skills present", len(d.Skills) > 0, true)
			checkPromptInput(t, "IsGitRepo", d.IsGitRepo, true)
			checkPromptInput(t, "commit titles present", len(d.GitRecentCommitTitles) > 0, true)
			checkPromptInput(t, "workspace tree present", d.WorkspaceTree != "", true)
			checkPromptInput(t, "build info present", d.BuildInfo != "", true)
			checkPromptInput(t, "resource caps present", d.ResourceCapsJSON != "", true)
			checkPromptInput(t, "capabilities present", len(d.Capabilities) > 0, true)
			checkPromptInput(t, "len(ProjectDocs)", len(d.ProjectDocs), 2)
			for _, doc := range d.ProjectDocs {
				checkPromptInput(t, "project doc path set", doc.Path != "", true)
			}
			var withTasks, withoutTasks, insertsParentTasks bool
			for _, a := range d.AvailableAgents {
				if len(a.TaskList) == 0 {
					withoutTasks = true
				}
				for _, entry := range a.TaskList {
					withTasks = true
					if entry.ReplacedByParentTasks {
						insertsParentTasks = true
					}
				}
			}
			checkPromptInput(t, "an available agent with tasks", withTasks, true)
			checkPromptInput(t, "an available agent without tasks", withoutTasks, true)
			checkPromptInput(t, "a task that inserts parent tasks", insertsParentTasks, true)
			for _, name := range []string{"read_transcript", "find_session_transcripts", "job_watch", "compact_context", "edit_file"} {
				checkPromptInput(t, "HasTool "+name, d.HasTool(name), true)
			}
			checkPromptInput(t, "HasTool apply_patch", d.HasTool("apply_patch"), false)
		}},
		{"root headless openai coordinator", buildRootHeadlessCoordinatorSession, func(t *testing.T, d promptData) {
			checkPromptInput(t, "BaseInstructionsOverride", d.BaseInstructionsOverride, "")
			checkPromptInput(t, "HasAskUser", d.HasAskUser, false)
			checkPromptInput(t, "NonInteractive", d.NonInteractive, true)
			checkPromptInput(t, "TurnEndsProcess", d.TurnEndsProcess, true)
			checkPromptInput(t, "HasTool job_watch", d.HasTool("job_watch"), true)
			checkPromptInput(t, "IsSubagent", d.IsSubagent, false)
			checkPromptInput(t, "InteractiveEntityLinks", d.InteractiveEntityLinks, false)
			checkPromptInput(t, "Surface is openai", d.Surface == "openai", true)
			checkPromptInput(t, "Role is the coordinator plugin body",
				d.Role == strings.TrimSpace(coordinatorWorkflowAgentForTest(t, "coordinator").SystemPrompt), true)
			checkPromptInput(t, "HasTool apply_patch", d.HasTool("apply_patch"), true)
			checkPromptInput(t, "IsGitRepo", d.IsGitRepo, false)
			checkPromptInput(t, "workspace tree present", d.WorkspaceTree != "", true)
			checkPromptInput(t, "build info present", d.BuildInfo != "", false)
		}},
		{"root with overrides", buildRootWithOverridesSession, func(t *testing.T, d promptData) {
			checkPromptInput(t, "BaseInstructionsOverride", d.BaseInstructionsOverride, sentinelBaseInstructions)
			checkPromptInput(t, "IsSubagent", d.IsSubagent, false)
			checkPromptInput(t, "InteractiveEntityLinks", d.InteractiveEntityLinks, true)
			checkPromptInput(t, "UserInstructionOverride", d.UserInstructionOverride, sentinelUserInstructions)
			checkPromptInput(t, "CLIAppends holds the append file", len(d.CLIAppends) == 1 && d.CLIAppends[0] == sentinelAppend+"\n", true)
			checkPromptInput(t, "workspace inventory empty", d.WorkspaceTree == "" && d.BuildInfo == "", true)
		}},
		{"delegate that can delegate", func(t *testing.T) *Session { return buildPromptDelegate(t, 1, "") }, func(t *testing.T, d promptData) {
			checkPromptInput(t, "BaseInstructionsOverride", d.BaseInstructionsOverride, "")
			checkPromptInput(t, "CanDelegate", d.CanDelegate, true)
			checkPromptInput(t, "DelegationAllowance", d.DelegationAllowance, 1)
			checkPromptInput(t, "HasAskUser", d.HasAskUser, false)
			checkPromptInput(t, "IsSubagent", d.IsSubagent, true)
			checkPromptInput(t, "InteractiveEntityLinks", d.InteractiveEntityLinks, false)
			checkPromptInput(t, "Role is the delegating subagent override",
				d.Role == strings.TrimSpace(defaultDelegatingSubagentInstructions), true)
		}},
		{"leaf delegate", func(t *testing.T) *Session { return buildPromptDelegate(t, 0, "") }, func(t *testing.T, d promptData) {
			checkPromptInput(t, "BaseInstructionsOverride", d.BaseInstructionsOverride, "")
			checkPromptInput(t, "CanDelegate", d.CanDelegate, false)
			checkPromptInput(t, "HasAskUser", d.HasAskUser, false)
			checkPromptInput(t, "IsSubagent", d.IsSubagent, true)
			checkPromptInput(t, "InteractiveEntityLinks", d.InteractiveEntityLinks, false)
			checkPromptInput(t, "Role is the bundled subagent body", d.Role == bundledAgentBody(t, "subagent"), true)
		}},
		{"explorer delegate", func(t *testing.T) *Session { return buildPromptDelegate(t, 0, "explorer") }, func(t *testing.T, d promptData) {
			checkPromptInput(t, "BaseInstructionsOverride", d.BaseInstructionsOverride, "")
			checkPromptInput(t, "CanDelegate", d.CanDelegate, false)
			checkPromptInput(t, "sandbox line present", d.Sandbox != "", true)
			checkPromptInput(t, "unavailable profile tools listed", len(d.UnavailableProfileToolNames) > 0, true)
			checkPromptInput(t, "IsSubagent", d.IsSubagent, true)
			checkPromptInput(t, "InteractiveEntityLinks", d.InteractiveEntityLinks, false)
			checkPromptInput(t, "Role is the bundled explorer body", d.Role == bundledAgentBody(t, "explorer"), true)
		}},
		{"implementer delegate", func(t *testing.T) *Session { return buildPromptDelegate(t, 0, "implementer") }, func(t *testing.T, d promptData) {
			checkPromptInput(t, "BaseInstructionsOverride", d.BaseInstructionsOverride, "")
			checkPromptInput(t, "CanDelegate", d.CanDelegate, false)
			checkPromptInput(t, "IsSubagent", d.IsSubagent, true)
			checkPromptInput(t, "NonInteractive", d.NonInteractive, true)
			checkPromptInput(t, "TurnEndsProcess", d.TurnEndsProcess, true)
			checkPromptInput(t, "HasTool job_watch", d.HasTool("job_watch"), true)
			checkPromptInput(t, "InteractiveEntityLinks", d.InteractiveEntityLinks, false)
			checkPromptInput(t, "Role is the implementer plugin body",
				d.Role == strings.TrimSpace(coordinatorWorkflowAgentForTest(t, "implementer").SystemPrompt), true)
		}},
		{"delegate with role override and preloaded skills", buildDelegateWithRoleOverrideSession, func(t *testing.T, d promptData) {
			checkPromptInput(t, "BaseInstructionsOverride", d.BaseInstructionsOverride, "")
			checkPromptInput(t, "HasAskUser", d.HasAskUser, false)
			checkPromptInput(t, "ActivatedSkillBodies holds the preloaded body",
				len(d.ActivatedSkillBodies) == 1 && d.ActivatedSkillBodies[0] == sentinelActivatedSkill, true)
			checkPromptInput(t, "IsSubagent", d.IsSubagent, true)
			checkPromptInput(t, "InteractiveEntityLinks", d.InteractiveEntityLinks, false)
			checkPromptInput(t, "Role is the override", d.Role == sentinelRole, true)
		}},
		{"resumed delegate", buildResumedPromptDelegate, func(t *testing.T, d promptData) {
			// #4196: a bare `serve --resume <delegate-id>` carries no spawn parent,
			// so only the persisted meta.IsSubagent flag reports the session kind.
			// The prompt must take the subagent branches, and the tool gates that
			// read isSubagentSession must agree with it.
			checkPromptInput(t, "IsSubagent", d.IsSubagent, true)
			checkPromptInput(t, "HasAskUser", d.HasAskUser, false)
			checkPromptInput(t, "InteractiveEntityLinks", d.InteractiveEntityLinks, false)
		}},
	}
}

// bundledAgentBody is the body of a bundled agent definition with its
// frontmatter stripped, the role text a builtin agent renders.
func bundledAgentBody(t *testing.T, name string) string {
	t.Helper()
	raw, err := fs.ReadFile(bundled.Agents(), name+".md")
	if err != nil {
		t.Fatalf("read bundled agent %s: %v", name, err)
	}
	doc, err := frontmatter.Parse(string(raw))
	if err != nil {
		t.Fatalf("parse bundled agent %s: %v", name, err)
	}
	return strings.TrimSpace(doc.Body)
}

// buildRootInteractiveAnthropicSession is an interactive root on the anthropic
// surface, in a real git repository with a build marker, a project doc, a
// personal doc, a skill, a state dir, and resource caps, so every data block
// renders.
func buildRootInteractiveAnthropicSession(t *testing.T) *Session {
	t.Helper()
	dir := t.TempDir()
	initGitRepo(t, dir)
	writeTestFile(t, filepath.Join(dir, "go.mod"), "module promptfixture\n\ngo 1.24\n")
	writeTestFile(t, filepath.Join(dir, "AGENTS.md"), sentinelProjectDoc+"\n")
	personalDoc := filepath.Join(t.TempDir(), "AGENTS.md")
	writeTestFile(t, personalDoc, sentinelPersonalDoc+"\n")
	skills := t.TempDir()
	writeSkillDirect(t, skills, "fixture-skill", "---\nname: fixture-skill\ndescription: "+sentinelSkill+"\n---\nBody.\n")
	return newSession(t,
		withAdapter(&fakeAdapter{name: "anthropic"}),
		withProfile(newAnthropicProfile("claude-test")),
		withDir(dir),
		withEnvironmentSnapshot(),
		withConfig(SessionConfig{
			MaxSubagentDepth: 2,
			StateDir:         t.TempDir(),
			AgentsDocPath:    personalDoc,
			SkillsDirs:       []string{skills},
			testOnly: testConfig{
				environmentInfo: func(env execenv.ExecutionEnvironment, clk clock.Clock) schema.EnvironmentInfo {
					info := workspace.SnapshotEnvironment(env, clk)
					info.Resources = &schema.ResourceCaps{CPUs: 4, MemoryMB: 8192}
					return info
				},
			},
		}))
}

// buildRootHeadlessCoordinatorSession is a headless root on the openai surface
// whose coordinator role arrives from the coordinator-workflow plugin. Its
// working directory holds one file and no build marker.
func buildRootHeadlessCoordinatorSession(t *testing.T) *Session {
	t.Helper()
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "notes.txt"), "fixture\n")
	return newSession(t, withDir(dir), withConfig(coordinatorWorkflowSessionConfig(t, SessionConfig{
		AgentName:        "coordinator",
		NonInteractive:   true,
		TurnEndsProcess:  true,
		MaxSubagentDepth: 2,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		testOnly:         testConfig{skipGitSnapshot: true},
	})))
}

// buildRootWithOverridesSession is a root whose base instructions come from a
// --system-prompt file, with one append file and a user instruction override,
// in an empty working directory, so the file inventory is absent.
func buildRootWithOverridesSession(t *testing.T) *Session {
	t.Helper()
	files := t.TempDir()
	base := filepath.Join(files, "base.md")
	appended := filepath.Join(files, "append.md")
	writeTestFile(t, base, sentinelBaseInstructions+"\n")
	writeTestFile(t, appended, sentinelAppend+"\n")
	return newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{
		MaxSubagentDepth:        2,
		AgentsDocPath:           filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		SystemPromptFile:        base,
		SystemPromptAppend:      []string{appended},
		UserInstructionOverride: sentinelUserInstructions,
		testOnly:                testConfig{skipGitSnapshot: true},
	}))
}

// buildPromptDelegate prepares a real delegate through the stable create path. An
// allowance above zero lets the delegate delegate in turn. The parent's fake
// bwrap prober lets a read-only delegate (explorer) resolve its sandbox
// without a bwrap binary on the host.
func buildPromptDelegate(t *testing.T, allowance int, agentType string) *Session {
	t.Helper()
	cfg := SessionConfig{
		MaxSubagentDepth: 2,
		StateDir:         t.TempDir(),
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		testOnly: testConfig{
			skipGitSnapshot: true,
			sandboxProber:   bwrapCapableProber(t.TempDir()),
		},
	}
	if agentType == "implementer" {
		// The implementer runs under a headless one-shot coordinator, the way
		// `evener run` drives it, so its prompt takes the one-shot branches.
		cfg.NonInteractive = true
		cfg.TurnEndsProcess = true
	}
	parent := newSession(t, withDir(t.TempDir()), withConfig(cfg))
	if agentType == "implementer" {
		parent.plugins.agents[agentType] = coordinatorWorkflowAgentForTest(t, agentType)
	}
	prepared := prepareStableChild(t, parent, delegateArgs{Task: "task", AgentType: agentType, DelegationAllowance: &allowance})
	child := prepared.sub.sess
	t.Cleanup(func() {
		child.Close()
	})
	return child
}

// buildDelegateWithRoleOverrideSession is a hand-built depth-1 delegate
// carrying a role override and preloaded skill bodies, the inputs the spawn
// path hands a child.
func buildDelegateWithRoleOverrideSession(t *testing.T) *Session {
	t.Helper()
	return newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		spawn: spawnConfig{
			parentSessionID:      "01PARENT",
			depth:                1,
			subagentTask:         "perform the delegated task",
			rolePromptOverride:   sentinelRole,
			activatedSkillBodies: []string{sentinelActivatedSkill},
		},
		testOnly: testConfig{skipGitSnapshot: true},
	}))
}

// buildResumedPromptDelegate restores a persisted delegate with an empty spawn
// carrier (see restoreBareResumeSubagent), so only the persisted meta.IsSubagent
// flag reports the session kind (#4196).
func buildResumedPromptDelegate(t *testing.T) *Session {
	t.Helper()
	return restoreBareResumeSubagent(t, schema.SessionMeta{
		ID:              "resumed-prompt-delegate",
		ProfileID:       "openai",
		Model:           "gpt-5.2",
		IsSubagent:      true,
		ParentSessionID: "01RESUMEDPARENT",
		Config:          (SessionConfig{MaxSubagentDepth: 2}).toSnapshot(),
	}, RestoreSessionConfig{
		StateDir:      filepath.Join(t.TempDir(), "state"),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
}

// TestSystemPromptRendersForEveryConfiguration renders each configuration
// through the session's own render path. text/template reports a bad field or
// method reference only in a branch it executes, so this is the check that
// every body of the template still runs.
func TestSystemPromptRendersForEveryConfiguration(t *testing.T) {
	t.Parallel()
	for _, cfg := range promptConfigs() {
		t.Run(cfg.name, func(t *testing.T) {
			t.Parallel()
			s := cfg.build(t)
			prompt, warning, _ := s.renderSystemPrompt(s.env)
			if warning != "" {
				t.Fatalf("render failed: %s", warning)
			}
			if strings.TrimSpace(prompt) == "" {
				t.Fatal("rendered an empty prompt")
			}
		})
	}
}

// TestPromptDataTypedInputs checks the typed inputs buildPromptData computes
// for each configuration. The template cannot notice a wrong input, and these
// values are also the premises that let the configurations run every template
// body (see the branch map in the collapse plan).
func TestPromptDataTypedInputs(t *testing.T) {
	t.Parallel()
	for _, cfg := range promptConfigs() {
		t.Run(cfg.name, func(t *testing.T) {
			t.Parallel()
			s := cfg.build(t)
			data, _ := s.buildPromptData(s.env)
			cfg.check(t, data)
		})
	}
}

func checkPromptInput[T comparable](t *testing.T, name string, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("%s = %#v, want %#v", name, got, want)
	}
}

// revokePromptTool removes tool from the session registry and refreshes the
// model-facing caches so the prompt reflects the lost capability.
func revokePromptTool(s *Session, tool string) {
	s.reg.Remove(tool)
	refreshModelFacingCaches(s)
}

// checkPromptToolSurface pins that a tool's registry state, advertised wire
// definition, typed promptData gate, and operational prompt mention all equal
// want.
func checkPromptToolSurface(t *testing.T, s *Session, data promptData, tool string, want bool) {
	t.Helper()
	checkPromptInput(t, "registered "+tool, s.reg.Get(tool) != nil, want)
	advertised := hasToolDef(s.ToolDefinitions(), tool)
	checkPromptInput(t, "advertised "+tool, advertised, want)
	checkPromptInput(t, "HasTool "+tool, data.HasTool(tool), advertised)
	body := operationalPromptBody(t, renderPromptChecked(t, s))
	if got := strings.Contains(body, tool); got != advertised {
		t.Fatalf("operational prompt mentions %s = %v, want %v:\n%s", tool, got, advertised, body)
	}
}

// promptInlineCodeTokens returns the inline-code spans in prompt, parsed per
// line so fenced code blocks are ignored.
func promptInlineCodeTokens(prompt string) []string {
	var tokens []string
	for line := range strings.SplitSeq(prompt, "\n") {
		parts := strings.Split(line, "`")
		for i := 1; i+1 < len(parts); i += 2 {
			if token := parts[i]; token != "" {
				tokens = append(tokens, token)
			}
		}
	}
	return tokens
}

// promptHasInlineCodePrefix reports whether prompt carries an inline-code token
// starting with prefix.
func promptHasInlineCodePrefix(prompt, prefix string) bool {
	for _, token := range promptInlineCodeTokens(prompt) {
		if strings.HasPrefix(token, prefix) {
			return true
		}
	}
	return false
}

// checkShellPipeGuidanceTokens proves the shell guidance names the head and
// tail commands as inline code only while the session has the shell tool.
func checkShellPipeGuidanceTokens(t *testing.T, prompt, withoutShellPrompt string) {
	t.Helper()
	hasPipeTargets := func(prompt string) bool {
		head, tail := false, false
		for _, token := range promptInlineCodeTokens(operationalPromptBody(t, prompt)) {
			switch token {
			case "head":
				head = true
			case "tail":
				tail = true
			}
		}
		return head && tail
	}
	if !hasPipeTargets(prompt) {
		t.Fatal("operational shell guidance lacks the inline-code head/tail pipe-target commands")
	}
	if hasPipeTargets(withoutShellPrompt) {
		t.Fatal("inline-code head/tail pipe-target commands render without the shell tool")
	}
}

// TestPromptDataDetachCapability proves promptData carries the execution
// environment's own detach answer, the same capability the shell schema reads
// (#4922): a sandboxed delegate's environment refuses DetachCommand, while a
// plain delegate's environment reports its platform's answer.
func TestPromptDataDetachCapability(t *testing.T) {
	t.Parallel()
	sandboxed := buildPromptDelegate(t, 0, "explorer")
	requireDetachUnsupported(t, sandboxed)
	sandboxedData, _ := sandboxed.buildPromptData(sandboxed.env)
	if sandboxedData.DetachSupported {
		t.Error("promptData.DetachSupported = true for a sandboxed delegate whose environment refuses DetachCommand")
	}

	plain := buildPromptDelegate(t, 0, "")
	reporter, ok := plain.env.(execenv.DetachSupportReporter)
	if !ok {
		t.Fatalf("plain delegate environment %T does not report detach capability", plain.env)
	}
	plainData, _ := plain.buildPromptData(plain.env)
	if plainData.DetachSupported != reporter.DetachSupported() {
		t.Errorf("promptData.DetachSupported = %v, want the environment's %v", plainData.DetachSupported, reporter.DetachSupported())
	}
}

// TestInteractiveEntityLinksGatedOffForAskResponder pins the gate to raw
// cfg.NonInteractive rather than noOneToAsk: `evener run --ask-responder`
// attaches a responder so the session has someone to ask, yet it remains a
// one-shot headless process whose prompt must not spend interactive-only
// guidance.
func TestInteractiveEntityLinksGatedOffForAskResponder(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{
		NonInteractive:       true,
		AskResponderAttached: true,
		AgentsDocPath:        filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}))
	data, _ := s.buildPromptData(s.env)
	checkPromptInput(t, "NonInteractive (someone to ask)", data.NonInteractive, false)
	checkPromptInput(t, "InteractiveEntityLinks", data.InteractiveEntityLinks, false)
}

// TestInteractiveEntityLinksAppliesWithBaseInstructionsOverride proves that an
// interactive root session launched with a custom system prompt file still
// receives the interactive entity-link branch.
func TestInteractiveEntityLinksAppliesWithBaseInstructionsOverride(t *testing.T) {
	t.Parallel()
	base := promptData{
		BaseInstructionsOverride: sentinelBaseInstructions,
		ResultToolName:           "communicate",
	}
	withLinks := base
	withLinks.InteractiveEntityLinks = true
	without, err := executeSystemPromptTemplate(base)
	if err != nil {
		t.Fatalf("executeSystemPromptTemplate(without): %v", err)
	}
	with, err := executeSystemPromptTemplate(withLinks)
	if err != nil {
		t.Fatalf("executeSystemPromptTemplate(with): %v", err)
	}
	if with == without {
		t.Fatalf("InteractiveEntityLinks=true produced identical prompt under BaseInstructionsOverride")
	}
}

// TestSystemPromptCarriesEachOperatorInputOnce proves each operator input
// crosses into the rendered prompt exactly once, using opaque sentinels, so a
// dropped input and a doubled one both fail.
func TestSystemPromptCarriesEachOperatorInputOnce(t *testing.T) {
	t.Parallel()
	root := buildRootInteractiveAnthropicSession(t)
	root.plugins.agents["sentinel-agent"] = plugin.Agent{Name: "sentinel-agent", Description: sentinelAgent}
	cases := []struct {
		name      string
		session   *Session
		sentinels []string
	}{
		{"root inputs", root, []string{sentinelProjectDoc, sentinelPersonalDoc, sentinelSkill, sentinelAgent}},
		{"root overrides", buildRootWithOverridesSession(t), []string{sentinelBaseInstructions, sentinelAppend, sentinelUserInstructions}},
		{"delegate spawn inputs", buildDelegateWithRoleOverrideSession(t), []string{sentinelRole, sentinelActivatedSkill}},
	}
	for _, tc := range cases {
		prompt, warning, _ := tc.session.renderSystemPrompt(tc.session.env)
		if warning != "" {
			t.Fatalf("%s: render failed: %s", tc.name, warning)
		}
		for _, sentinel := range tc.sentinels {
			if got := strings.Count(prompt, sentinel); got != 1 {
				t.Errorf("%s: %s appears %d times in the rendered prompt, want 1", tc.name, sentinel, got)
			}
		}
	}
}

// TestSystemPromptOperatorSuffix pins the operator-input order: the user
// instruction override ends the prompt and the CLI append follows it.
func TestSystemPromptOperatorSuffix(t *testing.T) {
	t.Parallel()
	s := buildRootWithOverridesSession(t)
	d, _ := s.buildPromptData(s.env)
	d.MemoryRead = true
	prompt, err := executeSystemPromptTemplate(d)
	if err != nil {
		t.Fatal(err)
	}
	_, suffix, ok := strings.Cut(prompt, sentinelUserInstructions)
	if !ok || strings.TrimSpace(suffix) != sentinelAppend {
		t.Error("root launch prompt must end with the user override followed by the CLI append")
	}
}

// TestSystemPromptLaunchScopeOrder pins which prompt inputs sit inside the
// shared launch prefix across configurations that differ in scope, profile,
// catalog, and date.
func TestSystemPromptLaunchScopeOrder(t *testing.T) {
	t.Parallel()
	base := promptData{
		Role: sentinelRole, ActivatedSkillBodies: []string{sentinelActivatedSkill},
		IncludeProjectDocs: true, ProjectDocs: []ProjectDoc{{Path: "AGENTS.md", Content: sentinelProjectDoc}},
		HasUseSkill: true, Skills: []skillEntry{{Name: "catalog", Description: sentinelSkill}},
		Platform: "host-e6b4", BuildInfo: "build-29d9", Model: "model-98be", Today: "2026-01-01",
	}
	profile := NewOpenAIProfile(base.Model)
	left := renderPromptForTest(t, profile, base)
	for _, tc := range []struct {
		name   string
		change func(*promptData)
		shared []string
	}{
		{"root and child", func(d *promptData) { d.IsSubagent = true }, []string{base.Platform, sentinelProjectDoc, base.BuildInfo, sentinelSkill}},
		{"different profiles and catalogs", func(d *promptData) {
			d.Surface, d.Model = "anthropic", "model-f132"
			d.Skills = []skillEntry{{Name: "other", Description: "catalog-f132"}}
		}, []string{base.Platform, sentinelProjectDoc, base.BuildInfo}},
		{"different dates", func(d *promptData) { d.Today = "2026-01-02" }, []string{base.Platform, sentinelRole, sentinelActivatedSkill, sentinelProjectDoc, base.BuildInfo, sentinelSkill}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := base
			tc.change(&other)
			right := renderPromptForTest(t, profile, other)
			for _, value := range []string{other.Today, other.Model, other.Skills[0].Description} {
				if !strings.Contains(right, value) {
					t.Fatalf("variant did not render its own input %q", value)
				}
			}
			checkLaunchPrefix(t, tc.name, left, right, tc.shared...)
		})
	}
}

// TestSystemPromptSiblingWorktreesShareLaunchInstructions builds two
// same-role worktree delegates from one real repository and proves their
// launch prefixes share every input except the worktree-specific facts.
func TestSystemPromptSiblingWorktreesShareLaunchInstructions(t *testing.T) {
	t.Parallel()
	personal := filepath.Join(t.TempDir(), "AGENTS.md")
	writeTestFile(t, personal, sentinelPersonalDoc+"\n<environment>\n")
	skills := t.TempDir()
	writeSkillDirect(t, skills, "shared", "---\nname: shared\ndescription: "+sentinelSkill+"\n---\n"+sentinelActivatedSkill+"\n")
	const grantA, grantB = 711_399_567, 892_446_871 // Distinct numeric sentinels for the rendered grants.
	repo := newWorktreeRepoWithConfig(t, SessionConfig{
		MaxSubagentDepth: grantB + 1,
		AgentsDocPath:    personal,
		SkillsDirs:       []string{skills},
	}, withEnvironmentSnapshot(), withClock(agenttest.NewFakeClock()))
	const module = "example.org/prefix-fixture"
	const commitTitle = "SENTINEL-COMMIT-40ce"
	const inventoryFile = "inventory-49e2.txt"
	writeTestFile(t, filepath.Join(repo.mainRoot, "AGENTS.md"), sentinelProjectDoc)
	writeTestFile(t, filepath.Join(repo.mainRoot, "go.mod"), "module "+module+"\n")
	writeTestFile(t, filepath.Join(repo.mainRoot, inventoryFile), "")
	wtGit(t, repo.mainRoot, "add", "AGENTS.md", "go.mod", inventoryFile)
	wtGit(t, repo.mainRoot, "commit", "-m", commitTitle)
	role := plugin.Agent{Name: "worker", SystemPrompt: sentinelRole, Skills: []string{"shared"}, AllTools: true}
	reader := plugin.Agent{Name: "reader", SystemPrompt: "READER-b7c2", Tools: []string{"read_file", "use_skill"}}
	repo.s.plugins.agents[role.Name] = role
	repo.s.plugins.agents[reader.Name] = reader
	child := func(role plugin.Agent, name string, allowance int) *Session {
		t.Helper()
		dir := filepath.Join(t.TempDir(), name)
		wtGit(t, repo.mainRoot, "worktree", "add", "-b", name, dir)
		s := prepareStableChildOnLane(t, repo.s, delegateArgs{
			Task: "task", AgentType: role.Name, DelegationAllowance: &allowance,
		}, committedDelegateLane{dir: dir}).sub.sess
		if !strings.Contains(s.cachedSystemPrompt, dir) {
			t.Fatalf("launch prompt is missing its worktree %q", dir)
		}
		if !strings.HasPrefix(s.envInfo.Workspace.Tree, dir+"/\n") {
			t.Fatalf("the stored inventory lost its absolute worktree root %q", dir)
		}
		if !strings.Contains(s.cachedSystemPrompt, role.SystemPrompt) {
			t.Fatalf("launch prompt is missing its role %q", role.Name)
		}
		if allowance > 0 && !strings.Contains(s.cachedSystemPrompt, strconv.Itoa(allowance)) {
			t.Fatalf("launch prompt is missing its delegation allowance %d", allowance)
		}
		return s
	}
	a, b := child(role, "lane-a", grantA), child(role, "lane-b", grantB)
	left, right := a.cachedSystemPrompt, b.cachedSystemPrompt
	doctrine := basePromptInstructions(t, left)
	for _, value := range []string{sentinelRole, sentinelSkill, sentinelPersonalDoc, sentinelProjectDoc, module} {
		if strings.Contains(doctrine, value) {
			t.Errorf("captured built-in instructions contain launch data %q", value)
		}
	}
	if strings.Contains(left, b.env.WorkingDirectory()) || strings.Contains(right, a.env.WorkingDirectory()) {
		t.Fatal("a sibling's launch prompt contains the other sibling's worktree")
	}
	checkLaunchPrefix(t, "same-role worktrees", left, right, sentinelRole, sentinelSkill, sentinelActivatedSkill, sentinelPersonalDoc, sentinelProjectDoc, module, commitTitle, inventoryFile)
	c := child(reader, "lane-c", 0)
	if c.reg.Get("delegate") != nil || a.reg.Get("delegate") == nil || strings.Contains(c.cachedSystemPrompt, sentinelActivatedSkill) {
		t.Fatal("the reader must have a different tool set and no worker-only skill body")
	}
	checkLaunchPrefix(t, "different native roles and tools", left, c.cachedSystemPrompt, sentinelPersonalDoc, sentinelProjectDoc, module)
}

func checkLaunchPrefix(t *testing.T, label, left, right string, shared ...string) {
	t.Helper()
	n := 0
	for n < min(len(left), len(right)) && left[n] == right[n] {
		n++
	}
	if left == right {
		t.Fatalf("%s: the two launches should differ", label)
	}
	t.Logf("%s: %d shared leading bytes", label, n)
	for _, value := range shared {
		if !strings.Contains(left, value) || !strings.Contains(right, value) {
			t.Errorf("%s: a launch did not receive shared input %q", label, value)
		} else if !strings.Contains(left[:n], value) {
			t.Errorf("%s: shared input %q falls outside the common launch prefix", label, value)
		}
	}
}

// systemPromptSection returns the section opened by heading through, but not
// including, the next top-level section heading.
func systemPromptSection(t *testing.T, prompt, heading string) string {
	t.Helper()
	_, rest, ok := strings.Cut(prompt, "\n"+heading+"\n")
	if !ok {
		t.Fatalf("system prompt has no %q section", heading)
	}
	section, _, _ := strings.Cut(rest, "\n## ")
	return heading + "\n" + section + "\n"
}

// renderPromptChecked renders s's system prompt and fails the test if template
// rendering returned a warning.
func renderPromptChecked(t *testing.T, s *Session) string {
	t.Helper()
	prompt, warning, _ := s.renderSystemPrompt(s.env)
	if warning != "" {
		t.Fatalf("renderSystemPrompt: %s", warning)
	}
	return prompt
}

// basePromptInstructions excludes transcluded files and facts from checks of
// the built-in guidance, just as the offline prompt evaluator does.
func basePromptInstructions(t *testing.T, prompt string) string {
	t.Helper()
	if opening, context, found := strings.Cut(prompt, "\n<launch-context>\n"); found {
		_, guidance, ok := strings.Cut(context, "\n</launch-context>\n")
		if !ok {
			t.Fatal("system prompt has an unclosed <launch-context>")
		}
		prompt = opening + "\n" + guidance
	}
	body, _, ok := strings.Cut(prompt, "\n<environment>\n")
	if !ok {
		t.Fatalf("system prompt has no <environment> block")
	}
	return body
}

// operationalPromptBody returns the opening identity and operational guidance
// bullets before the first conditional section heading or environment block.
func operationalPromptBody(t *testing.T, prompt string) string {
	t.Helper()
	body := basePromptInstructions(t, prompt)
	for _, marker := range []string{"\n## ", "\nCurrent role/session:\n"} {
		body, _, _ = strings.Cut(body, marker)
	}
	body = strings.TrimSpace(body)
	if body == "" {
		t.Fatalf("system prompt has empty operational body")
	}
	return body
}

// promptValue is one value the session computes for its prompt, named for the
// failure message.
type promptValue struct {
	name  string
	value string
}

// TestSystemPromptRendersTheSessionData proves each value the session computes
// for its prompt reaches the rendered prompt. These are Go-generated facts and
// contract names the model acts on (the working directory, the sandbox, a
// skill's catalog name, an agent_type for delegate), not prose; operator-written
// content is TestSystemPromptCarriesEachOperatorInputOnce's job. Each
// configuration lists the values its template branches render, per the branch
// map in the collapse plan. An empty value is skipped: TestPromptDataTypedInputs
// pins which values each configuration has.
func TestSystemPromptRendersTheSessionData(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		build  func(t *testing.T) *Session
		values func(d promptData) []promptValue
	}{
		{
			name: "root interactive anthropic",
			build: func(t *testing.T) *Session {
				s := buildRootInteractiveAnthropicSession(t)
				// No prose uses this name, so finding it proves the agents list
				// rendered it.
				s.plugins.agents["fixture-agent-6d2b"] = plugin.Agent{Name: "fixture-agent-6d2b", Description: "Fixture agent."}
				return s
			},
			values: func(d promptData) []promptValue {
				values := append(environmentPromptValues(d),
					promptValue{"git branch", d.GitBranch},
					promptValue{"workspace tree", d.WorkspaceTree},
					promptValue{"build info", d.BuildInfo},
				)
				for _, title := range d.GitRecentCommitTitles {
					values = append(values, promptValue{"recent commit", title})
				}
				for _, skill := range d.Skills {
					values = append(values,
						promptValue{"skill catalog name", skill.CatalogNameOrName()},
						promptValue{"skill description", skill.Description},
					)
				}
				for _, agent := range d.AvailableAgents {
					// The roster states the role and its tasks. A role's callable
					// tools live in the delegate schema, so they are not a prompt
					// value this test can require.
					values = append(values, promptValue{"agent name", agent.Name})
					for _, task := range agent.TaskList {
						values = append(values, promptValue{"agent task", task.Title})
					}
				}
				for _, doc := range d.ProjectDocs {
					values = append(values, promptValue{"project doc path", doc.Path})
				}
				return values
			},
		},
		{
			name:  "explorer delegate",
			build: func(t *testing.T) *Session { return buildPromptDelegate(t, 0, "explorer") },
			values: func(d promptData) []promptValue {
				values := environmentPromptValues(d)
				for _, name := range d.CallableToolNames {
					values = append(values, promptValue{"callable tool", name})
				}
				for _, name := range d.UnavailableProfileToolNames {
					values = append(values, promptValue{"unavailable profile tool", name})
				}
				return values
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := tc.build(t)
			prompt, warning, _ := s.renderSystemPrompt(s.env)
			if warning != "" {
				t.Fatalf("render failed: %s", warning)
			}
			data, _ := s.buildPromptData(s.env)
			for _, v := range tc.values(data) {
				if v.value != "" && !strings.Contains(prompt, v.value) {
					t.Errorf("%s %q is missing from the rendered prompt", v.name, v.value)
				}
			}
		})
	}
}

// environmentPromptValues lists the environment facts every configuration
// renders.
func environmentPromptValues(d promptData) []promptValue {
	values := []promptValue{
		{"working directory", d.WorkingDir},
		{"platform", d.Platform},
		{"OS version", d.OSVersion},
		{"date", d.Today},
		{"model", d.Model},
		{"knowledge cutoff", d.KnowledgeCutoff},
		{"resource caps", d.ResourceCapsJSON},
		{"sandbox", d.Sandbox},
	}
	for _, line := range d.Capabilities {
		values = append(values, promptValue{"capability line", line})
	}
	return values
}

// buildCommitProvenancePromptSession returns a root prompt session in a fresh
// real git repository when gitRepo is set, with the requested commit
// provenance mode.
func buildCommitProvenancePromptSession(t *testing.T, gitRepo bool, mode string) *Session {
	t.Helper()
	dir := t.TempDir()
	if gitRepo {
		initGitRepo(t, dir)
	}
	return newSession(t, withDir(dir), withEnvironmentSnapshot(), withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		CommitProvenance: mode,
	}))
}

func TestSystemPromptCarriesCommitTrailer(t *testing.T) {
	s := buildCommitProvenancePromptSession(t, true, "")
	prompt := renderPromptChecked(t, s)
	want, ok := commitTrailerFor(s.profile.ID()+"/"+s.profile.Model(), s.ID())
	if !ok {
		t.Skip("this host cannot mint a commit trailer")
	}
	if !strings.Contains(prompt, want) {
		t.Fatalf("system prompt does not carry the provenance trailer %q", want)
	}
}

func TestSystemPromptOmitsCommitTrailerOutsideGitRepo(t *testing.T) {
	s := buildCommitProvenancePromptSession(t, false, "")
	prompt := renderPromptChecked(t, s)
	if strings.Contains(prompt, "Co-authored-by: Evener") || strings.Contains(prompt, "## Commit provenance") {
		t.Fatal("system prompt carries commit provenance outside a git repository")
	}
}

// commitTrailerFor returns the trailer this host can mint for session, or
// ok=false when it cannot mint one: no usable hostname, or a field the trailer
// syntax rejects.
func commitTrailerFor(model, session string) (string, bool) {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		return "", false
	}
	trailer, err := commitprovenance.Trailer(BuildVersion, model, host, session)
	return trailer, err == nil
}

func TestSystemPromptOmitsCommitTrailerWhenOff(t *testing.T) {
	s := buildCommitProvenancePromptSession(t, true, commitprovenance.ModeOff)
	prompt := renderPromptChecked(t, s)
	if strings.Contains(prompt, "Co-authored-by: Evener") {
		t.Fatal("system prompt carries a provenance trailer while the mode is off")
	}
}

func TestSystemPromptWarnsOnInvalidCommitProvenance(t *testing.T) {
	s := buildCommitProvenancePromptSession(t, true, "bogus")
	prompt, warning, renderFailed := s.renderSystemPrompt(s.env)
	if warning != "" || renderFailed {
		t.Fatal("configuration diagnostic used the prompt-render failure channel")
	}
	if s.commitProvenanceWarning() == "" {
		t.Fatal("invalid mode produced no configuration diagnostic")
	}
	if strings.Contains(prompt, "Co-authored-by: Evener") {
		t.Fatal("invalid mode still rendered a trailer")
	}
}

// TestSystemPromptLoadedSources checks the PROMPT_LOADED sources: one per
// input to the prompt, in order, with the template's size equal to the
// rendered prompt's.
func TestSystemPromptLoadedSources(t *testing.T) {
	t.Parallel()
	overrides := buildRootWithOverridesSession(t)
	cases := []struct {
		name string
		s    *Session
		want []string
	}{
		{"root with overrides", overrides, []string{
			"cli:" + overrides.cfg.SystemPromptFile,
			systemPromptTemplateLabel,
			"agent:default",
			"append:" + overrides.cfg.SystemPromptAppend[0],
		}},
		{"root headless openai coordinator", buildRootHeadlessCoordinatorSession(t), []string{
			systemPromptTemplateLabel,
			"config:role_prompt_override",
		}},
		{"explorer delegate", buildPromptDelegate(t, 0, "explorer"), []string{
			systemPromptTemplateLabel,
			"config:role_prompt_override",
		}},
	}
	for _, tc := range cases {
		var got []string
		for _, src := range tc.s.promptSourceLog {
			got = append(got, src.Label)
			if src.Label == systemPromptTemplateLabel && src.Size != len(tc.s.cachedSystemPrompt) {
				t.Errorf("%s: template source size %d, want the rendered prompt's %d", tc.name, src.Size, len(tc.s.cachedSystemPrompt))
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: sources = %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := drainPromptLoadedLabels(overrides); !slices.Equal(got, cases[0].want) {
		t.Errorf("PROMPT_LOADED events = %q, want %q", got, cases[0].want)
	}
}

// TestS2Cov_RenderSystemPrompt_AppendFiles covers the SystemPromptAppend read
// loops in both buildPromptData and renderSystemPrompt: a readable file is
// folded into the prompt and its source log, while a missing file is skipped.
func TestS2Cov_RenderSystemPrompt_AppendFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	good := filepath.Join(dir, "extra.md")
	writeTestFile(t, good, "EXTRA_APPENDED_INSTRUCTIONS")
	missing := filepath.Join(dir, "does-not-exist.md")

	sess := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth:   1,
		SystemPromptAppend: []string{good, missing},
	}))

	prompt, _, _ := sess.renderSystemPrompt(sess.env)
	if !strings.Contains(prompt, "EXTRA_APPENDED_INSTRUCTIONS") {
		t.Fatalf("rendered prompt missing appended file content")
	}

	var appendLabels []string
	for _, src := range sess.promptSourceLog {
		if strings.HasPrefix(src.Label, "append:") {
			appendLabels = append(appendLabels, src.Label)
		}
	}
	if !slices.Equal(appendLabels, []string{"append:" + good}) {
		t.Fatalf("prompt append sources = %q, want only the readable file %q: %+v", appendLabels, "append:"+good, sess.promptSourceLog)
	}
}

// TestSystemPromptDiagramGuidanceClaimsNoRendering pins the #3455 fix: the
// diagram guidance must not tell the model that the reader's app renders
// mermaid, because some clients (the one-shot `evener run` CLI) show the
// ```mermaid fence as its source. The guidance itself stays, because
// the web hub and native app do render it.
func TestSystemPromptDiagramGuidanceClaimsNoRendering(t *testing.T) {
	t.Parallel()
	s := buildRootInteractiveAnthropicSession(t)
	prompt, warning, _ := s.renderSystemPrompt(s.env)
	if warning != "" {
		t.Fatalf("render failed: %s", warning)
	}
	if strings.Contains(prompt, "which the user's app renders") {
		t.Errorf("the diagram guidance still claims the reader's app renders mermaid, false on the TUI and one-shot `evener run`:\n%s", prompt)
	}
	if !strings.Contains(prompt, "```mermaid") {
		t.Errorf("the mermaid diagram guidance is missing from the rendered prompt")
	}
}

// TestSystemPromptTier1DelegateAndTaskListAlignment verifies structural prompt
// gating: delegate and task_list follow CallableTools directly, delegate omits
// tool_search indirection, and task_list folds inline into the core ethos
// without adding a standalone bullet or appearing when unavailable.
func TestSystemPromptTier1DelegateAndTaskListAlignment(t *testing.T) {
	t.Parallel()
	agents := []agentEntry{{Name: "reviewer", Description: "Reviews code."}}
	withUpfront, err := executeSystemPromptTemplate(promptData{
		ResultToolName:  "communicate",
		TurnEndsProcess: true,
		AvailableAgents: agents,
		CallableTools: map[string]bool{
			"communicate": true,
			"delegate":    true,
			"task_list":   true,
			"job_watch":   true,
			"tool_search": true,
		},
	})
	if err != nil {
		t.Fatalf("render upfront: %v", err)
	}
	upfrontBody := operationalPromptBody(t, withUpfront)
	if !strings.Contains(upfrontBody, "`delegate`") || strings.Contains(upfrontBody, "`tool_search`") {
		t.Errorf("upfront delegate prompt should name `delegate` directly without `tool_search`:\n%s", upfrontBody)
	}
	if !strings.Contains(upfrontBody, "`task_list`") {
		t.Errorf("upfront prompt missing `task_list`:\n%s", upfrontBody)
	}
	if !strings.Contains(withUpfront, "<available_agents>") {
		t.Errorf("upfront delegate prompt missing <available_agents>:\n%s", withUpfront)
	}

	withoutTaskAndWatch, err := executeSystemPromptTemplate(promptData{
		ResultToolName:  "communicate",
		TurnEndsProcess: true,
		AvailableAgents: agents,
		CallableTools: map[string]bool{
			"communicate": true,
			"delegate":    true,
			"tool_search": true,
		},
	})
	if err != nil {
		t.Fatalf("render without task_list/job_watch: %v", err)
	}
	withoutBody := operationalPromptBody(t, withoutTaskAndWatch)
	if strings.Contains(withoutBody, "`task_list`") {
		t.Errorf("prompt without task_list must not mention it:\n%s", withoutBody)
	}
	if upfrontBullets, withoutBullets := strings.Count(upfrontBody, "\n- "), strings.Count(withoutBody, "\n- "); upfrontBullets != withoutBullets {
		t.Errorf("adding task_list changed bullet count (%d vs %d); fold task_list inline into Bullet 3:\n%s", upfrontBullets, withoutBullets, upfrontBody)
	}

	withoutDelegate, err := executeSystemPromptTemplate(promptData{
		ResultToolName:  "communicate",
		AvailableAgents: agents,
		CallableTools:   map[string]bool{"communicate": true, "tool_search": true},
	})
	if err != nil {
		t.Fatalf("render without delegate: %v", err)
	}
	if noDelBody := operationalPromptBody(t, withoutDelegate); strings.Contains(noDelBody, "`delegate`") || strings.Contains(noDelBody, "`tool_search`") || strings.Contains(withoutDelegate, "<available_agents>") {
		t.Errorf("prompt without delegate should omit delegate, tool_search, and <available_agents>:\n%s", withoutDelegate)
	}
}

func TestAgentEntryConciseDescription(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "   \n\t ", ""},
		{"first sentence keeps embedded dot", "Checks v1.0 files. Details follow.", "Checks v1.0 files."},
		{"long single sentence truncated", strings.Repeat("a", 170) + ".", strings.Repeat("a", 157) + "..."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := (agentEntry{Description: tc.in}).ConciseDescription(); got != tc.want {
				t.Errorf("ConciseDescription(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// drainPromptLoadedLabels reads the buffered startup events without
// blocking and returns the PROMPT_LOADED labels in emission order.
func drainPromptLoadedLabels(s *Session) []string {
	var labels []string
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				return labels
			}
			if d, isPromptLoaded := ev.Data.(events.PromptLoadedData); isPromptLoaded {
				labels = append(labels, d.Label)
			}
		default:
			return labels
		}
	}
}

func TestResolveRolePrompt(t *testing.T) {
	t.Parallel()
	agents := fstest.MapFS{
		"scout.md":  {Data: []byte("---\nname: scout\n---\n\n  Scout body.  \n")},
		"empty.md":  {Data: []byte("---\nname: empty\n---\n")},
		"broken.md": {Data: []byte("---\n: bad: yaml: [unclosed\n---\nbody\n")},
	}
	cases := []struct {
		name       string
		override   string
		agent      string
		wantBody   string
		wantSource *promptSource
	}{
		{"override wins, trimmed", "  Override body. ", "scout", "Override body.", &promptSource{Label: "config:role_prompt_override", Size: len("Override body.")}},
		{"bundled body without frontmatter", "", "scout", "Scout body.", &promptSource{Label: "agent:scout", Size: len("Scout body.")}},
		{"an empty body keeps its source", "", "empty", "", &promptSource{Label: "agent:empty", Size: 0}},
		{"unparseable definition", "", "broken", "", nil},
		{"no definition", "", "missing", "", nil},
	}
	for _, tc := range cases {
		body, source := resolveRolePrompt(tc.override, tc.agent, agents)
		if body != tc.wantBody {
			t.Errorf("%s: body = %q, want %q", tc.name, body, tc.wantBody)
		}
		switch {
		case tc.wantSource == nil && source != nil:
			t.Errorf("%s: source = %+v, want none", tc.name, *source)
		case tc.wantSource != nil && (source == nil || *source != *tc.wantSource):
			t.Errorf("%s: source = %v, want %+v", tc.name, source, *tc.wantSource)
		}
	}
}

func TestCollapseBlankLines(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in, want string
	}{
		{"\n\n\n", "\n\n"},
		{"\n\n\n\n", "\n\n"},
		{"\n\n", "\n\n"},
		{"a\n\n\nb", "a\n\nb"},
		{"a\n\nb", "a\n\nb"},
		{"no newlines", "no newlines"},
	}
	for _, tt := range tests {
		got := collapseBlankLines(tt.in)
		if got != tt.want {
			t.Errorf("collapseBlankLines(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// The sandbox line of the system prompt tells the model whether its network is
// on or off, so the two policies must render differently.
func TestSandboxPromptBoundaryDisclosesTheNetworkDecision(t *testing.T) {
	t.Parallel()
	off := sandboxPromptBoundary(agenttest.NetworkEnv(t, false).Sandbox)
	on := sandboxPromptBoundary(agenttest.NetworkEnv(t, true).Sandbox)
	if off == "" || on == "" || off == on {
		t.Fatalf("network off renders %q and network on renders %q, want two different lines", off, on)
	}
}

// The system prompt is sent as a leading text part of the user message, and the
// caller's message is left as it was.
func TestPrependSystemPromptToUserMessage(t *testing.T) {
	t.Parallel()
	user := llm.User("question")

	withPrompt := prependSystemPromptToUserMessage("be brief", user)
	if len(withPrompt.Content) != 2 || withPrompt.Content[0].Kind != llm.ContentText ||
		withPrompt.Content[0].Text != "be brief\n\n" || withPrompt.Content[1].Text != "question" {
		t.Fatalf("combined content = %+v, want the prompt part then the user part", withPrompt.Content)
	}
	if len(user.Content) != 1 {
		t.Fatalf("the caller's message grew to %d parts", len(user.Content))
	}
}

func TestContextLengthGuidanceFollowsTheCompactTool(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, revoke string }{
		{"with-compact-tool", ""},
		{"without-compact-tool", "compact_context"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSession(t)
			if tc.revoke != "" {
				revokePromptTool(s, tc.revoke)
			}
			registered := tc.revoke == ""
			checkPromptInput(t, "canInstructTool compact_context", s.canInstructTool("compact_context"), registered)
			data, _ := s.buildPromptData(s.env)
			checkPromptToolSurface(t, s, data, "compact_context", registered)
			nudge := contextmgr.SelfCompactNudge(s.canInstructTool("compact_context"), nil)
			checkPromptInput(t, "contextmgr.SelfCompactNudge names compact_context", strings.Contains(nudge, "compact_context"), registered)
		})
	}
}

// TestSessionLinksPrompt checks that the Session links heading renders when
// urls_add is registered and is omitted when it is absent.
func TestSessionLinksPrompt(t *testing.T) {
	t.Parallel()
	const heading = "## Session links"
	sess := newSession(t)
	data, _ := sess.buildPromptData(sess.env)
	checkPromptInput(t, "HasTool urls_add (present)", data.HasTool("urls_add"), true)
	prompt := renderPromptChecked(t, sess)
	if section := systemPromptSection(t, prompt, heading); section == "" {
		t.Fatalf("expected non-empty %q section when urls_add is registered", heading)
	}

	revokePromptTool(sess, "urls_add")
	data, _ = sess.buildPromptData(sess.env)
	checkPromptInput(t, "HasTool urls_add (removed)", data.HasTool("urls_add"), false)
	prompt = renderPromptChecked(t, sess)
	if strings.Contains(prompt, "\n"+heading+"\n") {
		t.Fatalf("system prompt still renders %q after removing urls_add", heading)
	}
}

func TestFinishingPromptGating(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		delegate    bool
		allowance   int
		worktree    bool
		disposeOnly bool
	}{
		{name: "root", worktree: true},
		{name: "root-without-worktree-tool"},
		{name: "isolated-coordinator", delegate: true, allowance: 1, worktree: true, disposeOnly: true},
		{name: "isolated-leaf", delegate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var sess *Session
			if tc.delegate {
				sess = newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{
					MaxSubagentDepth: 3,
					spawn: spawnConfig{
						parentSessionID:     "finishing-prompt-parent",
						depth:               1,
						delegationAllowance: tc.allowance,
						isolation:           "worktree",
					},
					testOnly: testConfig{skipGitSnapshot: true},
				}))
			} else {
				sess = buildRootInteractiveAnthropicSession(t)
				if !tc.worktree {
					revokePromptTool(sess, "manage_worktree")
				}
			}
			data, _ := sess.buildPromptData(sess.env)
			checkPromptToolSurface(t, sess, data, "manage_worktree", tc.worktree)
			checkPromptInput(t, "IsSubagent", data.IsSubagent, tc.delegate)
			checkPromptInput(t, "worktreeDisposeOnly", sess.worktreeDisposeOnly, tc.disposeOnly)
			checkPromptInput(t, "WorktreeDisposeOnly", data.WorktreeDisposeOnly, tc.disposeOnly)
		})
	}
}

// TestSystemPromptShellBulletTeachesRunBare proves the shell guidance bullet
// renders when shell and read_transcript are callable, names the head/tail
// pipe-target commands as inline code only with the shell tool, and selects
// the direct reader route from the DirectReader typed input.
func TestSystemPromptShellBulletTeachesRunBare(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	data, _ := sess.buildPromptData(sess.env)
	checkPromptInput(t, "HasTool shell", data.HasTool("shell"), true)
	checkPromptInput(t, "HasTool read_transcript", data.HasTool("read_transcript"), true)
	checkPromptInput(t, "DirectReader", data.DirectReader, true)
	prompt := renderPromptChecked(t, sess)
	body := operationalPromptBody(t, prompt)
	if !promptHasInlineCodePrefix(body, "read_transcript(") {
		t.Fatal("rendered prompt lacks the direct read_transcript invocation")
	}
	if promptHasInlineCodePrefix(body, "tools.read_transcript") {
		t.Fatal("direct-reader session rendered the nested run_code route")
	}
	revokePromptTool(sess, "shell")
	withoutShell := renderPromptChecked(t, sess)
	checkShellPipeGuidanceTokens(t, prompt, withoutShell)
}

// TestSystemPromptShellBulletOmitsReadTranscriptWhenAbsent proves a session
// whose registry lost read_transcript names no tool it cannot call while the
// shell guidance still names head/tail only when shell is callable.
func TestSystemPromptShellBulletOmitsReadTranscriptWhenAbsent(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	revokePromptTool(sess, "read_transcript")
	data, _ := sess.buildPromptData(sess.env)
	checkPromptInput(t, "HasTool shell", data.HasTool("shell"), true)
	checkPromptInput(t, "HasTool read_transcript", data.HasTool("read_transcript"), false)
	checkPromptInput(t, "DirectReader", data.DirectReader, false)
	prompt := renderPromptChecked(t, sess)
	if strings.Contains(prompt, "read_transcript") {
		t.Fatal("system prompt names read_transcript after the session lost it")
	}
	revokePromptTool(sess, "shell")
	withoutShell := renderPromptChecked(t, sess)
	checkShellPipeGuidanceTokens(t, prompt, withoutShell)
}

// TestSystemPromptShellBulletRoutesNestedReaderThroughRunCode proves a
// code-mode-only session keeps read_transcript callable through run_code but
// not on the direct surface: DirectReader stays false, the prompt renders the
// tools.read_transcript route while the shell guidance still names the
// head/tail pipe targets.
func TestSystemPromptShellBulletRoutesNestedReaderThroughRunCode(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	data, _ := sess.buildPromptData(sess.env)
	checkPromptInput(t, "HasTool shell", data.HasTool("shell"), true)
	checkPromptInput(t, "HasTool read_transcript", data.HasTool("read_transcript"), true)
	checkPromptInput(t, "DirectReader", data.DirectReader, false)
	prompt := renderPromptChecked(t, sess)
	body := operationalPromptBody(t, prompt)
	if !promptHasInlineCodePrefix(body, "tools.read_transcript") {
		t.Fatal("code-mode-only session did not route the nested reader through run_code")
	}
	if promptHasInlineCodePrefix(body, "read_transcript(") {
		t.Fatal("code-mode-only session taught a direct read_transcript call")
	}
	revokePromptTool(sess, "shell")
	withoutShell := renderPromptChecked(t, sess)
	checkShellPipeGuidanceTokens(t, prompt, withoutShell)
}

func markGitRoot(t *testing.T, dir string) {
	t.Helper()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatalf("Mkdir .git: %v", err)
	}
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmdOut, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(cmdOut))
		}
	}

	run("init")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")
	_ = os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi\n"), 0o644)
	run("add", "README.md")
	run("commit", "-m", "init")
}

func requireUserDoc(t *testing.T, path string) ProjectDoc {
	t.Helper()
	doc, ok := workspace.LoadUserDoc(path)
	if !ok || doc.Path == "" {
		t.Fatalf("missing personal document for %q", path)
	}
	return doc
}

// The default newSession fixture must read no ambient personal doc: with no
// explicit cfg it points AgentsDocPath at an isolated path that does not
// exist, so a <config root>/AGENTS.md in the test environment can never leak
// into the session's cached instruction docs.
func TestNewSession_DefaultIsolatesThePersonalDoc(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	if err := os.MkdirAll(filepath.Join(configHome, "evener"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configHome, "evener", UserDocFile), []byte("AMBIENT\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	sess := newSession(t)
	path := workspace.PersonalDocPath(sess.cfg.AgentsDocPath, UserDocFile)
	if path == "" {
		t.Fatal("default AgentsDocPath resolves to no path, want an isolated path")
	}
	if _, ok := workspace.LoadUserDoc(path); ok {
		t.Fatalf("default AgentsDocPath %q loads a personal doc, want an absent one", sess.cfg.AgentsDocPath)
	}
	for _, doc := range sess.projectDocs {
		if doc.Content == "AMBIENT\n" {
			t.Fatalf("cached project docs contain the ambient personal doc: %+v", sess.projectDocs)
		}
	}
}
