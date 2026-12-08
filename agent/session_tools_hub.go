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
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/repair"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// cloneToolParams copies one registered tool's parameter schema into a plain
// map the composed definition can edit without aliasing the registration.
// The json round-trip is the deep copy, so a schema json cannot encode is
// reported instead of silently composed as an empty one. Provider has its own
// seam-wired copy (deepCopyJSONMap) whose marshal/unmarshal swap-vars the
// profile fuzz tests inject failures through; this one takes real errors at
// compose time instead.
func cloneToolParams(params any) (map[string]any, error) {
	data, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	var clone map[string]any
	if err := json.Unmarshal(data, &clone); err != nil {
		return nil, err
	}
	return clone, nil
}

// withStrictOff marks a composed Manager definition non-strict: its schema
// carries optional and mutually exclusive ordinary/Manager branches, which
// strictification would turn into required-everything.
func withStrictOff(def llm.ToolDefinition) llm.ToolDefinition {
	strictFalse := false
	def.Strict = &strictFalse
	return def
}

func managerReadDefinition(def llm.ToolDefinition, ordinary bool) (llm.ToolDefinition, error) {
	var params map[string]any
	if ordinary {
		clone, err := cloneToolParams(def.Parameters)
		if err != nil {
			return llm.ToolDefinition{}, err
		}
		params = clone
	} else {
		params = map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}
	}
	props, _ := params["properties"].(map[string]any)
	if props == nil {
		props = map[string]any{}
		params["properties"] = props
	}
	hub := map[string]any{"type": "object", "additionalProperties": false}
	switch def.Name {
	case "job_list":
		hub = map[string]any{"type": "object", "anyOf": []any{
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"mode"}, "properties": map[string]any{
				"mode":             map[string]any{"type": "string", "enum": []string{"discovery"}},
				"cursor":           map[string]any{"type": "string"},
				"limit":            map[string]any{"type": "integer", "minimum": 0},
				"searchTerm":       map[string]any{"type": "string"},
				"statuses":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"sourceIds":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"includeSubagents": map[string]any{"type": "boolean"},
				"statusOnly":       map[string]any{"type": "boolean"},
			}},
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"mode", "ref"}, "properties": map[string]any{
				"mode":     map[string]any{"type": "string", "enum": []string{"tasks"}},
				"ref":      map[string]any{"type": "string"},
				"offset":   map[string]any{"type": "integer", "minimum": 0},
				"limit":    map[string]any{"type": "integer", "minimum": 0},
				"snapshot": map[string]any{"type": "string"},
			}},
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"mode", "ref", "resource"}, "properties": map[string]any{
				"mode":     map[string]any{"type": "string", "enum": []string{"activity"}},
				"ref":      map[string]any{"type": "string"},
				"resource": map[string]any{"type": "string", "enum": []string{"summary", "delegates", "jobs", "watches"}},
				"scope":    map[string]any{"type": "string"},
				"cursor":   map[string]any{"type": "string"},
				"limit":    map[string]any{"type": "integer", "minimum": 0},
			}},
		}}
		def.Description += " Manager hub discovery returns source-qualified sessions and every configured source, including empty hosts, at one builtAt moment. Local roster rows may carry activeTurnId, activeTurnStartedAt, quietForMs, and probeState (fresh or retained); crashed rows remain listed with status.type systemError and crashed true but cannot route live work. Sources reports answered, attempted-failed, skipped-unattached, or not-selected. Disk-index, alias, and remote rows omit local probe facts. Set hub.mode to discovery. Do not combine hub with ordinary job filters. Discovery rows are ordered by creation time, newest first, then by source-qualified ref, so successive reads are diffable; pass the returned nextCursor to continue after the last row of a page. statusOnly trims each row to its identity and lifecycle state, dropping preview, name, and per-job detail."
	case "model_list":
		hub["properties"] = map[string]any{"host": map[string]any{"type": "string"}, "cwd": map[string]any{"type": "string"}, "refresh": map[string]any{"type": "boolean"}}
		hub["required"] = []string{"host"}
		def.Description += " Manager hub models lists the selected host's available models and diagnostics. refresh waits for a fresh catalog."
	case "read_transcript":
		// The decoder treats these explicit zero values like omitted fields.
		// Keep those calls valid without allowing nonzero cross-branch bounds.
		turnWindow := map[string]any{"type": "object", "oneOf": []any{
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"latest"}, "properties": map[string]any{
				"latest": map[string]any{"type": "integer", "minimum": 1},
			}},
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"turn"}, "properties": map[string]any{
				"turn": map[string]any{"type": "string", "minLength": 1},
			}},
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"since", "limit"}, "properties": map[string]any{
				"since": map[string]any{"type": "string", "minLength": 1}, "limit": map[string]any{"type": "integer", "minimum": 1},
			}},
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"before"}, "properties": map[string]any{
				"before": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"turnId", "limit"}, "properties": map[string]any{
					"turnId": map[string]any{"type": "string", "minLength": 1}, "limit": map[string]any{"type": "integer", "minimum": 1},
				}},
			}},
		}}
		hub = map[string]any{"type": "object", "anyOf": []any{
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"ref"}, "properties": map[string]any{
				"ref":               map[string]any{"type": "string"},
				"jobId":             map[string]any{"type": "string", "enum": []string{""}},
				"cursor":            map[string]any{"type": "string"},
				"itemLimit":         map[string]any{"type": "integer"},
				"maxBytes":          map[string]any{"type": "integer", "enum": []int{0}},
				"turnWindow":        turnWindow,
				"itemTypes":         map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string{"messages", "agentMessage", "userMessage", "steering", "reasoning", "systemMessage", "commandExecution"}}},
				"previewBytes":      map[string]any{"type": "integer", "minimum": 0},
				"messageBytes":      map[string]any{"type": "integer", "minimum": 0},
				"windowBudgetBytes": map[string]any{"type": "integer", "minimum": 0},
			}},
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"ref", "fetchCursor"}, "properties": map[string]any{
				"ref":         map[string]any{"type": "string"},
				"fetchCursor": map[string]any{"type": "string", "minLength": 1},
			}},
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"ref", "jobId"}, "properties": map[string]any{
				"ref":         map[string]any{"type": "string"},
				"jobId":       map[string]any{"type": "string", "minLength": 1},
				"maxBytes":    map[string]any{"type": "integer"},
				"beforeBytes": map[string]any{"type": "integer"},
				"cursor":      map[string]any{"type": "string", "enum": []string{""}},
				"itemLimit":   map[string]any{"type": "integer", "enum": []int{0}},
			}},
		}}
		def.Description += " Manager hub reads a canonical owner ref. jobId selects job metadata in job_status, or bounded job output in read_transcript. read_transcript without jobId pages session history with cursor. Local JSONL, expansion, artifacts, and range arguments do not apply."
	default:
		hub = map[string]any{"type": "object", "anyOf": []any{
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"ref"}, "properties": map[string]any{
				"ref": map[string]any{"type": "string"}, "jobId": map[string]any{"type": "string"},
			}},
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"ref", "expected_ask_revision", "expected_ask_boot_generation"}, "properties": map[string]any{
				"ref":                          map[string]any{"type": "string"},
				"expected_ask_revision":        map[string]any{"type": "integer", "minimum": 0, "maximum": ^uint64(0)},
				"expected_ask_boot_generation": map[string]any{"type": "string", "pattern": `\S`},
				"offset":                       map[string]any{"type": "integer", "minimum": -int(^uint(0)>>1) - 1, "maximum": int(^uint(0) >> 1)},
				"limit":                        map[string]any{"type": "integer", "minimum": -int(^uint(0)>>1) - 1, "maximum": int(^uint(0) >> 1)},
			}},
		}}
		def.Description += " Manager hub reads a canonical owner ref. jobId selects job metadata. Any of expected_ask_revision, expected_ask_boot_generation, offset or limit selects a pending-ask page: supply ref and both observed ask identity fields, never jobId or job-output bounds. The read returns pendingAskPage with composites, total, nextOffset and calllessCount; nextOffset absent ends composite paging."
	}
	props["hub"] = hub
	required := params["required"]
	delete(params, "required")
	if ordinary {
		ordinaryBranch := map[string]any{"type": "object", "not": map[string]any{"type": "object", "required": []string{"hub"}}}
		if required != nil {
			ordinaryBranch["required"] = required
		}
		managerBranch := map[string]any{"type": "object", "required": []string{"hub"}, "properties": map[string]any{"hub": hub, "intent": map[string]any{"type": "string"}}, "additionalProperties": false}
		params["anyOf"] = []any{managerBranch, ordinaryBranch}
	} else {
		params["required"] = []string{"hub"}
	}
	// Strictification requires every property, breaking optional arguments and
	// mutually exclusive ordinary/Manager branches. Keep the validated schema.
	def.Parameters = params
	return withStrictOff(def), nil
}

