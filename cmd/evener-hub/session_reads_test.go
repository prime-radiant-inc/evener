package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
)

// A source records the arguments actually passed to existing source owners.
// Only external source answers are synthetic; sessionOperations is always real.
type managerReadSource struct {
	*scriptedAppSource
	tasks                []appwire.Task
	pages                map[string]appwire.ThreadTurnsListResponse
	overlay              []appwire.OverlayItem
	turnCalls            []appwire.ThreadTurnsListParams
	output               map[string]string
	outputCalls          []appwire.JobsOutputParams
	jobs                 map[string]appwire.JobActivityJob
	models               appwire.ModelListResponse
	modelCalls           []appwire.ModelListParams
	unavailable          bool
	partial              bool
	empty                bool
	activityCalls        []appwire.SessionActivityRequest
	activityNextCursor   string
	badOutputFloor       bool
	instanceReads        int
	changeInstanceOnRead int
}

type windowReadCapableManagerSource struct {
	*managerReadSource
}

func (*windowReadCapableManagerSource) CachedThreadCapabilities(string, string) (appwire.ThreadCapabilities, bool) {
	return appwire.ThreadCapabilities{WindowRead: true}, true
}

func (s *managerReadSource) ThreadActivityRead(_ context.Context, p appwire.SessionActivityReadParams) (appwire.SessionActivitySummary, error) {
	s.activityCalls = append(s.activityCalls, appwire.SessionActivityRequest{Ref: p.Ref, Scope: p.Scope, Resource: appwire.SessionActivityResourceSummary})
	if s.partial {
		return appwire.SessionActivitySummary{Context: appwire.SessionActivityContext{Ref: p.Ref, SessionID: s.thread.SessionID, Availability: "retained"}, Issues: []appwire.SessionActivityIssue{{Ref: p.Ref, Code: "source_unavailable"}}, RefreshPending: true, Jobs: appwire.SessionActivityCounts{Known: false}}, nil
	}
	return appwire.SessionActivitySummary{Context: appwire.SessionActivityContext{Ref: p.Ref, SessionID: s.thread.SessionID, RootRef: "local:manager", ParentRef: "local:manager", AncestryKnown: true, Availability: "live"}, Jobs: appwire.SessionActivityCounts{Known: true, Total: 1}}, nil
}
func (s *managerReadSource) ThreadJobsList(_ context.Context, p appwire.SessionActivityListParams) (appwire.SessionJobsResponse, error) {
	s.activityCalls = append(s.activityCalls, appwire.SessionActivityRequest{Ref: p.Ref, Scope: p.Scope, Cursor: p.Cursor, Limit: p.Limit, Resource: appwire.SessionActivityResourceJobs})
	page := appwire.SessionActivityPage{Complete: true}
	if p.Cursor == "" && s.activityNextCursor != "" {
		page.Complete, page.NextCursor = false, s.activityNextCursor
	}
	return appwire.SessionJobsResponse{Context: appwire.SessionActivityContext{Ref: p.Ref, SessionID: s.thread.SessionID, RootRef: "local:manager", ParentRef: "local:manager", AncestryKnown: true, Availability: "live"}, Page: page, Jobs: []appwire.JobActivityJob{{JobID: "child-job", OwnerRef: p.Ref, OwnerSessionID: s.thread.SessionID}}}, nil
}

func (s *managerReadSource) ReadThread(ctx context.Context, p appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	s.instanceReads++
	if s.changeInstanceOnRead > 0 && s.instanceReads == s.changeInstanceOnRead {
		s.thread.Evener.InstanceID = "replacement-instance"
	}
	read, err := s.scriptedAppSource.ReadThread(ctx, p)
	if p.IncludeTurns && s.pages != nil {
		read.Thread.Turns = s.pages[""].Data
		read.LatestExecutionTurnID = s.pages[""].LatestExecutionTurnID
		read.Overlay = s.overlay
		read.OlderCursor = s.pages[""].NextCursor
	}
	return read, err
}

func (s *managerReadSource) ItemCandidatesFromRead(_ context.Context, _ appwire.ThreadReadParams, response appwire.ThreadReadResponse) (appsource.ItemCandidateResult, error) {
	candidates, err := appitempaging.CandidatesFromTurns(response.Thread.Turns)
	if err != nil {
		return appsource.ItemCandidateResult{}, err
	}
	return appsource.ItemCandidateResult{Candidates: appitempaging.TranscriptItemWindow{Candidates: candidates, OlderCursor: response.OlderCursor}, Identity: appitempaging.CursorIdentity{ThreadRef: s.thread.Evener.Ref, Incarnation: "fixture", ProjectionVersion: 1}, Exhausted: response.OlderCursor == ""}, nil
}

func (s *managerReadSource) ListItemCandidates(_ context.Context, p appwire.ThreadTurnsListParams) (appsource.ItemCandidateResult, error) {
	s.turnCalls = append(s.turnCalls, p)
	if s.unavailable {
		return appsource.ItemCandidateResult{}, appwire.SessionUnavailable("source offline")
	}
	identity := appitempaging.CursorIdentity{ThreadRef: s.thread.Evener.Ref, Incarnation: "fixture", ProjectionVersion: 1}
	page, ok := s.pages[p.Cursor]
	if !ok {
		// A cursor past the scripted window reads as the legacy zero page did.
		return appsource.ItemCandidateResult{Identity: identity, Exhausted: true}, nil
	}
	candidates, err := appitempaging.CandidatesFromTurns(page.Data)
	if err != nil {
		return appsource.ItemCandidateResult{}, err
	}
	return appsource.ItemCandidateResult{Candidates: appitempaging.TranscriptItemWindow{Candidates: candidates, OlderCursor: page.NextCursor}, Identity: identity, Exhausted: page.NextCursor == ""}, nil
}

func (s *managerReadSource) ReadItemCandidates(ctx context.Context, p appwire.ThreadReadParams) (appsource.ItemCandidateResult, error) {
	read, err := s.ReadThread(ctx, p)
	if err != nil {
		return appsource.ItemCandidateResult{}, err
	}
	return s.ItemCandidatesFromRead(ctx, p, read)
}

func (s *managerReadSource) ListThreads(_ context.Context, _ appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
	if s.unavailable {
		return appwire.ThreadListResponse{}, appwire.SessionUnavailable("source offline")
	}
	if s.empty {
		return appwire.ThreadListResponse{Data: []appwire.Thread{}}, nil
	}
	return appwire.ThreadListResponse{Data: []appwire.Thread{s.thread}}, nil
}
func (s *managerReadSource) ListTasks(_ context.Context, _ appwire.TaskListParams) (appwire.TaskListResponse, error) {
	if s.unavailable {
		return appwire.TaskListResponse{}, appwire.SessionUnavailable("source offline")
	}
	return appwire.TaskListResponse{Data: s.tasks}, nil
}
func (s *managerReadSource) ListTurns(_ context.Context, p appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
	s.turnCalls = append(s.turnCalls, p)
	if s.unavailable {
		return appwire.ThreadTurnsListResponse{}, appwire.SessionUnavailable("source offline")
	}
	return s.pages[p.Cursor], nil
}
func (s *managerReadSource) JobOutput(_ context.Context, p appwire.JobsOutputParams) (appwire.JobsOutputResponse, error) {
	if p.BeforeBytes != nil {
		v := *p.BeforeBytes
		p.BeforeBytes = &v
	}
	s.outputCalls = append(s.outputCalls, p)
	text, ok := s.output[p.JobID]
	if !ok {
		return appwire.JobsOutputResponse{}, appwire.InvalidParams("job not found")
	}
	end := int64(len(text))
	if p.BeforeBytes != nil {
		end = min(end, *p.BeforeBytes)
	}
	start := max(int64(0), end-p.MaxBytes)
	if p.MaxBytes == 0 {
		start = max(int64(0), end-4096)
	}
	floor := int64(0)
	if s.badOutputFloor {
		floor = start + 1
	}
	return appwire.JobsOutputResponse{Data: appwire.JobOutputPage{OffsetBytes: start, BytesReturned: end - start, TotalBytes: int64(len(text)), RetainedStartBytes: floor, Encoding: "utf8", Data: text[start:end]}}, nil
}
func (s *managerReadSource) JobGet(_ context.Context, p appwire.JobsGetParams) (appwire.JobsGetResponse, error) {
	job, ok := s.jobs[p.JobID]
	if !ok {
		return appwire.JobsGetResponse{}, appwire.InvalidParams("job not found")
	}
	return appwire.JobsGetResponse{Data: job}, nil
}
func (s *managerReadSource) ListModels(_ context.Context, p appwire.ModelListParams) (appwire.ModelListResponse, error) {
	s.modelCalls = append(s.modelCalls, p)
	return s.models, nil
}

