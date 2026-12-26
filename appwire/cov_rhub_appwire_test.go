package appwire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/envvars"
)

// roundTrip drives one client wrapper method against the in-memory transport:
// it runs invoke in a goroutine, captures the request frame the client writes,
// asserts the JSON-RPC method, replies with response, and waits for invoke to
// return. It exercises the real params-marshal / response-unmarshal path of
// every thin Client.* wrapper without a live daemon, and hands the captured
// request frame back so the caller can assert what was marshaled outbound.
func roundTrip(t *testing.T, wantMethod string, response any, invoke func(ctx context.Context, c *Client) error) Message {
	t.Helper()
	transport := newMemoryTransport()
	client := NewClient(transport)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client.Start(ctx)

	errCh := make(chan error, 1)
	go func() { errCh <- invoke(ctx, client) }()

	var written Message
	select {
	case written = <-transport.writes:
	case <-time.After(time.Second):
		t.Fatalf("%s: request was not written", wantMethod)
	}
	if written.Request == nil {
		t.Fatalf("%s: expected a request frame, got %+v", wantMethod, written)
	}
	if written.Request.Method != wantMethod {
		t.Fatalf("method=%q, want %q", written.Request.Method, wantMethod)
	}

	transport.reads <- ResponseMessage(written.Request.ID, response)

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("%s: %v", wantMethod, err)
		}
	case <-time.After(time.Second):
		t.Fatalf("%s: response was not routed", wantMethod)
	}
	return written
}

// assertWrittenParams checks the params object a wrapper actually put on the
// wire against the JSON its case declares. Both sides are decoded before they
// are compared, so struct field order is not part of the contract while every
// key name, value and JSON type is. want is mandatory: a case that declares no
// params frame fails, so no wrapper can join the table without stating what it
// sends.
func assertWrittenParams(t *testing.T, name string, got json.RawMessage, want string) {
	t.Helper()
	if want == "" {
		t.Fatalf("%s: case declares no wantParams; state the params frame this wrapper writes", name)
	}
	if len(got) == 0 {
		t.Fatalf("%s: no params frame was written, want %s", name, want)
	}
	var gotValue, wantValue any
	if err := json.Unmarshal(got, &gotValue); err != nil {
		t.Fatalf("%s: written params %s are not JSON: %v", name, got, err)
	}
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		t.Fatalf("%s: wantParams %s is not JSON: %v", name, want, err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("%s params = %s, want %s", name, got, want)
	}
}

