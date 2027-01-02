package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/filetool"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/memoryview"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/notes"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/internal/tasktool"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

// ApplyAgentNote normalizes note with the whiteboard rule and stores it in
// target, reporting the stored value and whether it changed.
func ApplyAgentNote(target *string, note string) (stored string, changed bool) {
	return notes.ApplyAgentNote(target, note)
}

// ApplySessionURLAdd validates rawURL and label, canonicalizes the URL against
// cwd and the session's additional served roots (its retained artifacts and
// scratch directories), and appends the entry to urls with a fresh id, addedBy
// "agent" and addedAt. A re-add of an existing canonical URL updates that
// entry's label and returns it with its id, addedBy and addedAt unchanged.
func ApplySessionURLAdd(urls *[]schema.SessionURL, rawURL, label, cwd string, extraRoots []string, addedAt int64) (schema.SessionURL, error) {
	return notes.ApplySessionURLAdd(urls, rawURL, label, cwd, extraRoots, addedAt)
}

// ApplySessionURLRemove deletes the entry with id from urls, reporting whether
// one was found.
func ApplySessionURLRemove(urls *[]schema.SessionURL, id string) bool {
	return notes.ApplySessionURLRemove(urls, id)
}

type sessionNotesHost struct{ s *Session }

func (s *Session) notesHost() notes.Host { return sessionNotesHost{s: s} }

func (s *Session) notesDeps() notes.Deps {
	return notes.Deps{
		SessionID:              s.ID(),
		NormalizeMutationError: NormalizeClientMutationError,
		ApplyHumanNoteCommit:   applyHumanNoteCommit,
	}
}

func (h sessionNotesHost) EnsureClientMutations() (*mutationstore.Store, error) {
	if err := h.s.ensureClientMutationStore(); err != nil {
		return nil, err
	}
	return h.s.clientMutations, nil
}

func (h sessionNotesHost) SaveMetaAtomically(mutate func() bool, rollback func()) error {
	h.s.metaSaveMu.Lock()
	defer h.s.metaSaveMu.Unlock()
	h.s.mu.Lock()
	save := mutate()
	h.s.mu.Unlock()
	if !save {
		return nil
	}
	if fault := h.s.cfg.testOnly.notesAutoSaveFault; fault != nil {
		if err := fault(); err != nil {
			h.s.mu.Lock()
			rollback()
			h.s.mu.Unlock()
			return err
		}
	}
	if err := h.s.autoSaveMetaLocked(); err != nil {
		h.s.mu.Lock()
		rollback()
		h.s.mu.Unlock()
		return err
	}
	return nil
}

func (s *Session) committedHumanNote() string {
	if s.clientMutations == nil {
		return ""
	}
	if canonical := s.clientMutations.Committed().HumanNote; canonical != nil {
		return *canonical
	}
	return ""
}

func (h sessionNotesHost) ReflectAndWakeSteering() {
	h.s.reflectDurableClientSteering()
	h.s.wakeForPendingSteering()
}

func (h sessionNotesHost) URLAddRoots() notes.URLAddRoots {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	return h.s.notesURLAddRootsLocked()
}

func (s *Session) notesURLAddRootsLocked() notes.URLAddRoots {
	var roots notes.URLAddRoots
	if s.env != nil {
		roots.CWD = s.env.WorkingDirectory()
		if le, ok := s.env.(*execenv.LocalExecutionEnvironment); ok {
			if scratch := le.SessionScratchDir(); sandbox.SessionScratchDirOwned(scratch) {
				roots.ExtraRoots = append(roots.ExtraRoots, scratch)
			}
		}
	}
	if artifactsDir, err := schema.SessionArtifactsDir(s.stateDir, s.id); err == nil {
		roots.ExtraRoots = append(roots.ExtraRoots, artifactsDir)
	}
	roots.NowUnix = s.sclock().Now().UTC().Unix()
	return roots
}

func (h sessionNotesHost) Emit(data events.EventData) { h.s.emit(data) }

func (s *Session) publishNotesStandaloneCommit() {
	s.notes.Lock()
	defer s.notes.Unlock()
	s.mu.Lock()
	cut := s.notes.StagedLocked()
	s.mu.Unlock()
	s.notes.Commit(cut, nil)
}

// SetHumanNote atomically accepts the canonical whiteboard and its notification.
func (s *Session) SetHumanNote(clientMutationID, note string) (appwire.NotesHumanSetResponse, error) {
	return s.notes.SetHumanNote(s.notesHost(), s.notesDeps(), clientMutationID, note)
}

// RemoveSessionURL removes one URL list entry by id for the daemon's hub-side
// urls/remove RPC, emitting EventUrlsUpdated with the same shape agent tools emit.
func (s *Session) RemoveSessionURL(outerID, id string) (bool, error) {
	return s.notes.RemoveSessionURL(s.notesHost(), s.notesDeps(), outerID, id)
}

// AddSessionURLForTest adds one URL list entry for tests outside package agent.
func (s *Session) AddSessionURLForTest(rawURL, label string) (schema.SessionURL, error) {
	s.mu.Lock()
	roots := s.notesURLAddRootsLocked()
	entry, err := s.notes.StageURLAddLocked(rawURL, label, roots)
	s.mu.Unlock()
	if err != nil {
		return schema.SessionURL{}, err
	}
	s.publishNotesStandaloneCommit()
	return entry, nil
}

// HumanNoteForTest reports the committed human note for tests outside package agent.
func (s *Session) HumanNoteForTest() string {
	human, _, _, _ := s.notesProjectionSnapshot()
	return human
}

// SessionURLsForTest reports a copy of the session URL list for tests outside package agent.
func (s *Session) SessionURLsForTest() []schema.SessionURL {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notes.StagedURLsLocked()
}

func (s *Session) seedCommittedNotes() {
	human := s.committedHumanNote()
	s.mu.Lock()
	cut := s.notes.StagedLocked()
	s.mu.Unlock()
	s.notes.Commit(cut, &human)
}

func (s *Session) notesLiveSnapshot() (human, agent string, urls []schema.SessionURL, everProjected bool) {
	s.mu.Lock()
	cut := s.notes.StagedLocked()
	s.mu.Unlock()
	human = s.committedHumanNote()
	_, agent, urls, everProjected = cut.Values()
	return human, agent, urls, everProjected
}

func (s *Session) notesProjectionSnapshot() (human, agent string, urls []schema.SessionURL, everProjected bool) {
	if cut, ok := s.notes.Snapshot(); ok {
		return cut.Values()
	}
	return s.notesLiveSnapshot()
}

