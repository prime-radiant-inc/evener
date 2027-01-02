package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// Stopping an inline worktree child, or tearing down its cell, disposes the
// lane on the lane cleanup budget. The stop's own deadline bounds the stop
// only. A caller that has gone away, as after an interrupt, does not end the
// disposal. A cleanup budget too short for the disposal leaves the lane in
// place: Stop reports it, and a dispose or the session's close finishes it.

func TestInlineDelegate_StopRemovesTheWorktreeLaneAfterTheCallerIsCancelled(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	r := newInlineWorktreeRepo(t, blockingWorktreeChildren(started))
	spawned := spawnWorktreeChild(t, r, "outer-cancelled-stop", "cell-cancelled-stop", started)
	lanePath := worktreeChildLane(t, r, spawned)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	stopOut, err := r.s.codeMode.AgentHost().Stop(cancelled, spawned.ID)
	if err != nil {
		t.Fatalf("stop worktree child: %v", err)
	}
	if worktree.CheckoutPresent(lanePath) {
		t.Fatalf("lane %s was kept after the caller was cancelled; the disposal ran on the caller's context instead of the cleanup budget", lanePath)
	}
	if got, _ := stopOut.(map[string]any)["worktree"]; got != nil {
		t.Fatalf("Stop reported a kept worktree %v; want none", got)
	}
	assertInlineChildReleased(t, r, spawned.ID)
}

func TestInlineDelegate_TeardownCellRemovesWorktreeLanesAfterTheCallerIsCancelled(t *testing.T) {
	t.Parallel()
	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{})
	r := newInlineWorktreeRepo(t, blockingWorktreeChildren(firstStarted, secondStarted))
	const cellID = "cell-cancelled-teardown"
	first := spawnWorktreeChild(t, r, "outer-cancelled-teardown-1", cellID, firstStarted)
	second := spawnWorktreeChild(t, r, "outer-cancelled-teardown-2", cellID, secondStarted)
	lanes := []string{worktreeChildLane(t, r, first), worktreeChildLane(t, r, second)}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	r.s.codeMode.AgentHost().TeardownCell(cancelled, cellID)
	for _, lanePath := range lanes {
		if worktree.CheckoutPresent(lanePath) {
			t.Fatalf("lane %s was kept after the caller was cancelled; its disposal ran on the caller's context instead of the cleanup budget", lanePath)
		}
	}
}

func TestInlineDelegate_StopKeepsTheWorktreeLaneWhenTheCleanupBudgetRunsOut(t *testing.T) {
	started := make(chan struct{})
	r := newInlineWorktreeRepo(t, blockingWorktreeChildren(started))
	spawned := spawnWorktreeChild(t, r, "outer-short-budget-stop", "cell-short-budget-stop", started)
	lanePath := worktreeChildLane(t, r, spawned)

	// The cleanup budget has already run out, while the stop's own deadline has
	// plenty of time.
	shortenCloseCascadeBudget(t, 0)

	stopOut, err := r.s.codeMode.AgentHost().Stop(context.Background(), spawned.ID)
	if err != nil {
		t.Fatalf("stop worktree child: %v", err)
	}
	if !worktree.CheckoutPresent(lanePath) {
		t.Fatalf("lane %s was removed with no cleanup budget left; its disposal ran on the stop's own deadline instead of the cleanup budget", lanePath)
	}
	stopMap, ok := stopOut.(map[string]any)
	if !ok {
		t.Fatalf("Stop returned %T (%v), want map[string]any", stopOut, stopOut)
	}
	if got, _ := stopMap["worktree"].(string); filepath.Clean(got) != filepath.Clean(lanePath) {
		t.Fatalf("Stop reported worktree %q, want the lane it kept %q", got, lanePath)
	}
}

func TestInlineDelegate_TeardownCellKeepsWorktreeLanesWhenTheCleanupBudgetRunsOut(t *testing.T) {
	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{})
	r := newInlineWorktreeRepo(t, blockingWorktreeChildren(firstStarted, secondStarted))
	const cellID = "cell-short-budget-teardown"
	first := spawnWorktreeChild(t, r, "outer-short-budget-teardown-1", cellID, firstStarted)
	second := spawnWorktreeChild(t, r, "outer-short-budget-teardown-2", cellID, secondStarted)
	lanes := []string{worktreeChildLane(t, r, first), worktreeChildLane(t, r, second)}

	// The cleanup budget has already run out, while the teardown's own deadline
	// has plenty of time.
	shortenCloseCascadeBudget(t, 0)

	r.s.codeMode.AgentHost().TeardownCell(context.Background(), cellID)
	for _, lanePath := range lanes {
		if !worktree.CheckoutPresent(lanePath) {
			t.Fatalf("lane %s was removed with no cleanup budget left; its disposal ran on the teardown's own deadline instead of the cleanup budget", lanePath)
		}
	}
}

// blockingWorktreeChildren scripts one waiting child per channel: the i-th
// child closes started[i] when it begins and waits until it is stopped.
func blockingWorktreeChildren(started ...chan struct{}) *inlineBlockingAdapter {
	scripts := make([]func(context.Context, llm.Request) (llm.Response, error), len(started))
	for i, begun := range started {
		scripts[i] = func(ctx context.Context, _ llm.Request) (llm.Response, error) {
			close(begun)
			<-ctx.Done()
			return llm.Response{}, ctx.Err()
		}
	}
	return &inlineBlockingAdapter{childScripts: scripts}
}

func newInlineWorktreeRepo(t *testing.T, adapter *inlineBlockingAdapter) *wtRepo {
	t.Helper()
	client := llm.NewClient()
	client.Register(adapter)
	r := newWorktreeRepoWithConfig(t, SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		testOnly:         testConfig{minimalSystemPrompt: true, noSyncJobStore: true},
	}, withClient(client), withProfile(withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))))
	adapter.setRootID(r.s.ID())
	return r
}

// spawnWorktreeChild starts an inline child in its own worktree and returns
// once the child is running.
func spawnWorktreeChild(t *testing.T, r *wtRepo, outerCallID, cellID string, started <-chan struct{}) codemode.BridgeAgentSpawnResult {
	t.Helper()
	spawned, err := r.s.codeMode.AgentHost().Spawn(context.Background(), context.Background(), outerCallID, cellID, codemode.BridgeAgentRunRequest{
		Prompt:    "worktree child",
		Isolation: "worktree",
	})
	if err != nil {
		t.Fatalf("spawn worktree child: %v", err)
	}
	<-started
	return spawned
}

func worktreeChildLane(t *testing.T, r *wtRepo, spawned codemode.BridgeAgentSpawnResult) string {
	t.Helper()
	lanePath := delegateAggregateSnapshot(t, r.s.delegateController, spawned.ID).Descriptor.WorkingDir
	if !worktree.CheckoutPresent(lanePath) {
		t.Fatalf("worktree lane %s is not present after spawn", lanePath)
	}
	return lanePath
}

// assertInlineChildReleased fails when a stopped child still holds a resident
// session.
func assertInlineChildReleased(t *testing.T, r *wtRepo, id string) {
	t.Helper()
	r.s.delegateController.mu.Lock()
	live := r.s.delegateController.live[id]
	r.s.delegateController.mu.Unlock()
	if live != nil && live.runtime != nil {
		t.Fatalf("stopped child %s still holds its resident session", id)
	}
}

// The parent and child use real sessions, tools and managed git worktrees; only
// model responses are scripted so both lifecycle branches stay deterministic.
func TestDelegateDisposalHint_DelegateSendReportsFinalWorktreeState(t *testing.T) {
	for _, dirty := range []bool{false, true} {
		name := "clean"
		if dirty {
			name = "dirty"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var childSteps []func(llm.Request) llm.Response
			if dirty {
				childSteps = append(childSteps,
					func(llm.Request) llm.Response {
						return agenttest.ToolCallResponse(writeFileCall("dirty-file", "CHILD_WORK.txt", "dirty worktree e2e"))
					},
					func(req llm.Request) llm.Response {
						if text := toolResultTextForCall(req, "dirty-file"); !strings.Contains(text, "wrote 18 bytes to CHILD_WORK.txt") {
							t.Errorf("write_file result = %q, want success", text)
						}
						return communicateWithDefaultOutput("created the uncommitted file")
					},
				)
			} else {
				childSteps = append(childSteps, func(llm.Request) llm.Response {
					return communicateWithDefaultOutput("made no worktree changes")
				})
			}
			childSteps = append(childSteps, func(llm.Request) llm.Response {
				return communicateWithDefaultOutput("follow-up complete")
			})
			childClient := llm.NewClient()
			childClient.Register(newFakeAdapter("openai", childSteps...))
			registerTestSessionNamer(childClient)

			repo := newRetirementWorktreeRepo(t)
			repo.s.cfg.testOnly.childClientFactory = func() *llm.Client { return childClient }

			var created delegateCreateResult
			var sendOutput string
			// sendRequested makes the fetch turn a one-shot: the product folds a
			// child's pending report into the next turn as a steering row, so the
			// fetch input need not be the request's last user message, and it never
			// leaves history once it has run.
			sendRequested := false
			createArgs, err := json.Marshal(map[string]any{
				"prompt":    "Create CHILD_WORK.txt in your worktree and report completion.",
				"isolation": "worktree",
				"name":      "disposal-hint-e2e",
			})
			if err != nil {
				t.Fatalf("marshal delegate args: %v", err)
			}
			parentAdapter := &agenttest.ScriptedAdapter{Provider: "openai", Responder: func(req llm.Request) llm.Response {
				if created.DelegateID == "" {
					if creationOutput := toolResultTextForCall(req, "create-worktree"); creationOutput != "" {
						if err := json.Unmarshal([]byte(creationOutput), &created); err != nil {
							t.Errorf("decode delegate creation result %q: %v", creationOutput, err)
							return communicateWithDefaultOutput("delegate creation result could not be decoded")
						}
						return communicateWithDefaultOutput("child created")
					}
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "create-worktree", Name: "delegate", Arguments: createArgs, Type: "function"})
				}
				if output := toolResultTextForCall(req, "send-worktree"); output != "" {
					sendOutput = output
					return communicateWithDefaultOutput("delegate result received")
				}
				if !sendRequested && requestContainsText(req, "fetch final child result") {
					sendRequested = true
					args, err := json.Marshal(map[string]any{
						"to":          created.DelegateID,
						"content":     "Report completion and make no further filesystem changes.",
						"max_wait_ms": 60_000,
					})
					if err != nil {
						t.Errorf("marshal delegate_send args: %v", err)
						return communicateWithDefaultOutput("delegate_send args could not be encoded")
					}
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "send-worktree", Name: "delegate_send", Arguments: args, Type: "function"})
				}
				return communicateWithDefaultOutput("delegate notification received")
			}}
			repo.s.client.Register(parentAdapter)

			turnCtx := tripwireCtx(t)
			if _, err := repo.s.ProcessInput(turnCtx, "create isolated child", nil); err != nil {
				t.Fatalf("create-child ProcessInput: %v", err)
			}
			if created.DelegateID == "" || created.ChildSessionID == "" {
				t.Fatalf("delegate creation result = %+v", created)
			}
			// Unchanged is what a finished run left, so a start never claims it.
			if created.Worktree != nil && created.Worktree.Unchanged {
				t.Fatalf("creation result says the lane is unchanged: %+v", created.Worktree)
			}
			if created.Worktree == nil || created.Worktree.Path == "" {
				t.Fatalf("delegate creation omitted its isolated worktree: %+v", created)
			}
			child := repo.s.subagents.get(created.ChildSessionID)
			if child == nil {
				t.Fatalf("created child session %q is missing", created.ChildSessionID)
			}
			waitSubagentRun(t, child)

			if _, err := repo.s.ProcessInput(turnCtx, "fetch final child result", nil); err != nil {
				t.Fatalf("delegate_send ProcessInput: %v", err)
			}
			if !strings.Contains(sendOutput, "dirty="+strconv.FormatBool(dirty)) {
				t.Fatalf("delegate_send output = %q, want dirty=%t", sendOutput, dirty)
			}
			if !strings.Contains(sendOutput, created.Worktree.Path) || !strings.Contains(sendOutput, created.Worktree.Branch) {
				t.Fatalf("delegate_send output omitted its worktree identity: %q", sendOutput)
			}
			status := strings.TrimSpace(wtGit(t, created.Worktree.Path, "status", "--short"))
			if dirty {
				contents, err := os.ReadFile(filepath.Join(created.Worktree.Path, "CHILD_WORK.txt"))
				if err != nil || string(contents) != "dirty worktree e2e" {
					t.Fatalf("child worktree file = %q, err=%v", contents, err)
				}
				if status != "?? CHILD_WORK.txt" {
					t.Fatalf("dirty child worktree status = %q, want untracked CHILD_WORK.txt", status)
				}
				lane := filepath.Join(repo.s.stateDir, "worktrees")
				if !strings.Contains(sendOutput, lane) {
					t.Fatalf("dirty delegate_send output omitted worktree location: %q", sendOutput)
				}
			} else if status != "" {
				t.Fatalf("clean child worktree status = %q, want clean", status)
			}
			// The finish result carries the signal the parent disposes on, and
			// finishing never removes the lane.
			finished := finishedDelegateWorktree(t, repo.s, created.DelegateID)
			if finished.Unchanged == dirty || finished.Dirty != dirty {
				t.Fatalf("finish result worktree = %+v, want unchanged=%t", finished, !dirty)
			}
			if !strings.Contains(finished.DisposalHint, created.DelegateID) {
				t.Fatalf("finish result omitted its disposal hint: %+v", finished)
			}
			if !worktree.CheckoutPresent(created.Worktree.Path) {
				t.Fatal("finishing removed the delegate's lane")
			}
		})
	}
}

