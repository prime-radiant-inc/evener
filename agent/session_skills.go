package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

type (
	skillActivationError     = skillstate.ActivationError
	skillCompactionSaveError = skillstate.CompactionSaveError
	skillDocError            = skillstate.DocError
	skillToolState           = skillstate.ToolState
)

const (
	skillAvailabilityPermanent              = skillstate.AvailabilityPermanent
	skillAvailabilityAlreadyPresent         = skillstate.AvailabilityAlreadyPresent
	skillAvailabilityReloadable             = skillstate.AvailabilityReloadable
	skillAvailabilityRequiresUserActivation = skillstate.AvailabilityRequiresUserActivation
	skillAvailabilityUnavailable            = skillstate.AvailabilityUnavailable
)

type sessionSkillHost struct{ s *Session }

func (s *Session) skillHost() sessionSkillHost { return sessionSkillHost{s: s} }

func (h sessionSkillHost) SessionID() string { return h.s.id }
func (h sessionSkillHost) ToolsOnly() bool   { return h.s.cfg.ToolsOnly }
func (h sessionSkillHost) Lock()             { h.s.mu.Lock() }
func (h sessionSkillHost) Unlock()           { h.s.mu.Unlock() }
func (h sessionSkillHost) SaveMeta() error   { return h.s.saveMeta() }

func (h sessionSkillHost) SaveMetaAtomically(mutate func() bool, rollback func()) error {
	s := h.s
	s.metaSaveMu.Lock()
	defer s.metaSaveMu.Unlock()
	s.mu.Lock()
	changed := mutate()
	s.mu.Unlock()
	if !changed {
		return nil
	}
	err := s.autoSaveMetaLocked()
	if err != nil {
		s.mu.Lock()
		rollback()
		s.mu.Unlock()
	}
	return err
}

func (h sessionSkillHost) EmitWarning(prefix string, err error) {
	h.s.emit(delivery.WarningDataFromError(prefix, err))
}

func (h sessionSkillHost) EmitWarningMessage(msg string) {
	h.s.emit(events.WarningData{Message: msg})
}

func (h sessionSkillHost) EmitCollisionWarning(name, winner string, shadowed []string) {
	h.s.emitDiagnosticWarning(skillCollisionWarning(name, winner, shadowed))
}

func (h sessionSkillHost) EmitSkillActivated(name string) {
	h.s.emit(events.SkillActivatedData{Name: name})
}

func (h sessionSkillHost) AppendTurnDurably(live, persisted schema.Turn, onCommit func()) error {
	s := h.s
	return s.appendTurnAfterTranscriptWrite(
		persisted,
		func() error { return s.writeTranscriptSyncedLocked(persisted) },
		func() {
			s.history = append(s.history, live)
			if onCommit != nil {
				onCommit()
			}
		},
	)
}

func (h sessionSkillHost) HistoryCopy() []schema.Turn {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	return append([]schema.Turn{}, h.s.history...)
}

func (h sessionSkillHost) HydrateHistory(turns []schema.Turn) []schema.Turn {
	return h.s.hydration.HydrateTurnsBestEffort(h.s.TranscriptPath(), h.s.stateDir, turns)
}

func (h sessionSkillHost) HydrateResidentHistory() []schema.Turn {
	return h.s.hydrateResidentTurns(func(schema.Turn) bool { return true })
}

func (h sessionSkillHost) SkillAvailable(name string) bool {
	return h.s.skillAvailableToSession(name)
}

func (h sessionSkillHost) DescriptorAvailable(d skill.Descriptor) bool {
	return h.s.skillAvailability().DescriptorAvailable(d)
}

func (h sessionSkillHost) CanUseSkillTool() bool { return h.s.canInstructTool("use_skill") }

func (h sessionSkillHost) ReminderFits(content string) bool {
	return h.s.skillReloadReminderFits(content)
}

func (h sessionSkillHost) PinnedNoteGenLocked() uint64 { return h.s.pinnedNoteGen }

func (h sessionSkillHost) SetPinnedNoteLocked(note string, gen uint64) {
	h.s.pinnedNoteText = note
	h.s.pinnedNoteGen = gen
}

func (h sessionSkillHost) SetForceCompactLocked(requested bool, instructions string) {
	h.s.forceRequested = requested
	h.s.pendingInstructions = instructions
}