func (s *Session) maybeAppendNotesContext() {
	s.notes.Lock()
	defer s.notes.Unlock()
	block := notes.ContextBlock(s.notesProjectionSnapshot())
	if block == "" {
		return
	}
	modelBlock := replay.EscapeNotesContextBlock(block)
	s.mu.Lock()
	recorded := s.notes.RecordProjectionLocked(block)
	s.mu.Unlock()
	if !recorded {
		return
	}
	s.notes.PublishProjected()
	s.appendTurnWithTranscriptMessage(schema.TurnNotesContext, llm.UserMachinery(modelBlock), llm.UserMachinery(block))
}

func (s *Session) resetNotesProjectionAfterCompaction() {
	s.mu.Lock()
	s.notes.ResetAfterCompactionLocked()
	s.mu.Unlock()
}

// ReadCanonicalHumanNote reads committed human-note authority without writing
// or recovering the journal. present distinguishes an explicit clear from a
// snapshot that does not yet own the note. There is no metadata import fallback.
func ReadCanonicalHumanNote(stateDir, sessionID string) (note string, present bool, err error) {
	if err := schema.ValidateSessionID(sessionID); err != nil {
		return "", false, err
	}
	snapshot, err := mutationstore.Load(afero.NewOsFs(), stateDir, sessionID)
	if err != nil {
		return "", false, err
	}
	if snapshot.HumanNote == nil {
		return "", false, nil
	}
	return *snapshot.HumanNote, true, nil
}

// notesHumanNoteEscapedKeyProbes are the escape spellings that could hide the
// human-note key. An escaped ASCII character is written "\u00XX" with either hex
// case, so any escaped spelling of the key contains one of these.
var notesHumanNoteEscapedKeyProbes = func() [][]byte {
	probes := make([][]byte, 0, 2*len(notesHumanNoteFieldKey))
	for _, r := range notesHumanNoteFieldKey {
		if r == '"' {
			continue
		}
		probes = append(probes, []byte(fmt.Sprintf(`\u%04x`, r)), []byte(fmt.Sprintf(`\u%04X`, r)))
	}
	return probes
}()

// containsEscapedNotesKey reports whether the document contains an escape that
// could spell part of the human-note key. Every probe contains a backslash byte,
// so a document with no backslash byte cannot hold any escape spelling and the
// probe loop is skipped after one single-byte scan. A document that does contain
// a backslash pays one extra single-byte pass before the probes.
func containsEscapedNotesKey(data []byte) bool {
	if bytes.IndexByte(data, '\\') < 0 {
		return false
	}
	for _, probe := range notesHumanNoteEscapedKeyProbes {
		if bytes.Contains(data, probe) {
			return true
		}
	}
	return false
}

// notesHumanNoteFieldKey is the persisted snapshot's JSON key for the canonical
// human note, as a quoted byte literal so the reader's absence pre-filter looks
// for the field rather than for the word appearing inside some string value.
const notesHumanNoteFieldKey = `"human_note"`

// ReadPersistedHumanNote extracts the top-level human_note value from a
// session's persisted mutation snapshot without decoding the journal or
// validating the snapshot. It exists for the hub's read-only past-session
// roster, which projects one note per entry and must not pay a full
// snapshot decode and validation per entry. ReadCanonicalHumanNote remains the
// strict authority for every caller that can act on a note; the roster only
// displays it.
//
// The tolerated rejections are deliberate and bounded to display: the document
// may carry unknown fields, a version or session_id the strict validator
// refuses, a journal or later fields that do not decode, or trailing bytes
// after the top-level object, and the first top-level human_note wins even if
// the strict decoder would take a later duplicate. Nothing after the value it
// finds is examined — that is what keeps the read cheap on journal-sized
// documents — so a note this reader returns is a projection, never authority.
//
// An absent snapshot file, a document that never spells the key, or a
// null human_note all return ("", false, nil): each of those cannot carry a
// note, so the roster reads them the same way. A document that does carry the
// key but fails to parse at or before the value, or whose human_note is not a
// string or null, returns an error.
func ReadPersistedHumanNote(stateDir, sessionID string) (note string, present bool, err error) {
	if err := schema.ValidateSessionID(sessionID); err != nil {
		return "", false, err
	}
	if stateDir == "" {
		return "", false, nil
	}
	data, err := afero.ReadFile(afero.NewOsFs(), mutationstore.FilePath(stateDir, sessionID))
	if os.IsNotExist(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read client mutation snapshot: %w", err)
	}
	// Absence is decided by the key's bytes rather than by parsing: a document
	// that never spells the top-level key cannot carry a note, so the roster
	// answers "no canonical note" from one scan of the bytes instead of a walk
	// over every value after the key's position. The roster pays this read once
	// per past entry and the absent case is the common one, which is why the
	// walk was worth removing. A false positive (the spelling inside some string
	// value) costs only the walk this used to do unconditionally.
	// The pre-filter trusts the key's bytes unless the document could spell the
	// key escaped: "\u0068uman_note" is a valid JSON spelling of the same key and
	// the strict reader decodes it, so the probes below look for an escape of any
	// character the key is made of and only then fall through to the token walk.
	// Escapes for quotes, newlines and the HTML-sensitive characters (\u0022,
	// \u003c, \u003e, \u0026) are not probes, so an ordinary journal keeps the
	// fast path.
	if !bytes.Contains(data, []byte(notesHumanNoteFieldKey)) && !containsEscapedNotesKey(data) {
		return "", false, nil
	}

	decoder := json.NewDecoder(bytes.NewReader(data))
	open, err := decoder.Token()
	if err != nil {
		return "", false, fmt.Errorf("decode client mutation snapshot: %w", err)
	}
	if delim, ok := open.(json.Delim); !ok || delim != '{' {
		return "", false, errors.New("decode client mutation snapshot: top-level value is not an object")
	}
	// skipValue consumes one complete JSON value without materializing it. It is
	// a closure rather than a package helper so no other caller can skip a value
	// that needs the strict decode.
	skipValue := func() error {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		if delim != '{' && delim != '[' {
			return fmt.Errorf("unexpected delimiter %v", delim)
		}
		depth := 1
		for depth > 0 {
			token, err := decoder.Token()
			if err != nil {
				return err
			}
			if delim, ok := token.(json.Delim); ok {
				switch delim {
				case '{', '[':
					depth++
				case '}', ']':
					depth--
				}
			}
		}
		return nil
	}
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return "", false, fmt.Errorf("decode client mutation snapshot: %w", err)
		}
		if key, _ := keyToken.(string); key == "human_note" {
			var value *string
			if err := decoder.Decode(&value); err != nil {
				return "", false, fmt.Errorf("decode client mutation snapshot: %w", err)
			}
			if value == nil {
				return "", false, nil
			}
			// The roster renders what this returns and never goes through a
			// Session, so the load-path strip has to happen here too.
			return runetrim.StripTextControls(*value), true, nil
		}
		if err := skipValue(); err != nil {
			return "", false, fmt.Errorf("decode client mutation snapshot: %w", err)
		}
	}
	// Consume the closing brace: a document truncated before it must read as an
	// error, not as an absence, and More() cannot tell the two apart.
	closing, err := decoder.Token()
	if err != nil {
		return "", false, fmt.Errorf("decode client mutation snapshot: %w", err)
	}
	if delim, ok := closing.(json.Delim); !ok || delim != '}' {
		return "", false, errors.New("decode client mutation snapshot: top-level object does not close")
	}
	return "", false, nil
}

