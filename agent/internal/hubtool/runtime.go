package hubtool

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcripttool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// Client is the runtime-private transport used by hub-backed session tools.
type Client = appwire.SessionHubClient

// ScheduleToolName is the canonical name of the Manager-only schedule tool.
const ScheduleToolName = "schedule"

// ClientBindingWait bounds how long a hub-backed tool waits for the hub's
// runtime-private binding, matching the watch read budget.
const ClientBindingWait = 2 * time.Second

// ToolPolicy captures the spawn-time allow/deny/ceiling lists that decide
// whether a hub-backed tool may be registered or invoked.
type ToolPolicy struct {
	DeniedList []string
	Allowed    []string
	Ceiling    []string
}

// Denied reports whether name is excluded by p.
func (p ToolPolicy) Denied(name string) bool {
	return p.DeniedAgainst(p.Ceiling, name)
}

// DeniedAgainst evaluates p against an explicit effective ceiling while keeping
// the role's allow/deny lists unchanged.
func (p ToolPolicy) DeniedAgainst(ceiling []string, name string) bool {
	return slices.Contains(p.DeniedList, name) ||
		(len(p.Allowed) > 0 && !slices.Contains(p.Allowed, name)) ||
		(len(ceiling) > 0 && !slices.Contains(ceiling, name))
}

// ClientState is a lock-free snapshot of the session's hub binding state and
// spawn-time tool policy.
type ClientState struct {
	Client      Client
	HubEnabled  bool
	WaitEnabled bool // HubEnabled || peerMessagingEnabled || sessionSpawning
	Closing     bool
	WatchSignal <-chan struct{}
	Policy      ToolPolicy
}

// ComposeInput is the Session.mu-guarded snapshot passed to Runtime.Compose.
type ComposeInput struct {
	Registry             *tool.Registry
	CoreTools            map[string]bool
	ProfileDefs          []llm.ToolDefinition
	ResultToolName       string
	EventKindNames       []string
	Policy               ToolPolicy
	DelegationAllowance  int
	PeerMessagingEnabled bool
	// ApplyDelegateRoster publishes managerOnly (under delegateExclusionsMu)
	// and writes the fresh capability roster onto def before delegate is
	// registered, preserving the ordering invariant that roster generation
	// observes this rebuild's managerOnly set.
	ApplyDelegateRoster func(managerOnly map[string]bool, def *llm.ToolDefinition)
}

// Host supplies the narrow, lock-free session seams required by hubtool.Runtime.
// Implementations own their own locking; Host exposes no lock methods and no
// *Locked callbacks.
type Host interface {
	ClientState() ClientState
	InlineDelegate(ctx context.Context) bool
	AddressesPeer(ref string) bool
	SendToPeer(ctx context.Context, args map[string]any) (any, error)
	ConfigureWatch(ctx context.Context, args map[string]any) (any, error)
}

var composedToolNames = []string{
	"job_list", "job_status", "read_transcript", "model_list",
	"job_watch", "delegate_send", "delegate", "job_stop",
	"session_control", ScheduleToolName,
}

var readToolNames = []string{"job_list", "job_status", "read_transcript", "model_list"}

// Runtime owns a session's hub binding, watch cancellation handles, and Manager
// tool composition state.
//
// Locking: managerOnlyTools is guarded by the host's delegate-exclusions lock.
// All other fields are guarded by the host's primary lock (Host.Lock/Unlock).
type Runtime struct {
	client       Client
	generation   uint64
	enabled      bool
	watchSignal  chan struct{}
	watchCancels map[string]context.CancelFunc
	ordinary     map[string]*tool.RegisteredTool
	// managerOnlyTools names the tools Manager composition registered with no
	// ordinary registration behind them (see Compose). Every spawn path sets
	// Manager=false, so a child never composes one, and the delegate tool
	// ceiling must not advertise them.
	managerOnlyTools map[string]bool
	registry         *tool.Registry
}

// NewRuntime returns a Runtime with an initialized binding-change signal.
func NewRuntime(enabled bool) Runtime {
	return Runtime{
		enabled:     enabled,
		watchSignal: make(chan struct{}),
	}
}