func TestClientRequestWrappersRoundTrip(t *testing.T) {
	cases := []struct {
		name   string
		method string
		// wantParams is the params frame this wrapper must write. Every case
		// states one: what a thin wrapper marshals outbound is half of the
		// contract it carries, and it is the half no response assertion can
		// see.
		wantParams string
		response   any
		invoke     func(ctx context.Context, c *Client) error
	}{
		{"Request", MethodThreadList, `{"limit":3}`, ThreadListResponse{Data: []Thread{{ID: "th_1"}}}, func(ctx context.Context, c *Client) error {
			var out ThreadListResponse
			if err := c.Request(ctx, MethodThreadList, ThreadListParams{Limit: 3}, &out); err != nil {
				return err
			}
			if len(out.Data) != 1 || out.Data[0].ID != "th_1" {
				return errors.New("Request did not decode result")
			}
			return nil
		}},
		{"ThreadRead", MethodThreadRead, `{"ref":"local:th_2","includeTurns":true}`, ThreadReadResponse{Thread: Thread{ID: "th_2"}, OlderCursor: "c1"}, func(ctx context.Context, c *Client) error {
			out, err := c.ThreadRead(ctx, ThreadReadParams{Ref: "local:th_2", IncludeTurns: true})
			if err != nil {
				return err
			}
			if out.Thread.ID != "th_2" || out.OlderCursor != "c1" {
				return errors.New("ThreadRead decode mismatch")
			}
			return nil
		}},
		{"ThreadTurnsList", MethodThreadTurnsList, `{"ref":"local:th","cursor":"opaque","itemLimit":5}`, ThreadTurnsListResponse{NextCursor: "n1"}, func(ctx context.Context, c *Client) error {
			out, err := c.ThreadTurnsList(ctx, ThreadTurnsListParams{Ref: "local:th", Cursor: "opaque", ItemLimit: 5})
			if err != nil {
				return err
			}
			if out.NextCursor != "n1" {
				return errors.New("ThreadTurnsList decode mismatch")
			}
			return nil
		}},
		{"ThreadClear", MethodThreadClear, `{"ref":"local:th","clientMutationId":"cm_clear","expectedInstanceId":"instance_1"}`, ThreadClearResponse{Ref: "local:th"}, func(ctx context.Context, c *Client) error {
			out, err := c.ThreadClear(ctx, ThreadClearParams{Ref: "local:th", ClientMutationID: "cm_clear", ExpectedInstanceID: "instance_1"})
			if err != nil {
				return err
			}
			if out.Ref != "local:th" {
				return errors.New("ThreadClear decode mismatch")
			}
			return nil
		}},
		{"ThreadModelSet", MethodThreadModelSet, `{"ref":"local:th","modelProvider":"openai","model":"gpt"}`, EmptyResponse{}, func(ctx context.Context, c *Client) error {
			return c.ThreadModelSet(ctx, ThreadModelSetParams{Ref: "local:th", ModelProvider: "openai", Model: "gpt"})
		}},
		{"ThreadReasoningEffortSet", MethodThreadReasoningEffortSet, `{"ref":"local:th","reasoningEffort":"high"}`, EmptyResponse{}, func(ctx context.Context, c *Client) error {
			return c.ThreadReasoningEffortSet(ctx, ThreadReasoningEffortSetParams{Ref: "local:th", ReasoningEffort: "high"})
		}},
		{"ThreadCompactStart", MethodThreadCompactStart, `{"ref":"local:th"}`, EmptyResponse{}, func(ctx context.Context, c *Client) error {
			return c.ThreadCompactStart(ctx, ThreadCompactStartParams{Ref: "local:th"})
		}},
		{"ThreadShutdown", MethodThreadShutdown, `{"ref":"local:th"}`, EmptyResponse{}, func(ctx context.Context, c *Client) error {
			return c.ThreadShutdown(ctx, ThreadShutdownParams{Ref: "local:th"})
		}},
		{"TasksList", MethodEvenerTasksList, `{"ref":"local:th"}`, TaskListResponse{Data: []Task{{
			ID: 5, Type: TaskTypeImplement, Description: "Wire up the status row",
			Prompt: "Follow the existing disclosure idiom.", Status: TaskInProgress,
		}}}, func(ctx context.Context, c *Client) error {
			out, err := c.TasksList(ctx, TaskListParams{Ref: "local:th"})
			if err != nil {
				return err
			}
			if len(out.Data) != 1 {
				return fmt.Errorf("TasksList data = %#v, want one row", out.Data)
			}
			row := out.Data[0]
			if row.ID != 5 || row.Type != TaskTypeImplement ||
				row.Description != "Wire up the status row" ||
				row.Prompt != "Follow the existing disclosure idiom." || row.Status != TaskInProgress {
				return fmt.Errorf("TasksList row = %#v", row)
			}
			return nil
		}},
		{"JobsList", MethodEvenerJobsList, `{"ref":"local:th"}`, JobsListResponse{Data: JobActivityTree{
			Revision: 7,
			Root: JobActivitySession{
				SessionID: "th",
				Ref:       "local:th",
				Label:     "Thread",
				Aggregate: "working",
				Counts:    JobActivityCounts{Active: 1, Failed: 0, Completed: 0, Complete: true},
				Entries: []JobActivityEntry{{Kind: "shell", Job: &JobActivityJob{
					JobID:          "job_a",
					OwnerSessionID: "th",
					OwnerRef:       "local:th",
					Type:           "shell",
					Status:         "running",
					Terminal:       false,
					Background:     false,
					HasOutput:      true,
					Description:    "go test ./...",
					StartedAt:      "2026-08-03T00:00:00Z",
					OutputBytes:    128,
				}}},
			},
		}}, func(ctx context.Context, c *Client) error {
			out, err := c.JobsList(ctx, JobsListParams{Ref: "local:th"})
			if err != nil {
				return err
			}
			// Data is `any` in the catalog, so the replacement jobs-list payload
			// decodes as nested maps/slices keyed by the current activity-tree
			// contract's camelCase json tags. Asserting the tree envelope and
			// shell discriminator keeps this a real wire-shape check.
			tree, ok := out.Data.(map[string]any)
			if !ok || tree["revision"] != float64(7) {
				return fmt.Errorf("JobsList data = %#v, want activity tree revision 7", out.Data)
			}
			root, ok := tree["root"].(map[string]any)
			if !ok || root["ref"] != "local:th" {
				return fmt.Errorf("JobsList root = %#v", tree["root"])
			}
			entries, ok := root["entries"].([]any)
			if !ok || len(entries) != 1 {
				return fmt.Errorf("JobsList entries = %#v, want one shell entry", root["entries"])
			}
			entry, ok := entries[0].(map[string]any)
			if !ok || entry["kind"] != "shell" {
				return fmt.Errorf("JobsList entry = %#v, want kind shell", entries[0])
			}
			job, ok := entry["job"].(map[string]any)
			if !ok || job["jobId"] != "job_a" || job["ownerRef"] != "local:th" || job["type"] != "shell" || job["status"] != "running" ||
				job["description"] != "go test ./..." || job["outputBytes"] != float64(128) || job["hasOutput"] != true {
				return fmt.Errorf("JobsList job = %#v", entry["job"])
			}
			return nil
		}},
		{"JobOutput", MethodEvenerJobsOutput, `{"ref":"local:th","jobId":"j1","maxBytes":4096}`, JobsOutputResponse{Data: JobOutputPage{
			OffsetBytes: 4086, BytesReturned: 10, TotalBytes: 4096, RetainedStartBytes: 128, Encoding: "utf8", Data: "tail-bytes",
		}}, func(ctx context.Context, c *Client) error {
			out, err := c.JobOutput(ctx, JobsOutputParams{Ref: "local:th", JobID: "j1", MaxBytes: 4096})
			if err != nil {
				return err
			}
			tail := out.Data
			if tail.Data != "tail-bytes" || tail.TotalBytes != 4096 || tail.BytesReturned != 10 ||
				tail.OffsetBytes != 4086 || tail.RetainedStartBytes != 128 || tail.Encoding != "utf8" {
				return fmt.Errorf("JobOutput data = %#v", out.Data)
			}
			return nil
		}},
		{"JobsGet", MethodEvenerJobsGet, `{"ref":"local:th","jobId":"j1"}`, JobsGetResponse{Data: JobActivityJob{
			JobID:          "job_a",
			OwnerSessionID: "th",
			OwnerRef:       "local:th",
			Type:           "shell",
			Status:         "running",
			HasOutput:      true,
			Description:    "go test ./...",
			Command:        "go test ./... -count=1 -run TestAll",
			StartedAt:      "2026-08-03T00:00:00Z",
			OutputBytes:    128,
		}}, func(ctx context.Context, c *Client) error {
			out, err := c.JobsGet(ctx, JobsGetParams{Ref: "local:th", JobID: "j1"})
			if err != nil {
				return err
			}
			// The typed result retains the full command across the wire.
			job := out.Data
			if job.JobID != "job_a" || job.OwnerRef != "local:th" || job.Type != "shell" ||
				job.Status != "running" || job.Command != "go test ./... -count=1 -run TestAll" {
				return fmt.Errorf("JobsGet data = %#v", out.Data)
			}
			return nil
		}},
		{"ModelList", MethodModelList, `{"harness":"evener"}`, ModelListResponse{Data: []ModelDescriptor{{Provider: "openai", Model: "gpt"}}}, func(ctx context.Context, c *Client) error {
			out, err := c.ModelList(ctx, ModelListParams{Harness: "evener"})
			if err != nil {
				return err
			}
			if len(out.Data) != 1 || out.Data[0].Model != "gpt" {
				return errors.New("ModelList decode mismatch")
			}
			return nil
		}},
		{"ThreadNameSet", MethodEvenerThreadNameSet, `{"ref":"local:th","name":"renamed"}`, EmptyResponse{}, func(ctx context.Context, c *Client) error {
			return c.ThreadNameSet(ctx, ThreadNameSetParams{Ref: "local:th", Name: "renamed"})
		}},
		{"TurnStart", MethodTurnStart, `{"ref":"local:th","clientMutationId":"cm_start","expectedInstanceId":"instance_1","input":[{"type":"text","text":"hello"}]}`, TurnStartResponse{}, func(ctx context.Context, c *Client) error {
			_, err := c.TurnStart(ctx, TurnStartParams{Ref: "local:th", ClientMutationID: "cm_start", ExpectedInstanceID: "instance_1", Input: []InputItem{{Type: "text", Text: "hello"}}})
			return err
		}},
		{"TurnCancelQueued", MethodTurnCancelQueued, `{"ref":"local:th","index":1,"clientMutationId":"cm_cancel","expectedInstanceId":"instance_1","expectedEntryId":"qe_2"}`, TurnCancelQueuedResponse{}, func(ctx context.Context, c *Client) error {
			_, err := c.TurnCancelQueued(ctx, TurnCancelQueuedParams{
				Ref: "local:th", Index: 1, ClientMutationID: "cm_cancel", ExpectedInstanceID: "instance_1", ExpectedEntryID: "qe_2",
			})
			return err
		}},
		{"Initialize", MethodInitialize, `{"protocolVersion":"` + ProtocolVersion + `","clientInfo":{"name":"","version":""},"capabilities":{"experimentalApi":false}}`, InitializeResponse{
			ProtocolVersion: ProtocolVersion,
			SourceID:        "src",
			Features:        FeatureSet{ThreadList: true, TurnSteer: true},
		}, func(ctx context.Context, c *Client) error {
			out, err := c.Initialize(ctx, InitializeParams{})
			if err != nil {
				return err
			}
			if !out.Features.ThreadList || !out.Features.TurnSteer {
				return fmt.Errorf("Initialize features=%+v", out.Features)
			}
			return nil
		}},
		{"ThreadList", MethodThreadList, `{"limit":10}`, ThreadListResponse{Data: []Thread{{ID: "th_1", Source: "evener"}}}, func(ctx context.Context, c *Client) error {
			out, err := c.ThreadList(ctx, ThreadListParams{Limit: 10})
			if err != nil {
				return err
			}
			if len(out.Data) != 1 || out.Data[0].ID != "th_1" {
				return fmt.Errorf("ThreadList data=%+v", out.Data)
			}
			return nil
		}},
		{"GoalSet", MethodGoalSet, `{"ref":"local:th_1","objective":"improve coverage"}`, GoalSetResponse{Started: true}, func(ctx context.Context, c *Client) error {
			out, err := c.GoalSet(ctx, GoalSetParams{Ref: "local:th_1", Objective: "improve coverage"})
			if err != nil {
				return err
			}
			if !out.Started {
				return fmt.Errorf("started=%v, want true", out.Started)
			}
			return nil
		}},
		{"Upgrade", MethodEvenerUpgrade, `{"requested":"snapshot"}`, UpgradeResponse{
			Channel:        "snapshot",
			Archive:        "evener_linux_amd64.tar.gz",
			RestartMessage: "Restart evener to use the upgraded binary.",
		}, func(ctx context.Context, c *Client) error {
			out, err := c.Upgrade(ctx, UpgradeParams{Requested: "snapshot"})
			if err != nil {
				return err
			}
			if out.Channel != "snapshot" || out.Archive != "evener_linux_amd64.tar.gz" {
				return fmt.Errorf("response=%+v", out)
			}
			return nil
		}},
		{"Search", MethodEvenerSearch, `{"query":"frobnitz"}`, SearchResponse{
			Live: []SearchResult{{ID: "live", Ref: "local:live", AskPending: true, ApprovalPending: true}},
			Past: []SearchResult{{ID: "past", Ref: "local:past"}},
		}, func(ctx context.Context, c *Client) error {
			out, err := c.Search(ctx, SearchParams{Query: "frobnitz"})
			if err != nil {
				return err
			}
			if len(out.Live) != 1 || out.Live[0].Ref != "local:live" {
				return fmt.Errorf("live=%+v", out.Live)
			}
			if !out.Live[0].AskPending || !out.Live[0].ApprovalPending {
				return fmt.Errorf("live=%+v, want both AskPending and ApprovalPending to round-trip true", out.Live[0])
			}
			if len(out.Past) != 1 || out.Past[0].Ref != "local:past" {
				return fmt.Errorf("past=%+v", out.Past)
			}
			if out.Past[0].AskPending || out.Past[0].ApprovalPending {
				return fmt.Errorf("past=%+v, want neither flag set", out.Past[0])
			}
			return nil
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			written := roundTrip(t, tc.method, tc.response, tc.invoke)
			assertWrittenParams(t, tc.name, written.Request.Params, tc.wantParams)
		})
	}
}

