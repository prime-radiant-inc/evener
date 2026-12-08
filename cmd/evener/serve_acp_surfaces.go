package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/internal/acpbridge"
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

// taskListArgumentsMutate reports whether a task_list call carries a non-empty
// add or update array. A bare call and empty arrays are views. A present
// wrong-typed add/update is still an attempted mutation and is gated.
func taskListArgumentsMutate(raw json.RawMessage) bool {
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	var args struct {
		Add    json.RawMessage `json:"add"`
		Update json.RawMessage `json:"update"`
	}
	if json.Unmarshal(raw, &args) != nil {
		return false
	}
	for _, field := range []json.RawMessage{args.Add, args.Update} {
		if len(field) == 0 || string(field) == "null" {
			continue
		}
		var entries []json.RawMessage
		if json.Unmarshal(field, &entries) != nil {
			return true
		}
		if len(entries) > 0 {
			return true
		}
	}
	return false
}

// acpMCPTools is the surface's schema table. The shapes are intentionally
// minimal in this cycle: the implementing tasks own their argument schemas.
func acpMCPTools() []reviewmcp.Tool {
	tools := make([]reviewmcp.Tool, 0, len(acpMCPToolNames))
	for _, name := range acpMCPToolNames {
		tools = append(tools, reviewmcp.Tool{
			Name:        name,
			Description: "Evener MCP surface.",
			InputSchema: map[string]any{"type": "object"},
		})
	}
	return tools
}

// runACPMCPHelper is the hidden stdio entry the descriptor's helper argument
// names. It serves the evener surface over this process's stdin/stdout and
// relays every tool call to the worker that issued the binding.
func runACPMCPHelper(_ []string, stdin io.Reader, stdout, _ io.Writer) error {
	return reviewmcp.ServeStdio(context.Background(), stdin, stdout, acpMCPTools(), acpMCPCall)
}

// acpMCPCall relays one call and serves the worker's answer: a tool result
// when the worker ran the tool, or the stable protocol error code when the
// call was refused admission. Without a descriptor binding the helper has
// nothing to relay, which is itself the binding refusal.
func acpMCPCall(ctx context.Context, tool string, arguments json.RawMessage) (*mcp.CallToolResult, error) {
	relay, bound := reviewmcp.RelayFromEnv()
	if !bound {
		return nil, &jsonrpc.Error{Code: acpMCPBindingRefusalCode, Message: "the evener MCP surface has no binding"}
	}
	answer, err := relay.Call(ctx, tool, arguments)
	if err != nil {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "the issuing worker did not answer the tool call"}
	}
	if answer.Result != nil {
		return answer.Result, nil
	}
	return nil, &jsonrpc.Error{Code: answer.Code, Message: answer.Message}
}

// acpMCPService is the worker's private Unix service: the only place a
// helper's call is admitted, and only with this binding's grant. The grant is
// minted for this live binding, kept in memory, and never persisted or logged.
type acpMCPService struct {
	dir       string
	addr      string
	grant     string
	server    *http.Server
	finished  chan struct{}
	committed atomic.Bool
	// surfaceRevoked reports that this root was started opted in but its
	// current harness policy no longer opts in. Every surface tool is then
	// refused as no admitted binding, while the binding itself stays open for
	// seams that are not part of this surface.
	surfaceRevoked bool
	// promptLive reports whether the issuing worker currently has a prompt in
	// flight. It is read per call, never captured at session start.
	promptLive func() bool
	// store names the worker Store that owns this session's indexed metadata.
	// It is set once the store opens; a call that arrives earlier finds none.
	store atomic.Pointer[acpbridge.Store]
	// cwd is the session working directory bare URL paths resolve against.
	cwd string
	// stateDir and sessionID name the worker's session, so task_list reads the
	// same file-backed task store the native session uses.
	stateDir  string
	sessionID string
}

