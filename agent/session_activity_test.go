package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/activitybound"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/activityquery"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appprojector"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func TestSessionActivityRejectsInvalidInputs(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	for _, ref := range []string{"", ":::bad", "local:unrelated", "remote:host:session"} {
		_, err := s.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: ref})
		var wire appwire.WireError
		if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
			t.Errorf("ref %q: error=%v, want structured invalid params", ref, err)
		}
	}
	ref := bucketref.RefFor("", s.ID())
	if _, err := s.ListActivityJobs(t.Context(), appwire.SessionActivityListParams{Ref: ref, Limit: -1}); err == nil {
		t.Fatal("negative limit accepted")
	}
	if _, err := s.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: ref, Scope: "unknown"}); err == nil {
		t.Fatal("unknown scope accepted")
	}
}

// The live and retained list entry points of every resource share one
// request contract: refuse a malformed request as InvalidParams before any
// source is touched, and default an unset scope to the session.
func TestSessionActivityListEntryPointsShareRequestContract(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir()}))
	ref := bucketref.RefFor("", s.ID())
	stateDir := t.TempDir()

	type listCall func(context.Context, appwire.SessionActivityListParams) (appwire.SessionActivityScope, error)
	entries := map[string]listCall{
		"live jobs": func(ctx context.Context, p appwire.SessionActivityListParams) (appwire.SessionActivityScope, error) {
			r, err := s.ListActivityJobs(ctx, p)
			return r.Scope, err
		},
		"live watches": func(ctx context.Context, p appwire.SessionActivityListParams) (appwire.SessionActivityScope, error) {
			r, err := s.ListActivityWatches(ctx, p)
			return r.Scope, err
		},
		"live delegates": func(ctx context.Context, p appwire.SessionActivityListParams) (appwire.SessionActivityScope, error) {
			r, err := s.ListActivityDelegates(ctx, p)
			return r.Scope, err
		},
		"retained jobs": func(ctx context.Context, p appwire.SessionActivityListParams) (appwire.SessionActivityScope, error) {
			r, err := LoadSessionActivityJobs(ctx, stateDir, s.ID(), p)
			return r.Scope, err
		},
		"retained watches": func(ctx context.Context, p appwire.SessionActivityListParams) (appwire.SessionActivityScope, error) {
			r, err := LoadSessionActivityWatches(ctx, stateDir, s.ID(), p)
			return r.Scope, err
		},
		"retained delegates": func(ctx context.Context, p appwire.SessionActivityListParams) (appwire.SessionActivityScope, error) {
			r, err := LoadSessionActivityDelegates(ctx, stateDir, s.ID(), p)
			return r.Scope, err
		},
	}
	refusals := map[string]appwire.SessionActivityListParams{
		"malformed ref":  {Ref: "not a ref"},
		"unknown scope":  {Ref: ref, Scope: "galaxy"},
		"negative limit": {Ref: ref, Limit: -1},
	}
	for name, call := range entries {
		for refusal, params := range refusals {
			t.Run(name+"/"+refusal, func(t *testing.T) {
				_, err := call(t.Context(), params)
				wire, ok := errors.AsType[appwire.WireError](err)
				if !ok || wire.Code != appwire.CodeInvalidParams {
					t.Fatalf("error = %v, want InvalidParams", err)
				}
			})
		}
	}
	for _, name := range []string{"live jobs", "live watches", "live delegates"} {
		t.Run(name+"/default scope", func(t *testing.T) {
			scope, err := entries[name](t.Context(), appwire.SessionActivityListParams{Ref: ref})
			if err != nil || scope != appwire.SessionActivityScopeSession {
				t.Fatalf("scope=%q err=%v, want the session scope", scope, err)
			}
		})
	}
	for _, name := range []string{"retained jobs", "retained watches", "retained delegates"} {
		t.Run(name+"/other session", func(t *testing.T) {
			_, err := entries[name](t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", "ses_other")})
			wire, ok := errors.AsType[appwire.WireError](err)
			if !ok || wire.Code != appwire.CodeInvalidParams {
				t.Fatalf("error = %v, want InvalidParams", err)
			}
		})
	}
}

func TestSessionActivityDelegateIdentityWithoutRuntime(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	seedStableToolRunningDelegate(t, s, "dlg_retained", "", time.Unix(100, 0).UTC())
	response, err := s.ListActivityDelegates(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID())})
	if err != nil {
		t.Fatal(err)
	}
	if len(response.Delegates) != 1 {
		t.Fatalf("delegates=%d, want 1", len(response.Delegates))
	}
	row := response.Delegates[0]
	if row.DelegateID != "dlg_retained" || row.OwnerRef != bucketref.RefFor("", s.ID()) || row.ChildRef == "" {
		t.Fatalf("stable identity lost: %+v", row)
	}
	if !response.Page.Complete {
		t.Fatalf("authoritative controller page incomplete: %+v", response.Page)
	}
}

func TestSessionActivityRealDelegateTree(t *testing.T) {
	t.Parallel()
	fixture := newRealDelegateTree(t, nil)
	s, c, parent := fixture.s, fixture.c, fixture.parent
	grandchildID, grandchildSessionID := fixture.grandchildID, fixture.grandchildSessionID
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID())}
	direct, err := s.ListActivityDelegates(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	if len(direct.Delegates) != 1 || direct.Delegates[0].DelegateID != parent.DelegateID {
		t.Fatalf("root direct=%+v", direct)
	}
	params.Scope = appwire.SessionActivityScopeSubtree
	tree, err := s.ListActivityDelegates(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	if len(tree.Delegates) != 2 || !tree.Page.Complete {
		t.Fatalf("root subtree=%+v", tree)
	}
	child, err := s.ListActivityDelegates(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", parent.ChildSessionID)})
	if err != nil {
		t.Fatal(err)
	}
	if len(child.Delegates) != 1 || child.Delegates[0].DelegateID != grandchildID || child.Context.ParentRef != bucketref.RefFor("", s.ID()) || !child.Context.AncestryKnown {
		t.Fatalf("child identity=%+v", child)
	}
	leaf, err := s.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", grandchildSessionID)})
	if err != nil {
		t.Fatal(err)
	}
	if leaf.Context.DelegateID != grandchildID || len(leaf.Context.Ancestors) != 2 || leaf.Context.Ancestors[1].SessionID != parent.ChildSessionID {
		t.Fatalf("grandchild context=%+v", leaf.Context)
	}
	// The physical root bridge publishes each authoritative subscription target
	// while retaining the affected child as the logical owner.
	c.rootRuntime.emitSessionActivityChanged(grandchildSessionID, appwire.SessionActivityResourceJobs)
	for _, target := range []string{grandchildSessionID, parent.ChildSessionID, s.ID()} {
		requireSessionActivityInvalidation(t, s.Events(), target, grandchildSessionID, appwire.SessionActivityResourceJobs)
	}
	fixture.releaseMiddle(t)
	retained, err := s.ListActivityDelegates(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", parent.ChildSessionID)})
	if err != nil {
		t.Fatal(err)
	}
	if retained.Context.Availability != "retained" || len(retained.Delegates) != 1 || retained.Delegates[0].DelegateID != grandchildID {
		t.Fatalf("missing runtime erased stable graph: %+v", retained)
	}
}

func TestSessionActivitySummaryFailedShellAndUnknownRetainedWatch(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	id := "summaryfacts"
	savePastActivityMeta(t, stateDir, id, "Root")
	dir := jobsDir(stateDir, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := jobstore.Open(filepath.Join(dir, "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	at := time.Unix(100, 0).UTC()
	exit := 7
	if err = store.AppendBatch([]jobstore.Event{
		{Kind: jobstore.EventJobStarted, JobID: "job_failed", Type: jobstore.JobShell, Background: true, OwnerSessionID: id, TS: at, StartedAt: &at},
		{Kind: jobstore.EventJobFinished, JobID: "job_failed", Status: jobstore.StatusCommandExitedNonzero, ExitCode: &exit, TerminalGen: "failure", TS: at},
		{Kind: jobstore.EventWatchRegistered, WatchID: "watch_unknown", TS: at, Watch: &jobstore.WatchEvent{Generation: "g", OwnerSessionID: id, VisibleSessionID: id, Target: "self", ConfigHash: "hash", Config: &jobstore.WatchConfigSnapshot{Target: "self", AfterSeconds: 600, Note: "wake"}}},
	}); err != nil {
		t.Fatal(err)
	}
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", id)}
	if _, err = LoadSessionActivityJobs(t.Context(), stateDir, id, params); err != nil {
		t.Fatal(err)
	}
	watches, err := LoadSessionActivityWatches(t.Context(), stateDir, id, params)
	if err != nil {
		t.Fatal(err)
	}
	if len(watches.Watches) != 1 || watches.Watches[0].State != appwire.SessionWatchStateUnknown {
		t.Fatalf("retained registration falsely armed: %+v", watches)
	}
	if watch := watches.Watches[0].Watch; watch.Note != "wake" || len(watch.Cadence) != 1 ||
		watch.Cadence[0].Kind != "after" || watch.Cadence[0].Seconds != 600 || watch.Cadence[0].DerivedNextFireAt != "" {
		t.Fatalf("retained one-shot condition lost: watch=%+v", watch)
	}
	summary, err := LoadSessionActivitySummary(t.Context(), stateDir, id, appwire.SessionActivityReadParams{Ref: params.Ref})
	if err != nil {
		t.Fatal(err)
	}
	if !summary.Jobs.Known || summary.Jobs.Failed != 1 || summary.Jobs.Completed != 0 {
		t.Errorf("failed shell count=%+v", summary.Jobs)
	}
	if summary.Watches.Known {
		t.Errorf("unknown registration claimed known armed count: %+v", summary.Watches)
	}
	if err = store.Append(jobstore.Event{Kind: jobstore.EventWatchCleared, WatchID: "watch_unknown", TS: at, Watch: &jobstore.WatchEvent{Generation: "g", EndReason: "cleared"}}); err != nil {
		t.Fatal(err)
	}
	if _, err = LoadSessionActivityWatches(t.Context(), stateDir, id, params); err != nil {
		t.Fatal(err)
	}
	summary, err = LoadSessionActivitySummary(t.Context(), stateDir, id, appwire.SessionActivityReadParams{Ref: params.Ref})
	if err != nil {
		t.Fatal(err)
	}
	if !summary.Watches.Known || summary.Watches.Completed != 1 || summary.Watches.Active != 0 {
		t.Fatalf("proven end count=%+v", summary.Watches)
	}
}

func TestSessionActivitySummaryUsesDelegateTerminalClassifier(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	c := s.delegateController
	at := time.Unix(100, 0).UTC()
	finish := delegatetree.RunFinishedEvent(delegateLeaseToCore(delegateLease{delegateID: "dlg_exhausted", generation: 1}), delegatestore.OutcomeExhausted, delegatestore.DispositionTerminalError, "turn_budget_exhausted", at, delegatetree.DeliveryID("dlg_exhausted", 1), &delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Message: json.RawMessage(`"exhausted"`)})
	resumable := false
	finish.RunFinished.Outcome.ExhaustionBudget = delegatestore.ExhaustionBudgetTurns
	finish.RunFinished.Outcome.ExhaustionLimit = 1
	finish.RunFinished.Outcome.Resumable = &resumable
	c.mu.Lock()
	_, err := c.appendLocked(
		delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: "dlg_pending", Created: &delegatestore.DelegateCreated{Descriptor: stableToolDescriptor(s, "dlg_pending", "")}},
		delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: "dlg_exhausted", Created: &delegatestore.DelegateCreated{Descriptor: stableToolDescriptor(s, "dlg_exhausted", "")}},
		delegateControllerRunStartedEvent("dlg_exhausted", 1, delegatestore.TriggerInitial, at),
		finish,
	)
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", s.ID())})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Delegates.Known || got.Delegates.Total != 2 || got.Delegates.Active != 1 || got.Delegates.Failed != 1 || got.Delegates.Completed != 0 {
		t.Fatalf("terminal classifier drift: %+v", got.Delegates)
	}
	page, err := s.ListActivityDelegates(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID())})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range page.Delegates {
		if row.DelegateID == "dlg_pending" && (row.Terminal || row.Outcome != "") {
			t.Fatalf("created-only row claimed terminal: %+v", row)
		}
		if row.DelegateID == "dlg_exhausted" && (!row.Terminal || activityDelegateOutcome(row.Outcome) != "failure") {
			t.Fatalf("exhausted row disagrees with count: %+v", row)
		}
	}
}