// Initialize caches the server's advertised FeatureSet so later feature checks
// don't need another round trip.
func TestClientInitializeFeatures(t *testing.T) {
	cases := []struct {
		name     string
		params   InitializeParams
		features FeatureSet
	}{
		{"caches server features", InitializeParams{ClientInfo: ClientInfo{Name: "test"}}, FeatureSet{ThreadList: true, TurnSteer: true}},
		{"accessor exposes cached features", InitializeParams{}, FeatureSet{ThreadList: true, ModelList: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := InitializeResponse{
				ProtocolVersion: ProtocolVersion,
				SourceID:        "src",
				Features:        tc.features,
			}
			transport := newMemoryTransport()
			client := NewClient(transport)
			ctx := t.Context()
			client.Start(ctx)

			done := make(chan InitializeResponse, 1)
			errCh := make(chan error, 1)
			go func() {
				out, err := client.Initialize(ctx, tc.params)
				if err != nil {
					errCh <- err
					return
				}
				done <- out
			}()

			written := <-transport.writes
			if written.Request.Method != MethodInitialize {
				t.Fatalf("method=%q", written.Request.Method)
			}
			transport.reads <- ResponseMessage(written.Request.ID, resp)

			select {
			case err := <-errCh:
				t.Fatalf("Initialize: %v", err)
			case out := <-done:
				if !reflect.DeepEqual(out.Features, resp.Features) {
					t.Fatalf("Initialize features=%+v, want %+v", out.Features, resp.Features)
				}
			case <-time.After(time.Second):
				t.Fatal("Initialize did not return")
			}

			if got := client.Features(); !reflect.DeepEqual(got, resp.Features) {
				t.Fatalf("Features()=%+v, want %+v", got, resp.Features)
			}
			client.featuresMu.RLock()
			cached := client.features
			client.featuresMu.RUnlock()
			if !reflect.DeepEqual(cached, resp.Features) {
				t.Fatalf("cached features=%+v, want %+v", cached, resp.Features)
			}
		})
	}
}

