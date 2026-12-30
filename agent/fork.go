package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

// ForkOption configures optional overrides when branching a session via
// ForkSession, ForkSessionAtUserTurn, AsideSession, or AsideSessionWithConfig.
type ForkOption func(*forkOptions)

type forkModelOverride struct {
	profileID string
	model     string
}

type forkOptions struct {
	modelOverride *forkModelOverride
	childID       string
}

// WithForkChildID creates the child under an ID the caller chose, so that a
// caller interrupted here can tell afterwards whether this child was finished:
// it is once its session meta exists. Files an unfinished earlier attempt left
// under the ID are replaced; a finished child is never overwritten.
func WithForkChildID(id string) ForkOption {
	return func(o *forkOptions) {
		o.childID = id
	}
}

// WithForkModel overrides the child session's persisted provider profile and
// model instead of inheriting the parent's.
func WithForkModel(profileID, model string) ForkOption {
	return func(o *forkOptions) {
		o.modelOverride = &forkModelOverride{profileID: profileID, model: model}
	}
}

func resolveForkOptions(opts []ForkOption) (forkOptions, error) {
	var resolved forkOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&resolved)
		}
	}
	if resolved.modelOverride != nil {
		resolved.modelOverride.profileID = strings.TrimSpace(resolved.modelOverride.profileID)
		resolved.modelOverride.model = strings.TrimSpace(resolved.modelOverride.model)
		if resolved.modelOverride.profileID == "" && resolved.modelOverride.model == "" {
			resolved.modelOverride = nil
		} else if resolved.modelOverride.profileID != "" && resolved.modelOverride.model == "" {
			return forkOptions{}, errors.New("fork model override requires model when profileID is set")
		}
	}
	return resolved, nil
}

// ErrDivergencePositionOutOfRange indicates a divergenceTurn that names no
// entry in the parent transcript: less than 1, or beyond the entry count.
// The hub maps it to appwire.InvalidParams rather than an internal error, so
// a client can tell "you named a bad item" apart from a hub failure.
var ErrDivergencePositionOutOfRange = errors.New("divergence position is out of range")

// ErrDivergencePositionNotUserInput indicates the entry at divergenceTurn is
// not a USER_INPUT entry, so no fork can diverge there. Mapped to
// appwire.InvalidParams for the same reason as ErrDivergencePositionOutOfRange.
var ErrDivergencePositionNotUserInput = errors.New("divergence position is not a USER_INPUT entry")

// divergenceEntryAt returns the entry divergenceTurn names in allEntries, or
// a wrapped ErrDivergencePositionOutOfRange / ErrDivergencePositionNotUserInput
// if it names none, or names one that is not USER_INPUT. Both ForkSession and
// ForkSessionAtUserTurn share this validation, so the two refusals are worded
// and classified identically regardless of which entry point a caller used.
func divergenceEntryAt(allEntries []transcript.Entry, divergenceTurn int) (transcript.Entry, error) {
	if divergenceTurn < 1 || divergenceTurn > len(allEntries) {
		return transcript.Entry{}, fmt.Errorf("%w: divergenceTurn %d, parent has %d entries", ErrDivergencePositionOutOfRange, divergenceTurn, len(allEntries))
	}
	entry := allEntries[divergenceTurn-1]
	if entry.Turn.Kind != schema.TurnUserInput {
		return transcript.Entry{}, fmt.Errorf("%w: entry at divergenceTurn %d is not a USER_INPUT turn (got %s)", ErrDivergencePositionNotUserInput, divergenceTurn, entry.Turn.Kind)
	}
	return entry, nil
}

// ForkSession creates a new session branched from a parent session at a given divergence turn.
//
// divergenceTurn is a 1-based index into the parent's full entry list (all turns, not
// just USER_INPUT). It copies the first (divergenceTurn-1) entries into a new child
// transcript, then appends the edited message as a new USER_INPUT turn at position
// divergenceTurn; the entry it replaces must itself be a USER_INPUT turn. The child gets
// its own fresh session ID and metadata pointing back to the parent.
//
// If parentForkLabel is non-empty, the parent's meta is updated with that label so the
// parent branch can be identified in session listings.
func ForkSession(stateDir, parentID string, divergenceTurn int, editedMessage, parentForkLabel string, opts ...ForkOption) (string, error) {
	return forkSessionFS(afero.NewOsFs(), stateDir, parentID, divergenceTurn, editedMessage, parentForkLabel, opts...)
}

