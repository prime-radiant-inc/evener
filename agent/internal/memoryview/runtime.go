package memoryview

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/filetool"
	"primeradiant.com/evener/agent/internal/frontmatter"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/memorypages"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

// Scopes lists every memory scope in projection order.
var Scopes = []string{"personal", "project"}

// ScopeBinding resolves scope to its directory under the memory state root:
// personal memory is the root's memory directory, and project memory is the
// memory directory in that project's own state directory,
// projects/<Project.ID>. An error means the scope is unknown or not bound for
// the acting session.
//
// Every entry under memory/ belongs to personal memory, and nothing reads or
// excludes the earlier memory/personal/, memory/projects/<id>/ and
// memory/sessions/ directories. That is deliberate: the product chose no
// migration code and no fallback for the old layout, and each host moves its
// files once by hand (a one-time script outside the repo) when it upgrades.
func ScopeBinding(projectID, scope string) (string, error) {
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

// Deps holds immutable session configuration, clock, and test seams for
// Runtime operations that do not require Session locks.
type Deps struct {
	Disabled    bool
	StateRoot   string
	ProjectID   string
	SessionID   string
	SessionDone <-chan struct{}
	Clock       clock.Clock
	RealBudget  bool
	BeforeIO    func(scope, operation string) error
}

func (d Deps) now() time.Time {
	if d.Clock != nil {
		return d.Clock.Now()
	}
	return clock.Real().Now()
}

func (d Deps) newTimer(dur time.Duration) clock.Timer {
	if d.Clock != nil {
		return d.Clock.NewTimer(dur)
	}
	return clock.Real().NewTimer(dur)
}

func (d Deps) beforeIO(scope, operation string) error {
	if d.BeforeIO != nil {
		return d.BeforeIO(scope, operation)
	}
	return nil
}

// Host supplies the Session-owned dynamic capability gates, tracker, closing
// state, and transcript sink needed by Runtime without coupling memoryview to
// package agent.
// Implementations own their own locking; Host exposes no Lock, Unlock,
// LockMetaSave, UnlockMetaSave, or *Locked methods.
type Host interface {
	ContextEnabled() bool
	SaveInstructionsEnabled() bool
	GardeningSkillAvailable() bool
	ProviderToolName(name string) string
	FileToolTracker(env *execenv.LocalExecutionEnvironment) filetool.Tracker
	IsClosing() bool
	AppendMemoryContext(msg llm.Message)
}

// ContextSection builds one section of a boundary's memory-context message. It
// runs under Runtime.mu, so the session state it updates and the decision to
// report agree, and returns "" when it has nothing to say. A nil section is
// skipped.
type ContextSection func() string

// Stats captures the live map sizes owned by Runtime for lifetime assertions.
type Stats struct {
	Envs         int
	Roots        int
	EnvUsers     int
	EnvFlights   int
	IndexReaders int
}

type environmentFlight struct {
	done chan struct{}
	env  *execenv.LocalExecutionEnvironment
	err  error
}

// Runtime owns a session's confined memory environments, roots, user leases,
// setup flights, automatic index readers, close flag, and projection View.
// The zero value is ready to use.
//
// Lock discipline: mu is never held across host I/O, host.IsClosing(), or
// host.AppendMemoryContext(). Admission and retirement share mu, including the
// pre-read window.
type Runtime struct {
	mu         sync.Mutex
	envs       map[string]*execenv.LocalExecutionEnvironment
	roots      map[string]*execenv.ConfinedFileRoot
	envUsers   map[*execenv.LocalExecutionEnvironment]int
	envFlights map[string]*environmentFlight
	closed     bool
	// view is what the session already knows of its memory, per scope:
	// the index baselines, the read pages, the last projections and the
	// freshness of the index reads in flight.
	view View
	// The sole automatic reader per scope owns cleanup until it returns.
	// Admission and retirement share mu, including the pre-read window.
	indexReaders map[string]*execenv.LocalExecutionEnvironment
}

// HoldLock acquires mu and returns its release function. Used by cross-package
// lock-discipline tests.
func (r *Runtime) HoldLock() func() {
	r.mu.Lock()
	return r.mu.Unlock
}

// Stats returns a snapshot of the live resource maps owned by r.
func (r *Runtime) Stats() Stats {
	r.mu.Lock()
	defer r.mu.Unlock()
	return Stats{
		Envs:         len(r.envs),
		Roots:        len(r.roots),
		EnvUsers:     len(r.envUsers),
		EnvFlights:   len(r.envFlights),
		IndexReaders: len(r.indexReaders),
	}
}

// ActiveEnvs returns a snapshot of currently cached scope environments.
func (r *Runtime) ActiveEnvs() []*execenv.LocalExecutionEnvironment {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Collect(maps.Values(r.envs))
}

// Baseline returns the index the session already knows for scope.
func (r *Runtime) Baseline(scope string) (Baseline, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.view.Baseline(scope)
}

// Flight returns the scope's index read in flight, if any.
func (r *Runtime) Flight(scope string) (*IndexFlight, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.view.Flight(scope)
}

// RecordContent records raw as what the session knows of file in scope.
func (r *Runtime) RecordContent(scope, file string, raw []byte, err error, startTracking bool) {
	r.mu.Lock()
	r.view.RecordContent(scope, file, raw, err, startTracking)
	r.mu.Unlock()
}

// ReadPagesFor lists the pages of scope the session has read.
func (r *Runtime) ReadPagesFor(scope string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.view.ReadPages(scope)
}

// ScopeRoot returns the host directory of scope, or "" when unbound.
func (r *Runtime) ScopeRoot(deps Deps, scope string) string {
	relative, err := ScopeBinding(deps.ProjectID, scope)
	if err != nil {
		return ""
	}
	return filepath.Join(deps.StateRoot, relative)
}

// OpenEnvironment opens scope, creating its directory if it is absent.
func (r *Runtime) OpenEnvironment(host Host, deps Deps, scope string) (*execenv.LocalExecutionEnvironment, error) {
	if deps.Disabled {
		return nil, errors.New("memory is disabled or unbound")
	}
	relative, err := ScopeBinding(deps.ProjectID, scope)
	if err != nil {
		return nil, err
	}
	if host.IsClosing() {
		return nil, errors.New("session is closing")
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, errors.New("session is closing")
	}
	if flight := r.envFlights[scope]; flight != nil {
		r.mu.Unlock()
		<-flight.done
		return flight.env, flight.err
	}
	flight := &environmentFlight{done: make(chan struct{})}
	if r.envFlights == nil {
		r.envFlights = make(map[string]*environmentFlight)
	}
	r.envFlights[scope] = flight
	previous, root := r.envs[scope], r.roots[scope]
	r.mu.Unlock()

	// Root creation can stall too. Never hold session or runtime locks across host I/O.
	err = deps.beforeIO(scope, "setup")
	var env *execenv.LocalExecutionEnvironment
	if err == nil && root == nil {
		root, err = execenv.NewConfinedFileRoot(deps.StateRoot, relative)
	}
	if err == nil {
		env, err = root.Open(previous)
	}
	r.mu.Lock()
	delete(r.envFlights, scope)
	var retire *execenv.LocalExecutionEnvironment
	if r.closed {
		if env != previous {
			retire = env
		}
		env, err = nil, errors.New("session is closing")
	} else {
		if root != nil {
			if r.roots == nil {
				r.roots = make(map[string]*execenv.ConfinedFileRoot)
			}
			r.roots[scope] = root
		}
		// Keep previous alive on a qualification fault, but do not hand it out.
		// A later access retries beneath the same captured host authority.
		if env != nil {
			if r.envs == nil {
				r.envs = make(map[string]*execenv.LocalExecutionEnvironment)
			}
			r.envs[scope] = env
			if previous != env && r.envUsers[previous] == 0 {
				retire = previous
			}
		}
	}
	closed := r.closed
	r.mu.Unlock()
	if retire != nil {
		retire.Cleanup()
	}
	if closed && root != nil {
		root.Close()
	}
	r.mu.Lock()
	flight.env, flight.err = env, err
	close(flight.done)
	r.mu.Unlock()
	return env, err
}

// AcquireEnvironment leases scope's environment before the external pre-I/O
// boundary. Requalification and Close stop admitting it, but cannot retire it
// until the returned release function runs.
func (r *Runtime) AcquireEnvironment(host Host, deps Deps, scope string) (*execenv.LocalExecutionEnvironment, func(), error) {
	for {
		env, err := r.OpenEnvironment(host, deps, scope)
		if err != nil {
			return nil, nil, err
		}
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return nil, nil, errors.New("session is closing")
		}
		if r.envs[scope] != env {
			r.mu.Unlock()
			continue
		}
		if r.envUsers == nil {
			r.envUsers = make(map[*execenv.LocalExecutionEnvironment]int)
		}
		r.envUsers[env]++
		r.mu.Unlock()
		return env, func() {
			r.mu.Lock()
			r.envUsers[env]--
			unused := r.envUsers[env] == 0
			if unused {
				delete(r.envUsers, env)
			}
			retire := unused && (r.closed || r.envs[scope] != env)
			r.mu.Unlock()
			if retire {
				env.Cleanup()
			}
		}, nil
	}
}