// Accessors below require Host.Lock except ManagerOnlyTools/SetManagerOnlyTools,
// which require the host's delegate-exclusions lock.
func (r *Runtime) Client() Client                            { return r.client }
func (r *Runtime) Enabled() bool                             { return r.enabled }
func (r *Runtime) SetEnabled(enabled bool)                   { r.enabled = enabled }
func (r *Runtime) WatchSignal() chan struct{}                { return r.watchSignal }
func (r *Runtime) HasOrdinary(name string) bool              { _, ok := r.ordinary[name]; return ok }
func (r *Runtime) ManagerOnlyTools() map[string]bool         { return r.managerOnlyTools }
func (r *Runtime) SetManagerOnlyTools(names map[string]bool) { r.managerOnlyTools = names }
func (r *Runtime) HasWatchCancel(id string) bool             { return r.watchCancels[id] != nil }
func (r *Runtime) WatchCancelCount() int                     { return len(r.watchCancels) }

// SetClientLocked installs only a runtime-private connection, advances the
// binding generation, and wakes suspended watches. Caller holds Host.Lock.
func (r *Runtime) SetClientLocked(client Client) {
	r.client = client
	r.generation++
	r.SignalBindingLocked()
}

// SignalBindingLocked wakes suspended watches after the existing transport has
// installed a new binding. Caller holds Host.Lock.
func (r *Runtime) SignalBindingLocked() {
	if r.watchSignal != nil {
		close(r.watchSignal)
	}
	r.watchSignal = make(chan struct{})
}

// InstallWatchLocked registers cancel for id if the watch is still present and
// has no active consumer. Returned retired cancels must be invoked after
// releasing the lock. Caller holds Host.Lock.
func (r *Runtime) InstallWatchLocked(id string, cancel context.CancelFunc, isPresent func(string) bool, onInstall func()) (retired []context.CancelFunc, installed bool) {
	if r.watchCancels == nil {
		r.watchCancels = map[string]context.CancelFunc{}
	}
	// A concurrent create can replace this registration before its transport
	// is installed. Never resurrect that transport or cancel the winner's.
	if !isPresent(id) || r.watchCancels[id] != nil {
		return nil, false
	}
	for watchID, stop := range r.watchCancels {
		if !isPresent(watchID) {
			delete(r.watchCancels, watchID)
			retired = append(retired, stop)
		}
	}
	r.watchCancels[id] = cancel
	if onInstall != nil {
		onInstall()
	}
	return retired, true
}

// CancelWatch removes and invokes the cancel func for id outside lock.
func (r *Runtime) CancelWatch(lock sync.Locker, id string) {
	lock.Lock()
	cancel := r.watchCancels[id]
	delete(r.watchCancels, id)
	lock.Unlock()
	if cancel != nil {
		cancel()
	}
}

// CancelAllWatchesLocked cancels every registered watch handle and clears the map.
// Caller holds Host.Lock.
func (r *Runtime) CancelAllWatchesLocked() {
	for _, cancel := range r.watchCancels {
		cancel()
	}
	clear(r.watchCancels)
}

// WaitForClient returns the bound client, waiting up to budget for the binding
// to be installed. It stops early when no hub-backed tool is enabled or the
// host is closing, and returns nil at the deadline so callers keep their own
// refusal.
func (r *Runtime) WaitForClient(ctx context.Context, budget time.Duration, host Host) Client {
	deadline := time.Now().Add(budget)
	for {
		st := host.ClientState()
		if st.Client != nil || !st.WaitEnabled || st.Closing {
			return st.Client
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil
		}
		timer := time.NewTimer(remaining)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-st.WatchSignal:
			timer.Stop()
		case <-timer.C:
			timer.Stop()
		}
	}
}

func (r *Runtime) requireClient(ctx context.Context, host Host, deniedTool string, requireEnabled bool) (Client, error) {
	st := host.ClientState()
	denied := deniedTool != "" && st.Policy.Denied(deniedTool)
	client := st.Client
	if client == nil && !denied && (!requireEnabled || st.HubEnabled) {
		client = r.WaitForClient(ctx, ClientBindingWait, host)
	}
	if denied || (requireEnabled && !st.HubEnabled) || client == nil {
		return nil, appwire.InvalidRequest("Manager tool unavailable")
	}
	return client, nil
}