// SanitizeNoteTextForDisplay strips the control characters that must not reach a
// client that renders notes text — the hub's past-session projection, whose
// payload the TUI prints directly. It is the same rule the agent's own load paths
// apply, exported so the hub uses one definition instead of a copy.
func SanitizeNoteTextForDisplay(text string) string { return runetrim.StripTextControls(text) }

// SanitizeURLValueForDisplay is the same rule for a single-token URL value: an
// entry id and a URL never went through the note collapse, so every control goes.
func SanitizeURLValueForDisplay(text string) string { return notes.StripDisplayControls(text) }

var nativeMemoryToolNames = []string{"memory_read", "memory_write", "memory_edit", "memory_search", "memory_delete"}

// memorySaveToolNames are the native memory tools that change pages; a
// delegate gets only memoryReadToolNames.
var (
	memorySaveToolNames = []string{"memory_write", "memory_edit", "memory_delete"}
	memoryReadToolNames = []string{"memory_read", "memory_search"}
)

// memoryScopes lists every memory scope in projection order.
var memoryScopes = memoryview.Scopes

// ErrMemoryIndexGenerated refuses a write, edit or delete of the generated
// index; the index is rendered from the scope's pages, never stored.
var ErrMemoryIndexGenerated = memoryview.ErrIndexGenerated

// ErrMemoryPathControlCharacter refuses a write or edit of a path holding a
// control character (execenv.PathHasControl), which no index line can link to.
var ErrMemoryPathControlCharacter = memoryview.ErrPathControlCharacter

type memoryContextSection = memoryview.ContextSection

// MemoryScopeBinding resolves scope to its directory under the memory state
// root: personal memory is the root's memory directory, and project memory is
// the memory directory in that project's own state directory,
// projects/<Project.ID>. An error means the scope is unknown or not bound for
// the acting session.
func MemoryScopeBinding(projectID, scope string) (string, error) {
	return memoryview.ScopeBinding(projectID, scope)
}

// MemoryLocalPath validates that page is relative to its scope root and never
// escapes it.
func MemoryLocalPath(page string) (string, error) { return memoryview.LocalPath(page) }

// StampMemoryPage returns raw with updated and by stamps set when rel is a
// Markdown page, plus the notes the tool result should end with.
func StampMemoryPage(rel string, raw []byte, now time.Time, by string) (stamped []byte, notes string) {
	return memoryview.StampPage(rel, raw, now, by)
}

// MemoryReadIsMedia reports whether the native image or document parsers
// recognize a read's content at path as media.
func MemoryReadIsMedia(path, content string) bool { return memoryview.ReadIsMedia(path, content) }

// MemoryIndexSliceFooter returns the continuation footer for a sliced
// MEMORY.md index read when the rendered window ends before the last line.
func MemoryIndexSliceFooter(body, rendered, scope, toolName string) string {
	return memoryview.IndexSliceFooter(body, rendered, scope, toolName)
}

// MemorySearch runs the shared memory_search semantics over env's scope.
func MemorySearch(ctx context.Context, env *execenv.LocalExecutionEnvironment, pagePath string, args map[string]any) (string, error) {
	return memoryview.Search(ctx, env, pagePath, args)
}

// DecodeMemoryEdits decodes a memory_edit call's edits array into file edits.
func DecodeMemoryEdits(args map[string]any) ([]execenv.FileEdit, error) {
	return filetool.ParseFileEdits(args)
}

// PruneEmptyMemoryDirectories removes empty directories above file up to, but
// never including, env's scope root.
func PruneEmptyMemoryDirectories(env *execenv.LocalExecutionEnvironment, file string) {
	memoryview.PruneEmptyDirectories(env, file)
}

func memoryPageSizeNote(size int, withSkill bool) string {
	return memoryview.PageSizeNote(size, withSkill)
}

// sessionMemoryHost adapts Session to memoryview.Host without exposing Session
// internals to memoryview.
type sessionMemoryHost struct{ s *Session }

func (h sessionMemoryHost) ContextEnabled() bool             { return h.s.memoryContextEnabled() }
func (h sessionMemoryHost) SaveInstructionsEnabled() bool    { return h.s.memorySaveInstructionsEnabled() }
func (h sessionMemoryHost) GardeningSkillAvailable() bool    { return h.s.memoryGardeningSkillAvailable() }
func (h sessionMemoryHost) ProviderToolName(n string) string { return h.s.providerVisibleToolName(n) }
func (h sessionMemoryHost) FileToolTracker(env *execenv.LocalExecutionEnvironment) filetool.Tracker {
	return h.s.fileToolTracker(env)
}
func (h sessionMemoryHost) IsClosing() bool {
	h.s.mu.Lock()
	closing := h.s.closing
	h.s.mu.Unlock()
	return closing
}
func (h sessionMemoryHost) AppendMemoryContext(msg llm.Message) {
	h.s.appendTurnWithTranscriptMessage(schema.TurnMemoryContext, msg, msg)
}

func (s *Session) memoryHost() memoryview.Host { return sessionMemoryHost{s} }

func (s *Session) memoryDeps() memoryview.Deps {
	var done <-chan struct{}
	if s.sessionCtx != nil {
		done = s.sessionCtx.Done()
	}
	return memoryview.Deps{
		Disabled:    memoryNamespaceUnavailable(&s.cfg),
		StateRoot:   s.cfg.MemoryStateRoot,
		ProjectID:   s.cfg.MemoryProjectID,
		SessionID:   s.ID(),
		SessionDone: done,
		Clock:       s.sclock(),
		RealBudget:  s.cfg.testOnly.memoryRealBudget,
		BeforeIO:    s.cfg.testOnly.memoryBeforeIO,
	}
}

// homeMemoryProjectID binds a session saved before project memory the way
// launch binds a new one, resolving its own home directory rather than
// wherever the resume was invoked. A home that is relative or no longer
// resolves leaves the session unbound.
func homeMemoryProjectID(env execenv.ExecutionEnvironment, meta schema.SessionMeta) string {
	home := meta.HomeDir()
	if !filepath.IsAbs(home) {
		return ""
	}
	if local, ok := env.(*execenv.LocalExecutionEnvironment); ok {
		rooted := local.WithWorkingDirectory(home)
		defer func() { _ = rooted.DisposeSessionScratch() }()
		if rooted.SandboxReRootError() != nil {
			return ""
		}
		env = rooted
	}
	project, err := identifier.ResolveProjectWith(home, execenv.NewProjectResolver(env))
	if err != nil {
		return ""
	}
	return project.ID
}

