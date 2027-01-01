package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/acpdelegate"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/memorypages"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/internal/reviewmcp"
)

// The typed refusals a bound MCP surface can answer with. They are distinct
// so a harness can tell "no binding has committed yet" or "this tool is not
// admitted on this binding" from "this surface is not implemented yet" and
// "this mutating call has no live prompt to belong to"; none is a tool error
// result, all are JSON-RPC errors.
const (
	acpMCPBindingRefusalCode        int64 = -32010
	acpMCPNotImplementedRefusalCode int64 = -32011
	acpMCPLivePromptRefusalCode     int64 = -32012
)

// acpMCPToolNames is the native tool surface an opted-in ACP session exposes.
var acpMCPToolNames = []string{
	"notes_read",
	"notes_agent_set",
	"urls_add",
	"urls_remove",
	"task_list",
	"memory_read",
	"memory_write",
	"memory_edit",
	"memory_search",
	"memory_delete",
}

// acpMCPDelegationToolNames is the delegation surface a root whose profile
// allowlists child harnesses exposes. The names are the MCP tool contract the
// harness calls, not human copy.
var acpMCPDelegationToolNames = []string{
	"delegate_start",
	"delegate_send",
	"delegate_read",
	"delegate_stop",
}

// acpMCPMutatingTools names the surface tools whose calls change durable
// state and which therefore need a live prompt to belong to. The set grows as
// each implementing task pins its own tool; a tool whose mutation depends on
// its arguments is gated by its implementing task.
var acpMCPMutatingTools = map[string]struct{}{
	"notes_agent_set": {},
	"urls_add":        {},
	"urls_remove":     {},
	"memory_write":    {},
	"memory_edit":     {},
	"memory_delete":   {},
}

// acpMCPSurfaceTool reports whether name is one of the tools this surface
// advertises. A revoked surface policy says no to these tools specifically,
// not to the binding they arrived on.
func acpMCPSurfaceTool(name string) bool {
	return slices.Contains(acpMCPToolNames, name)
}

// acpMCPMutatingTool reports whether a surface tool needs a live prompt to
// belong to before it may change durable state.
func acpMCPMutatingTool(name string) bool {
	_, mutating := acpMCPMutatingTools[name]
	return mutating
}

// acpMCPCallMutates reports whether one admitted call changes durable state.
// Most surface tools are classified by name. task_list is mutating only when
// its arguments carry an add or update operation, so a bare view stays a read
// with no live-prompt gate.
func acpMCPCallMutates(tool string, arguments json.RawMessage) bool {
	if tool == "task_list" {
		return taskListArgumentsMutate(arguments)
	}
	return acpMCPMutatingTool(tool)
}

// taskListArgumentsMutate reports whether a task_list call carries an add or
// update operation. It decodes with the same keys the handler reads, so a
// payload the handler treats as a bare view is never gated as a mutation. A
// bare call, an empty array, and a null or absent field are views; a present
// wrong-typed add/update is still an attempted mutation and is gated.
func taskListArgumentsMutate(raw json.RawMessage) bool {
	args, err := toolArguments(raw)
	if err != nil {
		return false
	}
	for _, field := range []any{args["add"], args["update"]} {
		entries, ok := field.([]any)
		if !ok {
			if field == nil {
				continue
			}
			return true
		}
		if len(entries) > 0 {
			return true
		}
	}
	return false
}

// acpMCPInputSchemas is the argument contract each surface tool advertises:
// every property its handler reads, with the JSON type it decodes. task_list
// omits reasoning_effort at every level because an ACP worker has no provider
// profiles to choose an override from; memory_read omits the native image and
// document inputs because the surface read is text-only.
var (
	acpMCPString  = map[string]any{"type": "string"}
	acpMCPInteger = map[string]any{"type": "integer"}
	acpMCPBoolean = map[string]any{"type": "boolean"}

	acpMCPInputSchemas = map[string]map[string]any{
		"notes_read":      acpMCPObject(map[string]any{}),
		"notes_agent_set": acpMCPRequiredObject(map[string]any{"note": acpMCPString}, "note"),
		"urls_add":        acpMCPObject(map[string]any{"url": acpMCPString, "label": acpMCPString}),
		"urls_remove":     acpMCPObject(map[string]any{"id": acpMCPString}),
		"task_list": acpMCPObject(map[string]any{
			"add":    acpMCPArray(acpMCPObject(acpMCPTaskAddProperties())),
			"update": acpMCPArray(acpMCPObject(acpMCPTaskUpdateProperties())),
		}),
		"memory_read": acpMCPObject(map[string]any{
			"file_path": acpMCPString, "offset": acpMCPInteger,
			"limit": acpMCPInteger, "scope": acpMCPString,
		}),
		"memory_search": acpMCPObject(map[string]any{
			"pattern":          acpMCPString,
			"path":             acpMCPString,
			"glob_filter":      acpMCPString,
			"case_insensitive": acpMCPBoolean,
			"max_results":      acpMCPInteger,
			"context_lines":    acpMCPInteger,
			"output_mode":      acpMCPString,
			"scope":            acpMCPString,
		}),
		"memory_write": acpMCPRequiredObject(map[string]any{
			"file_path": acpMCPString, "when": acpMCPString,
			"body": acpMCPString, "scope": acpMCPString,
		}, "file_path", "when", "body", "scope"),
		"memory_edit": acpMCPObject(map[string]any{
			"file_path": acpMCPString, "scope": acpMCPString,
			"edits": acpMCPArray(acpMCPObject(acpMCPMemoryEditProperties())),
		}),
		"memory_delete": acpMCPObject(map[string]any{"file_path": acpMCPString, "scope": acpMCPString}),
	}
)

// acpMCPObject is one input schema object over a set of argument properties.
func acpMCPObject(properties map[string]any) map[string]any {
	return map[string]any{"type": "object", "properties": properties}
}

// acpMCPRequiredObject is an input schema object declaring required argument
// keys alongside its properties.
func acpMCPRequiredObject(properties map[string]any, required ...string) map[string]any {
	return map[string]any{"type": "object", "properties": properties, "required": required}
}

// acpMCPArray is one array property over a shared item schema.
func acpMCPArray(items map[string]any) map[string]any {
	return map[string]any{"type": "array", "items": items}
}

// acpMCPTaskAddProperties names every field an add entry may carry, with the
// per-task reasoning_effort override omitted.
func acpMCPTaskAddProperties() map[string]any {
	return map[string]any{
		"type": acpMCPString, "description": acpMCPString,
		"title": acpMCPString, "prompt": acpMCPString,
		"depends_on": acpMCPArray(acpMCPInteger),
	}
}

// acpMCPTaskUpdateProperties names every field an update entry may carry, with
// the same reasoning_effort omission as the add entries.
func acpMCPTaskUpdateProperties() map[string]any {
	return map[string]any{
		"id": acpMCPInteger, "status": acpMCPString, "notes": acpMCPString,
		"depends_on": map[string]any{"type": []string{"array", "null"}, "items": acpMCPInteger},
	}
}

// acpMCPMemoryEditProperties names every field one memory_edit edit carries.
func acpMCPMemoryEditProperties() map[string]any {
	return map[string]any{
		"old_string": acpMCPString, "new_string": acpMCPString,
		"replace_all": acpMCPBoolean,
	}
}

// acpMCPToolDescriptions says what each surface tool does, so a harness's
// tool list names the operations and not just the surface's existence.
var acpMCPToolDescriptions = map[string]string{
	"notes_read":      "Read the session's human and agent notes.",
	"notes_agent_set": "Set the session's agent note.",
	"urls_add":        "Add a labeled URL to the session's link list.",
	"urls_remove":     "Remove a URL from the session's link list by id.",
	"task_list":       "Read the session's task list; with add or update, mutate it.",
	"memory_read":     "Read a personal or project memory page, or the memory index.",
	"memory_write":    "Write or replace one memory page; Evener generates frontmatter from when. Use memory_edit for incremental edits.",
	"memory_edit":     "Edit a memory page with string replacements.",
	"memory_search":   "Search memory pages for matching lines.",
	"memory_delete":   "Delete a memory page.",
}

// acpMCPTools is the surface's schema table. Each tool advertises the argument
// fields its handler reads.
func acpMCPTools() []reviewmcp.Tool {
	tools := make([]reviewmcp.Tool, 0, len(acpMCPToolNames))
	for _, name := range acpMCPToolNames {
		tools = append(tools, reviewmcp.Tool{
			Name:        name,
			Description: acpMCPToolDescriptions[name],
			InputSchema: acpMCPInputSchemas[name],
		})
	}
	return tools
}

// acpMCPDelegationInputSchemas is the argument contract each delegation tool
// advertises: every field its dispatcher reads. AddTool panics on a non-object
// schema, so each entry stays an object.
var acpMCPDelegationInputSchemas = map[string]map[string]any{
	"delegate_start": acpMCPRequiredObject(map[string]any{
		"harness": acpMCPString, "name": acpMCPString,
		"brief": acpMCPString, "request_id": acpMCPString,
	}, "harness", "name", "brief", "request_id"),
	"delegate_send": acpMCPRequiredObject(map[string]any{
		"child_id": acpMCPString, "after_run": acpMCPString,
		"brief": acpMCPString, "request_id": acpMCPString,
	}, "child_id", "after_run", "brief", "request_id"),
	"delegate_read": acpMCPObject(map[string]any{
		"run": acpMCPString, "wait_ms": acpMCPInteger, "cursor": acpMCPString,
	}),
	"delegate_stop": acpMCPRequiredObject(map[string]any{
		"child_id": acpMCPString, "after_run": acpMCPString,
		"request_id": acpMCPString,
	}, "child_id", "after_run", "request_id"),
}

