package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/repair"
	"primeradiant.com/evener/agent/internal/transcripttool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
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

// managerDelegateDefinition keeps the owned-delegate contract on calls without
// hub. A hub call creates a top-level session instead; none of its result is an
// owned delegate report or an acknowledgement of one.
func managerDelegateDefinition(def llm.ToolDefinition, ordinary bool) llm.ToolDefinition {
	// The registered definition is the single source for property schemas and
	// descriptions. The hub-only variant prunes to what hub creation accepts,
	// so its closed top level declares nothing else; the ordinary variant
	// keeps the owned-delegate surface for the ordinary arm's branch.
	params := tool.CloneSchemaMap(def.Parameters)
	props := params["properties"].(map[string]any)
	if !ordinary {
		for name := range props {
			switch name {
			case "prompt", "reasoning_effort", "intent":
			default:
				delete(props, name)
			}
		}
	}
	props["hub"] = map[string]any{
		"type": "object", "additionalProperties": false,
		"properties": map[string]any{
			"host":  map[string]any{"type": "string"},
			"cwd":   map[string]any{"type": "string"},
			"model": map[string]any{"type": "string"},
			"watch": hubWatchSelectorSchema(nil, nil),
		}, "required": []string{"cwd", "model", "watch"},
	}
	params["required"] = []string{"prompt"}
	if ordinary {
		params["anyOf"] = []any{
			map[string]any{"type": "object", "not": map[string]any{"type": "object", "required": []string{"hub"}}},
			map[string]any{"type": "object", "required": []string{"hub"}, "properties": map[string]any{"hub": props["hub"], "prompt": props["prompt"], "reasoning_effort": props["reasoning_effort"], "intent": map[string]any{"type": "string"}}, "additionalProperties": false},
		}
	} else {
		params["required"] = []string{"prompt", "hub"}
	}
	// The base definition guarantees both descriptions are strings. The
	// ordinary variant distinguishes its branches with appended clauses:
	// name exists there and the base effort default (inherit from parent)
	// holds only of the ordinary branch. The hub-only variant has one
	// branch, so it gets hub-creation descriptions directly — the inherited
	// prompt description coaches task_list, fork_context and isolation
	// arguments that branch refuses, and an absent effort keeps the hub's
	// launch default, not a parent's.
	if name, ok := props["name"].(map[string]any); ok {
		name["description"] = strings.TrimSpace(name["description"].(string) + " Not accepted on the Manager hub branch: a hub-created session is not an owned delegate, so the name never surfaces; the created ref and the session's prompt-derived title identify it.")
	}
	effort := props["reasoning_effort"].(map[string]any)
	if ordinary {
		effort["description"] = strings.TrimSpace(effort["description"].(string) + " With hub, it sets the created session's reasoning effort; absent keeps the hub's launch default.")
	} else {
		props["prompt"].(map[string]any)["description"] = "The created session's opening prompt, submitted after creation and the requested watch are confirmed. State the assignment the new session should start with, including any paths or constraints it needs; it starts with no other context."
		effort["description"] = "Reasoning effort for the created session (low, medium, or high). Absent keeps the hub's launch default."
	}
	def.Description += " In a Manager session, hub={cwd,model,watch} creates an independent top-level session, attaches the requested watch and reads its initial state before sending prompt; reasoning_effort sets the created session's reasoning effort, and the other owned-delegate arguments do not apply to hub creation and are refused. hub.host names any host the hub can reach; absent means this hub. Creation, watch and input are reported separately. A failed watch leaves the created session empty; an unknown launch is never retried, and an unknown or unreachable host is refused by the hub. Hub results are not owned delegate reports."
	def.Parameters = params
	return hubtool.WithStrictOff(def)
}