// durableSkillSelection carries a claimed durable input's prepared skill
// selection into the turn that consumes it.
type durableSkillSelection struct {
	Selection     *schema.SkillInputRecord
	Batch         *skillstate.Batch
	Err           error
	CommandInput  *schema.CommandInputRecord
	CommandBodies []string
}

type durableSkillSelectionContextKey struct{}

func withDurableSkillSelection(ctx context.Context, selection *durableSkillSelection) context.Context {
	return context.WithValue(ctx, durableSkillSelectionContextKey{}, selection)
}

func durableSkillSelectionFromContext(ctx context.Context) *durableSkillSelection {
	selection, _ := ctx.Value(durableSkillSelectionContextKey{}).(*durableSkillSelection)
	return selection
}

func durableSkillGroupID(input queuedInput) string {
	if input.ID != "" {
		return input.ID
	}
	if input.StableTurnID != "" {
		return input.StableTurnID
	}
	return input.ClientMutationID
}

func skillInputRecordFromQueued(input queuedInput) *schema.SkillInputRecord {
	return &schema.SkillInputRecord{
		OriginalText:  input.Text,
		Names:         append([]string(nil), input.SkillNames...),
		AtomicGroupID: durableSkillGroupID(input),
	}
}

func (s *Session) prepareSelectedInput(ctx context.Context, input queuedInput, route string) (*skillstate.Batch, error) {
	return s.skills.PrepareSelectedInput(ctx, s.skillHost(), input.SkillNames, durableSkillGroupID(input), input.ClientMutationID, route)
}

func (s *Session) contextWithSelectedSkills(ctx context.Context, queued queuedInput) context.Context {
	if len(queued.SkillNames) == 0 && len(queued.CommandNames) == 0 {
		return ctx
	}
	var record *schema.SkillInputRecord
	if len(queued.SkillNames) > 0 {
		record = skillInputRecordFromQueued(queued)
	}
	batch, err := s.prepareSelectedInput(ctx, queued, "user_selection")
	var bodies []string
	if err == nil && len(queued.CommandNames) > 0 && !s.clientMutationUserTranscriptIncorporated(queued.ClientMutationID, queued.StableTurnID) {
		bodies, err = s.prepareSelectedCommands(ctx, queued.CommandNames)
	}
	if err == nil {
		skillstate.RecordPreparedSelection(record, batch)
	}
	return withDurableSkillSelection(ctx, &durableSkillSelection{
		Selection:     record,
		Batch:         batch,
		Err:           err,
		CommandInput:  commandInputRecordFromQueued(queued),
		CommandBodies: bodies,
	})
}

func (s *Session) admitPreparedSkillSelection(batch *skillstate.Batch) {
	s.skills.AdmitPreparedSelection(s.skillHost(), batch)
}

func (s *Session) admitPendingSkillSelections() error {
	return s.skills.AdmitPendingSelections(s.skillHost())
}

func (s *Session) reconcilePendingSkillSelections(ctx context.Context, entries iter.Seq2[int, transcript.Entry]) bool {
	return s.skills.ReconcilePendingSelections(ctx, s.skillHost(), entries)
}

func (s *Session) prepareSkillActivations(ctx context.Context, invocations []skillstate.Invocation) (*skillstate.Batch, error) {
	return s.skills.PrepareActivations(ctx, s.skillHost(), invocations)
}

func (s *Session) prepareSkillInvocation(ctx context.Context, invocation skillstate.Invocation) (skill.LoadedSkill, error) {
	return s.skills.PrepareInvocation(ctx, s.skillHost(), invocation)
}

func (s *Session) mintSkillOperationID() (string, error) {
	return s.skills.MintOperationID(s.skillHost())
}

func (s *Session) admitSkillActivationBatch(batch *skillstate.Batch) error {
	return s.skills.AdmitActivationBatch(s.skillHost(), batch)
}

func (s *Session) seedFrozenSkillPreloads() {
	s.skills.SeedFrozenPreloads(s.skillHost(), s.cfg.spawn.frozenSkillMetadata)
}

func (s *Session) dropUnavailableSkillPreloads() {
	names, bodies, frozen, changed := s.skills.DropUnavailablePreloads(
		s.skillHost(),
		s.cfg.spawn.activatedSkillNames,
		s.cfg.spawn.activatedSkillBodies,
		s.cfg.spawn.frozenSkillMetadata,
	)
	if changed {
		s.cfg.spawn.activatedSkillNames = names
		s.cfg.spawn.activatedSkillBodies = bodies
		s.cfg.spawn.frozenSkillMetadata = frozen
	}
}

