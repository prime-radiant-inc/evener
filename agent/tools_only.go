package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// ErrToolsOnlySession is returned when an LLM-loop operation is called on a
// Session configured with ToolsOnly: true.
var ErrToolsOnlySession = errors.New("session is configured for external tool hosting only")

// ErrNotToolsOnlySession is returned when InvokeExternalTool is called on a
// native LLM-loop Session.
var ErrNotToolsOnlySession = errors.New("session is not configured for external tool hosting")

// ExternalCompactionRequest carries the parsed arguments of a compact_context
// call on a ToolsOnly root session.
type ExternalCompactionRequest struct {
	NoteToSelf             string
	CompactionInstructions string
	ReloadSkills           []string
	ReloadSkillsState      string
	ReloadSkillsError      string
	ClearOnly              bool
}

// ExternalToolResult is the structured outcome of one InvokeExternalTool call.
type ExternalToolResult struct {
	CallID         string
	ToolName       string
	Output         string
	FullOutput     string
	IsError        bool
	PrevalOnly     bool
	ToolState      json.RawMessage
	ImageData      []byte
	ImageMediaType string
}

// ExternalNotification is one rendered job-completion, watch, or steering
// notice drained from a ToolsOnly session for delivery to an ACP harness.
type ExternalNotification struct {
	Kind  string
	JobID string
	Text  string
}

// InvokeExternalTool runs one Evener tool call through this ToolsOnly
// session's native repair, hook, execution, sandbox-escalation, artifact-
// retention, and output-folding pipeline without writing a duplicate turn to
// transcript.jsonl. The caller may pass either a canonical Evener tool name or
// a wire-mapped name from the session profile's ToolNameMap.
func (s *Session) InvokeExternalTool(ctx context.Context, callID, name string, rawArgs json.RawMessage) (ExternalToolResult, error) {
	if s == nil || !s.cfg.ToolsOnly {
		return ExternalToolResult{}, ErrNotToolsOnlySession
	}
	if err := s.abortIfClosing(ctx); err != nil {
		return ExternalToolResult{}, err
	}
	canonical := s.canonicalToolName(name)
	if canonical == "" {
		canonical = strings.TrimSpace(name)
	}
	if callID == "" {
		callID = "ext_" + identifier.MustNewRoundID()
	}
	argsCopy := append(json.RawMessage(nil), rawArgs...)
	if len(argsCopy) == 0 {
		argsCopy = json.RawMessage("{}")
	}
	call := llm.ToolCallData{
		ID:        callID,
		Name:      canonical,
		Type:      "function",
		Arguments: argsCopy,
	}
	res := s.execToolWithAdmitted(ctx, call, "", nil)
	s.mu.Lock()
	delete(s.dispatchedToolArgs, call.ID)
	s.mu.Unlock()
	s.consumePersistedTerminalJobNotifications([]llm.ToolCallData{call}, []tool.ExecResult{res})
	return ExternalToolResult{
		CallID:         res.CallID,
		ToolName:       res.ToolName,
		Output:         res.Output,
		FullOutput:     res.FullOutput,
		IsError:        res.IsError,
		PrevalOnly:     res.PrevalOnly,
		ToolState:      append(json.RawMessage(nil), res.ToolState...),
		ImageData:      append([]byte(nil), res.ImageData...),
		ImageMediaType: res.ImageMediaType,
	}, nil
}

// ExternalToolDefinitions returns the sorted full definitions of every wired
// tool currently registered in this session's registry, keyed by canonical
// Evener tool names.
func (s *Session) ExternalToolDefinitions() []llm.ToolDefinition {
	if s == nil || s.reg == nil {
		return nil
	}
	names := s.reg.Names()
	slices.Sort(names)
	s.mu.Lock()
	codeModeOnly := s.isCodeModeOnlySurfaceLocked()
	defs := make([]llm.ToolDefinition, 0, len(names))
	for _, name := range names {
		rt := s.reg.Get(name)
		if rt == nil || rt.Exec == nil {
			continue
		}
		if codeModeOnly && !s.isCodeModeOnlyDirectToolLocked(name) {
			continue
		}
		def := rt.Definition
		def.Parameters = tool.CloneSchemaMap(def.Parameters)
		defs = append(defs, def)
	}
	s.mu.Unlock()
	return defs
}

