package appsource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/rendezvous"
)

func isTranscriptItemCursorStale(err error) bool {
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		return false
	}
	data, ok := appwire.DecodedErrorData(wire.Data)
	return ok && data.EvenerErrorInfo == appwire.ErrorTranscriptItemCursorStale
}

func outlinePositions(start, end int) []appwire.Turn {
	items := make([]appwire.ThreadItem, 0, end-start+1)
	for position := start; position <= end; position++ {
		at := appwire.ThreadItemPosition{Entry: uint64(position)}
		key := fmt.Sprintf("outline-key-%d", position)
		items = append(items, appwire.ThreadItem{
			ID:            key,
			Type:          "agentMessage",
			TranscriptKey: key,
			Position:      &at,
		})
	}
	return []appwire.Turn{{ID: "turn-outline", ItemsView: appwire.TurnItemsViewFragment, Items: items}}
}

func outlineReadResponse(turns []appwire.Turn, incarnation, older string) appwire.ThreadReadResponse {
	return appwire.ThreadReadResponse{
		Thread:      appwire.Thread{ID: "thread-outline", Evener: appwire.EvenerThread{Ref: "local:thread-outline"}, Turns: turns},
		Snapshot:    &appwire.SnapshotIdentity{Incarnation: incarnation},
		OlderCursor: older,
	}
}

func relayRequestParams[T any](t *testing.T, request appwire.Request) T {
	t.Helper()
	var params T
	if err := json.Unmarshal(request.Params, &params); err != nil {
		t.Fatalf("decode %s params: %v", request.Method, err)
	}
	return params
}

func relayLeaseDemands(t *testing.T, session *relaySession, lease RelaySessionLease) map[string]relaySubscriptionDemand {
	t.Helper()
	concrete, ok := lease.(*relaySessionLease)
	if !ok {
		t.Fatalf("lease type = %T, want *relaySessionLease", lease)
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.leases[concrete.id] != concrete {
		t.Fatalf("lease %d is not live", concrete.id)
	}
	demands := make(map[string]relaySubscriptionDemand, len(concrete.subscribedRefs))
	maps.Copy(demands, concrete.subscribedRefs)
	return demands
}

func relayRouteLease(t *testing.T, lease RelaySessionLease) RelaySessionRoutePublicationLease {
	t.Helper()
	routeLease, ok := lease.(RelaySessionRoutePublicationLease)
	if !ok {
		t.Fatalf("lease type = %T, want route publication lease", lease)
	}
	return routeLease
}

func TestRelaySessionOutlineUnsupportedLeavesNoState(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", ItemsView: appwire.ItemsViewOutline, IncludeTurns: true}
	lease, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatalf("AcquireRelaySession: %v", err)
	}
	defer lease.Close()

	if _, err := lease.Read(t.Context(), params); !appwire.IsOutlineUnsupported(err) {
		t.Fatalf("outline read on a legacy daemon = %v, want outline unsupported", err)
	}
	select {
	case call := <-daemon.reads:
		t.Fatalf("outline read reached the daemon: %s", call.request.Method)
	default:
	}
	session := relaySessionFor(t, source)
	session.mu.Lock()
	stored := session.readParams
	plan := session.recoveryReadPlanLocked()
	session.mu.Unlock()
	if stored.Ref != "" || stored.IncludeTurns || stored.ItemsView != "" || stored.ItemLimit != 0 || stored.Subscribe {
		t.Fatalf("refused outline read mutated session params: %+v", stored)
	}
	if plan != nil {
		t.Fatalf("refused outline read left a recovery plan: %+v", plan)
	}
	if demands := relayLeaseDemands(t, session, lease); len(demands) != 0 {
		t.Fatalf("refused outline read left demand: %+v", demands)
	}
}

