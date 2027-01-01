package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/appwire"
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
	finish := delegateRunFinishedEvent(delegateLease{delegateID: "dlg_exhausted", generation: 1}, delegatestore.OutcomeExhausted, delegatestore.DispositionTerminalError, "turn_budget_exhausted", at, delegateDeliveryID("dlg_exhausted", 1), &delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Message: json.RawMessage(`"exhausted"`)})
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
