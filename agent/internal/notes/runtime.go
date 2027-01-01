package notes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/locktrace"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// Host supplies Session-owned locking, client-mutation store access, metadata
// persistence, URL root discovery, event emission, and history appends without
// coupling package notes to package agent.
//
// Lock order: Runtime.mu > Host.LockMetaSave > Host.Lock (Session.mu).
// Emit, ReflectAndWakeSteering, and AppendNotesContextTurn are called with
// Host.Lock and Host.LockMetaSave released (Runtime.mu may remain held).
type Host interface {
	Lock()
	Unlock()
	LockMetaSave()
	UnlockMetaSave()
	SessionID() string
	EnsureClientMutations() (*mutationstore.Store, error)
	CommittedHumanNote() string
	NormalizeMutationError(clientMutationID string, err error) error
	ApplyHumanNoteCommit(snapshot *mutationstore.Snapshot, record *mutationstore.Record, stored string, changed bool) appwire.MutationProjectionState
	ReflectAndWakeSteering()
	PersistMeta() error
	PersistMetaLocked() error
	URLAddRootsLocked() (cwd string, extraRoots []string, nowUnix int64)
	Emit(data events.EventData)
	AppendNotesContextTurn(modelBody, rawBody llm.Message)
}

// Runtime owns a session's shared-notes store and the serialization mutex that
// orders every published mutation, projection, and event emission. The zero
// value is ready to use.
//
// Lock discipline:
//   - mu serializes each shared-notes mutation through metadata save, commit,
//     projection recording, and event emission. Order:
//     mu > Host.LockMetaSave > Host.Lock (Session.mu), and mu > jobManager.mu
//     (reached via Emit).
//   - state's staged fields and projection record are guarded by Host.Lock.
//   - state's committed cut is published while holding mu and read atomically
//     without any lock.
type Runtime struct {
	mu    locktrace.Mutex
	state State
}

// Lock acquires the shared-notes serialization mutex.
func (r *Runtime) Lock() { r.mu.Lock() }

// Unlock releases the shared-notes serialization mutex.
func (r *Runtime) Unlock() { r.mu.Unlock() }

// HoldLock acquires the shared-notes serialization mutex and returns its unlock func.
func (r *Runtime) HoldLock() func() {
	r.mu.Lock()
	return r.mu.Unlock
}

// LockIdentity returns the locktrace identity of the serialization mutex.
func (r *Runtime) LockIdentity() *locktrace.Identity { return &r.mu.Identity }

// NameLock binds the serialization mutex to tracer under name.
func (r *Runtime) NameLock(name string, tracer *locktrace.Tracer) { r.mu.Name(name, tracer) }

// Restore seeds the live store and projection memory from persisted values.
// The caller follows with SeedCommitted to publish the initial cut.
func (r *Runtime) Restore(agent string, urls []schema.SessionURL, block string, projected bool) {
	r.state.Restore(agent, urls, block, projected)
}

// SeedCommitted installs the first published cut during session construction:
// the restored (or empty) staged store plus the mutation store's committed
// human note. It runs before the session serves any reader, so it needs no
// publisher lock.
func (r *Runtime) SeedCommitted(h Host) {
	human := h.CommittedHumanNote()
	r.commitLocked(h, &human)
}

// commitLocked commits the staged store as the committed cut. Callers hold
// r.mu and call it only at a durability point: after a notes mutator's
// metadata save returned nil, or at construction. The failure paths (a
// rolled-back mutation, a rolled-back URL removal) never commit, so a value a
// reader observed is never retracted.
func (r *Runtime) commitLocked(h Host, humanOverride *string) {
	h.Lock()
	cut := r.state.Staged()
	h.Unlock()
	r.state.Commit(cut, humanOverride)
}

// LiveSnapshot reads the notes store as staged: the agent note, URL list, and
// ever-projected flag, plus the mutation store's committed human note. The
// metadata write uses it, because that write is the durability point for a
// mutation whose value is still staged; readers take ProjectionSnapshot.
func (r *Runtime) LiveSnapshot(h Host) (human, agent string, urls []schema.SessionURL, everProjected bool) {
	h.Lock()
	cut := r.state.Staged()
	h.Unlock()
	human = h.CommittedHumanNote()
	_, agent, urls, everProjected = cut.Values()
	return human, agent, urls, everProjected
}