func contextNameFields(t *testing.T, value any) map[string]any {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	return fields
}

func TestSessionActivityContextDelegateNamesLiveAndRetained(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MaxSubagentDepth: 2, AgentsDocPath: filepath.Join(t.TempDir(), "absent-AGENTS.md")}))
	at := time.Unix(100, 0).UTC()
	parent := stableToolDescriptor(s, "dlg_parent", "")
	parent.Name, parent.Description = "same name", "Parent description, not the name"
	leaf := stableToolDescriptor(s, "dlg_leaf", "dlg_parent")
	leaf.Name, leaf.Description = strings.Repeat("界", 220), "Leaf description, not the name"
	sibling := stableToolDescriptor(s, "dlg_sibling", "")
	sibling.Name, sibling.Description = parent.Name, "Sibling description, not the name"
	unnamed := stableToolDescriptor(s, "dlg_unnamed", "")
	unnamed.Description = "Unnamed description, not a name"
	s.delegateController.mu.Lock()
	_, err := s.delegateController.appendLocked(
		delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: "dlg_parent", TS: at, Created: &delegatestore.DelegateCreated{Descriptor: parent}},
		delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: "dlg_leaf", TS: at.Add(time.Second), Created: &delegatestore.DelegateCreated{Descriptor: leaf}},
		delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: "dlg_sibling", TS: at.Add(2 * time.Second), Created: &delegatestore.DelegateCreated{Descriptor: sibling}},
		delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: "dlg_unnamed", TS: at.Add(3 * time.Second), Created: &delegatestore.DelegateCreated{Descriptor: unnamed}},
	)
	s.delegateController.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []delegatestore.Descriptor{parent, leaf, sibling, unnamed} {
		savePastActivityMetaWithTreeRevision(t, s.stateDir, d.ChildSessionID, "Thread title, not delegate name", s.ID(), 0)
	}
	ref := bucketref.RefFor("", s.ID())
	rows, err := s.ListActivityDelegates(t.Context(), appwire.SessionActivityListParams{Ref: ref, Scope: appwire.SessionActivityScopeSubtree})
	if err != nil || len(rows.Delegates) != 4 {
		t.Fatalf("canonical rows = %+v, error %v", rows, err)
	}
	byID := make(map[string]appwire.SessionDelegate)
	for _, row := range rows.Delegates {
		byID[row.DelegateID] = row
	}
	if byID["dlg_parent"].Name != byID["dlg_sibling"].Name || byID["dlg_parent"].DelegateID == byID["dlg_sibling"].DelegateID {
		t.Fatal("same-name distinct delegate fixture lost identity")
	}
	if byID["dlg_leaf"].Name != strings.Repeat("界", 199)+"…" {
		t.Fatalf("canonical Unicode row bound = %q", byID["dlg_leaf"].Name)
	}
	root, err := s.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: ref})
	if err != nil || !root.Context.AncestryKnown || root.Context.DelegateID != "" || contextNameFields(t, root.Context)["delegateName"] != nil {
		t.Fatalf("root acquired delegate metadata: %+v, %v", root.Context, err)
	}
	read := func(childID string, retained bool) appwire.SessionActivityContext {
		t.Helper()
		params := appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", childID)}
		var summary appwire.SessionActivitySummary
		var err error
		if retained {
			summary, err = LoadSessionActivitySummary(t.Context(), s.stateDir, childID, params)
		} else {
			summary, err = s.ActivitySummary(t.Context(), params)
		}
		if err != nil {
			t.Fatal(err)
		}
		return summary.Context
	}
	for _, retained := range []bool{false, true} {
		if retained {
			// Reconstruct from journals, never from the live controller's cached index.
			dropSessionActivityIndexCache(s.stateDir, s.ID())
		}
		leafContext := read(leaf.ChildSessionID, retained)
		if !leafContext.AncestryKnown || leafContext.Ref != bucketref.RefFor("", leaf.ChildSessionID) || leafContext.RootRef != ref || leafContext.ParentRef != bucketref.RefFor("", parent.ChildSessionID) || leafContext.SessionID != leaf.ChildSessionID || leafContext.DelegateID != "dlg_leaf" || len(leafContext.Ancestors) != 2 {
			t.Fatalf("retained=%v lineage = %+v", retained, leafContext)
		}
		if got := contextNameFields(t, leafContext)["delegateName"]; got != byID["dlg_leaf"].Name {
			t.Errorf("retained=%v leaf delegateName=%v, canonical row=%q", retained, got, byID["dlg_leaf"].Name)
		}
		for i, ancestor := range leafContext.Ancestors {
			if i == 0 {
				if ancestor.Ref != ref || ancestor.SessionID != s.ID() || ancestor.DelegateID != "" || contextNameFields(t, ancestor)["delegateName"] != nil {
					t.Fatalf("root ancestor was named or rerouted: %+v", ancestor)
				}
			} else {
				if ancestor.Ref != bucketref.RefFor("", parent.ChildSessionID) || ancestor.SessionID != parent.ChildSessionID || ancestor.DelegateID != "dlg_parent" || ancestor.Title != parent.Description || contextNameFields(t, ancestor)["delegateName"] != byID["dlg_parent"].Name {
					t.Errorf("retained=%v ancestor name/title/identity drift: %+v, canonical name=%q", retained, ancestor, byID["dlg_parent"].Name)
				}
			}
		}
		for _, d := range []struct {
			descriptor delegatestore.Descriptor
			id         string
		}{{sibling, "dlg_sibling"}, {unnamed, "dlg_unnamed"}} {
			ctx := read(d.descriptor.ChildSessionID, retained)
			fields := contextNameFields(t, ctx)
			if !ctx.AncestryKnown || ctx.ParentRef != ref || ctx.DelegateID != d.id || len(ctx.Ancestors) != 1 || ctx.Ancestors[0].Ref != ref {
				t.Fatalf("retained=%v child identity = %+v", retained, ctx)
			}
			if d.id == "dlg_unnamed" {
				if _, present := fields["delegateName"]; present {
					t.Errorf("unnamed descriptor invented name: %+v", fields)
				}
			} else if fields["delegateName"] != byID[d.id].Name {
				t.Errorf("same-name sibling borrowed name or lost it: %+v", fields)
			}
		}
	}
}

func TestSessionActivityContextDelegateNamesIncompleteThenRecovered(t *testing.T) {
	t.Parallel()
	stateDir, rootID := t.TempDir(), "nameprogressroot"
	savePastActivityMeta(t, stateDir, rootID, "Root thread title")
	dir := jobsDir(stateDir, rootID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := delegatestore.Open(filepath.Join(dir, "delegates.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	batch := make([]delegatestore.Event, 2001)
	for i := range batch {
		id := fmt.Sprintf("dlg_name_%04d", i)
		d := delegatestore.Descriptor{OwnerSessionID: rootID, VisibleSessionID: rootID, ChildSessionID: "child-" + id, TranscriptRef: "local:child-" + id, Name: "other name", Description: "Other description", ResolvedModel: "gpt-5.2", AgentType: "general", Task: "retained task", Resumable: true, ToolNameCeiling: []string{"communicate"}}
		if i == 2000 {
			d.Name = "Recovered canonical name"
		}
		batch[i] = delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: id, TS: time.Unix(int64(i), 0).UTC(), Created: &delegatestore.DelegateCreated{Descriptor: d}}
	}
	if _, _, err := store.AppendBatch(make(delegatestore.State), batch); err != nil {
		t.Fatal(err)
	}
	childID := batch[2000].Created.Descriptor.ChildSessionID
	savePastActivityMetaWithTreeRevision(t, stateDir, childID, "Different thread title", rootID, 0)
	params := appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", childID)}
	first, err := LoadSessionActivitySummary(t.Context(), stateDir, childID, params)
	if err != nil {
		t.Fatal(err)
	}
	if first.Context.AncestryKnown || first.Context.ParentRef != "" || first.Context.DelegateID != "" || len(first.Context.Ancestors) != 0 {
		t.Fatalf("incomplete proof published identity: %+v", first.Context)
	}
	if _, present := contextNameFields(t, first.Context)["delegateName"]; present {
		t.Fatal("incomplete proof published a name")
	}
	second, err := LoadSessionActivitySummary(t.Context(), stateDir, childID, params)
	if err != nil {
		t.Fatal(err)
	}
	if !second.Context.AncestryKnown || second.Context.DelegateID != batch[2000].DelegateID || second.Context.ParentRef != bucketref.RefFor("", rootID) || second.Context.Epoch != first.Context.Epoch || contextNameFields(t, second.Context)["delegateName"] != "Recovered canonical name" {
		t.Fatalf("proven recovery did not publish canonical name: %+v", second.Context)
	}
}

// A nested delegate's ancestor row falls back to the parent descriptor's
// Task for its Title when the descriptor's Description is empty, on both
// the live and retained paths. A Task longer than the label bound is
// truncated to it, like every other activity label.
func TestSessionActivityContextAncestorTitleFallsBackToParentTask(t *testing.T) {
	t.Parallel()
	for _, task := range []string{"Parent task text, the descriptor's only identifying content", strings.Repeat("界", 220)} {
		t.Run(task[:min(len(task), 24)], func(t *testing.T) {
			t.Parallel()
			want := task
			if len([]rune(task)) > activityMaxLabelRunes {
				want = strings.Repeat("界", 199) + "…"
			}
			s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MaxSubagentDepth: 2, AgentsDocPath: filepath.Join(t.TempDir(), "absent-AGENTS.md")}))
			at := time.Unix(100, 0).UTC()
			parent := stableToolDescriptor(s, "dlg_taskparent", "")
			parent.Name, parent.Description = "", ""
			parent.Task = task
			leaf := stableToolDescriptor(s, "dlg_taskleaf", "dlg_taskparent")
			s.delegateController.mu.Lock()
			_, err := s.delegateController.appendLocked(
				delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: "dlg_taskparent", TS: at, Created: &delegatestore.DelegateCreated{Descriptor: parent}},
				delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: "dlg_taskleaf", TS: at.Add(time.Second), Created: &delegatestore.DelegateCreated{Descriptor: leaf}},
			)
			s.delegateController.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			savePastActivityMetaWithTreeRevision(t, s.stateDir, leaf.ChildSessionID, "Leaf thread title", s.ID(), 0)
			read := func(retained bool) appwire.SessionActivityContext {
				t.Helper()
				params := appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", leaf.ChildSessionID)}
				var summary appwire.SessionActivitySummary
				var err error
				if retained {
					// Reconstruct from journals, never from the live controller's cached index.
					dropSessionActivityIndexCache(s.stateDir, s.ID())
					summary, err = LoadSessionActivitySummary(t.Context(), s.stateDir, leaf.ChildSessionID, params)
				} else {
					summary, err = s.ActivitySummary(t.Context(), params)
				}
				if err != nil {
					t.Fatal(err)
				}
				return summary.Context
			}
			for _, retained := range []bool{false, true} {
				context := read(retained)
				if !context.AncestryKnown || context.DelegateID != "dlg_taskleaf" || len(context.Ancestors) != 2 {
					t.Fatalf("retained=%v lineage = %+v", retained, context)
				}
				ancestor := context.Ancestors[1]
				if ancestor.SessionID != parent.ChildSessionID || ancestor.DelegateID != "dlg_taskparent" {
					t.Fatalf("retained=%v ancestor row = %+v, want the parent delegate", retained, ancestor)
				}
				if ancestor.Title != want {
					t.Errorf("retained=%v description-less ancestor Title = %q, want %q", retained, ancestor.Title, want)
				}
			}
		})
	}
}