// SystemPrompt returns the frozen launch system prompt rendered for this
// session.
func (s *Session) SystemPrompt() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cachedSystemPrompt
}

// DrainExternalNotifications filters and delivers pending job/watch
// notifications plus queued steering messages from a ToolsOnly session. Each
// durable job notification or watch send is settled on disk ONLY after deliver
// returns nil; a delivery failure requeues the entry without settling it so
// restart or retry cannot lose notifications.
func (s *Session) DrainExternalNotifications(deliver func(ExternalNotification) error) {
	if s == nil || deliver == nil {
		return
	}
	reader := s.transcriptReader()
	deliverable, unverified, injected := s.filterDeliverableJobNotifications(s.drainJobNotifications())
	if len(injected) > 0 {
		if retry := s.markJobNotificationsDelivered(injected); len(retry) > 0 {
			s.requeueJobNotifications(retry)
		}
	}
	if len(unverified) > 0 {
		s.requeueJobNotifications(unverified)
	}
	for _, d := range deliverable {
		n := d.notification
		block := formatJobNotificationBlock(n, s.terminalNotificationExcerpt(n), reader)
		if len(n.finalSilenceReminderJobs) > 0 {
			block += "\n" + longRunningJobsFinalNotice(n.finalSilenceReminderJobs, s.canInstructTool("job_watch"))
		}
		if err := deliver(ExternalNotification{
			Kind:  events.SteeringKindNotification,
			JobID: n.JobID,
			Text:  block,
		}); err != nil {
			s.requeueJobNotifications([]jobNotification{n})
			continue
		}
		if failed := s.markJobNotificationsDelivered([]deliverableJobNotification{d}); len(failed) > 0 {
			s.requeueJobNotifications(failed)
		}
		if d.watchJM != nil {
			s.settleDeliveredWatchNotification(s.sessionCtx, d)
		}
	}
	var retrySteering []steeringMessage
	for _, msg := range s.drainSteering() {
		if strings.TrimSpace(msg.Text) == "" {
			continue
		}
		if err := deliver(ExternalNotification{
			Kind: msg.Kind,
			Text: msg.Text,
		}); err != nil {
			retrySteering = append(retrySteering, msg)
		}
	}
	if len(retrySteering) > 0 {
		s.prependSteering(retrySteering)
	}
}

// DrainExternalNotificationsBatch atomically collects all currently pending
// deliverable job/watch notifications and steering messages and passes the
// whole batch to deliver (always invoked even when the batch is empty). Durable
// job notifications, watch sends, and steering messages are settled ONLY when
// deliver returns nil; on any non-nil error every item is requeued unsettled.
func (s *Session) DrainExternalNotificationsBatch(deliver func([]ExternalNotification) error) error {
	if deliver == nil {
		return nil
	}
	if s == nil {
		return deliver(nil)
	}
	reader := s.transcriptReader()
	deliverable, unverified, injected := s.filterDeliverableJobNotifications(s.drainJobNotifications())
	if len(injected) > 0 {
		if retry := s.markJobNotificationsDelivered(injected); len(retry) > 0 {
			s.requeueJobNotifications(retry)
		}
	}
	if len(unverified) > 0 {
		s.requeueJobNotifications(unverified)
	}
	steering := s.drainSteering()
	batch := make([]ExternalNotification, 0, len(deliverable)+len(steering))
	for _, d := range deliverable {
		n := d.notification
		block := formatJobNotificationBlock(n, s.terminalNotificationExcerpt(n), reader)
		if len(n.finalSilenceReminderJobs) > 0 {
			block += "\n" + longRunningJobsFinalNotice(n.finalSilenceReminderJobs, s.canInstructTool("job_watch"))
		}
		batch = append(batch, ExternalNotification{
			Kind:  events.SteeringKindNotification,
			JobID: n.JobID,
			Text:  block,
		})
	}
	for _, msg := range steering {
		if strings.TrimSpace(msg.Text) == "" {
			continue
		}
		batch = append(batch, ExternalNotification{
			Kind: msg.Kind,
			Text: msg.Text,
		})
	}
	if err := deliver(batch); err != nil {
		if len(deliverable) > 0 {
			s.requeueJobNotifications(jobNotifications(deliverable))
		}
		if len(steering) > 0 {
			s.prependSteering(steering)
		}
		return err
	}
	if len(deliverable) > 0 {
		if failed := s.markJobNotificationsDelivered(deliverable); len(failed) > 0 {
			s.requeueJobNotifications(failed)
		}
		for _, d := range deliverable {
			if d.watchJM != nil {
				s.settleDeliveredWatchNotification(s.sessionCtx, d)
			}
		}
	}
	return nil
}

