package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"
	"sync"
	"unicode"

	"primeradiant.com/evener/agent/command"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/mcp"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/sessionlog"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/internal/supervision/delegatebox"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

type (
	skillActivationError     = skillstate.ActivationError
	skillCompactionSaveError = skillstate.CompactionSaveError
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

func (h sessionSkillHost) HydrateHistory(turns []schema.Turn) []schema.Turn {
	return h.s.hydration.HydrateTurnsBestEffort(h.s.TranscriptPath(), h.s.stateDir, turns)
}

func (h sessionSkillHost) ReminderFits(content string) bool {
	return h.s.skillReloadReminderFits(content)
}

func (h sessionSkillHost) Emit(data events.EventData) { h.s.emit(data) }

func (h sessionSkillHost) EmitWarning(prefix string, err error) {
	h.s.emit(delivery.WarningDataFromError(prefix, err))
}

func (s *Session) historyCopy() []schema.Turn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]schema.Turn{}, s.history...)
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
	s.mu.Lock()
	invocations, err := s.skills.SelectedInvocations(input.SkillNames, durableSkillGroupID(input), input.ClientMutationID, route)
	s.mu.Unlock()
	if err != nil || len(invocations) == 0 {
		return nil, err
	}
	return s.prepareSkillActivations(ctx, invocations)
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
	if batch == nil {
		return
	}
	if err := s.admitSkillActivationBatch(batch); err != nil {
		s.mu.Lock()
		s.skills.QueuePendingIfUnobligated(batch)
		s.mu.Unlock()
		s.emit(delivery.WarningDataFromError("admitting a prepared skill selection failed", err))
	}
}