func TestDelegateDisposalHint_UsesImmediateParentToolCapability(t *testing.T) {
	for _, parentCanManage := range []bool{false, true} {
		name := "parent-without-manage-worktree"
		if parentCanManage {
			name = "parent-with-manage-worktree"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo := newRetirementWorktreeRepo(t)
			root := repo.s
			if root.reg.Get("manage_worktree") == nil {
				t.Fatal("root session must retain manage_worktree for this scenario")
			}

			parentTools := []string{"delegate", "delegate_send", "write_file"}
			if parentCanManage {
				parentTools = append(parentTools, "manage_worktree")
			}
			const coordinatorType = "test:limited-coordinator"
			root.plugins.agents[coordinatorType] = plugin.Agent{
				Name:         "limited-coordinator",
				Model:        "inherit",
				Tools:        parentTools,
				SystemPrompt: "Use the supplied tools.",
				PluginName:   "test",
			}

			nestedArgs, err := json.Marshal(map[string]any{
				"prompt":    "Create a dirty isolated child worktree.",
				"isolation": "worktree",
				"name":      "nested-dirty-hint",
			})
			if err != nil {
				t.Fatalf("marshal nested delegate args: %v", err)
			}
			parentSteps := []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return communicateWithDefaultOutput("coordinator ready")
				},
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "create-nested", Name: "delegate", Arguments: nestedArgs, Type: "function"})
				},
				func(req llm.Request) llm.Response {
					if toolResultTextForCall(req, "create-nested") == "" {
						t.Error("coordinator did not receive its nested delegate creation result")
					}
					return communicateWithDefaultOutput("nested child launched")
				},
			}
			for range 4 {
				parentSteps = append(parentSteps, func(llm.Request) llm.Response {
					return communicateWithDefaultOutput("parent handled child notification")
				})
			}
			parentClient := llm.NewClient()
			parentClient.Register(newFakeAdapter("openai", parentSteps...))
			registerTestSessionNamer(parentClient)

			childClient := llm.NewClient()
			childClient.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(writeFileCall("dirty-file", "CHILD_WORK.txt", "nested dirty worktree"))
			}, func(req llm.Request) llm.Response {
				if toolResultTextForCall(req, "dirty-file") == "" {
					t.Error("child did not receive its file-write result")
				}
				return communicateWithDefaultOutput("child worktree updated")
			}))
			registerTestSessionNamer(childClient)

			clients := make(chan *llm.Client, 2)
			clients <- parentClient
			clients <- childClient
			root.cfg.testOnly.childClientFactory = func() *llm.Client { return <-clients }

			allowance := 1
			coordinator := root.createDelegate(context.Background(), delegateArgs{
				Task:                "coordinator startup",
				AgentType:           coordinatorType,
				DelegationAllowance: &allowance,
			})
			if coordinator.Err != nil {
				t.Fatalf("create coordinator: %v", coordinator.Err)
			}
			parent := root.subagents.get(coordinator.ChildSessionID)
			if parent == nil || parent.sess == nil {
				t.Fatalf("coordinator session %q is missing", coordinator.ChildSessionID)
			}
			if got := parent.sess.reg.Get("manage_worktree") != nil; got != parentCanManage {
				t.Fatalf("coordinator manage_worktree capability = %t, want %t", got, parentCanManage)
			}
			waitSubagentRun(t, parent)

			outcome := (delegateRuntime{owner: root}).send(context.Background(), coordinator.DelegateID, "create nested dirty child", 60_000)
			if outcome.result.Err != nil {
				t.Fatalf("send nested-create to coordinator: %v", outcome.result.Err)
			}
			settleSendDelivery(t, root, outcome)

			var nestedID string
			root.delegateController.mu.Lock()
			for id, aggregate := range root.delegateController.durable {
				if aggregate.Descriptor.ParentDelegateID == coordinator.DelegateID {
					nestedID = id
					break
				}
			}
			root.delegateController.mu.Unlock()
			if nestedID == "" {
				t.Fatalf("coordinator %q did not create a nested delegate", coordinator.DelegateID)
			}
			nested := delegateAggregateSnapshot(t, root.delegateController, nestedID)
			if nested.Descriptor.ParentDelegateID != coordinator.DelegateID {
				t.Fatalf("nested delegate parent = %q, want coordinator %q", nested.Descriptor.ParentDelegateID, coordinator.DelegateID)
			}
			child := parent.sess.subagents.get(nested.Descriptor.ChildSessionID)
			if child == nil {
				t.Fatalf("nested child session %q is missing", nested.Descriptor.ChildSessionID)
			}
			waitSubagentRun(t, child)

			nested = delegateAggregateSnapshot(t, root.delegateController, nestedID)
			if nested.LatestPacket == nil {
				t.Fatal("nested delegate has no terminal packet")
			}
			var metadata delegateTerminalPacketMetadata
			if err := json.Unmarshal(nested.LatestPacket.Metadata, &metadata); err != nil {
				t.Fatalf("decode nested terminal metadata: %v", err)
			}
			if metadata.Worktree == nil || !metadata.Worktree.Dirty {
				t.Fatalf("nested terminal worktree report = %+v, want dirty worktree", metadata.Worktree)
			}
			if got := metadata.Worktree.DisposalHint != ""; got != parentCanManage {
				t.Fatalf("nested disposal hint present = %t, want %t based on immediate parent's capability", got, parentCanManage)
			}
			worktreePath := nested.Descriptor.WorkingDir
			if contents, err := os.ReadFile(filepath.Join(worktreePath, "CHILD_WORK.txt")); err != nil || string(contents) != "nested dirty worktree" {
				t.Fatalf("nested worktree file = %q, err=%v", contents, err)
			}
			if status := strings.TrimSpace(wtGit(t, worktreePath, "status", "--short")); status != "?? CHILD_WORK.txt" {
				t.Fatalf("nested dirty worktree status = %q", status)
			}
		})
	}
}

func TestDisposalHint_StableOwnedDelegateDistinguishesDirtyWorktree(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	desc := delegatestore.Descriptor{OwnerSessionID: s.id}
	clean := s.delegateDisposalHint(desc, "dlg_01ISODISPOSALHINT0000001", false, false)
	dirty := s.delegateDisposalHint(desc, "dlg_01ISODISPOSALHINT0000001", true, false)
	if clean == "" || dirty == "" {
		t.Fatalf("clean hint %q and dirty hint %q must both be present", clean, dirty)
	}
	if clean == dirty {
		t.Fatalf("dirty hint must differ from clean disposal guidance: %q", dirty)
	}
	if !strings.Contains(dirty, "force_dirty") {
		t.Fatalf("dirty hint must identify the explicit discard option: %q", dirty)
	}
}

func TestDisposalHint_JSONRoundTripEmitsField(t *testing.T) {
	t.Parallel()
	in := &delegateWorktreeReport{Path: "/lane", Branch: "b", HeadSHA: "abc123", DisposalHint: "cleanup guidance"}
	blob, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(blob), `"disposal_hint":`) {
		t.Fatalf("JSON missing disposal_hint key: %s", blob)
	}
	var back delegateWorktreeReport
	if err := json.Unmarshal(blob, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.DisposalHint != in.DisposalHint || back.HeadSHA != "abc123" {
		t.Fatalf("round trip = %+v", back)
	}
}