func managerReadFixture(t *testing.T) (*sessionOperations, *managerReadSource, *managerReadSource, appwire.ManagerView) {
	t.Helper()
	const manager = "local:manager"
	first := &managerReadSource{scriptedAppSource: &scriptedAppSource{id: "local", thread: appwire.Thread{ID: "shared", SessionID: "shared", Source: "local", Evener: appwire.EvenerThread{Ref: "local:shared", InstanceID: "instance-local"}}}}
	second := &managerReadSource{scriptedAppSource: &scriptedAppSource{id: "remote", thread: appwire.Thread{ID: "shared", SessionID: "shared", Source: "remote", Evener: appwire.EvenerThread{Ref: "remote:shared", InstanceID: "instance-remote"}}}}
	sources := appsource.NewRegistry()
	sources.Add(first)
	sources.Add(second)
	hosts, err := hostreg.New([]hostreg.Host{{Name: "empty", SSH: "empty.example"}, {Name: "remote", SSH: "remote.example"}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := testWebConfig(t, hubcore.WebConfig{HubID: "hub-test", RemoteHostRegistry: hosts, RemoteHosts: hosts.All()})
	cfg.SessionSeen = closeOnCleanup(t, hubcore.NewSessionSeenStore(filepath.Join(t.TempDir(), "seen.db")))
	server := appserver.NewServer(appserver.ServerConfig{})
	owner := &sessionOperations{cfg: cfg, sources: sources, server: server, relays: newHubRelay(server, cfg, sources)}
	return owner, first, second, appwire.ManagerView{Ref: manager, InstanceID: "manager-instance", Manager: true}
}
func managerInvoke(t *testing.T, o *sessionOperations, caller appwire.ManagerView, request appwire.SessionOperationRequest) appwire.SessionOperationResponse {
	t.Helper()
	got, err := o.Invoke(t.Context(), caller, request)
	if err != nil {
		t.Fatalf("operation %s: %v", operationKind(request), err)
	}
	return got
}
func operationKind(r appwire.SessionOperationRequest) string {
	raw, _ := json.Marshal(r)
	return string(raw)
}

// TestManagerTaskPageFillsTheCap pins the page contract: whole tasks from the
// requested offset, as many as fit the size cap, and an offset for the rest.
func TestManagerTaskPageFillsTheCap(t *testing.T) {
	owner, local, _, _ := managerReadFixture(t)
	base, err := json.Marshal(appwire.SessionTasksResponse{Data: []appwire.Task{{ID: 1}}, Snapshot: strings.Repeat("x", 64)})
	if err != nil {
		t.Fatal(err)
	}
	boundaryPrompt := managerTaskPageMaxJSONBytes - len(base)
	pair, err := json.Marshal(appwire.SessionTasksResponse{Data: []appwire.Task{{ID: 1, Prompt: "x"}, {ID: 2, Prompt: "x"}}, Snapshot: strings.Repeat("x", 64)})
	if err != nil {
		t.Fatal(err)
	}
	secondPrompt := managerTaskPageMaxJSONBytes - len(pair) + 1
	for _, tc := range []struct {
		name   string
		tasks  []appwire.Task
		offset int
		rows   int // -1: refused, because the first task alone is over the cap
	}{
		{"empty", []appwire.Task{}, 0, 0},
		{"escaped and optional fields", []appwire.Task{{ID: 1, Description: "<&\né", Notes: []string{"\"quoted\""}}, {ID: 2, DependsOn: []int{1}}}, 0, 2},
		{"exact cutoff", []appwire.Task{{ID: 1, Prompt: strings.Repeat("x", boundaryPrompt)}}, 0, 1},
		{"one byte past cutoff", []appwire.Task{{ID: 1, Prompt: strings.Repeat("x", boundaryPrompt+1)}}, 0, -1},
		{"two tasks at the cutoff", []appwire.Task{{ID: 1, Prompt: "x"}, {ID: 2, Prompt: strings.Repeat("x", secondPrompt)}}, 0, 2},
		{"second task one byte past cutoff", []appwire.Task{{ID: 1, Prompt: "x"}, {ID: 2, Prompt: strings.Repeat("x", secondPrompt+1)}}, 0, 1},
		{"offset page", []appwire.Task{{ID: 1, Prompt: "first"}, {ID: 2, Prompt: strings.Repeat("é<&", 1000)}, {ID: 3, Prompt: strings.Repeat("x", managerTaskPageMaxJSONBytes-300)}}, 1, 1},
		{"single task over cutoff", []appwire.Task{{ID: 1, Prompt: strings.Repeat("x", managerTaskPageMaxJSONBytes)}}, 0, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local.tasks = tc.tasks
			got, err := owner.tasks(t.Context(), appwire.SessionTasksRequest{Ref: "local:shared", Offset: tc.offset, Limit: 200})
			if tc.rows < 0 {
				if code := appserver.WireError(err).Code; err == nil || code != appwire.CodeInvalidRequest {
					t.Fatalf("page of %d tasks, error code %v, want the oversize task refused", len(got.Data), code)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			end := tc.offset + tc.rows
			if want := tc.tasks[tc.offset:end]; !reflect.DeepEqual(got.Data, want) {
				t.Fatalf("page holds %d tasks, want the %d whole tasks from offset %d", len(got.Data), len(want), tc.offset)
			}
			more := end < len(tc.tasks)
			if (got.NextOffset != nil) != more || more && *got.NextOffset != end {
				t.Fatalf("next offset = %v, want %d only when tasks remain", got.NextOffset, end)
			}
			got.NextOffset = nil
			size := func() int {
				t.Helper()
				encoded, err := json.Marshal(got)
				if err != nil {
					t.Fatal(err)
				}
				return len(encoded)
			}
			if n := size(); n > managerTaskPageMaxJSONBytes {
				t.Fatalf("page is %d bytes, over the cap of %d", n, managerTaskPageMaxJSONBytes)
			}
			if more {
				got.Data = append(got.Data, tc.tasks[end])
				if n := size(); n <= managerTaskPageMaxJSONBytes {
					t.Fatalf("the next task also fits: %d bytes, cap %d", n, managerTaskPageMaxJSONBytes)
				}
			}
		})
	}
}

func managerProjectFixture(t *testing.T, owner *sessionOperations) *testNavigationSource {
	t.Helper()
	source := newTestNavigationSource(peerEpoch)
	source.inputs.SessionProjects = map[string]identifier.Project{
		"manager": {ID: "home"}, "shared": {ID: "home"}, "remote:shared": {ID: "clone"},
	}
	source.inputs.Tree.Projects = []hubcore.TreeProject{
		{Key: "home", Name: "home", Repository: "example.org/repo", Current: []hubcore.TreeNode{
			{ID: "manager", Manager: true, Kind: "session"}, {ID: "shared", Kind: "session"},
		}},
		{Key: "clone", Name: "clone", Repository: "example.org/repo", Sources: []string{"remote"}, Archived: []hubcore.TreeNode{
			{ID: "remote:shared", Kind: "session"},
		}},
	}
	owner.navigation = newTestNavigationService(t, source)
	return source
}

func TestProjectManagerDiscoveryAndReadsFollowCurrentGrouping(t *testing.T) {
	owner, local, remote, global := managerReadFixture(t)
	source := managerProjectFixture(t, owner)
	project := global
	project.ProjectManager = true
	remote.thread.CreatedAt = 2
	local.thread.CreatedAt = 1
	read := appwire.SessionOperationRequest{Read: &appwire.ThreadReadParams{Ref: "remote:shared"}}
	page := func(caller appwire.ManagerView) appwire.ThreadListResponse {
		return managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{Limit: 1}}).Discover.Threads
	}
	first := page(project)
	if len(first.Data) != 1 || first.Data[0].Evener.Ref != "remote:shared" || first.NextCursor == "" {
		t.Fatalf("shared repository page = %+v", first)
	}
	managerInvoke(t, owner, project, read)
	for _, tc := range []struct {
		name   string
		change func(*navigationBuildInputs)
	}{
		{"conflicting origin", func(in *navigationBuildInputs) { in.Tree.Projects[0].Repository = "" }},
		{"same directory on another host", func(in *navigationBuildInputs) {
			in.Tree.Projects[1].Repository = ""
			in.SessionProjects["remote:shared"] = identifier.Project{ID: "home"}
		}},
		{"another Manager", func(in *navigationBuildInputs) {
			in.Tree.Projects[0].Repository, in.Tree.Projects[1].Repository = "example.org/repo", "example.org/repo"
			in.SessionProjects["remote:shared"] = identifier.Project{ID: "clone"}
			in.Tree.Projects[1].Archived[0].Manager = true
		}},
		{"unconfirmed target", func(in *navigationBuildInputs) {
			in.Tree.Projects[1].Archived[0].Manager = false
			delete(in.SessionProjects, "remote:shared")
		}},
	} {
		source.mu.Lock()
		tc.change(&source.inputs)
		source.revision++
		source.mu.Unlock()
		if rows := page(project); len(rows.Data) != 1 || rows.Data[0].Evener.Ref != "local:shared" || rows.NextCursor != "" {
			t.Errorf("%s: scoped page = %+v", tc.name, rows)
		}
		before := remote.instanceReads
		if _, err := owner.Invoke(t.Context(), project, read); err == nil || remote.instanceReads != before {
			t.Errorf("%s: direct read reached excluded target", tc.name)
		}
		managerInvoke(t, owner, global, read)
	}
	source.mu.Lock()
	source.inputs.SessionProjects["remote:shared"] = identifier.Project{ID: "clone"}
	source.revision++
	source.mu.Unlock()
	managerInvoke(t, owner, project, read)
}

func TestProjectManagerWatchHistoryAdmission(t *testing.T) {
	owner, _, remote, caller := managerReadFixture(t)
	caller.ProjectManager = true
	managerProjectFixture(t, owner)
	const ref = "remote:excluded"
	read := &appwire.ThreadReadParams{
		Ref: ref, HeldSnapshot: &appwire.SnapshotIdentity{Incarnation: "history", Length: 2},
		AnswerContinuation: &appwire.AnswerContinuationQuery{AncestorTurnID: "A", CandidateTurnID: "B"},
	}
	for _, state := range []string{"unconfirmed target", "navigation unavailable"} {
		if state == "navigation unavailable" {
			owner.navigation = nil
		}
		requireProjectRefusal(t, owner, appwire.SessionOperationRequest{Turns: &appwire.ThreadTurnsListParams{Ref: ref}})
		for _, request := range []appwire.SessionOperationRequest{
			{Read: read}, {Turns: &appwire.ThreadTurnsListParams{Ref: ref, ItemLimit: 1}},
		} {
			_, err := owner.Invoke(t.Context(), caller, request)
			wire := appserver.WireError(err)
			data, _ := appwire.DecodedErrorData(wire.Data)
			if wire.Code != appwire.CodeUnavailable || data.EvenerErrorInfo != appwire.ErrorActionUnavailable || data.RetryDisposition != appwire.RetryDispositionAutomatic || data.MutationOutcome != "" || remote.instanceReads != 0 {
				t.Errorf("%s: turns=%t code=%d data=%+v dispatches=%d", state, request.Turns != nil, wire.Code, data, remote.instanceReads)
			}
		}
	}
}

func TestProjectManagerChecksJobJournalAndRunnerBeforeOutput(t *testing.T) {
	owner, _, remote, global := managerReadFixture(t)
	managerProjectFixture(t, owner)
	project := global
	project.ProjectManager = true
	const jobID = "job_a"
	const ref = "remote:shared"
	get := appwire.SessionOperationRequest{Job: &appwire.JobsGetParams{Ref: ref, JobID: jobID}}
	output := appwire.SessionOperationRequest{JobOutput: &appwire.JobsOutputParams{Ref: ref, JobID: jobID}}
	remote.output = map[string]string{jobID: "result"}
	remote.jobs = make(map[string]appwire.JobActivityJob)
	for _, job := range []appwire.JobActivityJob{
		{JobID: jobID, OwnerRef: "local:shared", OwnerSessionID: "excluded"},
		{JobID: jobID, OwnerRef: "local:excluded", OwnerSessionID: "shared"},
		{JobID: jobID, OwnerRef: "another:shared", OwnerSessionID: "shared"},
		{JobID: jobID, OwnerRef: "local:shared"},
	} {
		remote.jobs[jobID] = job
		requireProjectRefusal(t, owner, get)
		requireProjectRefusal(t, owner, output)
	}
	if len(remote.outputCalls) != 0 {
		t.Fatalf("read excluded output: %+v", remote.outputCalls)
	}
	managerInvoke(t, owner, global, output)
	remote.jobs[jobID] = appwire.JobActivityJob{JobID: jobID, OwnerRef: "local:shared", OwnerSessionID: "shared"}
	managerInvoke(t, owner, project, get)
	if got := managerInvoke(t, owner, project, output); got.JobOutput.Data.Data != remote.output[jobID] {
		t.Fatalf("qualified owner output = %+v", got.JobOutput)
	}
}

func TestManagerReadContracts(t *testing.T) {
	owner, local, remote, caller := managerReadFixture(t)
	seenBefore, err := owner.cfg.SessionSeen.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	remote.empty = true
	discover := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{}})
	if discover.Discover == nil {
		t.Fatal("discovery missing")
	}
	sources := map[string]bool{}
	for _, s := range discover.Discover.Sources {
		sources[s.ID] = true
	}
	emptyHostMissing := !sources["empty"] || !sources["remote"] || !sources["local"]
	seenAfter, err := owner.cfg.SessionSeen.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	discoveryMarkedSeen := !reflect.DeepEqual(seenBefore, seenAfter)
	raw, _ := json.Marshal(discover)
	if strings.Contains(string(raw), "empty.example") || strings.Contains(string(raw), "keyPath") || strings.Contains(string(raw), "hubToken") {
		t.Fatalf("discovery leaked host administration or credentials: %s", raw)
	}
	if emptyHostMissing || discoveryMarkedSeen {
		t.Fatal("read changed ownership")
	}
	remote.empty = false
	// Two sources may have the same thread ID; the ref, not the bare ID, is authority.
	for _, ref := range []string{"local:shared", "remote:shared"} {
		got := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Read: &appwire.ThreadReadParams{Ref: ref}})
		if got.Read == nil || got.Read.Thread.Evener.Ref != ref {
			t.Fatalf("cross-source read %s: %+v", ref, got.Read)
		}
	}
	// A descendant's activity context resolves to the descendant; its follow-up
	// must never grant write access to an ancestor through a root alias.
	local.thread.Evener.Ref = "local:child"
	local.thread.ID = "child"
	local.thread.SessionID = "child"
	child := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Read: &appwire.ThreadReadParams{Ref: "local:child"}})
	descendantWriteRef := ""
	if len(child.FollowUps) > 0 {
		descendantWriteRef = child.FollowUps[0].Arguments.Hub.Ref
	}
	parentRef := "local:manager"
	if descendantWriteRef == parentRef || descendantWriteRef != "local:child" {
		t.Fatalf("read changed ownership: follow-up=%+v", child.FollowUps)
	}
	summary := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Activity: &appwire.SessionActivityRequest{Ref: "local:child", Resource: appwire.SessionActivityResourceSummary}}).Activity
	jobs := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Activity: &appwire.SessionActivityRequest{Ref: "local:child", Resource: appwire.SessionActivityResourceJobs, Scope: appwire.SessionActivityScopeSession, Limit: 1}}).Activity
	if summary == nil || summary.Summary == nil || !summary.Summary.Jobs.Known || jobs == nil || jobs.Jobs == nil || len(jobs.Jobs.Jobs) != 1 || jobs.Jobs.Jobs[0].OwnerRef != "local:child" || len(local.activityCalls) != 2 || local.activityCalls[1].Limit != 1 {
		t.Fatalf("descendant activity did not use existing activity owners: summary=%+v jobs=%+v calls=%+v", summary, jobs, local.activityCalls)
	}
	local.partial = true
	partial := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Activity: &appwire.SessionActivityRequest{Ref: "local:child", Resource: appwire.SessionActivityResourceSummary}}).Activity
	if partial == nil || partial.Summary == nil || partial.Summary.Jobs.Known || !partial.Summary.RefreshPending || len(partial.Summary.Issues) != 1 || partial.Summary.Issues[0].Ref != "local:child" {
		t.Fatalf("partial activity was turned into an authoritative count: %+v", partial)
	}
	local.partial = false
	remote.unavailable = true
	offline := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{}})
	seenOffline := false
	for _, s := range offline.Discover.Sources {
		if s.ID == "remote" {
			seenOffline = true
		}
	}
	if !seenOffline {
		t.Fatalf("offline host disappeared from discovery: %+v", offline.Discover)
	}
	if _, err := owner.Invoke(t.Context(), caller, appwire.SessionOperationRequest{Tasks: &appwire.SessionTasksRequest{Ref: "remote:shared"}}); err == nil {
		t.Fatal("offline tasks became an authoritative empty page")
	}
	// Refuse local-only exact JSONL, arbitrary expansion and ranges at the hub boundary.
	exactJSONLAccepted := false
	unsupportedExpansionAccepted := false
	for _, request := range []string{
		`{"turns":{"ref":"local:child","format":"jsonl"}}`,
		`{"turns":{"ref":"local:child","expandTurn":7}}`,
		`{"jobOutput":{"ref":"local:child","jobId":"job-1","range":"0-200"}}`,
		`{"turns":{"ref":"local:child","cursor":"opaque","includeConversation":false}}`,
		`{"turns":{"ref":"local:child","cursor":"opaque","itemsView":"full"}}`,
	} {
		var decoded appwire.SessionOperationRequest
		if json.Unmarshal([]byte(request), &decoded) == nil {
			if strings.Contains(request, "jsonl") {
				exactJSONLAccepted = true
			} else {
				unsupportedExpansionAccepted = true
			}
		}
	}
	if exactJSONLAccepted || unsupportedExpansionAccepted {
		t.Fatal("wrong source read contract")
	}
}

