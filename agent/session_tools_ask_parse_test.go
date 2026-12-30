package agent

import (
	"context"
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/askargs"
)

// TestRegisterAskTool_AbortError covers the deps.abort error path by
// registering the ask tool with a deps that returns an error from abort.
func TestRegisterAskTool_AbortError(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})

	reg := tool.NewRegistry()
	deps := &toolDeps{
		abort: func(ctx context.Context) error {
			return abortError("aborted")
		},
	}
	registerAskTool(reg, sess, deps)
	defs := reg.Definitions()
	if !hasToolDef(defs, "ask_user") {
		t.Fatal("ask_user not registered")
	}
	// Execute the ask_user tool to trigger the abort error.
	res := reg.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), agenttest.AskUserCall("c1", agenttest.AskUserArgsValid()))
	if !res.IsError {
		t.Fatalf("expected abort error, got result=%+v", res)
	}
}

// TestRegisterAskTool_NonInteractive covers the NonInteractive guard.
func TestRegisterAskTool_NonInteractive(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{NonInteractive: true})

	reg := tool.NewRegistry()
	deps := &toolDeps{
		abort: func(ctx context.Context) error { return nil },
	}
	registerAskTool(reg, sess, deps)
	res := reg.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), agenttest.AskUserCall("c1", agenttest.AskUserArgsValid()))
	if !res.IsError {
		t.Fatal("expected unavailable error for non-interactive session")
	}
}

// TestAskUserAcceptsItsOwnErrorExample: a rejected ask_user call shows the model
// this example to copy, so the tool must accept it.
func TestAskUserAcceptsItsOwnErrorExample(t *testing.T) {
	t.Parallel()
	var example map[string]any
	if err := json.Unmarshal([]byte(askargs.MinimalExampleQuestionsArray()), &example); err != nil {
		t.Fatalf("example is not a JSON object: %v", err)
	}
	reg := tool.NewRegistry()
	registerAskTool(reg, newAskTestSession(t, SessionConfig{}), &toolDeps{
		abort: func(context.Context) error { return nil },
	})
	res := reg.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), agenttest.AskUserCall("c1", example))
	if res.IsError {
		t.Fatalf("ask_user rejected its own example: %+v", res)
	}
}

// abortError is a simple error type for the abort test.
type abortError string

func (e abortError) Error() string { return string(e) }