func TestDisposalHint_EmptyHintOmittedFromJSON(t *testing.T) {
	t.Parallel()
	blob, err := json.Marshal(&delegateWorktreeReport{Path: "/lane", Branch: "b"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(blob), "disposal_hint") {
		t.Fatalf("empty hint must be omitted, got: %s", blob)
	}
}

func TestDisposalHint_StableOwnershipAndToolGate(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	id := "dlg_01ISODISPOSALHINT0000001"
	if got := s.delegateDisposalHint(delegatestore.Descriptor{OwnerSessionID: "another-session"}, id, true, false); got != "" {
		t.Fatalf("foreign descriptor hint = %q", got)
	}
	s.reg.Remove("manage_worktree")
	if got := s.delegateDisposalHint(delegatestore.Descriptor{OwnerSessionID: s.id}, id, true, false); got != "" {
		t.Fatalf("session without dispose tool hint = %q", got)
	}
}

func TestDisposalHint_UsesCreatorNotPhysicalOwner(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	id := "dlg_01ISODISPOSALHINT0000001"
	// A delegate this session created: the root admitted the runtime, so the
	// owner is someone else and only VisibleSessionID names this session.
	desc := delegatestore.Descriptor{OwnerSessionID: "root-session", VisibleSessionID: s.id}
	if got := s.delegateDisposalHint(desc, id, false, false); !strings.Contains(got, id) {
		t.Fatalf("creator disposal hint = %q, want one naming %s", got, id)
	}
	// The physical owner is not the creator and must not receive the hint.
	desc = delegatestore.Descriptor{OwnerSessionID: s.id, VisibleSessionID: "another-session"}
	if got := s.delegateDisposalHint(desc, id, false, false); got != "" {
		t.Fatalf("physical-owner hint = %q, want none", got)
	}
}

func TestDisposalHint_TerminalMetadataAndInlineResultPreserveHint(t *testing.T) {
	t.Parallel()
	hint := "inspect before disposal; force_dirty discards changes"
	inputs := delegateTerminalRunInputs{
		descriptor: delegatestore.Descriptor{OwnerSessionID: "owner"},
		worktree:   &delegateWorktreeReport{Path: "/lane", Branch: "feature", HeadSHA: "abc123", Ahead: 2, Dirty: true, Unchanged: true, DisposalHint: hint},
	}
	metadata := delegateTerminalMetadataFromRun(inputs)
	if metadata.Worktree == nil || metadata.Worktree.DisposalHint != hint || !metadata.Worktree.Dirty {
		t.Fatalf("terminal worktree metadata = %+v", metadata.Worktree)
	}
	rawMetadata, err := json.Marshal(metadata)
	if err != nil {
		t.Fatalf("marshal terminal metadata: %v", err)
	}
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Metadata: rawMetadata}
	var result sendMessageResult
	populateDelegateSendResult(&result, packet)
	if result.Worktree == nil || result.Worktree.DisposalHint != hint || !result.Worktree.Dirty || !result.Worktree.Unchanged {
		t.Fatalf("inline worktree result = %+v", result.Worktree)
	}
}

func TestDisposalHint_NonIsolatedDelegateHasNoReport(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	if report := s.descriptorWorktreeReport(delegatestore.Descriptor{OwnerSessionID: s.id}, false); report != nil {
		t.Fatalf("non-isolated delegate report = %+v", report)
	}
}

// finishedDelegateWorktree reads the worktree report in the delegate's settled
// terminal packet, the one its parent receives.
func finishedDelegateWorktree(t *testing.T, s *Session, delegateID string) delegateTerminalWorktreeReport {
	t.Helper()
	for _, row := range delegateRowsForSession(s, true) {
		if row.snapshot.id != delegateID || row.snapshot.latestPacket == nil {
			continue
		}
		var metadata delegateTerminalPacketMetadata
		if err := json.Unmarshal(row.snapshot.latestPacket.Metadata, &metadata); err != nil {
			t.Fatalf("decode terminal metadata: %v", err)
		}
		if metadata.Worktree != nil {
			return *metadata.Worktree
		}
	}
	t.Fatalf("delegate %s has no finished worktree report", delegateID)
	return delegateTerminalWorktreeReport{}
}

// keep_branch disposal against real git: the checkout goes, the branch stays.

func laneTip(t *testing.T, r *wtRepo, ref string) string {
	t.Helper()
	return strings.TrimSpace(wtGit(t, r.mainRoot, "rev-parse", ref))
}

func TestDisposeKeepBranch_UnmergedLaneKeepsItsCommits(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	commitStableLaneChange(t, lanePath)
	tip := laneTip(t, r, canaryLaneBranch)

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true})
	if err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if !res.BranchKept || res.Branch != canaryLaneBranch {
		t.Errorf("result = %+v, want kept branch %s", res, canaryLaneBranch)
	}
	if worktree.CheckoutPresent(lanePath) {
		t.Error("lane folder survived")
	}
	if got := laneTip(t, r, canaryLaneBranch); got != tip {
		t.Errorf("branch tip = %s, want %s", got, tip)
	}
	assertStableWorktreeResumable(t, r.s.delegateController, id, false)

	// Disposing again, after the branch has merged, leaves the kept branch alone.
	wtGit(t, r.mainRoot, "merge", "--ff-only", canaryLaneBranch)
	again, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{})
	if err != nil {
		t.Fatalf("second dispose: %v", err)
	}
	if !again.AlreadyDisposed || !again.BranchKept || !r.branchExists(t, canaryLaneBranch) {
		t.Errorf("second dispose = %+v, want already disposed with the branch kept", again)
	}
}

func TestDisposeKeepBranch_UncommittedChangesNeedForceDirty(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLane(t)
	if err := os.WriteFile(filepath.Join(lanePath, "dirty"), []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{Force: true, KeepBranch: true}); err == nil {
		t.Fatal("dirty lane disposed without force_dirty")
	}
	if _, err := os.Stat(filepath.Join(lanePath, "dirty")); err != nil {
		t.Fatalf("refusal removed the uncommitted file: %v", err)
	}
	assertStableWorktreeResumable(t, r.s.delegateController, id, true)

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{ForceDirty: true, KeepBranch: true})
	if err != nil {
		t.Fatalf("force_dirty: %v", err)
	}
	if worktree.CheckoutPresent(lanePath) || !r.branchExists(t, res.Branch) {
		t.Errorf("want folder gone and branch %s kept", res.Branch)
	}
}

// Commits reachable only from the lane's HEAD go away with the folder, so
// keeping the branch is not enough to keep the work.
func TestDisposeKeepBranch_RefusesCommitsTheBranchDoesNotHold(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLane(t)
	wtGit(t, lanePath, "checkout", "--detach")
	commitStableLaneChange(t, lanePath)

	// force_dirty discards uncommitted files, never commits.
	for _, forceDirty := range []bool{false, true} {
		if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{ForceDirty: forceDirty, KeepBranch: true}); err == nil {
			t.Fatalf("force_dirty=%t disposed a lane whose HEAD commits are not on its branch", forceDirty)
		}
	}
	if !worktree.CheckoutPresent(lanePath) {
		t.Fatal("refusal removed the lane")
	}
	assertStableWorktreeResumable(t, r.s.delegateController, id, true)
}

// keep_branch keeps the branch's commits whether or not the lane has them
// checked out.
func TestDisposeKeepBranch_BranchCommitsWithHeadAtBase(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, baseSHA := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	commitStableLaneChange(t, lanePath)
	tip := laneTip(t, r, canaryLaneBranch)
	wtGit(t, lanePath, "checkout", "--detach", baseSHA)

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true})
	if err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if !res.BranchKept || worktree.CheckoutPresent(lanePath) || laneTip(t, r, canaryLaneBranch) != tip {
		t.Errorf("result = %+v, want the folder gone and the branch kept at %s", res, tip)
	}
}

// Commits another branch or a tag holds outlive the folder, so they do not
// block disposal.
func TestDisposeKeepBranch_CommitsAnotherRefHolds(t *testing.T) {
	t.Parallel()
	for _, ref := range []string{"branch", "tag"} {
		t.Run(ref, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
			wtGit(t, lanePath, "checkout", "--detach")
			commitStableLaneChange(t, lanePath)
			wtGit(t, lanePath, ref, "holds-head")

			if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true}); err != nil {
				t.Fatalf("dispose keep_branch: %v", err)
			}
			if worktree.CheckoutPresent(lanePath) || !r.branchExists(t, canaryLaneBranch) {
				t.Error("want the folder gone and the branch kept")
			}
		})
	}
}

// force drops commits only the lane's HEAD holds, and the result names that
// HEAD so they can be recovered.
func TestDisposeForce_NamesDiscardedHead(t *testing.T) {
	t.Parallel()
	for _, keepBranch := range []bool{false, true} {
		t.Run(fmt.Sprintf("keep_branch=%t", keepBranch), func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
			wtGit(t, lanePath, "checkout", "--detach")
			commitStableLaneChange(t, lanePath)
			head := laneTip(t, &wtRepo{mainRoot: lanePath}, "HEAD")

			out, err := r.removeOp(t, map[string]any{"operation": "dispose", "id": id, "force": true, "keep_branch": keepBranch})
			if err != nil {
				t.Fatalf("dispose force: %v", err)
			}
			if warning, _ := out["warning"].(string); !strings.Contains(warning, head) {
				t.Errorf("warning %q does not name %s", warning, head)
			}
			if worktree.CheckoutPresent(lanePath) {
				t.Error("lane folder survived")
			}
		})
	}
}

// With the folder deleted, git's worktree record is all that holds a detached
// HEAD: keep_branch refuses without force, as remove does.
func TestDisposeKeepBranch_DeletedFolderWithDetachedCommits(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	wtGit(t, lanePath, "checkout", "--detach")
	commitStableLaneChange(t, lanePath)
	head := strings.TrimSpace(wtGit(t, lanePath, "rev-parse", "HEAD"))
	wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
	if err := os.RemoveAll(lanePath); err != nil {
		t.Fatal(err)
	}

	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true}); err == nil {
		t.Fatal("disposed a lane whose record alone holds commits")
	}
	assertStableWorktreeResumable(t, r.s.delegateController, id, true)

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{Force: true, KeepBranch: true})
	if err != nil {
		t.Fatalf("dispose force: %v", err)
	}
	if !strings.Contains(res.Warning, head) {
		t.Errorf("warning %q does not name %s", res.Warning, head)
	}
}

func TestDisposeKeepBranch_HalfRemovedUnmergedLane(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	commitStableLaneChange(t, lanePath)
	tip := laneTip(t, r, canaryLaneBranch)
	halfRemoveLane(t, r, lanePath)

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true})
	if err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if !res.BranchKept || laneTip(t, r, canaryLaneBranch) != tip {
		t.Errorf("result = %+v, want the branch kept at %s", res, tip)
	}
	sc, err := worktree.ReadSidecar(r.metaDir(t, r.canonicalMain(t)), id)
	if err != nil || !sc.WorktreeRemoved || sc.TipSHAAtRemoval != tip {
		t.Errorf("sidecar = %+v err=%v, want a removal record at %s", sc, err, tip)
	}
}

func TestDisposeKeepBranch_ToolArgumentAndResult(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	commitStableLaneChange(t, lanePath)

	// removeOp runs any manage_worktree operation; the argument overrides it.
	out, err := r.removeOp(t, map[string]any{"operation": "dispose", "id": id, "keep_branch": true})
	if err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if out["branch"] != canaryLaneBranch || out["branch_kept"] != true {
		t.Errorf("tool result = %v, want branch %s kept", out, canaryLaneBranch)
	}
	if worktree.CheckoutPresent(lanePath) || !r.branchExists(t, canaryLaneBranch) {
		t.Error("want the folder gone and the branch kept")
	}
}

// keep_branch on a lane whose folder is already gone.