// ForkSessionAtUserTurn creates a new session branched from a parent session at a
// given divergence turn WITHOUT appending a replacement message (issue #42).
//
// divergenceTurn is a 1-based index into the parent's full entry list (all turns,
// not just USER_INPUT) and must point at a USER_INPUT turn. The child transcript
// contains only the entries BEFORE that turn, so opening the fork never auto-runs
// anything: the original text of the diverging user message is returned to the
// caller, which hands it back to the user for editing and explicit submission.
//
// If parentForkLabel is non-empty, the parent's meta is updated with that label so
// the parent branch can be identified in session listings.
func ForkSessionAtUserTurn(stateDir, parentID string, divergenceTurn int, parentForkLabel string, opts ...ForkOption) (childID, originalInput string, err error) {
	return forkSessionAtUserTurnFS(afero.NewOsFs(), stateDir, parentID, divergenceTurn, parentForkLabel, opts...)
}

func forkSessionAtUserTurnFS(fs afero.Fs, stateDir, parentID string, divergenceTurn int, parentForkLabel string, opts ...ForkOption) (string, string, error) {
	if divergenceTurn < 1 {
		return "", "", fmt.Errorf("%w: divergenceTurn must be >= 1, got %d", ErrDivergencePositionOutOfRange, divergenceTurn)
	}
	resolvedOpts, err := resolveForkOptions(opts)
	if err != nil {
		return "", "", err
	}

	deps := defaultForkDeps()
	parentHeader, allEntries, err := readForkParent(fs, stateDir, parentID, deps.maxScanToken)
	if err != nil {
		return "", "", err
	}

	// The entry at the divergence position must be a USER_INPUT turn; its text
	// goes back to the caller instead of being written into the child.
	divergenceEntry, err := divergenceEntryAt(allEntries, divergenceTurn)
	if err != nil {
		return "", "", err
	}

	// Load parent meta — required for copying fields to the child.
	parentMeta, err := schema.LoadSessionMetaWithFS(fs, stateDir, parentID)
	if err != nil {
		return "", "", fmt.Errorf("load parent session meta: %w", err)
	}

	// The child gets only the prefix before the divergence turn, with nil
	// replacement turn (the aside pattern): opening the fork never auto-runs
	// the diverging message.
	childID, err := writeForkChild(fs, stateDir, parentID, parentHeader, parentMeta, allEntries[:divergenceTurn-1], divergenceTurn, nil, resolvedOpts, deps)
	if err != nil {
		return "", "", err
	}

	// Update the parent meta with the fork label if provided.
	if parentForkLabel != "" {
		parentMeta.ForkLabel = parentForkLabel
		if err := deps.saveMeta(fs, stateDir, parentMeta); err != nil {
			return "", "", fmt.Errorf("update parent session meta with fork label: %w", err)
		}
	}

	return childID, forkOriginalInput(divergenceEntry), nil
}

// ForkOriginalInput returns the user text at a parent session's divergence
// turn, as ForkSessionAtUserTurn returned it when it made the fork.
func ForkOriginalInput(stateDir, parentID string, divergenceTurn int) (string, error) {
	_, entries, err := readForkParent(afero.NewOsFs(), stateDir, parentID, transcript.DefaultMaxLineBytes)
	if err != nil {
		return "", err
	}
	entry, err := divergenceEntryAt(entries, divergenceTurn)
	if err != nil {
		return "", err
	}
	return forkOriginalInput(entry), nil
}

func forkOriginalInput(entry transcript.Entry) string {
	return apptranscript.UserFacingTextForTurn(entry.Turn.Message, len(entry.Turn.Files) > 0)
}

func forkSessionFS(fs afero.Fs, stateDir, parentID string, divergenceTurn int, editedMessage, parentForkLabel string, opts ...ForkOption) (string, error) {
	return forkSessionWithDeps(fs, stateDir, parentID, divergenceTurn, editedMessage, parentForkLabel, defaultForkDeps(), opts...)
}

func defaultForkDeps() forkSessionDeps {
	return forkSessionDeps{
		newWriter: func(fs afero.Fs, path string, header transcript.Header) (forkTranscriptWriter, error) {
			return transcript.NewWriterWithFS(fs, path, header)
		},
		saveMeta:     schema.SaveSessionMetaWithFS,
		maxScanToken: transcript.DefaultMaxLineBytes,
	}
}