// ProjectionSnapshot returns one committed notes cut: the human note, agent
// note, URL list, and ever-projected flag all come from a single atomic load of
// the published cut, so a concurrent mutation cannot mix pre- and post-mutation
// values and a mutation still inside its metadata save is invisible until that
// save lands. The staged fallback covers a session built without NewSession or
// RestoreSessionFromMetaWithConfig.
func (r *Runtime) ProjectionSnapshot(h Host) (human, agent string, urls []schema.SessionURL, everProjected bool) {
	if cut, ok := r.state.Snapshot(); ok {
		return cut.Values()
	}
	return r.LiveSnapshot(h)
}

// SnapshotNotes reads the committed human and agent notes.
func (r *Runtime) SnapshotNotes(h Host) (human, agentNote string) {
	human, agentNote, _ = r.SnapshotAll(h)
	return human, agentNote
}

// SnapshotAll reads the committed human note, agent note, and URL list as one cut.
func (r *Runtime) SnapshotAll(h Host) (human, agent string, urls []schema.SessionURL) {
	human, agent, urls, _ = r.ProjectionSnapshot(h)
	return human, agent, urls
}

// StagedURLs copies the live URL list under Host.Lock.
func (r *Runtime) StagedURLs(h Host) []schema.SessionURL {
	h.Lock()
	defer h.Unlock()
	return r.state.StagedURLs()
}

// RestoreURLs replaces the live URL list under Host.Lock.
func (r *Runtime) RestoreURLs(h Host, urls []schema.SessionURL) {
	h.Lock()
	defer h.Unlock()
	r.state.RestoreURLs(urls)
}

// StageAgentNote writes the live store without publishing it. Callers hold r.mu
// and commit only after persistence succeeds.
func (r *Runtime) StageAgentNote(h Host, note string) (stored string, changed bool) {
	h.Lock()
	defer h.Unlock()
	return r.state.StageAgentNote(note)
}

// StageURLAdd writes the URL entry to the live store without publishing it.
func (r *Runtime) StageURLAdd(h Host, rawURL, label string) (schema.SessionURL, error) {
	h.Lock()
	defer h.Unlock()
	cwd, extraRoots, nowUnix := h.URLAddRootsLocked()
	return r.state.StageURLAdd(rawURL, label, cwd, extraRoots, nowUnix)
}

// StageURLRemove removes the entry from the live store without publishing it.
func (r *Runtime) StageURLRemove(h Host, id string) bool {
	h.Lock()
	defer h.Unlock()
	return r.state.StageURLRemove(id)
}

// StagedAgentNote reads the live staged agent note under Host.Lock.
func (r *Runtime) StagedAgentNote(h Host) string {
	h.Lock()
	defer h.Unlock()
	_, agent, _, _ := r.state.Staged().Values()
	return agent
}

// PublishStandaloneCommit publishes the live store after a direct-commit write.
// Serialized mutators hold r.mu until their save has published, so taking r.mu
// here never publishes a staged value from another mutator.
func (r *Runtime) PublishStandaloneCommit(h Host) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commitLocked(h, nil)
}

// AddURL validates rawURL and label, canonicalizes the URL, appends it to the
// live store, and publishes the resulting committed cut directly.
func (r *Runtime) AddURL(h Host, rawURL, label string) (schema.SessionURL, error) {
	entry, err := r.StageURLAdd(h, rawURL, label)
	if err != nil {
		return schema.SessionURL{}, err
	}
	r.PublishStandaloneCommit(h)
	return entry, nil
}

// RemoveURL removes the entry with id from the live store and publishes the
// resulting committed cut directly when one was found.
func (r *Runtime) RemoveURL(h Host, id string) bool {
	removed := r.StageURLRemove(h, id)
	if removed {
		r.PublishStandaloneCommit(h)
	}
	return removed
}

// SetAgentNote stores the agent note and publishes the resulting committed cut
// directly without a metadata save.
func (r *Runtime) SetAgentNote(h Host, note string) (stored string, changed bool) {
	stored, changed = r.StageAgentNote(h, note)
	r.PublishStandaloneCommit(h)
	return stored, changed
}

// ContextBlock renders the current notes plus URL list for agent context injection.
func (r *Runtime) ContextBlock(h Host) string {
	return ContextBlock(r.ProjectionSnapshot(h))
}

// ContextBlockForModel renders the model-facing escaped copy of ContextBlock.
func (r *Runtime) ContextBlockForModel(h Host) string {
	return replay.EscapeNotesContextBlock(r.ContextBlock(h))
}