// The root ancestor crumb carries the root session's own label, not its
// opaque session id, on both the live and retained paths. The root row has no
// delegate descriptor to title from, so it is named the way every other
// surface names a session: its own name, else its prompt, else its id. The
// live name differs from the saved one so each path proves which it read.
func TestSessionActivityContextRootAncestorTitleUsesSessionLabel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, saved, want string }{
		{"in-memory name", "Saved meta name", "Root session name"},
		{"unnamed session", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			s := newSession(t, withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 2, AgentsDocPath: filepath.Join(t.TempDir(), "absent-AGENTS.md")}))
			rootID := s.ID()
			seedNamingState(s, tc.want, "")
			at := time.Unix(100, 0).UTC()
			parent := stableToolDescriptor(s, "dlg_rootcrumb", "")
			leaf := stableToolDescriptor(s, "dlg_rootleaf", "dlg_rootcrumb")
			s.delegateController.mu.Lock()
			_, err := s.delegateController.appendLocked(
				delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: "dlg_rootcrumb", TS: at, Created: &delegatestore.DelegateCreated{Descriptor: parent}},
				delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: "dlg_rootleaf", TS: at.Add(time.Second), Created: &delegatestore.DelegateCreated{Descriptor: leaf}},
			)
			s.delegateController.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			savePastActivityMetaWithTreeRevision(t, stateDir, rootID, tc.saved, rootID, 0)
			savePastActivityMetaWithTreeRevision(t, stateDir, leaf.ChildSessionID, "Leaf thread title", rootID, 0)
			// A live read names the row from the session's in-memory name; a
			// retained read has no live session and names it from the saved
			// meta. An unnamed root keeps the id every session label falls back
			// to, so that case pins the fallback rather than a name.
			named := func(label string) string {
				if label == "" {
					return rootID
				}
				return label
			}
			want := map[bool]string{false: named(tc.want), true: named(tc.saved)}
			read := func(retained bool) appwire.SessionActivityContext {
				t.Helper()
				params := appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", leaf.ChildSessionID)}
				var summary appwire.SessionActivitySummary
				var err error
				if retained {
					// Reconstruct from journals, never from the live controller's cached index.
					dropSessionActivityIndexCache(stateDir, rootID)
					summary, err = LoadSessionActivitySummary(t.Context(), stateDir, leaf.ChildSessionID, params)
				} else {
					summary, err = s.ActivitySummary(t.Context(), params)
				}
				if err != nil {
					t.Fatal(err)
				}
				return summary.Context
			}
			for _, retained := range []bool{false, true} {
				context := read(retained)
				if !context.AncestryKnown || len(context.Ancestors) != 2 {
					t.Fatalf("retained=%v lineage = %+v", retained, context)
				}
				root := context.Ancestors[0]
				if root.SessionID != rootID || root.Ref != bucketref.RefFor("", rootID) {
					t.Fatalf("retained=%v root row = %+v, want the root session", retained, root)
				}
				if root.Title != want[retained] {
					t.Errorf("retained=%v root ancestor Title = %q, want %q", retained, root.Title, want[retained])
				}
			}
		})
	}
}

func TestSessionActivityDelegateNameSurvivesRetainedRead(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"inspect-cache", strings.Repeat("界", 220), ""} {
		t.Run(name[:min(len(name), 24)], func(t *testing.T) {
			s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MaxSubagentDepth: 1, AgentsDocPath: filepath.Join(t.TempDir(), "absent-AGENTS.md")}))
			descriptor := stableReadonlyDescriptor(s, "dlg_named")
			descriptor.Name = name
			descriptor.Task = "Inspect the complete cache ownership and repair plan"
			at := time.Unix(100, 0).UTC()
			seedStableReadonlyFinish(t, s, "dlg_named", descriptor, at, delegateFinishFromRun(delegateTerminalRunInputs{descriptor: descriptor, result: "Report remains available", communicated: true, startedAt: at, endedAt: at.Add(time.Second)}), true)
			for _, page := range liveAndRetainedDelegatePages(t, s) {
				if len(page.Delegates) != 1 {
					t.Fatalf("rows=%d", len(page.Delegates))
				}
				row := page.Delegates[0]
				raw, err := json.Marshal(row)
				if err != nil {
					t.Fatal(err)
				}
				var fields map[string]any
				if err := json.Unmarshal(raw, &fields); err != nil {
					t.Fatal(err)
				}
				want := name
				if len([]rune(name)) > 200 {
					want = strings.Repeat("界", 199) + "…"
				}
				if name == "" {
					if _, exists := fields["name"]; exists {
						t.Fatal("unnamed descriptor acquired a display name")
					}
				} else if fields["name"] != want {
					t.Fatalf("name=%v, want %q", fields["name"], want)
				}
				if row.Task != descriptor.Task || row.RunGeneration != 1 || row.ReportPreview != "Report remains available" {
					t.Fatalf("name changed delegate facts: %+v", row)
				}
			}
		})
	}
}

func captureActivityDelegate(t *testing.T, s *Session, id string, limit int) activityquery.DelegateCandidate {
	t.Helper()
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID()), Scope: appwire.SessionActivityScopeSession, Limit: limit}
	read, err := s.activityRead(t.Context(), appwire.SessionActivityReadParams{Ref: params.Ref, Scope: params.Scope})
	if err != nil {
		t.Fatal(err)
	}
	defer read.index.release()
	token, walk, err := read.index.Token(params, appwire.SessionActivityResourceDelegates, s.ID(), activityquery.MaxTokenBytes)
	if err != nil {
		t.Fatal(err)
	}
	candidates, complete, err := read.captureLiveDelegateCandidates(t.Context(), params, token, walk)
	if err != nil || !complete || len(candidates) != 1 || candidates[0].Key.ID != id {
		t.Fatalf("capture %s: candidates=%d complete=%v err=%v", id, len(candidates), complete, err)
	}
	return candidates[0]
}