// deleteLaneFolder removes the folder by hand, leaving git's locked record.
func deleteLaneFolder(t *testing.T, lanePath string) {
	t.Helper()
	if err := os.RemoveAll(lanePath); err != nil {
		t.Fatal(err)
	}
}

func hasWorktreeRecord(t *testing.T, r *wtRepo, lanePath string) bool {
	t.Helper()
	porcelain := worktree.ParsePorcelain(wtGit(t, r.mainRoot, "worktree", "list", "--porcelain"))
	_, ok := worktree.EntryAt(porcelain, lanePath)
	return ok
}

func TestDisposeKeepBranch_DeletedFolderReleasesTheBranch(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	commitStableLaneChange(t, lanePath)
	deleteLaneFolder(t, lanePath)

	var childID string
	for _, snap := range r.s.delegateController.ownedStableWorktreeSnapshots(r.s) {
		if snap.delegateID == id {
			childID = snap.descriptor.ChildSessionID
			break
		}
	}
	if childID == "" {
		t.Fatal("seeded lane did not record a child session ID")
	}
	parentScratch, err := sandbox.OpenSessionScratch("", r.s.scratchTreeRootID(), r.s.ID())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parentScratch.Dir, "keep.txt"), []byte("parent"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = parentScratch.Retain()
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(parentScratch.Dir)) })
	childScratch, err := sandbox.OpenSessionScratch("", r.s.scratchTreeRootID(), childID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(childScratch.Dir, "work.txt"), []byte("child"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = childScratch.Retain()

	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true}); err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if hasWorktreeRecord(t, r, lanePath) {
		t.Fatal("git still records the dead worktree")
	}
	if _, err := os.Lstat(childScratch.Dir); !os.IsNotExist(err) {
		t.Errorf("deleted-checkout keep_branch left child scratch %s: %v", childScratch.Dir, err)
	}
	if _, err := os.Stat(filepath.Join(parentScratch.Dir, "keep.txt")); err != nil {
		t.Errorf("deleted-checkout keep_branch removed parent scratch: %v", err)
	}
	wtGit(t, r.mainRoot, "checkout", canaryLaneBranch)
}

func TestDisposeKeepBranch_DeletedFolderKeepsAForeignLock(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", "someone else's", lanePath)
	deleteLaneFolder(t, lanePath)

	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true}); err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if !hasWorktreeRecord(t, r, lanePath) || !r.branchExists(t, canaryLaneBranch) {
		t.Error("want the foreign-locked record and the branch left alone")
	}
}

// A retry after a disposal that died before writing its removal record.
func TestDisposeKeepBranch_AlreadyDisposedWithoutRecordKeepsTheBranch(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	// No commits: the branch is merged, which plain disposal deletes.
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	halfRemoveLane(t, r, lanePath)
	if _, _, _, err := r.s.delegateController.closeStableWorktreeResumability(r.s, id, stableWorktreeDisposalReason, false); err != nil {
		t.Fatal(err)
	}

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true})
	if err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	if !res.BranchKept || !r.branchExists(t, canaryLaneBranch) {
		t.Errorf("result = %+v, want the branch kept", res)
	}
}

// When git cannot confirm the branch, keep_branch reports that and deletes
// nothing.
func TestDisposeKeepBranch_HalfRemovedBranchCheckFailureDeletesNothing(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	failure := errors.New("git broke")
	var deleted bool
	run := worktree.GitRunner(func(args ...string) (string, error) {
		deleted = deleted || slices.Contains(args, "-D")
		if slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "refs/heads/") }) {
			return "", failure
		}
		return "", nil
	})
	metaDir := t.TempDir()
	lane := isolationLane{delegateID: "dlg_x", path: "/gone", branch: "work", keepBranch: true}
	if err := worktree.WriteSidecarExcl(metaDir, "dlg_x", worktree.Sidecar{Name: "dlg_x"}); err != nil {
		t.Fatal(err)
	}

	_, err := s.worktreeRuntime().KeepHalfRemovedBranch(run, execenv.NewLocalExecutionEnvironment(t.TempDir()), lane.toWorktree(), metaDir)
	if !errors.Is(err, failure) {
		t.Errorf("err = %v, want the git failure", err)
	}
	if deleted {
		t.Error("keep_branch deleted the branch")
	}
	if _, err := worktree.ReadSidecar(metaDir, "dlg_x"); err != nil {
		t.Errorf("the lane's record is gone: %v", err)
	}
}

// A disposal can die after it closed the delegate and before it released the
// lock. Disposing again still clears git's record of the deleted folder.
func TestDispose_AlreadyDisposedClearsItsOwnLock(t *testing.T) {
	t.Parallel()
	for _, keepBranch := range []bool{false, true} {
		t.Run(fmt.Sprintf("keep_branch=%t", keepBranch), func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
			if _, _, _, err := r.s.delegateController.closeStableWorktreeResumability(r.s, id, stableWorktreeDisposalReason, false); err != nil {
				t.Fatal(err)
			}
			deleteLaneFolder(t, lanePath)

			if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: keepBranch}); err != nil {
				t.Fatalf("dispose: %v", err)
			}
			if hasWorktreeRecord(t, r, lanePath) {
				t.Error("git still records the dead worktree")
			}
			if r.branchExists(t, canaryLaneBranch) != keepBranch {
				t.Errorf("branch kept = %t, want %t", !keepBranch, keepBranch)
			}
		})
	}
}

// A worktree someone adds for the kept branch, where the lane was, is theirs.
func TestDispose_AgainKeepsAWorktreeAddedForTheKeptBranch(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{KeepBranch: true}); err != nil {
		t.Fatalf("dispose keep_branch: %v", err)
	}
	wtGit(t, r.mainRoot, "worktree", "add", lanePath, canaryLaneBranch)

	for _, opts := range []worktree.DisposeOptions{{}, {KeepBranch: true}, {Force: true, ForceDirty: true}} {
		_, _ = r.s.worktreeDispose(context.Background(), id, opts)
		if !worktree.CheckoutPresent(lanePath) || !hasWorktreeRecord(t, r, lanePath) || !r.branchExists(t, canaryLaneBranch) {
			t.Fatalf("dispose %+v took a worktree that is not the delegate's", opts)
		}
	}
}

// The divergent-branch lifecycle canary (the delegate-lane branch-names
// design): one lane shape — a git branch that differs from its directory name —
// driven through every branch-acting disposal surface. Every test cuts its lane
// on a mnemonic branch and asserts the surface deletes or reports THAT branch,
// never the delegate id, so a surface that regresses to the name fails
// behaviorally. This is the only enforcement available for a rule the Go
// compiler cannot check.
//
// REAL git throughout: each assertion is a registry or ref effect (a branch
// deleted, a worktree deregistered, a sidecar removed) only git can produce —
// exactly what the divergent shape stresses, because the branch the surface
// must act on is not the name it addresses the lane by.

const canaryLaneBranch = "canary-mnemonic-lane"

// halfRemoveLane takes a LOCKED lane out of band down to the half-removed
// residue shape: worktree gone, branch and sidecar remain (a crash between `git
// worktree remove` and the branch delete).
func halfRemoveLane(t *testing.T, r *wtRepo, lanePath string) {
	t.Helper()
	wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
	wtGit(t, r.mainRoot, "worktree", "remove", "--force", "--", lanePath)
}

func assertCanaryLaneGone(t *testing.T, r *wtRepo, delegateID, lanePath string) {
	t.Helper()
	assertNoDelegateLane(t, r, delegateID, lanePath)
	if r.branchExists(t, canaryLaneBranch) {
		t.Error("the named branch survived")
	}
}

// The full-lane dispose arm must delete the named branch and report it.
func TestDelegateLaneBranchCanary_DisposeFullLane(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{})
	if err != nil {
		t.Fatalf("dispose: %v", err)
	}
	if res.Branch != canaryLaneBranch {
		t.Errorf("result Branch = %q, want %q", res.Branch, canaryLaneBranch)
	}
	assertCanaryLaneGone(t, r, id, lanePath)
}

// A lane record that never resolved its branch (a future caller's omission)
// must not let the mechanics delete the sidecar and strand the real branch
// behind it: nothing is touched, and the lane stays exactly as it was.
func TestDelegateLaneBranchCanary_UnresolvedBranchLeavesLaneForSweep(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)

	local := r.s.currentEnv().(*execenv.LocalExecutionEnvironment)
	controlEnv, _, done, ok := worktree.LaneControlEnv(local, r.s.currentStateDir(), lanePath)
	if !ok {
		t.Fatal("LaneControlEnv failed")
	}
	defer done()
	run := r.s.newWorktreeGitRunner(context.Background(), controlEnv)
	metaDir := r.metaDir(t, r.canonicalMain(t))
	entry, lockErr := worktree.ReadEntry(run, lanePath)
	if lockErr != nil || !entry.Locked {
		t.Fatalf("lock state: locked=%v err=%v", entry.Locked, lockErr)
	}
	st := entry.LockState(r.s.id, id)

	outcome, _ := r.s.worktreeRuntime().DisposeUnchangedLaneMechanics(run, controlEnv, st, worktree.IsolationLane{DelegateID: id, Path: lanePath}, metaDir, downgradeUnlockKeep, false, r.s.worktree.Seams.DisposeBeforeRemove)

	if outcome != laneDeclined {
		t.Fatalf("outcome = %v, want laneDeclined (nothing touched)", outcome)
	}
	if !r.lanePresent(lanePath) {
		t.Error("the lane directory was touched")
	}
	if !r.branchExists(t, canaryLaneBranch) {
		t.Error("the named branch was touched")
	}
	if _, err := worktree.ReadSidecar(metaDir, id); err != nil {
		t.Errorf("the sidecar was deleted: %v", err)
	}
}

// A pre-existing branch refuses the spawn with zero residue: no sidecar, no
// lane directory, and the existing branch's tip untouched. The refusal is
// newly reachable for delegate lanes — a user-supplied name can collide where
// a freshly-minted delegate id never could.
func TestDelegateLaneBranchCanary_CollisionRefusesWithZeroResidue(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	takenTip := r.commitInMainCheckout(t, "taken-branch", "taken.txt", "taken\n", "advance taken-branch")
	args := delegateArgs{Task: "collide", DelegationAllowance: new(0), Isolation: "worktree", Name: "taken-branch"}
	runtime, reservation, project := reserveWorktreeIsolatedDelegateArgs(t, r.s, args)

	_, err := runtime.prepareIsolation(context.Background(), reservation, project, nil)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("collision: err = %v, want the branch-exists refusal", err)
	}
	if _, scErr := worktree.ReadSidecar(r.metaDir(t, r.canonicalMain(t)), reservation.delegateID); !os.IsNotExist(scErr) {
		t.Errorf("a refused collision left a sidecar: %v", scErr)
	}
	if r.branchExists(t, reservation.delegateID) {
		t.Error("a refused collision left a delegate-id branch")
	}
	if r.lanePresent(reservation.worktreePath) {
		t.Error("a refused collision left a lane directory")
	}
	if got := strings.TrimSpace(wtGit(t, r.mainRoot, "rev-parse", "refs/heads/taken-branch")); got != takenTip {
		t.Errorf("the taken branch's tip moved: got %s, want %s", got, takenTip)
	}
}

