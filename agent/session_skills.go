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
	"primeradiant.com/evener/agent/internal/sysmsg"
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

func (h sessionSkillHost) SaveMeta() error { return h.s.saveMeta() }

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