func TestSessionActivityReportPreviewFollowsSettledGeneration(t *testing.T) {
	t.Parallel()
	s := newActivitySession(t, "no-personal-AGENTS.md")
	at := time.Unix(100, 0).UTC()
	id := "dlg_report"
	descriptor := stableToolDescriptor(s, id, "")
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"first report"`)}
	appendEvents := func(events ...delegatestore.Event) {
		t.Helper()
		s.delegateController.mu.Lock()
		_, err := s.delegateController.appendLocked(events...)
		s.delegateController.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	}
	appendEvents(delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: id, Created: &delegatestore.DelegateCreated{Descriptor: descriptor}}, delegateControllerRunStartedEvent(id, 1, delegatestore.TriggerInitial, at), delegatetree.RunFinishedEvent(delegateLeaseToCore(delegateLease{delegateID: id, generation: 1}), delegatestore.OutcomeCompleted, delegatestore.DispositionReported, "", at.Add(time.Second), delegatetree.DeliveryID(id, 1), &packet))
	assertReport := func(want string, generation uint64) {
		t.Helper()
		for _, snapshot := range s.delegateController.Snapshot().rows {
			if snapshot.id != id {
				continue
			}
			status := delegateStatusInfoFromSnapshot(at, s.ID(), snapshot)
			if status.RunGeneration != generation || delegateUpdatedDataFromStatus(status).RunGeneration != generation {
				t.Fatal("roster/update lost current run generation")
			}
		}
		for _, page := range liveAndRetainedDelegatePages(t, s) {
			if len(page.Delegates) != 1 {
				t.Fatalf("rows=%+v", page)
			}
			raw, err := json.Marshal(page.Delegates[0])
			if err != nil {
				t.Fatal(err)
			}
			var row struct {
				ReportPreview string `json:"reportPreview"` //nolint:tagliatelle // AppWire fixture asserts the public camelCase wire contract.
				RunGeneration uint64 `json:"runGeneration"` //nolint:tagliatelle // AppWire fixture asserts the public camelCase wire contract.
			}
			if err = json.Unmarshal(raw, &row); err != nil {
				t.Fatal(err)
			}
			if row.RunGeneration != generation {
				t.Fatalf("run generation=%d, want %d", row.RunGeneration, generation)
			}
			if row.ReportPreview != want {
				t.Fatalf("report preview=%q, want %q", row.ReportPreview, want)
			}
		}
	}
	assertReport("first report", 1)
	candidate := captureActivityDelegate(t, s, id, 1)
	appendEvents(delegateControllerRunStartedEvent(id, 2, delegatestore.TriggerOwnerInput, at.Add(2*time.Second)))
	assertReport("", 2)
	packet.Message = json.RawMessage(`"second report"`)
	appendEvents(delegatestore.Event{Kind: delegatestore.EventDelegateTerminalPrepared, DelegateID: id, TerminalPrepared: &delegatestore.TerminalPrepared{Generation: 2, Packet: packet}})
	assertReport("", 2)
	appendEvents(delegatetree.RunFinishedEvent(delegateLeaseToCore(delegateLease{delegateID: id, generation: 2}), delegatestore.OutcomeCompleted, delegatestore.DispositionReported, "", at.Add(3*time.Second), delegatetree.DeliveryID(id, 2), nil))
	assertReport("second report", 2)
	captured := candidate.Project()
	if captured.RunGeneration != 1 || captured.ReportPreview != "first report" {
		t.Fatalf("captured report changed with controller: %+v", captured)
	}
	appendEvents(delegateControllerRunStartedEvent(id, 3, delegatestore.TriggerAttention, at.Add(4*time.Second)), delegatetree.RunFinishedEvent(delegateLeaseToCore(delegateLease{delegateID: id, generation: 3}), delegatestore.OutcomeCompleted, delegatestore.DispositionCompletedNoAction, "", at.Add(5*time.Second), "", nil))
	assertReport("", 3)
}

func TestSessionActivityDelegateReadUsesBoundedTerminalMetadata(t *testing.T) {
	t.Parallel()
	const fields = `{"cumulative_usage":{"total_tokens":17},"worktree":{"path":"/wt","ahead":2,"dirty":true},`
	const empty = fields + `"task":""}`
	padding := strings.Repeat("x", activityquery.MaxDelegatePayloadBytes-len(empty))
	for _, tc := range []struct {
		name     string
		metadata string
		accepted bool
	}{
		{"at cap", fields + `"task":"` + padding + `"}`, true},
		{"over cap", fields + `"task":"` + padding + `x"}`, false},
		{"wrong type outside projected fields", fields + `"tools":false}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newActivitySession(t, "no-personal-AGENTS.md")
			at := time.Unix(100, 0).UTC()
			id := "dlg_metadata"
			packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"result"`), Metadata: json.RawMessage(tc.metadata)}
			seedStableReadonlyFinish(t, s, id, stableToolDescriptor(s, id, ""), at, delegateFinish{outcome: delegatestore.OutcomeCompleted, disposition: delegatestore.DispositionReported, endedAt: at.Add(time.Second), packet: &packet}, true)
			for _, page := range liveAndRetainedDelegatePages(t, s) {
				if len(page.Delegates) != 1 || page.Delegates[0].ReportPreview != "result" {
					t.Fatalf("lost settled report: %+v", page)
				}
				row := page.Delegates[0]
				if tc.accepted {
					if row.Usage == nil || row.Usage.TotalTokens != 17 || row.Worktree == nil || row.Worktree.Path != "/wt" || row.Worktree.Ahead != 2 || !row.Worktree.Dirty {
						t.Fatalf("usage=%+v worktree=%+v", row.Usage, row.Worktree)
					}
				} else if row.Usage != nil || row.Worktree != nil {
					t.Fatalf("projected rejected metadata: usage=%+v worktree=%+v", row.Usage, row.Worktree)
				}
			}
		})
	}
}

func TestSessionActivityOpenGenerationOmitsPriorOutcome(t *testing.T) {
	t.Parallel()
	type ending struct {
		outcome       string
		reason        string
		errorText     string
		endedAt       string
		terminal      bool
		reportPreview string
	}
	for _, tc := range []struct {
		name        string
		outcome     delegatestore.OutcomeStatus
		disposition delegatestore.RunDisposition
		reason      string
		errorText   string
		packet      delegatestore.TerminalPacket
		wantReport  string
	}{
		{
			name:        "successful prior generation",
			outcome:     delegatestore.OutcomeCompleted,
			disposition: delegatestore.DispositionReported,
			packet:      delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"prior report"`)},
			wantReport:  "prior report",
		},
		{
			name:        "failed prior generation",
			outcome:     delegatestore.OutcomeFailed,
			disposition: delegatestore.DispositionTerminalError,
			reason:      "run_error",
			errorText:   "provider returned 500",
			packet:      delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Message: json.RawMessage(`"provider returned 500"`)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newActivitySession(t, "no-personal-AGENTS.md")
			at := time.Unix(100, 0).UTC()
			id := "dlg_generation_ending"
			descriptor := stableToolDescriptor(s, id, "")
			appendEvents := func(events ...delegatestore.Event) {
				t.Helper()
				s.delegateController.mu.Lock()
				_, err := s.delegateController.appendLocked(events...)
				s.delegateController.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
			}
			seedStableReadonlyFinish(t, s, id, descriptor, at, delegateFinish{outcome: tc.outcome, disposition: tc.disposition, reason: tc.reason, errorText: tc.errorText, packet: &tc.packet, endedAt: at.Add(time.Second)}, false)

			prior := ending{outcome: string(tc.outcome), reason: tc.reason, errorText: tc.errorText, endedAt: at.Add(time.Second).Format(time.RFC3339Nano), terminal: true, reportPreview: tc.wantReport}
			open := ending{}
			second := ending{outcome: string(delegatestore.OutcomeCompleted), endedAt: at.Add(3 * time.Second).Format(time.RFC3339Nano), terminal: true, reportPreview: "second report"}
			assertRows := func(stage string, generation uint64, phase delegatestore.Phase, want ending) {
				t.Helper()
				for _, scope := range []appwire.SessionActivityScope{appwire.SessionActivityScopeSession, appwire.SessionActivityScopeSubtree} {
					params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID()), Scope: scope}
					live, err := s.ListActivityDelegates(t.Context(), params)
					if err != nil {
						t.Fatalf("%s scope=%s live: %v", stage, scope, err)
					}
					// Remove this test's disposable index so the retained read folds the journal afresh.
					dropSessionActivityIndexCache(s.stateDir, s.ID())
					retained, err := LoadSessionActivityDelegates(t.Context(), s.stateDir, s.ID(), params)
					if err != nil {
						t.Fatalf("%s scope=%s replay: %v", stage, scope, err)
					}
					for source, page := range map[string]appwire.SessionDelegatesResponse{"live": live, "replayed": retained} {
						if len(page.Delegates) != 1 {
							t.Fatalf("%s scope=%s source=%s rows=%+v", stage, scope, source, page)
						}
						row := page.Delegates[0]
						if row.RunGeneration != generation || row.Phase != string(phase) {
							t.Fatalf("%s scope=%s source=%s did not reach generation=%d phase=%s: %+v", stage, scope, source, generation, phase, row)
						}
						got := ending{outcome: row.Outcome, reason: row.Reason, errorText: row.Error, endedAt: row.RunEndedAt, terminal: row.Terminal, reportPreview: row.ReportPreview}
						if got != want {
							t.Fatalf("%s scope=%s source=%s generation=%d ending=%+v, want %+v; row=%+v", stage, scope, source, generation, got, want, row)
						}
					}
				}
			}
			assertProjectedFrame := func(stage string, generation uint64, phase delegatestore.Phase, want ending) {
				t.Helper()
				var snapshot delegateSnapshot
				for _, candidate := range s.delegateController.Snapshot().rows {
					if candidate.id == id {
						snapshot = candidate
					}
				}
				data := delegateUpdatedDataFromStatus(delegateFrameStatusInfo(at, s.ID(), snapshot))
				projector := appprojector.NewAppEventProjector(s.ID(), bucketref.RefFor("", s.ID()))
				notifications := projector.Project(events.SessionEvent{Kind: events.EventDelegateUpdated, SessionID: s.ID(), Data: data})
				if len(notifications) != 1 {
					t.Fatalf("%s projected notifications=%+v, want one", stage, notifications)
				}
				params, ok := notifications[0].Params.(appwire.EvenerDelegateParams)
				if !ok {
					t.Fatalf("%s projected params=%T, want appwire.EvenerDelegateParams", stage, notifications[0].Params)
				}
				frame := params.Delegate
				if frame.RunGeneration != generation || frame.Phase != string(phase) {
					t.Fatalf("%s projected frame did not reach generation=%d phase=%s: %+v", stage, generation, phase, frame)
				}
				got := ending{outcome: frame.Outcome, reason: frame.Reason, errorText: frame.Error, endedAt: frame.RunEndedAt, terminal: frame.Terminal, reportPreview: frame.ReportPreview}
				if got != want {
					t.Fatalf("%s projected generation=%d ending=%+v, want %+v; frame=%+v", stage, generation, got, want, frame)
				}
				fresh, err := s.ListActivityDelegates(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID()), Scope: appwire.SessionActivityScopeSession})
				if err != nil || len(fresh.Delegates) != 1 {
					t.Fatalf("%s fresh parity read rows=%d err=%v", stage, len(fresh.Delegates), err)
				}
				if frame.RunGeneration != fresh.Delegates[0].RunGeneration || frame.ProjectionRevision != fresh.Delegates[0].ProjectionRevision {
					t.Fatalf("%s frame generation/revision=%d/%d, fresh read=%d/%d", stage, frame.RunGeneration, frame.ProjectionRevision, fresh.Delegates[0].RunGeneration, fresh.Delegates[0].ProjectionRevision)
				}
			}
			assertRows("settled prior generation", 1, delegatestore.PhaseIdle, prior)

			candidate := captureActivityDelegate(t, s, id, 1)

			appendEvents(delegateControllerRunStartedEvent(id, 2, delegatestore.TriggerOwnerInput, at.Add(2*time.Second)))
			assertRows("open generation", 2, delegatestore.PhaseRunning, open)
			assertProjectedFrame("open generation", 2, delegatestore.PhaseRunning, open)
			packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"second report"`)}
			appendEvents(delegatestore.Event{Kind: delegatestore.EventDelegateTerminalPrepared, DelegateID: id, TerminalPrepared: &delegatestore.TerminalPrepared{Generation: 2, Packet: packet}})
			assertRows("prepared open generation", 2, delegatestore.PhaseSettling, open)
			assertProjectedFrame("prepared open generation", 2, delegatestore.PhaseSettling, open)
			appendEvents(delegatetree.RunFinishedEvent(delegateLeaseToCore(delegateLease{delegateID: id, generation: 2}), delegatestore.OutcomeCompleted, delegatestore.DispositionReported, "", at.Add(3*time.Second), delegatetree.DeliveryID(id, 2), nil))
			assertRows("settled second generation", 2, delegatestore.PhaseIdle, second)
			assertProjectedFrame("settled second generation", 2, delegatestore.PhaseIdle, second)

			captured := candidate.Project()
			capturedEnding := ending{outcome: captured.Outcome, reason: captured.Reason, errorText: captured.Error, endedAt: captured.RunEndedAt, terminal: captured.Terminal, reportPreview: captured.ReportPreview}
			if captured.RunGeneration != 1 || capturedEnding != prior {
				t.Fatalf("captured generation one changed after generation two settlement: %+v", captured)
			}
		})
	}
}

// The delegates-list preview, the shared bound helper and the pushed
// delegate/updated frame must agree for the same settled generation, so a client
// that merges the frame sees exactly what a collection read would have served.
func TestSessionActivityReportPreviewMatchesProjectedFrame(t *testing.T) {
	t.Parallel()
	s := newActivitySession(t, "no-personal-AGENTS.md")
	at := time.Unix(300, 0).UTC()
	id := "dlg_preview_parity"
	message := json.RawMessage(`"` + strings.Repeat("界", activitybound.MaxDelegateProseRunes*2) + `"`)
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: message}
	seedStableReadonlyFinish(t, s, id, stableToolDescriptor(s, id, ""), at, delegateFinish{outcome: delegatestore.OutcomeCompleted, disposition: delegatestore.DispositionReported, endedAt: at.Add(time.Second), packet: &packet}, true)

	page, err := s.ListActivityDelegates(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID()), Scope: appwire.SessionActivityScopeSubtree})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Delegates) != 1 {
		t.Fatalf("rows = %d, want 1", len(page.Delegates))
	}
	row := page.Delegates[0]
	if row.ProjectionRevision == 0 {
		t.Fatal("read row did not seed ProjectionRevision")
	}

	helperPreview, helperTruncated := activitybound.ReportPreview(message)
	if row.ReportPreview != helperPreview || row.ReportPreviewTruncated != helperTruncated {
		t.Fatalf("read preview %q/%v, helper %q/%v", row.ReportPreview, row.ReportPreviewTruncated, helperPreview, helperTruncated)
	}

	var snapshotRow delegateSnapshot
	for _, candidate := range s.delegateController.Snapshot().rows {
		if candidate.id == id {
			snapshotRow = candidate
		}
	}
	data := delegateUpdatedDataFromStatus(delegateStatusInfoFromSnapshot(at, s.ID(), snapshotRow))
	if data.PacketKind != string(delegatestore.PacketReported) || !data.Terminal {
		t.Fatalf("fixture is not a settled reported packet: kind=%q terminal=%v", data.PacketKind, data.Terminal)
	}
	projector := appprojector.NewAppEventProjector(s.ID(), bucketref.RefFor("", s.ID()))
	out := projector.Project(events.SessionEvent{Kind: events.EventDelegateUpdated, SessionID: s.ID(), Data: data})
	if len(out) != 1 {
		t.Fatalf("projector notifications = %+v, want 1", out)
	}
	params, ok := out[0].Params.(appwire.EvenerDelegateParams)
	if !ok {
		t.Fatalf("frame params = %T", out[0].Params)
	}
	if params.Delegate.ReportPreview != row.ReportPreview || params.Delegate.ReportPreviewTruncated != row.ReportPreviewTruncated {
		t.Fatalf("frame preview %q/%v, read %q/%v", params.Delegate.ReportPreview, params.Delegate.ReportPreviewTruncated, row.ReportPreview, row.ReportPreviewTruncated)
	}
	if params.Delegate.ProjectionRevision != row.ProjectionRevision {
		t.Fatalf("frame revision %d, read revision %d", params.Delegate.ProjectionRevision, row.ProjectionRevision)
	}
}

// The pushed evener/delegate/updated frame names the same child ref the read
// row keys on (#4258 item 5): a client matches the frame to its row by the
// (delegateId, childRef) identity the collection read already preserves, so a
// delegate id that names two rows can never swallow another child's update.
func TestDelegateFrameCarriesReadRowChildRef(t *testing.T) {
	t.Parallel()
	s := newActivitySession(t, "no-personal-AGENTS.md")
	at := time.Unix(300, 0).UTC()
	id := "dlg_childref_parity"
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"fixed"`)}
	seedStableReadonlyFinish(t, s, id, stableToolDescriptor(s, id, ""), at, delegateFinish{outcome: delegatestore.OutcomeCompleted, disposition: delegatestore.DispositionReported, endedAt: at.Add(time.Second), packet: &packet}, true)

	page, err := s.ListActivityDelegates(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID()), Scope: appwire.SessionActivityScopeSubtree})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Delegates) != 1 {
		t.Fatalf("rows = %d, want 1", len(page.Delegates))
	}
	row := page.Delegates[0]
	if row.ChildRef != bucketref.RefFor("", "child-"+id) {
		t.Fatalf("read row childRef = %q, want the descriptor child's ref", row.ChildRef)
	}

	var snapshotRow delegateSnapshot
	for _, candidate := range s.delegateController.Snapshot().rows {
		if candidate.id == id {
			snapshotRow = candidate
		}
	}
	status := delegateFrameStatusInfo(at, s.ID(), snapshotRow)
	data := delegateUpdatedDataFromStatus(status)
	if data.ChildRef != bucketref.RefFor("", data.ChildSessionID) {
		t.Fatalf("frame child ref = %q, want local ref of child session %q", data.ChildRef, data.ChildSessionID)
	}
	if data.ChildRef != row.ChildRef {
		t.Fatalf("frame child ref = %q, read row childRef = %q", data.ChildRef, row.ChildRef)
	}
	// The roster row shares the read model's mapping, so the transcript's
	// delegate rows carry the same identity the activity frame names.
	if roster := status.AppwireInfo(); roster.ChildRef != row.ChildRef {
		t.Fatalf("roster child ref = %q, read row childRef = %q", roster.ChildRef, row.ChildRef)
	}
	projector := appprojector.NewAppEventProjector(s.ID(), bucketref.RefFor("", s.ID()))
	out := projector.Project(events.SessionEvent{Kind: events.EventDelegateUpdated, SessionID: s.ID(), Data: data})
	if len(out) != 1 {
		t.Fatalf("projector notifications = %+v, want 1", out)
	}
	params, ok := out[0].Params.(appwire.EvenerDelegateParams)
	if !ok {
		t.Fatalf("frame params = %T", out[0].Params)
	}
	if params.Delegate.ChildRef != row.ChildRef {
		t.Fatalf("projected frame child ref = %q, read row childRef = %q", params.Delegate.ChildRef, row.ChildRef)
	}
}

