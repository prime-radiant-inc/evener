package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

const startSessionToolName = "start_session"

// DefStartSession starts an independent top-level session from a task. The
// model supplies only the task; the runtime supplies the idempotency key.
func DefStartSession() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        startSessionToolName,
		Description: "Start an independent top-level session for a task. Returns the new session's canonical (session:...) link. The new session is ordinary and does not inherit your role, tools, or authority.",
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"task": map[string]any{"type": "string", "description": "Task for the new session."},
			},
			"required": []string{"task"},
		},
	}
}

func registerStartSessionTool(reg *tool.Registry, s *Session) error {
	return reg.Register(tool.RegisteredTool{
		Definition: DefStartSession(),
		OmitIntent: true,
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return s.startSession(ctx, args)
		},
	})
}

func (s *Session) startSession(ctx context.Context, args map[string]any) (any, error) {
	if !s.cfg.SessionSpawning || s.isSubagentSession() || s.hubToolDenied(startSessionToolName) {
		return nil, appwire.InvalidRequest("start_session unavailable")
	}
	for key := range args {
		if key != "task" && key != "intent" {
			return nil, appwire.InvalidParams("unknown start_session argument: " + key)
		}
	}
	task := stringArg(args, "task")
	if strings.TrimSpace(task) == "" {
		return nil, appwire.InvalidParams("task is required")
	}
	id, err := identifier.NewClientMutationID()
	if err != nil {
		return nil, err
	}
	request := appwire.SessionOperationRequest{Spawn: &appwire.SessionSpawnRequest{
		Task: task, ClientMutationID: id,
	}}
	client := s.waitForHubClient(ctx, hubClientBindingWait)
	if client == nil {
		return nil, appwire.Unavailable("the hub is not connected to this session")
	}
	s.mu.Lock()
	rebound := s.hubWatchSignal
	s.mu.Unlock()
	response, err := client.Invoke(ctx, request)
	if err != nil && ctx.Err() == nil && retryableStartSession(err) {
		timer := time.NewTimer(hubClientBindingWait)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-rebound:
		case <-timer.C:
		}
		// The same key lets the hub replay the first start instead of creating a
		// second session. A refusal on the retry only describes the current state.
		if retried, again := client.Invoke(ctx, request); again == nil {
			response, err = retried, nil
		} else if ref := sessionStartPartialRef(again); ref != "" {
			err = again
		}
	}
	if err != nil {
		if ref := sessionStartPartialRef(err); ref != "" {
			return nil, sessionStartPartialError(ref, err)
		}
		if definiteRefusal(err) {
			return nil, err
		}
		return nil, fmt.Errorf("the session may or may not have started; check before starting another: %w", err)
	}
	if response.Create == nil {
		return nil, appwire.Unavailable("the hub returned no session")
	}
	ref := response.Create.Thread.Evener.Ref
	if _, parseErr := appwire.ParseRef(ref); parseErr != nil {
		return nil, appwire.Unavailable("the hub returned no canonical session ref")
	}
	return canonicalSessionLink(ref), nil
}

func canonicalSessionLink(ref string) string {
	if _, err := appwire.ParseRef(ref); err != nil {
		return ""
	}
	return "(session:" + ref + ")"
}

func sessionStartPartialRef(err error) string {
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		return ""
	}
	var partial appwire.ThreadStartPartialErrorData
	raw, marshalErr := json.Marshal(wire.Data)
	if marshalErr != nil || json.Unmarshal(raw, &partial) != nil {
		return ""
	}
	return partial.CreatedRef
}

func sessionStartPartialError(ref string, err error) error {
	link := canonicalSessionLink(ref)
	if link == "" {
		return err
	}
	return fmt.Errorf("the session %s was started, but start_session did not finish; check it before retrying: %w", link, err)
}

// retryableStartSession reports whether repeating the same keyed request could
// settle err. A partial start already names the created session, and the hub
// marks failures that would only repeat as blocked.
func retryableStartSession(err error) bool {
	if definiteRefusal(err) || sessionStartPartialRef(err) != "" {
		return false
	}
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		return true
	}
	data, _ := appwire.DecodedErrorData(wire.Data)
	return data.RetryDisposition != appwire.RetryDispositionBlocked
}