func (s *Session) skillPreloadAvailableToSession(name, recordedSource string) bool {
	return s.skills.PreloadAvailable(s.skillHost(), name, recordedSource)
}

func (s *Session) skillToolActivate(ctx context.Context, skillName, toolCallID string) (any, error) {
	return s.skills.ToolActivate(ctx, s.skillHost(), skillName, toolCallID)
}

func (s *Session) skillToolLoadDoc(ctx context.Context, skillName, rawDoc, toolCallID string) (any, error) {
	canReadFile := s.reg != nil && s.reg.Get("read_file") != nil
	return s.skills.LoadDoc(ctx, s.skillHost(), s.currentEnv(), canReadFile, skillName, rawDoc, toolCallID,
		func(ctx context.Context, callID, skillRoot, readPath, name, doc string, confined bool, cenv execenv.FileStater) (tool.ExecResult, string, error) {
			rawArgs, err := json.Marshal(map[string]any{
				"file_path": readPath,
				"intent":    fmt.Sprintf("Read companion doc %s for skill %s", doc, name),
			})
			if err != nil {
				return tool.ExecResult{}, "", err
			}
			readCall := llm.ToolCallData{ID: callID, Name: "read_file", Type: "function", Arguments: rawArgs}
			early, changed := s.runPreToolHooks(ctx, &readCall, toolexec.PrepareResult{Call: readCall})
			if early != nil {
				return tool.ExecResult{}, "", errors.New(early.Output)
			}
			sourcePath := readPath
			if changed {
				var rewritten struct {
					FilePath string `json:"file_path"`
				}
				if json.Unmarshal(readCall.Arguments, &rewritten) == nil && rewritten.FilePath != "" {
					sourcePath = rewritten.FilePath
				}
			}
			if confined && sourcePath == readPath {
				if err := skillstate.CheckDocPath(cenv, skillRoot, readPath, doc); err != nil {
					return tool.ExecResult{}, "", err
				}
			}
			res := s.dispatchToolCall(ctx, readCall, false)
			res = s.escalateOnSandboxDenial(ctx, "read_file", res, toolCallRerunner{session: s, call: readCall}.run)
			if postEarly := s.runPostToolHooks(ctx, readCall, res); postEarly != nil {
				res = *postEarly
			}
			return res, sourcePath, nil
		})
}

func (s *Session) pendingSkillCompactionSnapshot() *schema.SkillCompactionOperation {
	return s.skills.PendingCompactionSnapshot(s.skillHost())
}

func (s *Session) cancelSkillCompaction(ctx context.Context, generation uint64, reason string) error {
	_ = ctx
	return s.skills.CancelCompaction(s.skillHost(), generation, reason)
}

func (s *Session) requestSkillCompaction(ctx context.Context, note, instructions string, selection schema.SkillReloadSelection) (uint64, error) {
	_ = ctx
	return s.skills.RequestCompaction(s.skillHost(), note, instructions, selection)
}

func (s *Session) acceptAutomaticSkillCompaction(ctx context.Context, capturedNoteGen uint64, note string, selection schema.SkillReloadSelection) (bool, error) {
	_ = ctx
	return s.skills.AcceptAutomatic(s.skillHost(), capturedNoteGen, note, selection)
}

func (s *Session) capturableAutomaticCompaction() *schema.SkillCompactionOperation {
	return s.skills.CapturableAutomaticCompaction(s.skillHost())
}

func (s *Session) commitSkillCompactionPublication(commit *foldCommit) {
	if commit == nil {
		return
	}
	s.skills.CompletePublication(s.skillHost(), commit.receipt)
}

func (s *Session) resumeSkillCompaction(ctx context.Context) error {
	_ = ctx
	s.skills.ResumeCompaction(s.skillHost())
	return nil
}

func (s *Session) skillTurnStateForToolRound(calls []llm.ToolCallData, results []tool.ExecResult) *schema.SkillTurnState {
	return skillstate.TurnStateForToolRound(s.id, calls, results, s.dispatchedToolArguments)
}

func (s *Session) persistSkillToolObligations(state *schema.SkillTurnState) error {
	return s.skills.PersistToolObligations(s.skillHost(), state)
}

func (s *Session) recordSkillCarrierDurably(live, persisted schema.Turn) error {
	return s.skills.RecordCarrierDurably(s.skillHost(), live, persisted)
}