func (s *Session) memoryContextEnabled() bool {
	return !s.cfg.DisableMemory && s.cfg.MemoryStateRoot != "" && s.reg != nil && s.reg.Get("memory_read") != nil
}

// gardeningMemorySkillName is the bundled skill whose instructions correct
// memory pages with memory_write, memory_edit and memory_delete.
const gardeningMemorySkillName = skill.GardeningMemorySkillName

// skillAvailableToSession reports whether this session may advertise and load a
// catalog skill.
func (s *Session) skillAvailableToSession(name string) bool {
	if d, ok := s.skills.Catalog().Entries[name]; ok {
		return s.skillAvailability().DescriptorAvailable(d)
	}
	return s.skillAvailability().SkillAvailable(name)
}

func (s *Session) skillAvailability() skill.SessionAvailability {
	return skill.SessionAvailability{
		MemorySaveAvailable:  s.memorySaveInstructionsEnabled(),
		RunningJobsAvailable: s.canInstructTool("delegate") || s.canInstructTool("job_watch") || s.canInstructTool("job_list"),
		WorktreeAvailable:    s.canInstructTool("manage_worktree") && !s.worktreeDisposeOnlySurface(),
		DisplayHTMLAvailable: s.canInstructTool("display_html"),
		TranscriptsAvailable: s.canInstructTool("read_transcript") || s.canInstructTool("find_session_transcripts"),
		CodeModeAvailable:    s.canInstructTool("run_code"),
	}
}

func (s *Session) memorySaveInstructionsEnabled() bool {
	if !s.memoryContextEnabled() {
		return false
	}
	for _, name := range memorySaveToolNames {
		if !s.canInstructTool(name) {
			return false
		}
	}
	return true
}

func (s *Session) memoryGardeningSkillAvailable() bool {
	if !s.skillAvailableToSession(gardeningMemorySkillName) || !s.canInstructTool("use_skill") {
		return false
	}
	for _, descriptor := range s.skills.Catalog().ModelEntries() {
		if descriptor.CatalogName == gardeningMemorySkillName {
			return true
		}
	}
	return false
}

func (s *Session) unavailableMemoryToolNames() []string {
	var denied []string
	for _, name := range nativeMemoryToolNames {
		if s.reg == nil || s.reg.Get(name) == nil {
			denied = append(denied, name)
		}
	}
	return denied
}

// filterUnavailableMemoryTools strips memory tools when disabled/unbound and
// strips save tools from delegates. Run after registration, before caching definitions.
func (s *Session) filterUnavailableMemoryTools() {
	if memoryNamespaceUnavailable(&s.cfg) {
		for name := range s.reg.RegisteredNames() {
			if strings.HasPrefix(name, "memory_") {
				s.reg.Remove(name)
			}
		}
		return
	}
	if s.isSubagentSession() {
		for _, name := range memorySaveToolNames {
			s.reg.Remove(name)
		}
	}
}

// memoryNamespaceUnavailable reports that cfg has no memory namespace, so
// filterUnavailableMemoryTools removes every memory_-prefixed tool name.
func memoryNamespaceUnavailable(cfg *SessionConfig) bool {
	return cfg.DisableMemory || cfg.MemoryStateRoot == ""
}

func registerMemoryTools(reg *tool.Registry, s *Session) error {
	return memoryview.RegisterTools(reg, &s.memory, s.memoryHost(), s.memoryDeps())
}

func (s *Session) openMemoryEnvironment(scope string) (*execenv.LocalExecutionEnvironment, error) {
	return s.memory.OpenEnvironment(s.memoryHost(), s.memoryDeps(), scope)
}

func (s *Session) closeMemoryEnvironments() {
	s.memory.Close()
}

func (s *Session) appendMemoryContext(sections []memoryContextSection) {
	s.memory.AppendContext(s.memoryHost(), sections)
}

func (s *Session) resetMemoryProjectionAfterCompaction() {
	s.memory.ResetAfterCompaction()
}

// restoreMemoryProjection seeds which scopes were observed in restored or
// forked history.
func (s *Session) restoreMemoryProjection(history []schema.Turn) {
	if memoryNamespaceUnavailable(&s.cfg) {
		return
	}
	var observed []string
	for _, turn := range history {
		if len(observed) == len(memoryScopes) {
			break
		}
		if turn.Kind != schema.TurnMemoryContext {
			continue
		}
		sections, _ := apptranscript.ParseMemoryContext(turn.Message.Text())
		for _, section := range sections {
			if section.Index != nil && slices.Contains(memoryScopes, section.Scope) && !slices.Contains(observed, section.Scope) {
				observed = append(observed, section.Scope)
			}
		}
	}
	s.memory.RestoreProjection(s.memoryDeps(), observed)
}

func (s *Session) maybeAppendMemoryContext(ctx context.Context, turnStart bool) {
	s.memory.MaybeAppendContext(ctx, s.memoryHost(), s.memoryDeps(), turnStart)
}

const (
	goalProgressMaxShellSummaries    = 8
	goalProgressMaxShellCommandRunes = 100
)

type sessionGoalHost struct {
	s *Session
}

func (s *Session) goalHost() sessionGoalHost {
	return sessionGoalHost{s: s}
}

func (s *Session) goalDeps() goal.Deps {
	return goal.Deps{
		Now:                       func() time.Time { return s.sclock().Now() },
		BeforeInterventionPublish: s.cfg.testOnly.beforeGoalInterventionPublish,
	}
}

func (h sessionGoalHost) Emit(data events.EventData) { h.s.emit(data) }

func (h sessionGoalHost) AppendSteering(text string) {
	h.s.appendTurn(schema.TurnSteering, llm.User(text))
}

func (h sessionGoalHost) HasWakePendingDependents() bool {
	return h.s.hasWakePendingDependents()
}

func (h sessionGoalHost) HasRunnableUserInput() bool {
	return h.s.hasRunnableUserInput()
}

func (h sessionGoalHost) HasInlineDrainableTerminalCompletion() bool {
	return h.s.hasInlineDrainableTerminalCompletion()
}