func TestClientInitializeCachesFeatures(t *testing.T) {
	resp := InitializeResponse{
		ProtocolVersion: ProtocolVersion,
		SourceID:        "src",
		Features:        FeatureSet{ThreadList: true, TurnSteer: true},
	}
	transport := newMemoryTransport()
	client := NewClient(transport)
	ctx := t.Context()
	client.Start(ctx)

	done := make(chan InitializeResponse, 1)
	errCh := make(chan error, 1)
	go func() {
		out, err := client.Initialize(ctx, InitializeParams{ClientInfo: ClientInfo{Name: "test"}})
		if err != nil {
			errCh <- err
			return
		}
		done <- out
	}()

	written := <-transport.writes
	if written.Request.Method != MethodInitialize {
		t.Fatalf("method=%q", written.Request.Method)
	}
	transport.reads <- ResponseMessage(written.Request.ID, resp)

	select {
	case err := <-errCh:
		t.Fatalf("Initialize: %v", err)
	case out := <-done:
		if !out.Features.ThreadList || !out.Features.TurnSteer {
			t.Fatalf("features=%+v", out.Features)
		}
	case <-time.After(time.Second):
		t.Fatal("Initialize did not return")
	}

	client.featuresMu.RLock()
	cached := client.features
	client.featuresMu.RUnlock()
	if !cached.ThreadList || !cached.TurnSteer {
		t.Fatalf("cached features=%+v", cached)
	}
}

