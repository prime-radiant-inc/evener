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
)

// Deps carries immutable session configuration and pure callbacks for
// Runtime operations that interact with the client mutation store.
type Deps struct {
	SessionID              string
	NormalizeMutationError func(clientMutationID string, err error) error
	ApplyHumanNoteCommit   func(snapshot *mutationstore.Snapshot, record *mutationstore.Record, stored string, changed bool) appwire.MutationProjectionState
}

func (d Deps) normalizeErr(clientMutationID string, err error) error {
	if d.NormalizeMutationError != nil {
		return d.NormalizeMutationError(clientMutationID, err)
	}
	return err
}

// URLAddRoots holds the Session.mu-guarded roots and timestamp used to
// canonicalize a new session URL.
type URLAddRoots struct {
	CWD        string
	ExtraRoots []string
	NowUnix    int64
}

// Host supplies the narrow, lock-free session seams required by notes.Runtime.
// Implementations own their own locking; Host exposes no Lock, Unlock,
// LockMetaSave, UnlockMetaSave, or *Locked methods.
//
// Emit and ReflectAndWakeSteering may be called while Runtime.mu is held.
// SaveMetaAtomically acquires Session.metaSaveMu and briefly acquires
// Session.mu around mutate and rollback, never during the metadata save itself.
type Host interface {
	EnsureClientMutations() (*mutationstore.Store, error)
	SaveMetaAtomically(mutate func() bool, rollback func()) error
	Emit(data events.EventData)
	ReflectAndWakeSteering()
	CommittedHumanNote() string
	URLAddRoots() URLAddRoots
}

// Runtime owns a session's shared-notes store and the serialization mutex that
// orders every published mutation, projection, and event emission. The zero
// value is ready to use.
//
// Lock discipline:
//   - mu serializes each shared-notes mutation through metadata save, commit,
//     projection recording, and event emission. Order:
//     mu > Session.metaSaveMu > Session.mu, and mu > jobManager.mu
//     (reached via Emit).
//   - state's staged fields and projection record are guarded by Session.mu.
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
// The caller follows with StagedLocked + Commit to publish the initial cut.
func (r *Runtime) Restore(agent string, urls []schema.SessionURL, block string, projected bool) {
	r.state.Restore(agent, urls, block, projected)
}

// Snapshot returns the committed cut with its URL list copied, and false when
// no cut has been published yet. It takes no lock.
func (r *Runtime) Snapshot() (Snapshot, bool) {
	return r.state.Snapshot()
}

// Commit installs staged as the committed cut. Callers hold Runtime.mu (or run
// during construction before concurrent readers).
func (r *Runtime) Commit(staged Snapshot, humanOverride *string) {
	r.state.Commit(staged, humanOverride)
}

// PublishProjected advances the published cut's ever-projected flag alone.
// Callers hold Runtime.mu.
func (r *Runtime) PublishProjected() {
	r.state.PublishProjected()
}

// StagedLocked reads the live store as one value, copying the URL list.
// Callers hold Session.mu.
func (r *Runtime) StagedLocked() Snapshot {
	return r.state.Staged()
}

// StagedURLsLocked copies the live URL list. Callers hold Session.mu.
func (r *Runtime) StagedURLsLocked() []schema.SessionURL {
	return r.state.StagedURLs()
}

// StagedAgentNoteLocked reads the live staged agent note. Callers hold Session.mu.
func (r *Runtime) StagedAgentNoteLocked() string {
	_, agent, _, _ := r.state.Staged().Values()
	return agent
}

// RestoreURLsLocked replaces the live URL list. Callers hold Session.mu.
func (r *Runtime) RestoreURLsLocked(urls []schema.SessionURL) {
	r.state.RestoreURLs(urls)
}

// RestoreAgentNoteLocked reinstates an already stored agent note without
// normalizing it. Callers hold Session.mu.
func (r *Runtime) RestoreAgentNoteLocked(agent string) {
	r.state.RestoreAgentNote(agent)
}

// StageAgentNoteLocked writes the live store without publishing it. Callers
// hold Session.mu.
func (r *Runtime) StageAgentNoteLocked(note string) (stored string, changed bool) {
	return r.state.StageAgentNote(note)
}

// StageURLAddLocked writes the URL entry to the live store without publishing
// it. Callers hold Session.mu.
func (r *Runtime) StageURLAddLocked(rawURL, label string, roots URLAddRoots) (schema.SessionURL, error) {
	return r.state.StageURLAdd(rawURL, label, roots.CWD, roots.ExtraRoots, roots.NowUnix)
}

// StageURLRemoveLocked removes the entry from the live store without publishing
// it. Callers hold Session.mu.
func (r *Runtime) StageURLRemoveLocked(id string) bool {
	return r.state.StageURLRemove(id)
}