// Close closes every confined root and retires every idle environment. Active
// leases and automatic index readers retire their own environments when done.
func (r *Runtime) Close() {
	r.mu.Lock()
	r.closed = true
	var envs []*execenv.LocalExecutionEnvironment
	for _, env := range r.envs {
		if r.envUsers[env] == 0 {
			envs = append(envs, env)
		}
	}
	roots := r.roots
	r.roots = nil
	r.envs = nil
	r.mu.Unlock()
	for _, root := range roots {
		root.Close()
	}
	for _, env := range envs {
		// Shared confinement retires fds once an admitted file operation ends.
		// Index readers and late setup workers retire their own environments.
		env.Cleanup()
	}
}

// RenderScope migrates a hand-written index if one remains and the session can
// write memory, then renders the scope's pages into p: "current", or "missing"
// when the scope has no pages. A failed migration never blocks the rendering;
// the next one retries it. A failed listing leaves p as it was.
func (r *Runtime) RenderScope(ctx context.Context, host Host, deps Deps, env *execenv.LocalExecutionEnvironment, p *Projection) error {
	if host.SaveInstructionsEnabled() {
		if err := memorypages.MigrateScopeCtx(ctx, env); err != nil {
			slog.Warn("memory migration failed; will retry on the next render", "session", deps.SessionID, "error", err)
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

// ReadScope reads scope's index and, beneath the same environment lease, the
// current record of each named page. ctx is threaded to each page read.
func (r *Runtime) ReadScope(ctx context.Context, host Host, deps Deps, scope string, pages []string) (Projection, map[string]PageRecord) {
	p := Projection{Scope: scope, Status: "unavailable"}
	env, release, err := r.AcquireEnvironment(host, deps, scope)
	if err != nil {
		return p, nil
	}
	defer release()
	// Admit before the pre-read boundary, not merely before ReadFileRaw. Close
	// must not retire this reusable environment before the reader acquires its
	// confined layer. One flight per scope makes this reader its sole owner.
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return p, nil
	}
	if r.indexReaders == nil {
		r.indexReaders = make(map[string]*execenv.LocalExecutionEnvironment)
	}
	r.indexReaders[scope] = env
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.indexReaders, scope)
		r.mu.Unlock()
	}()
	if err := deps.beforeIO(scope, "index_read"); err != nil {
		return p, nil
	}
	_ = r.RenderScope(ctx, host, deps, env, &p) // a failed rendering leaves p unavailable
	records := make(map[string]PageRecord, len(pages))
	for _, page := range pages {
		if err := ctx.Err(); err != nil {
			// A cancelled read must not return a degraded projection as success:
			// leave it unavailable and report no records.
			p.Status = "unavailable"
			return p, nil
		}
		record, ok := RecordFromPage(env.ReadFileRawCtx(ctx, filepath.Join(env.WorkingDirectory(), page)))
		// RecordFromPage reports a read failure as "no record", which would
		// swallow a cancellation during the last page's read: check ctx after
		// the read, not only before the next one.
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

// RecordOwnWrite makes what the session wrote, edited or deleted what it knows:
// the written page's index line is patched into the scope's baseline, and a
// page it read gets its new record. Neither is echoed back. Both come from one
// read of the page at listed, the slash path the scope lists it at.
func (r *Runtime) RecordOwnWrite(deps Deps, env *execenv.LocalExecutionEnvironment, scope, listed string) {
	file := filepath.FromSlash(listed)
	r.mu.Lock()
	adopt := r.view.OwnWriteAdoptsBaseline(scope) && memorypages.IsPagePath(listed)
	tracked := r.view.Tracks(scope, file)
	if !adopt && !tracked {
		r.view.MarkStale(scope)
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	// ioErr is the pre-I/O hook refusing the read, which forgets what the
	// session knew; a failed read itself is judged like any page read.
	var raw []byte
	var readErr error
	ioErr := deps.beforeIO(scope, "record")
	var line string
	if ioErr == nil {
		raw, readErr = env.ReadFileRaw(filepath.Join(env.WorkingDirectory(), file))
		if page, exists := memorypages.PageFromRead(listed, raw, readErr, time.Time{}); exists {
			line = memorypages.IndexLine(page)
		}
	}
	r.mu.Lock()
	r.view.RecordOwnIndex(scope, adopt, listed, line, ioErr)
	if tracked {
		r.view.RecordContent(scope, file, raw, cmp.Or(ioErr, readErr), false)
	}
	r.mu.Unlock()
}

// PageChangesSection returns the section naming each read page of scope whose
// content changed since the session's record; it advances those records, a page
// found removed included, so a removal is never reported later.
func (r *Runtime) PageChangesSection(scope string, observed map[string]PageRecord) ContextSection {
	return func() string {
		changes := r.view.PageChanges(scope, observed)
		if len(changes) == 0 {
			return ""
		}
		return apptranscript.MemoryPageChangesSection(scope, changes)
	}
}

// IndexSection defers projection until AppendContext has checked for close under mu.
func (r *Runtime) IndexSection(baseline Baseline, p Projection) ContextSection {
	return func() string { return r.view.Project(baseline, p) }
}

// StartOrReuseFlight starts a background read for scope or returns the active
// flight. Called only on the owner loop.
func (r *Runtime) StartOrReuseFlight(host Host, deps Deps, scope string, pages []string) *IndexFlight {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	if flight, _ := r.view.ReusableFlight(scope); flight != nil {
		r.mu.Unlock()
		return flight
	}
	flight := r.view.StartFlight(scope)
	r.mu.Unlock()
	go func() {
		// A background flight has no caller context to observe; the read runs
		// under context.Background().
		flight.Projection, flight.Pages = r.ReadScope(context.Background(), host, deps, scope, pages)
		close(flight.Done)
	}()
	return flight
}

// AppendContext appends one memory-context message holding every non-empty
// section, unless the session is closing; a closing session runs no section,
// so no state advances for news the model never receives.
func (r *Runtime) AppendContext(host Host, sections []ContextSection) {
	if host.IsClosing() {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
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
	r.mu.Unlock()
	if len(texts) == 0 {
		return
	}
	msg := llm.UserMachinery(sysmsg.Notification(apptranscript.MemoryContextBody(texts)))
	host.AppendMemoryContext(msg)
}

// ResetAfterCompaction clears every projection and baseline and stales active
// index flights while keeping tracked read pages.
func (r *Runtime) ResetAfterCompaction() {
	r.mu.Lock()
	r.view.ResetAfterCompaction()
	r.mu.Unlock()
}

// RestoreProjection seeds the scopes observed in restored or forked history.
func (r *Runtime) RestoreProjection(deps Deps, observed []string) {
	if deps.Disabled {
		return
	}
	r.view.Restore(observed)
}

// memoryBoundaryBudget is how long a boundary waits for index reads before it
// projects a scope whose read has not finished as unavailable.
// memoryTestBoundaryBudget replaces it under `go test`, long enough that only
// a genuine hang reaches it.
const (
	memoryBoundaryBudget     = 250 * time.Millisecond
	memoryTestBoundaryBudget = 30 * time.Second
)

// BoundaryWait returns the boundary's read budget. Under `go test` it defaults
// long so loaded runners do not flake unrelated tests; tests exercising the
// budget opt into the production value via deps.RealBudget.
func BoundaryWait(deps Deps) time.Duration {
	if testing.Testing() && !deps.RealBudget {
		return memoryTestBoundaryBudget
	}
	return memoryBoundaryBudget
}

// MaybeAppendContext projects each scope's generated index, never page contents.
// Every scope's news arrives in one message.
func (r *Runtime) MaybeAppendContext(ctx context.Context, host Host, deps Deps, turnStart bool) {
	if deps.Disabled || ctx.Err() != nil {
		return
	}
	timer := deps.newTimer(BoundaryWait(deps))
	defer timer.Stop()
	flights := make(map[string]*IndexFlight)
	var sections []ContextSection
	for _, scope := range Scopes {
		if _, err := ScopeBinding(deps.ProjectID, scope); !host.ContextEnabled() || err != nil {
			r.mu.Lock()
			r.view.MarkStale(scope)
			r.mu.Unlock()
			sections = append(sections, r.IndexSection(Baseline{}, Projection{Scope: scope, Status: "revoked"}))
			continue
		}
		r.mu.Lock()
		_, known := r.view.Baseline(scope)
		r.mu.Unlock()
		if known && !turnStart {
			continue
		}
		var pages []string
		if turnStart {
			pages = r.ReadPagesFor(scope)
		}
		flight := r.StartOrReuseFlight(host, deps, scope, pages)
		if flight == nil {
			return
		}
		flights[scope] = flight
	}
	closed := deps.SessionDone
	for _, scope := range Scopes {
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
	for _, scope := range Scopes {
		flight := flights[scope]
		if flight == nil {
			continue
		}
		r.mu.Lock()
		p, pages, observed := r.view.Settle(scope)
		baseline, known := r.view.Baseline(scope)
		r.mu.Unlock()
		if known && !observed {
			// A read that missed the budget, or that the session's own write
			// made stale, observed nothing: what the session knows stands.
			continue
		}
		sections = append(sections, r.IndexSection(baseline, p), r.PageChangesSection(scope, pages))
	}
	r.AppendContext(host, sections)
}

// ErrIndexGenerated refuses a write, edit or delete of the generated index;
// the index is rendered from the scope's pages, never stored.
var ErrIndexGenerated = errors.New(tool.MemoryIndexGenerated)

// ErrPathControlCharacter refuses a write or edit of a path holding a control
// character (execenv.PathHasControl), which no index line can link to.
var ErrPathControlCharacter = errors.New("memory path holds a control character, such as a newline; choose a name without one")

const (
	MissingWhenNote           = "\n\nThis page has no when line in its frontmatter. Add when: <one line> saying when a future session needs this page: the moments it would otherwise get this wrong, at the level that covers all of them."
	UnreadableFrontmatterNote = "\n\nThis page's frontmatter is not valid YAML, so its index line falls back to its first heading. Fix the frontmatter; quote a value that contains a colon."

	// PageSizeLimit is the size, in bytes, past which memory_read notes that a
	// page is long.
	PageSizeLimit = 4096

	// pathOpeners and pathClosers are the bytes that set a path off in a tool's
	// summary or error: whitespace, quotes, brackets, and the colon that ends
	// the path in "open <path>: <reason>".
	pathOpeners = " \t\n\"'`(["
	pathClosers = " \t\n\"'`)]:"
)

// RegisterTools registers the native memory tools backed by r, host, and deps.
func RegisterTools(reg *tool.Registry, r *Runtime, host Host, deps Deps) error {
	if deps.Disabled {
		return nil
	}
	tools := []tool.RegisteredTool{
		{Definition: tool.DefMemoryRead(), ReadOnly: true, Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return r.ExecRead(ctx, host, deps, args)
		}},
		{Definition: tool.DefMemoryWrite(), Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return r.ExecWrite(ctx, host, deps, args)
		}},
		{Definition: tool.DefMemoryEdit(), Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return r.ExecEdit(ctx, host, deps, args)
		}},
		{Definition: tool.MemoryDefinition(tool.DefGrep(), "memory_search"), ReadOnly: true, Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return r.ExecSearch(ctx, host, deps, args)
		}},
		{Definition: tool.DefMemoryDelete(), Exec: func(_ context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return r.ExecDelete(host, deps, args)
		}},
	}
	for _, registered := range tools {
		registered.Exec = ScopeRelativeErrors(deps, registered.Exec)
		if err := reg.Register(registered); err != nil {
			return err
		}
	}
	return nil
}

// LocalPath validates that page is relative to its scope root and never escapes it.
func LocalPath(page string) (string, error) {
	if !filepath.IsLocal(page) {
		return "", errors.New("memory path must be relative and remain in its scope")
	}
	return page, nil
}

// StampPage returns raw, the bytes a tool is about to write to rel (the slash
// path its scope lists it at), with updated and by stamps set when the file is
// a Markdown page, plus the notes the tool result should end with.
func StampPage(rel string, raw []byte, now time.Time, by string) (stamped []byte, notes string) {
	if path.Ext(rel) != ".md" || !memorypages.IsPagePath(rel) {
		return raw, ""
	}
	stamped = frontmatter.SetField(memorypages.RepairFrontmatter(raw), "updated: "+now.UTC().Format(time.DateOnly)+"\n")
	stamped = frontmatter.SetField(stamped, frontmatter.YAMLField("by", by))
	switch page := memorypages.ParsePage(rel, stamped, time.Time{}); {
	case page.Unreadable:
		notes = UnreadableFrontmatterNote
	case page.When == "":
		notes = MissingWhenNote
	}
	return stamped, notes
}

// ReadIsMedia reports whether the native image or document parsers recognize a
// read's content at path as media. memory_read is text-only.
func ReadIsMedia(path, content string) bool {
	return tool.ParseImageResult(path, content) != nil || tool.ParseDocumentResult(path, content) != nil
}

// ScopeRelativeText returns text with root named "." and each path under it
// named relative to it where the text sets it off as a path.
func ScopeRelativeText(root, text string) string {
	if root == "" || !strings.Contains(text, root) {
		return text
	}
	var b strings.Builder
	for {
		before, rest, found := strings.Cut(text, root)
		b.WriteString(before)
		if !found {
			return b.String()
		}
		text = rest
		if before != "" && !strings.ContainsRune(pathOpeners, rune(before[len(before)-1])) {
			b.WriteString(root)
			continue
		}
		under, isUnder := strings.CutPrefix(rest, string(filepath.Separator))
		switch {
		case isUnder && under == "":
			b.WriteString(".")
			text = under
		case isUnder:
			text = under
		case endsPath(rest):
			b.WriteString(".")
		default:
			b.WriteString(root)
		}
	}
}

func endsPath(rest string) bool {
	return rest == "" || strings.ContainsRune(pathClosers, rune(rest[0]))
}

// ScopeRelativeErrors wraps a memory tool's executor so that on failure its
// error and any string output name paths relative to the scope root.
func ScopeRelativeErrors(deps Deps, exec func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error)) func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
	return func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
		out, err := exec(ctx, env, args)
		if err == nil {
			return out, nil
		}
		relative, bindErr := ScopeBinding(deps.ProjectID, tool.StringArg(args, "scope"))
		var root string
		if bindErr == nil {
			root = filepath.Join(deps.StateRoot, relative)
		}
		if text, ok := out.(string); ok {
			out = ScopeRelativeText(root, text)
		}
		if message := ScopeRelativeText(root, err.Error()); message != err.Error() {
			err = pathError{err: err, message: message}
		}
		return out, err
	}
}

