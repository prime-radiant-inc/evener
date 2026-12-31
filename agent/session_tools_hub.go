package agent

import (
	"context"
	"errors"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcripttool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
)

// composeHubRegistry runs under s.mu. Rebuild from the original registrations
// so repeated composition never grants an ordinary branch to a synthetic tool.
func (s *Session) composeHubRegistry() {
	if s.hubRegistry != s.reg {
		s.hubOrdinary = nil
		s.hubRegistry = s.reg
	}
	if s.hubOrdinary != nil {
		for name, base := range s.hubOrdinary {
			if base == nil {
				s.reg.Remove(name)
			} else {
				_ = s.reg.Register(*base)
			}
		}
	}
	if !s.hubEnabled {
		s.setManagerOnlyTools(nil)
		s.hubOrdinary = nil
		return
	}
	if s.hubOrdinary == nil {
		s.hubOrdinary = map[string]*tool.RegisteredTool{}
		for _, name := range []string{"job_list", "job_status", "read_transcript", "model_list", "job_watch", "delegate_send", "delegate", "job_stop", "session_control", "schedule"} {
			if base := s.reg.Get(name); base != nil {
				definition := *base
				s.hubOrdinary[name] = &definition
			} else {
				s.hubOrdinary[name] = nil
			}
		}
	}
	for _, name := range []string{"job_list", "job_status", "read_transcript", "model_list"} {
		if s.hubToolDenied(name) {
			s.reg.Remove(name)
			continue
		}
		base := s.hubOrdinary[name]
		var registered tool.RegisteredTool
		if base != nil {
			registered = *base
		} else if name == "job_list" {
			registered.Definition = tool.DefJobListNamed(s.resultToolName())
		} else if name == "job_status" {
			registered.Definition = tool.DefJobStatusNamed(s.resultToolName())
		} else {
			continue
		}
		ordinary := s.hubOrdinaryAvailable(name)
		registered.Definition = hubtool.ReadDefinition(registered.Definition, ordinary)
		registered.Schema = nil
		registered.Limit = schema.ToolOutputLimit{MaxChars: transcripttool.MaxChars}
		registered.ReadOnly = true
		registered.Execute = nil
		if name == "job_status" {
			registered.UnmarshalArgs = hubtool.UnmarshalQuestionArguments
			registered.PreValidate = hubtool.QuestionPrevalidator(registered.PreValidate)
		}
		if name == "job_list" {
			registered.PreValidate = hubtool.ListPrevalidator(registered.Definition.Parameters, registered.PreValidate)
		}
		registered.Exec = func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			if _, ok := args["hub"]; ok {
				return s.invokeHubRead(ctx, name, args)
			}
			if !ordinary {
				return nil, errors.New("ordinary tool branch is unavailable")
			}
			return base.Exec(ctx, env, args)
		}
		_ = s.reg.Register(registered)
	}
	s.composeHubWatchTool()
	s.composeHubInputTools()
	s.composeHubStopTool()
	s.composeHubScheduleTool()
	// Recorded once every branch EXCEPT the delegate has registered what it will:
	// a tool is Manager-only when nothing ordinary supplied it (hubOrdinary's nil
	// base), core registration never supplied it either, and this composition
	// therefore did. A nil base alone is not enough: this session's own
	// allowed/denied policy may have removed an ordinary registration after
	// initMCP, and a child runs core registration itself, so it would still
	// register those. A branch that skipped a name leaves it unregistered, and
	// such a name is not one composition supplies.
	//
	// The delegate is composed AFTER this for one reason: its schema carries the
	// per-role capability roster, and that roster subtracts this set. Decorating
	// it before the set was recorded would bake in the previous rebuild's answer,
	// so the schema and the prompt roster a few lines away could list different
	// tools for the same role. Deferring the delegate costs nothing here: its own
	// membership is decided by a nil hubOrdinary base, in which case it registers
	// nothing, so it contributes no member to the set above.
	managerOnly := make(map[string]bool, len(s.hubOrdinary))
	for name, base := range s.hubOrdinary {
		if base == nil && !s.coreToolNames[name] && s.reg.Get(name) != nil {
			managerOnly[name] = true
		}
	}
	s.setManagerOnlyTools(managerOnly)
	s.composeHubDelegateTool()
}

func (s *Session) composeHubDelegateTool() {
	const name = "delegate"
	if s.hubToolDenied(name) || s.delegationAllowance <= 0 || s.hubOrdinary[name] == nil {
		s.reg.Remove(name)
		return
	}
	base := s.hubOrdinary[name]
	registered := *base
	ordinary := s.hubOrdinaryAvailable(name)
	registered.Definition = hubtool.DelegateDefinition(registered.Definition, ordinary)
	// The capability roster is written HERE, once, for the same reason the
	// ordinary definition writes it: this schema is what a Manager request
	// serves. composeHubRegistry re-runs on every rebuildToolDefsCache, so the
	// registration this replaces is rebuilt from current state each time rather
	// than carrying a startup list — which is why the rebuild below needs no
	// second registration of the same tool.
	s.applyDelegateCapabilityRoster(&registered.Definition)
	registered.PreValidate = hubtool.DelegatePrevalidator(base.Definition, registered.Definition, registered.PreValidate)
	registered.Schema = nil
	registered.Execute = nil
	registered.Exec = func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
		if _, ok := args["hub"]; ok {
			if ctx.Value(ctxInlineDelegateSpecKey{}) != nil {
				return nil, appwire.InvalidRequest("hub creation is unavailable for inline agents")
			}
			return s.createHubDelegate(ctx, args)
		}
		if !ordinary {
			return nil, appwire.InvalidRequest("ordinary delegation is unavailable")
		}
		return base.Exec(ctx, env, args)
	}
	_ = s.reg.Register(registered)
}