func TestSessionActivityReportPreviewHugeRetainedReport(t *testing.T) {
	t.Parallel()
	s := newActivitySession(t, "no-personal-AGENTS.md")
	at := time.Unix(100, 0).UTC()
	id := "dlg_huge_report"
	message := json.RawMessage(`"` + strings.Repeat(`\ud83d\ude00`, 100000) + `"`)
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: message}
	seedStableReadonlyFinish(t, s, id, stableToolDescriptor(s, id, ""), at, delegateFinish{outcome: delegatestore.OutcomeCompleted, disposition: delegatestore.DispositionReported, endedAt: at.Add(time.Second), packet: &packet}, true)
	for _, page := range liveAndRetainedDelegatePages(t, s) {
		if len(page.Delegates) != 1 {
			t.Fatalf("rows=%d", len(page.Delegates))
		}
		row := page.Delegates[0]
		if row.RunGeneration != 1 || row.ReportPreview != strings.Repeat("😀", activitybound.MaxDelegateProseRunes-1)+"…" || !row.ReportPreviewTruncated {
			t.Fatalf("generation=%d preview runes=%d truncated=%v", row.RunGeneration, utf8.RuneCountInString(row.ReportPreview), row.ReportPreviewTruncated)
		}
		encoded, err := json.Marshal(page)
		if err != nil || len(encoded) > activityquery.PageBytes {
			t.Fatalf("page bytes=%d err=%v", len(encoded), err)
		}
	}
	events, err := s.delegateController.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := delegatestore.Fold(events)
	if err != nil {
		t.Fatal(err)
	}
	durable := replayed[id]
	if durable == nil || durable.Generation != 1 || durable.LatestPacket == nil || !bytes.Equal(durable.LatestPacket.Message, message) {
		t.Fatal("durable full report lost its generation or tail")
	}
}

// TestSessionActivityDelegateReadJoinsLiveOverFolded pins the read's join at
// the real capture site: the controller's live value wins while non-empty, and
// the folded journal value serves in the restored window (live state empty),
// so the read and the pushed frame agree for every row state.
func TestSessionActivityDelegateReadJoinsLiveOverFolded(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MaxSubagentDepth: 1}))
	at := time.Unix(100, 0).UTC()
	id := "dlg_intent"
	const foldedIntent = "Inspecting the journal by hand."
	const liveIntent = "Live words from the controller."
	s.delegateController.mu.Lock()
	_, err := s.delegateController.appendLocked(
		delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: id, Created: &delegatestore.DelegateCreated{Descriptor: stableToolDescriptor(s, id, "")}},
		delegateControllerRunStartedEvent(id, 1, delegatestore.TriggerInitial, at),
		delegatestore.Event{Kind: delegatestore.EventDelegateIntentStated, DelegateID: id, IntentStated: &delegatestore.IntentStated{Generation: 1, Intent: foldedIntent}},
	)
	if err != nil {
		s.delegateController.mu.Unlock()
		t.Fatal(err)
	}
	live := &delegateLiveState{intent: liveIntent}
	s.delegateController.live[id] = live
	s.delegateController.mu.Unlock()

	// Live wins while non-empty.
	if got := captureActivityDelegate(t, s, id, 5).Project().LatestIntent; got != liveIntent {
		t.Fatalf("read joined %q, want the live value", got)
	}
	// The restored window: a fresh live state with no in-process intent serves
	// the standing folded journal line.
	s.delegateController.mu.Lock()
	live.intent = ""
	s.delegateController.mu.Unlock()
	if got := captureActivityDelegate(t, s, id, 5).Project().LatestIntent; got != foldedIntent {
		t.Fatalf("read joined %q, want the folded value", got)
	}
}

func TestSessionActivityReportCaptureBudgetPreservesPageContinuation(t *testing.T) {
	s := newActivitySession(t, "no-AGENTS.md")
	const count = 200
	at := time.Unix(100, 0).UTC()
	message := json.RawMessage(`"` + strings.Repeat(`\ud83d\ude00`, 5000) + `"`)
	packet := &delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: message}
	for i := range count {
		id := fmt.Sprintf("dlg_report_budget_%03d", i)
		descriptor := stableToolDescriptor(s, id, "")
		// Wide facts force response admission to exclude a later captured row.
		descriptor.Description = strings.Repeat("😀", activitybound.MaxDelegateProseRunes)
		descriptor.Task = descriptor.Description
		started := at.Add(time.Duration(i) * time.Second)
		s.delegateController.mu.Lock()
		_, err := s.delegateController.appendLocked(
			delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: id, Created: &delegatestore.DelegateCreated{Descriptor: descriptor}},
			delegateControllerRunStartedEvent(id, 1, delegatestore.TriggerInitial, started),
			delegatetree.RunFinishedEvent(delegateLeaseToCore(delegateLease{delegateID: id, generation: 1}), delegatestore.OutcomeCompleted, delegatestore.DispositionReported, "", started.Add(time.Second), delegatetree.DeliveryID(id, 1), packet),
		)
		s.delegateController.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	}
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID()), Limit: count}
	read, err := s.activityRead(t.Context(), appwire.SessionActivityReadParams{Ref: params.Ref})
	if err != nil {
		t.Fatal(err)
	}
	token, walk, err := read.index.Token(params, appwire.SessionActivityResourceDelegates, s.ID(), activityquery.MaxTokenBytes)
	if err != nil {
		read.index.release()
		t.Fatal(err)
	}
	candidates, complete, err := read.captureLiveDelegateCandidates(t.Context(), params, token, walk)
	read.index.release()
	if err != nil {
		t.Fatal(err)
	}
	// Every report fills the entire prefix. Capture stops at the first row
	// that reaches the byte allowance, before response admission trims it.
	const window = activitybound.MaxReportPreviewBytes
	const wantCandidates = (activityquery.PageBytes + window - 1) / window
	if complete || len(candidates) != wantCandidates {
		t.Fatalf("capture complete=%v candidates=%d, want %d", complete, len(candidates), wantCandidates)
	}
	seen := make(map[string]bool)
	for pages := 0; pages <= count; pages++ {
		page, err := s.ListActivityDelegates(t.Context(), params)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(page)
		if err != nil || len(encoded) > activityquery.PageBytes {
			t.Fatalf("page bytes=%d error=%v", len(encoded), err)
		}
		if pages == 0 && len(page.Delegates) >= len(candidates) {
			t.Fatal("fixture did not exercise later captured-row response exclusion")
		}
		for _, row := range page.Delegates {
			if seen[row.DelegateID] {
				t.Fatalf("duplicate delegate %s", row.DelegateID)
			}
			seen[row.DelegateID] = true
			if row.RunGeneration != 1 || row.ReportPreview != strings.Repeat("😀", activitybound.MaxDelegateProseRunes-1)+"…" || !row.ReportPreviewTruncated {
				t.Fatalf("lost settled report facts for %s", row.DelegateID)
			}
		}
		if page.Page.Complete {
			if len(seen) != count {
				t.Fatalf("terminal page retained %d of %d delegates", len(seen), count)
			}
			return
		}
		if page.Page.NextCursor == "" || page.Page.NextCursor == params.Cursor {
			t.Fatal("report-budget page did not advance its opaque cursor")
		}
		params.Cursor = page.Page.NextCursor
	}
	t.Fatal("delegate walk did not reach completion")
}

func TestSessionActivityReportPreviewPreservesPageMembership(t *testing.T) {
	t.Parallel()
	s := newActivitySession(t, "no-personal-AGENTS.md")
	at := time.Unix(100, 0).UTC()
	report := strings.Repeat("\x01", activitybound.MaxDelegateProseRunes+1)
	message, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: message}
	for i := range 50 {
		id := fmt.Sprintf("dlg_report_%02d", i)
		descriptor := stableToolDescriptor(s, id, "")
		seedStableReadonlyFinish(t, s, id, descriptor, at, delegateFinish{outcome: delegatestore.OutcomeCompleted, disposition: delegatestore.DispositionReported, endedAt: at.Add(time.Second), packet: &packet}, true)
	}
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID()), Limit: 200}
	seen := make(map[string]bool)
	complete := false
	for pageNumber := range 10 {
		page, err := s.ListActivityDelegates(t.Context(), params)
		if err != nil {
			t.Fatal(err)
		}
		if pageNumber == 0 && (page.Page.Complete || len(page.Delegates) == 0 || len(page.Delegates) >= 50) {
			t.Fatalf("byte admission must retain excluded candidates for continuation: rows=%d complete=%v", len(page.Delegates), page.Page.Complete)
		}
		encoded, err := json.Marshal(page)
		if err != nil {
			t.Fatal(err)
		}
		if len(encoded) > activityquery.PageBytes {
			t.Fatalf("page bytes=%d exceeds cap", len(encoded))
		}
		for _, row := range page.Delegates {
			if seen[row.DelegateID] || row.ReportPreview == "" || !row.ReportPreviewTruncated {
				t.Fatalf("lost bounded report or duplicated row: %+v", row)
			}
			seen[row.DelegateID] = true
		}
		if page.Page.Complete {
			complete = true
			break
		}
		if page.Page.NextCursor == "" || params.Cursor == page.Page.NextCursor {
			t.Fatal("page did not advance")
		}
		params.Cursor = page.Page.NextCursor
	}
	if !complete || len(seen) != 50 {
		t.Fatalf("page membership=%d complete=%v", len(seen), complete)
	}
}

func summaryRefreshPending(t *testing.T, summary appwire.SessionActivitySummary) bool {
	t.Helper()
	data, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		RefreshPending bool `json:"refreshPending"` //nolint:tagliatelle // AppWire uses this established camelCase field.
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatal(err)
	}
	return wire.RefreshPending
}

func TestSessionActivityWarmCountsRecoverDeliveredDescendantWatch(t *testing.T) {
	f := newWatchNoticeFixture(t)
	at := time.Unix(100, 0).UTC()
	if err := f.rootJM.store.Append(jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "root-shell", Type: jobstore.JobShell, Background: true, OwnerSessionID: f.root.ID(), TS: at, StartedAt: &at}); err != nil {
		t.Fatal(err)
	}
	if err := f.rootJM.store.Append(jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "root-shell-history", Type: jobstore.JobShell, OwnerSessionID: f.root.ID(), TS: at, StartedAt: &at}); err != nil {
		t.Fatal(err)
	}
	params := appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", f.root.ID())}
	page, err := f.root.ListActivityWatches(t.Context(), appwire.SessionActivityListParams{Ref: params.Ref})
	if err != nil || !page.Page.Complete || len(page.Watches) != 1 {
		t.Fatalf("warm watches: %+v error=%v", page, err)
	}
	before, err := f.root.ActivitySummary(t.Context(), params)
	if err != nil || !before.Jobs.Known || before.Jobs.Active != 1 || !before.Watches.Known || before.Watches.Total != 1 {
		t.Fatalf("initial summary=%+v error=%v", before, err)
	}
	acquire := func() *sessionActivityIndex {
		t.Helper()
		index, err := acquireSessionActivityIndex(t.Context(), f.root.stateDir+"\x00"+f.root.ID(), f.controller)
		if err != nil {
			t.Fatal(err)
		}
		return index
	}
	index := acquire()
	bytes, scans := index.RawBytes, index.scanCalls
	index.release()
	onSessionEventKD(f.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "count recovery"})
	cfg := f.onlyWatchConfig(t)
	state := f.requireOnePending(t).state
	if err := f.sourceJM.settleWatchSendDelivered(cfg, state); err != nil {
		t.Fatal(err)
	}
	requireSessionActivityInvalidation(t, f.source.Events(), f.root.ID(), f.root.ID(), appwire.SessionActivityResourceWatches)
	index = acquire()
	scanned := index.RawBytes != bytes || index.scanCalls != scans
	index.release()
	if scanned {
		t.Fatal("publishing watch activity scanned the warm journal")
	}
	after, err := f.root.ActivitySummary(t.Context(), params)
	if err != nil || !after.Jobs.Known || after.Jobs != before.Jobs || !after.Watches.Known || after.Watches.Total != 1 || summaryRefreshPending(t, after) {
		t.Fatalf("summary-only recovery=%+v error=%v", after, err)
	}
	index = acquire()
	defer index.release()
	if source := index.Jobs[f.source.ID()]; source == nil || source.DeliveryCounts[cfg.watchID] != 1 {
		t.Fatal("summary did not fold accepted descendant delivery")
	}
}