type forkTranscriptWriter interface {
	Record(schema.Turn, transcript.RecordOptions) (transcript.Record, error)
	Close() error
}

type forkSessionDeps struct {
	newWriter    func(afero.Fs, string, transcript.Header) (forkTranscriptWriter, error)
	saveMeta     func(afero.Fs, string, schema.SessionMeta) error
	maxScanToken int
}

func forkSessionWithDeps(fs afero.Fs, stateDir, parentID string, divergenceTurn int, editedMessage, parentForkLabel string, deps forkSessionDeps, opts ...ForkOption) (string, error) {
	if divergenceTurn < 1 {
		return "", fmt.Errorf("%w: divergenceTurn must be >= 1, got %d", ErrDivergencePositionOutOfRange, divergenceTurn)
	}
	resolvedOpts, err := resolveForkOptions(opts)
	if err != nil {
		return "", err
	}

	parentHeader, allEntries, err := readForkParent(fs, stateDir, parentID, deps.maxScanToken)
	if err != nil {
		return "", err
	}

	// The entry at the divergence position must be a USER_INPUT turn.
	if _, err := divergenceEntryAt(allEntries, divergenceTurn); err != nil {
		return "", err
	}

	// Prefix is all entries before the divergence position.
	prefixEntries := allEntries[:divergenceTurn-1]

	// Load parent meta — required for copying fields to the child.
	parentMeta, err := schema.LoadSessionMetaWithFS(fs, stateDir, parentID)
	if err != nil {
		return "", fmt.Errorf("load parent session meta: %w", err)
	}

	childID, err := writeForkChild(fs, stateDir, parentID, parentHeader, parentMeta, prefixEntries, divergenceTurn, &editedMessage, resolvedOpts, deps)
	if err != nil {
		return "", err
	}

	// Update the parent meta with the fork label if provided.
	if parentForkLabel != "" {
		parentMeta.ForkLabel = parentForkLabel
		if err := deps.saveMeta(fs, stateDir, parentMeta); err != nil {
			return "", fmt.Errorf("update parent session meta with fork label: %w", err)
		}
	}

	return childID, nil
}

// readForkParent loads the parent transcript's header and full entry list.
// divergenceTurn indexing in ForkSession is 1-based into this entry list (all
// turns, not just USER_INPUT).
func readForkParent(fs afero.Fs, stateDir, parentID string, maxScanToken int) (transcript.Header, []transcript.Entry, error) {
	// Validate before joining parentID into a path: the transcript read below
	// happens before any meta load would catch an unsafe ID, so this is the
	// earliest point that can refuse it.
	if err := schema.ValidateSessionID(parentID); err != nil {
		return transcript.Header{}, nil, err
	}
	transcriptPath := schema.SessionTranscriptPath(stateDir, parentID)

	// Read the raw transcript lines so we can replay entry lines into the child.
	f, err := fs.Open(transcriptPath)
	if err != nil {
		if os.IsNotExist(err) {
			return transcript.Header{}, nil, fmt.Errorf("parent transcript not found for session %s", parentID)
		}
		return transcript.Header{}, nil, fmt.Errorf("open parent transcript: %w", err)
	}
	defer func() { _ = f.Close() }() // read-only handle; close error is immaterial

	var allEntries []transcript.Entry
	result, err := transcript.Scan(context.Background(), f, maxScanToken, func(_ []byte, entry transcript.Entry) error {
		allEntries = append(allEntries, entry)
		return nil
	})
	if err != nil {
		return transcript.Header{}, nil, fmt.Errorf("reading parent transcript: %w", err)
	}
	return result.Header, allEntries, nil
}

// writeForkChild writes the child transcript (prefix entries plus, when
// editedMessage is non-nil, a replacement USER_INPUT turn carrying that text)
// and saves the child meta. divergenceTurn is recorded in the child meta as
// the first turn unique to this branch; editedMessage == nil means the branch
// diverges past the parent's tip with no replacement turn (the aside case).
func writeForkChild(fs afero.Fs, stateDir, parentID string, parentHeader transcript.Header, parentMeta schema.SessionMeta, prefixEntries []transcript.Entry, divergenceTurn int, editedMessage *string, options forkOptions, deps forkSessionDeps) (string, error) {
	return writeForkChildWithConfig(fs, stateDir, parentID, parentHeader, parentMeta, prefixEntries, divergenceTurn, editedMessage, nil, options, deps)
}