func TestRelaySessionLegacyReadClampsItemLimit(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{
		Ref:          "local:thread-1",
		Subscribe:    true,
		IncludeTurns: true,
		ItemsView:    string(appwire.TurnItemsViewFull),
		ItemLimit:    100,
	}
	lease, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatalf("AcquireRelaySession: %v", err)
	}
	defer lease.Close()
	read := readRelayAsync(t.Context(), lease, params)
	call := <-daemon.reads
	forwarded := relayRequestParams[appwire.ThreadReadParams](t, call.request)
	if forwarded.ItemLimit != appwire.TranscriptItemPageLimit {
		t.Fatalf("legacy forwarded item limit = %d, want %d", forwarded.ItemLimit, appwire.TranscriptItemPageLimit)
	}
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "legacy"))
	outcome := <-read
	if outcome.err != nil {
		t.Fatalf("Read: %v", outcome.err)
	}
	if !outcome.result.Handoff.Commit() {
		t.Fatal("handoff commit lost")
	}
}

func TestRelaySessionPostCaptureFailureKeepsExistingDemand(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	lease, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatalf("AcquireRelaySession: %v", err)
	}
	defer lease.Close()
	session := relaySessionFor(t, source)

	first := readRelayAsync(t.Context(), lease, params)
	firstCall := <-daemon.reads
	firstCall.transport.recv <- appwire.ResponseMessage(firstCall.request.ID, relaySnapshot("thread-1", "first"))
	firstOutcome := <-first
	if firstOutcome.err != nil {
		t.Fatalf("first read: %v", firstOutcome.err)
	}
	if !firstOutcome.result.Handoff.Commit() {
		t.Fatal("first handoff commit lost")
	}

	failing := errors.New("route publication failed")
	second := make(chan error, 1)
	go func() {
		_, err := relayRouteLease(t, lease).ReadWithRoutePublication(t.Context(), params, &RelayRoutePublication{
			Publish: func(context.Context, appwire.Thread) error { return failing },
		})
		second <- err
	}()
	secondCall := <-daemon.reads
	secondCall.transport.recv <- appwire.ResponseMessage(secondCall.request.ID, relaySnapshot("thread-1", "second"))
	if err := <-second; !errors.Is(err, failing) {
		t.Fatalf("second read = %v, want publication failure", err)
	}
	demands := relayLeaseDemands(t, session, lease)
	if _, ok := demands["local:thread-1"]; !ok {
		t.Fatalf("failed refresh dropped the lease's existing demand: %+v", demands)
	}
	select {
	case request := <-daemon.unsubscribes:
		t.Fatalf("failed refresh withdrew existing demand: %+v", request)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestRelaySessionPostCaptureFailureRollsBackNewDemand(t *testing.T) {
	source, daemon := newRelayTestSource(t, []rendezvous.Entry{relayEntry("thread-1")})
	params := appwire.ThreadReadParams{Ref: "local:thread-1", Subscribe: true}
	lease, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatalf("AcquireRelaySession: %v", err)
	}
	defer lease.Close()
	session := relaySessionFor(t, source)

	failing := errors.New("route publication failed")
	read := make(chan error, 1)
	go func() {
		_, err := relayRouteLease(t, lease).ReadWithRoutePublication(t.Context(), params, &RelayRoutePublication{
			Publish: func(context.Context, appwire.Thread) error { return failing },
		})
		read <- err
	}()
	call := <-daemon.reads
	call.transport.recv <- appwire.ResponseMessage(call.request.ID, relaySnapshot("thread-1", "new"))
	if err := <-read; !errors.Is(err, failing) {
		t.Fatalf("read = %v, want publication failure", err)
	}
	if demands := relayLeaseDemands(t, session, lease); len(demands) != 0 {
		t.Fatalf("failed read left demand behind: %+v", demands)
	}
	select {
	case request := <-daemon.unsubscribes:
		forwarded := relayRequestParams[appwire.ThreadUnsubscribeParams](t, request)
		if forwarded.Ref != "local:thread-1" {
			t.Fatalf("withdrawal ref = %q, want local:thread-1", forwarded.Ref)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("failed read never withdrew its new subscription")
	}
}

func TestRelaySessionRecoveryReplaysMetadataOnlyStableRef(t *testing.T) {
	root := relayEntry("thread-1")
	root.WorkspaceRef = "local:thread-1"
	alias := LocalDaemonEntry{
		Entry:          root,
		SessionID:      "instance-1",
		OwnerSessionID: "thread-1",
		ReadOnlyAlias:  true,
	}
	source := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
		return []LocalDaemonEntry{{Entry: root}, alias}
	}, nil)
	daemon := &relayTestDaemon{reads: make(chan relayReadCall, 16), unsubscribes: make(chan appwire.Request, 16)}
	source.dial = relayTestDial(daemon)

	params := appwire.ThreadReadParams{
		Ref:          "local:instance-1",
		Subscribe:    true,
		IncludeTurns: true,
		ItemsView:    string(appwire.TurnItemsViewFull),
		ItemLimit:    200,
		HeldSnapshot: &appwire.SnapshotIdentity{Incarnation: "held"},
	}
	lease, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatalf("AcquireRelaySession: %v", err)
	}
	defer lease.Close()
	first := readRelayAsync(t.Context(), lease, params)
	firstCall := <-daemon.reads
	stable := appwire.ThreadReadResponse{Thread: appwire.Thread{
		ID:     "instance-1",
		Source: "local",
		Evener: appwire.EvenerThread{Ref: "local:thread-1"},
	}}
	firstCall.transport.recv <- appwire.ResponseMessage(firstCall.request.ID, stable)
	firstOutcome := <-first
	if firstOutcome.err != nil {
		t.Fatalf("first read: %v", firstOutcome.err)
	}
	if !firstOutcome.result.Handoff.Commit() {
		t.Fatal("first handoff commit lost")
	}

	session := relaySessionFor(t, source)
	session.mu.Lock()
	plan := session.recoveryReadPlanLocked()
	session.mu.Unlock()
	if len(plan) != 1 {
		t.Fatalf("recovery plan = %+v, want one metadata read", plan)
	}
	metadata := plan[0]
	if metadata.Ref != "local:thread-1" || !metadata.Subscribe {
		t.Fatalf("recovery params = %+v, want stable ref with subscription demand", metadata)
	}
	assertMetadataOnlyRead(t, metadata)

	recovery := make(chan relayReadOutcome, 1)
	go func() {
		result, err := session.read(t.Context(), nil, metadata)
		recovery <- relayReadOutcome{result: result, err: err}
	}()
	recoveryCall := <-daemon.reads
	forwarded := relayRequestParams[appwire.ThreadReadParams](t, recoveryCall.request)
	if forwarded.Ref != "local:thread-1" || !forwarded.Subscribe {
		t.Fatalf("recovery wire params = %+v, want stable root ref and subscribe", forwarded)
	}
	assertMetadataOnlyRead(t, forwarded)
	recoveryCall.transport.recv <- appwire.ResponseMessage(recoveryCall.request.ID, relaySnapshot("thread-1", "recovered"))
	outcome := <-recovery
	if outcome.err != nil {
		t.Fatalf("recovery read: %v", outcome.err)
	}
	if !outcome.result.Handoff.Abort() {
		t.Fatal("recovery handoff abort lost")
	}
}