// SyncExternalNotes seeds a ToolsOnly session's committed notes and URL
// snapshot at resume before any concurrent tool calls run.
func (s *Session) SyncExternalNotes(humanNote, agentNote string, urls []schema.SessionURL) {
	if s == nil || !s.cfg.ToolsOnly {
		return
	}
	s.notesUpdateMu.Lock()
	defer s.notesUpdateMu.Unlock()
	s.mu.Lock()
	s.agentNote = agentNote
	s.sessionURLs = append([]schema.SessionURL(nil), urls...)
	s.mu.Unlock()
	next := s.committedNotesBaseLocked(&humanNote)
	s.notesCommitted.Store(&next)
}

// SyncExternalSkills restores persisted skill activation inventory onto a
// resumed ToolsOnly session so post-resume compact_context reload_skills
// selections and reminders recognize previously activated skills.
func (s *Session) SyncExternalSkills(skills *schema.SkillLifecycleSnapshot) {
	if s == nil || !s.cfg.ToolsOnly || skills == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.skillLifecycle = skills.Clone()
	if s.skillLifecycle.Inventory == nil {
		s.skillLifecycle.Inventory = map[string]schema.SkillInventoryEntry{}
	}
}

// SyncExternalHumanNote updates only the committed human whiteboard on a
// ToolsOnly session without touching live agentNote or sessionURLs.
func (s *Session) SyncExternalHumanNote(humanNote string) {
	if s == nil || !s.cfg.ToolsOnly {
		return
	}
	s.notesUpdateMu.Lock()
	defer s.notesUpdateMu.Unlock()
	next := s.committedNotesBaseLocked(&humanNote)
	s.notesCommitted.Store(&next)
}

// RunExternalURLRemove serializes an external AppWire URL removal against
// ToolsOnly MCP notes/URL mutations under notesUpdateMu so neither side can
// resurrect a deleted URL or clobber a concurrent agent update.
func (s *Session) RunExternalURLRemove(id string, persist func() (bool, error)) (bool, error) {
	if s == nil || !s.cfg.ToolsOnly {
		return persist()
	}
	s.notesUpdateMu.Lock()
	defer s.notesUpdateMu.Unlock()
	removed, err := persist()
	if err != nil || !removed {
		return removed, err
	}
	s.stageSessionURLRemove(id)
	s.publishCommittedNotesLocked()
	return true, nil
}

// ReconcileLostJobs reaps orphaned background shell process groups and settles
// non-terminal running job records for a persisted session whose previous
// worker exited uncleanly. It checks for an existing jobs.jsonl first so it
// never creates a session directory for a deleted or non-job session.
func ReconcileLostJobs(stateDir, sessionID string) error {
	if strings.TrimSpace(stateDir) == "" || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	if _, err := os.Stat(filepath.Join(jobsDir(stateDir, sessionID), "jobs.jsonl")); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	jm, err := newJobManager(stateDir, sessionID, nil)
	if err != nil {
		return err
	}
	defer func() { _ = jm.closeStoreOnly() }()
	return jm.reconcileLostJobs()
}

type externalTurnIDKey struct{}

// WithExternalTurnID attaches the owning ACP turn ID to ctx so ToolsOnly
// tools that record turn identity (such as ask_user) stamp the real turn ID.
func WithExternalTurnID(ctx context.Context, turnID string) context.Context {
	if strings.TrimSpace(turnID) == "" {
		return ctx
	}
	return context.WithValue(ctx, externalTurnIDKey{}, turnID)
}

func externalTurnIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(externalTurnIDKey{}).(string)
	return id
}

// PrepareExternalSessionStart executes any deferred SessionStart hooks (such
// as SessionStartKindResume on a resumed full-mode ACP session) and stores
// their ModelContext in the startup context buffer rather than the steering
// queue. Callers run it outside any worker lock before dispatching the first
// user turn; externalSessionStartMu serializes concurrent callers so no Turn 1
// races past an in-flight resume hook.
func (s *Session) PrepareExternalSessionStart(ctx context.Context) {
	if s == nil || !s.cfg.ToolsOnly {
		return
	}
	s.externalSessionStartMu.Lock()
	defer s.externalSessionStartMu.Unlock()
	result, kind, haveResult, shouldRun := s.pendingSessionStartForUserTurn(ctx)
	if !haveResult && !shouldRun {
		return
	}
	if shouldRun {
		result = s.runSessionStartHooksWithContext(ctx, kind)
	}
	s.deliverSessionStartHookResult(result)
}