func (h sessionGoalHost) PrepareProgressEval() (goal.ProgressEvalInput, error) {
	if h.s.auxLLM == nil {
		return goal.ProgressEvalInput{}, errors.New("goal progress evaluator: cheap caller unavailable")
	}
	if h.s.currentProfile() == nil {
		return goal.ProgressEvalInput{}, errors.New("goal progress evaluator: profile unavailable")
	}
	h.s.mu.Lock()
	hist := goal.ProgressHistoryTail(h.s.history)
	h.s.mu.Unlock()
	hydrated := h.s.hydration.HydrateTurnsBestEffort(h.s.TranscriptPath(), h.s.stateDir, hist)

	var rt goal.ProgressRuntime
	if h.s.jobManager != nil {
		shells := h.s.jobManager.runningBackgroundShells()
		if len(shells) > goalProgressMaxShellSummaries {
			shells = shells[:goalProgressMaxShellSummaries]
		}
		if len(shells) > 0 {
			rt.RunningBackgroundShells = make([]string, 0, len(shells))
			for _, sh := range shells {
				cmd := delivery.LimitWatchText(strings.Join(strings.Fields(sh.Command), " "), goalProgressMaxShellCommandRunes)
				rt.RunningBackgroundShells = append(rt.RunningBackgroundShells, sh.ID+": "+cmd)
			}
		}
	}
	if h.s.delegateController != nil {
		rt.RunningDelegates = h.s.delegateController.wakePendingDelegateCountFor(h.s, 0)
	}
	return goal.ProgressEvalInput{History: hydrated, Runtime: rt}, nil
}

func (h sessionGoalHost) CompleteProgressEval(ctx context.Context, req llm.Request) (string, error) {
	profile := h.s.currentProfile()
	if profile == nil {
		return "", errors.New("goal progress evaluator: profile unavailable")
	}
	completion, err := h.s.auxLLM.Complete(h.s.apiLogContext(ctx), profile, singlecall.CompleteRequest{Request: req})
	if err != nil {
		return "", err
	}
	return completion.Response.Text(), nil
}