// forkInheritsParentPrompt reports whether a fork/aside child shares the
// parent's role and plugin configuration and therefore inherits its launch
// prompt and baseline.
func forkInheritsParentPrompt(parentMeta schema.SessionMeta, childCfg schema.ConfigSnapshot, childProfileID string) bool {
	return !parentMeta.IsSubagent && !parentMeta.Manager && !parentMeta.Config.Manager &&
		!parentMeta.Config.SessionSpawning && !childCfg.SessionSpawning &&
		childCfg.AgentName == parentMeta.Config.AgentName && slices.Equal(childCfg.PluginDirs, parentMeta.Config.PluginDirs) &&
		(childProfileID == "" || parentMeta.ProfileID == "" || childProfileID == parentMeta.ProfileID)
}

// resolveEffectiveSavedSystemPrompt resolves the launch system prompt a saved
// session actually owns. A recovered Meta.LaunchSystemPrompt is authoritative;
// otherwise headerPrompt is accepted only if walking the non-subagent ancestor
// chain (while LaunchSystemPrompt == "") finds no unrecovered fork boundary
// where !forkInheritsParentPrompt.
func resolveEffectiveSavedSystemPrompt(loadMeta func(id string) (schema.SessionMeta, error), meta schema.SessionMeta, headerPrompt string) (prompt string, legacyMismatched bool) {
	if recovered := schema.ValidSavedSystemPrompt(meta.LaunchSystemPrompt); recovered != "" {
		return recovered, false
	}
	header := schema.ValidSavedSystemPrompt(headerPrompt)
	if header == "" {
		return "", false
	}
	cur := meta
	visited := map[string]bool{cur.ID: true}
	for cur.ParentSessionID != "" && !cur.IsSubagent {
		if visited[cur.ParentSessionID] {
			break
		}
		visited[cur.ParentSessionID] = true
		parentMeta, err := loadMeta(cur.ParentSessionID)
		if err != nil {
			break
		}
		if !forkInheritsParentPrompt(parentMeta, cur.Config, "") {
			return "", true
		}
		if recovered := schema.ValidSavedSystemPrompt(parentMeta.LaunchSystemPrompt); recovered != "" {
			if header == recovered {
				return header, false
			}
			return "", true
		}
		cur = parentMeta
	}
	return header, false
}

// isOSFilesystem reports whether fs is backed by the host filesystem, which is
// the only case where a session's code_workspace/ lives in a real directory
// that CopyGeneration can copy.
func isOSFilesystem(fs afero.Fs) bool {
	switch fs.(type) {
	case *afero.OsFs, afero.OsFs:
		return true
	default:
		return false
	}
}

// claimForkChildID returns the child's session ID: a new one, or the requested
// one cleared of what an unfinished attempt under it left. The meta is the last
// file a fork writes, so an ID that has one names a finished session.
func claimForkChildID(fs afero.Fs, stateDir, requested string) (string, error) {
	if requested == "" {
		childID, err := identifier.NewSessionID()
		if err != nil {
			return "", fmt.Errorf("generate child session ID: %w", err)
		}
		return childID, nil
	}
	if err := schema.ValidateSessionID(requested); err != nil {
		return "", err
	}
	if _, err := fs.Stat(schema.SessionMetaPath(stateDir, requested)); err == nil {
		return "", fmt.Errorf("session %s already exists", requested)
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("inspect child session meta: %w", err)
	}
	if _, err := fs.Stat(schema.SessionTranscriptPath(stateDir, requested)); err == nil && isOSFilesystem(fs) {
		if err := RemoveSessionArtifacts(stateDir, requested); err != nil {
			return "", fmt.Errorf("clear unfinished child session: %w", err)
		}
	}
	return requested, nil
}