// acpMCPDelegationTools is the delegation surface's schema table.
func acpMCPDelegationTools() []reviewmcp.Tool {
	tools := make([]reviewmcp.Tool, 0, len(acpMCPDelegationToolNames))
	for _, name := range acpMCPDelegationToolNames {
		tools = append(tools, reviewmcp.Tool{
			Name:        name,
			Description: acpMCPDelegationToolDescriptions[name],
			InputSchema: acpMCPDelegationInputSchemas[name],
		})
	}
	return tools
}

// acpMCPToolsForPolicy is the tool list a binding advertises: each ever-enabled
// policy contributes its set, and revocation never subtracts from it. A helper
// lists the surface its binding was admitted with so the harness can call a
// revoked tool and receive the admission refusal.
func acpMCPToolsForPolicy(surfaceEver, delegationEver bool) []reviewmcp.Tool {
	tools := make([]reviewmcp.Tool, 0, len(acpMCPToolNames)+len(acpMCPDelegationToolNames))
	if surfaceEver {
		tools = append(tools, acpMCPTools()...)
	}
	if delegationEver {
		tools = append(tools, acpMCPDelegationTools()...)
	}
	return tools
}

// acpMCPDelegationToolDescriptions names each delegation tool's operation.
var acpMCPDelegationToolDescriptions = map[string]string{
	"delegate_start": "Start an allowed ACP child. Save child_id and run. Retry a lost reply with the same arguments and request_id.",
	"delegate_send":  "Send one follow-up to an ACP child. Set after_run to its latest settled run. Retry only with all original arguments.",
	"delegate_read":  "Omit run to list children and their latest_run. Pass run to read a report. Continue with the same run and next_cursor as cursor.",
	"delegate_stop":  "Cancel one ACP run. Pass the intended receipt as after_run. A newer run makes it stale. Read the outcome with delegate_read.",
}

// runACPMCPHelper is the hidden stdio entry the descriptor's helper argument
// names. It serves the evener surface over this process's stdin/stdout and
// relays every tool call to the worker that issued the binding.
func runACPMCPHelper(_ []string, stdin io.Reader, stdout, _ io.Writer) error {
	ctx := context.Background()
	var tools []reviewmcp.Tool
	if relay, bound := reviewmcp.RelayFromEnv(); bound {
		tools, _ = relay.Tools(ctx)
	}
	return reviewmcp.ServeStdio(ctx, stdin, stdout, tools, acpMCPCallWithMeta)
}

// acpMCPCallWithMeta relays one call (with request _meta and progress
// streaming) and serves the worker's answer: a tool result when the worker ran
// the tool, or the stable protocol error code when the call was refused
// admission. Without a descriptor binding the helper has nothing to relay,
// which is itself the binding refusal.
func acpMCPCallWithMeta(ctx context.Context, tool string, arguments json.RawMessage, callCtx reviewmcp.CallContext) (*mcp.CallToolResult, error) {
	relay, bound := reviewmcp.RelayFromEnv()
	if !bound {
		return nil, &jsonrpc.Error{Code: acpMCPBindingRefusalCode, Message: "the evener MCP surface has no binding"}
	}
	answer, err := relay.Call(ctx, reviewmcp.CallRequest{
		Tool:      tool,
		Arguments: arguments,
		Meta:      callCtx.Meta,
	}, callCtx.Progress)
	if err != nil {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "the issuing worker did not answer the tool call"}
	}
	if answer.Result != nil {
		return answer.Result, nil
	}
	return nil, &jsonrpc.Error{Code: answer.Code, Message: answer.Message}
}

// acpMCPPolicy is the admission state one binding was started with: the ever
// flags list its tools; the revoked flags gate which it still admits a call for.
type acpMCPPolicy struct {
	surfaceEver       bool
	surfaceRevoked    bool
	fullEver          bool
	fullRevoked       bool
	delegationEver    bool
	delegationRevoked bool
}

// acpMCPService is the worker's private Unix service: the only place a
// helper's call is admitted, and only with this binding's grant. The grant is
// minted for this live binding, kept in memory, and never persisted or logged.
type acpMCPService struct {
	addr       string
	grant      string
	server     *http.Server
	cancel     context.CancelFunc
	closeOnce  sync.Once
	inflightMu sync.Mutex
	closed     bool
	inflight   sync.WaitGroup
	finished   chan struct{}
	committed  atomic.Bool
	retirement *agent.RetirementController
	// policy records the surface and delegation opt-in / revocation flags for
	// this binding. Revocation refuses calls without hiding advertised tools.
	policy acpMCPPolicy
	// promptLive reports whether the issuing worker currently has a prompt in
	// flight. It is read per call, never captured at session start.
	promptLive func() bool
	// activeTurn names the parent turn a delegated start belongs to. It is
	// read per call, so the journal records the turn that admitted the child.
	activeTurn func() string
	// delegates is the delegate lifecycle controller this binding drives. It
	// is bound before the surface commits; a call that arrives earlier finds
	// none.
	delegates atomic.Pointer[acpdelegate.Controller]
	// store names the worker Store that owns this session's indexed metadata.
	// It is set once the store opens; a call that arrives earlier finds none.
	store atomic.Pointer[acpbridge.Store]
	// fullHost is the headless ToolsOnly Evener session backing ACP mode="full".
	fullHost atomic.Pointer[agent.Session]
	// toolStates buffers structured Evener ToolState from InvokeExternalTool
	// until the matching terminal ACP tool_call_update consumes it.
	toolStates atomic.Pointer[acpToolStateCache]
	// cwd is the session working directory bare URL paths resolve against.
	cwd string
	// stateDir and sessionID name the worker's session, so the memory audit
	// journal and the shared task store point at the same durable session.
	stateDir  string
	sessionID string
	// tasks is the one TaskStore this serve root shares, so the cursor seeded
	// at resume and every later surface mutation publish from one incarnation.
	tasks *taskpkg.TaskStore
	// emit publishes a surface mutation's event after its durable write lands.
	// The worker passes its bound method at construction, so it is never nil;
	// the worker's own RecordAppEvent guards delivery until its server exists.
	emit func(events.SessionEvent)
	// steer queues daemon-authored steering for the harness's next turn
	// boundary (task reminders the native session also injects).
	steer func(text, kind string) error
	// audit appends the memory mutation journal. It is set once at start.
	audit *mcpMemoryAuditWriter
}

// startACPMCPService opens the private listener through the serve deps' own
// seam, so the service shares the worker's lifecycle. A failed setup admits
// nothing.
func startACPMCPService(ctx context.Context, listen func(context.Context, string, string) (net.Listener, error), policy acpMCPPolicy, promptLive func() bool, activeTurn func() string, cwd, stateDir, sessionID string, tasks *taskpkg.TaskStore, emit func(events.SessionEvent), steer func(text, kind string) error) (*acpMCPService, error) {
	listener, err := daemonprocess.ListenPrivateSocket(ctx, listen, "m")
	if err != nil {
		return nil, err
	}
	serviceCtx, serviceCancel := context.WithCancel(ctx)
	s := &acpMCPService{addr: listener.Addr().String(), grant: rand.Text(), cancel: serviceCancel, finished: make(chan struct{}), policy: policy, promptLive: promptLive, activeTurn: activeTurn, cwd: cwd, stateDir: stateDir, sessionID: sessionID, tasks: tasks, emit: emit, steer: steer, audit: newMCPMemoryAuditWriter()}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /call", s.answerCall)
	mux.HandleFunc("GET /tools", s.answerTools)
	s.server = &http.Server{
		Handler:     mux,
		BaseContext: func(net.Listener) context.Context { return serviceCtx },
	}
	go func() {
		defer close(s.finished)
		_ = s.server.Serve(listener)
	}()
	return s, nil
}

// markCommitted records that the session binding this service belongs to has
// committed: from then on a tool call is no longer refused for want of a
// binding.
func (s *acpMCPService) markCommitted() {
	if s != nil {
		s.committed.Store(true)
	}
}

// bindStore names the worker Store that owns this session's indexed metadata.
// The store opens after the service starts, so this is set separately from
// construction; a call that arrives before then finds no store.
func (s *acpMCPService) bindStore(store *acpbridge.Store) {
	if s != nil {
		s.store.Store(store)
	}
}

// bindDelegates names the controller this binding drives. The controller is
// bound before the surface commits, so a committed call always finds it.
func (s *acpMCPService) bindDelegates(controller *acpdelegate.Controller) {
	if s != nil && controller != nil {
		s.delegates.Store(controller)
	}
}

// bindFullHost binds the headless ToolsOnly Evener session that serves all
// non-delegation tools for an ACP mode="full" binding.
func (s *acpMCPService) bindFullHost(host *agent.Session) {
	if s != nil {
		s.fullHost.Store(host)
	}
}