func TestManagerDiscoveryReportsSourceOutcomes(t *testing.T) {
	owner, _, remote, caller := managerReadFixture(t)
	remote.unavailable = true

	response := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{}})
	snapshot := response.Discover
	if snapshot.BuiltAt <= 0 {
		t.Fatalf("discovery has no build moment: %+v", snapshot)
	}
	got := make(map[string]appwire.SessionSourceState, len(snapshot.Sources))
	for _, source := range snapshot.Sources {
		got[source.ID] = source.State
	}
	want := map[string]appwire.SessionSourceState{
		"empty":  appwire.SessionSourceSkippedUnattached,
		"local":  appwire.SessionSourceAnswered,
		"remote": appwire.SessionSourceAttemptedFailed,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("source outcomes = %v, want %v", got, want)
	}
}

func TestManagerDiscoveryReportsNotSelectedSources(t *testing.T) {
	owner, _, _, caller := managerReadFixture(t)

	response := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{SourceIDs: []string{"local"}}})
	got := make(map[string]appwire.SessionSourceState, len(response.Discover.Sources))
	for _, source := range response.Discover.Sources {
		got[source.ID] = source.State
	}
	want := map[string]appwire.SessionSourceState{
		"empty":  "not-selected",
		"local":  appwire.SessionSourceAnswered,
		"remote": "not-selected",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("explicit source outcomes = %v, want %v", got, want)
	}
}

