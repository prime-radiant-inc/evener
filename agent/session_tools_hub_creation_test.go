package agent

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// Only the hub boundary is scripted. Input acceptance and replay use the real
// worker's durable mutation owner, including its persisted pending execution.
type managerCreationClient struct {
	worker        *Session
	stage         string
	createReqs    []appwire.ThreadStartParams
	createHeldErr error
	starts        []appwire.TurnStartParams
}

func newManagerCreation(t *testing.T, adapter *messagingAdapter) (*Session, *managerCreationClient) {
	t.Helper()
	client := &managerCreationClient{worker: newTestSession(t)}
	root := newMessagingRoot(t, adapter, func(cfg *SessionConfig) { cfg.Manager = true })
	root.SetHubClient(client)
	return root, client
}

func (*managerCreationClient) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}, nil
}
func (c *managerCreationClient) Invoke(_ context.Context, req appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	if req.Create != nil {
		c.createReqs = append(c.createReqs, *req.Create)
		if c.createHeldErr != nil {
			return appwire.SessionOperationResponse{}, c.createHeldErr
		}
		if c.stage == "createFailed" {
			return appwire.SessionOperationResponse{}, appwire.WireError{Code: appwire.CodeConflict, Data: appwire.ErrorData{MutationOutcome: appwire.MutationOutcomeNotAccepted}}
		}
		return appwire.SessionOperationResponse{Create: &appwire.ThreadStartResponse{Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: "local:" + c.worker.ID(), InstanceID: c.worker.ID()}}}}, nil
	}
	if req.Start != nil {
		c.starts = append(c.starts, *req.Start)
		if c.stage == "notAccepted" {
			return appwire.SessionOperationResponse{}, appwire.WireError{Code: appwire.CodeConflict, Data: appwire.ErrorData{MutationOutcome: appwire.MutationOutcomeNotAccepted}}
		}
		response, err := c.worker.AcceptClientMutationStart(*req.Start)
		if err != nil {
			return appwire.SessionOperationResponse{}, err
		}
		if len(c.starts) == 1 {
			if c.stage == "unknown" {
				return appwire.SessionOperationResponse{}, errors.New("dropped reply")
			}
			if c.stage == "missingReceipt" {
				return appwire.SessionOperationResponse{}, nil
			}
		}
		return appwire.SessionOperationResponse{Start: &response}, nil
	}
	return appwire.SessionOperationResponse{}, errors.New("unexpected operation")
}

func TestManagerCreateRejectsInvalidWatchSelectorsBeforeCreate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		watch map[string]any
	}{
		{name: "empty selector set", watch: map[string]any{"events": []string{}}},
		{name: "unknown event", watch: map[string]any{"events": []string{"unknown"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, client := newManagerCreation(t, newMessagingAdapter())
			_, err := root.createHubDelegate(t.Context(), map[string]any{
				"prompt": "worker task",
				"hub": map[string]any{
					"cwd": t.TempDir(), "model": "openai/gpt-5.2", "watch": tc.watch,
				},
			})
			if len(client.createReqs) != 0 {
				t.Fatalf("Create calls=%d, want zero before selector rejection", len(client.createReqs))
			}
			if err == nil {
				t.Fatal("invalid watch selectors were accepted")
			}
		})
	}
}