func (s *acpMCPService) bindToolStates(cache *acpToolStateCache) {
	if s != nil {
		s.toolStates.Store(cache)
	}
}

// updateMetaThroughStore routes ToolsOnly session metadata updates (notes and
// URLs) through the worker's bound acpbridge.Store once open.
func (s *acpMCPService) updateMetaThroughStore(mutate func(*schema.SessionMeta)) error {
	if s == nil {
		return errMemoryMetaUnavailable
	}
	applied, err := s.applyMeta(mutate)
	if !applied {
		return errMemoryMetaUnavailable
	}
	return err
}

// answerCall admits one grant-checked call and answers with the served tool
// result or the refusal its state requires. The checks run in one fixed order:
// a pre-commit binding refuses everything, delegation tools are judged by the
// delegation policy, full-mode tools route through the ToolsOnly Evener host
// with NDJSON progress streaming, traditional surface tools are judged by the
// surface policy, and every other name is not implemented.
func (s *acpMCPService) answerCall(w http.ResponseWriter, r *http.Request) {
	if !s.admitsGrant(r) {
		// A grant this binding does not admit is a binding refusal. Answering
		// it in band lets the helper put the stable code on the wire; only an
		// unreachable worker stays a transport error.
		writeMCPRefusal(w, acpMCPBindingRefusalCode)
		return
	}
	// Allow full-mode tool argument payloads up to Evener's 2 MiB tool limit
	// plus JSON request envelope overhead.
	var call reviewmcp.CallRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 3<<20)).Decode(&call); err != nil {
		http.Error(w, "refused", http.StatusBadRequest)
		return
	}
	// Drain any trailing bytes to EOF so net/http starts its background read
	// and propagates client disconnect / cancellation to r.Context().
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 1<<10))
	if !s.committed.Load() {
		writeMCPRefusal(w, acpMCPBindingRefusalCode)
		return
	}
	delegateRun := call.Tool == "delegate_start" || (call.Tool == "delegate_send" && s.routeDelegateSendToACP(call.Arguments))
	if s.retirement != nil && (delegateRun || call.Tool == "delegate_stop" || (!s.policy.fullEver && acpMCPCallMutates(call.Tool, call.Arguments))) {
		release, err := s.retirement.BeginMutation(s.sessionID, "admission")
		if err != nil {
			writeMCPRefusal(w, acpMCPBindingRefusalCode)
			return
		}
		defer release()
	}
	switch {
	case delegateRun:
		turnID := s.activeParentTurn()
		switch {
		case !s.policy.delegationEver || s.policy.delegationRevoked:
			writeMCPRefusal(w, acpMCPBindingRefusalCode)
		case s.promptLive != nil && s.activeTurn != nil && turnID == "":
			writeMCPRefusal(w, acpMCPLivePromptRefusalCode)
		case s.promptLive != nil && s.activeTurn == nil && !s.promptLive():
			writeMCPRefusal(w, acpMCPLivePromptRefusalCode)
		case call.Tool == "delegate_start":
			s.answerDelegateStart(r.Context(), w, call.Arguments, turnID)
		default:
			s.answerDelegateSend(r.Context(), w, call.Arguments, turnID)
		}
	case call.Tool == "delegate_read" || call.Tool == "delegate_stop":
		if !s.policy.delegationEver {
			writeMCPRefusal(w, acpMCPBindingRefusalCode)
			return
		}
		if call.Tool == "delegate_read" {
			s.answerDelegateRead(r.Context(), w, call.Arguments)
		} else {
			s.answerDelegateStop(r.Context(), w, call.Arguments)
		}
	case s.policy.fullEver:
		host := s.fullHost.Load()
		switch {
		case s.policy.fullRevoked || host == nil:
			writeMCPRefusal(w, acpMCPBindingRefusalCode)
		case !s.hasFullTool(host, call.Tool):
			writeMCPRefusal(w, acpMCPNotImplementedRefusalCode)
		case s.promptLive != nil && acpFullToolMutates(call.Tool, call.Arguments) && !s.promptLive():
			writeMCPRefusal(w, acpMCPLivePromptRefusalCode)
		default:
			s.answerFullTool(r.Context(), w, host, call)
		}
	case acpMCPSurfaceTool(call.Tool):
		switch {
		case !s.policy.surfaceEver || s.policy.surfaceRevoked:
			writeMCPRefusal(w, acpMCPBindingRefusalCode)
		case s.promptLive != nil && acpMCPCallMutates(call.Tool, call.Arguments) && !s.promptLive():
			writeMCPRefusal(w, acpMCPLivePromptRefusalCode)
		case !s.answerSurfaceTool(r.Context(), w, call.Tool, call.Arguments):
			writeMCPRefusal(w, acpMCPNotImplementedRefusalCode)
		}
	default:
		writeMCPRefusal(w, acpMCPNotImplementedRefusalCode)
	}
}

func (s *acpMCPService) routeDelegateSendToACP(arguments json.RawMessage) bool {
	if !s.policy.fullEver {
		return true
	}
	if !s.policy.delegationEver {
		return false
	}
	if isHubDelegateSendCall(arguments) && s.hasFullTool(s.fullHost.Load(), "delegate_send") {
		return false
	}
	return true
}

func isHubDelegateSendCall(raw json.RawMessage) bool {
	args, err := toolArguments(raw)
	if err != nil {
		return false
	}
	if _, hasInputMode := args["input_mode"]; hasInputMode {
		return true
	}
	_, hasChildID := args["child_id"]
	if hasChildID {
		return false
	}
	_, hasTo := args["to"]
	_, hasRef := args["ref"]
	return hasTo || hasRef
}

// appendACPMCPDelegationTools appends ACP delegation tools to full-mode tools,
// merging/deduplicating delegate_send when Manager mode already exposes a hub
// delegate_send tool on the ToolsOnly host.
func appendACPMCPDelegationTools(tools []reviewmcp.Tool) []reviewmcp.Tool {
	existing := make(map[string]int, len(tools))
	for i, td := range tools {
		existing[td.Name] = i
	}
	for _, dt := range acpMCPDelegationTools() {
		if idx, dup := existing[dt.Name]; dup {
			if dt.Name == "delegate_send" {
				merged := tools[idx]
				merged.Description = strings.TrimSpace(merged.Description) + " For an ACP child, pass only child_id, after_run, brief, and request_id. Use its latest settled run for the one follow-up."
				if mergedSchema, ok := merged.InputSchema.(map[string]any); ok {
					if schemaMap, ok := mergedSchema["properties"].(map[string]any); ok {
						props := make(map[string]any, len(schemaMap)+3)
						maps.Copy(props, schemaMap)
						if dtSchema, ok := dt.InputSchema.(map[string]any); ok {
							if delProps, ok := dtSchema["properties"].(map[string]any); ok {
								for k, v := range delProps {
									if _, present := props[k]; !present {
										props[k] = v
									}
								}
							}
						}
						merged.InputSchema = acpMCPObject(props)
					}
				}
				tools[idx] = merged
			}
			continue
		}
		tools = append(tools, dt)
	}
	return tools
}

func (s *acpMCPService) hasFullTool(host *agent.Session, name string) bool {
	if host == nil || name == "" {
		return false
	}
	for _, def := range host.ExternalToolDefinitions() {
		if def.Name == name {
			return true
		}
	}
	return false
}

// beginInflight admits one full-mode tool execution into the WaitGroup unless
// Close has already started, preventing WaitGroup Add/Wait races and any tool
// execution or audit write after teardown begins.
func (s *acpMCPService) beginInflight() bool {
	s.inflightMu.Lock()
	defer s.inflightMu.Unlock()
	if s.closed {
		return false
	}
	s.inflight.Add(1)
	return true
}