// SetKickFunc registers the callback an idle SetGoal uses to start the goal loop
// immediately by feeding the first continuation prompt back into the serve loop's
// input channel. The agent module must not import server, so serve.go wires this.
func (s *Session) SetKickFunc(f func(prompt string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kickFunc = f
}

// SetGoal sets the session's objective and starts (or arms) the goal loop.
func (s *Session) SetGoal(ctx context.Context, objective string) (started bool, err error) {
	_ = ctx
	release, admissionErr := s.beginRetirementMutation("autonomous")
	if admissionErr != nil {
		return false, admissionErr
	}
	defer release()
	objective, err = goal.ValidateObjective(objective)
	if err != nil {
		return false, err
	}
	s.goal.Lock()
	s.mu.Lock()
	inTurn, hold := s.goal.SetLocked(objective, s.sclock().Now())
	kick := s.kickFunc
	pendingAsk := s.questions.HasQuestions()
	if s.questions.ClearAwaitingAnswerIfNoQuestions() {
		s.syncIdleBlockedLocked()
		if s.state == SessionAwaiting {
			s.setStateIfOpenLocked(SessionIdle)
		}
	}
	promptWarning := s.refreshGoalPromptCachesLocked()
	s.mu.Unlock()
	s.reportPromptRenderFailure(promptWarning)
	s.goal.EmitCurrentState(s.goalHost())
	s.goal.Unlock()
	s.syncGoalHoldTimer(hold)
	s.maybeAutoSave()

	if inTurn || kick == nil || pendingAsk {
		return false, nil
	}
	kick(goal.Render(objective))
	return true, nil
}

// ClearGoal removes the session's goal.
func (s *Session) ClearGoal() error {
	release, err := s.beginRetirementMutation("autonomous")
	if err != nil {
		return err
	}
	defer release()
	s.goal.Lock()
	s.mu.Lock()
	hold := s.goal.ClearLocked()
	promptWarning := s.refreshGoalPromptCachesLocked()
	s.mu.Unlock()
	s.reportPromptRenderFailure(promptWarning)
	s.goal.EmitCurrentState(s.goalHost())
	s.goal.Unlock()
	s.syncGoalHoldTimer(hold)
	s.maybeAutoSave()
	return nil
}

func (s *Session) refreshGoalPromptCachesLocked() string {
	if s.reg == nil {
		return ""
	}
	s.rebuildToolDefsCache()
	promptWarning, _ := s.refreshSystemPromptCache(s.env)
	return promptWarning
}

func (s *Session) syncGoalHoldTimer(hold goal.HoldTimerUpdate) {
	if hold.Epoch != 0 {
		s.jobManager.syncGoalHold(hold.Active, hold.Epoch)
	}
}

func (s *Session) recordGoalEnded(snap goal.Snapshot) {
	s.recordNotice(schema.NoticeInfo{
		Kind:      schema.NoticeGoalEnded,
		GoalEnded: &schema.GoalEndedNotice{Status: string(snap.Status), Reason: snap.StopReason, Iterations: snap.Iterations},
	})
	s.emit(events.GoalEndedData{
		Status:     string(snap.Status),
		Reason:     snap.StopReason,
		Iterations: snap.Iterations,
	})
}

// GoalStatus reports the session's current /goal lifecycle state.
func (s *Session) GoalStatus() (status string, iterations int, ok bool) {
	return s.goal.Status()
}

func (s *Session) getOrCreateGoalStore() *goal.Store {
	return s.goal.Store()
}

func (s *Session) toolResultsMadeProgress(results []tool.ExecResult) bool {
	return goal.ToolResultsMadeProgress(results, s.resultToolName(), s.reg, func() (*codemode.WorkspaceStore, string) {
		return s.codeMode.GoalWorkspaceSnapshot()
	})
}

// hasWakePendingDependents reports whether the session owns work guaranteed to
// deliver a future wake. It takes delegate-controller and job-manager locks and
// must never be called with goal.Runtime.mu or s.mu held.
func (s *Session) hasWakePendingDependents() bool {
	if s == nil {
		return false
	}
	if s.jobManager.hasSupervisedRunningJobs() {
		return true
	}
	return s.delegateController.hasWakePendingDelegateFor(s)
}

func (s *Session) resetGoalHandoff() {
	s.mu.Lock()
	s.goal.ResetHandoffLocked()
	s.mu.Unlock()
}

func (s *Session) noteGoalBoundary(b goal.Boundary) {
	s.mu.Lock()
	s.goal.NoteBoundaryLocked(b)
	s.mu.Unlock()
}

func (s *Session) armInlineGoalContinuation() {
	s.mu.Lock()
	s.goal.ArmInlineLocked()
	s.mu.Unlock()
}

func (s *Session) takeGoalHandoff() goal.Handoff {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.goal.TakeHandoffLocked()
}

func (s *Session) takeContinuationRunSignalsLocked() (stoodDown, loopDetected bool) {
	stoodDown = s.contStoodDown
	s.contStoodDown = false
	if s.contLoopTracked {
		loopDetected = s.loopDetectionCount > s.contLoopBefore
		s.contLoopTracked = false
	}
	return stoodDown, loopDetected
}

func (s *Session) hasRunnableUserInput() bool {
	if s.pendingQueueDepth() > 0 {
		return true
	}
	if s.steeringParkedNow() || (s.clientMutations != nil && s.clientMutations.Committed().QueueHeld) {
		return false
	}
	return s.hasPendingUserSteering()
}

func (s *Session) hasInlineDrainableNotification() bool {
	if s.hasAcceptedTerminalCommunicate() {
		return false
	}
	return s.peekNotifications() > 0 || s.pendingRootDelegateAttention()
}

func (s *Session) hasInlineDrainableTerminalCompletion() bool {
	if s.hasAcceptedTerminalCommunicate() {
		return false
	}
	if s.pendingRootDelegateAttention() {
		return true
	}
	s.pendingJobNotifsMu.Lock()
	defer s.pendingJobNotifsMu.Unlock()
	return s.jobNotifs.Has(delivery.JobNotificationKindTerminal)
}

func (s *Session) evaluateGoalProgress(ctx context.Context, eval goal.EvalState, loopDetected bool) (goal.ProgressVerdict, error) {
	return s.goal.EvaluateProgress(ctx, s.goalHost(), eval, loopDetected)
}

func (s *Session) evaluateDueGoalProgressAtContinuationStart(ctx context.Context, fallbackInput string, goalOrigin bool) (string, bool, error) {
	evalState, due := s.getOrCreateGoalStore().DueEvaluation()
	s.mu.Lock()
	s.goal.MarkDriveLocked(goalOrigin, due, fallbackInput, evalState)
	wired := s.kickFunc != nil && s.notifyFunc != nil
	s.mu.Unlock()

	eff, err := s.goal.EvaluateDueProgressAtContinuationStart(ctx, s.goalDeps(), s.goalHost(), goal.DueProgressInput{
		EvalState:     evalState,
		Due:           due,
		FallbackInput: fallbackInput,
		Wired:         wired,
	})
	if err != nil {
		return "", false, err
	}
	if eff.WaitCheckGeneration != 0 {
		s.goal.Lock()
		waitEval, waitOK := s.getOrCreateGoalStore().EvaluationSnapshot()
		sameGoal := waitOK && waitEval.Generation == eff.WaitCheckGeneration
		if sameGoal {
			s.mu.Lock()
			s.goal.SetDependentsHeldLocked(true)
			s.mu.Unlock()
		}
		s.goal.Unlock()
		if sameGoal {
			s.maybeAutoSave()
			return "", false, nil
		}
		if waitOK {
			if s.hasRunnableUserInput() {
				return "", false, nil
			}
			return fallbackInput, true, nil
		}
		return "", false, nil
	}
	if eff.Ended != nil {
		s.recordGoalEnded(*eff.Ended)
	}
	if eff.AutoSave {
		s.maybeAutoSave()
	}
	return eff.Input, eff.Proceed, nil
}

func (s *Session) armGoalContinuation(progressed, wasContinuation bool) (string, bool) {
	var hold goal.WakeHold
	if s.goal.IsActive() {
		s.mu.Lock()
		quietYield := s.quietBoundaryLocked()
		wired := s.kickFunc != nil && s.notifyFunc != nil
		s.mu.Unlock()
		if wired {
			if when := goal.HoldOnWake(wasContinuation, progressed, quietYield); when != goal.NoHold && s.hasWakePendingDependents() {
				hold = when
			}
		}
	}
	s.mu.Lock()
	admittedID := s.goal.TakeContIdentityLocked()
	stoodDown, loopDetected := s.takeContinuationRunSignalsLocked()
	s.mu.Unlock()

	s.goal.Lock()
	s.mu.Lock()
	dependentsHeld := s.goal.DependentsHeldLocked()
	s.mu.Unlock()
	eff := s.goal.ArmContinuationLocked(s.goalHost(), goal.ArmContinuationInput{
		Progressed:      progressed,
		WasContinuation: wasContinuation,
		Hold:            hold,
		AdmittedID:      admittedID,
		StoodDown:       stoodDown,
		LoopDetected:    loopDetected,
		DependentsHeld:  dependentsHeld,
		Now:             s.sclock().Now(),
	})
	if eff.MarkHeld {
		s.mu.Lock()
		s.goal.SetDependentsHeldLocked(true)
		s.mu.Unlock()
	}
	s.goal.Unlock()

	if eff.Ended != nil {
		s.recordGoalEnded(*eff.Ended)
	}
	if eff.AutoSave {
		s.maybeAutoSave()
	}
	return eff.Prompt, eff.Continue
}

func (s *Session) recordExternalGoalProgress() {
	if s.goal.RecordExternalProgress(s.goalHost(), s.sclock().Now()) {
		s.maybeAutoSave()
	}
}

func (s *Session) clearGoalDependentsHoldOnAdmission() {
	s.mu.Lock()
	hold := s.goal.ClearDependentsHoldLocked()
	s.mu.Unlock()
	s.syncGoalHoldTimer(hold)
}

func (s *Session) holdGoalForQuietYield() bool {
	if !s.goal.IsActive() {
		return false
	}
	s.mu.Lock()
	canHold := s.quietBoundaryLocked() && s.kickFunc != nil && s.notifyFunc != nil
	s.mu.Unlock()
	if !canHold || !s.hasWakePendingDependents() {
		return false
	}
	s.goal.Lock()
	active := s.goal.IsActive()
	if active {
		s.mu.Lock()
		s.goal.SetDependentsHeldLocked(true)
		s.mu.Unlock()
	}
	s.goal.Unlock()
	return active
}

func (s *Session) reportGoalEnded() {
	if snap, ok := s.goal.TakeTerminalReport(); ok {
		s.recordGoalEnded(snap)
	}
}

func (s *Session) settleGoalOnIdle() bool {
	s.mu.Lock()
	probe := s.goal.DependentsHoldActiveLocked()
	s.mu.Unlock()
	wakePending := probe && s.hasWakePendingDependents()

	s.mu.Lock()
	kick := s.kickFunc
	eff := s.goal.SettleOnIdleLocked(goal.IdleSettleInput{
		KickAvailable:  kick != nil,
		WaitingOnHuman: s.questions.HasPendingAskOrAnswer(),
		SteeringParked: s.inbox.SteeringParkedNow(s.questions.HasQuestions()),
		WakePending:    wakePending,
	})
	s.mu.Unlock()
	s.syncGoalHoldTimer(eff.Hold)
	if eff.Prompt != "" {
		kick(eff.Prompt)
		return true
	}
	return false
}

func (s *Session) terminateGoalOnError(ctx context.Context, err error) {
	_, isUserInterrupt := interruptDrainConfig(ctx, err)
	eff := s.goal.TerminateOnError(s.goalHost(), goal.TerminateInput{
		Err:            err,
		UserInterrupt:  isUserInterrupt,
		RootShutdown:   goalRootShutdown(ctx, err),
		AwaitingAnswer: s.AwaitingAnswer(),
		Now:            s.sclock().Now(),
	})
	if eff.SteeringText != "" {
		s.appendTurn(schema.TurnSteering, llm.User(eff.SteeringText))
	}
	if eff.Ended != nil {
		s.recordGoalEnded(*eff.Ended)
	}
	if eff.AutoSave {
		s.maybeAutoSave()
	}
}

func (s *Session) setGoalTerminal(status goal.Status, reason string) (goal.Snapshot, bool) {
	return s.goal.SetTerminal(s.goalHost(), status, reason, s.sclock().Now())
}

func (s *Session) transitionGoalTerminal(status goal.Status, reason string) (goal.Snapshot, goal.SetTerminalResult) {
	return s.goal.TransitionTerminal(s.goalHost(), status, reason, s.sclock().Now())
}

// goalRootShutdown reports whether err is a cancellation that came from the
// root/daemon context being torn down rather than a genuine per-turn failure.
func goalRootShutdown(ctx context.Context, err error) bool {
	if !errors.Is(err, context.Canceled) {
		return false
	}
	cfg, ok := ctx.Value(queuedInputDrainContextKey{}).(queuedInputDrainConfig)
	if !ok || cfg.rootCtx == nil {
		return false
	}
	return cfg.rootCtx.Err() != nil
}

const (
	taskCompletionMachineBlockStart = "<evener-task-completion>"
	taskCompletionMachineBlockEnd   = "</evener-task-completion>"
)

// TaskCurrentSteering is the public entry to sysmsg.FormatCurrentTaskSteering
// for callers outside this package (the ACP worker's MCP task surface).
func TaskCurrentSteering(task taskpkg.Task, canUseTaskList bool) string {
	return sysmsg.FormatCurrentTaskSteering(task, canUseTaskList)
}

// taskReminderFull generates the full task list for post-compaction injection,
// wrapped as a SYSTEM-REMINDER so the model treats it as steering rather than
// conversational content.
func taskReminderFull(store *taskpkg.TaskStore) string {
	return sysmsg.RenderTaskListReminder(store.View(), false)
}

// taskReminderFullWithPrompts is the plan a delegate receives at spawn: every
// step's description, status, effort, and prompt. A delegate works a multi-step
// job, and a later step's instructions often decide what the first step must
// build, so a step that sees only its own prompt cannot plan for the rest.
//
// Why the plan is announced: on a fixture whose later step needed a function
// only its own prompt named, delegates given the whole plan finished 30 of 30
// runs and delegates given only their first step finished 22 of 30 (Fisher
// exact, two-sided p=0.005), using 12% fewer tokens. One model, one fixture —
// enough to choose this default, not a general claim about task planning.
func taskReminderFullWithPrompts(tasks []taskpkg.Task) string {
	return sysmsg.RenderTaskListReminder(tasks, true)
}

// taskReminderForInactivity re-emits the current task's steering message when
// the agent has gone quiet but still has work in progress. Returns empty when
// nothing is in_progress — there is no "current step" to re-state.
func taskReminderForInactivity(store *taskpkg.TaskStore, canUseTaskList bool) string {
	current, ok := store.CurrentInProgress()
	if !ok {
		return ""
	}
	return sysmsg.FormatCurrentTaskSteering(current, canUseTaskList)
}

// steerDelegatePlan announces a delegate's seeded plan, and the step it should
// work first. A delegate works the list in order, and a later step's prompt
// often decides what the first one must build; announcing only the first step
// makes the rest discoverable solely by asking for them.
//
// The step to work first is the first in-progress task, which is not always the
// first task: a role's workflow can put its own steps before the parent_tasks
// slot. One message carries both, so a crash cannot leave the plan announced
// with no step to work.
func steerDelegatePlan(sess *Session, store *taskpkg.TaskStore) error {
	// One snapshot serves the plan and the current-step lookup; each store read
	// clones every task.
	plan := taskReminderFullWithPrompts(store.View())
	if plan == "" {
		return nil
	}
	if sess.cfg.ToolsOnly {
		sess.mu.Lock()
		sess.externalStartupContext = append(sess.externalStartupContext, plan)
		sess.mu.Unlock()
		return nil
	}
	return sess.steerKind(plan, events.SteeringKindTaskList)
}

// hasTaskListAnnouncement reports whether this session has already been given a
// task-list announcement, from either durable record: a delivery recorded in
// its transcript, or steering still waiting in its queue. A crash can land
// between the task store write and the steering write, so a non-empty store
// alone does not prove the delegate was ever told its plan.
func (s *Session) hasTaskListAnnouncement() bool {
	s.mu.Lock()
	if s.inbox.HasSteeringKind(events.SteeringKindTaskList) {
		s.mu.Unlock()
		return true
	}
	s.mu.Unlock()

	if s.stateDir == "" || s.id == "" {
		return false
	}
	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(s.stateDir, s.id), s.stateDir)
	if err != nil {
		// An unreadable transcript cannot prove delivery. Announcing again is
		// the safer error: a repeated plan wastes context, a lost one costs the
		// delegate its plan.
		return false
	}
	for _, entry := range data.Entries {
		if entry.Turn.SteeringKind == events.SteeringKindTaskList {
			return true
		}
	}
	return false
}