// MaybeAppendContext records a NOTES_CONTEXT turn carrying the current
// shared-notes block when it changed since the last projection.
func (r *Runtime) MaybeAppendContext(h Host) {
	// Render under the same update lock that serializes every notes store
	// mutation so the joined render-compare-record runs as one unit.
	r.mu.Lock()
	defer r.mu.Unlock()
	block := r.ContextBlock(h)
	if block == "" {
		return
	}
	// Read beside the raw block and under the same lock, so the pair cannot
	// straddle a notes change; the escaped copy is what the model reads.
	modelBlock := replay.EscapeNotesContextBlock(block)
	h.Lock()
	if !r.state.RecordProjection(block) {
		h.Unlock()
		return
	}
	// Record before append so a concurrent attempt sees the newer record;
	// release Host.Lock before AppendNotesContextTurn acquires the history lock.
	body := llm.UserMachinery(block)
	modelBody := llm.UserMachinery(modelBlock)
	h.Unlock()
	// Readers use ever-projected to decide whether an empty store renders the
	// explicit cleared marker, so publish it before appending the turn.
	r.state.PublishProjected()
	h.AppendNotesContextTurn(modelBody, body)
}

// ResetAfterCompaction clears the last-projected notes record when a
// CHECKPOINT/SUMMARY turn replaces history so the next MaybeAppendContext
// re-emits the full current block.
func (r *Runtime) ResetAfterCompaction(h Host) {
	h.Lock()
	defer h.Unlock()
	r.state.ResetAfterCompaction()
}

// SyncExternal seeds a ToolsOnly session's committed notes and URL snapshot at
// resume before any concurrent tool calls run.
func (r *Runtime) SyncExternal(h Host, humanNote, agentNote string, urls []schema.SessionURL) {
	r.mu.Lock()
	defer r.mu.Unlock()
	h.Lock()
	r.state.RestoreAgentNote(agentNote)
	r.state.RestoreURLs(urls)
	h.Unlock()
	r.commitLocked(h, &humanNote)
}

// SyncExternalHumanNote updates only the committed human whiteboard on a
// ToolsOnly session without touching live agentNote or sessionURLs.
func (r *Runtime) SyncExternalHumanNote(h Host, humanNote string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commitLocked(h, &humanNote)
}

// RunExternalURLRemove serializes an external AppWire URL removal against
// ToolsOnly MCP notes/URL mutations under r.mu so neither side can resurrect a
// deleted URL or clobber a concurrent agent update.
func (r *Runtime) RunExternalURLRemove(h Host, id string, persist func() (bool, error)) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	removed, err := persist()
	if err != nil || !removed {
		return removed, err
	}
	r.StageURLRemove(h, id)
	r.commitLocked(h, nil)
	return true, nil
}

// humanNoteValue normalizes a requested human note and reports whether it
// differs from the committed value.
func humanNoteValue(snapshot *mutationstore.Snapshot, note string) (stored string, changed bool) {
	current := ""
	if snapshot.HumanNote != nil {
		current = *snapshot.HumanNote
	}
	stored = NormalizeWhiteboard(note)
	return stored, stored != current
}