type pathError struct {
	err     error
	message string
}

func (e pathError) Error() string { return e.message }
func (e pathError) Unwrap() error { return e.err }

// fileArgs changes only path authority; shared executors own file semantics.
func (r *Runtime) fileArgs(host Host, deps Deps, args map[string]any, key, operation string) (*execenv.LocalExecutionEnvironment, map[string]any, func(), error) {
	scope := tool.StringArg(args, "scope")
	if _, err := ScopeBinding(deps.ProjectID, scope); err != nil {
		return nil, nil, nil, err
	}
	target := tool.StringArg(args, key)
	if key == "path" && target == "" {
		target = "."
	}
	target, err := LocalPath(target)
	if err != nil {
		return nil, nil, nil, err
	}
	env, release, err := r.AcquireEnvironment(host, deps, scope)
	if err != nil {
		return nil, nil, nil, err
	}
	forwarded := maps.Clone(args)
	forwarded[key] = filepath.Join(env.WorkingDirectory(), target)
	if err := deps.beforeIO(scope, operation); err != nil {
		release()
		return nil, nil, nil, err
	}
	return env, forwarded, release, nil
}

// execOwnWrite runs a write, edit or delete of one memory file.
func (r *Runtime) execOwnWrite(host Host, deps Deps, args map[string]any, operation string, write func(env *execenv.LocalExecutionEnvironment, forwarded map[string]any, stamp func([]byte) []byte) (any, error)) (any, error) {
	scope, file := tool.StringArg(args, "scope"), filepath.Clean(tool.StringArg(args, "file_path"))
	if memorypages.IsIndexPath(file) {
		return nil, ErrIndexGenerated
	}
	// A delete still takes such a path, so a file named that way from outside
	// the tools can be removed.
	if operation != "delete" && execenv.PathHasControl(file) {
		return nil, ErrPathControlCharacter
	}
	env, forwarded, release, err := r.fileArgs(host, deps, args, "file_path", operation)
	if err != nil {
		return nil, err
	}
	defer release()
	listed := memorypages.ListedPagePath(env, filepath.ToSlash(file))
	var notes string
	stamp := func(raw []byte) []byte {
		var stamped []byte
		stamped, notes = StampPage(listed, raw, deps.now(), deps.SessionID)
		return stamped
	}
	out, err := write(env, forwarded, stamp)
	if err != nil {
		return out, err
	}
	if text, ok := out.(string); ok {
		out = ScopeRelativeText(env.WorkingDirectory(), text)
	}
	if operation == "write" {
		listed = memorypages.ListedPagePath(env, filepath.ToSlash(file))
	}
	if text, ok := out.(string); ok && notes != "" {
		out = text + notes
	}
	r.RecordOwnWrite(deps, env, scope, listed)
	return out, nil
}