func TestSessionActivityWarmCountsBoundedSuffixAcrossOwners(t *testing.T) {
	s := newActivitySession(t, "no-AGENTS.md")
	at := time.Unix(100, 0).UTC()
	stores := make(map[string]*jobstore.Store)
	for i := range 2 {
		owner, store := newSessionActivityChildJournal(t, s, fmt.Sprintf("dlg_warm_%d", i), at)
		stores[owner] = store
	}
	params := appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", s.ID()), Scope: appwire.SessionActivityScopeSubtree}
	if page, err := s.ListActivityWatches(t.Context(), appwire.SessionActivityListParams{Ref: params.Ref, Scope: params.Scope}); err != nil || !page.Page.Complete {
		t.Fatalf("warm=%+v error=%v", page, err)
	}
	for owner, store := range stores {
		events := make([]jobstore.Event, activityquery.MaxWorkUnits+1)
		for i := range events {
			events[i] = jobstore.Event{Kind: jobstore.EventJobStarted, JobID: fmt.Sprintf("shell_%d", i), Type: jobstore.JobShell, Background: true, OwnerSessionID: owner, TS: at, StartedAt: &at}
		}
		if err := store.AppendBatch(events); err != nil {
			t.Fatal(err)
		}
	}
	s.emitSessionActivityChanged(s.ID(), appwire.SessionActivityResourceJobs)
	index, err := acquireSessionActivityIndex(t.Context(), s.stateDir+"\x00"+s.ID(), s.delegateController)
	if err != nil {
		t.Fatal(err)
	}
	index.release()
	folded := func() int {
		n := 0
		for _, source := range index.Jobs {
			n += len(source.Jobs)
		}
		return n
	}
	first, err := s.ActivitySummary(t.Context(), params)
	if err != nil || first.Jobs.Known || !summaryRefreshPending(t, first) {
		t.Fatalf("bounded warm summary=%+v error=%v", first, err)
	}
	previous := folded()
	if previous > activityquery.MaxWorkUnits {
		t.Fatalf("summary exceeded fold budget: %d", previous)
	}
	var busy string
	for owner := range stores {
		if len(index.Jobs[owner].Jobs) > 0 {
			busy = owner
		}
	}
	extra := make([]jobstore.Event, activityquery.MaxWorkUnits)
	for i := range extra {
		extra[i] = jobstore.Event{Kind: jobstore.EventJobStarted, JobID: fmt.Sprintf("new_shell_%d", i), Type: jobstore.JobShell, Background: true, OwnerSessionID: busy, TS: at, StartedAt: &at}
	}
	if err := stores[busy].AppendBatch(extra); err != nil {
		t.Fatal(err)
	}
	for attempt := range 5 {
		next, err := s.ActivitySummary(t.Context(), params)
		if err != nil {
			t.Fatal(err)
		}
		current := folded()
		if current-previous > activityquery.MaxWorkUnits {
			t.Fatalf("summary exceeded shared source budget: %d", current-previous)
		}
		previous = current
		if attempt == 0 {
			for owner := range stores {
				if owner != busy && len(index.Jobs[owner].Jobs) == 0 {
					t.Fatal("growing first source starved the next warm owner")
				}
			}
		}
		if next.Jobs.Known {
			if next.Jobs.Total != 2*(activityquery.MaxWorkUnits+1)+len(extra) || summaryRefreshPending(t, next) {
				t.Fatalf("recovered=%+v", next)
			}
			bytes, scans := index.RawBytes, index.scanCalls
			if _, err := s.ActivitySummary(t.Context(), params); err != nil {
				t.Fatal(err)
			}
			if index.RawBytes != bytes || index.scanCalls != scans {
				t.Fatal("current warm summary repeated source probes")
			}
			return
		}
		if !summaryRefreshPending(t, next) {
			t.Fatalf("lost warm demand at %d: %+v", attempt, next)
		}
	}
	t.Fatal("summary suffix recovery failed to reach every warm owner")
}