func TestManagerCreateAcceptsCompletionOnlyWatch(t *testing.T) {
	root, client := newManagerCreation(t, newMessagingAdapter())
	value, err := root.createHubDelegate(t.Context(), map[string]any{
		"prompt": "worker task",
		"hub": map[string]any{
			"cwd": t.TempDir(), "model": "openai/gpt-5.2",
			"watch": map[string]any{"events": []string{}, "completion": true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	out, ok := value.(hubtool.CreateOutcome)
	if !ok || out.Watch.Status != "attached" || out.Watch.WatchID == "" {
		t.Fatalf("completion-only watch was not attached: %#v", value)
	}
	if len(client.createReqs) != 1 || len(client.starts) != 1 {
		t.Fatalf("Create calls=%d, Start calls=%d; want one each", len(client.createReqs), len(client.starts))
	}
}

func (c *managerCreationClient) Watch(ctx context.Context, req appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	if c.stage == "watchFailed" {
		return nil, appwire.InvalidParams("fixture refusal")
	}
	stream := make(chan appwire.SessionWatchUpdate, 1)
	stream <- appwire.SessionWatchUpdate{Snapshot: &appwire.ThreadReadResponse{BootGeneration: "worker-generation", Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: req.Ref, InstanceID: c.worker.ID()}}}, Metadata: appwire.SessionObservationMetadata{Ref: req.Ref, InstanceID: c.worker.ID(), GenerationID: "worker-generation"}}
	go func() { <-ctx.Done(); close(stream) }()
	return stream, nil
}

func TestManagerCreationReturnsPersistedMutationIdentity(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"submitted", "unknown", "missingReceipt", "notAccepted", "watchFailed", "createFailed"} {
		t.Run(stage, func(t *testing.T) {
			adapter := newMessagingAdapter()
			adapter.script("root", func(llm.Request) llm.Response {
				return delegateToolCall("create-worker", map[string]any{"prompt": "worker-input", "hub": map[string]any{"cwd": t.TempDir(), "model": "openai/gpt-5.2", "watch": map[string]any{"events": []string{"communicate"}, "completion": true}}})
			})
			root, client := newManagerCreation(t, adapter)
			client.stage = stage
			if _, err := root.ProcessInput(t.Context(), "create-input", nil); err != nil {
				t.Fatal(err)
			}
			data, err := transcriptview.ReadTranscriptFull(t.Context(), transcriptPath(root.stateDir, root.ID()), "")
			if err != nil {
				t.Fatal(err)
			}
			var out struct {
				Created struct {
					Status     string `json:"status"`
					Ref        string `json:"ref"`
					InstanceID string `json:"instanceId"`
				} `json:"created"`
				Watch struct {
					Status string `json:"status"`
				} `json:"watch"`
				Input struct {
					Status           string `json:"status"`
					ClientMutationID string `json:"clientMutationId"`
				} `json:"input"`
			}
			found := false
			for _, entry := range data.Entries {
				for _, part := range entry.Turn.Message.Content {
					if part.ToolResult != nil && part.ToolResult.ToolCallID == "create-worker" {
						body, err := json.Marshal(part.ToolResult.Content)
						if text, ok := part.ToolResult.Content.(string); ok {
							body = []byte(text)
						}
						if err != nil {
							t.Fatal(err)
						}
						if err := json.Unmarshal(body, &out); err != nil {
							t.Fatal(err)
						}
						found = true
					}
				}
			}
			if !found {
				t.Fatal("creation tool result not persisted")
			}
			wantInput := stage
			if stage == "missingReceipt" {
				wantInput = "unknown"
			}
			if stage == "watchFailed" || stage == "createFailed" {
				wantInput = "notSubmitted"
			}
			if out.Input.Status != wantInput {
				t.Fatalf("input status=%q want %q", out.Input.Status, wantInput)
			}
			clientMutationID := out.Input.ClientMutationID
			if len(client.starts) == 0 {
				if clientMutationID != "" {
					t.Fatal("returned mutation ID before generation")
				}
				if stage == "watchFailed" && (out.Created.Ref == "" || out.Watch.Status != "failed") {
					t.Fatalf("lost watch failure stage: %+v", out)
				}
				if stage == "createFailed" && out.Created.Status != "notAccepted" {
					t.Fatalf("lost creation failure: %+v", out)
				}
				return
			}
			if clientMutationID == "" || clientMutationID != client.starts[0].ClientMutationID {
				t.Fatalf("persisted mutation ID=%q, submitted=%q", clientMutationID, client.starts[0].ClientMutationID)
			}
			if out.Created.Ref == "" || out.Created.InstanceID != client.worker.ID() || out.Watch.Status != "attached" {
				t.Fatalf("lost recovery identity: %+v", out)
			}
			if stage == "unknown" || stage == "missingReceipt" {
				value, err := root.invokeHubInput(t.Context(), map[string]any{"to": out.Created.Ref, "input_mode": "start", "content": "worker-input", "client_mutation_id": clientMutationID, "expected_instance_id": out.Created.InstanceID})
				if err != nil {
					t.Fatal(err)
				}
				response, ok := value.(appwire.SessionOperationResponse)
				if !ok || response.Start == nil || response.Start.Receipt.Disposition != appwire.MutationDispositionReplayed {
					t.Fatalf("retry did not replay: %+v", value)
				}
				snapshot := client.worker.clientMutations.Snapshot()
				if len(snapshot.PendingExecutions) != 1 || len(snapshot.Journal) != 1 {
					t.Fatalf("retry duplicated work: pending=%d journal=%d", len(snapshot.PendingExecutions), len(snapshot.Journal))
				}
			}
		})
	}
}

// A Manager creation names a host just like every other hub operation: the
// authoritative roster is the hub's, so the tool forwards the source and lets
// routeThreadStart resolve or refuse it. An absent host keeps the historical
// local default.
func TestManagerCreatePassesTheNamedHost(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, host, want string }{
		{name: "named host", host: "host-b", want: "host-b"},
		{name: "absent host stays local", host: "", want: "local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, client := newManagerCreation(t, newMessagingAdapter())
			hub := map[string]any{
				"cwd": t.TempDir(), "model": "openai/gpt-5.2",
				"watch": map[string]any{"events": []string{}, "completion": true},
			}
			if tc.host != "" {
				hub["host"] = tc.host
			}
			value, err := root.createHubDelegate(t.Context(), map[string]any{"prompt": "worker task", "hub": hub})
			if err != nil {
				t.Fatal(err)
			}
			out, ok := value.(hubtool.CreateOutcome)
			if !ok || out.Created.Status != "created" || out.Watch.Status != "attached" || out.Input.Status != "submitted" {
				t.Fatalf("creation stages = %#v", value)
			}
			if len(client.createReqs) != 1 || client.createReqs[0].Source != tc.want {
				t.Fatalf("create sources = %+v, want one %q", client.createReqs, tc.want)
			}
		})
	}
}