func TestManagerDiscoveryExplicitFailureFailsWhole(t *testing.T) {
	owner, _, remote, caller := managerReadFixture(t)
	remote.unavailable = true

	response, err := owner.Invoke(t.Context(), caller, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{SourceIDs: []string{"local", "remote"}}})
	if err == nil {
		t.Fatalf("mixed explicit discovery served partial response: %+v", response.Discover)
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("mixed explicit discovery error = %v, want wire error", err)
	}
	data, _ := appwire.DecodedErrorData(wire.Data)
	if data.EvenerErrorInfo != appwire.ErrorSessionUnavailable {
		t.Fatalf("mixed explicit discovery data = %+v, want session unavailable", data)
	}
}

func TestManagerDiscoveryExplicitUnattachedSourceFailsWhole(t *testing.T) {
	owner, _, _, _ := managerReadFixture(t)

	response, err := owner.discover(t.Context(), appwire.ManagerView{Manager: true}, appwire.ThreadListParams{SourceIDs: []string{"empty"}})
	if err == nil {
		t.Fatalf("explicit unattached discovery served a response: %+v", response)
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("explicit unattached discovery error = %v, want wire error", err)
	}
	data, _ := appwire.DecodedErrorData(wire.Data)
	if data.EvenerErrorInfo != appwire.ErrorSessionUnavailable {
		t.Fatalf("explicit unattached discovery data = %+v, want session unavailable", data)
	}
}

func TestManagerDiscoveryCarriesFreshLocalActiveTurn(t *testing.T) {
	const sessionID = "fleet-active"
	lastActivityAt := time.Now().Add(-8 * time.Second).UnixMilli()
	live := hubcore.LiveEntry{
		Entry: rendezvous.Entry{
			PID:       501,
			Protocol:  appwire.ProtocolVersion,
			Endpoint:  "ws://127.0.0.1:501/rpc",
			SourceID:  "local",
			ThreadID:  sessionID,
			SessionID: sessionID,
		},
		SessionID:           sessionID,
		Status:              appwire.ThreadStatusActive,
		PendingAsk:          true,
		PendingQuestion:     &appwire.PendingQuestion{Question: "Choose the safe path", Options: []string{"keep", "stop"}, Count: 1},
		ActiveTurnID:        "turn-running",
		ActiveTurnStartedAt: 1_790_000_000_123,
		ProbeState:          "fresh",
		Activity:            &appwire.ThreadActivity{LastActivityAt: lastActivityAt},
	}
	roster := hubcore.NewRosterWithEntries(live)
	cfg := testWebConfig(t, hubcore.WebConfig{Roster: roster})
	sources := newHubSourceRegistry(cfg)
	server := appserver.NewServer(appserver.ServerConfig{})
	owner := &sessionOperations{cfg: cfg, sources: sources, server: server, relays: newHubRelay(server, cfg, sources)}
	response := managerInvoke(t, owner, appwire.ManagerView{Ref: "local:manager", Manager: true}, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{}})

	if response.Discover == nil || len(response.Discover.Threads.Data) != 1 {
		t.Fatalf("discovery rows = %+v", response.Discover)
	}
	got := response.Discover.Threads.Data[0].Evener
	if got.ActiveTurnID != "turn-running" || got.ActiveTurnStartedAt != 1_790_000_000_123 {
		t.Fatalf("active turn = %q at %d, want the roster probe facts", got.ActiveTurnID, got.ActiveTurnStartedAt)
	}
	if got.ProbeState != "fresh" {
		t.Fatalf("probe state = %q, want fresh", got.ProbeState)
	}
	if !got.AskPending || got.PendingQuestion == nil || got.PendingQuestion.Count != 1 || len(got.PendingQuestion.Options) != 2 {
		t.Fatalf("existing question facts did not survive fleet enrichment: %+v", got)
	}
	wantQuiet := response.Discover.BuiltAt - lastActivityAt
	if got.QuietForMS == nil || *got.QuietForMS != wantQuiet {
		t.Fatalf("quiet time = %v, want %d from discovery builtAt", got.QuietForMS, wantQuiet)
	}
	encoded, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > managerReadMaxJSONBytes {
		t.Fatalf("fleet discovery encoded to %d bytes, limit %d", len(encoded), managerReadMaxJSONBytes)
	}
}

func TestManagerDiscoveryDisplaysCrashedLocalLanes(t *testing.T) {
	crashedEntry := func(sessionID string, failure *appwire.ThreadFailure) hubcore.LiveEntry {
		pid := 502
		if failure == nil {
			pid = 503
		}
		return hubcore.LiveEntry{
			Entry: rendezvous.Entry{
				PID:       pid,
				Protocol:  appwire.ProtocolVersion,
				Endpoint:  "ws://127.0.0.1:502/rpc",
				SourceID:  "local",
				ThreadID:  sessionID,
				SessionID: sessionID,
			},
			SessionID:  sessionID,
			Status:     "errored",
			Crashed:    true,
			ProbeState: "retained",
			Failure:    failure,
		}
	}
	roster := hubcore.NewRosterWithEntries(
		crashedEntry("crashed-with-failure", &appwire.ThreadFailure{}),
		crashedEntry("crashed-mid-turn", nil),
	)
	cfg := testWebConfig(t, hubcore.WebConfig{Roster: roster})
	sources := newHubSourceRegistry(cfg)
	server := appserver.NewServer(appserver.ServerConfig{})
	owner := &sessionOperations{cfg: cfg, sources: sources, server: server, relays: newHubRelay(server, cfg, sources)}
	response := managerInvoke(t, owner, appwire.ManagerView{Ref: "local:manager", Manager: true}, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{}})

	if response.Discover == nil || len(response.Discover.Threads.Data) != 2 {
		t.Fatalf("crashed discovery rows = %+v", response.Discover)
	}
	rows := map[string]appwire.Thread{}
	for _, row := range response.Discover.Threads.Data {
		rows[row.SessionID] = row
	}
	withFailure := rows["crashed-with-failure"]
	withoutFailure := rows["crashed-mid-turn"]
	for _, row := range []appwire.Thread{withFailure, withoutFailure} {
		if row.Status.Type != appwire.ThreadStatusSystemError || !row.Evener.Crashed || row.Evener.ProbeState != "retained" {
			t.Fatalf("crashed row = %+v", row)
		}
		if row.Evener.ActiveTurnID != "" || row.Evener.ActiveTurnStartedAt != 0 || row.Evener.QuietForMS != nil {
			t.Fatalf("crashed row kept volatile facts: %+v", row.Evener)
		}
	}
	if withFailure.Evener.Failure == nil || withoutFailure.Evener.Failure != nil {
		t.Fatalf("failure presence changed: with=%+v without=%+v", withFailure.Evener.Failure, withoutFailure.Evener.Failure)
	}
}

func TestManagerReadActivityFollowUpPreservesScope(t *testing.T) {
	owner, local, _, caller := managerReadFixture(t)
	local.activityNextCursor = "older-subtree-jobs"
	first := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Activity: &appwire.SessionActivityRequest{
		Ref: "local:shared", Resource: appwire.SessionActivityResourceJobs, Scope: appwire.SessionActivityScopeSubtree, Limit: 1,
	}})
	if first.Activity == nil || first.Activity.Jobs == nil || first.Activity.Jobs.Page.NextCursor != local.activityNextCursor || len(first.FollowUps) != 1 {
		t.Fatalf("activity first page lacks continuation: %+v", first)
	}
	encoded, err := json.Marshal(first.FollowUps[0].Arguments.Hub)
	if err != nil || !strings.Contains(string(encoded), `"scope":"subtree"`) || !strings.Contains(string(encoded), `"limit":1`) {
		t.Fatalf("activity continuation lost scope or page size: %s, err=%v", encoded, err)
	}
	var next struct {
		Mode string `json:"mode"`
		appwire.SessionActivityRequest
	}
	if err := json.Unmarshal(encoded, &next); err != nil || next.Mode != "activity" {
		t.Fatalf("activity continuation is not a second-page request: %+v err=%v", next, err)
	}
	managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Activity: &next.SessionActivityRequest})
	if len(local.activityCalls) != 2 || local.activityCalls[1].Ref != "local:shared" || local.activityCalls[1].Resource != appwire.SessionActivityResourceJobs || local.activityCalls[1].Scope != appwire.SessionActivityScopeSubtree || local.activityCalls[1].Limit != 1 || local.activityCalls[1].Cursor != "older-subtree-jobs" {
		t.Fatalf("second activity page changed owner, scope or limit: %+v", local.activityCalls)
	}
}