// answerFullTool executes one Evener tool on the ToolsOnly host while
// streaming periodic NDJSON progress frames so long-running shell or code
// calls keep MCP progress tokens alive without blocking on a fixed timeout.
func (s *acpMCPService) answerFullTool(ctx context.Context, w http.ResponseWriter, host *agent.Session, call reviewmcp.CallRequest) {
	if !s.beginInflight() {
		writeMCPRefusal(w, acpMCPBindingRefusalCode)
		return
	}
	// A disconnected HTTP caller can leave the tool running. Transfer its
	// admission lease with the inflight slot to the execution goroutine.
	finish := s.inflight.Done
	if s.retirement != nil && acpFullToolMutates(call.Tool, call.Arguments) {
		release, err := s.retirement.BeginMutation(s.sessionID, "admission")
		if err != nil {
			s.inflight.Done()
			writeMCPRefusal(w, acpMCPBindingRefusalCode)
			return
		}
		finish = func() {
			release()
			s.inflight.Done()
		}
	}
	handedOff := false
	defer func() {
		if !handedOff {
			finish()
		}
	}()
	var auditJournal, auditOp, auditPage string
	if op, isMemMut := acpFullMemoryMutationOp(call.Tool); isMemMut {
		if args, err := toolArguments(call.Arguments); err == nil {
			scope := memoryStringArg(args, "scope")
			rawPath := acpFullMemoryFilePathArg(args)
			page := ""
			if rawPath != "" {
				page = filepath.ToSlash(filepath.Clean(rawPath))
			}
			journal, auditErr := s.mcpMemoryAuditAttempt(op, scope, page)
			if auditErr != nil {
				writeMCPAnswer(w, toolErrorAnswer(auditErr))
				return
			}
			auditJournal, auditOp, auditPage = journal, op, page
		}
	}
	callID, _ := call.Meta["claudecode/toolUseId"].(string)
	execCtx := ctx
	if s.activeTurn != nil {
		execCtx = agent.WithExternalTurnID(execCtx, s.activeTurn())
	}
	type execOutcome struct {
		res agent.ExternalToolResult
		err error
	}
	doneCh := make(chan execOutcome, 1)
	handedOff = true
	go func() {
		defer finish()
		res, err := host.InvokeExternalTool(execCtx, callID, call.Tool, call.Arguments)
		if auditJournal != "" {
			outcome := "ok"
			if err != nil || res.IsError {
				outcome = "failed"
			}
			s.mcpMemoryAuditResult(auditJournal, auditOp, auditPage, outcome)
		}
		if err == nil && len(res.ToolState) > 0 {
			if cache := s.toolStates.Load(); cache != nil {
				toolName := res.ToolName
				if toolName == "" {
					toolName = call.Tool
				}
				cache.Record(callID, res.CallID, toolName, res.ToolState)
			}
		}
		doneCh <- execOutcome{res: res, err: err}
	}()

	w.Header().Set("Content-Type", reviewmcp.StreamContentType)
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	flusher, _ := w.(http.Flusher)

	interval := acpFullProgressInterval
	if interval <= 0 {
		interval = 10 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var tick float64
	for {
		select {
		case out := <-doneCh:
			var answer reviewmcp.Answer
			if out.err != nil {
				answer = toolErrorAnswer(out.err)
			} else {
				answer = fullToolResultAnswer(out.res)
			}
			_ = enc.Encode(reviewmcp.StreamFrame{Answer: &answer})
			if flusher != nil {
				flusher.Flush()
			}
			return
		case <-ticker.C:
			tick++
			_ = enc.Encode(reviewmcp.StreamFrame{
				Progress: &reviewmcp.ProgressUpdate{
					Progress: tick,
					Message:  call.Tool + " running",
				},
			})
			if flusher != nil {
				flusher.Flush()
			}
		case <-ctx.Done():
			return
		}
	}
}

func fullToolResultAnswer(res agent.ExternalToolResult) reviewmcp.Answer {
	result := &mcp.CallToolResult{
		IsError: res.IsError,
		Content: []mcp.Content{&mcp.TextContent{Text: res.Output}},
	}
	if len(res.ImageData) > 0 && res.ImageMediaType != "" {
		if strings.HasPrefix(strings.ToLower(res.ImageMediaType), "image/") {
			result.Content = append(result.Content, &mcp.ImageContent{
				Data:     res.ImageData,
				MIMEType: res.ImageMediaType,
			})
		} else {
			uri := "evener://tool-result/" + res.CallID
			if res.CallID == "" {
				uri = "evener://tool-result/document"
			}
			result.Content = append(result.Content, &mcp.EmbeddedResource{
				Resource: &mcp.ResourceContents{
					URI:      uri,
					MIMEType: res.ImageMediaType,
					Blob:     res.ImageData,
				},
			})
		}
	}
	if len(res.ToolState) > 0 {
		var stateObj map[string]any
		if err := json.Unmarshal(res.ToolState, &stateObj); err == nil && stateObj != nil {
			result.StructuredContent = stateObj
		}
	}
	return reviewmcp.Answer{Result: result}
}

// answerTools answers the binding's tool list before any commit, so a probe
// launched while session/new is in flight still sees the surface it may call.
// Revocation never subtracts a tool: the call is refused, not hidden.
func (s *acpMCPService) answerTools(w http.ResponseWriter, r *http.Request) {
	if !s.admitsGrant(r) {
		writeMCPRefusal(w, acpMCPBindingRefusalCode)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if s.policy.fullEver {
		tools := fullHostMCPTools(s.fullHost.Load())
		if s.policy.delegationEver {
			tools = appendACPMCPDelegationTools(tools)
		}
		_ = json.NewEncoder(w).Encode(tools)
		return
	}
	_ = json.NewEncoder(w).Encode(acpMCPToolsForPolicy(s.policy.surfaceEver, s.policy.delegationEver))
}

// admitsGrant reports whether the request carries this binding's grant.
func (s *acpMCPService) admitsGrant(r *http.Request) bool {
	return subtle.ConstantTimeCompare([]byte(r.Header.Get(reviewmcp.GrantHeader)), []byte(s.grant)) == 1
}

// writeMCPRefusal answers one admission refusal as a JSON-RPC error code,
// with the one-line reason a harness's diagnostics print.
func writeMCPRefusal(w http.ResponseWriter, code int64) {
	writeMCPAnswer(w, reviewmcp.Answer{Code: code, Message: acpMCPRefusalMessages[code]})
}

// acpMCPRefusalMessages pairs each stable refusal code with its reason. The
// codes are the contract; the messages exist so a harness's error surface is
// not blank.
var acpMCPRefusalMessages = map[int64]string{
	acpMCPBindingRefusalCode:        "the tool call was refused: no admitted binding for this surface",
	acpMCPNotImplementedRefusalCode: "the tool is not implemented by this surface",
	acpMCPLivePromptRefusalCode:     "the call changes durable state and needs a live prompt to belong to",
}

func writeMCPAnswer(w http.ResponseWriter, answer reviewmcp.Answer) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}

// acpMCPNotesSnapshot is the notes_read State map: both whiteboards and the
// full URL list with entry ids.
type acpMCPNotesSnapshot struct {
	HumanNote string              `json:"humanNote"` //nolint:tagliatelle // mirrors the MCP result wire keys; camelCase is the contract
	AgentNote string              `json:"agentNote"` //nolint:tagliatelle // mirrors the MCP result wire keys; camelCase is the contract
	URLs      []schema.SessionURL `json:"urls"`
}

// acpMCPAgentNoteAnswer is the notes_agent_set State map.
type acpMCPAgentNoteAnswer struct {
	AgentNote string `json:"agentNote"` //nolint:tagliatelle // mirrors the MCP result wire key; camelCase is the contract
}

// acpMCPURLRemoveAnswer is the urls_remove State map.
type acpMCPURLRemoveAnswer struct {
	ID string `json:"id"`
}

// answerSurfaceTool serves the implemented surface tools over the worker's
// Store. It reports whether the tool was one of them; the caller answers the
// remaining tools as not implemented. Tool-level refusals are results with
// IsError, never protocol errors.
func (s *acpMCPService) answerSurfaceTool(ctx context.Context, w http.ResponseWriter, tool string, arguments json.RawMessage) bool {
	switch tool {
	case "notes_read":
		writeMCPAnswer(w, s.notesRead())
	case "notes_agent_set":
		writeMCPAnswer(w, s.notesAgentSet(arguments))
	case "urls_add":
		writeMCPAnswer(w, s.urlsAdd(arguments))
	case "urls_remove":
		writeMCPAnswer(w, s.urlsRemove(arguments))
	case "task_list":
		writeMCPAnswer(w, s.taskList(arguments))
	case "memory_read":
		writeMCPAnswer(w, s.memoryRead(ctx, arguments))
	case "memory_search":
		writeMCPAnswer(w, s.memorySearch(ctx, arguments))
	case "memory_write":
		writeMCPAnswer(w, s.memoryWrite(arguments))
	case "memory_edit":
		writeMCPAnswer(w, s.memoryEdit(ctx, arguments))
	case "memory_delete":
		writeMCPAnswer(w, s.memoryDelete(arguments))
	default:
		return false
	}
	return true
}

// applyMeta runs mutate through the Store's atomic seam and reports whether
// the session meta could be read, plus the durable save failure when the
// change could not be persisted. A store that has not opened yet, or a meta
// that cannot be loaded, reports not applied. A mutate that legitimately
// changes nothing performs no write and is not a failure.
func (s *acpMCPService) applyMeta(mutate func(*schema.SessionMeta)) (bool, error) {
	store := s.store.Load()
	if store == nil {
		return false, nil
	}
	applied := false
	err := store.UpdateMeta(func(meta *schema.SessionMeta) {
		mutate(meta)
		applied = true
	})
	return applied, err
}

// errMemoryMetaUnavailable is the tool error a memory call answers before the
// worker's Store has opened the session meta.
var errMemoryMetaUnavailable = errors.New("session metadata is not available")

// errTaskStoreUnavailable is the tool error task_list answers before the
// shared task store exists for this serve root.
var errTaskStoreUnavailable = errors.New("the task list is not available")

// metaUnavailable is the tool error a surface answers before the worker's
// Store has opened the session meta.
func metaUnavailable() reviewmcp.Answer {
	return toolErrorAnswer(errMemoryMetaUnavailable)
}

// metaSnapshot reads this binding's session meta through the Store's atomic
// seam. The identity mutation changes nothing, so no write is performed.
func (s *acpMCPService) metaSnapshot() (schema.SessionMeta, bool) {
	var snapshot schema.SessionMeta
	if applied, _ := s.applyMeta(func(meta *schema.SessionMeta) { snapshot = *meta }); !applied {
		return schema.SessionMeta{}, false
	}
	return snapshot, true
}

// acpHumanNote resolves the canonical human note from the client-mutation
// journal, falling back to session metadata only when no note has been
// journaled yet.
func acpHumanNote(stateDir, sessionID, fallback string) (string, error) {
	note, present, err := agent.ReadCanonicalHumanNote(stateDir, sessionID)
	if err != nil {
		return "", err
	}
	if present {
		return note, nil
	}
	return fallback, nil
}

// notesRead answers the human whiteboard, the agent whiteboard and the URL
// list. The human whiteboard stays read-only here; the hub owns its writes.
func (s *acpMCPService) notesRead() reviewmcp.Answer {
	meta, read := s.metaSnapshot()
	if !read {
		return metaUnavailable()
	}
	humanNote, err := acpHumanNote(s.stateDir, s.sessionID, meta.HumanNote)
	if err != nil {
		return toolErrorAnswer(fmt.Errorf("notes_read: read human note: %w", err))
	}
	urls := make([]schema.SessionURL, len(meta.SessionURLs))
	copy(urls, meta.SessionURLs)
	return toolResultAnswer(acpMCPNotesSnapshot{
		HumanNote: humanNote,
		AgentNote: meta.AgentNote,
		URLs:      urls,
	})
}

// notesAgentSet writes the agent whiteboard only.
func (s *acpMCPService) notesAgentSet(raw json.RawMessage) reviewmcp.Answer {
	var args struct {
		Note *string `json:"note"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return toolErrorAnswer(fmt.Errorf("notes_agent_set: decode arguments: %w", err))
	}
	if args.Note == nil {
		return toolErrorAnswer(errors.New("notes_agent_set: note is required"))
	}
	var stored string
	applied, saveErr := s.applyMeta(func(meta *schema.SessionMeta) {
		stored, _ = agent.ApplyAgentNote(&meta.AgentNote, *args.Note)
	})
	if !applied {
		return metaUnavailable()
	}
	if saveErr != nil {
		return toolErrorAnswer(fmt.Errorf("notes_agent_set: save session meta: %w", saveErr))
	}
	s.publishNotes()
	return toolResultAnswer(acpMCPAgentNoteAnswer{AgentNote: stored})
}

// urlsAdd appends a URL entry, or updates the label of a duplicate canonical
// URL and returns that entry's existing id, addedBy and addedAt.
func (s *acpMCPService) urlsAdd(raw json.RawMessage) reviewmcp.Answer {
	var args struct {
		URL   string `json:"url"`
		Label string `json:"label"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return toolErrorAnswer(fmt.Errorf("urls_add: decode arguments: %w", err))
	}
	var extraRoots []string
	if artifactsDir, err := schema.SessionArtifactsDir(s.stateDir, s.sessionID); err == nil {
		extraRoots = append(extraRoots, artifactsDir)
	}
	var entry schema.SessionURL
	var addErr error
	applied, saveErr := s.applyMeta(func(meta *schema.SessionMeta) {
		entry, addErr = agent.ApplySessionURLAdd(&meta.SessionURLs, args.URL, args.Label, s.cwd, extraRoots, time.Now().UTC().Unix())
	})
	if !applied {
		return metaUnavailable()
	}
	if addErr != nil {
		return toolErrorAnswer(addErr)
	}
	if saveErr != nil {
		return toolErrorAnswer(fmt.Errorf("urls_add: save session meta: %w", saveErr))
	}
	s.publishURLs()
	return toolResultAnswer(entry)
}

// urlsRemove removes the entry with the given id.
func (s *acpMCPService) urlsRemove(raw json.RawMessage) reviewmcp.Answer {
	var args struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return toolErrorAnswer(fmt.Errorf("urls_remove: decode arguments: %w", err))
	}
	removed := false
	applied, saveErr := s.applyMeta(func(meta *schema.SessionMeta) {
		removed = agent.ApplySessionURLRemove(&meta.SessionURLs, args.ID)
	})
	if !applied {
		return metaUnavailable()
	}
	if !removed {
		return toolErrorAnswer(fmt.Errorf("urls/remove: no URL entry with id %q", args.ID))
	}
	if saveErr != nil {
		return toolErrorAnswer(fmt.Errorf("urls_remove: save session meta: %w", saveErr))
	}
	s.publishURLs()
	return toolResultAnswer(acpMCPURLRemoveAnswer{ID: args.ID})
}