// A legacy sidecar that records no branch disposes by the fallback (the lane
// name), never silently skipping the branch delete.
func TestDelegateLaneBranchCanary_LegacySidecarFallsBackToName(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, "")
	if err := r.s.worktreeRuntime().UpdateSidecar(r.metaDir(t, r.canonicalMain(t)), id, func(sc *worktree.Sidecar) { sc.Branch = "" }); err != nil {
		t.Fatalf("strip the sidecar's branch: %v", err)
	}

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{})
	if err != nil {
		t.Fatalf("dispose a legacy-branch-less lane: %v", err)
	}
	if res.Branch != id {
		t.Errorf("result Branch = %q, want the name fallback %q", res.Branch, id)
	}
	assertNoDelegateLane(t, r, id, lanePath)
}

// The half-removed arm (worktree gone, branch and sidecar remain) must judge
// the named branch's tip and delete the named branch.
func TestDelegateLaneBranchCanary_DisposeHalfRemovedLane(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	halfRemoveLane(t, r, lanePath)

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{})
	if err != nil {
		t.Fatalf("dispose half-removed lane: %v", err)
	}
	if res.Branch != canaryLaneBranch {
		t.Errorf("result Branch = %q, want %q", res.Branch, canaryLaneBranch)
	}
	if !strings.Contains(res.Message, canaryLaneBranch) {
		t.Errorf("message = %q, want it to name the deleted branch %q", res.Message, canaryLaneBranch)
	}
	assertCanaryLaneGone(t, r, id, lanePath)
}

// The already-disposed remnants arm (idempotent re-dispose after a crash
// between the worktree remove and the branch delete) must still clean up the
// named branch.
func TestDelegateLaneBranchCanary_DisposeAlreadyDisposedRemnants(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	closeStableWorktreeForTest(t, r.s, id, stableWorktreeDisposalReason)
	halfRemoveLane(t, r, lanePath)

	res, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{})
	if err != nil {
		t.Fatalf("re-dispose of an already-disposed half-removed lane: %v", err)
	}
	if !res.AlreadyDisposed {
		t.Errorf("AlreadyDisposed = %v, want true", res.AlreadyDisposed)
	}
	assertCanaryLaneGone(t, r, id, lanePath)
}

// Close-time disposal must delete the named branch of an unchanged lane.
func TestDelegateLaneBranchCanary_CloseTimeDisposal(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)

	r.s.Close()

	assertCanaryLaneGone(t, r, id, lanePath)
}

// remove's sanctioned cascade on a retained-idle delegate lane must report the
// lane's actual branch, and the cascade must have deleted it.
func TestDelegateLaneBranchCanary_RemoveCascadeReportsNamedBranch(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	// The lock gate refuses a dlg-marked lane regardless of force (a live
	// delegate's lane is not the remover's to unlock through remove), so take
	// the crash-residue shape: unlocked lane, retained-idle delegate still
	// blocking it, which is what the force cascade exists for.
	r.unlockLane(t, lanePath)

	out, err := r.removeOp(t, map[string]any{"name": id, "force": true})
	if err != nil {
		t.Fatalf("remove force (sanctioned cascade): %v", err)
	}
	if got := out["branch"]; got != canaryLaneBranch {
		t.Errorf("remove result branch = %v, want %q (the lane's actual branch)", got, canaryLaneBranch)
	}
	assertCanaryLaneGone(t, r, id, lanePath)
}

// The P3 residue sweep (sweep pass 1 through collectLane) must collect an
// unlocked, unchanged, past-grace foreign lane by deleting its named branch.
func TestDelegateLaneBranchCanary_P3ResidueSweepCollectsNamedBranch(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedForeignUnlockedLaneOnBranch(t, canaryLaneBranch)
	r.ageBeyondGrace(t, id)

	r.s.worktreeRuntime().RunLaneResidueSweep(context.Background(), r.s.residueSweepPolicy(), r.s.worktree.Seams.BeforeStrandedMarkerRelease)

	assertCanaryLaneGone(t, r, id, lanePath)
}

// Prune sweep 2 (sidecar reconciliation: worktree gone, branch and sidecar
// remain) must resolve the orphan's named branch — not the sidecar's Name — or
// it would misread the lane as branch-less, delete the sidecar, and strand the
// named branch behind it.
func TestDelegateLaneBranchCanary_Sweep2CollectsNamedBranch(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id := r.s.delegateController.newDelegateID()
	lanePath, _, _, _, _, err := r.s.createDelegateWorktree(context.Background(), id, canaryLaneBranch)
	if err != nil {
		t.Fatalf("createDelegateWorktree: %v", err)
	}
	halfRemoveLane(t, r, lanePath)
	ageSidecar(t, r.metaDir(t, r.canonicalMain(t)), id, worktree.ReconcileGrace+time.Minute)

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	e := findSweepEntry(t, sweepEntries(t, out, "removed"), id)
	if e == nil {
		t.Fatal("the divergent orphan lane was not reported removed")
	}
	if e["reason"] != "unchanged" {
		t.Errorf("reason = %v, want unchanged (tip == base)", e["reason"])
	}
	assertCanaryLaneGone(t, r, id, lanePath)
}

// remove steps 9-10 (delete_branch) must act on the named branch of a
// record-less divergent lane — the arm the force-cascade canary never reaches,
// because the cascade arm returns before step 9.
func TestDelegateLaneBranchCanary_RemoveDeleteBranch(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedForeignUnlockedLaneOnBranch(t, canaryLaneBranch)

	out, err := r.removeOp(t, map[string]any{"name": id, "delete_branch": true})
	if err != nil {
		t.Fatalf("remove delete_branch: %v", err)
	}
	if got := out["branch"]; got != canaryLaneBranch {
		t.Errorf("remove result branch = %v, want %q", got, canaryLaneBranch)
	}
	if out["branch_deleted"] != true {
		t.Errorf("branch_deleted = %v, want true (unchanged lane: tip == base)", out["branch_deleted"])
	}
	assertCanaryLaneGone(t, r, id, lanePath)
}

// A branch any existing sidecar claims refuses the spawn even when git no
// longer has the branch (the residue a failed sidecar delete can leave after a
// branch collection). Without the refusal a stale sidecar and a new lane would
// both claim the branch, and sweep pass 2 would judge each claim by its own —
// possibly outdated — metadata, deleting the new lane's branch. The stale
// claim itself must be untouched: creation is not sweep.
func TestDelegateLaneBranchCanary_CreationRefusesSidecarClaimedBranch(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	halfRemoveLane(t, r, lanePath)
	wtGit(t, r.mainRoot, "branch", "-D", canaryLaneBranch)

	args := delegateArgs{Task: "reclaim", DelegationAllowance: new(0), Isolation: "worktree", Name: canaryLaneBranch}
	runtime, reservation, project := reserveWorktreeIsolatedDelegateArgs(t, r.s, args)

	_, err := runtime.prepareIsolation(context.Background(), reservation, project, nil)
	if err == nil || !strings.Contains(err.Error(), "claimed") {
		t.Fatalf("reclaim a sidecar-claimed branch: err = %v, want the claim refusal", err)
	}
	if _, scErr := worktree.ReadSidecar(r.metaDir(t, r.canonicalMain(t)), reservation.delegateID); !os.IsNotExist(scErr) {
		t.Errorf("a refused reclaim left a sidecar: %v", scErr)
	}
	if r.branchExists(t, canaryLaneBranch) {
		t.Error("a refused reclaim created the claimed branch")
	}
	if r.lanePresent(reservation.worktreePath) {
		t.Error("a refused reclaim left a lane directory")
	}
	if _, scErr := worktree.ReadSidecar(r.metaDir(t, r.canonicalMain(t)), id); scErr != nil {
		t.Errorf("the refusal deleted the stale claim's sidecar: %v", scErr)
	}
}

// The unresolved-branch guard covers the half-removed arm too: a lane record
// that reaches disposal with no resolved branch must not have its sidecar
// deleted with the real branch stranded behind it. Today's only production
// path resolves via Sidecar.BranchOrName(); the guard exists for a future
// caller that passes an unresolved lane.
func TestDelegateLaneBranchCanary_HalfRemovedUnresolvedBranchRefuses(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedStableIsolationLaneOpts(t, canaryLaneBranch)

	local := r.s.currentEnv().(*execenv.LocalExecutionEnvironment)
	controlEnv, _, done, ok := worktree.LaneControlEnv(local, r.s.currentStateDir(), lanePath)
	if !ok {
		t.Fatal("LaneControlEnv failed")
	}
	defer done()
	run := r.s.newWorktreeGitRunner(context.Background(), controlEnv)
	metaDir := r.metaDir(t, r.canonicalMain(t))

	// lanePresent=false selects the half-removed arm; that arm never touches
	// the worktree, so the lane's physical presence does not matter to it.
	_, err := r.s.disposeStableExecute(context.Background(), r.s.worktreeRuntime(), run, controlEnv, delegateWorktreeSnapshot{delegateID: id}, lanePath, metaDir, "", nil, false, worktree.Unlocked, worktree.DisposeOptions{}, false)
	if err == nil || !strings.Contains(err.Error(), "branch was never resolved") {
		t.Fatalf("half-removed disposal with an unresolved branch: err = %v, want the unresolved-branch refusal", err)
	}
	if !r.branchExists(t, canaryLaneBranch) {
		t.Error("the named branch was touched")
	}
	if _, serr := worktree.ReadSidecar(metaDir, id); serr != nil {
		t.Errorf("the sidecar was deleted: %v", serr)
	}
}

// A lane whose record is lost is not removed, even with force, and its branch
// stays: nothing says the worktree is evener's.
func TestDelegateLaneBranchCanary_RemoveWithoutSidecarRefuses(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lanePath, _ := r.seedForeignUnlockedLaneOnBranch(t, canaryLaneBranch)
	if err := worktree.DeleteSidecar(r.metaDir(t, r.canonicalMain(t)), id); err != nil {
		t.Fatalf("lose the sidecar: %v", err)
	}

	if _, err := r.removeOp(t, map[string]any{"name": id, "force": true, "delete_branch": true}); err == nil {
		t.Fatal("remove deleted a lane no record names")
	}
	if _, err := os.Stat(lanePath); err != nil {
		t.Errorf("the lane is gone: %v", err)
	}
	if !r.branchExists(t, canaryLaneBranch) {
		t.Error("the named branch was deleted")
	}
}