// Features exposes the set Initialize cached, so a caller that never saw the
// InitializeResponse (component 04's preflight seam) can still read it.
func TestClientFeaturesAccessor(t *testing.T) {
	transport := newMemoryTransport()
	client := NewClient(transport)
	ctx := t.Context()
	client.Start(ctx)

	resp := InitializeResponse{
		ProtocolVersion: ProtocolVersion,
		SourceID:        "src",
		Features:        FeatureSet{ThreadList: true, ModelList: true},
	}
	done := make(chan InitializeResponse, 1)
	go func() {
		out, err := client.Initialize(ctx, InitializeParams{})
		if err != nil {
			t.Errorf("Initialize: %v", err)
		}
		done <- out
	}()

	written := <-transport.writes
	transport.reads <- ResponseMessage(written.Request.ID, resp)

	select {
	case out := <-done:
		if !reflect.DeepEqual(out.Features, resp.Features) {
			t.Fatalf("Initialize features=%+v, want %+v", out.Features, resp.Features)
		}
	case <-time.After(time.Second):
		t.Fatal("Initialize did not return")
	}
	if got := client.Features(); !reflect.DeepEqual(got, resp.Features) {
		t.Fatalf("Features()=%+v, want %+v", got, resp.Features)
	}
}

// Notify sends a fire-and-forget notification frame (no id, no pending entry).
func TestClientNotify(t *testing.T) {
	transport := newMemoryTransport()
	client := NewClient(transport)
	ctx := context.Background()

	if err := client.Notify(ctx, NotifyThreadStatusChanged, map[string]string{"threadId": "th"}); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	select {
	case written := <-transport.writes:
		if written.Notification == nil {
			t.Fatalf("expected a notification frame, got %+v", written)
		}
		if written.Notification.Method != NotifyThreadStatusChanged {
			t.Fatalf("method=%q", written.Notification.Method)
		}
	case <-time.After(time.Second):
		t.Fatal("notification was not written")
	}
}