// SetHumanNote atomically accepts the canonical whiteboard and its notification.
// The raw request is journaled so retries cannot change their payload.
func (r *Runtime) SetHumanNote(h Host, clientMutationID, note string) (appwire.NotesHumanSetResponse, error) {
	clientMutationID = strings.TrimSpace(clientMutationID)
	if clientMutationID == "" {
		return appwire.NotesHumanSetResponse{}, appwire.InvalidParams("clientMutationId is required")
	}
	store, err := h.EnsureClientMutations()
	if err != nil {
		return appwire.NotesHumanSetResponse{}, h.NormalizeMutationError(clientMutationID, err)
	}
	request, err := mutationstore.NewRequest(mutationstore.MethodNotesHumanSet, clientMutationID, struct{ Note string }{Note: note})
	if err != nil {
		return appwire.NotesHumanSetResponse{}, h.NormalizeMutationError(clientMutationID, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	changed := false
	lookup, err := store.ExecuteAtomic(request, nil, func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
		stored, changedNow := humanNoteValue(snapshot, note)
		changed = changedNow
		if changed && snapshot.InterruptFence != nil {
			mutationstore.Reject(record, appwire.Conflict("turn interrupt is pending"))
			return nil
		}
		projection := h.ApplyHumanNoteCommit(snapshot, record, stored, changed)
		response := appwire.NotesHumanSetResponse{
			Note:    stored,
			Receipt: mutationstore.Receipt(h.SessionID(), *record, appwire.MutationDispositionApplied, projection),
		}
		result, err := json.Marshal(response)
		if err != nil {
			return err
		}
		mutationstore.ApplyRecord(record, result, projection)
		return nil
	})
	// A post-rename error can still be a committed effect. Project and wake
	// that acceptance before reporting uncertainty, so live reads do not wait
	// for a client retry to discover durable state.
	if err != nil && changed {
		lookup.Record = store.Committed().Journal[clientMutationID]
	}
	if lookup.Record.OperationState == mutationstore.OperationApplied || lookup.Record.OperationState == mutationstore.OperationTerminal {
		// SetHumanNote is the only writer of the committed human note, and
		// every notes publisher holds r.mu, so the carried fields cannot move
		// underneath this publish.
		committedHuman := h.CommittedHumanNote()
		r.commitLocked(h, &committedHuman)
		h.ReflectAndWakeSteering()
		if changed {
			human, agentNote := r.SnapshotNotes(h)
			h.Emit(notesUpdatedData(human, agentNote))
		}
	}
	if err != nil {
		return appwire.NotesHumanSetResponse{}, h.NormalizeMutationError(clientMutationID, err)
	}
	return ReplayHumanNoteResponse(h.SessionID(), clientMutationID, lookup, h.NormalizeMutationError)
}

// ReplayHumanNoteResponse finishes a SetHumanNote mutation from its journal
// lookup: a rejected record stays a rejection, the stored result replays, the
// note handed to clients is stripped, and the receipt names the effective
// disposition. Stripping is deliberately not NormalizeWhiteboard: an older
// binary's normalization rule differs, so re-normalizing could hand back a
// different value than the original call returned.
func ReplayHumanNoteResponse(sessionID, clientMutationID string, lookup mutationstore.Lookup, normalizeErr func(string, error) error) (appwire.NotesHumanSetResponse, error) {
	if lookup.Record.OperationState == mutationstore.OperationRejected {
		return appwire.NotesHumanSetResponse{}, mutationstore.RejectionError(lookup.Record)
	}
	var response appwire.NotesHumanSetResponse
	if err := mutationstore.ReplayResult(lookup.Record, &response); err != nil {
		return response, normalizeErr(clientMutationID, err)
	}
	response.Note = runetrim.StripTextControls(response.Note)
	disposition := appwire.MutationDispositionApplied
	if lookup.Disposition == mutationstore.DispositionReplayed {
		disposition = appwire.MutationDispositionReplayed
	}
	response.Receipt = mutationstore.Receipt(sessionID, lookup.Record, disposition, lookup.Record.ProjectionState)
	return response, nil
}

// RemoveSessionURL removes one URL list entry by id for the daemon's hub-side
// urls/remove RPC, emitting EventUrlsUpdated with the same shape agent tools emit.
func (r *Runtime) RemoveSessionURL(h Host, outerID, id string) (bool, error) {
	outerID = strings.TrimSpace(outerID)
	if outerID == "" {
		return false, appwire.InvalidParams("clientMutationId is required")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false, appwire.InvalidParams("id is required")
	}
	store, err := h.EnsureClientMutations()
	if err != nil {
		return false, err
	}
	request, err := mutationstore.NewRequest(mutationstore.MethodUrlsRemove, outerID, struct {
		ID string
	}{ID: id})
	if err != nil {
		return false, h.NormalizeMutationError(outerID, err)
	}
	// Quote caller-supplied id so terminal renderers escape any control bytes.
	unknown := appwire.InvalidParams(fmt.Sprintf("no URL entry with id %q", id))
	r.mu.Lock()
	urls := r.StagedURLs(h)
	lookup, err := store.ReservePrepared(request, func(_ *mutationstore.Snapshot, record *mutationstore.Record) error {
		if !slices.ContainsFunc(urls, func(entry schema.SessionURL) bool { return entry.ID == id }) {
			mutationstore.Reject(record, unknown)
		}
		return nil
	})
	r.mu.Unlock()
	if err != nil {
		return false, err
	}
	switch {
	case lookup.Record.OperationState == mutationstore.OperationRejected:
		return false, mutationstore.RejectionError(lookup.Record)
	case lookup.Disposition == mutationstore.DispositionReplayed:
		var recorded appwire.UrlsRemoveResponse
		if err := mutationstore.ReplayResult(lookup.Record, &recorded); err != nil {
			return false, h.NormalizeMutationError(outerID, err)
		}
		return true, nil
	case lookup.Disposition == mutationstore.DispositionJoined:
		<-lookup.OwnerDone
		return r.RemoveSessionURL(h, outerID, id)
	}
	if lookup.Lease == nil {
		return false, appwire.InternalError("notes mutation owner is missing")
	}
	// Removal, persistence, and announcement are one serialized unit under r.mu.
	r.mu.Lock()
	defer r.mu.Unlock()
	h.LockMetaSave()
	prev := r.StagedURLs(h)
	removed := r.StageURLRemove(h, id)
	if !removed {
		h.UnlockMetaSave()
		if lookup.Record.AttemptGeneration > 1 {
			if err := h.PersistMeta(); err != nil {
				lookup.Lease.Release()
				return false, err
			}
			r.commitLocked(h, nil)
			h.Emit(urlsUpdatedData(r.StagedURLs(h)))
			return applyUrlsRemoveResult(h, store, lookup.Lease, outerID)
		}
		if err := store.Update(lookup.Lease, func(_ *mutationstore.Snapshot, record *mutationstore.Record) error {
			mutationstore.Reject(record, unknown)
			return nil
		}); err != nil {
			return false, h.NormalizeMutationError(outerID, err)
		}
		return false, unknown
	}
	// Metadata save gates the success journal; hold metaSaveMu across
	// mutation+save+rollback so a concurrent autosave cannot snapshot transient state.
	if err := h.PersistMetaLocked(); err != nil {
		r.RestoreURLs(h, prev)
		h.UnlockMetaSave()
		lookup.Lease.Release()
		return false, err
	}
	h.UnlockMetaSave()
	r.commitLocked(h, nil)
	h.Emit(urlsUpdatedData(r.StagedURLs(h)))
	return applyUrlsRemoveResult(h, store, lookup.Lease, outerID)
}

func applyUrlsRemoveResult(h Host, store *mutationstore.Store, lease *mutationstore.Lease, outerID string) (bool, error) {
	result, err := json.Marshal(appwire.UrlsRemoveResponse{})
	if err != nil {
		lease.Release()
		return true, h.NormalizeMutationError(outerID, err)
	}
	if err := store.Update(lease, func(_ *mutationstore.Snapshot, record *mutationstore.Record) error {
		mutationstore.ApplyRecord(record, result, mutationstore.AcceptedProjection(record.Method))
		return nil
	}); err != nil {
		return true, h.NormalizeMutationError(outerID, err)
	}
	return true, nil
}

// MutateAgentNote stores the agent note, persists it, and emits the resulting
// snapshot as one serialized unit under r.mu.
func (r *Runtime) MutateAgentNote(h Host, note string) (stored string, changed bool, human, agent string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	h.LockMetaSave()
	_, prevAgent := r.SnapshotNotes(h)
	stored, changed = r.StageAgentNote(h, note)
	if err = h.PersistMetaLocked(); err != nil {
		h.Lock()
		r.state.RestoreAgentNote(prevAgent)
		h.Unlock()
		h.UnlockMetaSave()
		return stored, changed, "", "", err
	}
	h.UnlockMetaSave()
	r.commitLocked(h, nil)
	if !changed {
		human, agentNote := r.SnapshotNotes(h)
		return stored, false, human, agentNote, nil
	}
	human, agent = r.SnapshotNotes(h)
	h.Emit(notesUpdatedData(human, agent))
	return stored, true, human, agent, nil
}

// MutateURLAdd appends the URL entry, persists it, and emits the resulting list
// as one serialized unit under r.mu.
func (r *Runtime) MutateURLAdd(h Host, rawURL, label string) (entry schema.SessionURL, urls []schema.SessionURL, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	h.LockMetaSave()
	prev := r.StagedURLs(h)
	entry, err = r.StageURLAdd(h, rawURL, label)
	if err != nil {
		h.UnlockMetaSave()
		return schema.SessionURL{}, nil, err
	}
	if err = h.PersistMetaLocked(); err != nil {
		r.RestoreURLs(h, prev)
		h.UnlockMetaSave()
		return schema.SessionURL{}, nil, err
	}
	h.UnlockMetaSave()
	r.commitLocked(h, nil)
	urls = r.StagedURLs(h)
	h.Emit(urlsUpdatedData(urls))
	return entry, urls, nil
}

// MutateURLRemove deletes the entry with id, persists the removal, and emits
// the resulting list as one serialized unit under r.mu.
func (r *Runtime) MutateURLRemove(h Host, id string) (removed bool, urls []schema.SessionURL, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	h.LockMetaSave()
	prev := r.StagedURLs(h)
	removed = r.StageURLRemove(h, id)
	if !removed {
		h.UnlockMetaSave()
		return false, nil, nil
	}
	if err = h.PersistMetaLocked(); err != nil {
		r.RestoreURLs(h, prev)
		h.UnlockMetaSave()
		return false, nil, err
	}
	h.UnlockMetaSave()
	r.commitLocked(h, nil)
	urls = r.StagedURLs(h)
	h.Emit(urlsUpdatedData(urls))
	return true, urls, nil
}

// RegisterTools registers the shared-notes agent tools into reg:
// notes_agent_set, urls_add, urls_remove, notes_read. There is deliberately no
// notes_human_set tool — the human whiteboard is owned by the hub channel.
func (r *Runtime) RegisterTools(reg *tool.Registry, register func(*tool.Registry, tool.RegisteredTool) error, h Host) error {
	if err := register(reg, tool.RegisteredTool{
		Definition: tool.DefNotesAgentSet(),
		Exec: func(_ context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			note, _ := args["content"].(string)
			stored, _, _, _, err := r.MutateAgentNote(h, note)
			if err != nil {
				return nil, err
			}
			return tool.StateResult{
				Output: "Agent note recorded.",
				State:  map[string]any{"agentNote": stored},
			}, nil
		},
	}); err != nil {
		return err
	}
	if err := register(reg, tool.RegisteredTool{
		Definition: tool.DefUrlsAdd(),
		Exec: func(_ context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			rawURL, _ := args["url"].(string)
			label, _ := args["label"].(string)
			entry, _, err := r.MutateURLAdd(h, rawURL, label)
			if err != nil {
				return nil, err
			}
			output := replay.NotesURLAddedPrefix + FormatLinkLine(entry)
			if !URLsAddTargetAccessible(env, entry.URL) {
				output += "\n" + urlsAddLocalUnavailableNote
			}
			return tool.StateResult{
				Output: output,
				State:  entry,
			}, nil
		},
	}); err != nil {
		return err
	}
	if err := register(reg, tool.RegisteredTool{
		Definition: tool.DefUrlsRemove(),
		Exec: func(_ context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			id, _ := args["id"].(string)
			removed, _, err := r.MutateURLRemove(h, id)
			if err != nil {
				return nil, err
			}
			if !removed {
				return nil, fmt.Errorf("urls/remove: no URL entry with id %q", id)
			}
			return tool.StateResult{
				Output: "URL removed.",
				State:  map[string]any{"id": id},
			}, nil
		},
	}); err != nil {
		return err
	}
	return register(reg, tool.RegisteredTool{
		Definition: tool.DefNotesRead(),
		Exec: func(_ context.Context, _ execenv.ExecutionEnvironment, _ map[string]any) (any, error) {
			human, agent, urls := r.SnapshotAll(h)
			lines := []string{}
			if human != "" {
				lines = append(lines, FormatField("Human:", human))
			}
			if agent != "" {
				lines = append(lines, FormatField("Agent:", agent))
			}
			for _, u := range urls {
				lines = append(lines, FormatLinkLine(u))
			}
			out := strings.Join(lines, "\n")
			if out == "" {
				out = "No shared notes."
			}
			return tool.StateResult{
				Output: out,
				State: map[string]any{
					"humanNote": human,
					"agentNote": agent,
					"urls":      urls,
				},
			}, nil
		},
	})
}

const urlsAddLocalUnavailableNote = "The link is saved, but its local target is not reachable from this session right now."

// URLsAddTargetAccessible reports whether storedURL names a local file target
// the session execution environment can reach right now. Remote links are left
// unprobed.
func URLsAddTargetAccessible(env execenv.ExecutionEnvironment, storedURL string) bool {
	if env == nil {
		return true
	}
	parsed, err := url.Parse(storedURL)
	if err != nil || parsed.Scheme != "file" || parsed.Path == "" {
		return true
	}
	return env.FileExists(parsed.Path)
}

func notesUpdatedData(human, agent string) events.NotesUpdatedData {
	return events.NotesUpdatedData{HumanNote: human, AgentNote: agent}
}

func urlsUpdatedData(urls []schema.SessionURL) events.UrlsUpdatedData {
	entries := make([]events.SessionURLData, 0, len(urls))
	for _, u := range urls {
		entries = append(entries, events.SessionURLData{
			ID:      u.ID,
			URL:     u.URL,
			Label:   u.Label,
			AddedBy: u.AddedBy,
			AddedAt: u.AddedAt,
		})
	}
	return events.UrlsUpdatedData{URLs: entries}
}