// ExecWrite executes memory_write.
func (r *Runtime) ExecWrite(ctx context.Context, host Host, deps Deps, args map[string]any) (any, error) {
	page, err := memorypages.PageFromFields(tool.StringArg(args, "when"), tool.StringArg(args, "content"))
	if err != nil {
		return nil, err
	}
	return r.execOwnWrite(host, deps, args, "write", func(env *execenv.LocalExecutionEnvironment, forwarded map[string]any, stamp func([]byte) []byte) (any, error) {
		forwarded["content"] = string(stamp([]byte(page)))
		return filetool.Write(ctx, env, forwarded, host.FileToolTracker(env))
	})
}

// PageSizeNote returns the note memory_read appends to a page of size bytes.
func PageSizeNote(size int, withSkill bool) string {
	kb := (size + 1023) / 1024 // round up, so a page just over the limit never reads as at it
	if withSkill {
		return fmt.Sprintf("\n\nThis page is long (%d KB). Use the gardening-memory skill to learn how to fix it.", kb)
	}
	return fmt.Sprintf("\n\nThis page is long (%d KB). A memory page should hold one fact.", kb)
}

func indexRowRange(rendered string) (first, last int, ok bool) {
	trimmed := strings.TrimSuffix(rendered, "\n")
	if trimmed == "" {
		return 0, 0, false
	}
	parseRowNum := func(line string) (int, bool) {
		sep := strings.IndexAny(line, "\t:")
		if sep <= 0 {
			return 0, false
		}
		n, err := strconv.Atoi(strings.TrimSpace(line[:sep]))
		return n, err == nil && n > 0
	}
	firstLine, _, _ := strings.Cut(trimmed, "\n")
	lastLine := trimmed
	if _, after, found := strings.CutLast(trimmed, "\n"); found {
		lastLine = after
	}
	f, okF := parseRowNum(firstLine)
	l, okL := parseRowNum(lastLine)
	if !okF || !okL {
		return 0, 0, false
	}
	return f, l, true
}