func TestRelaySessionRecoveryReplaysDescendantByWireRef(t *testing.T) {
	root := relayEntry("thread-1")
	root.WorkspaceRef = "local:thread-1"
	child := LocalDaemonEntry{
		Entry:          root,
		SessionID:      "child",
		OwnerSessionID: "thread-1",
		ReadOnlyAlias:  true,
	}
	source := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
		return []LocalDaemonEntry{{Entry: root}, child}
	}, nil)
	daemon := &relayTestDaemon{reads: make(chan relayReadCall, 16), unsubscribes: make(chan appwire.Request, 16)}
	source.dial = relayTestDial(daemon)

	params := appwire.ThreadReadParams{Ref: "local:child", Subscribe: true, IncludeTurns: true}
	lease, err := source.acquireRelaySession(params)
	if err != nil {
		t.Fatalf("AcquireRelaySession: %v", err)
	}
	defer lease.Close()
	first := readRelayAsync(t.Context(), lease, params)
	firstCall := <-daemon.reads
	descendant := appwire.ThreadReadResponse{Thread: appwire.Thread{
		ID:     "child",
		Source: "local",
		Evener: appwire.EvenerThread{Ref: "local:child", Kind: "subagent"},
	}}
	firstCall.transport.recv <- appwire.ResponseMessage(firstCall.request.ID, descendant)
	firstOutcome := <-first
	if firstOutcome.err != nil {
		t.Fatalf("first read: %v", firstOutcome.err)
	}
	if !firstOutcome.result.Handoff.Commit() {
		t.Fatal("first handoff commit lost")
	}

	session := relaySessionFor(t, source)
	session.mu.Lock()
	plan := session.recoveryReadPlanLocked()
	session.mu.Unlock()
	if len(plan) != 1 {
		t.Fatalf("recovery plan = %+v, want one metadata read", plan)
	}
	if plan[0].Ref != "local:child" || !plan[0].Subscribe {
		t.Fatalf("descendant recovery params = %+v, want the wire ref and subscription demand", plan[0])
	}
	assertMetadataOnlyRead(t, plan[0])

	recovery := make(chan relayReadOutcome, 1)
	go func() {
		result, err := session.read(t.Context(), nil, plan[0])
		recovery <- relayReadOutcome{result: result, err: err}
	}()
	recoveryCall := <-daemon.reads
	forwarded := relayRequestParams[appwire.ThreadReadParams](t, recoveryCall.request)
	if forwarded.Ref != "local:child" || !forwarded.Subscribe {
		t.Fatalf("descendant recovery wire params = %+v, want the wire ref", forwarded)
	}
	assertMetadataOnlyRead(t, forwarded)
	recoveryCall.transport.recv <- appwire.ResponseMessage(recoveryCall.request.ID, descendant)
	outcome := <-recovery
	if outcome.err != nil {
		t.Fatalf("recovery read: %v", outcome.err)
	}
	if !outcome.result.Handoff.Abort() {
		t.Fatal("recovery handoff abort lost")
	}
}

