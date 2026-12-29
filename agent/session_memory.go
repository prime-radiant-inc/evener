package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/memoryview"
	"primeradiant.com/evener/agent/memorypages"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

var nativeMemoryToolNames = []string{"memory_read", "memory_write", "memory_edit", "memory_search", "memory_delete"}

// memorySaveToolNames are the native memory tools that change pages; a
// delegate gets only memoryReadToolNames.
var (
	memorySaveToolNames = []string{"memory_write", "memory_edit", "memory_delete"}
	memoryReadToolNames = []string{"memory_read", "memory_search"}
)

// memoryScopes lists every memory scope in projection order.
var memoryScopes = []string{"personal", "project"}

// memoryScopeBinding resolves scope to its directory under the memory state
// root through the shared MemoryScopeBinding.
func (s *Session) memoryScopeBinding(scope string) (string, error) {
	return MemoryScopeBinding(s.cfg.MemoryProjectID, scope)
}

// MemoryScopeBinding resolves scope to its directory under the memory state
// root: personal memory is the root's memory directory, and project memory is
// the memory directory in that project's own state directory,
// projects/<Project.ID>. An error means the scope is unknown or not bound for
// the acting session.
//
// Every entry under memory/ belongs to personal memory, and nothing reads or
// excludes the earlier memory/personal/, memory/projects/<id>/ and
// memory/sessions/ directories. That is deliberate: the product chose no
// migration code and no fallback for the old layout, and each host moves its
// files once by hand (a one-time script outside the repo) when it upgrades.
func MemoryScopeBinding(projectID, scope string) (string, error) {
	switch scope {
	case "personal":
		return "memory", nil
	case "project":
		if projectID == "" || !filepath.IsLocal(projectID) || strings.ContainsAny(projectID, `/\\`) || projectID == "." {
			return "", errors.New("project memory is not bound")
		}
		return filepath.Join("projects", projectID, "memory"), nil
	default:
		return "", fmt.Errorf("unknown memory scope %q", scope)
	}
}

