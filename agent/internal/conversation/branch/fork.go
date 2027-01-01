// Package branch branches a stored conversation without a live Session: it
// copies a parent session's transcript prefix into a new child session and
// hands that child the saved launch prompt, HTML displays and code workspace
// the copied prefix owns.
package branch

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
	"github.com/spf13/afero/mem"

	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

// ModelOverride replaces the child session's persisted provider profile and
// model instead of inheriting the parent's. A profile without a model is
// refused, because the child could not resolve what to run.
type ModelOverride struct {
	ProfileID string
	Model     string
}

// Options carries the optional overrides a caller of Fork, ForkAtUserTurn or
// Aside supplies. Blank fields mean "inherit the parent" and are dropped.
type Options struct {
	ModelOverride *ModelOverride
	// ChildID permits retrying a verified unfinished copy under a reserved ID.
	// A completed child or another owner's output is never overwritten.
	ChildID     string
	freshLaunch bool
	output      *forkOutput
}

func (o Options) resolve() (Options, error) {
	if o.ModelOverride == nil {
		return o, nil
	}
	override := *o.ModelOverride
	override.ProfileID = strings.TrimSpace(override.ProfileID)
	override.Model = strings.TrimSpace(override.Model)
	switch {
	case override.ProfileID == "" && override.Model == "":
		o.ModelOverride = nil
	case override.ProfileID != "" && override.Model == "":
		return Options{}, errors.New("fork model override requires model when profileID is set")
	default:
		o.ModelOverride = &override
	}
	return o, nil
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
// if it names none, or names one that is not USER_INPUT. Fork and
// ForkAtUserTurn share this validation, so the two refusals are worded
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

// Fork creates a new session branched from a parent session at a given
// divergence turn, copying the entries before divergenceTurn into the child
// and appending editedMessage as a new USER_INPUT turn in place of the
// USER_INPUT entry at divergenceTurn. When parentForkLabel is non-empty the
// parent's meta is updated with that label so the parent branch can be
// identified in session listings.
func Fork(fs afero.Fs, stateDir, parentID string, divergenceTurn int, editedMessage, parentForkLabel string, opts Options) (string, error) {
	return forkWithDeps(fs, stateDir, parentID, divergenceTurn, editedMessage, parentForkLabel, defaultForkDeps(), opts)
}

// ForkAtUserTurn creates a new session branched from a parent session at a
// given divergence turn WITHOUT appending a replacement message. The child
// transcript contains only the entries BEFORE that turn, so opening the fork
// never auto-runs anything: the original text of the diverging user message
// is returned to the caller, which hands it back to the user for editing and
// explicit submission.
func ForkAtUserTurn(fs afero.Fs, stateDir, parentID string, divergenceTurn int, parentForkLabel string, opts Options) (string, string, error) {
	if divergenceTurn < 1 {
		return "", "", fmt.Errorf("%w: divergenceTurn must be >= 1, got %d", ErrDivergencePositionOutOfRange, divergenceTurn)
	}
	resolvedOpts, err := opts.resolve()
	if err != nil {
		return "", "", err
	}

	deps := defaultForkDeps()
	parentHeader, allEntries, err := readParent(fs, stateDir, parentID, deps.maxScanToken)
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
	childID, err := writeChild(fs, stateDir, parentID, parentHeader, parentMeta, allEntries[:divergenceTurn-1], divergenceTurn, nil, resolvedOpts, deps)
	if err != nil {
		return "", "", err
	}

	// Update the parent meta with the fork label if provided.
	if parentForkLabel != "" {
		parentMeta.ForkLabel = parentForkLabel
		if err := schema.SaveSessionMetaWithFS(fs, stateDir, parentMeta); err != nil {
			return "", "", fmt.Errorf("update parent session meta with fork label: %w", err)
		}
	}

	return childID, originalInput(divergenceEntry), nil
}

// OriginalInput returns the user text at a parent session's divergence
// turn, as ForkAtUserTurn returned it when it made the fork.
func OriginalInput(stateDir, parentID string, divergenceTurn int) (string, error) {
	_, entries, err := readParent(afero.NewOsFs(), stateDir, parentID, transcript.DefaultMaxLineBytes)
	if err != nil {
		return "", err
	}
	entry, err := divergenceEntryAt(entries, divergenceTurn)
	if err != nil {
		return "", err
	}
	return originalInput(entry), nil
}

func originalInput(entry transcript.Entry) string {
	return apptranscript.UserFacingTextForTurn(entry.Turn.Message, len(entry.Turn.Files) > 0)
}

type transcriptWriter interface {
	Record(schema.Turn, transcript.RecordOptions) (transcript.Record, error)
	Stat() (os.FileInfo, error)
	Close() error
}

// recordSeedTurn appends one seed turn through the buffered door. Placement
// chooses whether the entry keeps its inherited identity or joins the child's
// session turn; callers use the record range to account written bytes or stamp
// a recorded entry.
func recordSeedTurn(tw transcriptWriter, turn schema.Turn, place transcript.Placement) (transcript.Record, error) {
	return tw.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered, Place: place})
}