// seedNestedIdleDelegate seeds an idle, resumable delegate under parentID.
// workingDir is the parent's lane for a non-isolated child, which is the shape
// that shares its parent's lane.
func seedNestedIdleDelegate(t *testing.T, c *delegateTreeController, id, parentID, workingDir string) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.appendLocked(delegatestore.Event{
		Kind:       delegatestore.EventDelegateCreated,
		DelegateID: id,
		Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			ChildSessionID:   "child-" + id,
			TranscriptRef:    bucketref.RefFor("", "child-"+id),
			ParentDelegateID: parentID,
			OwnerSessionID:   c.rootSessionID,
			Task:             "nested delegate fixture",
			AgentType:        "default",
			ToolNameCeiling:  []string{"communicate"},
			WorkingDir:       workingDir,
			LocalEnvPolicy:   "default",
			Resumable:        true,
		}},
	})
	if err != nil {
		t.Fatalf("seed nested delegate %s: %v", id, err)
	}
}

// assertBusyReservation reports a refused start admission and releases a
// reservation that unexpectedly succeeded. Coverage is unchanged: every caller
// still asserts errDelegateTargetBusy.
func assertBusyReservation(t *testing.T, c *delegateTreeController, reservation *delegateStartReservation, err error, what string) {
	t.Helper()
	if reservation != nil {
		c.AbortStart(reservation)
	}
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Errorf("%s = %v, want errDelegateTargetBusy", what, err)
	}
}

// TestDelegateLaneHandoffFencesNestedRestore is the issue #2067 race. The
// parent's isolation lane is being handed off by a real dispose; a nested
// delegate that shares that lane tries to commit and begin installing its cold
// attention restore while the dispose is inside its lane evaluation, after the
// point-in-time quiescence reads. Before the subtree fence both admissions
// succeeded; the lane was then unlocked and removed under the installing
// runtime.
func TestDelegateLaneHandoffFencesNestedRestore(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	parentID, lanePath, _ := r.seedStableIsolationLane(t)
	const nestedID = "dlg_nested_handoff_restore"
	seedNestedIdleDelegate(t, r.s.delegateController, nestedID, parentID, lanePath)

	seamArrived := make(chan struct{})
	seamRelease := make(chan struct{})
	release := sync.OnceFunc(func() { close(seamRelease) })
	// The session's close runs git through the same seam, so an early failure
	// must open it first.
	t.Cleanup(release)
	var once sync.Once
	scriptedGitRunner(r.s, func(args []string) (string, error, bool) {
		if scriptedArgs(args, statusArgv(lanePath)...) {
			once.Do(func() {
				close(seamArrived)
				<-seamRelease
			})
		}
		return "", nil, false
	})

	disposeDone := make(chan error, 1)
	go func() {
		_, err := r.s.worktreeDispose(context.Background(), parentID, worktree.DisposeOptions{})
		disposeDone <- err
	}()
	select {
	case <-seamArrived:
	case err := <-disposeDone:
		t.Fatalf("dispose returned before its lane evaluation: %v", err)
	case <-time.After(testwait.Budget(t)):
		t.Fatal("dispose neither reached its lane evaluation nor returned")
	}

	commit, _, commitErr := r.s.delegateController.idleDelegateRestoreCommit(nestedID)
	installation, installErr := r.s.delegateController.beginIdleRuntimeInstallation(nestedID)
	if installation != nil {
		installation.release()
	}
	_, _, restoreErr := r.s.restoreColdDelegateAttentionRuntime(nestedID)

	release()
	var disposeErr error
	select {
	case disposeErr = <-disposeDone:
	case <-time.After(30 * time.Second):
		t.Fatal("dispose did not return after the lane-evaluation seam released")
	}

	if !errors.Is(commitErr, errDelegateTargetBusy) {
		t.Errorf("nested restore commit during its parent lane handoff = %v, want errDelegateTargetBusy (commit %+v)", commitErr, commit.lease)
	}
	if !errors.Is(installErr, errDelegateTargetBusy) {
		t.Errorf("nested runtime installation admission during its parent lane handoff = %v, want errDelegateTargetBusy", installErr)
	}
	if !errors.Is(restoreErr, errDelegateTargetBusy) {
		t.Errorf("nested cold attention restore during its parent lane handoff = %v, want errDelegateTargetBusy", restoreErr)
	}
	if disposeErr != nil {
		t.Fatalf("dispose after the fenced restore attempts: %v", disposeErr)
	}
	if worktree.CheckoutPresent(lanePath) {
		t.Error("lane still present after dispose")
	}
	if !r.stableDisposalClosurePresent(t, parentID) {
		t.Error("parent resumability not closed by the completed handoff")
	}
}

// TestDelegateLaneHandoffReleasedAfterAbortedHandoff is the control: a handoff
// that refuses before destroying anything releases the fence, so a legitimate
// descendant cold restore is admitted afterwards and the lane is untouched.
func TestDelegateLaneHandoffReleasedAfterAbortedHandoff(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	parentID, lanePath, _ := r.seedStableIsolationLane(t)
	const nestedID = "dlg_nested_handoff_control"
	seedNestedIdleDelegate(t, r.s.delegateController, nestedID, parentID, lanePath)

	if err := os.WriteFile(filepath.Join(lanePath, "uncommitted"), []byte("keep me"), 0o600); err != nil {
		t.Fatalf("make lane dirty: %v", err)
	}
	if _, err := r.s.worktreeDispose(context.Background(), parentID, worktree.DisposeOptions{}); err == nil {
		t.Fatal("dirty lane dispose succeeded, want the refusal that aborts the handoff")
	}
	if !worktree.CheckoutPresent(lanePath) {
		t.Fatal("aborted handoff removed the lane")
	}
	commit, _, err := r.s.delegateController.idleDelegateRestoreCommit(nestedID)
	if err != nil {
		t.Fatalf("descendant restore after an aborted handoff = %v, want success", err)
	}
	if commit.lease.delegateID != nestedID {
		t.Fatalf("restore commit delegate = %q, want %q", commit.lease.delegateID, nestedID)
	}
	installation, err := r.s.delegateController.beginIdleRuntimeInstallation(nestedID)
	if err != nil {
		t.Fatalf("descendant installation admission after an aborted handoff = %v, want success", err)
	}
	installation.release()
}

// TestDelegateLaneHandoffFenceAdmissions covers the admission points that can
// put a delegate into the handed-off lane, and proves the fence is scoped to
// the subtree rather than the whole controller.
func TestDelegateLaneHandoffFenceAdmissions(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 8, 8)
	const (
		parentID  = "dlg_handoff_parent"
		nestedID  = "dlg_handoff_nested"
		siblingID = "dlg_handoff_sibling"
	)
	seedDelegateControllerIdle(t, c, parentID, "")
	seedDelegateControllerIdle(t, c, nestedID, parentID)
	seedDelegateControllerIdle(t, c, siblingID, "")

	if c.beginSubtreeLaneHandoff(parentID) != laneHandoffAcquired {
		t.Fatal("clean idle subtree refused its lane handoff")
	}
	defer c.endSubtreeLaneHandoff(parentID)

	if !c.laneHandoffCoversLocked(parentID) || !c.laneHandoffCoversLocked(nestedID) {
		t.Fatal("handoff does not cover the target and its descendant")
	}
	if c.laneHandoffCoversLocked(siblingID) {
		t.Fatal("handoff covers a delegate outside the subtree")
	}

	if _, _, err := c.idleDelegateRestoreCommit(nestedID); !errors.Is(err, errDelegateTargetBusy) {
		t.Errorf("nested cold restore commit under the handoff = %v, want errDelegateTargetBusy", err)
	}
	if installation, err := c.beginIdleRuntimeInstallation(nestedID); !errors.Is(err, errDelegateTargetBusy) {
		if installation != nil {
			installation.release()
		}
		t.Errorf("nested runtime installation under the handoff = %v, want errDelegateTargetBusy", err)
	}
	if err := c.beginLaneRestore(nestedID); !errors.Is(err, errDelegateTargetBusy) {
		t.Errorf("nested restore window under the handoff = %v, want errDelegateTargetBusy", err)
	}
	reservation, err := c.ReserveStart(rootDelegateActor("root-session"), parentID)
	assertBusyReservation(t, c, reservation, err, "target start under the handoff")
	reservation, err = c.reserveOwedAttentionStart(nestedID, "attention-sentinel", 1)
	assertBusyReservation(t, c, reservation, err, "nested owed attention start under the handoff")

	if _, _, err := c.idleDelegateRestoreCommit(siblingID); err != nil {
		t.Errorf("sibling restore commit under another subtree's handoff = %v, want success", err)
	}

	c.endSubtreeLaneHandoff(parentID)
	if commit, _, err := c.idleDelegateRestoreCommit(nestedID); err != nil {
		t.Errorf("nested restore after the handoff released = %v, want success", err)
	} else if commit.lease.delegateID != nestedID {
		t.Errorf("nested restore after release = %q, want %q", commit.lease.delegateID, nestedID)
	}
}

// TestDelegateLaneHandoffRefusesWhileRestoreInFlight covers the other ordering:
// a cold restore window that opened before the handoff makes the handoff refuse,
// so no lane is torn down under an installation that is already running.
func TestDelegateLaneHandoffRefusesWhileRestoreInFlight(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 8, 8)
	const (
		parentID = "dlg_restore_parent"
		nestedID = "dlg_restore_nested"
	)
	seedDelegateControllerIdle(t, c, parentID, "")
	seedDelegateControllerIdle(t, c, nestedID, parentID)

	if err := c.beginLaneRestore(nestedID); err != nil {
		t.Fatalf("begin restore window: %v", err)
	}
	if admission := c.beginSubtreeLaneHandoff(parentID); admission != laneHandoffBusy {
		if admission == laneHandoffAcquired {
			c.endSubtreeLaneHandoff(parentID)
		}
		t.Fatal("handoff admitted while a descendant restore window was open")
	}
	c.endLaneRestore(nestedID)
	if c.beginSubtreeLaneHandoff(parentID) != laneHandoffAcquired {
		t.Fatal("handoff refused after the restore window closed")
	}
	c.endSubtreeLaneHandoff(parentID)
}

// TestDelegateLaneHandoffRefusesWhileAttentionRestoreHeld covers the gap after
// a cold restore returns and before its wake pass takes the attention
// reservation: the hold owns the installed runtime there, so the handoff must
// refuse until the pass releases it.
func TestDelegateLaneHandoffRefusesWhileAttentionRestoreHeld(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 8, 8)
	const (
		parentID = "dlg_hold_parent"
		nestedID = "dlg_hold_nested"
	)
	seedDelegateControllerIdle(t, c, parentID, "")
	seedDelegateControllerIdle(t, c, nestedID, parentID)

	c.mu.Lock()
	c.holdAttentionRestoreLocked(nestedID)
	c.mu.Unlock()
	if admission := c.beginSubtreeLaneHandoff(parentID); admission != laneHandoffBusy {
		if admission == laneHandoffAcquired {
			c.endSubtreeLaneHandoff(parentID)
		}
		t.Fatal("handoff admitted while a wake pass held the nested runtime")
	}
	c.releaseAttentionRestoreHold(nestedID)
	if c.beginSubtreeLaneHandoff(parentID) != laneHandoffAcquired {
		t.Fatal("handoff refused after the attention restore hold released")
	}
	c.endSubtreeLaneHandoff(parentID)
}

