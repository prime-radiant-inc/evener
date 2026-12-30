package server

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/testwait"
)

func TestPendingAskRowClampsWholeSet(t *testing.T) {
	t.Parallel()
	s := NewServer(ServerConfig{})
	setAppIdentity(t, s, "local", "root")
	state := &appwire.PendingAskState{Version: 1, InstanceID: "root", BootGeneration: "1", Revision: 1, CalllessCount: 2}
	for i := range appwire.MaxPendingAskComposites + 1 {
		state.Calls = append(state.Calls, appwire.PendingAskCall{TurnID: "turn", CallID: strconv.Itoa(i)})
	}
	state.CompositeTotal = len(state.Calls)
	s.SetThreadEnvelopeSource(&pendingAskEnvelopeSource{sample: func() *appwire.PendingAskState { return state }})
	s.RefreshThreadEnvelope()
	row := readThreadOverWire(t, s, "local:root")
	got := row.Evener.PendingAsk
	if len(got.Calls) != appwire.MaxPendingAskComposites || got.CompositeTotal != len(state.Calls) || !got.CallsTruncated || got.CalllessCount != 2 {
		t.Fatalf("projected pending set=%+v", got)
	}
	if len(state.Calls) != appwire.MaxPendingAskComposites+1 || state.CallsTruncated {
		t.Fatal("projection mutated the whole-set owner")
	}
	if !row.Evener.Capabilities.AskFence {
		t.Fatal("daemon did not advertise ask fence and pager")
	}
}

func TestPendingAskPageWireRequest(t *testing.T) {
	t.Parallel()
	s := NewServer(ServerConfig{})
	setAppIdentity(t, s, "local", "root")
	state := &appwire.PendingAskState{Version: 1, InstanceID: "root", BootGeneration: "1", Revision: 0, Calls: []appwire.PendingAskCall{{TurnID: "turn", CallID: "a"}, {TurnID: "turn", CallID: "b"}}, CompositeTotal: 2, CalllessCount: 3}
	s.SetThreadEnvelopeSource(&pendingAskEnvelopeSource{sample: func() *appwire.PendingAskState { return state }})
	s.RefreshThreadEnvelope()
	conn := s.AppServer().NewConnection("pending-ask-page")
	init := conn.HandleMessage(context.Background(), appwire.RequestMessage(appwire.NewIntID(1), appwire.MethodInitialize, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}))
	if init.Kind() != appwire.MessageResponse {
		t.Fatalf("initialize kind=%v", init.Kind())
	}
	message := conn.HandleMessage(context.Background(), appwire.RequestMessage(appwire.NewIntID(2), appwire.MethodThreadRead, json.RawMessage(`{"ref":"local:root","expectedAskRevision":0,"expectedAskBootGeneration":"1","offset":1,"limit":1}`)))
	if message.Kind() != appwire.MessageResponse {
		t.Fatalf("page response kind=%v", message.Kind())
	}
	response, ok := message.Response.Result.(appwire.ThreadReadResponse)
	if !ok {
		t.Fatalf("page response type=%T", message.Response.Result)
	}
	encoded, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	var pageFields map[string]json.RawMessage
	if err := json.Unmarshal(fields["pendingAskPage"], &pageFields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"composites", "total", "calllessCount"} {
		if _, present := pageFields[key]; !present {
			t.Fatalf("page lacks wire field %q", key)
		}
	}
	if _, present := pageFields["nextOffset"]; present {
		t.Fatal("completed page encoded a nextOffset field")
	}
	var wire struct {
		PendingAskPage *struct {
			Composites    []appwire.PendingAskCall
			Total         int
			NextOffset    *int
			CalllessCount int
		}
	}
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.PendingAskPage == nil {
		t.Fatal("page request returned no pendingAskPage")
	}
	got := wire.PendingAskPage
	if len(got.Composites) != 1 || got.Composites[0].CallID != "b" || got.Total != 2 || got.NextOffset != nil || got.CalllessCount != 3 {
		t.Fatalf("page=%+v", got)
	}
}