// Compose rebuilds the Manager hub tools in in.Registry from the original
// ordinary registrations so repeated composition never grants an ordinary
// branch to a synthetic tool. It returns the manager-only tool set for the
// caller to publish under the delegate-exclusions lock (and also passes it to
// in.ApplyDelegateRoster before composing delegate). Caller holds Session.mu.
func (r *Runtime) Compose(host Host, in ComposeInput) map[string]bool {
	reg := in.Registry
	if r.registry != reg {
		r.ordinary = nil
		r.registry = reg
	}
	if r.ordinary != nil {
		for name, base := range r.ordinary {
			if base == nil {
				reg.Remove(name)
			} else {
				_ = reg.Register(*base)
			}
		}
	}
	if !r.enabled {
		r.ordinary = nil
		return nil
	}
	if r.ordinary == nil {
		r.ordinary = map[string]*tool.RegisteredTool{}
		for _, name := range composedToolNames {
			if base := reg.Get(name); base != nil {
				definition := *base
				r.ordinary[name] = &definition
			} else {
				r.ordinary[name] = nil
			}
		}
	}
	policy := in.Policy
	for _, name := range readToolNames {
		if policy.Denied(name) {
			reg.Remove(name)
			continue
		}
		base := r.ordinary[name]
		var registered tool.RegisteredTool
		if base != nil {
			registered = *base
		} else if name == "job_list" {
			registered.Definition = tool.DefJobListNamed(in.ResultToolName)
		} else if name == "job_status" {
			registered.Definition = tool.DefJobStatusNamed(in.ResultToolName)
		} else {
			continue
		}
		ordinary := r.OrdinaryAvailable(in.ProfileDefs, name)
		registered.Definition = ReadDefinition(registered.Definition, ordinary)
		registered.Schema = nil
		registered.Limit = schema.ToolOutputLimit{MaxChars: transcripttool.MaxChars}
		registered.ReadOnly = true
		registered.Execute = nil
		if name == "job_status" {
			registered.UnmarshalArgs = UnmarshalQuestionArguments
			registered.PreValidate = QuestionPrevalidator(registered.PreValidate)
		}
		if name == "job_list" {
			registered.PreValidate = ListPrevalidator(registered.Definition.Parameters, registered.PreValidate)
		}
		registered.Exec = func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			if _, ok := args["hub"]; ok {
				return r.InvokeRead(ctx, host, name, args)
			}
			if !ordinary {
				return nil, errors.New("ordinary tool branch is unavailable")
			}
			return base.Exec(ctx, env, args)
		}
		_ = reg.Register(registered)
	}
	r.composeWatchTool(host, reg, in)
	r.composeInputTools(host, reg, in)
	r.composeStopTool(host, reg, policy)
	r.composeScheduleTool(reg, policy, host)
	// Compute managerOnly before composing delegate so delegate's capability
	// roster reflects this rebuild's set (a tool with a nil ordinary base, not
	// registered by core setup, and registered by this composition).
	managerOnly := make(map[string]bool, len(r.ordinary))
	for name, base := range r.ordinary {
		if base == nil && !in.CoreTools[name] && reg.Get(name) != nil {
			managerOnly[name] = true
		}
	}
	r.composeDelegateTool(host, reg, in, managerOnly)
	return managerOnly
}

func (r *Runtime) composeDelegateTool(host Host, reg *tool.Registry, in ComposeInput, managerOnly map[string]bool) {
	const name = "delegate"
	if in.Policy.Denied(name) || in.DelegationAllowance <= 0 || r.ordinary[name] == nil {
		reg.Remove(name)
		return
	}
	base := r.ordinary[name]
	registered := *base
	ordinary := r.OrdinaryAvailable(in.ProfileDefs, name)
	registered.Definition = DelegateDefinition(registered.Definition, ordinary)
	// Write the capability roster here on every rebuild so this schema stays
	// aligned with the prompt roster.
	if in.ApplyDelegateRoster != nil {
		in.ApplyDelegateRoster(managerOnly, &registered.Definition)
	}
	registered.PreValidate = DelegatePrevalidator(base.Definition, registered.Definition, registered.PreValidate)
	registered.Schema = nil
	registered.Execute = nil
	registered.Exec = func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
		if _, ok := args["hub"]; ok {
			if host.InlineDelegate(ctx) {
				return nil, appwire.InvalidRequest("hub creation is unavailable for inline agents")
			}
			return r.CreateDelegate(ctx, host, args)
		}
		if !ordinary {
			return nil, appwire.InvalidRequest("ordinary delegation is unavailable")
		}
		return base.Exec(ctx, env, args)
	}
	_ = reg.Register(registered)
}