func TestRelaySessionRecoveryReplaysMetadataOnly(t *testing.T) {
	root := relayEntry("thread-1")
	root.WorkspaceRef = "local:thread-1"
	for _, tc := range []struct {
		name             string
		alias            LocalDaemonEntry
		params           appwire.ThreadReadParams
		response         appwire.ThreadReadResponse
		expectedRef      string
		recoveryResponse appwire.ThreadReadResponse
	}{
		{
			name: "stable root ref",
			alias: LocalDaemonEntry{
				Entry:          root,
				SessionID:      "instance-1",
				OwnerSessionID: "thread-1",
				ReadOnlyAlias:  true,
			},
			params: appwire.ThreadReadParams{
				Ref:          "local:instance-1",
				Subscribe:    true,
				IncludeTurns: true,
				ItemsView:    string(appwire.TurnItemsViewFull),
				ItemLimit:    200,
				HeldSnapshot: &appwire.SnapshotIdentity{Incarnation: "held"},
			},
			response: appwire.ThreadReadResponse{Thread: appwire.Thread{
				ID:     "instance-1",
				Source: "local",
				Evener: appwire.EvenerThread{Ref: "local:thread-1"},
			}},
			expectedRef:      "local:thread-1",
			recoveryResponse: relaySnapshot("thread-1", "recovered"),
		},
		{
			name: "descendant wire ref",
			alias: LocalDaemonEntry{
				Entry:          root,
				SessionID:      "child",
				OwnerSessionID: "thread-1",
				ReadOnlyAlias:  true,
			},
			params: appwire.ThreadReadParams{Ref: "local:child", Subscribe: true, IncludeTurns: true},
			response: appwire.ThreadReadResponse{Thread: appwire.Thread{
				ID:     "child",
				Source: "local",
				Evener: appwire.EvenerThread{Ref: "local:child", Kind: "subagent"},
			}},
			expectedRef: "local:child",
			recoveryResponse: appwire.ThreadReadResponse{Thread: appwire.Thread{
				ID:     "child",
				Source: "local",
				Evener: appwire.EvenerThread{Ref: "local:child", Kind: "subagent"},
			}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
				return []LocalDaemonEntry{{Entry: root}, tc.alias}
			}, nil)
			daemon := &relayTestDaemon{reads: make(chan relayReadCall, 16), unsubscribes: make(chan appwire.Request, 16)}
			source.dial = relayTestDial(daemon)

			lease := acquireRelayLease(t, source, tc.params)
			defer lease.Close()
			firstCall, first := relayReadRequest(t.Context(), lease, tc.params, daemon)
			replyRelaySnapshot(firstCall, tc.response)
			commitRelayHandoff(t, relayReadOutcomeFor(t, first).result.Handoff)

			session := relaySessionFor(t, source)
			session.mu.Lock()
			plan := session.recoveryReadPlanLocked()
			session.mu.Unlock()
			if len(plan) != 1 {
				t.Fatalf("recovery plan = %+v, want one metadata read", plan)
			}
			metadata := plan[0]
			if metadata.Ref != tc.expectedRef || !metadata.Subscribe {
				t.Fatalf("recovery params = %+v, want ref %q with subscription demand", metadata, tc.expectedRef)
			}
			assertMetadataOnlyRead(t, metadata)

			recovery := make(chan relayReadOutcome, 1)
			go func() {
				result, err := session.read(t.Context(), nil, metadata)
				recovery <- relayReadOutcome{result: result, err: err}
			}()
			recoveryCall := <-daemon.reads
			forwarded := relayRequestParams[appwire.ThreadReadParams](t, recoveryCall.request)
			if forwarded.Ref != tc.expectedRef || !forwarded.Subscribe {
				t.Fatalf("recovery wire params = %+v, want ref %q and subscribe", forwarded, tc.expectedRef)
			}
			assertMetadataOnlyRead(t, forwarded)
			replyRelaySnapshot(recoveryCall, tc.recoveryResponse)
			outcome := <-recovery
			if outcome.err != nil {
				t.Fatalf("recovery read: %v", outcome.err)
			}
			if !outcome.result.Handoff.Abort() {
				t.Fatal("recovery handoff abort lost")
			}
		})
	}
}