// RecordProjectionLocked updates the last-projected block if it changed.
// Callers hold Runtime.mu and Session.mu.
func (r *Runtime) RecordProjectionLocked(block string) bool {
	return r.state.RecordProjection(block)
}

// ResetAfterCompactionLocked clears the last-projected notes record when a
// CHECKPOINT/SUMMARY turn replaces history. Callers hold Session.mu.
func (r *Runtime) ResetAfterCompactionLocked() {
	r.state.ResetAfterCompaction()
}

func (r *Runtime) commitWithFallbackHuman(h Host, staged Snapshot) Snapshot {
	var humanOverride *string
	if _, ok := r.state.Snapshot(); !ok {
		ch := h.CommittedHumanNote()
		humanOverride = &ch
	}
	r.state.Commit(staged, humanOverride)
	if cut, ok := r.state.Snapshot(); ok {
		return cut
	}
	return staged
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
// fallback is used only if no cut has been committed yet.
func (r *Runtime) SetHumanNote(h Host, deps Deps, fallback Snapshot, clientMutationID, note string) (appwire.NotesHumanSetResponse, error) {
	clientMutationID = strings.TrimSpace(clientMutationID)
	if clientMutationID == "" {
		return appwire.NotesHumanSetResponse{}, appwire.InvalidParams("clientMutationId is required")
	}
	store, err := h.EnsureClientMutations()
	if err != nil {
		return appwire.NotesHumanSetResponse{}, deps.normalizeErr(clientMutationID, err)
	}
	request, err := mutationstore.NewRequest(mutationstore.MethodNotesHumanSet, clientMutationID, struct{ Note string }{Note: note})
	if err != nil {
		return appwire.NotesHumanSetResponse{}, deps.normalizeErr(clientMutationID, err)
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
		projection := deps.ApplyHumanNoteCommit(snapshot, record, stored, changed)
		response := appwire.NotesHumanSetResponse{
			Note:    stored,
			Receipt: mutationstore.Receipt(deps.SessionID, *record, appwire.MutationDispositionApplied, projection),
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
		committedHuman := ""
		if canonical := store.Committed().HumanNote; canonical != nil {
			committedHuman = *canonical
		}
		base, ok := r.state.Snapshot()
		if !ok {
			base = fallback
		}
		r.state.Commit(base, &committedHuman)
		h.ReflectAndWakeSteering()
		if changed {
			human, agentNote, _, _ := base.Values()
			if cut, ok := r.state.Snapshot(); ok {
				human, agentNote, _, _ = cut.Values()
			}
			h.Emit(notesUpdatedData(human, agentNote))
		}
	}
	if err != nil {
		return appwire.NotesHumanSetResponse{}, deps.normalizeErr(clientMutationID, err)
	}
	return ReplayHumanNoteResponse(deps.SessionID, clientMutationID, lookup, deps.normalizeErr)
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
// fallbackURLs is used only if no cut has been committed yet.
func (r *Runtime) RemoveSessionURL(h Host, deps Deps, fallbackURLs []schema.SessionURL, outerID, id string) (bool, error) {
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
		return false, deps.normalizeErr(outerID, err)
	}
	// Quote caller-supplied id so terminal renderers escape any control bytes.
	unknown := appwire.InvalidParams(fmt.Sprintf("no URL entry with id %q", id))
	r.mu.Lock()
	var urls []schema.SessionURL
	if cut, ok := r.state.Snapshot(); ok {
		_, _, urls, _ = cut.Values()
	} else {
		urls = fallbackURLs
	}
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
			return false, deps.normalizeErr(outerID, err)
		}
		return true, nil
	case lookup.Disposition == mutationstore.DispositionJoined:
		<-lookup.OwnerDone
		return r.RemoveSessionURL(h, deps, fallbackURLs, outerID, id)
	}
	if lookup.Lease == nil {
		return false, appwire.InternalError("notes mutation owner is missing")
	}
	// Removal, persistence, and announcement are one serialized unit under r.mu.
	r.mu.Lock()
	defer r.mu.Unlock()
	var prev []schema.SessionURL
	var removed bool
	var committedCut Snapshot
	err = h.SaveMetaAtomically(func() bool {
		prev = r.state.StagedURLs()
		removed = r.state.StageURLRemove(id)
		if !removed {
			return false
		}
		committedCut = r.state.Staged()
		return true
	}, func() {
		r.state.RestoreURLs(prev)
	})
	if !removed {
		if lookup.Record.AttemptGeneration > 1 {
			if err := h.SaveMetaAtomically(func() bool { return true }, func() {}); err != nil {
				lookup.Lease.Release()
				return false, err
			}
			// Re-read the committed cut (or previous staged snapshot on unseeded stores).
			var emitURLs []schema.SessionURL
			if cut, ok := r.state.Snapshot(); ok {
				_, _, emitURLs, _ = cut.Values()
			} else {
				emitURLs = prev
			}
			h.Emit(urlsUpdatedData(emitURLs))
			return applyUrlsRemoveResult(deps, store, lookup.Lease, outerID)
		}
		if err := store.Update(lookup.Lease, func(_ *mutationstore.Snapshot, record *mutationstore.Record) error {
			mutationstore.Reject(record, unknown)
			return nil
		}); err != nil {
			return false, deps.normalizeErr(outerID, err)
		}
		return false, unknown
	}
	if err != nil {
		lookup.Lease.Release()
		return false, err
	}
	cut := r.commitWithFallbackHuman(h, committedCut)
	_, _, emitURLs, _ := cut.Values()
	h.Emit(urlsUpdatedData(emitURLs))
	return applyUrlsRemoveResult(deps, store, lookup.Lease, outerID)
}