// A hub-side host refusal is the create stage's error: the tool reports it, does
// not retry, and never attaches a watch or submits input to a session that was
// not created.
func TestManagerCreateSurfacesTheHubHostRefusal(t *testing.T) {
	t.Parallel()
	root, client := newManagerCreation(t, newMessagingAdapter())
	client.createHeldErr = appwire.Unavailable("spawn source is not available: ghost")
	value, err := root.createHubDelegate(t.Context(), map[string]any{
		"prompt": "worker task",
		"hub": map[string]any{
			"host": "ghost", "cwd": t.TempDir(), "model": "openai/gpt-5.2",
			"watch": map[string]any{"events": []string{}, "completion": true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	out, ok := value.(hubtool.CreateOutcome)
	if !ok || out.Created.Status == "created" || out.Created.Error == "" {
		t.Fatalf("hub refusal lost: %#v", value)
	}
	if out.Watch.Status != "notAttached" || out.Input.Status != "notSubmitted" {
		t.Fatalf("stages after a refused create: %#v", out)
	}
	if len(client.createReqs) != 1 || len(client.starts) != 0 {
		t.Fatalf("create calls=%d start calls=%d; want one create and no start", len(client.createReqs), len(client.starts))
	}
}

// A hub-branch call that validates still has to reach the wire with its
// reasoning effort: the create request the hub receives carries it, so the
// spawned session starts at the requested effort rather than the launch
// default.
func TestManagerDelegateHubCreatePassesReasoningEffortToTheSpawn(t *testing.T) {
	t.Parallel()
	root, client := newManagerCreation(t, newMessagingAdapter())
	out, err := root.createHubDelegate(t.Context(), map[string]any{
		"prompt":           "worker task",
		"reasoning_effort": "high",
		"hub":              map[string]any{"cwd": t.TempDir(), "model": "openai/gpt-5.2", "watch": map[string]any{"events": []string{}, "completion": true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	created, ok := out.(hubtool.CreateOutcome)
	if !ok || created.Created.Status != "created" || created.Input.Status != "submitted" {
		t.Fatalf("creation stages = %#v", out)
	}
	if len(client.createReqs) != 1 || client.createReqs[0].ReasoningEffort != "high" {
		t.Fatalf("create requests = %+v, want one carrying reasoning_effort high", client.createReqs)
	}
}