// homeMemoryProjectID binds a session saved before project memory the way
// launch binds a new one, resolving its own home directory rather than
// wherever the resume was invoked. A home that is relative (it meant something
// only to the process that saved it) or no longer resolves leaves the session
// unbound.
func homeMemoryProjectID(env execenv.ExecutionEnvironment, meta schema.SessionMeta) string {
	home := meta.HomeDir()
	if !filepath.IsAbs(home) {
		return ""
	}
	// A local environment confines command working directories to its own
	// root, which is the resume directory, so the resolver's git fallback runs
	// from a clone rooted at home. The clone's probe scratch goes with it. A
	// sandbox that cannot re-root to home leaves the session unbound rather
	// than probing home unconfined.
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
// memory pages with memory_write, memory_edit and memory_delete. The shared
// skill package owns the name and the availability mapping.
const gardeningMemorySkillName = skill.GardeningMemorySkillName

// skillAvailableToSession reports whether this session may advertise and load a
// catalog skill. The gardening-memory skill corrects pages with the memory save
// tools, so a session without them (a delegate, a memory-disabled session, or a
// profile that denies a save tool) must neither see it in its catalog nor
// activate it. skill.SessionAvailability also gates the other tool guides.
func (s *Session) skillAvailableToSession(name string) bool {
	if d, ok := s.skills.Entries[name]; ok {
		return s.skillAvailability().DescriptorAvailable(d)
	}
	return s.skillAvailability().SkillAvailable(name)
}

// skillAvailability is the capability verdict this session's own registry
// supports. skillAvailableToSession is its name-scoped form; the role-preload
// filter computes it once for every name it checks.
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

// memorySaveInstructionsEnabled gates text that tells the model to write or
// correct memory: a session that can read but not write memory still gets its
// indexes and read guidance, never instructions it cannot follow.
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

type memoryEnvironmentFlight struct {
	done chan struct{}
	env  *execenv.LocalExecutionEnvironment
	err  error
}

// renderMemoryScope migrates a hand-written index if one remains and the
// session can write memory (memorySaveInstructionsEnabled), then renders the
// scope's pages into p: "current", or "missing" when the scope has no pages.
// Migration edits existing pages and removes the root MEMORY.md, so it needs
// the same write, edit and delete access the save instructions do; any other
// session renders the pages as they are, with fallback descriptions, until a
// writing session migrates. A failed migration never blocks the rendering;
// the next one retries it. A failed listing leaves p as it was.
// ctx is threaded to the listing and any migration it runs, so a cancelled
// memory read ends a read parked on a stream.
func (s *Session) renderMemoryScope(ctx context.Context, env *execenv.LocalExecutionEnvironment, p *memoryview.Projection) error {
	if s.memorySaveInstructionsEnabled() {
		if err := memorypages.MigrateScopeCtx(ctx, env); err != nil {
			slog.Warn("memory migration failed; will retry on the next render", "session", s.ID(), "error", err)
		}
	}
	pages, err := memorypages.ListPagesCtx(ctx, env)
	if err != nil {
		return err
	}
	if len(pages) == 0 {
		p.Status, p.Content, p.Index, p.Truncated = "missing", "", "", false
		return nil
	}
	p.Status = "current"
	p.Content, p.Index, p.Truncated = memorypages.ProjectIndex(pages, memorypages.ProjectionCap)
	return nil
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

// Profiles and extensions cannot advertise placeholders for disabled or
// unbound native memory. A delegate never saves memory, whatever its role
// grants: it reports what it learned to the session that started it, which
// decides what to keep, so a delegate keeps only read and search. Run after
// registration, before caching definitions.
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
// filterUnavailableMemoryTools removes every memory_-prefixed tool name. It is
// the single owner of that predicate: the result tool's registration refuses a
// memory_ name on exactly this condition (registerCommunicateTool), and the two
// must not diverge. Session.memoryContextEnabled is deliberately NOT used — it
// consults the registry, which is not yet installed while core tools register.
// It takes the config by pointer for the reason interactiveRootSession does.
func memoryNamespaceUnavailable(cfg *SessionConfig) bool {
	return cfg.DisableMemory || cfg.MemoryStateRoot == ""
}

// openMemoryEnvironment opens scope, creating its directory if it is absent.
func (s *Session) openMemoryEnvironment(scope string) (*execenv.LocalExecutionEnvironment, error) {
	if s.cfg.DisableMemory || s.cfg.MemoryStateRoot == "" {
		return nil, errors.New("memory is disabled or unbound")
	}
	relative, err := s.memoryScopeBinding(scope)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	closing := s.closing
	s.mu.Unlock()
	if closing {
		return nil, errors.New("session is closing")
	}
	s.memoryMu.Lock()
	if s.memoryClosed {
		s.memoryMu.Unlock()
		return nil, errors.New("session is closing")
	}
	if flight := s.memoryEnvFlights[scope]; flight != nil {
		s.memoryMu.Unlock()
		<-flight.done
		return flight.env, flight.err
	}
	flight := &memoryEnvironmentFlight{done: make(chan struct{})}
	if s.memoryEnvFlights == nil {
		s.memoryEnvFlights = make(map[string]*memoryEnvironmentFlight)
	}
	s.memoryEnvFlights[scope] = flight
	previous, root := s.memoryEnvs[scope], s.memoryRoots[scope]
	s.memoryMu.Unlock()

	// Root creation can stall too. Never hold session locks across host I/O.
	err = s.beforeMemoryIO(scope, "setup")
	var env *execenv.LocalExecutionEnvironment
	if err == nil && root == nil {
		root, err = execenv.NewConfinedFileRoot(s.cfg.MemoryStateRoot, relative)
	}
	if err == nil {
		env, err = root.Open(previous)
	}
	s.memoryMu.Lock()
	delete(s.memoryEnvFlights, scope)
	var retire *execenv.LocalExecutionEnvironment
	if s.memoryClosed {
		if env != previous {
			retire = env
		}
		env, err = nil, errors.New("session is closing")
	} else {
		if root != nil {
			if s.memoryRoots == nil {
				s.memoryRoots = make(map[string]*execenv.ConfinedFileRoot)
			}
			s.memoryRoots[scope] = root
		}
		// Keep previous alive on a qualification fault, but do not hand it out.
		// A later access retries beneath the same captured host authority.
		if env != nil {
			if s.memoryEnvs == nil {
				s.memoryEnvs = make(map[string]*execenv.LocalExecutionEnvironment)
			}
			s.memoryEnvs[scope] = env
			if previous != env && s.memoryEnvUsers[previous] == 0 {
				retire = previous
			}
		}
	}
	closed := s.memoryClosed
	s.memoryMu.Unlock()
	if retire != nil {
		retire.Cleanup()
	}
	if closed && root != nil {
		root.Close()
	}
	s.memoryMu.Lock()
	flight.env, flight.err = env, err
	close(flight.done)
	s.memoryMu.Unlock()
	return env, err
}

// Lease the environment before the external pre-I/O boundary. Requalification
// and Close stop admitting it, but cannot retire it until this operation ends.
func (s *Session) acquireMemoryEnvironment(scope string) (*execenv.LocalExecutionEnvironment, func(), error) {
	for {
		env, err := s.openMemoryEnvironment(scope)
		if err != nil {
			return nil, nil, err
		}
		s.memoryMu.Lock()
		if s.memoryClosed {
			s.memoryMu.Unlock()
			return nil, nil, errors.New("session is closing")
		}
		if s.memoryEnvs[scope] != env {
			s.memoryMu.Unlock()
			continue
		}
		if s.memoryEnvUsers == nil {
			s.memoryEnvUsers = make(map[*execenv.LocalExecutionEnvironment]int)
		}
		s.memoryEnvUsers[env]++
		s.memoryMu.Unlock()
		return env, func() {
			s.memoryMu.Lock()
			s.memoryEnvUsers[env]--
			unused := s.memoryEnvUsers[env] == 0
			if unused {
				delete(s.memoryEnvUsers, env)
			}
			retire := unused && (s.memoryClosed || s.memoryEnvs[scope] != env)
			s.memoryMu.Unlock()
			if retire {
				env.Cleanup()
			}
		}, nil
	}
}

func (s *Session) beforeMemoryIO(scope, operation string) error {
	if fn := s.cfg.testOnly.memoryBeforeIO; fn != nil {
		return fn(scope, operation)
	}
	return nil
}

func (s *Session) closeMemoryEnvironments() {
	s.memoryMu.Lock()
	s.memoryClosed = true
	var envs []*execenv.LocalExecutionEnvironment
	for _, env := range s.memoryEnvs {
		if s.memoryEnvUsers[env] == 0 {
			envs = append(envs, env)
		}
	}
	roots := s.memoryRoots
	s.memoryRoots = nil
	s.memoryEnvs = nil
	s.memoryMu.Unlock()
	for _, root := range roots {
		root.Close()
	}
	for _, env := range envs {
		// Shared confinement retires fds once an admitted file operation ends.
		// Index readers and late setup workers retire their own environments.
		env.Cleanup()
	}
}

// readMemoryScope reads scope's index and, beneath the same environment
// lease, the current record of each named page.
// ctx is threaded to each page read.
func (s *Session) readMemoryScope(ctx context.Context, scope string, pages []string) (memoryview.Projection, map[string]memoryview.PageRecord) {
	p := memoryview.Projection{Scope: scope, Status: "unavailable"}
	env, release, err := s.acquireMemoryEnvironment(scope)
	if err != nil {
		return p, nil
	}
	defer release()
	// Admit before the pre-read boundary, not merely before ReadFileRaw. Close
	// must not retire this reusable environment before the reader acquires its
	// confined layer. One flight per scope makes this reader its sole owner.
	s.memoryMu.Lock()
	if s.memoryClosed {
		s.memoryMu.Unlock()
		return p, nil
	}
	if s.memoryIndexReaders == nil {
		s.memoryIndexReaders = make(map[string]*execenv.LocalExecutionEnvironment)
	}
	s.memoryIndexReaders[scope] = env
	s.memoryMu.Unlock()
	defer func() {
		s.memoryMu.Lock()
		delete(s.memoryIndexReaders, scope)
		s.memoryMu.Unlock()
	}()
	if err := s.beforeMemoryIO(scope, "index_read"); err != nil {
		return p, nil
	}
	_ = s.renderMemoryScope(ctx, env, &p) // a failed rendering leaves p unavailable
	records := make(map[string]memoryview.PageRecord, len(pages))
	for _, page := range pages {
		if err := ctx.Err(); err != nil {
			// A cancelled read must not return a degraded projection as success:
			// leave it unavailable and report no records (#4621 round 2, M4).
			p.Status = "unavailable"
			return p, nil
		}
		record, ok := readMemoryPageRecord(ctx, env, page)
		// memoryview.RecordFromPage reports a read failure as "no record", which would
		// swallow a cancellation during the LAST page's read: check ctx after the
		// read, not only before the next one (#4621 round 4, class sweep).
		if cerr := ctx.Err(); cerr != nil {
			p.Status = "unavailable"
			return p, nil
		}
		if ok {
			records[page] = record
		}
	}
	return p, records
}

// readMemoryPageRecord reads page's current record through env. It reports
// false when the page could not be read, so its last record stands.
// ctx is threaded to the read.
func readMemoryPageRecord(ctx context.Context, env *execenv.LocalExecutionEnvironment, page string) (memoryview.PageRecord, bool) {
	return memoryview.RecordFromPage(env.ReadFileRawCtx(ctx, filepath.Join(env.WorkingDirectory(), page)))
}

// recordOwnMemoryWrite makes what the session wrote, edited or deleted what
// it knows: the written page's index line is patched into the scope's
// baseline, and a page it read gets its new record. Neither is echoed back.
// Both come from one read of the page at listed, the slash path the scope
// lists it at (memorypages.ListedPagePath), which also keys its read record.
//
// Only the written page is read back, so a page another session added,
// changed or deleted since the last boundary stays out of the baseline and
// still reaches the next boundary as a change. Another session writing this
// same page between this session's write and the read-back is folded in
// unseen until the page changes again or a compaction or resume delivers the
// index in full; the race is accepted as rare and cheap.
func (s *Session) recordOwnMemoryWrite(env *execenv.LocalExecutionEnvironment, scope, listed string) {
	file := filepath.FromSlash(listed)
	s.memoryMu.Lock()
	adopt := s.memoryView.OwnWriteAdoptsBaseline(scope) && memorypages.IsPagePath(listed)
	tracked := s.memoryView.Tracks(scope, file)
	if !adopt && !tracked {
		s.memoryView.RecordOwnIndex(scope, false, listed, "", nil)
	}
	s.memoryMu.Unlock()
	if !adopt && !tracked {
		return
	}
	// ioErr is the pre-I/O hook refusing the read, which forgets what the
	// session knew; a failed read itself is judged like any page read.
	var raw []byte
	var readErr error
	ioErr := s.beforeMemoryIO(scope, "record")
	var line string
	if ioErr == nil {
		raw, readErr = env.ReadFileRaw(filepath.Join(env.WorkingDirectory(), file))
		if page, exists := memorypages.PageFromRead(listed, raw, readErr, time.Time{}); exists {
			line = memorypages.IndexLine(page)
		}
	}
	s.memoryMu.Lock()
	s.memoryView.RecordOwnIndex(scope, adopt, listed, line, ioErr)
	if tracked {
		s.memoryView.RecordContent(scope, file, raw, cmp.Or(ioErr, readErr), false)
	}
	s.memoryMu.Unlock()
}

// memoryReadPagesFor lists the pages of scope the session has read.
func (s *Session) memoryReadPagesFor(scope string) []string {
	s.memoryMu.Lock()
	defer s.memoryMu.Unlock()
	return s.memoryView.ReadPages(scope)
}

// memoryPageChangesSection is the section naming each read page of scope
// whose content changed since the session's record; it advances those
// records, a page found removed included, so a removal is never reported
// later. It never carries page contents.
func (s *Session) memoryPageChangesSection(scope string, observed map[string]memoryview.PageRecord) memoryContextSection {
	return func() string {
		changes := s.memoryView.PageChanges(scope, observed)
		if len(changes) == 0 {
			return ""
		}
		return apptranscript.MemoryPageChangesSection(scope, changes)
	}
}

// Called only on the owner loop. A late result is not a read at this boundary.
// A new flight also checks the named read pages.
func (s *Session) memoryFlight(scope string, pages []string) *memoryview.IndexFlight {
	s.memoryMu.Lock()
	if s.memoryClosed {
		s.memoryMu.Unlock()
		return nil
	}
	if flight, ok := s.memoryView.Flight(scope); ok {
		select {
		case <-flight.Done:
			if !flight.Stale {
				// A late read that has since completed is published now.
				s.memoryMu.Unlock()
				return flight
			}
			s.memoryView.DropFlight(scope)
		default:
			s.memoryMu.Unlock()
			return flight
		}
	}
	flight := s.memoryView.StartFlight(scope)
	s.memoryMu.Unlock()
	go func() {
		// A background flight has no caller context to observe; the read runs
		// under context.Background().
		flight.Projection, flight.Pages = s.readMemoryScope(context.Background(), scope, pages)
		close(flight.Done)
	}()
	return flight
}

// memoryContextSection builds one section of a boundary's memory-context
// message. It runs under memoryMu, so the session state it updates and the
// decision to report agree, and returns "" when it has nothing to say. A nil
// section is skipped.
type memoryContextSection func() string

// appendMemoryContext appends one memory-context message holding every
// non-empty section, unless the session is closing; a closing session runs no
// section, so no state advances for news the model never receives. Every
// memory-context append goes through here, so a boundary never delivers more
// than one.
func (s *Session) appendMemoryContext(sections []memoryContextSection) {
	s.mu.Lock()
	closing := s.closing
	s.mu.Unlock()
	if closing {
		return
	}
	s.memoryMu.Lock()
	if s.memoryClosed {
		s.memoryMu.Unlock()
		return
	}
	var texts []string
	for _, section := range sections {
		if section == nil {
			continue
		}
		if text := section(); text != "" {
			texts = append(texts, text)
		}
	}
	s.memoryMu.Unlock()
	if len(texts) == 0 {
		return
	}
	msg := llm.UserMachinery(systemNotification(apptranscript.MemoryContextBody(texts)))
	s.appendTurnWithTranscriptMessage(schema.TurnMemoryContext, msg, msg)
}

// memoryIndexSection wraps body, the section reporting p, with the baseline
// it leaves: body reports whether the model now knows p's current index.
func (s *Session) memoryIndexSection(p memoryview.Projection, body func() (text string, known bool)) memoryContextSection {
	return func() string {
		text, known := body()
		s.memoryView.RecordIndex(p, known)
		return text
	}
}

// memoryProjectionSection reports p in full, unless the model already has
// exactly p in context or p is a first observation of a scope with nothing
// in it.
func (s *Session) memoryProjectionSection(p memoryview.Projection) memoryContextSection {
	return s.memoryIndexSection(p, func() (string, bool) { return s.memoryView.Project(p) })
}

// knownMemoryIndexSection reports a completed read of a scope whose index
// the session already knows. A current index delivers only the lines added
// since the baseline, which then advances; removed lines are never reported,
// and an index that only lost lines delivers nothing. That covers another
// session's edit and an index it created where the session had deleted its
// own. A missing index the session knows it deleted delivers nothing. Any other missing index, or a failed
// read, is projected as that state, as at any boundary. A read that missed
// the boundary budget or went stale never reaches here.
func (s *Session) knownMemoryIndexSection(baseline memoryview.Baseline, p memoryview.Projection) memoryContextSection {
	switch p.Status {
	case "current":
		return s.memoryIndexSection(p, func() (string, bool) { return memoryview.DeltaSection(baseline.Index, p), true })
	case baseline.Status:
		return nil
	default:
		return s.memoryProjectionSection(p)
	}
}

func (s *Session) resetMemoryProjectionAfterCompaction() {
	s.memoryMu.Lock()
	s.memoryView.ResetAfterCompaction()
	s.memoryMu.Unlock()
}

// Restored and forked history only seeds which scopes were observed, never
// historical bytes as a current read. Missing or revoked storage must supersede
// old observations. Only an index section counts as an observation: change
// and page sections say nothing about the index's state. Memory-context turns
// recorded in an earlier format seed nothing: that format is deliberately not
// decoded (no backward compatibility), so after an upgrade a scope's first
// missing or revoked state can go unannounced until its index next projects.
func (s *Session) restoreMemoryProjection(history []schema.Turn) {
	if s.cfg.DisableMemory || s.cfg.MemoryStateRoot == "" {
		return
	}
	var observed []string
	seen := make(map[string]bool)
	for _, turn := range history {
		if len(observed) == len(memoryScopes) {
			break
		}
		if turn.Kind != schema.TurnMemoryContext {
			continue
		}
		sections, _ := apptranscript.ParseMemoryContext(turn.Message.Text())
		for _, section := range sections {
			if section.Index != nil && slices.Contains(memoryScopes, section.Scope) && !seen[section.Scope] {
				seen[section.Scope] = true
				observed = append(observed, section.Scope)
			}
		}
	}
	s.memoryView.Restore(observed)
}

// memoryBoundaryBudget is how long a boundary waits for index reads before it
// projects a scope whose read has not finished as unavailable.
// memoryTestBoundaryBudget replaces it under `go test`, long enough that only
// a genuine hang reaches it.
const (
	memoryBoundaryBudget     = 250 * time.Millisecond
	memoryTestBoundaryBudget = 30 * time.Second
)

// memoryBoundaryWait is the boundary's read budget. Under `go test` it
// defaults long: -race on a loaded runner can slow an index read past 250ms,
// which would flake every test that asserts a projected index. A test whose
// subject is the budget sets testOnly.memoryRealBudget to get the production
// value. testing.Testing() is false outside `go test` binaries.
func (s *Session) memoryBoundaryWait() time.Duration {
	if testing.Testing() && !s.cfg.testOnly.memoryRealBudget {
		return memoryTestBoundaryBudget
	}
	return memoryBoundaryBudget
}

// maybeAppendMemoryContext projects each scope's generated index, never page contents.
// The model sees quoted lower-trust data inside core-owned currentness framing,
// every scope's news in one message.
// A scope gets its full index only while the session has no baseline for it:
// at start, after resume or compaction, and once storage, access or the index
// itself returns. turnStart marks the first model call of a turn; a scope the
// session already knows is read only then, never on the turn's later rounds.
func (s *Session) maybeAppendMemoryContext(ctx context.Context, turnStart bool) {
	if s.cfg.DisableMemory || s.cfg.MemoryStateRoot == "" || ctx.Err() != nil {
		return
	}
	timer := s.sclock().NewTimer(s.memoryBoundaryWait())
	defer timer.Stop()
	flights := make(map[string]*memoryview.IndexFlight)
	var sections []memoryContextSection
	for _, scope := range memoryScopes {
		if _, err := s.memoryScopeBinding(scope); !s.memoryContextEnabled() || err != nil {
			s.memoryMu.Lock()
			s.memoryView.MarkStale(scope)
			s.memoryMu.Unlock()
			sections = append(sections, s.memoryProjectionSection(memoryview.Projection{Scope: scope, Status: "revoked"}))
			continue
		}
		s.memoryMu.Lock()
		_, known := s.memoryView.Baseline(scope)
		s.memoryMu.Unlock()
		if known && !turnStart {
			continue
		}
		var pages []string
		if turnStart {
			pages = s.memoryReadPagesFor(scope)
		}
		flight := s.memoryFlight(scope, pages)
		if flight == nil {
			return
		}
		flights[scope] = flight
	}
	var closed <-chan struct{}
	if s.sessionCtx != nil {
		closed = s.sessionCtx.Done()
	}
	for _, scope := range memoryScopes {
		flight := flights[scope]
		if flight == nil {
			continue
		}
		select {
		case <-flight.Done:
		case <-timer.C():
			goto publish
		case <-ctx.Done():
			goto publish
		case <-closed:
			return
		}
	}
publish:
	for _, scope := range memoryScopes {
		flight := flights[scope]
		if flight == nil {
			continue
		}
		s.memoryMu.Lock()
		p, pages, observed := s.memoryView.Settle(scope)
		baseline, known := s.memoryView.Baseline(scope)
		s.memoryMu.Unlock()
		switch {
		case known && !observed:
			// A read that missed the budget, or that the session's own write
			// made stale, observed nothing: what the session knows stands.
			continue
		case known:
			sections = append(sections, s.knownMemoryIndexSection(baseline, p))
		default:
			// Without a baseline, a read that missed the budget is projected
			// as unavailable, never presented as freshly read.
			sections = append(sections, s.memoryProjectionSection(p))
		}
		sections = append(sections, s.memoryPageChangesSection(scope, pages))
	}
	s.appendMemoryContext(sections)
}