func applyUrlsRemoveResult(deps Deps, store *mutationstore.Store, lease *mutationstore.Lease, outerID string) (bool, error) {
	result, err := json.Marshal(appwire.UrlsRemoveResponse{})
	if err != nil {
		lease.Release()
		return true, deps.normalizeErr(outerID, err)
	}
	if err := store.Update(lease, func(_ *mutationstore.Snapshot, record *mutationstore.Record) error {
		mutationstore.ApplyRecord(record, result, mutationstore.AcceptedProjection(record.Method))
		return nil
	}); err != nil {
		return true, deps.normalizeErr(outerID, err)
	}
	return true, nil
}

// MutateAgentNote stores the agent note, persists it, and emits the resulting
// snapshot as one serialized unit under r.mu.
func (r *Runtime) MutateAgentNote(h Host, note string) (stored string, changed bool, human, agent string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var prevAgent string
	var committedCut Snapshot
	err = h.SaveMetaAtomically(func() bool {
		_, prevAgent, _, _ = r.state.Staged().Values()
		stored, changed = r.state.StageAgentNote(note)
		committedCut = r.state.Staged()
		return true
	}, func() {
		r.state.RestoreAgentNote(prevAgent)
	})
	if err != nil {
		return stored, changed, "", "", err
	}
	cut := r.commitWithFallbackHuman(h, committedCut)
	human, agent, _, _ = cut.Values()
	if !changed {
		return stored, false, human, agent, nil
	}
	h.Emit(notesUpdatedData(human, agent))
	return stored, true, human, agent, nil
}

// MutateURLAdd appends the URL entry, persists it, and emits the resulting list
// as one serialized unit under r.mu.
func (r *Runtime) MutateURLAdd(h Host, rawURL, label string) (entry schema.SessionURL, urls []schema.SessionURL, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	roots := h.URLAddRoots()
	var prev []schema.SessionURL
	var stageErr error
	var committedCut Snapshot
	err = h.SaveMetaAtomically(func() bool {
		prev = r.state.StagedURLs()
		entry, stageErr = r.state.StageURLAdd(rawURL, label, roots.CWD, roots.ExtraRoots, roots.NowUnix)
		if stageErr != nil {
			return false
		}
		committedCut = r.state.Staged()
		return true
	}, func() {
		r.state.RestoreURLs(prev)
	})
	if stageErr != nil {
		return schema.SessionURL{}, nil, stageErr
	}
	if err != nil {
		return schema.SessionURL{}, nil, err
	}
	cut := r.commitWithFallbackHuman(h, committedCut)
	_, _, urls, _ = cut.Values()
	h.Emit(urlsUpdatedData(urls))
	return entry, urls, nil
}

// MutateURLRemove deletes the entry with id, persists the removal, and emits
// the resulting list as one serialized unit under r.mu.
func (r *Runtime) MutateURLRemove(h Host, id string) (removed bool, urls []schema.SessionURL, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var prev []schema.SessionURL
	var committedCut Snapshot
	err = h.SaveMetaAtomically(func() bool {
		prev = r.state.StagedURLs()
		removed = r.state.StageURLRemove(id)
		if !removed {
			return false
		}
		committedCut = r.state.Staged()
		return true
	}, func() {
		r.state.RestoreURLs(prev)
	})
	if !removed {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	cut := r.commitWithFallbackHuman(h, committedCut)
	_, _, urls, _ = cut.Values()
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
			var human, agent string
			var urls []schema.SessionURL
			if cut, ok := r.state.Snapshot(); ok {
				human, agent, urls, _ = cut.Values()
			} else {
				human = h.CommittedHumanNote()
			}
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