func (r *Runtime) composeWatchTool(host Host, reg *tool.Registry, in ComposeInput) {
	const name = "job_watch"
	if in.Policy.Denied(name) {
		reg.Remove(name)
		return
	}
	base := r.ordinary[name]
	var registered tool.RegisteredTool
	if base != nil {
		registered = *base
	} else {
		registered.Definition = tool.DefJobWatchNamed(in.EventKindNames, in.ResultToolName)
	}
	ordinary := r.OrdinaryAvailable(in.ProfileDefs, name)
	registered.Definition = WatchDefinition(registered.Definition)
	registered.Schema = nil
	registered.Execute = nil
	registered.PreValidate = nil
	registered.Exec = func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
		if _, ok := args["hub"]; ok {
			return host.ConfigureWatch(ctx, args)
		}
		if !ordinary {
			return nil, appwire.InvalidRequest("ordinary job_watch is unavailable")
		}
		return base.Exec(ctx, env, args)
	}
	_ = reg.Register(registered)
}

func (r *Runtime) composeSendTool(host Host, reg *tool.Registry, in ComposeInput) {
	const send = "delegate_send"
	if in.Policy.Denied(send) {
		reg.Remove(send)
		return
	}
	base := r.ordinary[send]
	var registered tool.RegisteredTool
	if base != nil {
		registered = *base
	} else {
		registered.Definition = tool.DefDelegateSendNamed(in.ResultToolName)
	}
	ordinary := r.OrdinaryAvailable(in.ProfileDefs, send)
	registered.Definition = SendDefinition(registered.Definition, ordinary, in.PeerMessagingEnabled)
	registered.Schema = nil
	registered.Execute = nil
	registered.UnmarshalArgs = UnmarshalQuestionArguments
	registered.PreValidate = QuestionPrevalidator(registered.PreValidate)
	registered.Exec = func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
		to, _ := args["to"].(string)
		if _, err := appwire.ParseRef(to); err == nil {
			// A peer ref with no Manager input field is a message to that
			// session; with one, it is input the hub applies for the Manager.
			if !HasManagerInput(args) && host.AddressesPeer(to) {
				return host.SendToPeer(ctx, args)
			}
			return r.InvokeInput(ctx, host, args)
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
	_ = reg.Register(registered)
}

func (r *Runtime) composeInputTools(host Host, reg *tool.Registry, in ComposeInput) {
	r.composeSendTool(host, reg, in)
	const control = "session_control"
	if in.Policy.Denied(control) {
		return
	}
	registered := tool.RegisteredTool{
		Definition: ControlDefinition(control),
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return r.InvokeControl(ctx, host, args)
		},
	}
	_ = reg.Register(registered)
}

func (r *Runtime) composeStopTool(host Host, reg *tool.Registry, policy ToolPolicy) {
	const name = "job_stop"
	if policy.Denied(name) {
		reg.Remove(name)
		return
	}
	base := r.ordinary[name]
	if base == nil {
		return
	}
	registered := *base
	params := tool.CloneSchemaMap(registered.Definition.Parameters)
	registered.Definition.Parameters = StopSchema(params)
	// Requiring every property would require both job_id and hub, an invalid call.
	registered.Definition = WithStrictOff(registered.Definition)
	registered.Definition.Description += " With Manager enabled, hub={mode,arguments} selects interrupt, delegate (dlg_ ID, one run only, children survive), owned_delegate (dlg_ ID, recursive owned subtree), job (job_ ID, only that shell job plus immediate children when includeChildren is true), shutdown, or force-stop on a source-qualified session."
	registered.Schema = nil
	registered.Execute = nil
	registered.Exec = func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
		if _, hasHub := args["hub"]; hasHub {
			return r.InvokeStop(ctx, host, args)
		}
		return base.Exec(ctx, env, args)
	}
	_ = reg.Register(registered)
}