func TestProjectManagerActivityFollowsCurrentGrouping(t *testing.T) {
	owner, _, _, global := managerReadFixture(t)
	project := global
	project.ProjectManager = true
	source := managerProjectFixture(t, owner)
	cfg, root, child, stateDir := seedPastSessionWithActivity(t, 0)
	owner.cfg.Past, owner.sources = cfg.Past, newExitedLocalRegistry()
	now := time.Unix(1700000000, 0).UTC()
	job := func(id, owner string, second int) map[string]any {
		at := now.Add(time.Duration(second) * time.Second)
		return map[string]any{"kind": "job_started", "job_id": id, "type": "shell", "background": true,
			"ts": at, "started_at": at, "owner_session_id": owner, "visible_to_session_id": owner, "status": "running"}
	}
	watch := func(holder string, at time.Time) map[string]any {
		return map[string]any{"kind": "watch_registered", "ts": at, "watch_id": "watch_" + holder, "watch": map[string]any{
			"owner_session_id": holder, "visible_session_id": holder, "target": "self", "generation": "g", "config_hash": "hash",
			"config": map[string]any{"receiver_session_id": root, "target": "self"}}}
	}
	writePersistedActivityLog(t, stateDir, root, now, []map[string]any{watch(root, now.Add(time.Millisecond)), job("job_old", root, 1), job("job_copy", child, 2), job("job_new", root, 4)})
	writePersistedActivityLog(t, stateDir, child, now, []map[string]any{watch(child, now), job("job_child", child, 3)})
	group := func(inProject bool) {
		source.mu.Lock()
		defer source.mu.Unlock()
		home := &source.inputs.Tree.Projects[0]
		home.Current = []hubcore.TreeNode{home.Current[0], {ID: root, Kind: "session"}, {ID: child, Kind: "session"}}
		source.inputs.SessionProjects[root] = identifier.Project{ID: home.Key}
		if inProject {
			source.inputs.SessionProjects[child] = identifier.Project{ID: home.Key}
		} else {
			delete(source.inputs.SessionProjects, child)
		}
		source.revision++
	}
	group(true)
	read := func(caller appwire.ManagerView, resource appwire.SessionActivityResource, scope appwire.SessionActivityScope, limit int, cursor string) *appwire.SessionActivityResponse {
		t.Helper()
		return managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Activity: &appwire.SessionActivityRequest{
			Ref: "local:" + root, Resource: resource, Scope: scope, Cursor: cursor, Limit: limit,
		}}).Activity
	}
	subtree := appwire.SessionActivityScopeSubtree
	first := read(project, appwire.SessionActivityResourceJobs, subtree, 1, "").Jobs
	if len(first.Jobs) != 1 || first.Jobs[0].JobID != "job_new" || first.Page.NextCursor == "" {
		t.Fatalf("first page = %+v", first)
	}
	group(false)
	last := read(project, appwire.SessionActivityResourceJobs, subtree, 1, first.Page.NextCursor).Jobs
	if len(last.Jobs) != 1 || last.Jobs[0].JobID != "job_old" || !last.Page.Complete || last.Page.NextCursor != "" {
		t.Errorf("continuation after regrouping = %+v", last)
	}
	if all := read(global, appwire.SessionActivityResourceJobs, subtree, 10, "").Jobs; len(all.Jobs) != 4 || all.Jobs[2].OwnerRef != "local:"+root || all.Jobs[2].OwnerSessionID != child {
		t.Fatalf("global jobs including the forwarded copy = %+v", all)
	}
	if page := read(project, appwire.SessionActivityResourceJobs, subtree, 2, "").Jobs; len(page.Jobs) != 2 || page.Jobs[0].JobID != "job_new" || page.Jobs[1].JobID != "job_old" || !page.Page.Complete {
		t.Errorf("project page = %+v", page)
	}
	for _, scope := range []appwire.SessionActivityScope{appwire.SessionActivityScopeSession, subtree} {
		if all := read(global, appwire.SessionActivityResourceWatches, scope, 10, "").Watches; len(all.Watches) != 2 {
			t.Fatalf("global watches = %+v", all)
		}
		if page := read(project, appwire.SessionActivityResourceWatches, scope, 1, "").Watches; len(page.Watches) != 1 || page.Watches[0].SourceRef != "local:"+root || !page.Page.Complete || page.Page.NextCursor != "" {
			t.Errorf("project watches = %+v", page)
		}
		if page := read(project, appwire.SessionActivityResourceDelegates, scope, 10, "").Delegates; len(page.Delegates) != 0 || !page.Page.Complete {
			t.Errorf("project delegates = %+v", page)
		}
		if all := read(global, appwire.SessionActivityResourceSummary, scope, 0, "").Summary; all.Delegates.Total != 1 || all.Watches.Total != 2 || scope == subtree && all.Jobs.Total != 4 {
			t.Fatalf("global summary = %+v", all)
		}
		badge := read(project, appwire.SessionActivityResourceSummary, scope, 0, "").Summary
		unknown := appwire.SessionActivityCounts{}
		if badge.Delegates != unknown || badge.ActiveDelegatePrefix != nil || badge.Watches != unknown ||
			scope == subtree && badge.Jobs != unknown || scope != subtree && (!badge.Jobs.Known || badge.Jobs.Total != 2) {
			t.Errorf("project summary = %+v", badge)
		}
	}
	group(true)
	page := read(project, appwire.SessionActivityResourceDelegates, subtree, 10, "").Delegates
	if len(page.Delegates) != 1 || page.Delegates[0].ChildRef != "local:"+child || page.Delegates[0].OwnerRef != "local:"+root || page.Delegates[0].DelegateID != "dlg_child" {
		t.Errorf("restored child = %+v", page)
	}
}

func TestProjectManagerActivityChecksResolvedSession(t *testing.T) {
	owner, _, remote, project := managerReadFixture(t)
	project.ProjectManager = true
	managerProjectFixture(t, owner)
	for _, resource := range []appwire.SessionActivityResource{appwire.SessionActivityResourceJobs, appwire.SessionActivityResourceSummary} {
		request := appwire.SessionOperationRequest{Activity: &appwire.SessionActivityRequest{Ref: "remote:shared", Resource: resource}}
		remote.thread.SessionID = "shared"
		page := managerInvoke(t, owner, project, request).Activity
		if resource == appwire.SessionActivityResourceJobs && (len(page.Jobs.Jobs) != 1 || page.Jobs.Jobs[0].OwnerRef != "remote:shared") {
			t.Fatalf("qualified jobs = %+v", page.Jobs)
		}
		remote.thread.SessionID = "unconfirmed"
		if _, err := owner.Invoke(t.Context(), project, request); err == nil {
			t.Errorf("%s accepted an unconfirmed session behind an eligible ref", resource)
		}
	}
}

func TestProjectManagerActivityKeepsChildWithoutExcludedAncestry(t *testing.T) {
	owner, _, _, global := managerReadFixture(t)
	cfg, root, child, stateDir := seedPastSessionWithActivity(t, 1)
	meta, err := schema.LoadSessionMeta(stateDir, child)
	if err != nil {
		t.Fatal(err)
	}
	meta.IsSubagent, meta.ParentSessionID, meta.JobTreeRootSessionID = true, root, root
	meta.EnvInfo.WorkingDir = t.TempDir()
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	manager, err := identifier.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{ID: manager, Manager: true, ProjectManager: true, EnvInfo: meta.EnvInfo}); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	web := NewWebServer(testWebConfig(t, cfg))
	owner.cfg, owner.navigation, owner.sources = web.cfg, web.navigation, newExitedLocalRegistry()
	project := appwire.ManagerView{Ref: localAppRef(manager), Manager: true, ProjectManager: true}
	request := appwire.SessionOperationRequest{Activity: &appwire.SessionActivityRequest{Ref: "local:" + child, Resource: appwire.SessionActivityResourceJobs}}
	all := managerInvoke(t, owner, global, request).Activity.Jobs
	if all.Context.RootRef != "local:"+root || len(all.Context.Ancestors) == 0 {
		t.Fatalf("global child context = %+v", all.Context)
	}
	page := managerInvoke(t, owner, project, request).Activity.Jobs
	if len(page.Jobs) != 1 || page.Jobs[0].OwnerSessionID != child || page.Context.RootRef != "" || page.Context.ParentRef != "" || page.Context.DelegateID != "" || len(page.Context.Ancestors) != 0 || page.Context.AncestryKnown {
		t.Errorf("child page = %+v", page)
	}
}