func assertMetadataOnlyRead(t *testing.T, params appwire.ThreadReadParams) {
	t.Helper()
	if params.IncludeTurns || params.ItemsView != "" || params.ItemLimit != 0 || params.HeldSnapshot != nil || params.TurnWindow != nil || params.FetchCursor != "" {
		t.Fatalf("recovery read is not metadata-only: %+v", params)
	}
}

type outlineDaemonFixture struct {
	features appwire.FeatureSet
	dispatch func(*appwire.Request) (any, error)
	mu       sync.Mutex
	calls    []appwire.Request
}

func (f *outlineDaemonFixture) recordedCalls() []appwire.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]appwire.Request(nil), f.calls...)
}

func newOutlineDaemonSource(t *testing.T, fixture *outlineDaemonFixture) *LocalDaemonSource {
	t.Helper()
	entry := rendezvous.Entry{
		Protocol:     appwire.ProtocolVersion,
		Endpoint:     "ws://local-outline",
		SourceID:     "local",
		ThreadID:     "thread-outline",
		SessionID:    "thread-outline",
		WorkspaceRef: "local:thread-outline",
		InstanceID:   "instance-1",
	}
	source := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
		return []LocalDaemonEntry{{Entry: entry}}
	}, nil)
	source.dial = func(_ context.Context, _ string, _ *http.Client, _ http.Header) (appwire.Transport, error) {
		return newScriptedReplyTransport(false, func(request *appwire.Request) (any, error) {
			if request.Method == appwire.MethodInitialize {
				return appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion, Features: fixture.features}, nil
			}
			fixture.mu.Lock()
			fixture.calls = append(fixture.calls, *request)
			fixture.mu.Unlock()
			return fixture.dispatch(request)
		}), nil
	}
	return source
}