// startACPMCPService opens the private listener through the serve deps' own
// seam, so the service shares the worker's lifecycle. A failed setup admits
// nothing.
func startACPMCPService(ctx context.Context, listen func(context.Context, string, string) (net.Listener, error), surfaceRevoked bool, promptLive func() bool, cwd, stateDir, sessionID string) (*acpMCPService, error) {
	// A Unix socket address is length-bounded, so the service's directory must
	// be short: the ambient temp dir can be far longer than the limit.
	dir, err := os.MkdirTemp("/tmp", "evr-")
	if err != nil {
		return nil, err
	}
	listener, err := listen(ctx, "unix", filepath.Join(dir, "m"))
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	s := &acpMCPService{dir: dir, addr: listener.Addr().String(), grant: rand.Text(), finished: make(chan struct{}), surfaceRevoked: surfaceRevoked, promptLive: promptLive, cwd: cwd, stateDir: stateDir, sessionID: sessionID}
	s.server = &http.Server{Handler: http.HandlerFunc(s.answer)}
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

// answer admits one grant-checked call and answers with the served tool result
// or the refusal its state requires. Anything else — wrong grant, wrong shape —
// is refused.
func (s *acpMCPService) answer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "refused", http.StatusForbidden)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get(reviewmcp.GrantHeader)), []byte(s.grant)) != 1 {
		// A grant this binding does not admit is a binding refusal. Answering
		// it in band lets the helper put the stable code on the wire; only an
		// unreachable worker stays a transport error.
		writeMCPRefusal(w, acpMCPBindingRefusalCode)
		return
	}
	var call struct {
		Tool      string          `json:"tool"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&call); err != nil {
		http.Error(w, "refused", http.StatusBadRequest)
		return
	}
	// A revoked surface policy refuses the surface tools specifically; the
	// binding stays open for seams that are not part of this surface.
	// Otherwise a mutating surface tool needs a live prompt to belong to, and
	// everything left is not implemented in this cycle.
	switch {
	case s.surfaceRevoked && acpMCPSurfaceTool(call.Tool):
		writeMCPRefusal(w, acpMCPBindingRefusalCode)
	case !s.committed.Load():
		writeMCPRefusal(w, acpMCPBindingRefusalCode)
	case s.promptLive != nil && acpMCPCallMutates(call.Tool, call.Arguments) && !s.promptLive():
		writeMCPRefusal(w, acpMCPLivePromptRefusalCode)
	default:
		if !s.answerSurfaceTool(w, call.Tool, call.Arguments) {
			writeMCPRefusal(w, acpMCPNotImplementedRefusalCode)
		}
	}
}

// writeMCPRefusal answers one admission refusal as a JSON-RPC error code.
func writeMCPRefusal(w http.ResponseWriter, code int64) {
	writeMCPAnswer(w, reviewmcp.Answer{Code: code})
}

func writeMCPAnswer(w http.ResponseWriter, answer reviewmcp.Answer) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}

// acpMCPNotesSnapshot is the notes_read State map: both whiteboards and the
// full URL list with entry ids.
type acpMCPNotesSnapshot struct {
	HumanNote string              `json:"humanNote"`
	AgentNote string              `json:"agentNote"`
	URLs      []schema.SessionURL `json:"urls"`
}

// acpMCPAgentNoteAnswer is the notes_agent_set State map.
type acpMCPAgentNoteAnswer struct {
	AgentNote string `json:"agentNote"`
}

// acpMCPURLRemoveAnswer is the urls_remove State map.
type acpMCPURLRemoveAnswer struct {
	ID string `json:"id"`
}

// answerSurfaceTool serves the implemented surface tools over the worker's
// Store. It reports whether the tool was one of them; the caller answers the
// remaining tools as not implemented. Tool-level refusals are results with
// IsError, never protocol errors.
func (s *acpMCPService) answerSurfaceTool(w http.ResponseWriter, tool string, arguments json.RawMessage) bool {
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

// metaUnavailable is the tool error a surface answers before the worker's
// Store has opened the session meta.
func metaUnavailable() reviewmcp.Answer {
	return toolErrorAnswer(errors.New("session metadata is not available"))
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

// notesRead answers the human whiteboard, the agent whiteboard and the URL
// list. The human whiteboard stays read-only here; the hub owns its writes.
func (s *acpMCPService) notesRead() reviewmcp.Answer {
	meta, read := s.metaSnapshot()
	if !read {
		return metaUnavailable()
	}
	urls := make([]schema.SessionURL, len(meta.SessionURLs))
	copy(urls, meta.SessionURLs)
	return toolResultAnswer(acpMCPNotesSnapshot{
		HumanNote: meta.HumanNote,
		AgentNote: meta.AgentNote,
		URLs:      urls,
	})
}

// notesAgentSet writes the agent whiteboard only.
func (s *acpMCPService) notesAgentSet(raw json.RawMessage) reviewmcp.Answer {
	var args struct {
		Note string `json:"note"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return toolErrorAnswer(fmt.Errorf("notes_agent_set: decode arguments: %w", err))
	}
	var stored string
	applied, saveErr := s.applyMeta(func(meta *schema.SessionMeta) {
		stored, _ = agent.ApplyAgentNote(&meta.AgentNote, args.Note)
	})
	if !applied {
		return metaUnavailable()
	}
	if saveErr != nil {
		return toolErrorAnswer(fmt.Errorf("notes_agent_set: save session meta: %w", saveErr))
	}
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
	var entry schema.SessionURL
	var addErr error
	applied, saveErr := s.applyMeta(func(meta *schema.SessionMeta) {
		entry, addErr = agent.ApplySessionURLAdd(&meta.SessionURLs, args.URL, args.Label, s.cwd, time.Now().UTC().Unix())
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
	args := map[string]any{}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &args); err != nil {
			return toolErrorAnswer(fmt.Errorf("task_list: decode arguments: %w", err))
		}
	}
	adds, updates, err := agent.DecodeTaskListArgs(args, false)
	if err != nil {
		return toolErrorAnswer(err)
	}
	store := taskpkg.NewTaskStore(s.stateDir, s.sessionID)
	if err := store.Load(); err != nil {
		return toolErrorAnswer(err)
	}
	if len(adds) == 0 && len(updates) == 0 {
		tasks, err := store.ViewWithError()
		if err != nil {
			return toolErrorAnswer(err)
		}
		return toolResultAnswer(tasks)
	}
	mutation, err := agent.ApplyTaskToolMutation(store, adds, updates, nil)
	if err != nil {
		return toolErrorAnswer(err)
	}
	return toolResultAnswer(agent.TaskToolStateSnapshot(mutation.After, mutation.Started, mutation.Settled))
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

// Close ends the service and its private address; a helper that outlives the
// worker then has nothing to relay to.
func (s *acpMCPService) Close() {
	if s == nil {
		return
	}
	_ = s.server.Close()
	<-s.finished
	_ = os.RemoveAll(s.dir)
}