func (r *Runtime) composeScheduleTool(reg *tool.Registry, policy ToolPolicy, host Host) {
	if policy.Denied(ScheduleToolName) {
		reg.Remove(ScheduleToolName)
		return
	}
	registered := tool.RegisteredTool{
		Definition: ScheduleDefinition(ScheduleToolName),
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return r.InvokeSchedule(ctx, host, args)
		},
	}
	_ = reg.Register(registered)
}

// OrdinaryAvailable reports whether name has both a recorded ordinary base and
// a matching definition in profileDefs. Caller holds Session.mu.
func (r *Runtime) OrdinaryAvailable(profileDefs []llm.ToolDefinition, name string) bool {
	if r.ordinary[name] == nil {
		return false
	}
	for _, definition := range profileDefs {
		if definition.Name == name {
			return true
		}
	}
	return false
}

// CreateDelegate creates a hub session, registers its initial watch, and sends
// its starting prompt if the watch succeeds.
func (r *Runtime) CreateDelegate(ctx context.Context, host Host, args map[string]any) (any, error) {
	creation, err := DecodeCreation(args)
	if err != nil {
		return nil, err
	}
	client, err := r.requireClient(ctx, host, "", true)
	if err != nil {
		return nil, err
	}
	created, err := client.Invoke(ctx, appwire.SessionOperationRequest{Create: &creation.Start})
	out, proceed := CreationResult(created, err)
	if !proceed {
		return out, nil
	}
	// The watch owner subscribes, reads an authoritative initial snapshot and
	// persists the watch before this adapter may submit any task input.
	watch, err := host.ConfigureWatch(ctx, creation.WatchRequest(out.Created.Ref))
	if !out.RecordWatch(watch, err) {
		return out, nil
	}
	id, err := identifier.NewClientMutationID()
	if start := out.InputRequest(creation.Prompt, id, err); start != nil {
		out.RecordInput(client.Invoke(ctx, appwire.SessionOperationRequest{Start: start}))
	}
	return out, nil
}

func (r *Runtime) invokeOperation(ctx context.Context, host Host, deniedTool string, requireEnabled bool, build func() (appwire.SessionOperationRequest, error), format func(appwire.SessionOperationResponse, error) (any, error)) (any, error) {
	request, err := build()
	if err != nil {
		return nil, err
	}
	client, err := r.requireClient(ctx, host, deniedTool, requireEnabled)
	if err != nil {
		return nil, err
	}
	return format(client.Invoke(ctx, request))
}

// InvokeControl decodes and dispatches a session_control operation.
func (r *Runtime) InvokeControl(ctx context.Context, host Host, args map[string]any) (any, error) {
	return r.invokeOperation(ctx, host, "", true, func() (appwire.SessionOperationRequest, error) {
		req, err := DecodeControl(args)
		return appwire.SessionOperationRequest{Control: &req}, err
	}, OperationResult)
}

// InvokeInput decodes and dispatches a Manager delegate_send operation.
func (r *Runtime) InvokeInput(ctx context.Context, host Host, args map[string]any) (any, error) {
	return r.invokeOperation(ctx, host, "", true, func() (appwire.SessionOperationRequest, error) {
		return DecodeInput(args)
	}, OperationResult)
}

// InvokeRead decodes and dispatches a hub read operation.
func (r *Runtime) InvokeRead(ctx context.Context, host Host, name string, args map[string]any) (any, error) {
	client, err := r.requireClient(ctx, host, name, false)
	if err != nil {
		return nil, err
	}
	request, err := DecodeRead(name, args)
	if err != nil {
		return nil, err
	}
	return OperationResult(client.Invoke(ctx, request))
}

// InvokeStop decodes and dispatches a Manager job_stop operation.
func (r *Runtime) InvokeStop(ctx context.Context, host Host, args map[string]any) (any, error) {
	return r.invokeOperation(ctx, host, "", true, func() (appwire.SessionOperationRequest, error) {
		req, err := DecodeStop(args)
		return appwire.SessionOperationRequest{Stop: &req}, err
	}, OperationResult)
}

// InvokeSchedule decodes and dispatches a schedule operation.
func (r *Runtime) InvokeSchedule(ctx context.Context, host Host, args map[string]any) (any, error) {
	return r.invokeOperation(ctx, host, ScheduleToolName, true, func() (appwire.SessionOperationRequest, error) {
		req, err := DecodeSchedule(args)
		return appwire.SessionOperationRequest{Schedule: &req}, err
	}, ScheduleResult)
}