func (s *Session) recordSkillDeliveryNotification(message llm.Message, outcome schema.SkillActivationOutcome, obligation schema.SkillDeliveryObligation) error {
	return s.skills.RecordDeliveryNotification(s.skillHost(), message, outcome, obligation)
}

func skillDeliveryMessage(note, body string) llm.Message {
	return skillstate.DeliveryMessage(note, body)
}

func (s *Session) prepareSkillDelivery(ctx context.Context, profile *provider.Profile, turns []schema.Turn, req llm.Request) (llm.Request, skillstate.DeliveryCommit, error) {
	_, _ = profile, turns
	return s.skills.PrepareDelivery(ctx, s.skillHost(), req)
}

func (s *Session) planSkillDeliveryCommit(req llm.Request) (skillstate.DeliveryCommit, error) {
	return s.skills.PlanDeliveryCommit(s.skillHost(), req)
}

func (s *Session) commitSkillDelivery(ctx context.Context, commit skillstate.DeliveryCommit) (bool, error) {
	return s.skills.CommitDelivery(ctx, s.skillHost(), commit)
}

func (s *Session) finalizeSkillDelivery(ctx context.Context, req llm.Request) error {
	return s.skills.FinalizeDelivery(ctx, s.skillHost(), req)
}

func (s *Session) skillInventorySummary(ctx context.Context) ([]schema.SkillInventorySummary, []skill.Diagnostic) {
	return s.skills.InventorySummary(ctx, s.skillHost())
}

func skillInventoryDiagnostics(diagnostics []skill.Diagnostic) []schema.SkillInventoryDiagnostic {
	return skillstate.InventoryDiagnostics(diagnostics)
}

func (s *Session) prepareCompactedSkillReloads(ctx context.Context) (*skillstate.Batch, []schema.SkillActivationOutcome, int, error) {
	return s.skills.PrepareCompactedReloads(ctx, s.skillHost())
}

func (s *Session) admitCompactedSkillReloads(ctx context.Context, profile *provider.Profile, budget *llm.TokenBudget, stagedInputTokens int, batch *skillstate.Batch, outcomes []schema.SkillActivationOutcome) error {
	window := 0
	if profile != nil {
		window = profile.ContextWindowSize()
	}
	return s.skills.AdmitCompactedReloads(ctx, s.skillHost(), window, budget, stagedInputTokens, batch, outcomes)
}

func (s *Session) skillContentInLiveHistory(identity schema.SkillContentIdentity) bool {
	return s.skills.ContentInLiveHistory(s.skillHost(), identity)
}

func (s *Session) recordSkillReloadNotification(message string, outcome schema.SkillActivationOutcome, obligation *schema.SkillDeliveryObligation) error {
	return s.skills.RecordReloadNotification(s.skillHost(), message, outcome, obligation)
}

func skillReloadReuseNotification(name string) string {
	return skillstate.ReuseNotification(name)
}

func skillReloadNotificationReserve(name string) int {
	return skillstate.NotificationReserve(name)
}

func renderSkillReloadReminder(reminder schema.SkillReloadReminder, canUseSkill bool) string {
	return skillstate.RenderReloadReminder(reminder, canUseSkill)
}

func (s *Session) skillReloadReminderFits(content string) bool {
	s.mu.Lock()
	window := 0
	if s.profile != nil {
		window = s.profile.ContextWindowSize()
	}
	sys := s.cachedSystemPrompt
	history := append([]schema.Turn{}, s.history...)
	s.mu.Unlock()
	if window <= 0 || s.contextMgr == nil {
		return true
	}
	metrics := s.contextMgr.EstimateUsage(history, len(sys))
	return metrics.Used+skillstate.ReloadTurnTokens(content)+skillstate.ReloadSafetyReserve(window) < window
}

func loadSkillInvocationSource(invocation skillstate.Invocation, descriptor skill.Descriptor) (skill.LoadedSkill, []skill.Diagnostic, error) {
	return skillstate.LoadInvocationSource(invocation, descriptor)
}

func (s *Session) skillInventorySnapshot() map[string]schema.SkillInventoryEntry {
	return s.skills.InventorySnapshot(s.skillHost())
}

func (s *Session) advertisedSkillInventory() map[string]schema.SkillInventoryEntry {
	return s.skills.AdvertisedInventory(s.skillHost())
}