// taskList answers the native task_list contract over the session's
// file-backed task store. Each call loads the store fresh, the native lazy
// store semantics, so the durable file is always the source of truth. A bare
// call answers the task list; add and update apply through the shared headless
// mutation and answer the native started/settled snapshot, which carries the
// completed task and the auto-advanced current task inline. Native store
// refusals are tool-level errors.
func (s *acpMCPService) taskList(raw json.RawMessage) reviewmcp.Answer {
	args, err := toolArguments(raw)
	if err != nil {
		return toolErrorAnswer(fmt.Errorf("task_list: %w", err))
	}
	adds, updates, err := agent.DecodeTaskListArgs(args, false)
	if err != nil {
		return toolErrorAnswer(err)
	}
	store := s.tasks
	if store == nil {
		return toolErrorAnswer(errTaskStoreUnavailable)
	}
	if err := store.Load(); err != nil {
		return toolErrorAnswer(err)
	}
	if len(adds) == 0 && len(updates) == 0 {
		tasks, err := store.ViewWithError()
		if err != nil {
			return toolErrorAnswer(err)
		}
		if tasks == nil {
			tasks = []taskpkg.Task{}
		}
		return toolResultAnswer(acpMCPTaskListAnswer[taskpkg.Task]{Tasks: tasks})
	}
	var mutation agent.TaskToolMutation
	var epoch, revision uint64
	err = store.MutateAndPublish(func(publishedEpoch, publishedRevision uint64) error {
		epoch, revision = publishedEpoch, publishedRevision
		var applyErr error
		mutation, applyErr = agent.ApplyTaskToolMutation(store, adds, updates, nil)
		if applyErr != nil {
			return applyErr
		}
		// Publication belongs inside the serializer, so concurrent mutations
		// publish in revision order and the event stream never sees a stale
		// snapshot pass the fence behind a newer one.
		s.publishTaskUpdate(mutation.After, epoch, revision)
		return nil
	})
	if err != nil {
		return toolErrorAnswer(err)
	}
	snapshot := agent.TaskToolStateSnapshot(mutation.After, mutation.Started, mutation.Settled)
	if snapshot == nil {
		snapshot = []agent.TaskToolState{}
	}
	answer := toolResultAnswer(acpMCPTaskListAnswer[agent.TaskToolState]{Tasks: snapshot})
	warning := func(format string, args ...any) {
		answer.Result.Content = append(answer.Result.Content, &mcp.TextContent{Text: fmt.Sprintf(format, args...)})
	}
	if mutation.AutoAdvanceErr != nil {
		warning(
			"Post-commit warning: the task update was committed, but automatically starting the next task failed: %v. Inspect the committed task state before choosing the next update instead of repeating the committed update.",
			mutation.AutoAdvanceErr,
		)
	}
	if s.steer != nil {
		byID := make(map[int]taskpkg.Task, len(mutation.After))
		for _, task := range mutation.After {
			byID[task.ID] = task
		}
		steer := func(label, text, kind string) {
			if err := s.steer(text, kind); err != nil {
				warning("Post-commit warning: the task update was committed, but the %s reminder was not delivered: %v. Inspect the committed task state before choosing the next update.", label, err)
			}
		}
		if mutation.ManualStartedID != 0 {
			steer("current-task", agent.TaskCurrentSteering(byID[mutation.ManualStartedID], true), events.SteeringKindCurrentTask)
		}
		if mutation.AutoAdvanceErr == nil && mutation.AutoAdvancedID != 0 {
			steer("current-task", agent.TaskCurrentSteering(byID[mutation.AutoAdvancedID], true), events.SteeringKindCurrentTask)
		}
		summary := taskpkg.Summarize(mutation.After)
		if mutation.CompletedAny && mutation.ManualStartedID == 0 && summary.Current == nil &&
			len(store.NextEligible()) == 0 && summary.NoActionableTasks() && summary.Total > 0 {
			steer("task-completion", agent.TaskCompletionSteering("", nil, summary.AllDone()), events.SteeringKindTasksDone)
		}
	}
	return answer
}

// acpMCPTaskListAnswer wraps task_list's slice payload in an object so MCP
// structuredContent satisfies the protocol's JSON-object requirement while
// preserving both the task fields and the mutation's started/settled markers.
type acpMCPTaskListAnswer[T any] struct {
	Tasks []T `json:"tasks"`
}

// publishNotes pushes the notes carrier from the durable snapshot. It is called
// only after a successful save, so a refused or failed mutation publishes
// nothing.
func (s *acpMCPService) publishNotes() {
	meta, read := s.metaSnapshot()
	if !read {
		return
	}
	humanNote := meta.HumanNote
	if canonical, err := acpHumanNote(s.stateDir, s.sessionID, meta.HumanNote); err == nil {
		humanNote = canonical
	}
	s.emit(events.New(events.NotesUpdatedData{HumanNote: humanNote, AgentNote: meta.AgentNote}))
}