func TestLocalDaemonOutlineFeatureGate(t *testing.T) {
	fixture := &outlineDaemonFixture{dispatch: func(request *appwire.Request) (any, error) {
		switch request.Method {
		case appwire.MethodThreadRead:
			return outlineReadResponse(outlinePositions(1, 3), "inc-1", ""), nil
		case appwire.MethodThreadTurnsList:
			return appwire.ThreadTurnsListResponse{Data: outlinePositions(1, 3), Snapshot: &appwire.SnapshotIdentity{Incarnation: "inc-1"}}, nil
		case appwire.MethodThreadHistoryItemsFetch:
			return appwire.ThreadHistoryItemsFetchResponse{}, nil
		}
		return nil, nil
	}}
	source := newOutlineDaemonSource(t, fixture)
	entry := rendezvous.Entry{Protocol: appwire.ProtocolVersion, Endpoint: "ws://local-outline", SourceID: "local", ThreadID: "thread-outline", SessionID: "thread-outline"}
	outline := appwire.ThreadReadParams{Ref: "local:thread-outline", ItemsView: appwire.ItemsViewOutline, IncludeTurns: true}
	if _, err := source.ReadThreadAtEntry(t.Context(), entry, outline); !appwire.IsOutlineUnsupported(err) {
		t.Fatalf("legacy outline read = %v, want outline unsupported", err)
	}
	if calls := fixture.recordedCalls(); len(calls) != 0 {
		t.Fatalf("refused outline read reached the daemon: %+v", calls)
	}

	full := outline
	full.ItemsView = string(appwire.TurnItemsViewFull)
	full.ItemLimit = 200
	if _, err := source.ReadThreadAtEntry(t.Context(), entry, full); err != nil {
		t.Fatalf("legacy full read: %v", err)
	}
	calls := fixture.recordedCalls()
	if len(calls) != 1 {
		t.Fatalf("legacy full read calls = %d, want 1", len(calls))
	}
	forwarded := relayRequestParams[appwire.ThreadReadParams](t, calls[0])
	if forwarded.ItemLimit != appwire.TranscriptItemPageLimit {
		t.Fatalf("legacy read forwarded limit = %d, want %d", forwarded.ItemLimit, appwire.TranscriptItemPageLimit)
	}

	fixture.mu.Lock()
	fixture.calls = nil
	fixture.mu.Unlock()
	listOutline := appwire.ThreadTurnsListParams{Ref: "local:thread-outline", ItemsView: appwire.ItemsViewOutline}
	if _, err := source.ListTurns(t.Context(), listOutline); !appwire.IsOutlineUnsupported(err) {
		t.Fatalf("legacy outline list = %v, want outline unsupported", err)
	}
	if calls := fixture.recordedCalls(); len(calls) != 0 {
		t.Fatalf("refused outline list reached the daemon: %+v", calls)
	}

	if _, err := source.FetchHistoryItems(t.Context(), appwire.ThreadHistoryItemsFetchParams{Ref: "local:thread-outline", Incarnation: "inc-1", Positions: []appwire.ThreadItemPosition{{Entry: 1}}}); !appwire.IsOutlineUnsupported(err) {
		t.Fatalf("legacy history items fetch = %v, want outline unsupported", err)
	}
	if calls := fixture.recordedCalls(); len(calls) != 0 {
		t.Fatalf("refused history items fetch reached the daemon: %+v", calls)
	}

	windowed := outline
	windowed.TurnWindow = &appwire.ThreadTurnWindow{Latest: 1}
	if _, err := source.ReadThread(t.Context(), windowed); !appwire.IsOutlineUnsupported(err) {
		t.Fatalf("legacy outline window read = %v, want outline unsupported", err)
	}
}