// composeHubRegistry runs under s.mu. Rebuild from the original registrations
// so repeated composition never grants an ordinary branch to a synthetic tool.
// A definition that cannot be composed leaves the tool's ordinary
// registration in place; its Manager branch is not registered.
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
		for _, name := range []string{"job_list", "job_status", "read_transcript", "model_list", "job_watch", "delegate_send", "delegate", "job_stop", "session_control"} {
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
		composed, err := managerReadDefinition(registered.Definition, ordinary)
		if err != nil {
			continue
		}
		registered.Definition = composed
		registered.Schema = nil
		registered.Limit = schema.ToolOutputLimit{MaxChars: transcriptToolMaxChars}
		registered.ReadOnly = true
		registered.Execute = nil
		if name == "job_status" {
			registered.UnmarshalArgs = unmarshalManagerQuestionArguments
			registered.PreValidate = managerQuestionPrevalidator(registered.PreValidate)
		}
		if name == "job_list" {
			registered.PreValidate = managerListHubPrevalidator(registered.Definition.Parameters, registered.PreValidate)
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
func managerDelegateDefinition(def llm.ToolDefinition, ordinary bool) (llm.ToolDefinition, error) {
	// The registered definition is the single source for property schemas and
	// descriptions. The hub-only variant prunes to what hub creation accepts,
	// so its closed top level declares nothing else; the ordinary variant
	// keeps the owned-delegate surface for the ordinary arm's branch.
	var params map[string]any
	clone, err := cloneToolParams(def.Parameters)
	if err != nil {
		return llm.ToolDefinition{}, err
	}
	params = clone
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
	return withStrictOff(def), nil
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
	composed, err := managerDelegateDefinition(registered.Definition, ordinary)
	if err != nil {
		return
	}
	registered.Definition = composed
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
	registered.PreValidate = func(args map[string]any) error {
		hub, hubCall := args["hub"]
		// A null hub marks a call the caller did not configure as hub
		// creation: repair drops it and the owned-delegate arguments stay
		// legitimate, so the refusal must not classify the call as a hub one.
		if !hubCall || hub == nil {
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

// managerListHubPrevalidator refuses a job_list hub call by naming the
// argument that is wrong and showing a call the advertised schema accepts.
// The generic schema explanation collapses the hub anyOf onto "hub" as a
// whole, with an empty example, so a caller learns neither what to fix nor
// what a valid call looks like. Arms and their declared arguments come from
// the composed definition, so a new hub argument or mode reaches both the
// refusal and its example without a second hand-maintained list.
func managerListHubPrevalidator(params map[string]any, previous func(map[string]any) error) func(map[string]any) error {
	hubSchema, _ := params["properties"].(map[string]any)["hub"].(map[string]any)
	arms := hubListArms(hubSchema)
	if len(arms) == 0 {
		return previous
	}
	modes := make([]string, 0, len(arms))
	for _, arm := range arms {
		modes = append(modes, arm.mode)
	}
	allowed := strings.Join(modes, ", ")
	return func(args map[string]any) error {
		if previous != nil {
			if err := previous(args); err != nil {
				return err
			}
		}
		raw, present := args["hub"]
		if !present || raw == nil {
			return nil
		}
		hub, ok := raw.(map[string]any)
		if !ok {
			return nil
		}
		mode, _ := hub["mode"].(string)
		arm, found := hubListArmForMode(arms, mode)
		if !found {
			if mode == "" {
				return hubListRefusal(arms[0], hub, "hub is missing required argument hub.mode; set hub.mode to one of %s", allowed)
			}
			return hubListRefusal(arms[0], hub, "hub.mode %q is not one of %s", mode, allowed)
		}
		var extras []string
		for field, value := range hub {
			if field == "mode" || value == nil {
				continue
			}
			declared, ok := arm.props[field]
			if !ok {
				extras = append(extras, field)
				continue
			}
			if problem := hubValueProblem(declared, value); problem != "" {
				return hubListRefusal(arm, hub, "hub.%s %s", field, problem)
			}
		}
		if len(extras) > 0 {
			slices.Sort(extras)
			accepted := make([]string, 0, len(arm.props))
			for field := range arm.props {
				accepted = append(accepted, field)
			}
			slices.Sort(accepted)
			return hubListRefusal(arm, hub, "hub does not accept %s for mode %s; hub.%s accepts %s",
				strings.Join(extras, ", "), mode, mode, strings.Join(accepted, ", "))
		}
		for _, field := range arm.required {
			if field == "mode" {
				continue
			}
			if value, ok := hub[field]; ok && value != nil {
				continue
			}
			return hubListRefusal(arm, hub, "hub is missing required argument hub.%s for mode %s", field, mode)
		}
		return nil
	}
}

type hubListProp struct {
	typ   string
	items string
	enum  []string
}

type hubListArm struct {
	mode     string
	required []string
	props    map[string]hubListProp
	schema   map[string]any
}

func hubListArms(hubSchema map[string]any) []hubListArm {
	rawArms, _ := hubSchema["anyOf"].([]any)
	arms := make([]hubListArm, 0, len(rawArms))
	for _, raw := range rawArms {
		armSchema, _ := raw.(map[string]any)
		props, _ := armSchema["properties"].(map[string]any)
		arm := hubListArm{required: hubListStrings(armSchema["required"]), props: make(map[string]hubListProp, len(props)), schema: armSchema}
		for field, rawProp := range props {
			propSchema, _ := rawProp.(map[string]any)
			prop := hubListProp{enum: hubListStrings(propSchema["enum"])}
			prop.typ, _ = propSchema["type"].(string)
			if items, ok := propSchema["items"].(map[string]any); ok {
				prop.items, _ = items["type"].(string)
			}
			arm.props[field] = prop
			if field == "mode" && len(prop.enum) > 0 {
				arm.mode = prop.enum[0]
			}
		}
		arms = append(arms, arm)
	}
	return arms
}

func hubListArmForMode(arms []hubListArm, mode string) (hubListArm, bool) {
	for _, arm := range arms {
		if arm.mode == mode {
			return arm, true
		}
	}
	return hubListArm{}, false
}

func hubListStrings(value any) []string {
	switch typed := value.(type) {
	case []string:
		return typed
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if text, ok := item.(string); ok {
				out = append(out, text)
			}
		}
		return out
	}
	return nil
}

func hubListValueMatchesType(value any, want string) bool {
	switch want {
	case "string":
		_, ok := value.(string)
		return ok
	case "integer":
		number, ok := value.(float64)
		return ok && number == float64(int64(number))
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	}
	return true
}

// hubListExample renders the smallest call the arm's own schema accepts, with
// the repair package's renderer supplying every field the caller omitted or
// got wrong. A value the caller supplied and the arm accepts — a listed enum
// member, the right JSON type, a qualified ref — survives into the example,
// so resending it asks for what the caller meant rather than a default.
func hubListExample(arm hubListArm, hub map[string]any) string {
	rendered := repair.MinimalExample(arm.schema)
	var example map[string]any
	if err := json.Unmarshal([]byte(rendered), &example); err != nil {
		return `{"hub":` + rendered + `}`
	}
	for field, value := range hub {
		if field == "mode" || value == nil {
			continue
		}
		declared, ok := arm.props[field]
		if !ok {
			continue
		}
		if field == "ref" {
			example[field] = usableHubRef(value)
			continue
		}
		if hubValueProblem(declared, value) != "" {
			continue
		}
		example[field] = value
	}
	// A schema placeholder for a ref passes validation but fails ref parsing
	// before dispatch, so an arm that needs one always shows a resolvable ref.
	if _, needsRef := arm.props["ref"]; needsRef {
		if text, _ := example["ref"].(string); !usableHubRefIsRef(text) {
			example["ref"] = usableHubRef(hub["ref"])
		}
	}
	data, err := json.Marshal(map[string]any{"hub": example})
	if err != nil {
		return `{"hub":` + rendered + `}`
	}
	return string(data)
}

// hubValueProblem reports why value is not an accepted value for a declared
// hub property, or "" when the arm accepts it. The refusal naming and the
// example carry-over both ask this one predicate, so the example can only
// keep values the arm accepts.
func hubValueProblem(declared hubListProp, value any) string {
	if !hubListValueMatchesType(value, declared.typ) {
		if declared.typ == "array" && declared.items != "" {
			return "must be an array of " + declared.items + "s"
		}
		return "must be a " + declared.typ
	}
	if items, isArray := value.([]any); isArray && declared.items != "" {
		for _, item := range items {
			if !hubListValueMatchesType(item, declared.items) {
				return "must be an array of " + declared.items + "s"
			}
		}
	}
	// Every integer hub argument is a count or an offset; a negative one
	// would read as "unset" to the page cut and silently return the whole
	// roster.
	if number, isNumber := value.(float64); isNumber && declared.typ == "integer" && number < 0 {
		return "must be zero or greater"
	}
	if text, isText := value.(string); isText && len(declared.enum) > 0 && !slices.Contains(declared.enum, text) {
		return fmt.Sprintf("%q is not one of %s", text, strings.Join(declared.enum, ", "))
	}
	return ""
}

// hubListRefusal names the offending hub argument and shows an accepted call.
// A ref-taking arm the caller left without a usable ref says where one comes
// from, since no self-made ref names a real session.
func hubListRefusal(arm hubListArm, hub map[string]any, format string, args ...any) error {
	message := fmt.Sprintf(format, args...)
	if _, needsRef := arm.props["ref"]; needsRef {
		supplied, _ := hub["ref"].(string)
		if !usableHubRefIsRef(supplied) {
			message += "; ref must be a qualified session ref returned by hub discovery"
		}
	}
	return fmt.Errorf("job_list: %s\nExample: %s", message, hubListExample(arm, hub))
}

func usableHubRefIsRef(text string) bool {
	_, err := appwire.ParseRef(text)
	return err == nil
}

// usableHubRef returns value when it is a qualified source:thread ref, else a
// placeholder every source can resolve.
func usableHubRef(value any) string {
	text, _ := value.(string)
	if _, err := appwire.ParseRef(text); err != nil {
		return "local:session"
	}
	return text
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
	composed, err := managerWatchDefinition(registered.Definition)
	if err != nil {
		return
	}
	registered.Definition = composed
	registered.Schema = nil
	registered.Execute = nil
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

func managerSendDefinition(def llm.ToolDefinition, ordinary bool) (llm.ToolDefinition, error) {
	manager := map[string]any{
		"type": "object", "additionalProperties": false,
		"properties": map[string]any{
			"to":         map[string]any{"type": "string", "description": "Canonical source-qualified session ref, not an owned delegate id."},
			"input_mode": map[string]any{"type": "string", "enum": []string{"start", "queue", "steer"}},
			"message":    map[string]any{"type": "string"},
			"input": map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{
				"type": map[string]any{"type": "string"}, "text": map[string]any{"type": "string"}, "url": map[string]any{"type": "string"},
				"mediaType": map[string]any{"type": "string"}, "data": map[string]any{"type": "string"}, "name": map[string]any{"type": "string"},
				"path": map[string]any{"type": "string"}, "metadata": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
				"mentions": map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"kind": map[string]any{"type": "string"}, "name": map[string]any{"type": "string"}, "offset": map[string]any{"type": "integer"}}, "required": []string{"kind", "name", "offset"}}},
			}, "required": []string{"type"}}},
			"client_mutation_id":           map[string]any{"type": "string"},
			"expected_instance_id":         map[string]any{"type": "string"},
			"expected_ask_revision":        map[string]any{"type": "integer", "minimum": 0, "maximum": ^uint64(0)},
			"expected_ask_boot_generation": map[string]any{"type": "string", "pattern": `\S`},
		},
		"required": []string{"to", "input_mode", "client_mutation_id", "expected_instance_id"},
		"oneOf":    []any{map[string]any{"type": "object", "required": []string{"message"}}, map[string]any{"type": "object", "required": []string{"input"}}},
		"anyOf": []any{
			map[string]any{"type": "object", "required": []string{"expected_ask_revision", "expected_ask_boot_generation"}},
			map[string]any{"type": "object", "not": map[string]any{"type": "object", "anyOf": []any{
				map[string]any{"type": "object", "required": []string{"expected_ask_revision"}},
				map[string]any{"type": "object", "required": []string{"expected_ask_boot_generation"}},
			}}},
		},
	}
	def.Description += " To send to a session on your Manager hub, set to to its canonical source-qualified ref and supply input_mode, client_mutation_id, expected_instance_id, and exactly one of message or typed input. Optionally supply both expected_ask_revision (zero is valid) and expected_ask_boot_generation to fence an answer against the observed pending set; omission keeps unfenced input behavior. These ask fields are not accepted on owned-delegate messages. The result is a human input receipt, not an owned delegate report. A notification does not answer a pending question."
	if ordinary {
		ordinarySchema, err := cloneToolParams(def.Parameters)
		if err != nil {
			return llm.ToolDefinition{}, err
		}
		properties := ordinarySchema["properties"].(map[string]any)
		for key, value := range manager["properties"].(map[string]any) {
			if _, present := properties[key]; !present {
				properties[key] = value
			}
		}
		properties["to"] = map[string]any{"type": "string", "description": "An owned delegate_id (`dlg_...`) for ordinary messages, or a canonical source-qualified session ref with input_mode for Manager input."}
		ordinarySchema["required"] = []string{"to"}
		ordinarySchema["anyOf"] = []any{
			map[string]any{"type": "object", "required": []string{"message"}, "not": map[string]any{"type": "object", "anyOf": []any{map[string]any{"type": "object", "required": []string{"input_mode"}}, map[string]any{"type": "object", "required": []string{"input"}}, map[string]any{"type": "object", "required": []string{"client_mutation_id"}}, map[string]any{"type": "object", "required": []string{"expected_instance_id"}}, map[string]any{"type": "object", "required": []string{"expected_ask_revision"}}, map[string]any{"type": "object", "required": []string{"expected_ask_boot_generation"}}}}},
			map[string]any{"type": "object", "required": manager["required"], "oneOf": manager["oneOf"], "anyOf": manager["anyOf"], "not": map[string]any{"type": "object", "required": []string{"max_wait_ms"}}},
		}
		def.Parameters = ordinarySchema
	} else {
		def.Parameters = manager
	}
	return withStrictOff(def), nil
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
	composed, err := managerSendDefinition(registered.Definition, ordinary)
	if err != nil {
		return
	}
	registered.Definition = composed
	registered.Schema = nil
	registered.Execute = nil
	registered.UnmarshalArgs = unmarshalManagerQuestionArguments
	registered.PreValidate = managerQuestionPrevalidator(registered.PreValidate)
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
	registered := tool.RegisteredTool{}
	strictFalse := false
	registered.Definition = llm.ToolDefinition{
		Name: control, Description: "Apply one typed human session control on the Manager hub. Returns the existing owner's result and authenticated Manager attribution.",
		Parameters: managerControlSchema(),
		Strict:     &strictFalse,
	}
	registered.Exec = func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
		for key := range args {
			if key != "action" && key != "arguments" && key != "intent" {
				return nil, appwire.InvalidParams("unsupported session_control argument")
			}
		}
		raw, err := json.Marshal(args["arguments"])
		if err != nil {
			return nil, err
		}
		request, err := decodeManagerControl(args["action"], raw)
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
		response, err := client.Invoke(ctx, appwire.SessionOperationRequest{Control: &request})
		if err != nil {
			return nil, err
		}
		return response, nil
	}
	_ = s.reg.Register(registered)
}