func TestManagerReadTaskSnapshot(t *testing.T) {
	owner, local, remote, caller := managerReadFixture(t)
	long := strings.Repeat("complete task instructions and notes ", 300)
	local.tasks = make([]appwire.Task, 6)
	for i := range local.tasks {
		local.tasks[i] = appwire.Task{ID: i + 1, Type: appwire.TaskTypeImplement, Description: fmt.Sprintf("task-%d", i), Prompt: long + strconv.Itoa(i), Status: appwire.TaskOpen, Notes: []string{long}}
	}
	firstResult := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Tasks: &appwire.SessionTasksRequest{Ref: "local:shared", Limit: 2}})
	first := firstResult.Tasks
	if first == nil || len(first.Data) != 2 || first.NextOffset == nil || first.Snapshot == "" || first.Data[0].Prompt != long+"0" {
		t.Fatalf("first task page incomplete: %+v", first)
	}
	if len(firstResult.FollowUps) != 1 || firstResult.FollowUps[0].Tool != "job_list" || firstResult.FollowUps[0].Arguments.Hub.Ref != "local:shared" || firstResult.FollowUps[0].Arguments.Hub.Snapshot != first.Snapshot || firstResult.FollowUps[0].Arguments.Hub.Offset != 2 {
		t.Fatalf("task continuation lacks owner or snapshot: %+v", firstResult.FollowUps)
	}
	continuation, err := json.Marshal(firstResult.FollowUps[0].Arguments.Hub)
	if err != nil || !strings.Contains(string(continuation), `"limit":2`) {
		t.Fatalf("task continuation lost requested page limit: %s err=%v", continuation, err)
	}
	tokenInput := struct {
		Ref        string
		InstanceID string
		Data       []appwire.Task
	}{"local:shared", "instance-local", local.tasks}
	serialized, err := json.Marshal(tokenInput)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(serialized)
	expected := hex.EncodeToString(sum[:])
	if first.Snapshot != expected {
		t.Fatalf("snapshot %q != complete-list SHA-256 %q", first.Snapshot, expected)
	}
	second := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Tasks: &appwire.SessionTasksRequest{Ref: "local:shared", Offset: *first.NextOffset, Limit: 2, Snapshot: first.Snapshot}}).Tasks
	laterPageItemPresent := second != nil && len(second.Data) == 2 && second.Data[0].ID == 3 && second.Data[0].Prompt == long+"2"
	if !laterPageItemPresent || second.NextOffset == nil {
		t.Fatalf("second task page incomplete: %+v", second)
	}
	third := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Tasks: &appwire.SessionTasksRequest{Ref: "local:shared", Offset: *second.NextOffset, Limit: 2, Snapshot: second.Snapshot}}).Tasks
	if third == nil || len(third.Data) != 2 || third.Data[1].Prompt != long+"5" || third.NextOffset != nil {
		t.Fatalf("final complete task page missing: %+v", third)
	}
	// Reconnect is modeled by reconstructing the stateless owner over unchanged sources.
	owner = &sessionOperations{cfg: owner.cfg, sources: owner.sources, server: owner.server, relays: owner.relays}
	stable := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Tasks: &appwire.SessionTasksRequest{Ref: "local:shared", Limit: 2}}).Tasks
	unchangedReconnectToken := ""
	if stable != nil {
		unchangedReconnectToken = stable.Snapshot
	}
	local.tasks[5].Status = appwire.TaskDone // Outside the requested next page.
	changed, err := owner.Invoke(t.Context(), caller, appwire.SessionOperationRequest{Tasks: &appwire.SessionTasksRequest{Ref: "local:shared", Offset: 2, Limit: 2, Snapshot: first.Snapshot}})
	changedPageReturned := err == nil && changed.Tasks != nil && len(changed.Tasks.Data) > 0
	snapshotChanged := false
	if wire, ok := errors.AsType[appwire.WireError](err); ok {
		encoded, _ := json.Marshal(wire.Data)
		var detail struct {
			Reason string `json:"reason"`
		}
		_ = json.Unmarshal(encoded, &detail)
		snapshotChanged = detail.Reason == "snapshot_changed"
	}
	if changedPageReturned || !snapshotChanged {
		t.Fatalf("task snapshot mixed: response=%+v err=%v", changed, err)
	}
	remote.tasks = append([]appwire.Task{}, local.tasks...)
	remoteToken := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Tasks: &appwire.SessionTasksRequest{Ref: "remote:shared", Limit: 2}}).Tasks
	if remoteToken == nil || remoteToken.Snapshot == "" || remoteToken.Snapshot == first.Snapshot {
		t.Fatalf("source ownership not included in task hash: %+v", remoteToken)
	}
	cross, err := owner.Invoke(t.Context(), caller, appwire.SessionOperationRequest{Tasks: &appwire.SessionTasksRequest{Ref: "remote:shared", Offset: 2, Snapshot: first.Snapshot}})
	crossOwnerTokenAccepted := err == nil && cross.Tasks != nil && len(cross.Tasks.Data) > 0
	local.tasks = nil
	unavailable := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Tasks: &appwire.SessionTasksRequest{Ref: "local:shared"}}).Tasks
	unavailableHasToken := unavailable == nil || unavailable.Snapshot != "" || unavailable.NextOffset != nil || unavailable.Data != nil
	local.tasks = []appwire.Task{}
	empty := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Tasks: &appwire.SessionTasksRequest{Ref: "local:shared"}}).Tasks
	if empty == nil || empty.Data == nil || len(empty.Data) != 0 || empty.Snapshot == "" {
		t.Fatalf("authoritative empty task list lost: %+v", empty)
	}
	if unavailableHasToken || crossOwnerTokenAccepted {
		t.Fatalf("task snapshot mixed: unavailable=%+v cross=%+v err=%v", unavailable, cross, err)
	}
	if unchangedReconnectToken != first.Snapshot || !laterPageItemPresent {
		t.Fatalf("unchanged continuation lost: token=%s initial=%s later=%+v", unchangedReconnectToken, first.Snapshot, second)
	}
}

func TestManagerReadTaskSnapshotInstanceChanges(t *testing.T) {
	owner, local, _, caller := managerReadFixture(t)
	local.tasks = []appwire.Task{{ID: 1, Type: appwire.TaskTypeImplement, Status: appwire.TaskOpen, Prompt: "full instruction"}}
	local.changeInstanceOnRead = 2
	first, err := owner.Invoke(t.Context(), caller, appwire.SessionOperationRequest{Tasks: &appwire.SessionTasksRequest{Ref: "local:shared"}})
	if err == nil || first.Tasks != nil && first.Tasks.Snapshot != "" {
		t.Fatalf("instance changed during read but minted a task token: result=%+v err=%v", first, err)
	}
	local.changeInstanceOnRead = 0
	restart := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Tasks: &appwire.SessionTasksRequest{Ref: "local:shared"}}).Tasks
	if restart == nil || restart.Snapshot == "" || len(restart.Data) != 1 {
		t.Fatalf("fresh first page after replacement unavailable: %+v", restart)
	}
	local.thread.Evener.InstanceID = ""
	unknown, err := owner.Invoke(t.Context(), caller, appwire.SessionOperationRequest{Tasks: &appwire.SessionTasksRequest{Ref: "local:shared"}})
	if err == nil || unknown.Tasks != nil && unknown.Tasks.Snapshot != "" {
		t.Fatalf("unknown instance minted a task token: result=%+v err=%v", unknown, err)
	}
}

func TestManagerReadTaskPageRespectsSerializedCap(t *testing.T) {
	owner, local, _, caller := managerReadFixture(t)
	long := strings.Repeat("unabridged prompt text ", 300)
	local.tasks = make([]appwire.Task, 60)
	for i := range local.tasks {
		local.tasks[i] = appwire.Task{ID: i + 1, Type: appwire.TaskTypeImplement, Status: appwire.TaskOpen, Prompt: long + strconv.Itoa(i)}
	}
	first := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Tasks: &appwire.SessionTasksRequest{Ref: "local:shared"}})
	if first.Tasks == nil || first.Tasks.NextOffset == nil || *first.Tasks.NextOffset >= 50 || *first.Tasks.NextOffset < 1 || len(first.FollowUps) != 1 {
		t.Fatalf("large task page did not report a bounded continuation: %+v", first.Tasks)
	}
	for i, task := range first.Tasks.Data {
		if task.Prompt != long+strconv.Itoa(i) {
			t.Fatalf("task %d was clipped to fit the cap", i)
		}
	}
	encoded, err := json.Marshal(first)
	if err != nil || len(encoded) > managerReadMaxJSONBytes {
		t.Fatalf("first task page exceeds serialized cap: bytes=%d err=%v", len(encoded), err)
	}
	next := *first.Tasks.NextOffset
	second := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Tasks: &appwire.SessionTasksRequest{Ref: "local:shared", Offset: next, Snapshot: first.Tasks.Snapshot}})
	if second.Tasks == nil || len(second.Tasks.Data) == 0 || second.Tasks.Data[0].ID != next+1 || second.Tasks.Data[0].Prompt != long+strconv.Itoa(next) {
		t.Fatalf("continuation skipped or clipped task %d: %+v", next, second.Tasks)
	}
}