func TestSessionActivityWarmCountsColdReadsAndReplacementDoNotScan(t *testing.T) {
	stateDir := t.TempDir()
	id := "warmreplacement"
	savePastActivityMeta(t, stateDir, id, "Root")
	path := writeActivityJobLogFast(t, stateDir, id, 1)
	params := appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", id)}
	for range 3 {
		summary, err := LoadSessionActivitySummary(t.Context(), stateDir, id, params)
		if err != nil || summary.Jobs.Known || summaryRefreshPending(t, summary) {
			t.Fatalf("cold summary=%+v error=%v", summary, err)
		}
	}
	index, err := acquireSessionActivityIndex(t.Context(), stateDir+"\x00"+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(index.Jobs) != 0 || index.scanCalls != 0 {
		t.Fatal("cold badge created or scanned sources")
	}
	index.release()
	if _, err := LoadSessionActivityJobs(t.Context(), stateDir, id, appwire.SessionActivityListParams{Ref: params.Ref}); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	writeActivityJobLogFast(t, stateDir, id, 3)
	index.revision.Add(1)
	for range 3 {
		summary, err := LoadSessionActivitySummary(t.Context(), stateDir, id, params)
		if err != nil || summary.Jobs.Known || summaryRefreshPending(t, summary) {
			t.Fatalf("replacement summary=%+v error=%v", summary, err)
		}
	}
	if index.scanCalls != 1 || len(index.Jobs) != 0 {
		t.Fatal("replacement badge reconstructed cold authority")
	}
}

func TestSessionActivityWarmCountsEstablishedEmptyCatchesFirstJournal(t *testing.T) {
	stateDir := t.TempDir()
	id := "warmempty"
	savePastActivityMeta(t, stateDir, id, "Root")
	params := appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", id)}
	if _, err := LoadSessionActivityJobs(t.Context(), stateDir, id, appwire.SessionActivityListParams{Ref: params.Ref}); err != nil {
		t.Fatal(err)
	}
	index, err := acquireSessionActivityIndex(t.Context(), stateDir+"\x00"+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	index.release()
	writeActivityJobLogFast(t, stateDir, id, 2)
	index.revision.Add(1)
	summary, err := LoadSessionActivitySummary(t.Context(), stateDir, id, params)
	if err != nil || !summary.Jobs.Known || summary.Jobs.Total != 2 || summaryRefreshPending(t, summary) {
		t.Fatalf("first journal summary=%+v error=%v", summary, err)
	}
}

func TestSessionActivityWarmCountsDoNotAdvancePartialColdSource(t *testing.T) {
	stateDir := t.TempDir()
	id := "warmpartialcold"
	savePastActivityMeta(t, stateDir, id, "Root")
	writeActivityJobLogFast(t, stateDir, id, activityquery.MaxWorkUnits+1)
	params := appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", id)}
	page, err := LoadSessionActivityJobs(t.Context(), stateDir, id, appwire.SessionActivityListParams{Ref: params.Ref})
	if err != nil || page.Page.Complete {
		t.Fatalf("partial cold=%+v error=%v", page, err)
	}
	index, err := acquireSessionActivityIndex(t.Context(), stateDir+"\x00"+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	index.release()
	offset, scans := index.Jobs[id].Cursor.Journal.Offset, index.scanCalls
	index.revision.Add(1)
	for range 3 {
		summary, err := LoadSessionActivitySummary(t.Context(), stateDir, id, params)
		if err != nil || summary.Jobs.Known || summaryRefreshPending(t, summary) {
			t.Fatalf("partial cold summary=%+v error=%v", summary, err)
		}
	}
	if index.Jobs[id].Cursor.Journal.Offset != offset || index.scanCalls != scans {
		t.Fatal("badge continued unestablished reconstruction")
	}
}

func TestSessionActivityWarmCountsMissingAndShrunkenSourcesBecomeCold(t *testing.T) {
	for _, mutation := range []string{"missing", "shrunken"} {
		t.Run(mutation, func(t *testing.T) {
			stateDir := t.TempDir()
			id := "warmincarnation"
			savePastActivityMeta(t, stateDir, id, "Root")
			path := writeActivityJobLogFast(t, stateDir, id, 2)
			params := appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", id)}
			if _, err := LoadSessionActivityJobs(t.Context(), stateDir, id, appwire.SessionActivityListParams{Ref: params.Ref}); err != nil {
				t.Fatal(err)
			}
			index, err := acquireSessionActivityIndex(t.Context(), stateDir+"\x00"+id, nil)
			if err != nil {
				t.Fatal(err)
			}
			index.release()
			if mutation == "missing" {
				err = os.Remove(path)
			} else {
				err = os.Truncate(path, 0)
			}
			if err != nil {
				t.Fatal(err)
			}
			index.revision.Add(1)
			for range 2 {
				summary, err := LoadSessionActivitySummary(t.Context(), stateDir, id, params)
				if err != nil || summary.Jobs.Known || summaryRefreshPending(t, summary) {
					t.Fatalf("retired source=%+v error=%v", summary, err)
				}
			}
			if len(index.Jobs) != 0 || index.scanCalls != 1 {
				t.Fatal("lost source evidence allowed cold reconstruction")
			}
		})
	}
}

func TestSessionActivityWarmCountsUnavailableSourceRetriesWithoutLosingCursor(t *testing.T) {
	stateDir := t.TempDir()
	id := "warmunavailable"
	savePastActivityMeta(t, stateDir, id, "Root")
	path := writeActivityJobLogFast(t, stateDir, id, 1)
	params := appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", id)}
	if _, err := LoadSessionActivityJobs(t.Context(), stateDir, id, appwire.SessionActivityListParams{Ref: params.Ref}); err != nil {
		t.Fatal(err)
	}
	index, err := acquireSessionActivityIndex(t.Context(), stateDir+"\x00"+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	index.release()
	offset := index.Jobs[id].Cursor.Journal.Offset
	if err := os.Rename(path, path+".held"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	index.revision.Add(1)
	_, err = LoadSessionActivitySummary(t.Context(), stateDir, id, params)
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("warm failure lost typed error: %v", err)
	}
	data, ok := appwire.ErrorDataOf(wire.Data)
	if !ok || data.RetryDisposition != appwire.RetryDispositionAutomatic {
		t.Fatalf("warm retry disposition=%+v", wire)
	}
	if index.Jobs[id].Cursor.Journal.Offset != offset {
		t.Fatal("failed warm read lost accepted cursor")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".held", path); err != nil {
		t.Fatal(err)
	}
	summary, err := LoadSessionActivitySummary(t.Context(), stateDir, id, params)
	if err != nil || !summary.Jobs.Known || summary.Jobs.Total != 1 || summaryRefreshPending(t, summary) {
		t.Fatalf("recovered=%+v error=%v", summary, err)
	}
}

// The callback runs at a fold boundary, without concurrent fixture mutation.
type sessionActivityInvalidateDuringFold struct {
	context.Context
	source     *activityquery.JobIndex
	invalidate func()
	fired      bool
}

func (ctx *sessionActivityInvalidateDuringFold) Err() error {
	if !ctx.fired && ctx.source.Jobs["second"] != nil && ctx.source.Jobs["third"] == nil {
		ctx.fired = true
		ctx.invalidate()
	}
	return ctx.Context.Err()
}

func TestSessionActivityWarmCountsInvalidationDuringFoldRetainsDemand(t *testing.T) {
	stateDir := t.TempDir()
	id := "warminvalidation"
	savePastActivityMeta(t, stateDir, id, "Root")
	path := writeActivityJobLogFast(t, stateDir, id, 1)
	params := appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", id)}
	if _, err := LoadSessionActivityJobs(t.Context(), stateDir, id, appwire.SessionActivityListParams{Ref: params.Ref}); err != nil {
		t.Fatal(err)
	}
	index, err := acquireSessionActivityIndex(t.Context(), stateDir+"\x00"+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	index.release()
	store, err := jobstore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	at := time.Unix(100, 0).UTC()
	appendJob := func(id string) {
		t.Helper()
		if err := store.Append(jobstore.Event{Kind: jobstore.EventJobStarted, JobID: id, Type: jobstore.JobShell, Background: true, OwnerSessionID: "warminvalidation", TS: at, StartedAt: &at}); err != nil {
			t.Fatal(err)
		}
	}
	appendJob("second")
	appendJob("third")
	index.revision.Add(1)
	ctx := &sessionActivityInvalidateDuringFold{Context: t.Context(), source: index.Jobs[id], invalidate: func() { appendJob("fourth"); index.revision.Add(1) }}
	summary, err := LoadSessionActivitySummary(ctx, stateDir, id, params)
	if err != nil || !ctx.fired || summary.Jobs.Known || !summaryRefreshPending(t, summary) {
		t.Fatalf("raced summary=%+v fired=%v error=%v", summary, ctx.fired, err)
	}
	summary, err = LoadSessionActivitySummary(t.Context(), stateDir, id, params)
	if err != nil || !summary.Jobs.Known || summary.Jobs.Total != 4 || summaryRefreshPending(t, summary) {
		t.Fatalf("recovered summary=%+v error=%v", summary, err)
	}
}

func TestSessionActivityWarmCountsUnavailableDescendantPreservesRootJobs(t *testing.T) {
	for _, failure := range []string{"io", "corrupt"} {
		t.Run(failure, func(t *testing.T) {
			s := newActivitySession(t, "no-AGENTS.md")
			child, store := newSessionActivityChildJournal(t, s, "dlg_unavailable", time.Unix(100, 0).UTC())
			writeActivityJobLogFast(t, s.stateDir, s.ID(), 1)
			params := appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", s.ID())}
			if _, err := s.ListActivityWatches(t.Context(), appwire.SessionActivityListParams{Ref: params.Ref}); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(jobsDir(s.stateDir, child), "jobs.jsonl")
			intact, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if failure == "io" {
				if err := os.Rename(path, path+".held"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, append(intact, []byte("{invalid}\n")...), 0o600); err != nil {
				t.Fatal(err)
			}
			s.emitSessionActivityChanged(child, appwire.SessionActivityResourceJobs)
			summary, err := s.ActivitySummary(t.Context(), params)
			if err != nil || !summary.Jobs.Known || summary.Jobs.Total != 1 || summary.Watches.Known || len(summary.Issues) != 1 || summary.Issues[0].Ref != bucketref.RefFor("", child) {
				t.Fatalf("partial summary=%+v error=%v", summary, err)
			}
			if failure == "io" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(path+".held", path); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, intact, 0o600); err != nil {
				t.Fatal(err)
			}
			// A newly appended receiver watch must be folded even though this child
			// had no receiver watches before its journal became unavailable.
			if err := store.Append(jobstore.Event{Kind: jobstore.EventWatchRegistered, WatchID: "new-root-watch", TS: time.Unix(101, 0).UTC(), Watch: &jobstore.WatchEvent{Generation: "g", OwnerSessionID: child, VisibleSessionID: child, Target: "timer", ConfigHash: "hash", Config: &jobstore.WatchConfigSnapshot{Target: "timer", ReceiverSessionID: s.ID()}}}); err != nil {
				t.Fatal(err)
			}
			s.emitSessionActivityChanged(child, appwire.SessionActivityResourceWatches)
			summary, err = s.ActivitySummary(t.Context(), params)
			if err != nil || !summary.Jobs.Known || summary.Watches.Total != 1 || len(summary.Issues) != 0 {
				t.Fatalf("recovered summary=%+v error=%v", summary, err)
			}
		})
	}
}

func TestSessionActivityWarmCountsInvalidationIncludesInitiallyCurrentOwner(t *testing.T) {
	s := newActivitySession(t, "no-AGENTS.md")
	at := time.Unix(100, 0).UTC()
	child, store := newSessionActivityChildJournal(t, s, "dlg_invalidation", at)
	writeActivityJobLogFast(t, s.stateDir, s.ID(), 1)
	params := appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", s.ID())}
	if _, err := s.ListActivityWatches(t.Context(), appwire.SessionActivityListParams{Ref: params.Ref}); err != nil {
		t.Fatal(err)
	}
	appendJob := func(id string) {
		t.Helper()
		if err := store.Append(jobstore.Event{Kind: jobstore.EventJobStarted, JobID: id, Type: jobstore.JobShell, Background: true, OwnerSessionID: child, TS: at, StartedAt: &at}); err != nil {
			t.Fatal(err)
		}
	}
	appendJob("second")
	appendJob("third")
	s.emitSessionActivityChanged(child, appwire.SessionActivityResourceJobs)
	// Establish the root at the new revision while the child still needs folding.
	if _, err := s.ListActivityJobs(t.Context(), appwire.SessionActivityListParams{Ref: params.Ref}); err != nil {
		t.Fatal(err)
	}
	index, err := acquireSessionActivityIndex(t.Context(), s.stateDir+"\x00"+s.ID(), s.delegateController)
	if err != nil {
		t.Fatal(err)
	}
	index.release()
	ctx := &sessionActivityInvalidateDuringFold{Context: t.Context(), source: index.Jobs[child], invalidate: func() { appendJob("fourth"); s.emitSessionActivityChanged(child, appwire.SessionActivityResourceJobs) }}
	summary, err := s.ActivitySummary(ctx, params)
	if err != nil || !ctx.fired || summary.Jobs.Known || !summary.RefreshPending {
		t.Fatalf("initially current owner summary=%+v fired=%v error=%v", summary, ctx.fired, err)
	}
	summary, err = s.ActivitySummary(t.Context(), params)
	if err != nil || !summary.Jobs.Known || summary.Jobs.Total != 1 || summary.RefreshPending {
		t.Fatalf("recovered summary=%+v error=%v", summary, err)
	}
}

func establishedUnavailableSummarySources(t *testing.T, count int, padding string) (*Session, []string) {
	t.Helper()
	s := newActivitySession(t, "no-AGENTS.md")
	owners := make([]string, 0, count)
	for i := range count {
		id := fmt.Sprintf("dlg_%04d_%s", i, padding)
		descriptor := stableToolDescriptor(s, id, "")
		s.delegateController.mu.Lock()
		_, err := s.delegateController.appendLocked(delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: id, TS: time.Unix(100, 0).UTC(), Created: &delegatestore.DelegateCreated{Descriptor: descriptor}})
		s.delegateController.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		owners = append(owners, descriptor.ChildSessionID)
	}
	writeActivityJobLogFast(t, s.stateDir, s.ID(), 1)
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID())}
	if page, err := s.ListActivityWatches(t.Context(), params); err != nil || !page.Page.Complete {
		t.Fatalf("establish sources: complete=%v error=%v", page.Page.Complete, err)
	}
	for _, owner := range owners {
		if err := os.MkdirAll(filepath.Join(jobsDir(s.stateDir, owner), "jobs.jsonl"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	s.emitSessionActivityChanged(s.ID(), appwire.SessionActivityResourceJobs)
	// A healthy requested-owner read remains authoritative while physical
	// descendant sources await the summary's bounded recovery pass.
	if page, err := s.ListActivityJobs(t.Context(), params); err != nil || !page.Page.Complete {
		t.Fatalf("healthy owner: complete=%v error=%v", page.Page.Complete, err)
	}
	return s, owners
}

func TestSessionActivityWarmSummaryIssuesRespectResponseBudget(t *testing.T) {
	t.Parallel()
	s, owners := establishedUnavailableSummarySources(t, activityquery.MaxWorkUnits, strings.Repeat("x", 110))
	params := appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", s.ID())}
	seen := make(map[string]bool)
	for attempt := range 2 {
		summary, err := s.ActivitySummary(t.Context(), params)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(summary)
		if err != nil {
			t.Fatal(err)
		}
		if len(encoded) > activityquery.PageBytes {
			t.Fatalf("summary encoded %d bytes, budget %d", len(encoded), activityquery.PageBytes)
		}
		if !summary.Jobs.Known || summary.Jobs.Total != 1 || summary.Watches.Known || !summary.RefreshPending || len(summary.Issues) == 0 || len(summary.Issues) >= len(owners) {
			t.Fatalf("bounded summary lost healthy authority or pending work: jobs=%+v watches=%+v pending=%v issues=%d", summary.Jobs, summary.Watches, summary.RefreshPending, len(summary.Issues))
		}
		for _, issue := range summary.Issues {
			if issue.Code != "unavailable" {
				t.Fatal(issue)
			}
			seen[issue.Ref] = true
		}
		if attempt == 1 && len(seen) != len(owners) {
			t.Fatalf("round-robin recovery visited %d of %d sources", len(seen), len(owners))
		}
	}
}

func TestSessionActivityWarmSummaryFailedAttemptsConsumeWorkBudget(t *testing.T) {
	t.Parallel()
	s, owners := establishedUnavailableSummarySources(t, 6, "")
	seen := make(map[string]bool)
	for range 2 {
		read, err := s.activityRead(t.Context(), appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", s.ID())})
		if err != nil {
			t.Fatal(err)
		}
		read.deps.Budget = 3
		summary, err := read.deps.Summary(t.Context())
		read.index.release()
		if err != nil {
			t.Fatal(err)
		}
		for _, issue := range summary.Issues {
			seen[issue.Ref] = true
		}
		if len(summary.Issues) != 3 || !summary.RefreshPending || read.deps.Budget != 0 {
			t.Fatalf("failed attempts bypassed work budget: issues=%d owners=%d pending=%v budget=%d", len(summary.Issues), len(owners), summary.RefreshPending, read.deps.Budget)
		}
	}
	if len(seen) != len(owners) {
		t.Fatalf("work-limited passes visited %d of %d", len(seen), len(owners))
	}
}

func TestSessionActivityWarmSummaryRejectsUnrepresentableEnvelope(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	read, err := s.activityRead(t.Context(), appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", s.ID())})
	if err != nil {
		t.Fatal(err)
	}
	defer read.index.release()
	// The context alone fits its boundary, but leaves no room for summary
	// counters and metadata. The response must retain a typed failure.
	read.deps.Context.Ref = strings.Repeat("x", activityquery.PageBytes-2300)
	encoded, err := json.Marshal(read.deps.Context)
	if err != nil || len(encoded) > activityquery.PageBytes-2048 {
		t.Fatalf("context does not fit its own boundary: bytes=%d error=%v", len(encoded), err)
	}
	_, err = read.deps.Summary(t.Context())
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.CodeUnavailable {
		t.Fatalf("unrepresentable summary envelope: %v", err)
	}
}

// A saved session's journal grows in the process that runs the session, so no
// invalidation reaches the reader that indexed it before.
func TestSessionActivityWarmCountsOfSavedSessionFollowItsJournal(t *testing.T) {
	t.Parallel()
	for _, existing := range []int{0, 1} {
		t.Run(fmt.Sprintf("%d jobs before", existing), func(t *testing.T) {
			t.Parallel()
			stateDir, sessionID := t.TempDir(), "savedcountsroot"
			savePastActivityMeta(t, stateDir, sessionID, "Saved counts")
			at := time.Unix(100, 0).UTC()
			run := func(n int) {
				t.Helper()
				dir := jobsDir(stateDir, sessionID)
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				store, err := jobstore.Open(filepath.Join(dir, "jobs.jsonl"))
				if err != nil {
					t.Fatal(err)
				}
				jobID, watchID := fmt.Sprintf("job_%d", n), fmt.Sprintf("watch_%d", n)
				for _, event := range []jobstore.Event{
					{Kind: jobstore.EventJobStarted, JobID: jobID, Type: jobstore.JobShell, Background: true, OwnerSessionID: sessionID, TS: at, StartedAt: &at},
					{Kind: jobstore.EventJobFinished, JobID: jobID, Status: jobstore.StatusCompleted, TerminalGen: "done", TS: at},
					{Kind: jobstore.EventWatchRegistered, WatchID: watchID, TS: at, Watch: &jobstore.WatchEvent{
						Generation: "g", OwnerSessionID: sessionID, VisibleSessionID: sessionID, Target: "timer", ConfigHash: "hash",
						Config: &jobstore.WatchConfigSnapshot{Target: "timer", ReceiverSessionID: sessionID},
					}},
					{Kind: jobstore.EventWatchCleared, WatchID: watchID, TS: at, Watch: &jobstore.WatchEvent{Generation: "g", EndReason: "cleared"}},
				} {
					if err := store.Append(event); err != nil {
						t.Fatal(err)
					}
				}
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
			}
			for n := range existing {
				run(n)
			}
			ref := bucketref.RefFor("", sessionID)
			if page, err := LoadSessionActivityJobs(t.Context(), stateDir, sessionID, appwire.SessionActivityListParams{Ref: ref}); err != nil || !page.Page.Complete {
				t.Fatalf("establish the saved source: complete=%v error=%v", page.Page.Complete, err)
			}
			counts := func(want int) {
				t.Helper()
				summary, err := LoadSessionActivitySummary(t.Context(), stateDir, sessionID, appwire.SessionActivityReadParams{Ref: ref})
				if err != nil {
					t.Fatal(err)
				}
				expected := appwire.SessionActivityCounts{Known: true, Total: want, Completed: want}
				if summary.Jobs != expected || summary.Watches != expected || summaryRefreshPending(t, summary) {
					t.Fatalf("jobs=%+v watches=%+v pending=%v, want %+v", summary.Jobs, summary.Watches, summaryRefreshPending(t, summary), expected)
				}
			}
			counts(existing)
			run(existing)
			counts(existing + 1)
		})
	}
}

// A descendant admitted after its parent's source was established has recorded
// every job since then, so an open client's summary alone counts them, at any
// depth and however many summaries the new branch went without.
func TestSessionActivityWarmCountsIncludeNewDescendants(t *testing.T) {
	t.Parallel()
	s := newActivitySession(t, "no-AGENTS.md")
	at := time.Unix(100, 0).UTC()
	writeActivityJobLogFast(t, s.stateDir, s.ID(), 1)
	subtree := appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", s.ID()), Scope: appwire.SessionActivityScopeSubtree}
	if page, err := s.ListActivityJobs(t.Context(), appwire.SessionActivityListParams{Ref: subtree.Ref, Scope: subtree.Scope}); err != nil || !page.Page.Complete {
		t.Fatalf("establish: %+v error=%v", page, err)
	}
	start := func(store *jobstore.Store, owner, id string) {
		t.Helper()
		if err := store.Append(jobstore.Event{Kind: jobstore.EventJobStarted, JobID: id, Type: jobstore.JobShell, Background: true, OwnerSessionID: owner, TS: at, StartedAt: &at}); err != nil {
			t.Fatal(err)
		}
	}
	requireTotal := func(want int) {
		t.Helper()
		summary, err := s.ActivitySummary(t.Context(), subtree)
		if err != nil || !summary.Jobs.Known || summary.Jobs.Total != want || !summary.Watches.Known || summaryRefreshPending(t, summary) {
			t.Fatalf("summary=%+v error=%v, want %d known jobs", summary, err, want)
		}
	}

	child, childStore := newSessionActivityChildJournal(t, s, "dlg_new", at)
	grandchild, grandchildStore := newSessionActivityNestedJournal(t, s, "dlg_new_nested", "dlg_new", at)
	start(childStore, child, "child-shell")
	start(grandchildStore, grandchild, "grandchild-shell")
	s.emitSessionActivityChanged(s.ID(), appwire.SessionActivityResourceDelegates)
	requireTotal(3)

	late, lateStore := newSessionActivityNestedJournal(t, s, "dlg_late_nested", "dlg_new", at)
	start(lateStore, late, "late-shell")
	s.emitSessionActivityChanged(child, appwire.SessionActivityResourceDelegates)
	requireTotal(4)
	start(lateStore, late, "later-shell")
	s.emitSessionActivityChanged(late, appwire.SessionActivityResourceJobs)
	requireTotal(5)
}

// Opening a new descendant's own list opens its source later than the branch
// below it was admitted. The branch is still newer than the source above both.
func TestSessionActivityWarmCountsIncludeBranchBelowOpenedDescendant(t *testing.T) {
	t.Parallel()
	s := newActivitySession(t, "no-AGENTS.md")
	at := time.Unix(100, 0).UTC()
	establish := func(sessionID string) {
		t.Helper()
		if page, err := s.ListActivityJobs(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", sessionID)}); err != nil || !page.Page.Complete {
			t.Fatalf("establish %s: %+v error=%v", sessionID, page, err)
		}
	}
	establish(s.ID())
	child, _ := newSessionActivityChildJournal(t, s, "dlg_opened", at)
	grandchild, store := newSessionActivityNestedJournal(t, s, "dlg_below", "dlg_opened", at)
	if err := store.Append(jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "below-shell", Type: jobstore.JobShell, Background: true, OwnerSessionID: grandchild, TS: at, StartedAt: &at}); err != nil {
		t.Fatal(err)
	}
	establish(child)
	summary, err := s.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", s.ID()), Scope: appwire.SessionActivityScopeSubtree})
	if err != nil || !summary.Jobs.Known || summary.Jobs.Total != 1 || !summary.Watches.Known || summaryRefreshPending(t, summary) {
		t.Fatalf("summary=%+v error=%v, want one known job", summary, err)
	}
}

// A new descendant's journal that outgrows one summary's budget is folded over
// several, and each unfinished one asks for the next.
func TestSessionActivityWarmCountsFoldNewDescendantInBoundedSteps(t *testing.T) {
	t.Parallel()
	s := newActivitySession(t, "no-AGENTS.md")
	at := time.Unix(100, 0).UTC()
	subtree := appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", s.ID()), Scope: appwire.SessionActivityScopeSubtree}
	if _, err := s.ListActivityJobs(t.Context(), appwire.SessionActivityListParams{Ref: subtree.Ref, Scope: subtree.Scope}); err != nil {
		t.Fatal(err)
	}
	child, store := newSessionActivityChildJournal(t, s, "dlg_new", at)
	batch := make([]jobstore.Event, activityquery.MaxWorkUnits+1)
	for i := range batch {
		batch[i] = jobstore.Event{Kind: jobstore.EventJobStarted, JobID: fmt.Sprintf("shell_%d", i), Type: jobstore.JobShell, Background: true, OwnerSessionID: child, TS: at, StartedAt: &at}
	}
	if err := store.AppendBatch(batch); err != nil {
		t.Fatal(err)
	}
	s.emitSessionActivityChanged(child, appwire.SessionActivityResourceJobs)
	first, err := s.ActivitySummary(t.Context(), subtree)
	if err != nil || first.Jobs.Known || !summaryRefreshPending(t, first) {
		t.Fatalf("first summary known=%v pending=%v error=%v, want a pending continuation", first.Jobs.Known, summaryRefreshPending(t, first), err)
	}
	second, err := s.ActivitySummary(t.Context(), subtree)
	if err != nil || !second.Jobs.Known || second.Jobs.Total != len(batch) || summaryRefreshPending(t, second) {
		t.Fatalf("second summary=%+v error=%v", second.Jobs, err)
	}
}

// Establishing the root alone never makes descendants that predate it warm: a
// badge does not read their journals.
func TestSessionActivityWarmCountsLeaveEarlierDescendantsCold(t *testing.T) {
	t.Parallel()
	s := newActivitySession(t, "no-AGENTS.md")
	at := time.Unix(100, 0).UTC()
	old, _ := newSessionActivityChildJournal(t, s, "dlg_old", at)
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID())}
	if page, err := s.ListActivityJobs(t.Context(), params); err != nil || !page.Page.Complete {
		t.Fatalf("establish root: %+v error=%v", page, err)
	}
	nested, _ := newSessionActivityNestedJournal(t, s, "dlg_under_old", "dlg_old", at)
	s.emitSessionActivityChanged(s.ID(), appwire.SessionActivityResourceDelegates)
	summary, err := s.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: params.Ref, Scope: appwire.SessionActivityScopeSubtree})
	if err != nil || summary.Jobs.Known || summaryRefreshPending(t, summary) {
		t.Fatalf("summary=%+v error=%v, want unknown without demand", summary, err)
	}
	index, err := acquireSessionActivityIndex(t.Context(), s.stateDir+"\x00"+s.ID(), s.delegateController)
	if err != nil {
		t.Fatal(err)
	}
	defer index.release()
	if index.Jobs[old] != nil || index.Jobs[nested] != nil {
		t.Fatal("badge read a descendant whose branch was never established")
	}
}

// Admitting a real delegate tells the open client to read a summary, and that
// summary already states the tree's job count.
func TestSessionActivityDelegateAdmissionNoticeCarriesKnownJobCount(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	s := newSession(t, withDir(workspace), withConfig(SessionConfig{StateDir: t.TempDir(), MaxSubagentDepth: 1, ForceRealIO: true, testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, sandboxProber: bwrapCapableProber(workspace), disableDelegateIdleRelease: true}}), withSteps(
		func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
	))
	subtree := appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", s.ID()), Scope: appwire.SessionActivityScopeSubtree}
	if page, err := s.ListActivityJobs(t.Context(), appwire.SessionActivityListParams{Ref: subtree.Ref, Scope: subtree.Scope}); err != nil || !page.Page.Complete {
		t.Fatalf("establish: %+v error=%v", page, err)
	}
	if created := s.createDelegate(t.Context(), delegateArgs{Task: "settle at once"}); created.Err != nil {
		t.Fatal(created.Err)
	}
	requireSessionActivityInvalidation(t, s.Events(), s.ID(), s.ID(), appwire.SessionActivityResourceDelegates)
	// The delegate runs on, and each of its own notices can overtake a read,
	// which then asks for the next. The client reads until one does not.
	var summary appwire.SessionActivitySummary
	testwait.Until(t, "a summary that no notice overtakes", func() bool {
		var err error
		if summary, err = s.ActivitySummary(t.Context(), subtree); err != nil {
			t.Fatal(err)
		}
		return !summaryRefreshPending(t, summary)
	})
	if summary.Delegates.Total != 1 || !summary.Jobs.Known || summary.Jobs.Total != 0 {
		t.Fatalf("summary after admission=%+v", summary)
	}
}

func TestSessionActivityToolsOnlyRootObservesLiveWatch(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{
		StateDir:  t.TempDir(),
		ToolsOnly: true,
		testOnly:  testConfig{skipGitSnapshot: true, minimalSystemPrompt: true},
	}))
	if s.delegateController != nil {
		t.Fatal("ToolsOnly session unexpectedly created a delegateController")
	}
	jm, err := sessionJobManager(s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jm.configureWatch(watch.Request{
		Source:       "self",
		Target:       watch.Caller,
		AfterSeconds: 600,
		Note:         "live acp watch",
	}); err != nil {
		t.Fatal(err)
	}
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID())}
	watches, err := s.ListActivityWatches(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	if len(watches.Watches) != 1 || watches.Watches[0].State != appwire.SessionWatchStateArmed || !watches.Watches[0].Watch.Active {
		t.Fatalf("ToolsOnly live watch = %+v, want armed and active", watches.Watches)
	}
	summary, err := s.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: params.Ref})
	if err != nil {
		t.Fatal(err)
	}
	if !summary.Watches.Known || summary.Watches.Active != 1 {
		t.Fatalf("ToolsOnly summary watches = %+v, want Known=true Active=1", summary.Watches)
	}
}