// IndexSliceFooter returns the continuation footer for a sliced MEMORY.md
// index read when the rendered window ends before the last line.
func IndexSliceFooter(body, rendered, scope, toolName string) string {
	totalLines := strings.Count(body, "\n") + 1
	start, end, ok := indexRowRange(rendered)
	if !ok || end >= totalLines {
		return ""
	}
	return fmt.Sprintf("\n[Showing lines %d-%d of %d; read more with %s(scope=%q, file_path=\"MEMORY.md\", offset=%d)]",
		start, end, totalLines, toolName, scope, end+1)
}

// ExecRead executes memory_read.
func (r *Runtime) ExecRead(ctx context.Context, host Host, deps Deps, args map[string]any) (any, error) {
	scope, file := tool.StringArg(args, "scope"), filepath.Clean(tool.StringArg(args, "file_path"))
	env, forwarded, release, err := r.fileArgs(host, deps, args, "file_path", "read")
	if err != nil {
		return nil, err
	}
	defer release()
	if memorypages.IsIndexPath(file) {
		var rendered Projection
		if err := r.RenderScope(ctx, host, deps, env, &rendered); err != nil {
			return nil, err
		}
		if rendered.Status == "missing" {
			return "This scope has no pages yet.", nil
		}
		body := strings.TrimSuffix(rendered.Index, "\n")
		offset, limit := tool.OptionalIntArg(args, "offset"), tool.OptionalIntArg(args, "limit")
		out := execenv.NumberLines(body, offset, limit)
		return out + IndexSliceFooter(body, out, scope, host.ProviderToolName("memory_read")), nil
	}
	var raw []byte
	out, err := filetool.ReadWith(ctx, forwarded, host.FileToolTracker(env), func(path string, offset, limit *int) (string, execenv.ReadFileMeta, error) {
		text, loaded, meta, err := env.ReadFileRichAndBytesCtx(ctx, path, offset, limit)
		raw = loaded
		return text, meta, err
	})
	if err == nil {
		size := len(raw)
		recordErr := deps.beforeIO(scope, "record")
		if recordErr != nil {
			raw = nil
		}
		listed := filepath.FromSlash(memorypages.ListedPagePath(env, filepath.ToSlash(file)))
		r.RecordContent(scope, listed, raw, recordErr, true)
		if size > PageSizeLimit {
			note := PageSizeNote(size, host.GardeningSkillAvailable())
			switch text := out.(type) {
			case string:
				out = text + note
			case tool.TextResult:
				text.Output += note
				if text.FullOutput != "" {
					text.FullOutput += note
				}
				out = text
			}
		}
	}
	return out, err
}