func TestLocalDaemonOutlineStatelessContinuation(t *testing.T) {
	pageIncarnation := "inc-1"
	pageBefore := (*appwire.ThreadItemPosition)(nil)
	var pageCalls atomic.Int32
	fixture := &outlineDaemonFixture{
		features: appwire.FeatureSet{HistoryOutlineV1: true},
		dispatch: func(request *appwire.Request) (any, error) {
			if request.Method != appwire.MethodThreadTurnsList {
				return nil, fmt.Errorf("unexpected %s", request.Method)
			}
			var params appwire.ThreadTurnsListParams
			if err := json.Unmarshal(request.Params, &params); err != nil {
				return nil, err
			}
			pageBefore = params.Before
			pageCalls.Add(1)
			return appwire.ThreadTurnsListResponse{
				Data:     outlinePositions(1, 500),
				Snapshot: &appwire.SnapshotIdentity{Incarnation: pageIncarnation},
			}, nil
		},
	}
	source := newOutlineDaemonSource(t, fixture)
	read := appwire.ThreadReadParams{Ref: "local:thread-outline", ItemsView: appwire.ItemsViewOutline, IncludeTurns: true}
	response := outlineReadResponse(outlinePositions(1, 1500), "inc-1", "native-older")
	result, err := source.ItemCandidatesFromRead(t.Context(), read, response)
	if err != nil {
		t.Fatalf("ItemCandidatesFromRead: %v", err)
	}
	if len(result.Candidates.Candidates) != 1000 || result.Exhausted {
		t.Fatalf("outline read page = %d candidates, exhausted=%v; want 1000,false", len(result.Candidates.Candidates), result.Exhausted)
	}
	if result.Identity.Incarnation != "inc-1" {
		t.Fatalf("outline identity incarnation = %q, want inc-1", result.Identity.Incarnation)
	}
	if result.Candidates.OlderCursor == "" {
		t.Fatal("outline read minted no continuation")
	}
	if _, _, err := appitempaging.DecodeCursorForRef(result.Candidates.OlderCursor, result.Identity.ThreadRef); err != nil {
		t.Fatalf("outline continuation does not decode for %q: %v", result.Identity.ThreadRef, err)
	}
	if count := retainedPagingStateCount(t, source.itemSnapshots); count != 0 {
		t.Fatalf("outline read retained %d local paging states", count)
	}

	list := appwire.ThreadTurnsListParams{Ref: "local:thread-outline", ItemsView: appwire.ItemsViewOutline, Cursor: result.Candidates.OlderCursor}
	next, err := source.ListItemCandidates(t.Context(), list)
	if err != nil {
		t.Fatalf("cursor ListItemCandidates: %v", err)
	}
	if pageBefore == nil || pageBefore.Entry != 501 {
		t.Fatalf("forwarded boundary = %+v, want entry 501", pageBefore)
	}
	if len(next.Candidates.Candidates) != 500 || !next.Exhausted {
		t.Fatalf("outline page = %d candidates, exhausted=%v; want 500,true", len(next.Candidates.Candidates), next.Exhausted)
	}
	if count := retainedPagingStateCount(t, source.itemSnapshots); count != 0 {
		t.Fatalf("outline continuation retained %d local paging states", count)
	}
	if pageCalls.Load() != 1 {
		t.Fatalf("outline continuation made %d daemon pages, want 1", pageCalls.Load())
	}

	pageIncarnation = "inc-2"
	if _, err := source.ListItemCandidates(t.Context(), list); !isTranscriptItemCursorStale(err) {
		t.Fatalf("stale outline continuation = %v, want stale cursor", err)
	}

	pageIncarnation = "inc-1"
	cursorless := appwire.ThreadTurnsListParams{Ref: "local:thread-outline", ItemsView: appwire.ItemsViewOutline, Before: &appwire.ThreadItemPosition{Entry: 501}}
	before, err := source.ListItemCandidates(t.Context(), cursorless)
	if err != nil {
		t.Fatalf("cursorless ListItemCandidates: %v", err)
	}
	if len(before.Candidates.Candidates) != 500 || !before.Exhausted {
		t.Fatalf("cursorless outline page = %d candidates, exhausted=%v; want 500,true", len(before.Candidates.Candidates), before.Exhausted)
	}
}