// forkDeps names the child transcript writer and meta save a branch uses.
type forkDeps struct {
	newWriter    func(afero.Fs, string, transcript.Header) (transcriptWriter, error)
	saveChild    func(afero.Fs, string, schema.SessionMeta, bool) error
	maxScanToken int
}

func defaultForkDeps() forkDeps {
	return forkDeps{
		newWriter: func(fs afero.Fs, path string, header transcript.Header) (transcriptWriter, error) {
			return transcript.NewWriterWithFS(fs, path, header)
		},
		saveChild: func(fs afero.Fs, dir string, meta schema.SessionMeta, reserved bool) error {
			if reserved {
				return schema.RecoverForkMeta(dir, meta.ID, func() (schema.SessionMeta, error) { return meta, nil })
			}
			return schema.SaveSessionMetaWithFS(fs, dir, meta)
		},
		maxScanToken: transcript.DefaultMaxLineBytes,
	}
}

func forkWithDeps(fs afero.Fs, stateDir, parentID string, divergenceTurn int, editedMessage, parentForkLabel string, deps forkDeps, opts Options) (string, error) {
	if divergenceTurn < 1 {
		return "", fmt.Errorf("%w: divergenceTurn must be >= 1, got %d", ErrDivergencePositionOutOfRange, divergenceTurn)
	}
	resolvedOpts, err := opts.resolve()
	if err != nil {
		return "", err
	}

	parentHeader, allEntries, err := readParent(fs, stateDir, parentID, deps.maxScanToken)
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

	childID, err := writeChild(fs, stateDir, parentID, parentHeader, parentMeta, prefixEntries, divergenceTurn, &editedMessage, resolvedOpts, deps)
	if err != nil {
		return "", err
	}

	// Update the parent meta with the fork label if provided.
	if parentForkLabel != "" {
		parentMeta.ForkLabel = parentForkLabel
		if err := schema.SaveSessionMetaWithFS(fs, stateDir, parentMeta); err != nil {
			return "", fmt.Errorf("update parent session meta with fork label: %w", err)
		}
	}

	return childID, nil
}

// Aside creates a full-tip child: the child's transcript is a complete copy of
// the parent's, so the first turn unique to this branch is one past the
// parent's tip. A non-nil config is the snapshot already selected for that
// child, supplied before its transcript and metadata are published so a
// restart cannot observe a stale source selection.
func Aside(fs afero.Fs, stateDir, parentID string, config *schema.ConfigSnapshot, opts Options) (string, error) {
	resolvedOpts, err := opts.resolve()
	if err != nil {
		return "", err
	}
	deps := defaultForkDeps()
	parentHeader, allEntries, err := readParent(fs, stateDir, parentID, deps.maxScanToken)
	if err != nil {
		return "", err
	}

	// Load parent meta — required for copying fields to the child.
	parentMeta, err := schema.LoadSessionMetaWithFS(fs, stateDir, parentID)
	if err != nil {
		return "", fmt.Errorf("load parent session meta: %w", err)
	}

	return writeChildWithConfig(fs, stateDir, parentID, parentHeader, parentMeta, allEntries, len(allEntries)+1, nil, config, resolvedOpts, deps)
}