// ExecEdit executes memory_edit.
func (r *Runtime) ExecEdit(ctx context.Context, host Host, deps Deps, args map[string]any) (any, error) {
	return r.execOwnWrite(host, deps, args, "edit", func(env *execenv.LocalExecutionEnvironment, forwarded map[string]any, stamp func([]byte) []byte) (any, error) {
		return filetool.EditWith(forwarded, host.FileToolTracker(env), func(path string, edits []execenv.FileEdit) (string, error) {
			return env.EditFileBatchWithCtx(ctx, path, edits, stamp)
		})
	})
}

// ExecSearch executes memory_search.
func (r *Runtime) ExecSearch(ctx context.Context, host Host, deps Deps, args map[string]any) (any, error) {
	env, forwarded, release, err := r.fileArgs(host, deps, args, "path", "search")
	if err != nil {
		return nil, err
	}
	defer release()
	return Search(ctx, env, filepath.Clean(tool.StringArg(args, "path")), forwarded)
}

// Search runs the shared memory_search semantics over env's scope.
func Search(ctx context.Context, env *execenv.LocalExecutionEnvironment, pagePath string, args map[string]any) (string, error) {
	g := filetool.ParseFileGrepArgs(args)
	target := filepath.Clean(pagePath)
	if memorypages.IsIndexPath(target) {
		return "", execenv.CheckGrepArgs(g.Pattern, g.Glob, g.CaseInsensitive)
	}
	var skip func(rel string) bool
	if target == "." {
		skip = memorypages.IsIndexPath
	}
	return env.GrepConfinedFiles(ctx, g.Pattern, g.Path, g.Glob, g.CaseInsensitive, g.MaxResults, g.OutputMode, g.ContextLines, skip)
}