func (s *Session) invokeHubInput(ctx context.Context, args map[string]any) (any, error) {
	for key := range args {
		switch key {
		case "to", "input_mode", "message", "input", "client_mutation_id", "expected_instance_id", "expected_ask_revision", "expected_ask_boot_generation", "intent":
		default:
			return nil, appwire.InvalidParams("ordinary delegate arguments cannot be combined with Manager input")
		}
	}
	to, _ := args["to"].(string)
	if _, err := appwire.ParseRef(to); err != nil {
		return nil, appwire.InvalidParams(err.Error())
	}
	_, hasText := args["message"]
	_, hasInput := args["input"]
	if hasText == hasInput {
		return nil, appwire.InvalidParams("provide exactly one of message or typed input")
	}
	var fence struct {
		Revision       *uint64 `json:"expected_ask_revision"`
		BootGeneration string  `json:"expected_ask_boot_generation"`
	}
	raw, err := json.Marshal(map[string]any{"expected_ask_revision": args["expected_ask_revision"], "expected_ask_boot_generation": args["expected_ask_boot_generation"]})
	if err != nil {
		return nil, appwire.InvalidParams(err.Error())
	}
	if err := json.Unmarshal(raw, &fence); err != nil {
		return nil, appwire.InvalidParams(err.Error())
	}
	if err := validateManagerAskFence(args, fence.Revision, fence.BootGeneration); err != nil {
		return nil, err
	}
	var input []appwire.InputItem
	if hasText {
		text, ok := args["message"].(string)
		if !ok {
			return nil, appwire.InvalidParams("message must be text")
		}
		input = []appwire.InputItem{{Type: "text", Text: text}}
	} else {
		raw, err := json.Marshal(args["input"])
		if err != nil {
			return nil, err
		}
		decoded, err := decodeManagerArguments[[]appwire.InputItem](raw)
		if err != nil {
			return nil, err
		}
		input = *decoded
	}
	id, _ := args["client_mutation_id"].(string)
	instance, _ := args["expected_instance_id"].(string)
	var request appwire.SessionOperationRequest
	switch args["input_mode"] {
	case "start":
		request.Start = &appwire.TurnStartParams{Ref: to, Input: input, ClientMutationID: id, ExpectedInstanceID: instance, ExpectedAskRevision: fence.Revision, ExpectedAskBootGeneration: fence.BootGeneration}
	case "queue":
		request.Queue = &appwire.TurnQueueParams{Ref: to, Input: input, ClientMutationID: id, ExpectedInstanceID: instance, ExpectedAskRevision: fence.Revision, ExpectedAskBootGeneration: fence.BootGeneration}
	case "steer":
		request.Steer = &appwire.TurnSteerParams{Ref: to, Input: input, ClientMutationID: id, ExpectedInstanceID: instance, ExpectedAskRevision: fence.Revision, ExpectedAskBootGeneration: fence.BootGeneration}
	default:
		return nil, appwire.InvalidParams("input_mode must be start, queue or steer")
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
	return client.Invoke(ctx, request)
}

func validateManagerAskFence(fields map[string]any, revision *uint64, bootGeneration string) error {
	_, hasRevision := fields["expected_ask_revision"]
	_, hasBootGeneration := fields["expected_ask_boot_generation"]
	if hasRevision != hasBootGeneration || (hasRevision && revision == nil) {
		return appwire.InvalidParams("provide both observed ask identity fields")
	}
	return appwire.ValidateAskFence(revision, bootGeneration)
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
	for key := range args {
		if key != "hub" && key != "intent" {
			return nil, appwire.InvalidParams("hub arguments cannot be combined with ordinary arguments")
		}
	}
	raw, err := json.Marshal(args["hub"])
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var request appwire.SessionOperationRequest
	switch name {
	case "job_list":
		var mode struct {
			Mode string `json:"mode"`
		}
		if err := json.Unmarshal(raw, &mode); err != nil {
			return nil, appwire.InvalidParams(err.Error())
		}
		switch mode.Mode {
		case "discovery":
			var p struct {
				Mode string `json:"mode"`
				appwire.ThreadListParams
			}
			if err := decoder.Decode(&p); err != nil {
				return nil, appwire.InvalidParams(err.Error())
			}
			request.Discover = &p.ThreadListParams
		case "tasks":
			var page struct {
				Mode string `json:"mode"`
				appwire.SessionTasksRequest
			}
			if err := decoder.Decode(&page); err != nil {
				return nil, appwire.InvalidParams(err.Error())
			}
			if _, err := appwire.ParseRef(page.Ref); err != nil {
				return nil, appwire.InvalidParams(err.Error())
			}
			request.Tasks = &page.SessionTasksRequest
		case "activity":
			var page struct {
				Mode string `json:"mode"`
				appwire.SessionActivityRequest
			}
			if err := decoder.Decode(&page); err != nil {
				return nil, appwire.InvalidParams(err.Error())
			}
			if _, err := appwire.ParseRef(page.Ref); err != nil {
				return nil, appwire.InvalidParams(err.Error())
			}
			request.Activity = &page.SessionActivityRequest
		default:
			return nil, appwire.InvalidParams("unknown Manager list mode")
		}
	case "model_list":
		var p struct {
			Host    string `json:"host"`
			CWD     string `json:"cwd"`
			Refresh bool   `json:"refresh"`
		}
		if err := decoder.Decode(&p); err != nil {
			return nil, appwire.InvalidParams(err.Error())
		}
		if p.Host == "" {
			return nil, appwire.InvalidParams("selected host is required")
		}
		request.Models = &appwire.ModelListParams{Harness: p.Host, CWD: p.CWD, Refresh: p.Refresh}
	case "read_transcript":
		var p struct {
			appwire.SessionFetchRequest
			JobID       string `json:"jobId"`
			Cursor      string `json:"cursor"`
			ItemLimit   int    `json:"itemLimit"`
			MaxBytes    int64  `json:"maxBytes"`
			BeforeBytes *int64 `json:"beforeBytes"`
			appwire.ThreadWindowParams
		}
		if err := decoder.Decode(&p); err != nil {
			return nil, appwire.InvalidParams(err.Error())
		}
		if _, err := appwire.ParseRef(p.Ref); err != nil {
			return nil, appwire.InvalidParams(err.Error())
		}
		if p.FetchCursor != "" {
			if p.JobID != "" || p.Cursor != "" || p.ItemLimit != 0 || p.MaxBytes != 0 || p.BeforeBytes != nil || p.TurnWindow != nil || len(p.ItemTypes) != 0 || p.PreviewBytes != 0 || p.MessageBytes != 0 || p.WindowBudgetBytes != 0 {
				return nil, appwire.InvalidParams("fetch cannot combine transcript read bounds")
			}
			request.Fetch = &appwire.SessionFetchRequest{Ref: p.Ref, FetchCursor: p.FetchCursor}
		} else if p.JobID != "" {
			if p.Cursor != "" || p.ItemLimit != 0 || p.TurnWindow != nil || len(p.ItemTypes) != 0 || p.PreviewBytes != 0 || p.MessageBytes != 0 || p.WindowBudgetBytes != 0 {
				return nil, appwire.InvalidParams("job output cannot combine history cursors")
			}
			request.JobOutput = &appwire.JobsOutputParams{Ref: p.Ref, JobID: p.JobID, MaxBytes: p.MaxBytes, BeforeBytes: p.BeforeBytes}
		} else {
			if p.MaxBytes != 0 || p.BeforeBytes != nil {
				return nil, appwire.InvalidParams("history cannot combine job output bounds")
			}
			request.Turns = &appwire.ThreadTurnsListParams{
				Ref: p.Ref, Cursor: p.Cursor, ItemLimit: p.ItemLimit,
				ThreadWindowParams: p.ThreadWindowParams,
			}
		}
	default:
		var p struct {
			Ref                       string  `json:"ref"`
			JobID                     string  `json:"jobId"`
			ExpectedAskRevision       *uint64 `json:"expected_ask_revision"`
			ExpectedAskBootGeneration string  `json:"expected_ask_boot_generation"`
			Offset                    *int    `json:"offset"`
			Limit                     *int    `json:"limit"`
		}
		if err := decoder.Decode(&p); err != nil {
			return nil, appwire.InvalidParams(err.Error())
		}
		if _, err := appwire.ParseRef(p.Ref); err != nil {
			return nil, appwire.InvalidParams(err.Error())
		}
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, appwire.InvalidParams(err.Error())
		}
		page := false
		for _, key := range []string{"expected_ask_revision", "expected_ask_boot_generation", "offset", "limit"} {
			if value, present := fields[key]; present {
				page = true
				if value == nil {
					return nil, appwire.InvalidParams("pending ask page fields cannot be null")
				}
			}
		}
		if page {
			if _, present := fields["jobId"]; present {
				return nil, appwire.InvalidParams("pending ask pages cannot combine job arguments")
			}
			if p.ExpectedAskRevision == nil {
				return nil, appwire.InvalidParams("pending ask pages require the observed ask pair")
			}
			if err := validateManagerAskFence(fields, p.ExpectedAskRevision, p.ExpectedAskBootGeneration); err != nil {
				return nil, err
			}
			request.Read = &appwire.ThreadReadParams{Ref: p.Ref, ExpectedAskRevision: p.ExpectedAskRevision, ExpectedAskBootGeneration: p.ExpectedAskBootGeneration, Offset: p.Offset, Limit: p.Limit}
		} else if p.JobID != "" {
			request.Job = &appwire.JobsGetParams{Ref: p.Ref, JobID: p.JobID}
		} else {
			request.Read = &appwire.ThreadReadParams{Ref: p.Ref}
		}
	}
	if err := request.Validate(); err != nil {
		return nil, err
	}
	response, err := client.Invoke(ctx, request)
	if err != nil {
		return nil, err
	}
	return response, nil
}
