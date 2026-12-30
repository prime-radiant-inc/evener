package agenttest

import (
	"context"

	"primeradiant.com/evener/llm"
)

// ExecutionAdapter answers model requests from a script of (response, error)
// steps; with the script exhausted it answers a terminal communicate. A step
// may block until its request's context ends, so the step is taken under the
// engine's mutex and run outside it.
type ExecutionAdapter struct {
	steps Script[func(ctx context.Context) (llm.Response, error)]
}

func (a *ExecutionAdapter) Name() string { return "openai" }

func (a *ExecutionAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *ExecutionAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	step, ok := a.steps.Shift()
	resp, err := CommunicateResponse(true, "done"), error(nil)
	if ok {
		resp, err = step(ctx)
	}
	resp.Provider, resp.Model = "openai", req.Model
	return resp, err
}

func (a *ExecutionAdapter) Script(steps ...func(ctx context.Context) (llm.Response, error)) {
	a.steps.Append(steps...)
}

// RegisterSessionNamer keeps background naming off the turn's response script.
// It returns the model reference for the profile's cheap model.
func RegisterSessionNamer(client *llm.Client) string {
	const provider = "test-session-namer"
	client.Register(&ScriptedAdapter{Provider: provider, Responder: func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant(`{"name":"Test Session"}`)}
	}})
	return provider + "/namer"
}