// publishURLs pushes the URL carrier from the durable snapshot, after a
// successful save.
func (s *acpMCPService) publishURLs() {
	meta, read := s.metaSnapshot()
	if !read {
		return
	}
	urls := make([]events.SessionURLData, 0, len(meta.SessionURLs))
	for _, entry := range meta.SessionURLs {
		urls = append(urls, events.SessionURLData{
			ID:      entry.ID,
			URL:     entry.URL,
			Label:   entry.Label,
			AddedBy: entry.AddedBy,
			AddedAt: entry.AddedAt,
		})
	}
	s.emit(events.New(events.UrlsUpdatedData{URLs: urls}))
}

// publishTaskUpdate pushes the task carrier after the mutation's durable save.
// The cursor names the shared store this surface mutates, so the resumed root's
// event stream accepts the update.
func (s *acpMCPService) publishTaskUpdate(tasks []taskpkg.Task, epoch, revision uint64) {
	summary := taskpkg.Summarize(tasks)
	data := events.TaskUpdatedData{
		Total:                   summary.Total,
		Done:                    summary.Done,
		Cancelled:               summary.Cancelled,
		Remaining:               summary.Remaining,
		TaskStoreOwnerSessionID: s.sessionID,
		TaskPublicationEpoch:    epoch,
		TaskPublicationRevision: revision,
	}
	if summary.Current != nil {
		data.Current = &events.TaskSummaryData{ID: summary.Current.ID, Description: summary.Current.Description}
	}
	s.emit(events.New(data))
}

// toolArguments decodes one tool call's arguments; a bare call or null is empty.
func toolArguments(raw json.RawMessage) (map[string]any, error) {
	args := map[string]any{}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, fmt.Errorf("decode arguments: %w", err)
		}
	}
	return args, nil
}

// memoryStringArg is one string argument, or "" when absent.
func memoryStringArg(args map[string]any, key string) string {
	value, _ := args[key].(string)
	return value
}

// memoryOptionalIntArg is one optional integer argument, or nil when absent.
func memoryOptionalIntArg(args map[string]any, key string) *int {
	value, ok := args[key].(float64)
	if !ok {
		return nil
	}
	n := int(value)
	return &n
}

// memoryEnvironment opens one memory scope's pages under the evener state
// root. The project binding comes from the persisted session meta; the root is
// resolved fresh on every call, so a resumed session under a moved
// XDG_STATE_HOME reads the new root.
func (s *acpMCPService) memoryEnvironment(scope string) (*execenv.LocalExecutionEnvironment, error) {
	meta, read := s.metaSnapshot()
	if !read {
		return nil, errMemoryMetaUnavailable
	}
	relative, err := agent.MemoryScopeBinding(meta.Config.MemoryProjectID, scope)
	if err != nil {
		return nil, err
	}
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		return nil, err
	}
	return execenv.NewConfinedFileEnvironment(root, relative)
}

// memoryRead answers a page's text, or the scope's generated index when the
// page is MEMORY.md. The index is rendered through ListPagesCtx/ProjectIndex
// with no migration, so a hand-written index and every page stay untouched.
// An input the native image/document parsers detect is refused: the MCP read
// is text-only, never base64.
func (s *acpMCPService) memoryRead(ctx context.Context, raw json.RawMessage) reviewmcp.Answer {
	args, err := toolArguments(raw)
	if err != nil {
		return toolErrorAnswer(fmt.Errorf("memory_read: %w", err))
	}
	page, err := agent.MemoryLocalPath(memoryStringArg(args, "file_path"))
	if err != nil {
		return toolErrorAnswer(err)
	}
	scope := strings.TrimSpace(memoryStringArg(args, "scope"))
	env, err := s.memoryEnvironment(scope)
	if err != nil {
		return toolErrorAnswer(err)
	}
	defer env.Cleanup()
	if memorypages.IsIndexPath(filepath.Clean(page)) {
		pages, err := memorypages.ListPagesCtx(ctx, env)
		if err != nil {
			return toolErrorAnswer(err)
		}
		if len(pages) == 0 {
			return memoryResultAnswer(filepath.ToSlash(filepath.Clean(page)), "This scope has no pages yet.")
		}
		body := strings.TrimSuffix(memorypages.RenderIndex(pages), "\n")
		out := execenv.NumberLines(body, memoryOptionalIntArg(args, "offset"), memoryOptionalIntArg(args, "limit"))
		out += agent.MemoryIndexSliceFooter(body, out, scope, "memory_read")
		return memoryResultAnswer(filepath.ToSlash(filepath.Clean(page)), out)
	}
	text, _, _, err := env.ReadFileRichAndBytesCtx(ctx, filepath.Join(env.WorkingDirectory(), page), memoryOptionalIntArg(args, "offset"), memoryOptionalIntArg(args, "limit"))
	if err != nil {
		return toolErrorAnswer(err)
	}
	if agent.MemoryReadIsMedia(page, text) {
		return toolErrorAnswer(errors.New("memory_read is text-only; the native image and document parsers detect media at this page"))
	}
	return memoryResultAnswer(filepath.ToSlash(filepath.Clean(page)), text)
}

// memorySearch searches a scope's pages through the shared memory search,
// which never searches the generated index.
func (s *acpMCPService) memorySearch(ctx context.Context, raw json.RawMessage) reviewmcp.Answer {
	args, err := toolArguments(raw)
	if err != nil {
		return toolErrorAnswer(fmt.Errorf("memory_search: %w", err))
	}
	target := memoryStringArg(args, "path")
	if target == "" {
		target = "."
	}
	page, err := agent.MemoryLocalPath(target)
	if err != nil {
		return toolErrorAnswer(err)
	}
	env, err := s.memoryEnvironment(memoryStringArg(args, "scope"))
	if err != nil {
		return toolErrorAnswer(err)
	}
	defer env.Cleanup()
	forwarded := maps.Clone(args)
	forwarded["path"] = filepath.Join(env.WorkingDirectory(), page)
	out, err := agent.MemorySearch(ctx, env, page, forwarded)
	if err != nil {
		return toolErrorAnswer(err)
	}
	return memoryResultAnswer(target, out)
}

// memoryWrite assembles and stamps one page from the call's when line and
// body, the shared memory_write composition. The generated index is refused.
func (s *acpMCPService) memoryWrite(raw json.RawMessage) reviewmcp.Answer {
	args, err := toolArguments(raw)
	if err != nil {
		return toolErrorAnswer(fmt.Errorf("memory_write: %w", err))
	}
	page, err := agent.MemoryLocalPath(memoryStringArg(args, "file_path"))
	if err != nil {
		return toolErrorAnswer(err)
	}
	file := filepath.Clean(page)
	if memorypages.IsIndexPath(file) {
		return toolErrorAnswer(agent.ErrMemoryIndexGenerated)
	}
	if execenv.PathHasControl(file) {
		return toolErrorAnswer(agent.ErrMemoryPathControlCharacter)
	}
	body, ok := args["body"].(string)
	if !ok {
		return toolErrorAnswer(errors.New("memory_write: body is required"))
	}
	content, err := memorypages.PageFromFields(memoryStringArg(args, "when"), body)
	if err != nil {
		return toolErrorAnswer(err)
	}
	scope := memoryStringArg(args, "scope")
	env, err := s.memoryEnvironment(scope)
	if err != nil {
		return toolErrorAnswer(err)
	}
	defer env.Cleanup()
	listed := memorypages.ListedPagePath(env, filepath.ToSlash(file))
	stamped, notes := agent.StampMemoryPage(listed, []byte(content), time.Now().UTC(), s.sessionID)
	journal, err := s.mcpMemoryAuditAttempt("write", scope, filepath.ToSlash(file))
	if err != nil {
		return toolErrorAnswer(err)
	}
	out, err := env.WriteFile(filepath.Join(env.WorkingDirectory(), file), string(stamped))
	if err != nil {
		s.mcpMemoryAuditResult(journal, "write", filepath.ToSlash(file), "failed")
		return toolErrorAnswer(err)
	}
	s.mcpMemoryAuditResult(journal, "write", filepath.ToSlash(file), "ok")
	return memoryResultAnswer(filepath.ToSlash(file), out+notes)
}