func TestClientRequestFailuresClearPending(t *testing.T) {
	cases := []struct {
		name         string
		sendErr      error
		reply        func(id ID) Message
		wantContains []string
	}{
		{
			name:         "wire error",
			reply:        func(id ID) Message { return ErrorMessage(id, InternalError("boom")) },
			wantContains: []string{MethodThreadRead, "boom"},
		},
		{
			name:  "undecodable result",
			reply: func(id ID) Message { return ResponseMessage(id, make(chan int)) },
		},
		{
			name:         "send error",
			sendErr:      errors.New("send failed"),
			wantContains: []string{"send failed"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var transport Transport = newMemoryTransport()
			mem, _ := transport.(*memoryTransport)
			if tc.sendErr != nil {
				transport = &sendErrTransport{memoryTransport: mem, err: tc.sendErr}
			}
			client := NewClient(transport)
			ctx := t.Context()
			client.Start(ctx)

			if tc.reply == nil {
				_, err := client.ThreadRead(ctx, ThreadReadParams{Ref: "local:th"})
				if err == nil {
					t.Fatal("expected an error")
				}
				for _, want := range tc.wantContains {
					if !contains(err.Error(), want) {
						t.Fatalf("error=%q, want %q", err, want)
					}
				}
			} else {
				errCh := make(chan error, 1)
				go func() {
					_, err := client.ThreadRead(ctx, ThreadReadParams{Ref: "local:th"})
					errCh <- err
				}()

				written := <-mem.writes
				mem.reads <- tc.reply(written.Request.ID)

				select {
				case err := <-errCh:
					if err == nil {
						t.Fatal("expected an error")
					}
					for _, want := range tc.wantContains {
						if !contains(err.Error(), want) {
							t.Fatalf("error=%q, want %q", err, want)
						}
					}
				case <-time.After(time.Second):
					t.Fatal("request did not fail")
				}
			}

			client.pendingMu.Lock()
			n := len(client.pending)
			client.pendingMu.Unlock()
			if n != 0 {
				t.Fatalf("pending entries=%d, want 0", n)
			}
		})
	}
}

// A wire error reply is surfaced with the method-qualified prefix and leaves no
// pending entry behind.
func TestClientRequestSurfacesWireError(t *testing.T) {
	transport := newMemoryTransport()
	client := NewClient(transport)
	ctx := t.Context()
	client.Start(ctx)

	errCh := make(chan error, 1)
	go func() {
		_, err := client.ThreadRead(ctx, ThreadReadParams{Ref: "local:th"})
		errCh <- err
	}()

	written := <-transport.writes
	transport.reads <- ErrorMessage(written.Request.ID, InternalError("boom"))

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected an error")
		}
		if got := err.Error(); got == "" || !contains(got, MethodThreadRead) || !contains(got, "boom") {
			t.Fatalf("error=%q, want method-qualified", got)
		}
	case <-time.After(time.Second):
		t.Fatal("request did not fail")
	}

	client.pendingMu.Lock()
	n := len(client.pending)
	client.pendingMu.Unlock()
	if n != 0 {
		t.Fatalf("pending entries left=%d, want 0", n)
	}
}

// Close delegates to the transport.
func TestClientClose(t *testing.T) {
	tr := &closeTrackingTransport{memoryTransport: newMemoryTransport()}
	client := NewClient(tr)
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !tr.closed {
		t.Fatal("Close did not reach the transport")
	}
}

type closeTrackingTransport struct {
	*memoryTransport
	closed bool
}