// TestDelegateLaneHandoffRefusesInstallationAttach proves the attach step is
// fenced too, including when the installation admission was taken before the
// handoff began (the span a production caller covers with its restore window).
func TestDelegateLaneHandoffRefusesInstallationAttach(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 8, 8)
	const (
		parentID = "dlg_attach_parent"
		nestedID = "dlg_attach_nested"
	)
	seedDelegateControllerIdle(t, c, parentID, "")
	seedDelegateControllerIdle(t, c, nestedID, parentID)

	installation, err := c.beginIdleRuntimeInstallation(nestedID)
	if err != nil {
		t.Fatalf("begin idle installation before the handoff: %v", err)
	}
	defer installation.release()
	if c.beginSubtreeLaneHandoff(parentID) != laneHandoffAcquired {
		t.Fatal("handoff refused despite no tracked subtree work")
	}
	defer c.endSubtreeLaneHandoff(parentID)
	runtime := &Session{id: "child-" + nestedID, owningDelegateID: nestedID, delegateController: c}
	if err := installation.attach(runtime); !errors.Is(err, errDelegateTargetBusy) {
		t.Errorf("attach during the handoff = %v, want errDelegateTargetBusy", err)
	}
}

// TestDelegateLaneHandoffRefusesWhileColdRestoreInFlight drives the real cold
// restore entry point. The seam holds it after its commit and before its owner
// chain is restored; dispose must refuse and leave the lane intact because the
// restore window is open. Releasing the restore makes the retry succeed.
func TestDelegateLaneHandoffRefusesWhileColdRestoreInFlight(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	parentID, lanePath, _ := r.seedStableIsolationLane(t)
	const nestedID = "dlg_nested_restore_inflight"
	seedNestedIdleDelegate(t, r.s.delegateController, nestedID, parentID, lanePath)

	afterCommit := make(chan struct{})
	releaseRestore := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseRestore) }) }
	t.Cleanup(release)
	r.s.delegateRestoreAfterCommit = func(delegateID string) {
		if delegateID != nestedID {
			return
		}
		close(afterCommit)
		<-releaseRestore
	}
	restoreDone := make(chan struct{}, 1)
	go func() {
		_, _, err := r.s.restoreColdDelegateAttentionRuntime(nestedID)
		// The fixture has no saved child metadata, so this restore fails after
		// its commit. The subject here is the window: it must hold through that
		// commit and release on return, not whether the restore succeeds.
		t.Logf("cold restore after its window: %v", err)
		restoreDone <- struct{}{}
	}()
	waitForTestSignal(t, afterCommit, "the cold restore commit seam")

	if _, err := r.s.worktreeDispose(context.Background(), parentID, worktree.DisposeOptions{}); err == nil {
		release()
		t.Fatal("dispose ran while a descendant cold restore was in flight")
	}
	if !worktree.CheckoutPresent(lanePath) {
		t.Fatal("refused handoff removed the lane")
	}
	assertStableWorktreeResumable(t, r.s.delegateController, parentID, true)

	release()
	waitForTestSignal(t, restoreDone, "the cold restore after its window released")
	if _, err := r.s.worktreeDispose(context.Background(), parentID, worktree.DisposeOptions{}); err != nil {
		t.Fatalf("dispose retry after the restore window closed: %v", err)
	}
	if worktree.CheckoutPresent(lanePath) {
		t.Fatal("lane still present after the retried dispose")
	}
}

// TestDelegateLaneHandoffRefusesSubtreeReservation proves the handoff itself
// refuses while a descendant start reservation is in flight, including a
// create reservation whose new child is not durable (and therefore not yet a
// subtree member) but whose parent is.
func TestDelegateLaneHandoffRefusesSubtreeReservation(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 8, 8)
	const (
		parentID = "dlg_reservation_parent"
		nestedID = "dlg_reservation_nested"
	)
	seedDelegateControllerIdle(t, c, parentID, "")
	seedDelegateControllerIdle(t, c, nestedID, parentID)

	c.mu.Lock()
	c.reservations[1] = &delegateStartRecord{token: 1, delegateID: nestedID}
	c.mu.Unlock()
	if admission := c.beginSubtreeLaneHandoff(parentID); admission != laneHandoffBusy {
		if admission == laneHandoffAcquired {
			c.endSubtreeLaneHandoff(parentID)
		}
		t.Fatal("handoff admitted with a descendant start reservation in flight")
	}

	c.mu.Lock()
	c.reservations[2] = &delegateStartRecord{
		token:      2,
		delegateID: "dlg_reservation_unborn",
		create:     true,
		descriptor: delegatestore.Descriptor{ParentDelegateID: parentID},
	}
	delete(c.reservations, 1)
	c.mu.Unlock()
	if admission := c.beginSubtreeLaneHandoff(parentID); admission != laneHandoffBusy {
		if admission == laneHandoffAcquired {
			c.endSubtreeLaneHandoff(parentID)
		}
		t.Fatal("handoff admitted with a create reservation under the subtree in flight")
	}

	c.mu.Lock()
	delete(c.reservations, 2)
	c.mu.Unlock()
	if c.beginSubtreeLaneHandoff(parentID) != laneHandoffAcquired {
		t.Fatal("handoff refused after the subtree reservations cleared")
	}
	c.endSubtreeLaneHandoff(parentID)
}

// seedControllerRun makes an existing idle delegate take one running
// generation, without appending a duplicate creation event.
func seedControllerRun(t *testing.T, c *delegateTreeController, delegateID string) delegateLease {
	t.Helper()
	lease := delegateLease{delegateID: delegateID, generation: 1}
	c.mu.Lock()
	_, err := c.appendLocked(delegateControllerRunStartedEvent(delegateID, 1, delegatestore.TriggerInitial, time.Unix(10, 0).UTC()))
	if err == nil {
		c.live[delegateID] = &delegateLiveState{binding: readyDelegateBinding(lease, nil)}
	}
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("seed run for %s: %v", delegateID, err)
	}
	return lease
}

// TestDelegateLaneHandoffAdditionalAdmissions covers the remaining gates from
// the spec's admission table, so removing any one of them fails a test.
func TestDelegateLaneHandoffAdditionalAdmissions(t *testing.T) {
	t.Parallel()
	const (
		parentID = "dlg_gate_parent"
		nestedID = "dlg_gate_nested"
	)
	newFencedPair := func(t *testing.T) *delegateTreeController {
		t.Helper()
		c, _ := newDelegateControllerTestHarness(t, 8, 8)
		seedDelegateControllerIdle(t, c, parentID, "")
		seedDelegateControllerIdle(t, c, nestedID, parentID)
		if c.beginSubtreeLaneHandoff(parentID) != laneHandoffAcquired {
			t.Fatal("clean idle subtree refused its handoff")
		}
		t.Cleanup(func() { c.endSubtreeLaneHandoff(parentID) })
		return c
	}

	t.Run("active generation refuses the handoff", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 8, 8)
		seedDelegateControllerIdle(t, c, parentID, "")
		seedDelegateControllerIdle(t, c, nestedID, parentID)
		seedControllerRun(t, c, nestedID)
		if admission := c.beginSubtreeLaneHandoff(parentID); admission != laneHandoffBusy {
			if admission == laneHandoffAcquired {
				c.endSubtreeLaneHandoff(parentID)
			}
			t.Fatal("handoff admitted with an active generation in the subtree")
		}
	})

	t.Run("create under a fenced parent", func(t *testing.T) {
		c := newFencedPair(t)
		lease := seedControllerRun(t, c, parentID)
		actor := delegateActor{lease: &lease}
		descriptor := delegatestore.Descriptor{Task: "fenced child", AgentType: "default", Resumable: true}
		reservation, err := c.ReserveCreate(actor, descriptor)
		assertBusyReservation(t, c, reservation, err, "create under a fenced parent")
	})

	t.Run("attention start under a handoff", func(t *testing.T) {
		c := newFencedPair(t)
		runtime := &Session{id: "child-" + nestedID, owningDelegateID: nestedID, delegateController: c}
		c.mu.Lock()
		c.live[nestedID] = &delegateLiveState{runtime: runtime}
		c.mu.Unlock()
		reservation, err := c.ReserveAttention(runtime, "attention-sentinel")
		assertBusyReservation(t, c, reservation, err, "attention start under the handoff")
	})

	t.Run("commit start under a handoff", func(t *testing.T) {
		c := newFencedPair(t)
		receipt := &delegateStartReservation{delegateID: nestedID}
		record := &delegateStartRecord{
			receipt:      receipt,
			token:        7,
			delegateID:   nestedID,
			generation:   1,
			capacityKind: delegateTurnCapacity,
			ctx:          context.Background(),
			done:         make(chan struct{}),
		}
		c.mu.Lock()
		c.reservations[record.token] = record
		c.mu.Unlock()
		if _, err := c.commitStart(receipt); !errors.Is(err, errDelegateTargetBusy) {
			t.Errorf("commit under the handoff = %v, want errDelegateTargetBusy", err)
		}
		c.mu.Lock()
		_, leaked := c.reservations[record.token]
		c.mu.Unlock()
		if leaked {
			t.Error("refused commit leaked its reservation")
		}
	})

	t.Run("attach runtime under a handoff", func(t *testing.T) {
		c := newFencedPair(t)
		lease := seedControllerRun(t, c, nestedID)
		if err := c.AttachRuntime(lease, &Session{id: "child-" + nestedID, owningDelegateID: nestedID, delegateController: c}); !errors.Is(err, errDelegateTargetBusy) {
			t.Errorf("runtime attach under the handoff = %v, want errDelegateTargetBusy", err)
		}
	})

	t.Run("cold restore under a closed ancestor", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 8, 8)
		seedNestedIdleDelegate(t, c, parentID, "", "/tmp/fenced-parent-lane")
		c.mu.Lock()
		c.durable[parentID].Descriptor.Isolation = "worktree"
		c.mu.Unlock()
		seedDelegateControllerIdle(t, c, nestedID, parentID)
		owner := &Session{id: "root-session", delegateController: c}
		if _, _, _, err := c.closeStableWorktreeResumability(owner, parentID, "test-close", false); err != nil {
			t.Fatalf("close parent resumability: %v", err)
		}
		if _, _, err := c.idleDelegateRestoreCommit(nestedID); !errors.Is(err, errDelegateTargetBusy) {
			t.Errorf("cold restore under a closed ancestor = %v, want errDelegateTargetBusy", err)
		}
	})
}