func TestManagerReadRefreshAcrossPages(t *testing.T) {
	owner, local, remote, caller := managerReadFixture(t)
	ref := "local:shared"
	longQuestion := strings.Repeat("full question text ", 300)
	longApproval := strings.Repeat("complete approval decision ", 250)
	local.pages = map[string]appwire.ThreadTurnsListResponse{
		"":        {Data: []appwire.Turn{{ID: "turn-3", Items: []appwire.ThreadItem{{ID: "item-3", TranscriptKey: "key-3", Type: "assistantMessage", Text: "newest", Position: &appwire.ThreadItemPosition{Entry: 3}}}}}, NextCursor: "older-1", Authoritative: true},
		"older-1": {Data: []appwire.Turn{{ID: "turn-2", Items: []appwire.ThreadItem{{ID: "item-2", TranscriptKey: "key-2", Type: "systemMessage", EventKind: appwire.ThreadItemEventKindApprovalDecision, Text: longApproval, Position: &appwire.ThreadItemPosition{Entry: 2}}}}}, NextCursor: "older-2", Authoritative: true},
		"older-2": {Data: []appwire.Turn{{ID: "turn-1", Items: []appwire.ThreadItem{{ID: "item-1", TranscriptKey: "key-1", Type: "userMessage", Text: longQuestion, Position: &appwire.ThreadItemPosition{Entry: 1}}}}}, Authoritative: true},
	}
	identity := appitempaging.CursorIdentity{ThreadRef: ref, Incarnation: "fixture", ProjectionVersion: 1}
	firstCursor, err := appitempaging.EncodeCursor(identity, appwire.ThreadItemPosition{Entry: 3})
	if err != nil {
		t.Fatal(err)
	}
	secondCursor, err := appitempaging.EncodeCursor(identity, appwire.ThreadItemPosition{Entry: 2})
	if err != nil {
		t.Fatal(err)
	}
	local.pages[firstCursor], local.pages[secondCursor] = local.pages["older-1"], local.pages["older-2"]
	initial := local.pages[""]
	initial.NextCursor = firstCursor
	local.pages[""] = initial
	secondPage := local.pages[firstCursor]
	secondPage.NextCursor = secondCursor
	local.pages[firstCursor] = secondPage
	visible := map[string]bool{}
	cursor := ""
	for i := range 3 {
		read := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Turns: &appwire.ThreadTurnsListParams{Ref: ref, Cursor: cursor, ItemLimit: 1}})
		page := read.Turns
		if page == nil || len(page.Data) != 1 {
			t.Fatalf("history page %d: %+v", i, page)
		}
		if visible[page.Data[0].ID] {
			t.Fatalf("duplicate visible item: %s", page.Data[0].ID)
		}
		visible[page.Data[0].ID] = true
		if page.NextCursor != "" && (len(read.FollowUps) != 1 || read.FollowUps[0].Tool != "read_transcript" || read.FollowUps[0].Arguments.Hub.Cursor != page.NextCursor || read.FollowUps[0].Arguments.Hub.Ref != ref) {
			t.Fatalf("history continuation lacks owner: %+v", read.FollowUps)
		}
		if i == 1 && page.Data[0].Items[0].Text != longApproval || i == 2 && page.Data[0].Items[0].Text != longQuestion {
			t.Fatal("history returned a preview instead of complete question or approval content")
		}
		cursor = page.NextCursor
	}
	local.output = map[string]string{"job-1": strings.Repeat("segment", 200)}
	local.jobs = map[string]appwire.JobActivityJob{"job-1": {JobID: "job-1", OwnerRef: ref, Command: longQuestion}}
	current := int64(len(local.output["job-1"]))
	var pieces []string
	for i := range 3 {
		read := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{JobOutput: &appwire.JobsOutputParams{Ref: ref, JobID: "job-1", MaxBytes: 32, BeforeBytes: &current}})
		out := read.JobOutput
		if out == nil {
			t.Fatal("missing output page")
		}
		page := out.Data
		if page.OffsetBytes < page.RetainedStartBytes {
			t.Fatal("wrong source read contract")
		}
		if page.OffsetBytes+page.BytesReturned != current || page.Data == "" {
			t.Fatalf("output page %d: %+v", i, page)
		}
		if len(read.FollowUps) != 1 || read.FollowUps[0].Arguments.Hub.Ref != ref || read.FollowUps[0].Arguments.Hub.JobID != "job-1" || read.FollowUps[0].Arguments.Hub.BeforeBytes == nil || *read.FollowUps[0].Arguments.Hub.BeforeBytes != page.OffsetBytes {
			t.Fatalf("job follow-up omitted owner/job/byte boundary: %+v", read.FollowUps)
		}
		current = page.OffsetBytes
		pieces = append(pieces, page.Data)
	}
	if !reflect.DeepEqual(pieces, []string{local.output["job-1"][len(local.output["job-1"])-32:], local.output["job-1"][len(local.output["job-1"])-64 : len(local.output["job-1"])-32], local.output["job-1"][len(local.output["job-1"])-96 : len(local.output["job-1"])-64]}) {
		t.Fatalf("output pages changed bytes: %v", pieces)
	}
	if len(local.outputCalls) != 3 || local.outputCalls[2].BeforeBytes == nil || *local.outputCalls[2].BeforeBytes != int64(len(local.output["job-1"])-64) {
		t.Fatalf("job continuation lost owner or byte boundary: %+v", local.outputCalls)
	}
	local.badOutputFloor = true
	if _, err := owner.Invoke(t.Context(), caller, appwire.SessionOperationRequest{JobOutput: &appwire.JobsOutputParams{Ref: ref, JobID: "job-1", MaxBytes: 32}}); err == nil {
		t.Fatal("source output offset below retained floor was passed through")
	}
	local.badOutputFloor = false
	// On refresh and reconnect, a later-page item remains visible or the source
	// explicitly invalidates its cursor. Never silently splice a different page.
	refreshed := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Turns: &appwire.ThreadTurnsListParams{Ref: ref, Cursor: firstCursor, ItemLimit: 1}}).Turns
	mixedGenerations := refreshed != nil && len(refreshed.Data) > 0 && refreshed.Data[0].ID != "turn-2"
	duplicatedVisibleItem := len(visible) != 3
	silentlyLostLaterPageItem := !visible["turn-1"] || (refreshed == nil && len(local.turnCalls) < 4)
	if mixedGenerations || duplicatedVisibleItem || silentlyLostLaterPageItem {
		t.Fatal("paging recovery corrupted evidence")
	}
	job := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Job: &appwire.JobsGetParams{Ref: ref, JobID: "job-1"}}).Job
	if job == nil || job.Data.Command != longQuestion {
		t.Fatal("full command was replaced by preview")
	}
	remote.models = appwire.ModelListResponse{Data: []appwire.ModelDescriptor{{Provider: "remote-provider", Model: "remote-model"}}, Diagnostics: []appwire.ModelListDiagnostic{{Source: "remote", Message: "selected host needs sign-in"}}}
	model := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Models: &appwire.ModelListParams{Harness: "remote", Refresh: true}}).Models
	frozenLocalCatalogChanged := model == nil || len(model.Data) != 1 || model.Data[0].Provider != "remote-provider"
	hostCatalogSource := ""
	if len(remote.modelCalls) > 0 {
		hostCatalogSource = "remote"
	}
	if model == nil || len(model.Diagnostics) != 1 {
		hostCatalogSource = ""
	}
	selectedHost := "remote"
	if frozenLocalCatalogChanged || hostCatalogSource != selectedHost {
		t.Fatalf("catalog scope changed: models=%+v calls=%+v", model, remote.modelCalls)
	}
}