func (s *Session) admitPendingSkillSelections() error {
	s.mu.Lock()
	pending := s.skills.TakePendingAdmissions()
	s.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	var failed []*skillstate.Batch
	var firstErr error
	for _, batch := range pending {
		if err := s.admitSkillActivationBatch(batch); err != nil {
			failed = append(failed, batch)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if len(failed) > 0 {
		s.mu.Lock()
		s.skills.RequeuePendingAdmissions(failed)
		s.mu.Unlock()
	}
	return firstErr
}

func (s *Session) reconcilePendingSkillSelections(ctx context.Context, entries iter.Seq2[int, transcript.Entry]) bool {
	s.mu.Lock()
	covered := skillstate.CoveredSelections(s.skills.Lifecycle())
	s.mu.Unlock()
	covered.IncludeTranscript(entries)
	appended := false
	for _, entry := range entries {
		invocations := covered.Missing(&entry.Turn)
		if len(invocations) == 0 {
			continue
		}
		historyBefore := len(s.historyCopy())
		batch, err := s.prepareSkillActivations(ctx, invocations)
		if err != nil {
			s.emit(delivery.WarningDataFromError("reconciling lost skill selection failed", err))
			continue
		}
		s.admitPreparedSkillSelection(batch)
		appended = len(s.historyCopy()) > historyBefore || appended
	}
	return appended
}

func (s *Session) prepareSkillActivations(ctx context.Context, invocations []skillstate.Invocation) (*skillstate.Batch, error) {
	batch := &skillstate.Batch{Items: make([]skillstate.Prepared, 0, len(invocations))}
	for _, invocation := range invocations {
		loaded, err := s.prepareSkillInvocation(ctx, invocation)
		if err != nil {
			return nil, err
		}
		rendered := skill.Render(loaded)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batch.Items = append(batch.Items, skillstate.Prepared{Invocation: invocation, Loaded: loaded, Rendered: rendered})
	}
	return batch, nil
}

func (s *Session) prepareSkillInvocation(ctx context.Context, invocation skillstate.Invocation) (skill.LoadedSkill, error) {
	if err := ctx.Err(); err != nil {
		return skill.LoadedSkill{}, err
	}
	s.mu.Lock()
	resolvedInv, descriptor, collision, err := s.skills.ResolveInvocation(invocation)
	s.mu.Unlock()
	if err != nil {
		return skill.LoadedSkill{}, err
	}
	if collision != nil {
		s.emitDiagnosticWarning(skillCollisionWarning(collision.Name, collision.Winner, collision.Shadowed))
	}
	loaded, err := skillstate.LoadInvocation(ctx, resolvedInv, descriptor, s.skillAvailableToSession(descriptor.CatalogName))
	if err != nil {
		return skill.LoadedSkill{}, err
	}
	s.mu.Lock()
	err = s.skills.CheckInvocationPolicy(resolvedInv, loaded)
	s.mu.Unlock()
	if err != nil {
		return skill.LoadedSkill{}, err
	}
	return loaded, nil
}

func (s *Session) mintSkillOperationID() (string, error) {
	s.mu.Lock()
	id := s.skills.MintNextOperationID()
	s.mu.Unlock()
	if err := s.saveMeta(); err != nil {
		s.emit(delivery.WarningDataFromError("persisting skill operation identity failed", err))
		return "", err
	}
	return id, nil
}

func (s *Session) admitSkillActivationBatch(batch *skillstate.Batch) error {
	if batch == nil {
		return nil
	}
	s.mu.Lock()
	admissions := s.skills.StageActivationBatch(s.id, batch)
	s.mu.Unlock()
	if err := s.saveMeta(); err != nil {
		added := make([]schema.SkillDeliveryObligation, 0, len(admissions))
		for _, adm := range admissions {
			added = append(added, adm.Obligation)
		}
		s.mu.Lock()
		skillstate.RollbackObligations(s.skills.Lifecycle(), added)
		s.mu.Unlock()
		s.emit(delivery.WarningDataFromError("saving skill delivery obligations failed", err))
		return err
	}
	return s.skills.RecordActivationCarriers(s.skillHost(), admissions)
}

func (s *Session) seedFrozenSkillPreloads() {
	if len(s.cfg.spawn.frozenSkillMetadata) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	skillstate.SeedPreloads(s.skills.Lifecycle(), s.cfg.spawn.frozenSkillMetadata)
}

func (s *Session) dropUnavailableSkillPreloads() {
	avail := s.skillAvailability()
	s.mu.Lock()
	names, bodies, frozen, changed := s.skills.DropUnavailablePreloads(
		avail,
		s.cfg.spawn.activatedSkillNames,
		s.cfg.spawn.activatedSkillBodies,
		s.cfg.spawn.frozenSkillMetadata,
	)
	s.mu.Unlock()
	if changed {
		s.cfg.spawn.activatedSkillNames = names
		s.cfg.spawn.activatedSkillBodies = bodies
		s.cfg.spawn.frozenSkillMetadata = frozen
	}
}

func (s *Session) skillToolActivate(ctx context.Context, skillName, toolCallID string) (any, error) {
	s.mu.Lock()
	descriptor, err := s.skills.Catalog().Resolve(skillName)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	invocationID, err := s.mintSkillOperationID()
	if err != nil {
		return nil, err
	}
	invocation := skillstate.Invocation{
		Name:          descriptor.CatalogName,
		Route:         "model_tool",
		InvocationID:  invocationID,
		ToolCallID:    toolCallID,
		AtomicGroupID: invocationID,
	}
	batch, err := s.prepareSkillActivations(ctx, []skillstate.Invocation{invocation})
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	res, name := s.skills.BuildToolResult(s.id, toolCallID, invocationID, batch.Items[0], s.cfg.ToolsOnly)
	s.mu.Unlock()
	if s.cfg.ToolsOnly {
		_ = s.saveMeta()
		s.emit(events.SkillActivatedData{Name: name})
	}
	return res, nil
}

func (s *Session) skillToolLoadDoc(ctx context.Context, skillName, rawDoc, toolCallID string) (any, error) {
	doc, err := skillstate.NormalizeDocPath(rawDoc)
	if err != nil {
		return nil, &skillstate.DocError{Err: err}
	}
	loaded, err := s.prepareSkillInvocation(ctx, skillstate.Invocation{Name: skillName, Route: "model_tool", ToolCallID: toolCallID})
	if err != nil {
		return nil, &skillstate.DocError{Err: err}
	}
	canReadFile := s.reg != nil && s.reg.Get("read_file") != nil
	return skillstate.LoadDoc(ctx, s.currentEnv(), canReadFile, loaded, doc, toolCallID,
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
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.skills.PendingCompactionSnapshot()
}

func (s *Session) cancelSkillCompaction(ctx context.Context, generation uint64, reason string) error {
	_ = ctx
	s.mu.Lock()
	cancelled := skillstate.CancelCompaction(s.skills.Lifecycle(), s.id, generation, reason)
	s.mu.Unlock()
	if cancelled == nil {
		return nil
	}
	skillstate.EmitCompactionCancelNotice(s.skillHost(), *cancelled, reason)
	if err := s.saveMeta(); err != nil {
		s.emit(delivery.WarningDataFromError("persisting compaction cancellation failed", err))
		return err
	}
	return nil
}

func (s *Session) requestSkillCompaction(ctx context.Context, note, instructions string, selection schema.SkillReloadSelection) (uint64, error) {
	clearOnly := note == "" && instructions == "" && selection.State == "absent"
	s.mu.Lock()
	gen, cancelled, err := skillstate.RequestCompaction(s.skills.Lifecycle(), s.id, s.pinnedNoteGen, clearOnly, instructions, selection)
	if err != nil {
		s.mu.Unlock()
		return 0, err
	}
	s.pinnedNoteText = note
	if clearOnly {
		s.pinnedNoteGen++
	} else {
		s.pinnedNoteGen = s.skills.Lifecycle().PendingCompaction.NoteGeneration
		s.forceRequested = true
		s.pendingInstructions = instructions
	}
	s.mu.Unlock()
	if cancelled != nil {
		skillstate.EmitCompactionCancelNotice(s.skillHost(), *cancelled, skillstate.CancelSupersededNote)
	}
	if clearOnly {
		if err := s.saveMeta(); err != nil {
			if cancelled != nil {
				return 0, &skillCompactionSaveError{Generation: cancelled.Generation, Reason: skillstate.CancelSaveFailed, Err: err}
			}
			s.emit(delivery.WarningDataFromError("persisting compaction note clear failed", err))
			return 0, fmt.Errorf("persisting compaction note clear failed: %w", err)
		}
		return 0, nil
	}
	if err := s.saveMeta(); err != nil {
		s.mu.Lock()
		s.forceRequested = false
		s.pendingInstructions = ""
		s.mu.Unlock()
		_ = s.cancelSkillCompaction(ctx, gen, skillstate.CancelSaveFailed)
		return gen, &skillCompactionSaveError{Generation: gen, Reason: skillstate.CancelSaveFailed, Err: err}
	}
	return gen, nil
}

func (s *Session) acceptAutomaticSkillCompaction(ctx context.Context, capturedNoteGen uint64, note string, selection schema.SkillReloadSelection) (bool, error) {
	s.mu.Lock()
	gen, accepted := skillstate.AcceptAutomatic(s.skills.Lifecycle(), s.pinnedNoteGen, capturedNoteGen, selection)
	if !accepted {
		s.mu.Unlock()
		return false, nil
	}
	s.pinnedNoteText = note
	s.pinnedNoteGen = s.skills.Lifecycle().PendingCompaction.NoteGeneration
	s.mu.Unlock()
	if err := s.saveMeta(); err != nil {
		_ = s.cancelSkillCompaction(ctx, gen, skillstate.CancelSaveFailed)
		return false, &skillCompactionSaveError{Generation: gen, Reason: skillstate.CancelSaveFailed, Err: err}
	}
	return true, nil
}

func (s *Session) retireSkillCompactionCancellations() {
	s.mu.Lock()
	removed := skillstate.RetireCancellations(s.skills.Lifecycle())
	s.mu.Unlock()
	if !removed {
		return
	}
	if err := s.saveMeta(); err != nil {
		s.emit(delivery.WarningDataFromError("retiring compaction cancellation receipts failed", err))
	}
}

func (s *Session) capturableAutomaticCompaction() *schema.SkillCompactionOperation {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.skills.CapturableAutomaticCompaction()
}

func (s *Session) commitSkillCompactionPublication(commit *foldCommit) {
	if commit == nil || commit.receipt == nil {
		return
	}
	s.mu.Lock()
	skillstate.CompletePublication(s.skills.Lifecycle(), *commit.receipt)
	s.mu.Unlock()
	if err := s.saveMeta(); err != nil {
		s.emit(delivery.WarningDataFromError("persisting the published compaction handoff failed", err))
	}
}

func (s *Session) resumeSkillCompaction(ctx context.Context) error {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	op := s.skills.Lifecycle().PendingCompaction
	if op == nil || op.Phase != skillstate.PhasePending || op.Origin != skillstate.OriginForced {
		return nil
	}
	s.forceRequested = true
	s.pendingInstructions = op.Instructions
	return nil
}

func (s *Session) skillTurnStateForToolRound(calls []llm.ToolCallData, results []tool.ExecResult) *schema.SkillTurnState {
	return skillstate.TurnStateForToolRound(s.id, calls, results, s.dispatchedToolArguments)
}

func (s *Session) persistSkillToolObligations(state *schema.SkillTurnState) error {
	if state == nil || len(state.Obligations) == 0 {
		return nil
	}
	s.mu.Lock()
	skillstate.AddObligations(s.skills.Lifecycle(), state.Obligations)
	s.mu.Unlock()
	if err := s.saveMeta(); err != nil {
		s.mu.Lock()
		skillstate.RollbackObligations(s.skills.Lifecycle(), state.Obligations)
		s.mu.Unlock()
		s.emit(delivery.WarningDataFromError("saving skill delivery obligations failed", err))
		return err
	}
	return nil
}

func (s *Session) recordSkillDeliveryNotification(message llm.Message, outcome schema.SkillActivationOutcome, obligation schema.SkillDeliveryObligation) error {
	turn := skillstate.DeliveryNotificationTurn(message, outcome, obligation)
	if err := s.skills.RecordCarrierDurably(s.skillHost(), turn, turn); err != nil {
		return err
	}
	if outcome.Status == "failed" {
		s.mu.Lock()
		skillstate.FinalizeFailure(s.skills.Lifecycle(), obligation.InvocationID)
		s.mu.Unlock()
	}
	return nil
}

func skillDeliveryMessage(note, body string) llm.Message {
	return skillstate.DeliveryMessage(note, body)
}

func (s *Session) prepareSkillDelivery(ctx context.Context, profile *provider.Profile, turns []schema.Turn, req llm.Request) (llm.Request, skillstate.DeliveryCommit, error) {
	_, _ = profile, turns
	s.mu.Lock()
	if len(s.skills.Lifecycle().Obligations) == 0 {
		commit := skillstate.DeliveryCommit{Revision: s.skills.Lifecycle().Revision}
		s.mu.Unlock()
		return req, commit, nil
	}
	obligations := append([]schema.SkillDeliveryObligation(nil), s.skills.Lifecycle().Obligations...)
	s.mu.Unlock()

	commit := skillstate.DeliveryCommit{}
	for _, obligation := range obligations {
		if err := ctx.Err(); err != nil {
			return req, commit, err
		}
		available := s.skillAvailableToSession(obligation.Identity.Name)
		if available && skillstate.ContentPresent(req, obligation.Identity) {
			continue
		}
		invocation := skillstate.ContinuationInvocation(obligation)
		if !available {
			cause := skillstate.UnavailableActivationError(invocation, obligation.Identity.Name)
			if err := s.recordSkillDeliveryNotification(
				llm.UserMachinery(sysmsg.Notification(fmt.Sprintf("%v", cause))),
				skillstate.DeliveryFailureOutcome(s.id, obligation, cause), obligation); err != nil {
				return req, commit, err
			}
			commit.AppendedNotifications = true
			continue
		}
		batch, err := s.prepareSkillActivations(ctx, []skillstate.Invocation{invocation})
		if err != nil {
			if err := s.recordSkillDeliveryNotification(
				llm.UserMachinery(sysmsg.Notification(fmt.Sprintf("Skill %q is no longer available from %s: %v", obligation.Identity.Name, obligation.Identity.Source, err))),
				skillstate.DeliveryFailureOutcome(s.id, obligation, err), obligation); err != nil {
				return req, commit, err
			}
			commit.AppendedNotifications = true
			continue
		}
		s.mu.Lock()
		msg, outcome, corrected := s.skills.BuildReloadedDelivery(s.id, obligation, batch.Items[0])
		s.mu.Unlock()
		if err := s.recordSkillDeliveryNotification(msg, outcome, corrected); err != nil {
			return req, commit, err
		}
		s.mu.Lock()
		skillstate.CorrectIdentity(s.skills.Lifecycle(), corrected)
		s.mu.Unlock()
		commit.AppendedNotifications = true
	}
	if commit.AppendedNotifications {
		if err := s.saveMeta(); err != nil {
			s.emit(delivery.WarningDataFromError("saving skill delivery state failed", err))
			return req, commit, err
		}
	}
	s.mu.Lock()
	commit.Revision = s.skills.Lifecycle().Revision
	s.mu.Unlock()
	return req, commit, nil
}

func (s *Session) planSkillDeliveryCommit(req llm.Request) (skillstate.DeliveryCommit, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.skills.PlanDeliveryCommit(s.id, req)
}

func (s *Session) commitSkillDelivery(ctx context.Context, commit skillstate.DeliveryCommit) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if len(commit.Outcomes) == 0 {
		return true, nil
	}
	s.mu.Lock()
	admission := commit.Apply(s.skills.Lifecycle())
	s.mu.Unlock()
	if admission == nil {
		return false, nil
	}
	if err := s.saveMeta(); err != nil {
		s.mu.Lock()
		admission.Rollback(s.skills.Lifecycle())
		s.mu.Unlock()
		s.emit(delivery.WarningDataFromError("saving skill delivery admission failed", err))
		return true, err
	}
	skillstate.EmitNewBodies(s.skillHost(), admission.NewBodies)
	return true, nil
}

func (s *Session) finalizeSkillDelivery(ctx context.Context, req llm.Request) error {
	s.mu.Lock()
	pending := len(s.skills.Lifecycle().Obligations) > 0
	s.mu.Unlock()
	if !pending {
		return nil
	}
	for revalidation := 0; ; revalidation++ {
		commit, err := s.planSkillDeliveryCommit(req)
		if err != nil {
			return err
		}
		ok, err := s.commitSkillDelivery(ctx, commit)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		if revalidation >= 1 {
			return errors.New("skill delivery admission conflicted with a concurrent lifecycle change")
		}
	}
}

func (s *Session) skillInventorySummary(ctx context.Context) ([]schema.SkillInventorySummary, []skill.Diagnostic) {
	_ = ctx
	s.mu.Lock()
	inventory := s.skills.InventorySnapshot()
	history := append([]schema.Turn{}, s.history...)
	s.mu.Unlock()
	available := make(map[string]bool, len(inventory))
	for name := range inventory {
		available[name] = s.skillAvailableToSession(name)
	}
	return skillstate.ClassifyInventory(s.skillHost(), inventory, available, history)
}

func skillInventoryDiagnostics(diagnostics []skill.Diagnostic) []schema.SkillInventoryDiagnostic {
	return skillstate.InventoryDiagnostics(diagnostics)
}

func (s *Session) prepareCompactedSkillReloads(ctx context.Context) (*skillstate.Batch, []schema.SkillActivationOutcome, int, error) {
	s.retireSkillCompactionCancellations()
	s.mu.Lock()
	handoffs := skillstate.Handoffs(s.skills.Lifecycle())
	s.mu.Unlock()
	if len(handoffs) == 0 {
		return nil, nil, 0, nil
	}
	batch := &skillstate.Batch{}
	var outcomes []schema.SkillActivationOutcome
	stagedTokens := 0
	consumedReminders := 0
	for _, receipt := range handoffs {
		if err := ctx.Err(); err != nil {
			return nil, nil, 0, err
		}
		if receipt.Phase == skillstate.ReceiptCancelled {
			continue
		}
		publicationID := receipt.Operation.PublicationID
		switch receipt.Operation.Selection.State {
		case "valid":
			for _, name := range receipt.Operation.Selection.Names {
				if err := ctx.Err(); err != nil {
					return nil, nil, 0, err
				}
				s.mu.Lock()
				invocation, prior := skillstate.ReloadInvocation(s.skills.Lifecycle(), publicationID, name)
				s.mu.Unlock()
				if prior == nil {
					continue
				}
				prepared, err := s.prepareSkillActivations(ctx, []skillstate.Invocation{invocation})
				if err != nil {
					outcome := schema.SkillActivationOutcome{
						SessionID:    s.id,
						InvocationID: invocation.InvocationID,
						Identity:     prior.Identity,
						Status:       "failed",
						ErrorCode:    skillstate.ActivationErrorCode(err),
					}
					notice := sysmsg.Notification(fmt.Sprintf("Skill %q could not be reloaded after compaction: %v", name, err))
					if !skillstate.OutcomeRecorded(s.historyCopy(), invocation.InvocationID) {
						if err := s.recordSkillReloadNotification(notice, outcome, nil); err != nil {
							return nil, nil, 0, err
						}
						stagedTokens += skillstate.ReloadTurnTokens(notice)
					}
					outcomes = append(outcomes, outcome)
					continue
				}
				item := prepared.Items[0]
				identity := skillstate.Identity(item)
				activation := skillstate.OrdinaryActivation(item, prior)
				outcome := schema.SkillActivationOutcome{
					SessionID:    s.id,
					InvocationID: invocation.InvocationID,
					Identity:     identity,
					Activation:   &activation,
					Status:       "pending",
				}
				previousIdentity := prior.Identity
				previousControls := prior.Controls
				outcome.PreviousIdentity = &previousIdentity
				outcome.PreviousControls = &previousControls
				batch.Items = append(batch.Items, item)
				outcomes = append(outcomes, outcome)
			}
		default:
			summary, diagnostics := s.skillInventorySummary(ctx)
			if len(summary) == 0 {
				s.mu.Lock()
				skillstate.ConsumeReminder(s.skills.Lifecycle(), publicationID)
				s.mu.Unlock()
				consumedReminders++
				continue
			}
			s.mu.Lock()
			revision := s.skills.Lifecycle().Revision
			s.mu.Unlock()
			turn, content, err := skillstate.BuildReloadReminder(s.skillHost(), revision, receipt, summary, diagnostics, s.canInstructTool("use_skill"))
			if err != nil {
				return nil, nil, 0, err
			}
			live, persisted := turn, turn
			live.SkillState = live.SkillState.Clone()
			persisted.SkillState = persisted.SkillState.Clone()
			if err := s.skillHost().AppendTurnDurably(live, persisted, func() {
				skillstate.ConsumeReminder(s.skills.Lifecycle(), publicationID)
			}); err != nil {
				s.emit(delivery.WarningDataFromError("recording the post-compaction skill reminder failed", err))
				return nil, nil, 0, fmt.Errorf("recording the post-compaction skill reminder: %w", err)
			}
			stagedTokens += skillstate.ReloadTurnTokens(content)
			consumedReminders++
		}
	}
	if consumedReminders > 0 {
		if err := s.saveMeta(); err != nil {
			s.emit(delivery.WarningDataFromError("persisting the compaction skill reminder consumption failed", err))
			return nil, nil, 0, err
		}
	}
	return batch, outcomes, stagedTokens, nil
}

func (s *Session) admitCompactedSkillReloads(ctx context.Context, profile *provider.Profile, budget *llm.TokenBudget, stagedInputTokens int, batch *skillstate.Batch, outcomes []schema.SkillActivationOutcome) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if batch == nil {
		return nil
	}
	window := 0
	if profile != nil {
		window = profile.ContextWindowSize()
	}
	budget.InputTokens += stagedInputTokens
	pendingNotifications := 0
	for _, item := range batch.Items {
		pendingNotifications += skillstate.NotificationReserve(skillstate.Identity(item).Name)
	}
	plan := skillstate.PlanReloads(outcomes)
	for _, item := range batch.Items {
		if err := ctx.Err(); err != nil {
			return err
		}
		identity := skillstate.Identity(item)
		pendingNotifications -= skillstate.NotificationReserve(identity.Name)
		outcome := plan.Stage(item, s.skillContentInLiveHistory(identity), budget, window, pendingNotifications)
		if outcome == nil || skillstate.OutcomeRecorded(s.historyCopy(), outcome.InvocationID) {
			continue
		}
		var notice string
		if outcome.Status == "already_present" {
			notice = skillstate.ReuseNotification(identity.Name)
		} else {
			notice = skillstate.ContextBudgetNotification(identity.Name)
		}
		if err := s.recordSkillReloadNotification(notice, *outcome, nil); err != nil {
			return err
		}
		budget.InputTokens += skillstate.ReloadTurnTokens(notice)
	}
	if err := func() error {
		s.metaSaveMu.Lock()
		defer s.metaSaveMu.Unlock()
		s.mu.Lock()
		admission := skillstate.AdmitReloads(s.skills.Lifecycle(), outcomes, plan.Obligations)
		s.mu.Unlock()
		if admission == nil {
			return nil
		}
		err := s.autoSaveMetaLocked()
		if err != nil {
			s.mu.Lock()
			admission.Rollback(s.skills.Lifecycle())
			s.mu.Unlock()
		}
		return err
	}(); err != nil {
		s.emit(delivery.WarningDataFromError("persisting the compacted skill reload admission failed", err))
		return err
	}
	for _, carrier := range plan.Carriers {
		if err := s.skills.RecordCarrierDurably(s.skillHost(), carrier, carrier); err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) skillContentInLiveHistory(identity schema.SkillContentIdentity) bool {
	return skillstate.ContentInTurns(s.skillHost().HydrateHistory(s.historyCopy()), identity)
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
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.skills.InventorySnapshot()
}

func (s *Session) advertisedSkillInventory() map[string]schema.SkillInventoryEntry {
	avail := s.skillAvailability()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.skills.AdvertisedInventory(avail)
}

func commandInputRecordFromQueued(input queuedInput) *schema.CommandInputRecord {
	if len(input.CommandNames) == 0 {
		return nil
	}
	return &schema.CommandInputRecord{OriginalText: input.Text, Names: append([]string(nil), input.CommandNames...)}
}

// prepareSelectedCommands accepts only exact catalog keys. The complete list
// resolves before any installed plugin template can execute. Expansion is
// once per canonical command, with empty args, never over generated output.
func (s *Session) prepareSelectedCommands(ctx context.Context, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	owner := queuedClientMutationFromContext(ctx).ClientMutationID
	prepared := make(map[string]mutationstore.CommandPreparation)
	if owner != "" {
		for _, row := range s.clientMutations.CommandPreparations(owner) {
			prepared[row.Name] = row
		}
	}
	for _, name := range names {
		if row, ok := prepared[name]; ok {
			if row.State != "completed" {
				if row.State == "in_progress" {
					row.State = "uncertain"
					if err := s.clientMutations.SaveCommandPreparation(owner, row); err != nil {
						return nil, fmt.Errorf("selected command %q has an uncertain outcome, preserve evidence: %w", name, err)
					}
				}
				return nil, fmt.Errorf("selected command %q has an uncertain outcome, not re-executed", name)
			}
			continue
		}
		if _, ok := s.plugins.commands[name]; !ok {
			return nil, fmt.Errorf("selected command %q is unavailable", name)
		}
	}
	seen := make(map[string]bool, len(names))
	var bodies []string
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true
		if row, ok := prepared[name]; ok {
			bodies = append(bodies, row.Body)
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cmd := s.plugins.commands[name]
		var body string
		if cmd.Source == "plugin" {
			if owner != "" {
				if err := s.clientMutations.SaveCommandPreparation(owner, mutationstore.CommandPreparation{Name: name, State: "in_progress"}); err != nil {
					return nil, fmt.Errorf("persist selected command %q before expansion: %w", name, err)
				}
			}
			var err error
			body, err = command.Expand(ctx, cmd.Body, "", s.currentEnv())
			if err == nil {
				err = ctx.Err()
			}
			if err != nil {
				return nil, fmt.Errorf("expand selected command %q: %w", name, err)
			}
		} else {
			body = command.ExpandArgs(cmd.Body, "")
		}
		if owner != "" {
			if err := s.clientMutations.SaveCommandPreparation(owner, mutationstore.CommandPreparation{Name: name, State: "completed", Body: body}); err != nil {
				return nil, fmt.Errorf("persist selected command %q completion, outcome uncertain until durable evidence is confirmed: %w", name, err)
			}
		}
		bodies = append(bodies, body)
	}
	return bodies, nil
}

// slashInputResult is the explicit internal outcome of slash expansion, so a
// known skill failure cannot silently fall through to ordinary chat input.
//
// Text is the input the turn should carry: the ORIGINAL user text for skill
// routes (rendered instructions attach as separately identifiable typed
// context), the expanded command body for ordinary commands, and the unchanged
// input for anything not handled. Handled reports whether this expansion owns
// the input. Selection records the typed user selection for skill routes.
// Activations carries the prepared batch awaiting final dispatch admission.
// Err is the visible failure of a known skill route; when set, the caller
// records the failed input and dispatches no dependent work.
type slashInputResult struct {
	Text        string
	Handled     bool
	Selection   *schema.SkillInputRecord
	Activations *skillstate.Batch
	Err         error
}

// expandSlashCommand checks whether input invokes a loaded slash command or
// skill. Ordinary command expansion keeps its existing behavior (body as
// replacement input). A skill route resolves against the full catalog
// (hidden-but-authorized names stay resolvable), prepares the activation
// through the shared loader/renderer, and keeps the original input as the
// turn's text. Anything else (plain chat text, or a "/"-prefixed word that
// names no loaded command or skill, e.g. a client-side-only UI command like
// /model) is returned unhandled so the caller leaves input untouched and it
// flows on as ordinary text.
func (s *Session) expandSlashCommand(ctx context.Context, input string) slashInputResult {
	trimmed := strings.TrimSpace(input)
	if !strings.HasPrefix(trimmed, "/") {
		return slashInputResult{Text: input}
	}
	commandInput := strings.TrimLeftFunc(trimmed[1:], unicode.IsSpace)
	name := commandInput
	args := ""
	if i := strings.IndexFunc(commandInput, unicode.IsSpace); i >= 0 {
		name, args = commandInput[:i], strings.TrimSpace(commandInput[i:])
	}
	if name == "" {
		return slashInputResult{Text: input}
	}
	cmd, cmdErr := plugin.ResolveCommand(s.plugins.commands, name)
	if errors.Is(cmdErr, plugin.ErrAmbiguousCommand) {
		// Two plugins define this bare name: report the candidates rather than
		// guess, like an ambiguous skill suffix. The qualified form disambiguates.
		return slashInputResult{Text: input, Handled: true, Err: cmdErr}
	}
	if cmdErr == nil {
		if cmd.Source != "plugin" {
			// Evener-wide commands expand inert: arguments substitute as text,
			// nothing executes or reads (docs/skills.md).
			return slashInputResult{Text: command.ExpandArgs(cmd.Body, args), Handled: true}
		}
		expanded, err := command.Expand(ctx, cmd.Body, args, s.currentEnv())
		if err != nil {
			// A genuine Expand failure (as opposed to "not a plugin command",
			// handled above) must not fail silently: without this, the user's
			// "/name args" was submitted to the model as literal text with no
			// indication their command never expanded. Still fall back to that
			// literal-text submission (unhandled) — surfacing the failure doesn't
			// mean blocking the input — but now with a visible warning.
			s.emit(events.WarningData{
				Message: fmt.Sprintf("expanding slash command /%s failed: %v", name, err),
			})
			return slashInputResult{Text: input}
		}
		return slashInputResult{Text: expanded, Handled: true}
	}

	descriptor, resolveErr := s.skills.Catalog().Resolve(name)
	if resolveErr != nil {
		var resolution *skill.ResolutionError
		if errors.As(resolveErr, &resolution) && resolution.Kind == "ambiguous" {
			// A known but ambiguous suffix is a visible activation failure that
			// reports candidates, never a silent ordinary chat message.
			return slashInputResult{Text: input, Handled: true, Err: resolveErr}
		}
		return slashInputResult{Text: input}
	}

	// A genuine user leading slash: construct the invocation from trusted
	// call-site provenance. The invocation identity is the session's own
	// monotonically persisted operation identity, never a client field.
	invocationID, err := s.mintSkillOperationID()
	if err != nil {
		return slashInputResult{Text: input, Handled: true, Err: err}
	}
	invocation := skillstate.Invocation{
		Name:          descriptor.CatalogName,
		Route:         "user_slash",
		InvocationID:  invocationID,
		AtomicGroupID: invocationID,
	}
	batch, err := s.prepareSkillActivations(ctx, []skillstate.Invocation{invocation})
	selection := &schema.SkillInputRecord{
		OriginalText:  input,
		Arguments:     args,
		Names:         []string{descriptor.CatalogName},
		AtomicGroupID: invocationID,
	}
	skillstate.RecordPreparedSelection(selection, batch)
	return slashInputResult{
		Text:        input,
		Handled:     true,
		Activations: batch,
		Err:         err,
		Selection:   selection,
	}
}

const coordinatorWorkflowPluginName = "coordinator-workflow"

func exposedAgentCatalogKey(lp plugin.Instance, rawKey string, agent plugin.Agent) string {
	if lp.Manifest.Name == coordinatorWorkflowPluginName {
		return agent.Name
	}
	return rawKey
}

// pluginState groups plugin artifacts, slash commands, agents, base-layer MCP
// configs, and load-time diagnostics owned by a Session.
type pluginState struct {
	loaded                []plugin.Instance
	pendingEvents         []events.PluginLoadedData
	commands              map[string]plugin.Command
	agents                map[string]plugin.Agent
	mcpConfigs            []mcpconfig.ServerConfig
	unsupportedHookEvents map[plugin.HookEvent]bool
}

// initMCP discovers and connects to configured MCP servers through s.mcp.
func (s *Session) initMCP() error {
	env := s.currentEnv()
	return s.mcp.Init(mcp.InitConfig{
		Env:                         env,
		ConfigFiles:                 s.cfg.mcpConfigFiles(env),
		Inline:                      s.cfg.MCPInline,
		PriorProjectEvidence:        s.cfg.StartupMCPProjectEvidence,
		SandboxedWithoutLaunchTrust: s.mcpProjectLayerIsSandboxedWithoutLaunchTrust(env),
		HostNetworkDisabled:         s.mcpHostNetworkDisabled(env),
		ApproveProjectMCP:           s.cfg.ApproveProjectMCP,
		StartupWarnings:             s.cfg.StartupWarnings,
		PluginMCPConfigs:            s.plugins.mcpConfigs,
		OAuthStoreRoot:              s.cfg.MCPOAuthStoreRoot,
		HTTPClient:                  s.httpClient,
		SandboxWrapper:              s.sandboxWrapper(),
		Registry:                    s.reg,
		OnReconnect: func(name string) {
			s.emitDiagnosticWarning(mcp.ReconnectRecoveryWarning(name))
		},
	})
}

func (s *Session) mcpProjectLayerIsSandboxedWithoutLaunchTrust(env execenv.ExecutionEnvironment) bool {
	if !s.isSubagentSession() {
		return false
	}
	if !sandbox.ModeIsOff(s.cfg.Sandbox) {
		return true
	}
	return delegatebox.SnapshotFromEnv(env) != nil
}

func (s *Session) mcpHostNetworkDisabled(env execenv.ExecutionEnvironment) bool {
	if le, ok := env.(*execenv.LocalExecutionEnvironment); ok && le.Sandbox != nil && le.Sandbox.Enforced() {
		return !le.Sandbox.Network
	}
	if s.cfg.SandboxNet != nil {
		return !*s.cfg.SandboxNet
	}
	return false
}

// retryFailedMCP redials MCP servers whose initial connect failed and folds
// tools that pass this session's tool policy into the live registry and caches.
func (s *Session) retryFailedMCP(ctx context.Context) {
	if s == nil || !s.mcp.HasManager() {
		return
	}
	recovered := s.mcp.RetryFailed(ctx, s.reg)
	if len(recovered) == 0 {
		return
	}
	s.mu.Lock()
	effective := effectiveChildToolCeiling(s.cfg.spawn.toolNameCeiling, s.cfg.spawn.ceilingReachabilityExcluded, s.reg)
	notices := s.mcp.ApplyRecoveredTools(s.reg, recovered, func(name string) bool {
		return s.hubToolDeniedAgainst(effective, name)
	})
	s.rebuildToolDefsCache()
	promptWarning, _ := s.refreshSystemPromptCache(s.env) // already holding s.mu; currentEnv() would deadlock
	s.mu.Unlock()
	s.mcp.MarkRecovered()
	s.reportPromptRenderFailure(promptWarning)
	for _, notice := range notices {
		s.emitDiagnosticWarning(notice)
	}
	if len(notices) > 0 {
		s.emit(events.ToolInventoryData{Tools: s.sessionToolInfos()})
	}
}

func (s *Session) applyAgentRolePromptOverride() {
	if strings.TrimSpace(s.cfg.spawn.rolePromptOverride) != "" {
		return
	}
	agentName := strings.TrimSpace(s.cfg.AgentName)
	if agentName == "" {
		return
	}
	agent, ok := s.plugins.agents[agentName]
	if !ok || agent.PluginName == "builtin" {
		return
	}
	if prompt := strings.TrimSpace(agent.SystemPrompt); prompt != "" {
		s.cfg.spawn.rolePromptOverride = prompt
	}
}

// initPlugins loads configured plugin components, merging agents and hooks into
// the session. Skills are selected independently before full component loading.
// Fires SessionStart hooks after setup when requested.
func (s *Session) initPlugins(sessionStartKind plugin.SessionStartKind, runSessionStartHooks bool) error {
	if len(s.cfg.PluginDirs) == 0 {
		return nil
	}

	plugins := s.loadPluginsFailSoft(s.cfg.PluginDirs)

	s.plugins.loaded = plugins

	runner := hooks.NewRunner(s.client, s.profile.Model())
	runner.AdapterTimeout = s.providerAdapterTimeout()
	runner.SetSandboxWrapper(s.sandboxWrapper())
	allAgents := map[string]plugin.Agent{}

	for _, p := range plugins {
		for rawKey, agent := range p.Agents {
			allAgents[exposedAgentCatalogKey(p, rawKey, agent)] = agent
		}
		s.pendingHookWarnings = append(s.pendingHookWarnings, commandUnenforcedFieldWarnings(p)...)
		for _, skipped := range p.SkippedComponents {
			s.pendingHookWarnings = append(s.pendingHookWarnings, events.WarningData{
				Source:     "plugin",
				Title:      "plugin " + skipped.Kind + " skipped",
				Message:    skipped.File + ": " + skipped.Reason,
				PluginName: p.Manifest.Name,
			})
		}
		for event, eventHooks := range p.Hooks {
			runner.Add(event, eventHooks...)
		}

		// Accumulate recognized-but-unsupported events for AppWire diagnostics and
		// queue a loud warning per event: a plugin author who declares a hook for a
		// reserved event evener does not fire yet gets a visible signal, not silence.
		unsupported := make([]string, 0, len(p.UnsupportedHooks))
		for event := range p.UnsupportedHooks {
			if s.plugins.unsupportedHookEvents == nil {
				s.plugins.unsupportedHookEvents = make(map[plugin.HookEvent]bool)
			}
			s.plugins.unsupportedHookEvents[event] = true
			unsupported = append(unsupported, string(event))
		}
		slices.Sort(unsupported)
		for _, event := range unsupported {
			s.pendingHookWarnings = append(s.pendingHookWarnings, events.WarningData{
				Source:     "hooks",
				Title:      "unsupported hook event",
				Message:    plugin.UnsupportedHookEventWarning(p.Manifest.Name, event),
				PluginName: p.Manifest.Name,
				EventName:  event,
			})
		}

		// Queue a loud warning per UNKNOWN event name: not a recognized Claude or
		// evener event (likely a typo), so the hook will never fire. This is the
		// headline diagnostic — an unknown event must never fail silently.
		unknown := slices.Sorted(maps.Keys(p.UnknownHooks))
		for _, event := range unknown {
			s.pendingHookWarnings = append(s.pendingHookWarnings, events.WarningData{
				Source:     "hooks",
				Title:      "unknown hook event",
				Message:    plugin.UnknownHookEventWarning(p.Manifest.Name, event),
				PluginName: p.Manifest.Name,
				EventName:  event,
			})
		}

		// Queue a loud warning per handler whose type is reserved/unsupported
		// (http/mcp_tool/agent/other — anything but command/prompt). The parser
		// keeps these handlers in p.Hooks, but runHook's dispatch skips them
		// silently; without this they would be a silent no-op. Done once at load
		// (not per dispatch) and via the diagnostic warning path, so it never
		// fires the Notification hook.
		s.pendingHookWarnings = append(s.pendingHookWarnings, unsupportedHandlerTypeWarnings(p)...)

		s.plugins.mcpConfigs = append(s.plugins.mcpConfigs, p.MCPConfigs...)
		for _, w := range p.MCPConfigWarnings {
			s.mcp.AppendPendingWarnings(events.WarningData{
				Source: "mcp", Title: "MCP server unavailable", Message: w, PluginName: p.Manifest.Name,
			})
		}

		s.plugins.pendingEvents = append(s.plugins.pendingEvents, events.PluginLoadedData{
			Name:           p.Manifest.Name,
			Dir:            p.Dir,
			SkillCount:     len(p.Skills),
			AgentCount:     len(p.Agents),
			MCPCount:       len(p.MCPConfigs),
			ManifestFlavor: p.ManifestFlavor,
			ManifestPath:   p.ManifestPath,
		})
		s.logPluginLoadDiag(p)
	}

	// Inspect every registered matcher ONCE at load time. An invalid-regex
	// matcher gets a single loud diagnostic here; MatchHooks then skips it
	// silently at dispatch (no per-tool-call storm, and no dispatch-time
	// EventWarning that would recurse through the Notification hook). A
	// tool-event matcher written in Claude's mcp__<server>__<tool> form is
	// diagnosed here too: it names a target no dispatch produces, because
	// matchers see the registered <server>__<tool> name. Either way the hook
	// still registers and loads — a diagnostic is a recovery aid, not a refusal.
	for _, d := range runner.Validate() {
		s.pendingHookWarnings = append(s.pendingHookWarnings, events.WarningData{
			Source:     "hooks",
			Title:      d.Title,
			Message:    d.Message,
			PluginName: d.PluginName,
			EventName:  d.Event,
		})
	}

	s.installRunnerEventCallback(runner)
	s.hookRunner = runner
	// Merge plugin agents on top of built-in agents (plugin agents win on conflict).
	maps.Copy(s.plugins.agents, allAgents)

	if sessionStartKind == plugin.SessionStartKindResume {
		s.deferSessionStartHooks(sessionStartKind)
		return nil
	}
	if !runSessionStartHooks {
		return nil
	}
	s.runSessionStartHooks(sessionStartKind)
	return nil
}

// loadPluginsFailSoft loads each plugin directory independently so one broken
// or duplicate-named plugin cannot brick session initialization. This matters
// beyond the CLI's own pre-validation (internal/plugins.Manager.
// ResolveForLaunch, which dry-run validates and dedups the registry-enabled
// dirs before they ever reach here): resume replays a PluginDirs list
// persisted in the session's ConfigSnapshot, which can name a plugin that was
// edited, broken, or uninstalled since the session started, bypassing that
// CLI-side gate entirely. This calls the shared plugin.LoadAllFailSoft and turns
// each skip into a queued warning (delivered through the normal SESSION_START
// warning stream, see emitSessionStartEnvelope) instead of aborting.
func (s *Session) loadPluginsFailSoft(dirs []string) []plugin.Instance {
	plugins, skipped := plugin.LoadAllFailSoft(dirs)
	for _, sk := range skipped {
		title := "broken plugin skipped"
		if sk.Name != "" {
			title = "duplicate plugin skipped"
		}
		s.pendingHookWarnings = append(s.pendingHookWarnings, events.WarningData{
			Source:     "plugin",
			Title:      title,
			Message:    sk.Reason,
			PluginName: sk.Name,
		})
	}
	return plugins
}

// Pending resume SessionStart hook state has two valid paths:
//
//   - ordinary resume: pending kind -> user-turn hook run/delivery -> clear;
//   - deferred restore side effects: pending kind -> in-flight restore run ->
//     captured result -> user-turn delivery -> clear.
//
// While restore execution is in flight, user turns wait for the captured result
// instead of running the same hook again. Cancellation while waiting leaves the
// pending state intact for a later accepted user turn.
func (s *Session) deferSessionStartHooks(kind plugin.SessionStartKind) {
	if s == nil || kind == "" {
		return
	}
	k := kind
	s.mu.Lock()
	s.pendingSessionStartKind = &k
	s.pendingSessionStartResult = nil
	s.pendingSessionStartInFlight = false
	s.ensurePendingSessionStartCondLocked()
	s.mu.Unlock()
}

func (s *Session) ensurePendingSessionStartCondLocked() *sync.Cond {
	if s.pendingSessionStartCond == nil {
		s.pendingSessionStartCond = sync.NewCond(&s.mu)
	}
	return s.pendingSessionStartCond
}

func (s *Session) drainPendingSessionStartHooksForUserTurn(ctx context.Context) {
	result, kind, haveResult, shouldRun := s.pendingSessionStartForUserTurn(ctx)
	if !haveResult && !shouldRun {
		return
	}
	if shouldRun {
		result = s.runSessionStartHooksWithContext(ctx, kind)
	}
	s.deliverSessionStartHookResultForUserTurn(result)
}

func (s *Session) pendingSessionStartForUserTurn(ctx context.Context) (hooks.RunResult, plugin.SessionStartKind, bool, bool) {
	if s == nil {
		return hooks.RunResult{}, "", false, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var stopAfterFunc func() bool
	// Cleanup runs once at return; the AfterFunc itself is registered lazily on
	// the first wait below. Hoisted out of the loop so the defer can't accumulate.
	defer func() {
		if stopAfterFunc != nil {
			stopAfterFunc()
		}
	}()
	for s.pendingSessionStartInFlight && s.pendingSessionStartKind != nil && s.pendingSessionStartResult == nil {
		if err := ctx.Err(); err != nil {
			return hooks.RunResult{}, "", false, false
		}
		if stopAfterFunc == nil {
			stopAfterFunc = context.AfterFunc(ctx, func() {
				s.mu.Lock()
				if s.pendingSessionStartCond != nil {
					s.pendingSessionStartCond.Broadcast()
				}
				s.mu.Unlock()
			})
		}
		if s.pendingSessionStartWaitEntered != nil {
			s.pendingSessionStartWaitEntered()
		}
		s.ensurePendingSessionStartCondLocked().Wait()
	}
	if ctx.Err() != nil {
		return hooks.RunResult{}, "", false, false
	}
	if s.pendingSessionStartResult != nil {
		result := *s.pendingSessionStartResult
		s.pendingSessionStartResult = nil
		s.pendingSessionStartKind = nil
		s.pendingSessionStartInFlight = false
		return result, "", true, false
	}
	if s.pendingSessionStartKind == nil {
		return hooks.RunResult{}, "", false, false
	}
	kind := *s.pendingSessionStartKind
	s.pendingSessionStartKind = nil
	s.pendingSessionStartResult = nil
	s.pendingSessionStartInFlight = false
	return hooks.RunResult{}, kind, false, true
}

func (s *Session) deliverSessionStartHookResultForUserTurn(result hooks.RunResult) {
	for _, m := range result.ModelContext {
		s.appendSteeringTurn(wrapHookContext(m), events.SteeringKindHookContext)
	}
	for _, m := range result.UserMessages {
		s.deliverHookUserMessage(m)
	}
	s.recordSessionStartStop(result)
}

func (s *Session) runPendingSessionStartHooksForRestoreSideEffects(ctx context.Context) {
	kind, ok := s.beginPendingSessionStartHooksForRestoreSideEffects()
	if !ok {
		return
	}
	result := s.runSessionStartHooksWithContext(ctx, kind)
	s.finishPendingSessionStartHooksForRestoreSideEffects(kind, result)
}

func (s *Session) beginPendingSessionStartHooksForRestoreSideEffects() (plugin.SessionStartKind, bool) {
	if s == nil {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingSessionStartKind == nil || s.pendingSessionStartResult != nil || s.pendingSessionStartInFlight {
		return "", false
	}
	s.pendingSessionStartInFlight = true
	s.ensurePendingSessionStartCondLocked()
	return *s.pendingSessionStartKind, true
}

func (s *Session) finishPendingSessionStartHooksForRestoreSideEffects(kind plugin.SessionStartKind, result hooks.RunResult) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.pendingSessionStartKind != nil && *s.pendingSessionStartKind == kind && s.pendingSessionStartResult == nil {
		stored := result
		s.pendingSessionStartResult = &stored
	}
	s.pendingSessionStartInFlight = false
	if s.pendingSessionStartCond != nil {
		s.pendingSessionStartCond.Broadcast()
	}
	s.mu.Unlock()
}

func (s *Session) runSessionStartHooks(sessionStartKind plugin.SessionStartKind) {
	s.deliverSessionStartHookResult(s.runSessionStartHooksWithContext(context.Background(), sessionStartKind))
}

func (s *Session) deliverSessionStartHookResult(result hooks.RunResult) {
	if s.cfg.ToolsOnly {
		s.mu.Lock()
		for _, m := range result.ModelContext {
			if wrapped := wrapHookContext(m); strings.TrimSpace(wrapped) != "" {
				s.externalStartupContext = append(s.externalStartupContext, wrapped)
			}
		}
		if result.Stopped {
			s.externalStartupStop = s.hookStopText(result.StopReason, "SessionStart hook stopped this session")
		}
		s.mu.Unlock()
		for _, m := range result.UserMessages {
			s.deliverHookUserMessage(m)
		}
		s.recordSessionStartStop(result)
		return
	}
	for _, m := range result.ModelContext {
		if err := s.deliverHookContext(m); err != nil {
			s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("steering admission failed: %v", err)})
		}
	}
	for _, m := range result.UserMessages {
		s.deliverHookUserMessage(m)
	}
	s.recordSessionStartStop(result)
}

// recordSessionStartStop carries a SessionStart hook's continue:false to the
// first turn, which ends before its model request. Sessions still exist without
// one: the startup dispatch runs during init, before any turn, so the reason is
// delivered here and the flag is read by the next turn to start.
func (s *Session) recordSessionStartStop(result hooks.RunResult) {
	if !result.Stopped {
		return
	}
	reason := s.hookStopText(result.StopReason, "SessionStart hook stopped this session")
	s.deliverHookUserMessage(reason)
	s.mu.Lock()
	s.sessionStartHookStop = reason
	s.mu.Unlock()
}

func (s *Session) runSessionStartHooksWithContext(ctx context.Context, sessionStartKind plugin.SessionStartKind) hooks.RunResult {
	if s == nil || s.hookRunner == nil {
		return hooks.RunResult{}
	}
	result := s.hookRunner.RunSessionStartFor(s.apiLogContext(ctx), s.hookInput(plugin.HookSessionStart), sessionStartKind)
	s.logSessionStartHookDispatch(sessionStartKind, len(result.ModelContext)+len(result.UserMessages))
	return result
}

// logPluginLoadDiag records, per loaded plugin, which manifest flavor was
// selected (.claude-plugin vs .codex-plugin) and the exact manifest path. A
// plugin loading from the codex flavor on evener is the signal behind the
// resume-reinjection bug, so it is surfaced at load time, not inferred later.
func (s *Session) logPluginLoadDiag(p plugin.Instance) {
	if s == nil || s.stateDir == "" {
		return
	}
	entry := sessionlog.SessionLogEntry{
		Kind:    "advisory",
		Action:  "plugin_loaded",
		Summary: fmt.Sprintf("plugin loaded: name=%s flavor=%s manifest=%s", p.Manifest.Name, p.ManifestFlavor, p.ManifestPath),
		Outcome: "success",
	}
	logPath := schema.SessionLogPath(s.stateDir, s.id)
	_ = sessionlog.AppendEntry(logPath, entry)
}

// logSessionStartHookDispatch records every SessionStart hook dispatch to the
// session log so the suspected re-injection — SessionStart hooks firing again
// when an existing session is resumed/restarted — can be caught from live data.
// A dispatch that delivers any context to a session that already carries history
// is the anomaly: on a true resume the kind is "resume", which startup-only
// matchers (startup|clear|compact) must not match, so delivered should be 0.
// The entry is tagged outcome=failure in that case so it greps out of the noise.
//
// The history it weighs is conversation, counted by conversationSignals,
// never the raw length of s.history. A dispatch seeds a HOOK_COMPLETED turn per
// hook it runs (the runner's HookEnd callback records them before
// RunSessionStartFor returns), so a detector reading raw history would count its
// own dispatch as prior history and flag every fresh session that runs a
// SessionStart hook — the dilution kata 6p54 was filed for.
func (s *Session) logSessionStartHookDispatch(kind plugin.SessionStartKind, delivered int) {
	if s == nil || s.stateDir == "" {
		return
	}
	k := strings.TrimSpace(string(kind))
	if k == "" {
		k = string(plugin.SessionStartKindStartup)
	}
	historyTurns, modelResponses := s.conversationSignals()
	outcome := "success"
	var failures []string
	if delivered > 0 && (historyTurns > 0 || modelResponses > 0) {
		outcome = "failure"
		failures = append(failures, fmt.Sprintf(
			"SessionStart hooks re-injected: kind=%s delivered=%d on a session with prior history (historyTurns=%d modelResponses=%d) — a resume/restart should pass kind=resume and deliver 0",
			k, delivered, historyTurns, modelResponses))
	}
	entry := sessionlog.SessionLogEntry{
		Kind:     "advisory",
		Action:   "session_start_hooks",
		Summary:  fmt.Sprintf("SessionStart hooks dispatched: kind=%s delivered=%d historyTurns=%d modelResponses=%d", k, delivered, historyTurns, modelResponses),
		Outcome:  outcome,
		Failures: failures,
	}
	logPath := schema.SessionLogPath(s.stateDir, s.id)
	_ = sessionlog.AppendEntry(logPath, entry)
}

// supportedHookHandlerTypes is the set of handler "type" values evener actually
// executes. Everything else (http, mcp_tool, agent, …) is reserved and skipped.
// Must stay in sync with the dispatch-side hooks.supportedHandlerTypes / runHook
// type switch; both list exactly "command" and "prompt".
var supportedHookHandlerTypes = map[string]bool{
	"command": true,
	"prompt":  true,
}

// unsupportedHandlerTypeWarnings builds one diagnostic per registered hook whose
// handler type is reserved/unsupported (not command or prompt), in deterministic
// event/group/handler order. These handlers parse and survive in p.Hooks but are
// skipped silently at dispatch; the warning names the plugin, event, and type so
// the no-op is visible. It carries names/reasons only — no hook payload.
func unsupportedHandlerTypeWarnings(p plugin.Instance) []events.WarningData {
	eventNames := make([]string, 0, len(p.Hooks))
	for event := range p.Hooks {
		eventNames = append(eventNames, string(event))
	}
	slices.Sort(eventNames)

	var out []events.WarningData
	for _, event := range eventNames {
		for _, h := range p.Hooks[plugin.HookEvent(event)] {
			if supportedHookHandlerTypes[h.Type] {
				continue
			}
			out = append(out, events.WarningData{
				Source:     "hooks",
				Title:      "unsupported hook handler type",
				Message:    unsupportedHandlerTypeWarning(p.Manifest.Name, event, h.Type),
				PluginName: p.Manifest.Name,
				EventName:  event,
			})
		}
	}
	return out
}

// unsupportedHandlerTypeWarning builds the load-time warning text for a hook
// handler whose type evener does not execute (http/mcp_tool/agent/other). It names
// the plugin, event, and the reserved type only; no hook payload or secret.
func unsupportedHandlerTypeWarning(pluginName, event, handlerType string) string {
	shown := handlerType
	if shown == "" {
		shown = "(empty)"
	}
	return fmt.Sprintf(
		"plugin %q declares a %q-type handler for %s, which is a reserved/unsupported handler type (evener runs only \"command\" and \"prompt\"); this handler will not run",
		pluginName, shown, event)
}

// commandUnenforcedFieldWarnings warns at load time about each plugin
// command that requests a model or tool restriction. These fields leave
// the session's model and tool permissions unchanged.
func commandUnenforcedFieldWarnings(p plugin.Instance) []events.WarningData {
	names := slices.Sorted(maps.Keys(p.Commands))

	var out []events.WarningData
	for _, name := range names {
		cmd := p.Commands[name]
		var fields []string
		if cmd.Model != "" {
			fields = append(fields, "a model override")
		}
		if len(cmd.AllowedTools) > 0 {
			fields = append(fields, "an allowed-tools restriction")
		}
		if len(fields) == 0 {
			continue
		}
		out = append(out, events.WarningData{
			Source:     "plugin",
			Code:       events.WarningCodePluginCompatibility,
			Title:      "unenforced command override",
			Message:    fmt.Sprintf("plugin %q command %q declares %s, which evener does not yet enforce per-turn; it runs with the session's default model and tools", p.Manifest.Name, cmd.Name, strings.Join(fields, " and ")),
			PluginName: p.Manifest.Name,
		})
	}
	return out
}