func openForkParent(fs afero.Fs, path string) (transcript.History, error) {
	f, err := fs.Open(path)
	if err != nil {
		return nil, err
	}
	if native, ok := f.(*os.File); ok {
		return transcript.OpenHistoryFile(native, nil)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if _, memory := info.(*mem.FileInfo); memory {
		return f, nil
	}
	// A wrapper can hide the descriptor. Decode only the generation it opened.
	defer func() { _ = f.Close() }()
	native, err := identifier.OpenRegularNoFollow(path)
	if err != nil {
		return nil, err
	}
	if opened, err := native.Stat(); err != nil || !os.SameFile(opened, info) {
		_ = native.Close()
		return nil, errors.New("cannot identify wrapped parent transcript")
	}
	return transcript.OpenHistoryFile(native, nil)
}

// readParent loads the parent transcript's header and full entry list.
// divergenceTurn indexing is 1-based into this entry list (all turns, not
// just USER_INPUT).
func readParent(fs afero.Fs, stateDir, parentID string, maxScanToken int) (transcript.Header, []transcript.Entry, error) {
	// Validate before joining parentID into a path: the transcript read below
	// happens before any meta load would catch an unsafe ID, so this is the
	// earliest point that can refuse it.
	if err := schema.ValidateSessionID(parentID); err != nil {
		return transcript.Header{}, nil, err
	}
	transcriptPath := schema.SessionTranscriptPath(stateDir, parentID)

	f, err := openForkParent(fs, transcriptPath)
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

// writeChild writes the child transcript (prefix entries plus a replacement
// USER_INPUT turn carrying editedMessage) and saves the child meta, which
// inherits the parent's config.
func writeChild(fs afero.Fs, stateDir, parentID string, parentHeader transcript.Header, parentMeta schema.SessionMeta, prefixEntries []transcript.Entry, divergenceTurn int, editedMessage *string, options Options, deps forkDeps) (string, error) {
	return writeChildWithConfig(fs, stateDir, parentID, parentHeader, parentMeta, prefixEntries, divergenceTurn, editedMessage, nil, options, deps)
}

// inheritsParentPrompt reports whether a fork/aside child shares the
// parent's role and plugin configuration and therefore inherits its launch
// prompt and baseline.
func inheritsParentPrompt(parentMeta schema.SessionMeta, childCfg schema.ConfigSnapshot, childProfileID string) bool {
	return !parentMeta.IsSubagent && !parentMeta.Manager && !parentMeta.Config.Manager &&
		!parentMeta.Config.SessionSpawning && !childCfg.SessionSpawning &&
		childCfg.AgentName == parentMeta.Config.AgentName && slices.Equal(childCfg.PluginDirs, parentMeta.Config.PluginDirs) &&
		(childProfileID == "" || parentMeta.ProfileID == "" || childProfileID == parentMeta.ProfileID)
}

// ResolveEffectiveSavedSystemPrompt resolves the launch system prompt a saved
// session actually owns. A recovered Meta.LaunchSystemPrompt is authoritative;
// otherwise headerPrompt is accepted only if walking the non-subagent ancestor
// chain (while LaunchSystemPrompt == "") finds no unrecovered fork boundary
// where inheritsParentPrompt is false.
func ResolveEffectiveSavedSystemPrompt(loadMeta func(id string) (schema.SessionMeta, error), meta schema.SessionMeta, headerPrompt string) (prompt string, legacyMismatched bool) {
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
		if !inheritsParentPrompt(parentMeta, cur.Config, "") {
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

// A requested ID may name an interrupted copy, never a published child.
func claimChildID(fs afero.Fs, stateDir, requested string) (string, error) {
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
	return requested, nil
}

// writeChildWithConfig writes the child transcript and meta. divergenceTurn is
// recorded in the child meta as the first turn unique to this branch;
// editedMessage nil means the branch diverges past the parent's tip with no
// replacement turn (the aside case). A non-nil config replaces the parent's
// config snapshot the child would otherwise copy.
func writeChildWithConfig(fs afero.Fs, stateDir, parentID string, parentHeader transcript.Header, parentMeta schema.SessionMeta, prefixEntries []transcript.Entry, divergenceTurn int, editedMessage *string, config *schema.ConfigSnapshot, options Options, deps forkDeps) (string, error) {
	childID, err := claimChildID(fs, stateDir, options.ChildID)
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
	if override := options.ModelOverride; override != nil {
		if override.ProfileID != "" {
			childHeaderProfileID = override.ProfileID
			childMetaProfileID = override.ProfileID
		}
		if override.Model != "" {
			childHeaderModel = override.Model
			childMetaModel = override.Model
		}
	}

	// The child keeps the parent's launch prompt only when it is the same role:
	// a delegate, Manager, or spawning parent, a config that reselects the agent
	// or its plugins, or a provider change, makes this a new ordinary session that
	// renders its own.
	inherited := ""
	inheritsPrompt := inheritsParentPrompt(parentMeta, childConfig, childMetaProfileID) &&
		(options.ModelOverride == nil || options.ModelOverride.ProfileID == "" || parentHeader.ProfileID == "" || childHeaderProfileID == parentHeader.ProfileID)
	if inheritsPrompt {
		inherited, _ = ResolveEffectiveSavedSystemPrompt(func(id string) (schema.SessionMeta, error) {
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

	// A fork child is written as a root, so it keeps a restricted root parent's
	// memory-save verdict but never inherits a delegate parent's save-tool
	// removal: the child registers the save tools when it launches. An aside
	// config that disables memory keeps the skill hidden immediately.
	childMeta := schema.SessionMeta{
		ID:                    childID,
		ProfileID:             childMetaProfileID,
		Model:                 childMetaModel,
		CheapModel:            parentMeta.CheapModel,
		Config:                childConfig,
		EnvInfo:               parentMeta.EnvInfo,
		CreatedAt:             now,
		UpdatedAt:             now,
		OriginalPrompt:        parentMeta.OriginalPrompt,
		ParentSessionID:       parentID,
		DivergenceTurn:        divergenceTurn,
		ForkLabel:             "", // child carries no fork label; parent gets it
		MemorySaveUnavailable: childConfig.DisableMemory || (parentMeta.MemorySaveUnavailable && !parentMeta.IsSubagent),
		// --resume-with publishes an explicit config before applying its one-shot flags.
		DisplayHTMLAvailable: config == nil && inheritsPrompt && parentMeta.DisplayHTMLAvailable,
	}
	if childHeader.SystemPrompt != "" { // an inheriting child replays onto the parent's baseline
		childMeta.LaunchEnvBaseline = parentMeta.LaunchEnvBaseline
	}
	for i := range prefixEntries {
		turn := &prefixEntries[i].Turn
		turn.Authorship = conversation.InheritedTranscriptAuthorship(turn.Authorship)
		switch turn.Kind {
		case schema.TurnAssistant:
			childMeta.TurnCount++
		case schema.TurnUserInput:
			childMeta.AcceptedInputTurns++
		}
	}
	if editedMessage != nil {
		childMeta.AcceptedInputTurns++
	}
	gen, _ := conversation.LatestCommittedWorkspace(slices.All(prefixEntries))
	childTranscriptPath := schema.SessionTranscriptPath(stateDir, childID)
	// A fresh launch already holds shared admission and the API-log lock.
	// It must create a new body exclusively, never recover an existing one.
	reserved := options.freshLaunch
	if options.ChildID != "" && !options.freshLaunch {
		dir, err := fs.Stat(filepath.Dir(childTranscriptPath))
		if err != nil {
			return "", fmt.Errorf("inspect child sessions directory: %w", err)
		}
		if _, memory := dir.(*mem.FileInfo); !memory {
			leave, err := schema.TryPublishTranscript(stateDir, childID)
			if err != nil {
				return "", err
			}
			defer leave()
			reserved = true
			if held, _, err := schema.SessionLivelockHeld(stateDir, childID); err != nil {
				return "", err
			} else if held {
				return "", schema.ErrTranscriptBusy
			}
			info, err := os.Lstat(childTranscriptPath)
			if err == nil {
				err = recoverForkChild(stateDir, info, childHeader, childMeta, prefixEntries, gen, editedMessage, config == nil)
				if err != nil {
					return "", fmt.Errorf("finish interrupted fork: %w", err)
				}
				return childID, nil
			}
			if !os.IsNotExist(err) {
				return "", fmt.Errorf("inspect child transcript: %w", err)
			}
		}
	}
	if reserved {
		// Without a body there is no evidence that any prior work belongs
		// to this fork. Neither copy nor rollback may touch it.
		if _, err := os.Lstat(schema.SessionWorkDir(stateDir, childID)); !os.IsNotExist(err) {
			return "", errors.Join(os.ErrExist, err)
		}
	}
	tw, err := deps.newWriter(fs, childTranscriptPath, childHeader)
	if err != nil {
		return "", fmt.Errorf("create child transcript: %w", err)
	}
	created, err := tw.Stat()
	if err != nil {
		_ = tw.Close()
		return "", fmt.Errorf("inspect child transcript: %w", err)
	}
	output := forkOutput{created: created}
	_, memory := created.(*mem.FileInfo)
	var release func()
	if !memory {
		// The writer's own claim ends at checked Close, before metadata is
		// published. Overlap it with a claim spanning that whole interval.
		pinned, unpin, err := transcript.HoldForPublication(childTranscriptPath)
		if err != nil {
			_ = tw.Close()
			return "", fmt.Errorf("pin child transcript: %w", err)
		}
		if !os.SameFile(created, pinned) {
			unpin()
			_ = tw.Close()
			return "", fmt.Errorf("child transcript %s was replaced", childID)
		}
		release = unpin
	}
	keepChild := false
	defer func() {
		_ = tw.Close()
		if release != nil {
			release()
		}
		if !keepChild {
			if memory {
				_ = fs.Remove(childTranscriptPath)
			} else {
				_ = removeSessionArtifacts(stateDir, childID, output)
			}
		}
	}()

	if memory || strings.TrimSpace(stateDir) == "" {
		gen = ""
	}
	deliveries := forkDeliveries(gen, editedMessage)
	if err := writeForkContents(tw, &output, stateDir, childMeta, prefixEntries, 0, gen, deliveries, config == nil); err != nil {
		return "", err
	}
	if err := deps.saveChild(fs, stateDir, childMeta, reserved); err != nil {
		if errors.Is(err, schema.ErrTranscriptBusy) {
			// The metadata lock may still be in use. Let the next retry
			// finish this body rather than unlink that lock on rollback.
			keepChild = true
		}
		return "", fmt.Errorf("save child session meta: %w", err)
	}
	keepChild = true
	if options.output != nil {
		output.publishedMeta, err = os.Lstat(schema.SessionMetaPath(stateDir, childID))
		if err != nil {
			return "", fmt.Errorf("inspect published child metadata: %w", err)
		}
		*options.output = output
	}

	return childID, nil
}

// No rollback receipt covers an earlier writer's bytes. Keep the name and
// body reserved from verification through publication.
func recoverForkChild(stateDir string, info os.FileInfo, header transcript.Header, meta schema.SessionMeta, prefix []transcript.Entry, gen string, editedMessage *string, seedDrafts bool) error {
	path := schema.SessionTranscriptPath(stateDir, meta.ID)
	release, err := transcript.GuardRemoval(path)
	if err != nil {
		return err
	}
	defer release()
	return schema.RecoverForkMeta(stateDir, meta.ID, func() (schema.SessionMeta, error) {
		dst := schema.SessionWorkDir(stateDir, meta.ID)
		var recoverWorkspace func() error
		if _, err := os.Lstat(filepath.Join(dst, codemode.WorkspaceDirName)); err == nil {
			src := schema.SessionWorkDir(stateDir, meta.ParentSessionID)
			copiedGen := gen
			recoverWorkspace = func() error { return codemode.RecoverForkHead(src, dst, copiedGen) }
			gen = "" // A copied generation needs neither a second copy nor a pruning notice.
		} else if !os.IsNotExist(err) {
			return meta, err
		}
		deliveries := forkDeliveries(gen, editedMessage)
		w, copied, err := transcript.ResumeFork(path, info, header, prefix, deliveries, recoverWorkspace)
		if err != nil {
			return meta, err
		}
		defer func() { _ = w.Close() }()
		meta.CreatedAt = w.Header().CreatedAt
		meta.UpdatedAt = meta.CreatedAt
		return meta, writeForkContents(w, nil, stateDir, meta, prefix, copied, gen, deliveries, seedDrafts)
	})
}

// The workspace notice precedes the edited input when a generation cannot
// travel with the copy. Both are standalone deliveries, never inherited turns.
func forkDeliveries(gen string, editedMessage *string) []schema.Turn {
	var turns []schema.Turn
	if gen != "" {
		notice := schema.NewTurn(schema.TurnSteering, llm.User("The parent's code workspace generation for this fork's inherited history was already pruned, so variables from those earlier code cells are unavailable in this session."))
		turns = append(turns, notice)
	}
	if editedMessage != nil {
		edited := schema.NewTurn(schema.TurnUserInput, llm.User(*editedMessage))
		edited.Authorship = conversation.HumanTranscriptAuthorship()
		turns = append(turns, edited)
	}
	return turns
}

func writeForkContents(tw transcriptWriter, output *forkOutput, stateDir string, meta schema.SessionMeta, prefix []transcript.Entry, copied int, gen string, deliveries []schema.Turn, seedDrafts bool) error {
	// Count our own receipts, never a file size that may include a joined
	// writer's synced turn, even before the first replayed record.
	record := func(turn schema.Turn, place transcript.Placement) error {
		r, err := recordSeedTurn(tw, turn, place)
		if r.Recorded && output != nil {
			output.entryBytes += r.Length
		}
		return err
	}
	for _, entry := range prefix[min(copied, len(prefix)):] {
		if err := record(entry.Turn, transcript.PlaceVerbatim); err != nil {
			return fmt.Errorf("append prefix turn to child transcript: %w", err)
		}
	}

	// Copy the code_workspace generation named by the copied prefix under
	// .gc.lock so forks, forks-of-forks, and asides remain self-contained even
	// after the parent session is deleted. A generation the parent already
	// reclaimed turns into an empty workspace with a steering boundary notice:
	// the copied history must not claim variables the fork cannot resolve.
	if copied > len(prefix) {
		deliveries = deliveries[copied-len(prefix):]
	} else if gen != "" {
		srcSessionDir := schema.SessionWorkDir(stateDir, meta.ParentSessionID)
		dstSessionDir := schema.SessionWorkDir(stateDir, meta.ID)
		err := codemode.CopyGeneration(srcSessionDir, dstSessionDir, gen)
		switch {
		case errors.Is(err, codemode.ErrPrunedGeneration):
			_ = os.RemoveAll(filepath.Join(dstSessionDir, codemode.WorkspaceDirName))
		case err != nil:
			return fmt.Errorf("copy prefix code workspace: %w", err)
		default:
			if err := codemode.NewWorkspaceStore(dstSessionDir).PromoteHead(gen); err != nil {
				return fmt.Errorf("promote forked code workspace head: %w", err)
			}
			deliveries = deliveries[1:] // The inherited generation needs no notice.
		}
	}
	for _, turn := range deliveries {
		if err := record(turn, transcript.PlaceDelivery); err != nil {
			return fmt.Errorf("append fork delivery: %w", err)
		}
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("close child transcript: %w", err)
	}
	if err := InheritHTMLDisplays(stateDir, meta.ParentSessionID, meta.ID, prefix, seedDrafts); err != nil {
		return fmt.Errorf("inherit HTML displays: %w", err)
	}
	return nil
}