func hubWatchSelectorSchema(extraProperties map[string]any, required []string) map[string]any {
	properties := map[string]any{
		"events":     map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": slices.Clone(hubObservationEvents[:])}},
		"completion": map[string]any{"type": "boolean"},
	}
	maps.Copy(properties, extraProperties)
	nonEmptyEvents := map[string]any{"type": "object", "required": []string{"events"}, "properties": map[string]any{"events": map[string]any{"type": "array", "minItems": 1}}}
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           properties,
		"anyOf": []any{
			nonEmptyEvents,
			map[string]any{
				"type":       "object",
				"required":   []string{"completion"},
				"properties": map[string]any{"completion": map[string]any{"type": "boolean", "const": true}},
				"not":        tool.CloneSchemaMap(nonEmptyEvents),
			},
		},
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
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
	registered.Definition = managerDelegateDefinition(registered.Definition, ordinary)
	// The capability roster is written HERE, once, for the same reason the
	// ordinary definition writes it: this schema is what a Manager request
	// serves. composeHubRegistry re-runs on every rebuildToolDefsCache, so the
	// registration this replaces is rebuilt from current state each time rather
	// than carrying a startup list — which is why the rebuild below needs no
	// second registration of the same tool.
	s.applyDelegateCapabilityRoster(&registered.Definition)
	// The hub branch refuses arguments outside its accepted set before
	// argument repair can drop them: a Manager-only profile's closed top
	// level would otherwise let repair silently discard a named argument and
	// start a session the caller believes it configured. Every rejected name
	// is listed so one retry removes them all. Register applies the shared
	// intent parameter to the definition it stores, so derive the accepted
	// set from the intent-carrying form and a future hub-branch argument
	// flows to the refusal without a second hand-maintained list. PreValidate
	// runs in both the pre-dispatch preparation and registry dispatch, ahead
	// of schema validation and repair in each.
	intentParams := tool.WithIntentParameter(registered.Definition).Parameters
	hubBranch := hubBranchArgumentNames(intentParams)
	// Placeholders are judged against the owned-delegate property schemas of
	// the unpruned base, not the composed top level: the hub-only variant
	// prunes its own properties, but repair still drops an empty-enum value
	// there as an unknown key, so the refusal must skip it on both variants.
	declared, _ := tool.WithIntentParameter(base.Definition).Parameters["properties"].(map[string]any)
	basePreValidate := registered.PreValidate
	registered.PreValidate = func(args map[string]any) error {
		hub, hubCall := args["hub"]
		// A null hub marks a call the caller did not configure as hub
		// creation: repair drops it and the owned-delegate arguments stay
		// legitimate, so the refusal must not classify the call as a hub one.
		if !hubCall || hub == nil {
			if basePreValidate != nil {
				return basePreValidate(args)
			}
			return nil
		}
		var extras []string
		for field, value := range args {
			if _, accepted := hubBranch[field]; accepted {
				continue
			}
			// A null is never a configured argument — repair drops it as an
			// empty optional or an unknown key — and an empty string the
			// declared property's enum does not list is the same placeholder
			// habit. Skip exactly what repair would drop; any other value,
			// including an out-of-enum one, is configured and the refusal
			// names it.
			if value == nil {
				continue
			}
			if value == "" {
				if prop, _ := declared[field].(map[string]any); prop != nil && repair.EmptyMeansAbsent(prop, value) {
					continue
				}
			}
			extras = append(extras, field)
		}
		if len(extras) == 0 {
			return nil
		}
		slices.Sort(extras)
		return fmt.Errorf("invalid_request: delegate hub creation does not accept %s; the call was not applied and no session was created", strings.Join(extras, ", "))
	}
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

// hubBranchArgumentNames returns the hub branch's accepted argument names:
// the anyOf arm that declares a hub property when the ordinary branch is
// composed, else the pruned closed top level. The only arm declaring a hub
// property is the hub branch itself.
func hubBranchArgumentNames(params map[string]any) map[string]any {
	if arms, ok := params["anyOf"].([]any); ok {
		for _, raw := range arms {
			arm, _ := raw.(map[string]any)
			props, _ := arm["properties"].(map[string]any)
			if _, hub := props["hub"]; hub {
				return props
			}
		}
	}
	props, _ := params["properties"].(map[string]any)
	return props
}

type managerCreateStage struct {
	Status     string `json:"status"`
	Ref        string `json:"ref,omitempty"`
	InstanceID string `json:"instanceId,omitempty"`
	Error      string `json:"error,omitempty"`
}

type managerWatchStage struct {
	Status  string `json:"status"`
	WatchID string `json:"watch_id,omitempty"`
	Error   string `json:"error,omitempty"`
}

type managerInputStage struct {
	Status           string                      `json:"status"`
	Disposition      appwire.MutationDisposition `json:"disposition,omitempty"`
	Error            string                      `json:"error,omitempty"`
	ClientMutationID string                      `json:"clientMutationId,omitempty"`
}

type managerCreateOutcome struct {
	Created managerCreateStage `json:"created"`
	Watch   managerWatchStage  `json:"watch"`
	Input   managerInputStage  `json:"input"`
}

func (s *Session) createHubDelegate(ctx context.Context, args map[string]any) (any, error) {
	for key := range args {
		if key != "prompt" && key != "hub" && key != "intent" && key != "reasoning_effort" {
			return nil, appwire.InvalidParams("hub creation cannot combine owned delegate arguments")
		}
	}
	prompt, _ := args["prompt"].(string)
	if strings.TrimSpace(prompt) == "" {
		return nil, appwire.InvalidParams("prompt is required")
	}
	// The schema enum-constrains the effort; an empty value keeps the hub's
	// launch default.
	effort, _ := args["reasoning_effort"].(string)
	raw, err := json.Marshal(args["hub"])
	if err != nil {
		return nil, err
	}
	var hub struct {
		Host  string                      `json:"host"`
		CWD   string                      `json:"cwd"`
		Model string                      `json:"model"`
		Watch appwire.SessionWatchRequest `json:"watch"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&hub); err != nil || hub.CWD == "" || hub.Model == "" {
		return nil, appwire.InvalidParams("hub creation requires cwd, model and watch")
	}
	// The hub owns the reachable roster: a named host is forwarded as the start
	// source and routeThreadStart resolves or refuses it authoritatively. An
	// absent host keeps the historical local default.
	sourceID := strings.TrimSpace(hub.Host)
	if sourceID == "" {
		sourceID = "local"
	}
	if err := validateHubWatchSelectors(hub.Watch.Events, hub.Watch.Completion, 0); err != nil {
		return nil, appwire.InvalidParams("invalid hub watch selectors")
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
	out := managerCreateOutcome{Created: managerCreateStage{Status: "unknown"}, Watch: managerWatchStage{Status: "notAttached"}, Input: managerInputStage{Status: "notSubmitted"}}
	created, err := client.Invoke(ctx, appwire.SessionOperationRequest{Create: &appwire.ThreadStartParams{
		Harness: "evener", Source: sourceID, CWD: hub.CWD, Model: hub.Model, ReasoningEffort: effort,
	}})
	if err != nil {
		out.Created.Error = err.Error()
		if wire, ok := errors.AsType[appwire.WireError](err); ok {
			var partial appwire.ThreadStartPartialErrorData
			if body, marshalErr := json.Marshal(wire.Data); marshalErr == nil && json.Unmarshal(body, &partial) == nil {
				out.Created.Ref, out.Created.InstanceID = partial.CreatedRef, partial.CreatedInstanceID
				if partial.CreatedRef != "" {
					out.Created.Status = "created"
				} else if partial.MutationOutcome == appwire.MutationOutcomeNotAccepted {
					out.Created.Status = "notAccepted"
				}
			}
		}
		return out, nil
	}
	if created.Create == nil || created.Create.Thread.Evener.Ref == "" || created.Create.Thread.Evener.InstanceID == "" {
		out.Created.Error = "creation returned no authoritative identity"
		return out, nil
	}
	out.Created = managerCreateStage{Status: "created", Ref: created.Create.Thread.Evener.Ref, InstanceID: created.Create.Thread.Evener.InstanceID}
	// The watch owner subscribes, reads an authoritative initial snapshot and
	// persists the watch before this adapter may submit any task input.
	hub.Watch.Ref = out.Created.Ref
	watch, err := s.configureHubWatchRuntime(ctx, map[string]any{"operation": "create", "hub": hub.Watch})
	if err != nil {
		out.Watch.Status = "failed"
		out.Watch.Error = err.Error()
		// The partial watch outcome is returned structurally to preserve the created identity.
		//nolint:nilerr
		return out, nil
	}
	out.Watch.Status = "attached"
	if result, ok := watch.(tool.StateResult); ok {
		watch = result.State
	}
	if encoded, marshalErr := json.Marshal(watch); marshalErr == nil {
		var registered struct {
			WatchID string `json:"watch_id"`
		}
		if json.Unmarshal(encoded, &registered) == nil {
			out.Watch.WatchID = registered.WatchID
		}
	}
	if out.Watch.WatchID == "" {
		out.Watch = managerWatchStage{Status: "failed", Error: "watch returned no durable identity"}
		return out, nil
	}
	id, err := identifier.NewClientMutationID()
	if err != nil {
		out.Input.Error = err.Error()
		// The partial input outcome is returned structurally to preserve the created identity.
		//nolint:nilerr
		return out, nil
	}
	input, err := client.Invoke(ctx, appwire.SessionOperationRequest{Start: &appwire.TurnStartParams{
		Ref: out.Created.Ref, ExpectedInstanceID: out.Created.InstanceID, ClientMutationID: id,
		Input: []appwire.InputItem{{Type: "text", Text: prompt}},
	}})
	if err != nil {
		out.Input = managerInputStage{Status: "unknown", Error: err.Error(), ClientMutationID: id}
		if wire, ok := errors.AsType[appwire.WireError](err); ok {
			var detail appwire.ErrorData
			if raw, marshalErr := json.Marshal(wire.Data); marshalErr == nil && json.Unmarshal(raw, &detail) == nil && detail.MutationOutcome == appwire.MutationOutcomeNotAccepted {
				out.Input.Status = "notAccepted"
			}
		}
		return out, nil
	}
	if input.Start == nil {
		out.Input = managerInputStage{Status: "unknown", Error: "input returned no receipt", ClientMutationID: id}
		return out, nil
	}
	out.Input = managerInputStage{Status: "submitted", Disposition: input.Start.Receipt.Disposition, ClientMutationID: id}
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
	registered.Definition = managerWatchDefinition(registered.Definition)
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
	registered.Definition = hubtool.SendDefinition(registered.Definition, ordinary)
	registered.Schema = nil
	registered.Execute = nil
	registered.UnmarshalArgs = hubtool.UnmarshalQuestionArguments
	registered.PreValidate = hubtool.QuestionPrevalidator(registered.PreValidate)
	registered.Exec = func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
		to, _ := args["to"].(string)
		if _, err := appwire.ParseRef(to); err == nil {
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
		return invokeHubResult(client.Invoke(ctx, appwire.SessionOperationRequest{Control: &request}))
	}
	_ = s.reg.Register(registered)
}

// invokeHubResult keeps the hub's error instead of returning a zero-value
// response envelope beside it.
func invokeHubResult(response appwire.SessionOperationResponse, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return response, nil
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
	return invokeHubResult(client.Invoke(ctx, request))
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
	return invokeHubResult(client.Invoke(ctx, request))
}