func (s *Session) createHubDelegate(ctx context.Context, args map[string]any) (any, error) {
	creation, err := hubtool.DecodeCreation(args)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	client, enabled := s.hubClient, s.hubEnabled
	s.mu.Unlock()
	if client == nil {
		client = s.waitForHubClient(ctx, hubClientBindingWait)
	}
	if client == nil || !enabled {
		return nil, appwire.InvalidRequest("Manager tool unavailable")
	}
	created, err := client.Invoke(ctx, appwire.SessionOperationRequest{Create: &creation.Start})
	out, proceed := hubtool.CreationResult(created, err)
	if !proceed {
		return out, nil
	}
	// The watch owner subscribes, reads an authoritative initial snapshot and
	// persists the watch before this adapter may submit any task input.
	watch, err := s.configureHubWatchRuntime(ctx, creation.WatchRequest(out.Created.Ref))
	if !out.RecordWatch(watch, err) {
		return out, nil
	}
	id, err := identifier.NewClientMutationID()
	if start := out.InputRequest(creation.Prompt, id, err); start != nil {
		out.RecordInput(client.Invoke(ctx, appwire.SessionOperationRequest{Start: start}))
	}
	return out, nil
}

func (s *Session) composeHubWatchTool() {
	const name = "job_watch"
	if s.hubToolDenied(name) {
		s.reg.Remove(name)
		return
	}
	base := s.hubOrdinary[name]
	var registered tool.RegisteredTool
	if base != nil {
		registered = *base
	} else {
		registered.Definition = tool.DefJobWatchNamed(availableEventKindNames(), s.resultToolName())
	}
	ordinary := s.hubOrdinaryAvailable(name)
	registered.Definition = hubtool.WatchDefinition(registered.Definition)
	registered.Schema = nil
	registered.Execute = nil
	registered.PreValidate = nil
	registered.Exec = func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
		if _, ok := args["hub"]; ok {
			return s.configureHubWatchRuntime(ctx, args)
		}
		if !ordinary {
			return nil, appwire.InvalidRequest("ordinary job_watch is unavailable")
		}
		return base.Exec(ctx, env, args)
	}
	_ = s.reg.Register(registered)
}

// composeHubSendTool composes delegate_send's Manager branch beside its
// ordinary one. A definition that cannot be composed is not registered: the
// tool keeps its ordinary registration rather than a Manager branch built
// from a failed clone.
func (s *Session) composeHubSendTool() {
	const send = "delegate_send"
	if s.hubToolDenied(send) {
		s.reg.Remove(send)
		return
	}
	base := s.hubOrdinary[send]
	var registered tool.RegisteredTool
	if base != nil {
		registered = *base
	} else {
		registered.Definition = tool.DefDelegateSendNamed(s.resultToolName())
	}
	ordinary := s.hubOrdinaryAvailable(send)
	registered.Definition = hubtool.SendDefinition(registered.Definition, ordinary, s.peerMessagingEnabled())
	registered.Schema = nil
	registered.Execute = nil
	registered.UnmarshalArgs = hubtool.UnmarshalQuestionArguments
	registered.PreValidate = hubtool.QuestionPrevalidator(registered.PreValidate)
	registered.Exec = func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
		to, _ := args["to"].(string)
		if _, err := appwire.ParseRef(to); err == nil {
			// A peer ref with no Manager input field is a message to that
			// session; with one, it is input the hub applies for the Manager.
			if !hubtool.HasManagerInput(args) && s.addressesPeer(to) {
				return s.sendToPeer(ctx, args)
			}
			return s.invokeHubInput(ctx, args)
		}
		if !ordinary || strings.Contains(to, ":") {
			return nil, appwire.InvalidParams("a canonical session ref is required for Manager input")
		}
		if _, present := args["expected_ask_revision"]; present {
			return nil, appwire.InvalidParams("ask identity requires a Manager session ref")
		}
		if _, present := args["expected_ask_boot_generation"]; present {
			return nil, appwire.InvalidParams("ask identity requires a Manager session ref")
		}
		return base.Exec(ctx, env, args)
	}
	_ = s.reg.Register(registered)
}

func (s *Session) composeHubInputTools() {
	s.composeHubSendTool()
	const control = "session_control"
	if s.hubToolDenied(control) {
		return
	}
	registered := tool.RegisteredTool{Definition: hubtool.ControlDefinition(control)}
	registered.Exec = func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
		request, err := hubtool.DecodeControl(args)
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
		return hubtool.OperationResult(client.Invoke(ctx, appwire.SessionOperationRequest{Control: &request}))
	}
	_ = s.reg.Register(registered)
}

func (s *Session) invokeHubInput(ctx context.Context, args map[string]any) (any, error) {
	request, err := hubtool.DecodeInput(args)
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
	return hubtool.OperationResult(client.Invoke(ctx, request))
}

func (s *Session) hubOrdinaryAvailable(name string) bool {
	if s.hubOrdinary[name] == nil {
		return false
	}
	for _, definition := range s.profile.ToolDefinitions() {
		if definition.Name == name {
			return true
		}
	}
	return false
}

func (s *Session) invokeHubRead(ctx context.Context, name string, args map[string]any) (any, error) {
	s.mu.Lock()
	client := s.hubClient
	denied := s.hubToolDenied(name)
	s.mu.Unlock()
	if client == nil && !denied {
		client = s.waitForHubClient(ctx, hubClientBindingWait)
	}
	if denied || client == nil {
		return nil, appwire.InvalidRequest("Manager tool unavailable")
	}
	request, err := hubtool.DecodeRead(name, args)
	if err != nil {
		return nil, err
	}
	return hubtool.OperationResult(client.Invoke(ctx, request))
}