func (t *closeTrackingTransport) Close() error {
	t.closed = true
	return nil
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// Params accessor helpers are pure getters over the wire structs.
func TestInputParamAccessors(t *testing.T) {
	items := []InputItem{{Text: "hello"}}

	if got := (ThreadStartParams{Input: items}).EffectiveInput(); len(got) != 1 || got[0].Text != "hello" {
		t.Fatalf("ThreadStartParams.EffectiveInput=%+v", got)
	}
	ts := TurnStartParams{ThreadID: "th_1", Input: items}
	if got := ts.EffectiveInput(); len(got) != 1 {
		t.Fatalf("TurnStartParams.EffectiveInput=%+v", got)
	}
	if got := ts.TargetRef(); got != "th_1" {
		t.Fatalf("TurnStartParams.TargetRef=%q", got)
	}
	steer := TurnSteerParams{ThreadID: "th_2", Input: items}
	if got := steer.EffectiveInput(); len(got) != 1 {
		t.Fatalf("TurnSteerParams.EffectiveInput=%+v", got)
	}
	if got := steer.TargetRef(); got != "th_2" {
		t.Fatalf("TurnSteerParams.TargetRef=%q", got)
	}
	interrupt := TurnInterruptParams{ThreadID: "th_3"}
	if got := interrupt.TargetRef(); got != "th_3" {
		t.Fatalf("TurnInterruptParams.TargetRef=%q", got)
	}
}

// The env recorder writes under the Evener state root and records nothing when
// no state root can be resolved (no XDG_STATE_HOME and no HOME).
func TestEnvFrameRecorderStateRoot(t *testing.T) {
	t.Setenv(envvars.EVENERRecordAppwire.Name, "1")
	state := t.TempDir()
	t.Setenv(envvars.XDGStateHome.Name, state)
	if err := os.MkdirAll(filepath.Join(state, "evener"), 0o700); err != nil {
		t.Fatal(err)
	}
	rec := newEnvFrameRecorder()
	if rec == nil {
		t.Fatal("recorder not created under XDG_STATE_HOME")
	}
	_ = rec.Close()
	if _, err := os.Stat(filepath.Join(state, "evener", "appwire-frames.jsonl")); err != nil {
		t.Fatalf("recording file under the state root: %v", err)
	}

	t.Setenv(envvars.XDGStateHome.Name, "")
	t.Setenv("HOME", "home") // relative: names no home
	t.Chdir(t.TempDir())
	if rec := newEnvFrameRecorder(); rec != nil {
		_ = rec.Close()
		t.Fatal("recorder created with no state root")
	}
	if _, err := os.Stat(".local"); !os.IsNotExist(err) {
		t.Fatalf("a relative .local directory was created: %v", err)
	}
}

// Recording is best-effort: a state root whose recording file cannot be created
// leaves recording off instead of failing startup.
func TestEnvFrameRecorderIsOffWhenTheFileCannotBeCreated(t *testing.T) {
	t.Setenv(envvars.EVENERRecordAppwire.Name, "1")
	notADirectory := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADirectory, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envvars.XDGStateHome.Name, notADirectory)
	if rec := newEnvFrameRecorder(); rec != nil {
		_ = rec.Close()
		t.Fatal("recorder created under a state root that is a file")
	}
}

// A response whose result cannot be re-encoded for the caller fails the request
// and leaves no pending entry behind.
func TestClientRequestReportsAResultItCannotDecode(t *testing.T) {
	transport := newMemoryTransport()
	client := NewClient(transport)
	ctx := t.Context()
	client.Start(ctx)

	errCh := make(chan error, 1)
	go func() {
		_, err := client.ThreadRead(ctx, ThreadReadParams{Ref: "local:th"})
		errCh <- err
	}()

	written := <-transport.writes
	transport.reads <- ResponseMessage(written.Request.ID, make(chan int))

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected an error for a result that cannot be decoded")
		}
	case <-time.After(time.Second):
		t.Fatal("request did not fail")
	}

	client.pendingMu.Lock()
	n := len(client.pending)
	client.pendingMu.Unlock()
	if n != 0 {
		t.Fatalf("pending entries left=%d, want 0", n)
	}
}