// TestDelegateLaneHandoffDisposesNestedLaneUnderParentFence covers the close
// path inside an explicit dispose: tearing down the target's child session runs
// that session's own lane disposal while the target's handoff is held. The
// ancestor fence already excludes admissions into the nested lane, so the
// nested lane must still be disposed rather than retained with its lock held.
func TestDelegateLaneHandoffDisposesNestedLaneUnderParentFence(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	parentID, parentLanePath, _ := r.seedStableIsolationLane(t)

	// Model the target's resident child session, which is what runs the close
	// that disposes its own delegate lanes during the parent's handoff.
	parentSession := newSession(t, withDir(parentLanePath), withConfig(r.s.cfg))
	parentSession.id = "child-" + parentID
	parentSession.stateDir = r.stateDir
	parentSession.owningDelegateID = parentID
	parentSession.delegateController = r.s.delegateController
	parentSession.delegateRootSessionID = r.s.id
	parentSession.ownsDelegateController = false
	parentSession.mu.Lock()
	parentSession.worktree.SetGitVersionOK(true)
	parentSession.mu.Unlock()
	r.s.subagents.mu.Lock()
	r.s.subagents.children.Track(parentSession.id, &subagent{sess: parentSession})
	r.s.subagents.mu.Unlock()

	// Create the nested lane from the parent session so its lock marker names
	// that session, exactly as a child spawned by the parent would.
	const nestedID = "dlg_nested_lane_under_dispose"
	c := r.s.delegateController
	nestedPath, _, _, _, _, err := parentSession.createDelegateWorktree(context.Background(), nestedID, "")
	if err != nil {
		t.Fatalf("create nested delegate worktree: %v", err)
	}
	lease := delegateLease{delegateID: nestedID, generation: 1}
	c.mu.Lock()
	_, err = c.appendLocked(
		delegatestore.Event{
			Kind:       delegatestore.EventDelegateCreated,
			DelegateID: nestedID,
			Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
				ChildSessionID:   "child-" + nestedID,
				TranscriptRef:    bucketref.RefFor("", "child-"+nestedID),
				ParentDelegateID: parentID,
				OwnerSessionID:   r.s.id,
				VisibleSessionID: r.s.id,
				Task:             "nested worktree fixture",
				AgentType:        "default",
				ToolNameCeiling:  []string{"communicate"},
				WorkingDir:       nestedPath,
				LocalEnvPolicy:   "default",
				Isolation:        "worktree",
				Resumable:        true,
			}},
		},
		delegateControllerRunStartedEvent(nestedID, 1, delegatestore.TriggerInitial, time.Unix(10, 0).UTC()),
	)
	if err == nil {
		c.live[nestedID] = &delegateLiveState{binding: readyDelegateBinding(lease, nil)}
		c.turnsInUse++
	}
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("seed nested delegate: %v", err)
	}
	plans, err := c.FinishGeneration(lease, delegateFinish{
		outcome: delegatestore.OutcomeFailed,
		reason:  "fixture complete",
		endedAt: time.Unix(20, 0).UTC(),
	})
	if err != nil {
		t.Fatalf("finish nested delegate: %v", err)
	}
	for _, plan := range plans.deliveries {
		token, admitted, deliveryErr := c.BeginDelivery(plan)
		if deliveryErr != nil || !admitted {
			t.Fatalf("begin nested fixture delivery: admitted=%t err=%v", admitted, deliveryErr)
		}
		if _, deliveryErr := c.CompleteDelivery(token, true); deliveryErr != nil {
			t.Fatalf("acknowledge nested fixture delivery: %v", deliveryErr)
		}
	}
	if !worktree.CheckoutPresent(nestedPath) {
		t.Fatal("nested lane fixture was not created")
	}

	if _, err := r.s.worktreeDispose(context.Background(), parentID, worktree.DisposeOptions{}); err != nil {
		t.Fatalf("dispose parent with nested lane: %v", err)
	}
	if worktree.CheckoutPresent(nestedPath) {
		t.Error("nested lane was retained (and left locked) during the parent's handoff")
	}
	if r.branchExists(t, nestedID) {
		t.Error("nested lane branch was retained during the parent's handoff")
	}
	if reg, locked, _ := r.laneLocked(t, nestedPath); reg || locked {
		t.Error("nested lane still registered or locked after the parent's handoff")
	}
}

// TestDelegateLaneHandoffKeepsCloseBudgetLockWhileRestoreInFlight covers the
// budget-exempt close tail: an expired close budget must not unlock a lane while
// a descendant restore window is open, and must unlock it once that window
// closes.
func TestDelegateLaneHandoffKeepsCloseBudgetLockWhileRestoreInFlight(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	parentID, lanePath, _ := r.seedStableIsolationLane(t)
	const nestedID = "dlg_nested_budget_tail"
	seedNestedIdleDelegate(t, r.s.delegateController, nestedID, parentID, lanePath)

	if err := r.s.delegateController.beginLaneRestore(nestedID); err != nil {
		t.Fatalf("open descendant restore window: %v", err)
	}
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	r.s.disposeDelegateLanesAtClose(expired)
	if present, locked, _ := r.laneLocked(t, lanePath); !present || !locked {
		t.Fatalf("close budget tail released the lane while a descendant restore was in flight: present=%t locked=%t", present, locked)
	}

	r.s.delegateController.endLaneRestore(nestedID)
	r.s.disposeDelegateLanesAtClose(expired)
	if present, locked, _ := r.laneLocked(t, lanePath); !present || locked {
		t.Errorf("close budget tail did not unlock the lane after the restore window closed: present=%t locked=%t", present, locked)
	}
}

// The branch keeps its commit even though the clean checkout is back at base.
func (r *wtRepo) seedOffHeadLane(t *testing.T, foreign bool) (delegateID, lanePath string) {
	t.Helper()
	var baseSHA string
	if foreign {
		delegateID, lanePath, baseSHA = r.seedForeignUnlockedLaneOnBranch(t, canaryLaneBranch)
	} else {
		delegateID, lanePath, baseSHA = r.seedStableIsolationLaneOpts(t, canaryLaneBranch)
	}
	commitStableLaneChange(t, lanePath)
	wtGit(t, lanePath, "checkout", "--detach", baseSHA)
	return delegateID, lanePath
}

// A lane kept for its branch's commits must report them, though its HEAD is at
// the base.
func TestLaneAheadCountIncludesBranchCommitsNotCheckedOut(t *testing.T) {
	t.Parallel()
	t.Run("list", func(t *testing.T) {
		r := newWorktreeRepo(t)
		delegateID, _ := r.seedOffHeadLane(t, false)
		res, err := r.s.worktreeRuntime().List(context.Background())
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		for _, e := range res.Entries {
			if e.DelegateID == delegateID {
				if e.AheadCommits != 1 {
					t.Errorf("AheadCommits = %d, want 1", e.AheadCommits)
				}
				return
			}
		}
		t.Fatalf("lane %s not listed", delegateID)
	})
	t.Run("delegate result", func(t *testing.T) {
		r := newWorktreeRepo(t)
		_, lanePath := r.seedOffHeadLane(t, false)
		report := r.s.delegateWorktreeReport("worktree", lanePath)
		if report == nil || report.Ahead != 1 {
			t.Errorf("report = %+v, want Ahead 1", report)
		}
	})
}

// A delegate that commits on its lane branch and then checks out the base
// leaves a clean lane whose HEAD has nothing new. Every collector deletes the
// lane branch, so each must judge the branch's commits too.
func TestLaneBranchCommitsSurviveCollectorsWhenHeadIsAtBase(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		foreign bool
		collect func(t *testing.T, r *wtRepo, delegateID, lanePath string)
	}{
		{name: "dispose", collect: func(t *testing.T, r *wtRepo, delegateID, _ string) {
			if _, err := r.s.worktreeDispose(context.Background(), delegateID, worktree.DisposeOptions{}); err == nil {
				t.Error("dispose accepted a lane whose branch holds unmerged commits")
			}
		}},
		{name: "session close", collect: func(_ *testing.T, r *wtRepo, _, _ string) {
			r.s.disposeDelegateLanesAtClose(context.Background())
		}},
		{name: "residue sweep", foreign: true, collect: func(t *testing.T, r *wtRepo, delegateID, _ string) {
			r.ageBeyondGrace(t, delegateID)
			r.s.worktreeRuntime().RunLaneResidueSweep(context.Background(), r.s.residueSweepPolicy(), r.s.worktree.Seams.BeforeStrandedMarkerRelease)
		}},
		{name: "sweep", foreign: true, collect: func(t *testing.T, r *wtRepo, _, _ string) {
			if _, err := r.sweepOp(t); err != nil {
				t.Fatalf("sweep: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			delegateID, lanePath := r.seedOffHeadLane(t, tc.foreign)
			tip := laneTip(t, r, canaryLaneBranch)

			tc.collect(t, r, delegateID, lanePath)

			if !r.branchExists(t, canaryLaneBranch) {
				t.Fatal("the branch holding unmerged commits was deleted")
			}
			if got := laneTip(t, r, canaryLaneBranch); got != tip {
				t.Errorf("branch tip = %s, want %s", got, tip)
			}
			if !worktree.CheckoutPresent(lanePath) {
				t.Error("the lane was removed")
			}
		})
	}
}

// A delegate's worktree report says "unchanged" only when disposing the lane
// could lose nothing: no commits past the base and nothing modified, staged or
// untracked. Ignored files do not count.
func TestDelegateWorktreeReport_Unchanged(t *testing.T) {
	t.Parallel()
	write := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		work func(t *testing.T, r *wtRepo, lanePath, baseSHA string)
		want bool
	}{
		{name: "no work", want: true},
		{name: "ignored files only", want: true, work: func(t *testing.T, r *wtRepo, lanePath, _ string) {
			if err := os.MkdirAll(filepath.Join(r.mainRoot, ".git", "info"), 0o700); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(r.mainRoot, ".git", "info", "exclude"), "*.ignored\n")
			write(t, filepath.Join(lanePath, "build.ignored"), "output")
		}},
		{name: "untracked file", work: func(t *testing.T, _ *wtRepo, lanePath, _ string) {
			write(t, filepath.Join(lanePath, "notes"), "keep me")
		}},
		{name: "commit", work: func(t *testing.T, _ *wtRepo, lanePath, _ string) {
			commitStableLaneChange(t, lanePath)
		}},
		{name: "commit on the branch with the base checked out", work: func(t *testing.T, _ *wtRepo, lanePath, baseSHA string) {
			commitStableLaneChange(t, lanePath)
			wtGit(t, lanePath, "checkout", "--detach", baseSHA)
		}},
		{name: "commit only a detached HEAD holds", work: func(t *testing.T, _ *wtRepo, lanePath, _ string) {
			wtGit(t, lanePath, "checkout", "--detach")
			commitStableLaneChange(t, lanePath)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			id, lanePath, baseSHA := r.seedStableIsolationLane(t)
			if tc.work != nil {
				tc.work(t, r, lanePath, baseSHA)
			}
			report := r.s.inspectDelegateWorktree(id)
			if report == nil {
				t.Fatal("no worktree report")
			}
			if report.Unchanged != tc.want {
				t.Errorf("Unchanged = %t, want %t (report %+v)", report.Unchanged, tc.want, report)
			}
			if !worktree.CheckoutPresent(lanePath) {
				t.Error("reporting removed the lane")
			}
		})
	}
}