// taskReminderAllDone signals that the agent has completed all tasks on its
// list and should either add new work or finish up. resultTool is the session's
// own name for the result tool, which a session may rename — "communicate" is
// a tool some sessions do not have; an empty name ends the instruction without
// naming a tool.
func taskReminderAllDone(resultTool string) string {
	return sysmsg.ReminderBlock("You have completed all tasks on your task list. " +
		"If you have other work to do, add it to the task list now. " +
		finalOutputInstruction(resultTool) + "\n")
}

func finalOutputInstruction(resultTool string) string {
	if resultTool == "" {
		return "Otherwise, deliver your final output."
	}
	return "Otherwise, deliver your final output with the " + resultTool + " tool."
}

func finalOutputInstructionAfterDelegates(resultTool string) string {
	if resultTool == "" {
		return "Otherwise, deliver your final output after that result."
	}
	return "Otherwise, deliver your final output with the " + resultTool + " tool after that result."
}

// taskReminderAllDoneWhileDelegatesRun keeps the completion signal from
// becoming a premature close instruction when this session is synchronously
// waiting for one or more delegates. The IDs come from the delegate
// controller's live inline waiters; background and terminal delegates are not
// included.
func taskReminderAllDoneWhileDelegatesRun(resultTool string, delegateIDs []string) string {
	var reminder string
	if len(delegateIDs) == 0 {
		reminder = taskReminderAllDone(resultTool)
	} else {
		reminder = sysmsg.ReminderBlock("You have completed all tasks on your task list, but delegate(s) " + strings.Join(delegateIDs, ", ") +
			" are still running. Wait for their result before deciding whether to finish. " +
			"If you have other work to do, add it to the task list after the delegate result arrives. " +
			finalOutputInstructionAfterDelegates(resultTool) + "\n")
	}
	return reminder + "\n" + formatTaskCompletionMachineBlock(taskCompletionSteeringData(delegateIDs))
}