func TestNewFrameRecorderRejectsBadPath(t *testing.T) {
	// A path whose parent is a regular file cannot be opened for append.
	parent := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(parent, []byte("x"), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := NewFrameRecorder(filepath.Join(parent, "frames.jsonl")); err == nil {
		t.Fatal("expected error opening under a regular file")
	}
}

// A transport whose Send fails must clear the pending entry the request
// reserved so a failed send never leaks a map slot.
func TestClientRequestSendErrorClearsPending(t *testing.T) {
	transport := &sendErrTransport{memoryTransport: newMemoryTransport(), err: errors.New("send failed")}
	client := NewClient(transport)
	ctx := t.Context()
	client.Start(ctx)

	_, err := client.ThreadRead(ctx, ThreadReadParams{Ref: "local:th"})
	if err == nil || !contains(err.Error(), "send failed") {
		t.Fatalf("err=%v, want send failure", err)
	}
	client.pendingMu.Lock()
	n := len(client.pending)
	client.pendingMu.Unlock()
	if n != 0 {
		t.Fatalf("pending entries=%d, want 0 after send failure", n)
	}
}

type sendErrTransport struct {
	*memoryTransport
	err error
}

func (t *sendErrTransport) Send(context.Context, Message) error { return t.err }

func TestMethodScopeRouted(t *testing.T) {
	routed := map[MethodScope]bool{
		ScopeBoth:          true,
		ScopeHub:           true,
		ScopeDaemon:        true,
		ScopeConnection:    false,
		ScopeUnimplemented: false,
	}
	for scope, want := range routed {
		if got := scope.Routed(); got != want {
			t.Fatalf("%s.Routed()=%v, want %v", scope, got, want)
		}
	}
}

// ConnectionMethodNames and CatalogMethodNames partition the catalog by scope;
// the router cross-check depends on that partition being exact.
func TestCatalogMethodNamePartition(t *testing.T) {
	conn := ConnectionMethodNames()
	if len(conn) == 0 {
		t.Fatal("expected at least one connection method (initialize/ping)")
	}
	for _, name := range conn {
		if scopeOfMethod(t, name) != ScopeConnection {
			t.Fatalf("%q surfaced by ConnectionMethodNames but is not connection-scoped", name)
		}
	}

	for _, scope := range []MethodScope{ScopeHub, ScopeDaemon} {
		names := CatalogMethodNames(scope)
		if len(names) == 0 {
			t.Fatalf("CatalogMethodNames(%s) returned nothing", scope)
		}
		for _, name := range names {
			s := scopeOfMethod(t, name)
			if s != scope && s != ScopeBoth {
				t.Fatalf("CatalogMethodNames(%s) included %q with scope %s", scope, name, s)
			}
		}
	}
}

func scopeOfMethod(t *testing.T, name string) MethodScope {
	t.Helper()
	for _, m := range Methods {
		if m.Name == name {
			return m.Scope
		}
	}
	t.Fatalf("method %q not found in catalog", name)
	return ""
}

func TestRefString(t *testing.T) {
	if got := (Ref{SourceID: "local", ThreadID: "th_1"}).String(); got != "local:th_1" {
		t.Fatalf("Ref.String=%q", got)
	}
	if got := (Ref{ThreadID: "th_1"}).String(); got != "" {
		t.Fatalf("Ref.String with empty source=%q, want empty", got)
	}
	if got := (Ref{SourceID: "local"}).String(); got != "" {
		t.Fatalf("Ref.String with empty thread=%q, want empty", got)
	}
}

// LaunchConfigLayer.MarshalJSON emits modelFallbacks as an explicit key (even
// empty) only when the slice is non-nil, so an intentional "clear fallbacks"
// override survives the wire while an absent one stays omitted.
func TestLaunchConfigLayerMarshalModelFallbacks(t *testing.T) {
	withNil := LaunchConfigLayer{Model: "gpt"}
	raw, err := json.Marshal(withNil)
	if err != nil {
		t.Fatalf("marshal nil fallbacks: %v", err)
	}
	if contains(string(raw), "modelFallbacks") {
		t.Fatalf("nil fallbacks must omit the key: %s", raw)
	}

	cleared := LaunchConfigLayer{Model: "gpt", ModelFallbacks: []string{}}
	raw, err = json.Marshal(cleared)
	if err != nil {
		t.Fatalf("marshal empty fallbacks: %v", err)
	}
	if !contains(string(raw), `"modelFallbacks":[]`) {
		t.Fatalf("empty (non-nil) fallbacks must emit []: %s", raw)
	}

	populated := LaunchConfigLayer{ModelFallbacks: []string{"a", "b"}}
	raw, err = json.Marshal(populated)
	if err != nil {
		t.Fatalf("marshal populated fallbacks: %v", err)
	}
	var back LaunchConfigLayer
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("round-trip: %v", err)
	}
	if len(back.ModelFallbacks) != 2 || back.ModelFallbacks[0] != "a" {
		t.Fatalf("fallbacks round-trip=%+v", back.ModelFallbacks)
	}
}