func TestTranscriptReadFollowUps(t *testing.T) {
	params := appwire.ThreadTurnsListParams{
		Ref: "local:follow-ups", ItemLimit: 7,
		TurnWindow: &appwire.ThreadTurnWindow{Turn: "turn-target"}, ItemTypes: []string{"messages", "tool-results"},
		PreviewBytes: 100, MessageBytes: 200, WindowBudgetBytes: 16_384,
	}
	followUp := func(cursor string) appwire.SessionStatusFollowUp {
		return appwire.SessionStatusFollowUp{
			Tool: "read_transcript",
			Arguments: appwire.SessionStatusArguments{Hub: appwire.SessionStatusTarget{
				ThreadWindowParams: params.ThreadWindowParams,
				Ref:                params.Ref, Cursor: cursor, ItemLimit: params.ItemLimit,
			}},
		}
	}
	tests := []struct {
		name string
		page appwire.ThreadTurnsListResponse
		want []appwire.SessionStatusFollowUp
	}{
		{
			name: "page then turns then legacy",
			page: appwire.ThreadTurnsListResponse{
				Window: &appwire.ThreadWindowResult{ContinuationCursor: "page"},
				Data: []appwire.Turn{
					{ID: "turn-1", Elision: &appwire.ThreadTurnElision{ContinuationCursor: "turn-1"}},
					{ID: "turn-2", Elision: &appwire.ThreadTurnElision{ContinuationCursor: "turn-2"}},
				},
				NextCursor: "legacy",
			},
			want: []appwire.SessionStatusFollowUp{followUp("page"), followUp("turn-1"), followUp("turn-2"), followUp("legacy")},
		},
		{
			name: "equal cursors retain first occurrence",
			page: appwire.ThreadTurnsListResponse{
				Window: &appwire.ThreadWindowResult{ContinuationCursor: "same"},
				Data: []appwire.Turn{
					{ID: "turn-1", Elision: &appwire.ThreadTurnElision{ContinuationCursor: "same"}},
					{ID: "turn-2", Elision: &appwire.ThreadTurnElision{ContinuationCursor: "other"}},
				},
				NextCursor: "same",
			},
			want: []appwire.SessionStatusFollowUp{followUp("same"), followUp("other")},
		},
		{name: "absent cursors", page: appwire.ThreadTurnsListResponse{Data: []appwire.Turn{{ID: "turn-1"}}}, want: []appwire.SessionStatusFollowUp{}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := transcriptReadFollowUps(params, test.page)
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("follow-ups = %+v, want %+v", got, test.want)
			}
		})
	}
}

// A Manager read_transcript continuation must follow the initial page's
// hub-minted cursor through the source adapter's candidate paging, which
// resolves hub-owned cursors. Forwarding it directly to the source's
// ListTurns makes the daemon reject the foreign cursor as stale and deny
// the Manager all older history.
func TestManagerTurnsContinuationFollowsInitialCursor(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	const ref, instance = "local:manager-workspace", "manager-instance"
	path := filepath.Join(t.TempDir(), "manager-paged.transcript.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: instance})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 100 {
		if _, err := w.Record(schema.Turn{Format: schema.TurnFormatIdentity, TurnID: fmt.Sprintf("turn-%03d", i), Kind: schema.TurnUserInput, Message: llm.User(fmt.Sprintf("item-%03d", i))}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	length := w.RecordedLength()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	stack := newObservationDaemonStack(t, observationDaemonStackConfig{
		daemonConfig:   daemonserver.ServerConfig{HubToken: "test-token"},
		ref:            ref,
		instance:       instance,
		transcriptPath: path,
		bootGeneration: "7@manager",
		recordedLength: length,
	})
	source, sources, cfg := stack.source, stack.sources, stack.cfg
	server := appserver.NewServer(appserver.ServerConfig{})
	owner := &sessionOperations{cfg: cfg, sources: sources, relays: newHubRelay(server, cfg, sources), server: server}
	appserver.HandleTyped(server.Router(), appwire.MethodThreadRead, owner.Read)
	binding := &boundSessionOperations{owner: owner, local: source, binding: appwire.SessionBinding{Ref: ref, InstanceID: instance, HubID: "hub-test", BindingID: "binding"}}
	seen := map[string]bool{}
	cursor := ""
	for page := 1; ; page++ {
		params := appwire.ThreadTurnsListParams{Ref: ref, ItemLimit: 40}
		if cursor != "" {
			params.Cursor = cursor
		}
		response, err := binding.Invoke(ctx, appwire.SessionOperationRequest{Turns: &params})
		if err != nil {
			t.Fatalf("turns page %d (cursor %q): %v", page, cursor, err)
		}
		list := response.Turns
		if list == nil || len(list.Data) == 0 {
			t.Fatalf("turns page %d empty: %+v", page, list)
		}
		for _, turn := range list.Data {
			if seen[turn.ID] {
				t.Fatalf("turn %q repeated across pages", turn.ID)
			}
			seen[turn.ID] = true
		}
		if list.NextCursor == "" {
			break
		}
		if page > 10 {
			t.Fatalf("cursor chain did not exhaust after %d pages", page)
		}
		cursor = list.NextCursor
	}
	if len(seen) != 100 {
		t.Fatalf("walked %d distinct turns, want all 100", len(seen))
	}
}

type discoveryQuestionSource struct {
	*managerReadSource
	threads []appwire.Thread
}

func (s *discoveryQuestionSource) ListThreads(context.Context, appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
	return appwire.ThreadListResponse{Data: s.threads}, nil
}

func TestManagerDiscoveryRosterPopulationAndDroppedDelivery(t *testing.T) {
	t.Parallel()
	owner, local, remote, _ := managerReadFixture(t)
	question := &appwire.PendingQuestion{Question: "q-token", Count: 1, TurnID: "turn-token", CallID: "call-token"}
	root := local.thread
	root.ID, root.SessionID, root.Evener.Ref = "local-instance", "local-instance", "local:workspace-token"
	root.Evener.AskPending, root.Evener.PendingQuestion = true, question
	child := appwire.Thread{ID: "child", Evener: appwire.EvenerThread{Ref: "local:child", Kind: "subagent"}}
	disk := appwire.Thread{ID: "disk", Evener: appwire.EvenerThread{Ref: "local:disk"}}
	owner.sources.Add(&discoveryQuestionSource{managerReadSource: local, threads: []appwire.Thread{root, child, disk}})
	remote.thread.Evener.AskPending, remote.thread.Evener.PendingQuestion = true, question
	snapshot := navigationSnapshot{metas: []schema.SessionMeta{{ID: "local-instance"}, {ID: "child", IsSubagent: true}}, live: []hubcore.LiveEntry{
		{WorkspaceRef: "local:workspace-token", ThreadID: "different-token", SessionID: "local-instance", Status: appwire.ThreadStatusAwaiting, PendingAsk: true, PendingQuestion: question},
		{SourceID: "remote", ThreadID: "shared", SessionID: "remote:shared", Status: appwire.ThreadStatusAwaiting, PendingAsk: true, PendingQuestion: question},
		{SessionID: "child", Status: appwire.ThreadStatusAwaiting},
	}}
	// The Manager path deliberately passes no archive suppression decisions.
	entries, _ := hubcore.DeriveAttention(snapshot.metas, snapshot.live, nil)
	owner.rosterBroker().Publish(entries, rosterIdentities(snapshot))
	// No watch is registered, so there can be no successful push delivery.
	discovery, err := owner.discover(t.Context(), appwire.ManagerView{Manager: true}, appwire.ThreadListParams{IncludeSubagents: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(discovery.Threads.Data) != 4 {
		t.Fatalf("population=%+v", discovery.Threads.Data)
	}
	for _, row := range discovery.Threads.Data {
		switch row.Evener.Ref {
		case "local:workspace-token", "remote:shared":
			if !row.Evener.AskPending || row.Evener.PendingQuestion == nil || row.Evener.PendingQuestion.TurnID != "turn-token" || row.Evener.AttentionLevel != "needs_you" || row.Evener.AttentionAsOf == 0 {
				t.Fatalf("pull lost asking lane: %+v", row.Evener)
			}
		case "local:child", "local:disk":
			raw, _ := json.Marshal(row.Evener)
			var fields map[string]json.RawMessage
			_ = json.Unmarshal(raw, &fields)
			if _, ok := fields["attentionLevel"]; ok {
				t.Fatalf("outside-roster attention=%s", raw)
			}
			if _, ok := fields["attentionAsOf"]; ok {
				t.Fatalf("outside-roster moment=%s", raw)
			}
		default:
			t.Fatalf("unexpected ref %q", row.Evener.Ref)
		}
	}
}

func TestManagerDiscoveryKeepsFresherAskBesideStaleAttention(t *testing.T) {
	t.Parallel()
	owner, local, remote, _ := managerReadFixture(t)
	remote.empty = true
	local.thread.Evener.AskPending = true
	local.thread.Evener.PendingQuestion = &appwire.PendingQuestion{Question: "new-q-token", Count: 1}
	owner.rosterBroker().Publish(map[string]appwire.AttentionEntry{"old-identity": {ID: "old-identity", Level: "idle", PublishedAt: 1700000000001}}, func(string) (rosterIdentity, bool) {
		return rosterIdentity{Ref: "local:shared", InstanceID: "instance-local"}, true
	})
	got, err := owner.discover(t.Context(), appwire.ManagerView{Manager: true}, appwire.ThreadListParams{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Threads.Data) != 1 {
		t.Fatalf("rows=%+v", got.Threads.Data)
	}
	row := got.Threads.Data[0].Evener
	if !row.AskPending || row.PendingQuestion == nil || row.PendingQuestion.Question != "new-q-token" || row.AttentionLevel != "idle" || row.AttentionAsOf != 1700000000001 {
		t.Fatalf("skew lost source fact or observation moment: %+v", row)
	}
}