// TakeExternalStartupContext drains any pending SessionStart hook ModelContext
// snippets and any SessionStart stop reason recorded for a ToolsOnly session so
// the ACP worker can prepend them to the first user prompt without waking an
// empty session prematurely.
func (s *Session) TakeExternalStartupContext() ([]string, string) {
	if s == nil || !s.cfg.ToolsOnly {
		return nil, ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	contexts := s.externalStartupContext
	stopReason := s.externalStartupStop
	s.externalStartupContext = nil
	s.externalStartupStop = ""
	return contexts, stopReason
}

// BeginExternalTurn makes the lineage of claim's input the lineage of whatever
// a ToolsOnly session's tools do until the next turn.
func (s *Session) BeginExternalTurn(claim HeadlessInputClaim) {
	// Genuine human turns reset the peer-message exchange count, and an
	// incoming peer message seeds the exchange count from its own carried
	// lineage so a human-renewed exchange does not inherit stale retained IDs.
	seedSessionMessages := (claim.Kind == HeadlessInputStart || claim.Kind == HeadlessInputQueue) && claim.Actor.Kind != "manager"
	for _, steer := range claim.Steering {
		if (steer.Source == events.SteeringSourceUser && steer.SteeringKind != events.SteeringKindHumanNote && steer.Actor.Kind != "manager") ||
			steer.SteeringKind == events.SteeringKindSessionMessage {
			seedSessionMessages = true
			break
		}
	}
	var lineage *provenance.Causal
	for _, steer := range claim.Steering {
		lineage = provenance.Union(lineage, steer.Provenance)
	}
	if seedSessionMessages {
		s.replaceActiveProvenance(lineage)
	} else {
		s.replaceActiveProvenanceKeepingSessionMessages(lineage)
	}
}

// ClearExternalPendingAsk clears any pending ask_user questions on a ToolsOnly
// session when the human replies or interrupts.
func (s *Session) ClearExternalPendingAsk() {
	if s == nil || !s.cfg.ToolsOnly {
		return
	}
	s.clearAskPending()
}

// RebindExternalPendingAskCallID updates any pending ask_user entry recorded
// under synthetic CallID oldCallID to the real ACP ToolCallId newCallID so
// PendingAsk.Calls matches the saved transcript tool call ID on harnesses
// whose MCP relay omits claudecode/toolUseId (Antigravity and Pi).
func (s *Session) RebindExternalPendingAskCallID(oldCallID, newCallID string) {
	if s == nil || !s.cfg.ToolsOnly || oldCallID == "" || newCallID == "" || oldCallID == newCallID {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for i := range s.askPending {
		if s.askPending[i].CallID == oldCallID {
			s.askPending[i].CallID = newCallID
			changed = true
		}
	}
	for i := range s.askPendingCallIDs {
		if s.askPendingCallIDs[i].CallID == oldCallID {
			s.askPendingCallIDs[i].CallID = newCallID
			changed = true
		}
	}
	if changed {
		s.askPendingRevision++
	}
}

// RestoreExternalPendingAskFromTranscript scans a resumed full-mode ACP
// transcript and restores any unanswered ask_user questions onto this
// ToolsOnly session so PendingQuestion and PendingAsk survive restart.
func (s *Session) RestoreExternalPendingAskFromTranscript(path string) {
	if s == nil || !s.cfg.ToolsOnly || s.cfg.ToolsOnlyChild || strings.TrimSpace(path) == "" {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	reader := bufio.NewReaderSize(f, 64*1024)
	if _, err := transcript.ReadHeader(context.Background(), reader, transcript.DefaultMaxLineBytes); err != nil {
		return
	}
	var turns []schema.Turn
	for {
		line, complete, _, err := transcript.ReadLine(reader, transcript.DefaultMaxLineBytes)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || !complete {
			break
		}
		entry, decErr := transcript.DecodeValidatedEntry(line)
		if decErr != nil {
			continue
		}
		turns = append(turns, entry.Turn)
	}
	pending := deriveExternalRestoredAskPending(turns)
	if len(pending) == 0 {
		return
	}
	s.mu.Lock()
	s.setAskPendingLocked(pending)
	s.mu.Unlock()
}

// deriveExternalRestoredAskPending collects unanswered ask_user questions from
// a full-mode ACP transcript. Unlike native Evener sessions (where ask_user
// ends the turn immediately), an ACP harness may emit trailing assistant text
// or additional tool calls after calling ask_user before ending its turn, so
// this scans forward from the last resolving boundary and keeps every
// non-error ask_user result unless that turn settled as interrupted (Stop).
func deriveExternalRestoredAskPending(turns []schema.Turn) []askQuestion {
	start := 0
	for i, turn := range slices.Backward(turns) {
		if turnResolvesAskBoundary(turn, nil) {
			start = i + 1
			break
		}
	}
	interruptedTurns := map[string]bool{}
	for i := start; i < len(turns); i++ {
		if turns[i].Kind == schema.TurnCompletion && turns[i].Completion != nil && turns[i].Completion.Status == schema.TurnInterrupted {
			if turns[i].TurnID == "" {
				return nil
			}
			interruptedTurns[turns[i].TurnID] = true
		}
	}
	var pending []askQuestion
	for i := start; i < len(turns); i++ {
		turn := turns[i]
		if turn.Kind != schema.TurnToolResults {
			continue
		}
		if turn.TurnID != "" && interruptedTurns[turn.TurnID] {
			continue
		}
		wantIDs := map[string]bool{}
		for _, part := range turn.Message.Content {
			if res := part.ToolResult; res != nil && res.Name == askUserToolName && !res.IsError && res.ToolCallID != "" {
				wantIDs[res.ToolCallID] = true
			}
		}
		if len(wantIDs) == 0 {
			continue
		}
		pending = append(pending, questionsFromAskCalls(turns, i, wantIDs)...)
	}
	return pending
}

// IsJobStoreClosed reports whether err failed because a closing or retired
// session's job store has already been closed, so callers can safely fall back
// to persisted disk reads.
func IsJobStoreClosed(err error) bool {
	return errors.Is(err, jobstore.ErrStoreClosed)
}

// RenderExternalPostCompactionHandoff renders the continuation text injected
// after an external ACP harness finishes /compact: the verbatim pre-compaction
// note_to_self (when non-empty) plus any authorized reload_skills bodies (or
// the loaded-skill inventory reminder when reload_skills was omitted/invalid).
func (s *Session) RenderExternalPostCompactionHandoff(ctx context.Context, noteToSelf string, reloadSkills []string, reloadState, reloadErr string) string {
	var parts []string
	if strings.TrimSpace(noteToSelf) != "" {
		parts = append(parts, renderNoteHandoff(noteToSelf))
	}
	if s == nil {
		return strings.Join(parts, "\n\n")
	}
	inventory := s.skillInventorySnapshot()
	switch reloadState {
	case "valid":
		for _, name := range reloadSkills {
			entry, ok := inventory[name]
			if !ok || entry.Ordinary == nil {
				continue
			}
			source := entry.Ordinary.Identity
			inv := skillInvocation{
				Name:         name,
				Route:        "compaction_reload",
				InvocationID: "acp-compact:" + name,
				Source:       &source,
			}
			prepared, err := s.prepareSkillActivations(ctx, []skillInvocation{inv})
			if err != nil {
				parts = append(parts, fmt.Sprintf("Skill %q could not be reloaded after compaction: %v", name, err))
				continue
			}
			for _, item := range prepared.Items {
				if text := strings.TrimSpace(item.Rendered.Content); text != "" {
					parts = append(parts, text)
				}
			}
		}
	default:
		summary, diagnostics := s.skillInventorySummary(ctx)
		if len(summary) > 0 {
			reminder := schema.SkillReloadReminder{
				Selection: schema.SkillReloadSelection{
					State:     reloadState,
					Names:     slices.Clone(reloadSkills),
					ErrorCode: reloadErr,
				},
				Inventory:   summary,
				Diagnostics: skillInventoryDiagnostics(diagnostics),
			}
			if content := strings.TrimSpace(renderSkillReloadReminder(reminder, s.canInstructTool("use_skill"))); content != "" {
				parts = append(parts, content)
			}
		}
	}
	return strings.Join(parts, "\n\n")
}