func writeForkChildWithConfig(fs afero.Fs, stateDir, parentID string, parentHeader transcript.Header, parentMeta schema.SessionMeta, prefixEntries []transcript.Entry, divergenceTurn int, editedMessage *string, config *schema.ConfigSnapshot, options forkOptions, deps forkSessionDeps) (string, error) {
	childID, err := claimForkChildID(fs, stateDir, options.childID)
	if err != nil {
		return "", err
	}

	// Build the child transcript header from the parent's fields.
	now := time.Now().UTC()
	childConfig := parentMeta.Config
	if config != nil {
		childConfig = config.Clone()
	}
	// A fork or aside is a new ordinary session, not a resumed Manager or a
	// spawning root.
	childConfig.Manager = false
	childConfig.SessionSpawning = false

	childHeaderProfileID := parentHeader.ProfileID
	childHeaderModel := parentHeader.Model
	childMetaProfileID := parentMeta.ProfileID
	childMetaModel := parentMeta.Model
	if options.modelOverride != nil {
		if options.modelOverride.profileID != "" {
			childHeaderProfileID = options.modelOverride.profileID
			childMetaProfileID = options.modelOverride.profileID
		}
		if options.modelOverride.model != "" {
			childHeaderModel = options.modelOverride.model
			childMetaModel = options.modelOverride.model
		}
	}

	// The child keeps the parent's launch prompt only when it is the same role:
	// a delegate, Manager, or spawning parent, a config that reselects the agent
	// or its plugins, or a provider change, makes this a new ordinary session that
	// renders its own.
	inherited := ""
	inheritsPrompt := forkInheritsParentPrompt(parentMeta, childConfig, childMetaProfileID) &&
		(options.modelOverride == nil || options.modelOverride.profileID == "" || parentHeader.ProfileID == "" || childHeaderProfileID == parentHeader.ProfileID)
	if inheritsPrompt {
		inherited, _ = resolveEffectiveSavedSystemPrompt(func(id string) (schema.SessionMeta, error) {
			return schema.LoadSessionMetaWithFS(fs, stateDir, id)
		}, parentMeta, parentHeader.SystemPrompt)
	}
	childHeader := transcript.Header{
		SessionID:        childID,
		ParentSessionID:  parentID,
		CreatedAt:        now,
		ProfileID:        childHeaderProfileID,
		Model:            childHeaderModel,
		WorkingDir:       parentHeader.WorkingDir,
		Depth:            parentHeader.Depth,
		BuildVersion:     parentHeader.BuildVersion,
		SystemPrompt:     inherited,
		AgentTasks:       parentHeader.AgentTasks,
		Task:             parentHeader.Task,
		ParentToolCallID: parentHeader.ParentToolCallID,
	}

	childTranscriptPath := schema.SessionTranscriptPath(stateDir, childID)
	tw, err := deps.newWriter(fs, childTranscriptPath, childHeader)
	if err != nil {
		return "", fmt.Errorf("create child transcript: %w", err)
	}
	// Safety net for early error returns; the success path closes tw explicitly
	// below and checks that error, after which this defer is a no-op.
	published := false
	var copiedWorkspaceDir string
	defer func() {
		_ = tw.Close()
		if !published {
			if _, local := fs.(*afero.OsFs); local {
				_ = RemoveSessionArtifacts(stateDir, childID)
			}
			_ = fs.Remove(childTranscriptPath)
			if copiedWorkspaceDir != "" {
				_ = os.RemoveAll(copiedWorkspaceDir)
			}
		}
	}()

	modelResponses := 0
	acceptedInputTurns := 0
	// Replay prefix entries into the child transcript.
	for _, entry := range prefixEntries {
		// A copy keeps the identity it was recorded with.
		entry.Turn.Authorship = inheritedTranscriptAuthorship(entry.Turn.Authorship)
		if _, err := tw.Record(entry.Turn, transcript.RecordOptions{Door: transcript.DoorBuffered, Place: transcript.PlaceVerbatim}); err != nil {
			return "", fmt.Errorf("append prefix turn to child transcript: %w", err)
		}
		if entry.Turn.Kind == schema.TurnAssistant {
			modelResponses++
		}
		if entry.Turn.Kind == schema.TurnUserInput {
			acceptedInputTurns++
		}
	}

	// Copy the code_workspace generation named by the copied prefix under
	// .gc.lock so forks, forks-of-forks, and asides remain self-contained even
	// after the parent session is deleted. A generation the parent already
	// reclaimed turns into an empty workspace with a steering boundary notice:
	// the copied history must not claim variables the fork cannot resolve.
	if latestGen, _ := latestCommittedWorkspaceFromTranscript(slices.All(prefixEntries)); latestGen != "" && strings.TrimSpace(stateDir) != "" && isOSFilesystem(fs) {
		srcSessionDir := schema.SessionWorkDir(stateDir, parentID)
		dstSessionDir := schema.SessionWorkDir(stateDir, childID)
		// Record the destination before copying so the rollback defer removes a
		// partial copy on any later failure.
		copiedWorkspaceDir = filepath.Join(dstSessionDir, codemode.WorkspaceDirName)
		err := codemode.CopyGeneration(srcSessionDir, dstSessionDir, latestGen)
		switch {
		case errors.Is(err, codemode.ErrPrunedGeneration):
			_ = os.RemoveAll(copiedWorkspaceDir)
			copiedWorkspaceDir = ""
			notice := schema.NewTurn(schema.TurnSteering, llm.User("The parent's code workspace generation for this fork's inherited history was already pruned, so variables from those earlier code cells are unavailable in this session."))
			// Written with no session to run it: a delivery turn of its own.
			if _, err := tw.Record(notice, transcript.RecordOptions{Door: transcript.DoorBuffered, Place: transcript.PlaceDelivery}); err != nil {
				return "", fmt.Errorf("append pruned workspace notice to child transcript: %w", err)
			}
		case err != nil:
			return "", fmt.Errorf("copy prefix code workspace: %w", err)
		default:
			if err := codemode.NewWorkspaceStore(dstSessionDir).PromoteHead(latestGen); err != nil {
				return "", fmt.Errorf("promote forked code workspace head: %w", err)
			}
		}
	}

	// Append the edited turn as a new USER_INPUT turn when this is a
	// divergence fork (aside forks pass nil and copy the tip verbatim).
	if editedMessage != nil {
		editedTurn := schema.NewTurn(schema.TurnUserInput, llm.User(*editedMessage))
		editedTurn.Authorship = humanTranscriptAuthorship()
		// Written with no session to run it: a delivery turn of its own.
		if _, err := tw.Record(editedTurn, transcript.RecordOptions{Door: transcript.DoorBuffered, Place: transcript.PlaceDelivery}); err != nil {
			return "", fmt.Errorf("append edited turn to child transcript: %w", err)
		}
		acceptedInputTurns++
	}

	if err := tw.Close(); err != nil {
		return "", fmt.Errorf("close child transcript: %w", err)
	}

	// Build and save the child meta.
	// A fork child is written as a root, so it keeps a restricted root parent's
	// memory-save verdict but never inherits a delegate parent's save-tool
	// removal: the child registers the save tools when it launches. An aside
	// config that disables memory keeps the skill hidden immediately.
	memorySaveUnavailable := childConfig.DisableMemory || (parentMeta.MemorySaveUnavailable && !parentMeta.IsSubagent)
	childMeta := schema.SessionMeta{
		ID:                    childID,
		ProfileID:             childMetaProfileID,
		Model:                 childMetaModel,
		CheapModel:            parentMeta.CheapModel,
		Config:                childConfig,
		EnvInfo:               parentMeta.EnvInfo,
		CreatedAt:             now,
		UpdatedAt:             now,
		TurnCount:             modelResponses,
		AcceptedInputTurns:    acceptedInputTurns,
		OriginalPrompt:        parentMeta.OriginalPrompt,
		ParentSessionID:       parentID,
		DivergenceTurn:        divergenceTurn,
		ForkLabel:             "", // child carries no fork label; parent gets it
		MemorySaveUnavailable: memorySaveUnavailable,
		// --resume-with publishes an explicit config before applying its one-shot flags.
		DisplayHTMLAvailable: config == nil && inheritsPrompt && parentMeta.DisplayHTMLAvailable,
	}
	if childHeader.SystemPrompt != "" { // an inheriting child replays onto the parent's baseline
		childMeta.LaunchEnvBaseline = parentMeta.LaunchEnvBaseline
	}

	if err := inheritHTMLDisplays(stateDir, parentID, childID, prefixEntries, config == nil); err != nil {
		return "", fmt.Errorf("inherit HTML displays: %w", err)
	}
	if err := deps.saveMeta(fs, stateDir, childMeta); err != nil {
		return "", fmt.Errorf("save child session meta: %w", err)
	}
	published = true

	return childID, nil
}