// memoryEdit applies the call's edits through the shared batch editor, with
// the native stamping rule changing the bytes it writes. The generated index
// is refused.
func (s *acpMCPService) memoryEdit(ctx context.Context, raw json.RawMessage) reviewmcp.Answer {
	args, err := toolArguments(raw)
	if err != nil {
		return toolErrorAnswer(fmt.Errorf("memory_edit: %w", err))
	}
	page, err := agent.MemoryLocalPath(memoryStringArg(args, "file_path"))
	if err != nil {
		return toolErrorAnswer(err)
	}
	file := filepath.Clean(page)
	if memorypages.IsIndexPath(file) {
		return toolErrorAnswer(agent.ErrMemoryIndexGenerated)
	}
	if execenv.PathHasControl(file) {
		return toolErrorAnswer(agent.ErrMemoryPathControlCharacter)
	}
	edits, err := agent.DecodeMemoryEdits(args)
	if err != nil {
		return toolErrorAnswer(err)
	}
	scope := memoryStringArg(args, "scope")
	env, err := s.memoryEnvironment(scope)
	if err != nil {
		return toolErrorAnswer(err)
	}
	defer env.Cleanup()
	listed := memorypages.ListedPagePath(env, filepath.ToSlash(file))
	var notes string
	stamp := func(edited []byte) []byte {
		var stamped []byte
		stamped, notes = agent.StampMemoryPage(listed, edited, time.Now().UTC(), s.sessionID)
		return stamped
	}
	journal, err := s.mcpMemoryAuditAttempt("edit", scope, filepath.ToSlash(file))
	if err != nil {
		return toolErrorAnswer(err)
	}
	out, err := env.EditFileBatchWithCtx(ctx, filepath.Join(env.WorkingDirectory(), file), edits, stamp)
	if err != nil {
		s.mcpMemoryAuditResult(journal, "edit", filepath.ToSlash(file), "failed")
		return toolErrorAnswer(err)
	}
	s.mcpMemoryAuditResult(journal, "edit", filepath.ToSlash(file), "ok")
	return memoryResultAnswer(filepath.ToSlash(file), out+notes)
}

// memoryDelete removes one page, pruning directories left empty. A missing
// page is a no-op success, the native rule; the generated index is refused.
func (s *acpMCPService) memoryDelete(raw json.RawMessage) reviewmcp.Answer {
	args, err := toolArguments(raw)
	if err != nil {
		return toolErrorAnswer(fmt.Errorf("memory_delete: %w", err))
	}
	page, err := agent.MemoryLocalPath(memoryStringArg(args, "file_path"))
	if err != nil {
		return toolErrorAnswer(err)
	}
	file := filepath.Clean(page)
	if memorypages.IsIndexPath(file) {
		return toolErrorAnswer(agent.ErrMemoryIndexGenerated)
	}
	scope := memoryStringArg(args, "scope")
	env, err := s.memoryEnvironment(scope)
	if err != nil {
		return toolErrorAnswer(err)
	}
	defer env.Cleanup()
	abs := filepath.Join(env.WorkingDirectory(), file)
	existed := env.FileExists(abs)
	journal, err := s.mcpMemoryAuditAttempt("delete", scope, filepath.ToSlash(file))
	if err != nil {
		return toolErrorAnswer(err)
	}
	if err := env.RemoveConfinedFile(abs); err != nil {
		s.mcpMemoryAuditResult(journal, "delete", filepath.ToSlash(file), "failed")
		return toolErrorAnswer(err)
	}
	if existed {
		agent.PruneEmptyMemoryDirectories(env, abs)
	}
	s.mcpMemoryAuditResult(journal, "delete", filepath.ToSlash(file), "ok")
	return memoryResultAnswer(filepath.ToSlash(file), "Removed or already absent: "+file)
}

// memoryState is the object State a memory tool result carries. The native
// memory tools answer text, not a State map, so the fields are the native
// names that text is built from: the page the result names (the audit journal's
// path key) and the output line itself (tool.TextResult.Output).
type memoryState struct {
	Path   string `json:"path"`
	Output string `json:"output"`
}

// memoryResultAnswer serves one memory tool result: an object state, and the
// output line as raw content text so a client rendering content sees the page
// or summary itself rather than its JSON-quoted form.
func memoryResultAnswer(path, output string) reviewmcp.Answer {
	return reviewmcp.Answer{Result: &mcp.CallToolResult{
		StructuredContent: memoryState{Path: path, Output: output},
		Content:           []mcp.Content{&mcp.TextContent{Text: output}},
	}}
}

// toolResultAnswer wraps one tool's State as the MCP result the surface
// serves: structuredContent mirrors the native State map, and the same value
// is rendered as text for clients that show content.
func toolResultAnswer(state any) reviewmcp.Answer {
	result := &mcp.CallToolResult{StructuredContent: state}
	if encoded, err := json.Marshal(state); err == nil {
		result.Content = []mcp.Content{&mcp.TextContent{Text: string(encoded)}}
	}
	return reviewmcp.Answer{Result: result}
}

// toolErrorAnswer reports a refusal the tool itself produced. It is a result
// with IsError, so the client sees the tool failed instead of a protocol error.
func toolErrorAnswer(err error) reviewmcp.Answer {
	return reviewmcp.Answer{Result: &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
	}}
}

// The delegate read contract: one page is at most 32 KiB on a UTF-8 rune
// boundary, and the manifest lists every child newest first.
const (
	delegateReadPageBytes = 32 << 10
	// delegateReadWaitMSMax bounds a read's wait: a longer request answers at
	// the ceiling rather than holding the call open.
	delegateReadWaitMSMax = 5000

	delegateStartNameBytes  = 200
	delegateStartBriefBytes = 16 << 10
	delegateStartIDBytes    = 128
)

// delegateErrorEnvelope is a delegation tool's typed refusal body.
type delegateErrorEnvelope struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// delegateErrorAnswer serves one typed tool error: IsError with the
// {code,message} envelope as text and no structured content.
func delegateErrorAnswer(code, message string) reviewmcp.Answer {
	body, _ := json.Marshal(delegateErrorEnvelope{Code: code, Message: message})
	return reviewmcp.Answer{Result: &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: string(body)}},
	}}
}

// delegateRefusalAnswer maps a controller error onto the tool envelope. A
// controller refusal carries its own code; anything else is unavailable.
func delegateRefusalAnswer(err error) reviewmcp.Answer {
	if refusal, ok := errors.AsType[*acpdelegate.RefusalError](err); ok {
		return delegateErrorAnswer(refusal.Code, refusal.Message)
	}
	return delegateErrorAnswer("unavailable", err.Error())
}

// decodeDelegateArgs loads the bound delegate controller and decodes raw
// arguments into dst, writing the protocol or invalid_arguments refusal and
// returning false when either fails.
func (s *acpMCPService) decodeDelegateArgs(w http.ResponseWriter, raw json.RawMessage, dst any) (*acpdelegate.Controller, bool) {
	controller := s.delegates.Load()
	if controller == nil {
		writeMCPRefusal(w, acpMCPBindingRefusalCode)
		return nil, false
	}
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		writeMCPAnswer(w, delegateErrorAnswer("invalid_arguments", err.Error()))
		return nil, false
	}
	return controller, true
}

func (s *acpMCPService) activeParentTurn() string {
	if s.activeTurn == nil {
		return ""
	}
	return s.activeTurn()
}

// answerDelegateStart admits and journals one delegated start. The child
// spawns after its creation batch is durable; the receipt is the answer.
func (s *acpMCPService) answerDelegateStart(ctx context.Context, w http.ResponseWriter, raw json.RawMessage, parentTurnID string) {
	var args struct {
		Harness   string `json:"harness"`
		Name      string `json:"name"`
		Brief     string `json:"brief"`
		RequestID string `json:"request_id"` //nolint:tagliatelle // the tool's wire field is snake_case
	}
	controller, ok := s.decodeDelegateArgs(w, raw, &args)
	if !ok {
		return
	}
	switch {
	case args.Harness == "":
		writeMCPAnswer(w, delegateErrorAnswer("invalid_arguments", "delegate_start needs a harness id"))
		return
	case len(args.Name) > delegateStartNameBytes || strings.ContainsFunc(args.Name, unicode.IsControl):
		writeMCPAnswer(w, delegateErrorAnswer("invalid_arguments",
			"delegate_start needs a name of at most 200 bytes with no control characters"))
		return
	case args.Brief == "" || len(args.Brief) > delegateStartBriefBytes:
		writeMCPAnswer(w, delegateErrorAnswer("invalid_arguments", "delegate_start needs a brief of 1-16384 bytes"))
		return
	case args.RequestID == "" || len(args.RequestID) > delegateStartIDBytes:
		writeMCPAnswer(w, delegateErrorAnswer("invalid_arguments", "delegate_start needs a request_id of 1-128 bytes"))
		return
	}
	receipt, err := controller.Start(ctx, acpdelegate.StartRequest{
		Harness:      args.Harness,
		Name:         args.Name,
		Brief:        args.Brief,
		RequestID:    args.RequestID,
		ParentTurnID: parentTurnID,
	})
	if err != nil {
		writeMCPAnswer(w, delegateRefusalAnswer(err))
		return
	}
	writeMCPAnswer(w, toolResultAnswer(receipt))
}