func TestPendingAskPageFencesAndIteration(t *testing.T) {
	t.Parallel()
	s := NewServer(ServerConfig{})
	setAppIdentity(t, s, "local", "root")
	state := &appwire.PendingAskState{Version: 1, InstanceID: "root", BootGeneration: "2", Revision: 3, CalllessCount: 2, CompositeTotal: 3, Calls: []appwire.PendingAskCall{{TurnID: "t1", CallID: "a"}, {TurnID: "t2", CallID: "b"}, {TurnID: "t2", CallID: "c"}}}
	s.SetThreadEnvelopeSource(&pendingAskEnvelopeSource{sample: func() *appwire.PendingAskState { return state }})
	s.RefreshThreadEnvelope()
	rev := uint64(3)
	base := appwire.ThreadReadParams{Ref: "local:root", ExpectedAskRevision: &rev, ExpectedAskBootGeneration: "2"}
	var seen []appwire.PendingAskCall
	offset, limit := 0, 1
	for {
		p := base
		p.Offset = &offset
		p.Limit = &limit
		response, err := s.handleAppThreadRead(context.Background(), p)
		if err != nil {
			t.Fatal(err)
		}
		page := response.PendingAskPage
		if page == nil {
			t.Fatal("page absent")
		}
		if page.Total != 3 || page.CalllessCount != 2 {
			t.Fatalf("page counts=%+v", page)
		}
		seen = append(seen, page.Composites...)
		if page.NextOffset == nil {
			break
		}
		if *page.NextOffset <= offset {
			t.Fatal("page did not advance")
		}
		offset = *page.NextOffset
	}
	if !reflect.DeepEqual(seen, state.Calls) {
		t.Fatalf("iteration=%+v", seen)
	}
	for _, tc := range []struct {
		name                string
		offset, limit, want int
	}{
		{"negative offset", -4, 1, 1}, {"negative limit", 0, -1, 3}, {"zero limit", 0, 0, 3}, {"huge limit", 0, math.MaxInt, 3}, {"at end", 3, 1, 0}, {"past end", math.MaxInt, math.MaxInt, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := base
			p.Offset = &tc.offset
			p.Limit = &tc.limit
			response, err := s.handleAppThreadRead(context.Background(), p)
			if err != nil {
				t.Fatal(err)
			}
			page := response.PendingAskPage
			if page == nil || len(page.Composites) != tc.want {
				t.Fatalf("page=%+v", page)
			}
			if tc.want == 0 && (page.Composites == nil || page.NextOffset != nil) {
				t.Fatalf("noncanonical end=%+v", page)
			}
		})
	}
	for _, change := range []string{"append", "restart", "empty"} {
		t.Run(change, func(t *testing.T) {
			next := *state
			switch change {
			case "append":
				next.Revision++
				next.Calls = append(append([]appwire.PendingAskCall{}, state.Calls...), appwire.PendingAskCall{TurnID: "t3", CallID: "d"})
			case "restart":
				next.BootGeneration = "3"
			case "empty":
				next.Calls = nil
				next.CalllessCount = 0
			}
			current := state
			state = &next
			defer func() { state = current }()
			_, err := s.handleAppThreadRead(context.Background(), base)
			var wire appwire.WireError
			if !errors.As(err, &wire) {
				t.Fatalf("missing typed mismatch: %v", err)
			}
			data, ok := wire.Data.(appwire.ErrorData)
			if !ok || data.EvenerErrorInfo != appwire.ErrorAskFenceMismatch {
				t.Fatalf("wrong mismatch=%+v", wire)
			}
		})
	}
	for _, ref := range []string{"local:missing", "remote:root", "not-a-ref"} {
		t.Run(ref, func(t *testing.T) {
			p := base
			p.Ref = ref
			p.ThreadID = "root"
			if _, err := s.handleAppThreadRead(context.Background(), p); err == nil {
				t.Fatal("page silently served another target")
			}
		})
	}
}

func TestPendingAskPageSamplesOutsideProjectionLocks(t *testing.T) {
	t.Parallel()
	for _, replace := range []bool{false, true} {
		t.Run(map[bool]string{false: "unchanged", true: "source replaced"}[replace], func(t *testing.T) {
			s := NewServer(ServerConfig{})
			setAppIdentity(t, s, "local", "root")
			sampled, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			var block atomic.Bool
			state := &appwire.PendingAskState{Version: 1, InstanceID: "root", BootGeneration: "1", Revision: 1, CalllessCount: 2, Calls: []appwire.PendingAskCall{}}
			source := &pendingAskEnvelopeSource{question: &appwire.PendingQuestion{Count: 2}, sample: func() *appwire.PendingAskState {
				if block.Load() {
					close(sampled)
					<-release
				}
				return state
			}}
			s.SetThreadEnvelopeSource(source)
			s.RefreshThreadEnvelope()
			block.Store(true)
			result := make(chan error, 1)
			go func() {
				response, err := s.handleAppThreadRead(context.Background(), appwire.ThreadReadParams{Ref: "local:root", ExpectedAskRevision: &state.Revision, ExpectedAskBootGeneration: "1"})
				if err == nil && (response.PendingAskPage == nil || response.PendingAskPage.CalllessCount != 2 || response.PendingAskPage.Composites == nil || response.PendingAskPage.NextOffset != nil) {
					err = errors.New("call-less page did not preserve empty composite list and count")
				}
				result <- err
			}()
			<-sampled
			committed := make(chan struct{})
			go func() {
				s.appServer.CommitProjection(func() []appserver.SequencedNotification {
					func() {
						s.mu.Lock()
						defer s.mu.Unlock()
					}()
					if replace {
						s.SetThreadEnvelopeSource(&stubThreadEnvelopeSource{})
					}
					return nil
				})
				close(committed)
			}()
			// A deadlock tripwire, not a throughput assertion. Completion is channel-owned.
			testwait.Receive(t, "the projection commit", committed)
			unblock()
			err := <-result
			if !replace {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var wire appwire.WireError
			if !errors.As(err, &wire) {
				t.Fatalf("retired source page returned no typed refusal: %v", err)
			}
			data, ok := wire.Data.(appwire.ErrorData)
			if !ok || data.EvenerErrorInfo != appwire.ErrorAskFenceMismatch {
				t.Fatalf("retired source error=%+v", wire)
			}
		})
	}
}

func TestPendingAskPageRejectsLiveDescendant(t *testing.T) {
	t.Parallel()
	s := NewServer(ServerConfig{})
	setAppIdentity(t, s, "local", "root")
	s.appDescendants["child"] = &appDescendantProjection{thread: appwire.Thread{ID: "child", Evener: appwire.EvenerThread{Ref: "local:child", Kind: "subagent"}}}
	revision := uint64(1)
	_, err := s.handleAppThreadRead(context.Background(), appwire.ThreadReadParams{Ref: "local:child", ExpectedAskRevision: &revision, ExpectedAskBootGeneration: "1"})
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
		t.Fatalf("descendant page was not refused: %v", err)
	}
}
