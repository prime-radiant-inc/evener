package agent

import (
	"context"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/appwire"
)

func (s *Session) composeHubStopTool() {
	const name = "job_stop"
	if s.hubToolDenied(name) {
		s.reg.Remove(name)
		return
	}
	base := s.hubOrdinary[name]
	if base == nil {
		return
	}
	registered := *base
	params := tool.CloneSchemaMap(registered.Definition.Parameters)
	registered.Definition.Parameters = hubtool.StopSchema(params)
	// Requiring every property would require both job_id and hub, an invalid call.
	registered.Definition = hubtool.WithStrictOff(registered.Definition)
	registered.Definition.Description += " With Manager enabled, hub={mode,arguments} selects interrupt, delegate (dlg_ ID, one run only, children survive), owned_delegate (dlg_ ID, recursive owned subtree), job (job_ ID, only that shell job plus immediate children when includeChildren is true), shutdown, or force-stop on a source-qualified session."
	registered.Schema = nil
	registered.Execute = nil
	registered.Exec = func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
		if _, hasHub := args["hub"]; hasHub {
			return s.invokeHubStop(ctx, args)
		}
		return base.Exec(ctx, env, args)
	}
	_ = s.reg.Register(registered)
}

func (s *Session) invokeHubStop(ctx context.Context, args map[string]any) (any, error) {
	request, err := hubtool.DecodeStop(args)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	client, enabled := s.hubClient, s.hubEnabled
	s.mu.Unlock()
	if client == nil {
		client = s.waitForHubClient(ctx, hubClientBindingWait)
	}
	if !enabled || client == nil {
		return nil, appwire.InvalidRequest("Manager tool unavailable")
	}
	return hubtool.OperationResult(client.Invoke(ctx, appwire.SessionOperationRequest{Stop: &request}))
}