// answerDelegateSend admits and journals one follow-up to a resident or
// resumable child. The receipt is the answer; the run settles in the journal.
func (s *acpMCPService) answerDelegateSend(ctx context.Context, w http.ResponseWriter, raw json.RawMessage, parentTurnID string) {
	var args struct {
		ChildID   string `json:"child_id"`  //nolint:tagliatelle // the tool's wire field is snake_case
		AfterRun  string `json:"after_run"` //nolint:tagliatelle // the tool's wire field is snake_case
		Brief     string `json:"brief"`
		RequestID string `json:"request_id"` //nolint:tagliatelle // the tool's wire field is snake_case
	}
	controller, ok := s.decodeDelegateArgs(w, raw, &args)
	if !ok {
		return
	}
	switch {
	case args.ChildID == "" || len(args.ChildID) > delegateStartIDBytes:
		writeMCPAnswer(w, delegateErrorAnswer("invalid_arguments", "delegate_send needs a child_id of 1-128 bytes"))
		return
	case args.AfterRun == "" || len(args.AfterRun) > delegateStartIDBytes:
		writeMCPAnswer(w, delegateErrorAnswer("invalid_arguments", "delegate_send needs an after_run of 1-128 bytes"))
		return
	case args.Brief == "" || len(args.Brief) > delegateStartBriefBytes:
		writeMCPAnswer(w, delegateErrorAnswer("invalid_arguments", "delegate_send needs a brief of 1-16384 bytes"))
		return
	case args.RequestID == "" || len(args.RequestID) > delegateStartIDBytes:
		writeMCPAnswer(w, delegateErrorAnswer("invalid_arguments", "delegate_send needs a request_id of 1-128 bytes"))
		return
	}
	receipt, err := controller.Send(ctx, acpdelegate.SendRequest{
		ChildID:      args.ChildID,
		AfterRun:     args.AfterRun,
		Brief:        args.Brief,
		RequestID:    args.RequestID,
		ParentTurnID: parentTurnID,
	})
	if err != nil {
		writeMCPAnswer(w, delegateRefusalAnswer(err))
		return
	}
	writeMCPAnswer(w, toolResultAnswer(receipt))
}

// answerDelegateStop ends one child's open generation at the parent's request.
// The answer names the run and the phase it entered; the settlement is durable
// in the journal, so a retried request id replays instead of committing twice.
func (s *acpMCPService) answerDelegateStop(ctx context.Context, w http.ResponseWriter, raw json.RawMessage) {
	var args struct {
		ChildID   string `json:"child_id"`   //nolint:tagliatelle // the tool's wire field is snake_case
		AfterRun  string `json:"after_run"`  //nolint:tagliatelle // the tool's wire field is snake_case
		RequestID string `json:"request_id"` //nolint:tagliatelle // the tool's wire field is snake_case
	}
	controller, ok := s.decodeDelegateArgs(w, raw, &args)
	if !ok {
		return
	}
	switch {
	case args.ChildID == "" || len(args.ChildID) > delegateStartIDBytes:
		writeMCPAnswer(w, delegateErrorAnswer("invalid_arguments", "delegate_stop needs a child_id of 1-128 bytes"))
		return
	case args.AfterRun == "" || len(args.AfterRun) > delegateStartIDBytes:
		writeMCPAnswer(w, delegateErrorAnswer("invalid_arguments", "delegate_stop needs an after_run of 1-128 bytes"))
		return
	case args.RequestID == "" || len(args.RequestID) > delegateStartIDBytes:
		writeMCPAnswer(w, delegateErrorAnswer("invalid_arguments", "delegate_stop needs a request_id of 1-128 bytes"))
		return
	}
	answer, err := controller.StopRun(ctx, acpdelegate.StopRequest{
		ChildID:   args.ChildID,
		AfterRun:  args.AfterRun,
		RequestID: args.RequestID,
	})
	if err != nil {
		writeMCPAnswer(w, delegateRefusalAnswer(err))
		return
	}
	writeMCPAnswer(w, toolResultAnswer(answer))
}

// delegateReadAnswer is one run's paged report.
type delegateReadAnswer struct {
	ChildID    string `json:"child_id"`
	Run        string `json:"run"`
	Generation uint64 `json:"generation"`
	Harness    string `json:"harness"`
	Name       string `json:"name"`
	ThreadRef  string `json:"thread_ref"` //nolint:tagliatelle // the tool's wire field is snake_case
	Phase      string `json:"phase"`
	Resumable  bool   `json:"resumable"`
	Outcome    string `json:"outcome,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Text       string `json:"text,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
	NextCursor string `json:"next_cursor,omitempty"` //nolint:tagliatelle // the tool's wire field is snake_case
}

// delegateManifestRow is one child's latest run in the manifest.
type delegateManifestRow struct {
	ChildID    string `json:"child_id"`
	LatestRun  string `json:"latest_run"` //nolint:tagliatelle // the tool's wire field is snake_case
	Generation uint64 `json:"generation"`
	Harness    string `json:"harness"`
	Name       string `json:"name"`
	ThreadRef  string `json:"thread_ref"` //nolint:tagliatelle // the tool's wire field is snake_case
	Phase      string `json:"phase"`
	Resumable  bool   `json:"resumable"`
	Outcome    string `json:"outcome"`
	Reason     string `json:"reason"`
}

// delegateManifestAnswer is the answer with no run.
type delegateManifestAnswer struct {
	Children  []delegateManifestRow `json:"children"`
	Truncated bool                  `json:"truncated"`
}

// delegateCursor is the opaque page position a read answers.
type delegateCursor struct {
	Run    string `json:"run"`
	Offset int    `json:"offset"`
}

// answerDelegateRead serves one run's report or the child manifest. A run
// read waits up to its wait_ms, then pages its captured text.
func (s *acpMCPService) answerDelegateRead(ctx context.Context, w http.ResponseWriter, raw json.RawMessage) {
	var args struct {
		Run    string `json:"run"`
		WaitMS int    `json:"wait_ms"` //nolint:tagliatelle // the tool's wire field is snake_case
		Cursor string `json:"cursor"`
	}
	controller, ok := s.decodeDelegateArgs(w, raw, &args)
	if !ok {
		return
	}
	if args.Run == "" {
		if args.Cursor != "" {
			writeMCPAnswer(w, delegateErrorAnswer("invalid_cursor", "a cursor needs the run it was minted for"))
			return
		}
		writeMCPAnswer(w, toolResultAnswer(s.delegateManifest(controller)))
		return
	}
	// A cursor is validated before the run is looked up: a malformed page
	// position is the caller's defect whether or not the run exists.
	offset := 0
	if args.Cursor != "" {
		next, err := decodeDelegateCursor(args.Cursor, args.Run)
		if err != nil {
			writeMCPAnswer(w, delegateErrorAnswer("invalid_cursor", err.Error()))
			return
		}
		offset = next
	}
	wait := time.Duration(min(max(args.WaitMS, 0), delegateReadWaitMSMax)) * time.Millisecond
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	report, known := controller.Read(waitCtx, args.Run)
	if !known {
		writeMCPAnswer(w, delegateErrorAnswer("unknown_run", fmt.Sprintf("no run %q in this delegate journal", args.Run)))
		return
	}
	if offset > len(report.Text) {
		writeMCPAnswer(w, delegateErrorAnswer("invalid_cursor", "cursor points past the report's end"))
		return
	}
	chunk := acpTextPrefix(report.Text[offset:], delegateReadPageBytes)
	end := offset + len(chunk)
	answer := delegateReadAnswer{
		ChildID: report.ChildID, Run: report.Run, Generation: report.Generation,
		Harness: report.Harness, Name: report.Name, ThreadRef: report.ThreadRef,
		Phase: report.Phase, Resumable: report.Resumable,
		Outcome: report.Outcome, Reason: report.Reason,
		Text: chunk, Truncated: report.Truncated,
	}
	if end < len(report.Text) {
		answer.NextCursor = encodeDelegateCursor(report.Run, end)
	}
	writeMCPAnswer(w, toolResultAnswer(answer))
}

// delegateManifest lists each child's latest run newest first. A parent admits
// at most four children, so the answer is never truncated.
func (s *acpMCPService) delegateManifest(controller *acpdelegate.Controller) delegateManifestAnswer {
	reports := controller.Children()
	rows := make([]delegateManifestRow, 0, len(reports))
	for _, report := range reports {
		rows = append(rows, delegateManifestRow{
			ChildID: report.ChildID, LatestRun: report.Run, Generation: report.Generation,
			Harness: report.Harness, Name: report.Name, ThreadRef: report.ThreadRef,
			Phase: report.Phase, Resumable: report.Resumable,
			Outcome: report.Outcome, Reason: report.Reason,
		})
	}
	return delegateManifestAnswer{Children: rows, Truncated: false}
}

// encodeDelegateCursor seals one page position under the run it belongs to, so
// a cursor minted for one run never reads another.
func encodeDelegateCursor(run string, offset int) string {
	encoded, _ := json.Marshal(delegateCursor{Run: run, Offset: offset})
	return base64.RawURLEncoding.EncodeToString(encoded)
}

// decodeDelegateCursor opens a cursor for one run; a malformed cursor or one
// minted for another run is refused.
func decodeDelegateCursor(cursor, run string) (int, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, errors.New("the cursor is not a delegate read cursor")
	}
	var decoded delegateCursor
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return 0, errors.New("the cursor is not a delegate read cursor")
	}
	if decoded.Run != run {
		return 0, errors.New("the cursor belongs to a different run")
	}
	if decoded.Offset < 0 {
		return 0, errors.New("the cursor is not a delegate read cursor")
	}
	return decoded.Offset, nil
}

// Close ends the service, which removes its private socket directory, and
// cancels and drains any in-flight tool executions; it is safe to call more
// than once.
func (s *acpMCPService) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		s.inflightMu.Lock()
		s.closed = true
		s.inflightMu.Unlock()
		if s.cancel != nil {
			s.cancel()
		}
		_ = s.server.Close()
		<-s.finished
		s.inflight.Wait()
	})
}