// ExecDelete executes memory_delete.
func (r *Runtime) ExecDelete(host Host, deps Deps, args map[string]any) (any, error) {
	return r.execOwnWrite(host, deps, args, "delete", func(env *execenv.LocalExecutionEnvironment, forwarded map[string]any, _ func([]byte) []byte) (any, error) {
		target := tool.StringArg(forwarded, "file_path")
		guard := host.FileToolTracker(env)
		warn := guard.ReadBeforeWriteWarning(target)
		existed := env.FileExists(target)
		if err := env.RemoveConfinedFile(target); err != nil {
			return nil, err
		}
		guard.TrackChange(target, true)
		if existed {
			PruneEmptyDirectories(env, target)
		}
		return warn + "Removed or already absent: " + target, nil
	})
}

// PruneEmptyDirectories removes the directories above file, an absolute path
// in env's scope, that are left empty, deepest first, up to but never
// including the scope root.
func PruneEmptyDirectories(env *execenv.LocalExecutionEnvironment, file string) {
	root := env.WorkingDirectory()
	rel, err := filepath.Rel(root, file)
	if err != nil {
		return
	}
	for dir := filepath.Dir(rel); dir != "."; dir = filepath.Dir(dir) {
		if env.RemoveConfinedEmptyDirectory(filepath.Join(root, dir)) != nil {
			return
		}
	}
}