// taskReminderTerminalWhileDelegatesRun preserves the completed-all-tasks
// reminder for a fully done list, while accurately describing a list whose
// terminal state includes cancelled tasks.
func taskReminderTerminalWhileDelegatesRun(resultTool string, delegateIDs []string, allDone bool) string {
	if allDone {
		return taskReminderAllDoneWhileDelegatesRun(resultTool, delegateIDs)
	}
	var reminder string
	if len(delegateIDs) == 0 {
		reminder = sysmsg.ReminderBlock("No actionable tasks remain on your task list. " +
			"If you have other work to do, add it to the task list now. " +
			finalOutputInstruction(resultTool) + "\n")
	} else {
		reminder = sysmsg.ReminderBlock("No actionable tasks remain on your task list, but delegate(s) " + strings.Join(delegateIDs, ", ") +
			" are still running. Wait for their result before deciding whether to finish. " +
			"If you have other work to do, add it to the task list after the delegate result arrives. " +
			finalOutputInstructionAfterDelegates(resultTool) + "\n")
	}
	return reminder + "\n" + formatTaskCompletionMachineBlock(taskCompletionSteeringData(delegateIDs))
}

// TaskCompletionSteering is taskReminderTerminalWhileDelegatesRun for callers
// outside this package (the ACP worker's MCP task surface).
func TaskCompletionSteering(resultTool string, delegateIDs []string, allDone bool) string {
	return taskReminderTerminalWhileDelegatesRun(resultTool, delegateIDs, allDone)
}

func taskCompletionSteeringData(delegateIDs []string) events.TaskCompletionSteeringData {
	state := events.TaskCompletionReadyForFinalOutput
	if len(delegateIDs) != 0 {
		state = events.TaskCompletionWaitingForBlockingDelegates
	}
	return events.TaskCompletionSteeringData{
		CompletionState:     state,
		BlockingDelegateIDs: append([]string{}, delegateIDs...),
	}
}

func formatTaskCompletionMachineBlock(completion events.TaskCompletionSteeringData) string {
	payload, err := json.Marshal(completion)
	if err != nil {
		panic(fmt.Sprintf("marshal task completion steering: %v", err))
	}
	return taskCompletionMachineBlockStart + string(payload) + taskCompletionMachineBlockEnd
}

// TaskToolState is the task-list mutation snapshot carried to human clients.
type TaskToolState = tasktool.State

// TaskToolStateSnapshot renders the native task_list State: each task plus the
// started/settled markers for the statuses those markers describe.
func TaskToolStateSnapshot(tasks []taskpkg.Task, started map[int]bool, settled map[int]bool) []TaskToolState {
	return tasktool.StateSnapshot(tasks, started, settled)
}

// TaskToolMutation is the headless outcome of applying one task_list mutation.
type TaskToolMutation = tasktool.Mutation

// ApplyTaskToolMutation applies one decoded task_list mutation headlessly.
func ApplyTaskToolMutation(store *taskpkg.TaskStore, adds []taskpkg.TaskInput, updates []taskpkg.TaskUpdate, beforeAutoAdvance func()) (TaskToolMutation, error) {
	return tasktool.ApplyMutation(store, adds, updates, beforeAutoAdvance)
}

// DecodeTaskListArgs is the public typed decode of one task_list call: the
// same decoding the native handler runs, shared with the ACP surface.
func DecodeTaskListArgs(args map[string]any, withReasoningEffort bool) (adds []taskpkg.TaskInput, updates []taskpkg.TaskUpdate, err error) {
	return tasktool.Decode(args, withReasoningEffort)
}

func (s *Session) getOrCreateTaskStore() *taskpkg.TaskStore {
	s.taskStoreOnce.Do(func() {
		if s.cfg.ExternalTaskStore != nil {
			s.taskStore = s.cfg.ExternalTaskStore
			return
		}
		if s.cfg.spawn.sharedTaskStore != nil {
			s.taskStore = s.cfg.spawn.sharedTaskStore
			return
		}
		dir := s.stateDir
		if dir == "" {
			dir = s.currentEnv().WorkingDirectory()
		}
		s.taskStore = taskpkg.NewTaskStore(dir, s.id)
		// The store reports a list that does not load to whoever asks for it.
		_ = s.taskStore.Load()
	})
	return s.taskStore
}

// taskStoreOwnerSessionID names the session whose durable task store backs this
// session's task view. Shared descendants retain the original owner's identity.
func (s *Session) taskStoreOwnerSessionID() string {
	if owner := s.cfg.spawn.sharedTaskStoreOwnerSessionID; owner != "" {
		return owner
	}
	return s.id
}

// maybeInjectTaskReminder checks whether a task-related steering message
// should be injected before the next LLM call. Returns the message and its
// events.SteeringKind*, or ("", "") when no reminder fires.
func (s *Session) maybeInjectTaskReminder() (string, string) {
	s.mu.Lock()
	totalRounds := s.totalRounds
	lastRound := s.taskToolLastRound
	everUsed := s.taskToolEverUsed
	s.mu.Unlock()

	roundsSinceUse := totalRounds - lastRound

	// Tasks exist, not used in 25+ rounds.
	if everUsed && roundsSinceUse >= 25 {
		store := s.getOrCreateTaskStore()
		if len(store.View()) > 0 {
			s.mu.Lock()
			s.taskToolLastRound = totalRounds
			s.mu.Unlock()
			return taskReminderForInactivity(store, s.canInstructTool("task_list")), events.SteeringKindTaskInactive
		}
	}

	return "", ""
}

// TasksWithError returns one coherent snapshot of the session's task list and
// its availability error.
func (s *Session) TasksWithError() ([]taskpkg.Task, error) {
	return s.getOrCreateTaskStore().ViewWithError()
}

// Tasks returns a snapshot of the session's task list.
func (s *Session) Tasks() []taskpkg.Task {
	tasks, _ := s.TasksWithError()
	return tasks
}
