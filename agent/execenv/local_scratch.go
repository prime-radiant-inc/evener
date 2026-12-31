package execenv

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/sandbox"
)

// ObserveScratchMoveWindowForTesting installs fn as this environment's
// scratch-move window observer (scratchMovedOut), returning a restore func. It
// is exported because what the window costs is settled by a SESSION's close,
// which lives in another package and cannot reach the field.
func (e *LocalExecutionEnvironment) ObserveScratchMoveWindowForTesting(fn func()) (restore func()) {
	e.scratchMu.Lock()
	defer e.scratchMu.Unlock()
	orig := e.scratchMovedOut
	e.scratchMovedOut = fn
	return func() {
		e.scratchMu.Lock()
		defer e.scratchMu.Unlock()
		e.scratchMovedOut = orig
	}
}

// sandbox returns the environment's fd-anchored enforcement layer, or nil when
// the environment's file tools are unconfined (a nil policy or plain off mode) —
// in which case every file tool keeps its byte-identical afero/os path. The gate
// is FileToolConfined, not Enforced: a write-blocked off policy (a read-only
// delegate on a host with no sandbox backend) has no OS sandbox but still confines
// the file tools, which are then the only thing holding its write boundary. The
// sandboxFS is built lazily and cached, and rebuilt when the session's
// directories have moved since (AdoptSessionScratch): it folds in the concrete
// scratch and temp directories (sessionDirPaths) so the file tools reach the SAME
// directories a spawned shell command gets via $EVENER_SCRATCH_DIR and $TMPDIR —
// regardless of which policy-replacement path built it (EnableSandbox, WithWorkingDirectory's
// re-root, UseControlPolicy), since they all funnel through this single lazy
// builder. The layer returned is acquired for the caller's operation; the caller
// releases it when the operation completes (sandboxFS.release).
//
// An environment whose re-root was refused gets a layer that grants nothing, so
// its file tools refuse every path instead of falling back to the plain
// filesystem.
func (e *LocalExecutionEnvironment) sandbox() *sandboxFS {
	if e.sandboxReRootErr != nil {
		grantsNothing := &sandbox.ResolvedPolicy{Mode: sandbox.ModeRestricted, WriteBlocked: true,
			FileTool: sandbox.AccessScope{Read: sandbox.ReadWorktreeOnly}}
		layer := newSandboxFS(grantsNothing)
		layer.refusal = e.sandboxReRootErr
		layer.acquire()
		return layer
	}
	if e.Sandbox == nil || !e.Sandbox.FileToolConfined() {
		return nil
	}
	e.sbMu.Lock()
	defer e.sbMu.Unlock()
	dirs := e.sessionDirPaths()
	if e.sbfs != nil && e.sbfsDirs != dirs {
		e.retireFileToolLayerLocked(e.sbfs)
		e.sbfs = nil
	}
	if e.sbfs == nil {
		e.sbfs = newSandboxFS(e.Sandbox, dirs.List()...)
		e.sbfs.apps = e.apps
		e.sbfs.grant = e.sandboxGrant
		e.sbfsDirs = dirs
	}
	e.sbfs.acquire()
	return e.sbfs
}

// retireFileToolLayerLocked takes a layer out of service (sandboxFS.retire):
// closed now if no operation holds it, otherwise by the release that drains it.
// The bookkeeping list keeps only the layers still open, re-examined on each
// call. The caller holds sbMu, and since a layer is acquired only under sbMu
// while it is current, a retired layer is never acquired again.
func (e *LocalExecutionEnvironment) retireFileToolLayerLocked(layer *sandboxFS) {
	layer.retire()
	retired := e.retiredFS[:0]
	for _, candidate := range append(e.retiredFS, layer) {
		if !candidate.closed.Load() {
			retired = append(retired, candidate)
		}
	}
	e.retiredFS = retired
	if len(e.retiredFS) == 0 {
		e.retiredFS = nil
	}
}

// sessionDirPaths returns both of this env's session directories, each "" when
// it has none.
func (e *LocalExecutionEnvironment) sessionDirPaths() sandbox.SessionDirs {
	return sandbox.SessionDirs{Scratch: e.sessionScratchPath(), Tmp: e.sessionTmpPath()}
}

// sessionScratchPath returns the concrete per-session scratch directory this
// env's kernel wrapper already grants spawned processes via $EVENER_SCRATCH_DIR
// (agent/sandbox.ApplyEnvFloor), or "" when neither layer has one. It reads
// through Wrapper rather than ownedScratch because a re-rooted clone
// (WithWorkingDirectory) shares the parent's scratch dir via the Wrapper without
// necessarily owning it (ownedScratch is nil on a fresh clone — see its doc
// comment).
//
// A write-blocked policy with no OS sandbox (a read-only delegate on a host with
// no sandbox backend) never builds a wrapper to read through, so it falls back to
// the scratch EnableSandbox provisioned for it, which this env OWNS — the same dir
// overlaySessionEnv exports to its spawned commands, so the model's file tools and
// its shell agree on where they may write.
func (e *LocalExecutionEnvironment) sessionScratchPath() string {
	if e.Wrapper != nil {
		return e.Wrapper.ScratchDir()
	}
	return e.wrapperlessScratchDir()
}

// sessionTmpPath is sessionScratchPath for the session temp directory, the one
// spawned processes get as $TMPDIR.
func (e *LocalExecutionEnvironment) sessionTmpPath() string {
	if e.Wrapper != nil {
		return e.Wrapper.TmpDir()
	}
	e.scratchMu.Lock()
	defer e.scratchMu.Unlock()
	if len(e.tmps) == 0 {
		return ""
	}
	return e.tmps[0].Dir
}

// wrapperlessScratchDir returns the already-provisioned per-session scratch of an
// env with no kernel wrapper, or "" when it has none. It never provisions one:
// both shapes that have one allocate it eagerly (EnableSandbox for a write-blocked
// policy, the first spawn for an ordinary unsandboxed session), and allocating
// from a read path would make a report or a containment check a filesystem side
// effect.
func (e *LocalExecutionEnvironment) wrapperlessScratchDir() string {
	e.scratchMu.Lock()
	defer e.scratchMu.Unlock()
	return e.existingScratchLocked()
}

// existingScratchLocked returns the scratch this env owns or minted unsandboxed,
// or "" when it has neither. The caller holds scratchMu.
func (e *LocalExecutionEnvironment) existingScratchLocked() string {
	if e.ownedScratch != nil {
		return e.ownedScratch.Dir
	}
	if e.unsandboxedScratch != nil {
		return e.unsandboxedScratch.Dir
	}
	return ""
}

// scratchSandboxForAfterRootRead is a test-only seam observing the point in
// scratchSandboxFor between its unlocked read of the scratch root and taking
// sbMu, where a concurrent scratch move can land. Nil in production.
var scratchSandboxForAfterRootRead func()

// scratchSandboxFor returns the cached fd-anchored layer for an already allocated
// unsandboxed scratch root when abs is beneath that root. The normal enforced path
// uses e.sandbox() instead, preserving its full policy (including secret masking
// and git protection). The root fd is opened before the first operation and held
// until environment teardown, so a later path-level symlink/root swap cannot
// redirect the grant.
func (e *LocalExecutionEnvironment) scratchSandboxFor(abs string) *sandboxFS {
	if runtimeGOOS != "linux" && runtimeGOOS != "darwin" {
		return nil
	}
	root := e.sessionScratchPath()
	if root == "" {
		return nil
	}
	if _, _, ok := containingRoot([]string{root}, filepath.Clean(abs)); !ok {
		return nil
	}
	if scratchSandboxForAfterRootRead != nil {
		scratchSandboxForAfterRootRead()
	}
	e.sbMu.Lock()
	defer e.sbMu.Unlock()
	// Re-read the root under the lock (sbMu then scratchMu, the standing
	// order): a scratch move can land between the read above and here, retiring
	// the layer for that root and taking the root away. A layer is installed
	// only for the root current under the lock — never for the one read
	// outside it, which nothing would ever retire.
	if current := e.sessionScratchPath(); current != root {
		root = current
		if root == "" {
			return nil
		}
		if _, _, ok := containingRoot([]string{root}, filepath.Clean(abs)); !ok {
			return nil
		}
	}
	if e.scratchFS != nil && e.scratchFSRoot == root {
		e.scratchFS.acquire()
		return e.scratchFS
	}
	if e.scratchFS != nil {
		e.retireFileToolLayerLocked(e.scratchFS)
		e.scratchFS = nil
		e.scratchFSRoot = ""
	}
	sfs := newScratchSandboxFS(root)
	if err := pinScratchSandboxRoot(sfs, root); err != nil {
		sfs.close()
		return nil
	}
	e.scratchFS = sfs
	e.scratchFSRoot = root
	sfs.acquire()
	return sfs
}

// SessionScratchDir reports the per-session scratch directory spawned commands
// already receive as $EVENER_SCRATCH_DIR — the sandboxed env's wrapper scratch,
// the write-blocked env's own owned dir, or an unsandboxed env's lazily
// provisioned one — and "" when none has been provisioned. $TMPDIR is a
// different directory (sessionTmpPath). It deliberately never
// provisions one: it is a REPORTING accessor (the session prompt's capability
// preamble), and reporting a path must not create it, nor turn a prompt render
// into a filesystem side effect.
func (e *LocalExecutionEnvironment) SessionScratchDir() string {
	return e.sessionScratchPath()
}

// SessionScratchBase reports the temp base this env's session scratch was
// actually allocated in, or "" when no scratch is provisioned or it is a
// disposable one, which no other process serves. Like SessionScratchDir it never
// provisions one: reporting a path must not create it.
func (e *LocalExecutionEnvironment) SessionScratchBase() string {
	return sandbox.SessionScratchBaseOf(e.sessionScratchPath())
}

// TransientScratchBase reports the temp base this env's named scratch is in, or
// will go in, when that base belongs to another session, which deletes it when it
// ends. It is "" for scratch that is kept.
func (e *LocalExecutionEnvironment) TransientScratchBase() string {
	base := e.SessionScratchBase()
	if root, session := e.ScratchIdentity(); base == "" && root != "" {
		base, _ = e.Sandbox.ScratchBase(e.sandboxTmpBase, e.recordedScratchBase(), root, session)
	}
	if !sandbox.IsSessionScopedPath(base) {
		return ""
	}
	return base
}

// SessionScratchTreeRoot reports the root session whose scratch tree this
// env's session scratch occupies — derived from the scratch path itself, the
// one uniform authority across re-rooted clones, adopted scratches, and
// wrapperless envs — or "" when no scratch is provisioned or it is a
// disposable one, which belongs to no tree. Like SessionScratchDir it never
// provisions one: reporting a path must not create it.
func (e *LocalExecutionEnvironment) SessionScratchTreeRoot() string {
	return sandbox.SessionScratchTreeRootOf(e.sessionScratchPath())
}

// WithSandboxInvocationGrant returns a short-lived clone of this env whose file-tool
// enforcement layer additionally permits EXACTLY the one path — the M7 escalation
// approve path re-dispatches a single denied tool call through it. target is the
// location the human approved (the denial's sandbox.DeniedError.ApprovalTarget):
// the operation lands there, and is refused if path no longer resolves to it. The
// clone shares this env's resolved policy, roots, and working directory unchanged;
// it only widens root-containment for that one leaf (masking, git-protection, and
// symlink refusal still apply). It is discarded after the one re-dispatch, so the
// grant cannot leak to any later call. On an off / non-enforced env the grant is
// meaningless and the env is returned unchanged. The clone never owns the session
// directories, so it never disposes them.
//
// The gate stays Enforced() rather than FileToolConfined() on purpose: the only
// policy that separates the two is the write-blocked off box, which only a DELEGATE
// receives, and escalation refuses a subagent session outright (escalationAllowed),
// so no such env can reach this. Widening the gate would add a branch nothing can
// execute — and one whose clone, sharing no owned scratch, would need its own
// handling. If escalation ever reaches delegates, widen it THEN, with the test that
// can finally exercise it.
func (e *LocalExecutionEnvironment) WithSandboxInvocationGrant(path, target string) ExecutionEnvironment {
	if e.Sandbox == nil || !e.Sandbox.Enforced() || strings.TrimSpace(path) == "" || strings.TrimSpace(target) == "" {
		return e
	}
	return &LocalExecutionEnvironment{
		RootDir:             e.RootDir,
		EnvPolicy:           e.EnvPolicy,
		runningPIDs:         e.runningPIDs,
		gitRoots:            e.gitRoots,
		mainRoots:           e.mainRoots,
		fs:                  e.fs,
		commandFactory:      e.commandFactory,
		inheritedEnv:        e.inheritedEnv,
		lookPath:            e.lookPath,
		sandboxTmpBase:      e.sandboxTmpBase,
		terminationGrace:    e.terminationGrace,
		outputCaptureCap:    e.outputCaptureCap,
		LoginPATH:           e.LoginPATH,
		LoginPATHProbeError: e.LoginPATHProbeError,
		Sandbox:             e.Sandbox,
		Wrapper:             e.Wrapper,
		sandboxGrant:        invocationGrant{path: filepath.Clean(path), target: filepath.Clean(target)},
	}
}

// invalidateSandboxFS retires every cached fd-anchored layer (closed once no
// operation holds it) and drops it so the next file tool rebuilds from the
// current policy and scratch. It MUST run whenever e.Sandbox is replaced
// (EnableSandbox, UseControlPolicy) — a stale sbfs captured the OLD policy's
// root fds and would keep enforcing the OLD roots — and when an environment
// loses its scratch to another (AdoptSessionScratch).
func (e *LocalExecutionEnvironment) invalidateSandboxFS() {
	e.sbMu.Lock()
	defer e.sbMu.Unlock()
	e.closeFileToolLayersLocked()
}

// closeFileToolLayersLocked takes every cached fd-anchored layer, current and
// retired, out of service. The caller holds sbMu and is a teardown or a policy
// replacement. A layer no operation holds closes now; one a file tool is still
// mid-operation on (Session.close joins the tool wait group only after the
// environment's Cleanup) closes when that operation completes, so the
// operation never sees a closed root descriptor.
func (e *LocalExecutionEnvironment) closeFileToolLayersLocked() {
	if e.sbfs != nil {
		e.sbfs.retire()
		e.sbfs = nil
		e.sbfsDirs = sandbox.SessionDirs{}
	}
	if e.scratchFS != nil {
		e.scratchFS.retire()
		e.scratchFS = nil
		e.scratchFSRoot = ""
	}
	for _, retired := range e.retiredFS {
		retired.retire()
	}
	e.retiredFS = nil
}

// ownedTmpDir is ownedTmp's directory, or "" if provisioning failed, which
// leaves TMPDIR inherited.
func (e *LocalExecutionEnvironment) ownedTmpDir() string {
	if tmp := e.ownedTmp(); tmp != nil {
		return tmp.Dir
	}
	return ""
}

// ownedTmp returns the temp directory this env exports as TMPDIR, making it on
// first use, or nil if it holds none and provisioning failed. It is a
// convenience, never a launch or spawn blocker, and the failure is remembered.
func (e *LocalExecutionEnvironment) ownedTmp() *envTmp {
	e.scratchMu.Lock()
	defer e.scratchMu.Unlock()
	if e.tmpFailed && len(e.tmps) == 0 {
		return nil
	}
	tmp, _, err := e.openTmpLocked(nil)
	e.tmpFailed = err != nil
	return tmp
}

// openTmpLocked returns the temp directory this env exports, making one when it
// owns none that policy, the sandbox it will be exported to (nil for none), can
// use; opened reports that this call made it. The caller holds scratchMu.
func (e *LocalExecutionEnvironment) openTmpLocked(policy *sandbox.ResolvedPolicy) (tmp *envTmp, opened bool, err error) {
	if len(e.tmps) > 0 && policy.CheckSessionDir(e.tmps[0].Dir) == nil {
		return e.tmps[0], false, nil
	}
	dir, err := sandbox.NewSessionTmp(e.scratchSession, policy)
	if err != nil {
		return nil, false, err
	}
	// No later command gets a directory this one replaces. One that cannot be
	// removed is left to the crashed-scratch sweep.
	_ = e.endTmpsLocked()
	e.tmps = append([]*envTmp{{SessionTmp: dir}}, e.tmps...)
	return e.tmps[0], true, nil
}

// unsandboxedScratchDir lazily provisions (once) and returns this env's
// per-session scratch directory, or "" if provisioning failed. A scratch dir is a
// convenience, never a launch or spawn blocker: a failure silently disables the
// EVENER_SCRATCH_DIR export instead of erroring the command.
//
// A write-blocked env already OWNS one (EnableSandbox provisioned it, and its file
// tools treat it as their single writable root), so this returns that rather than
// minting a second: the model's file tools and its shell must name the same
// directory, and only the owned one is disposed with the env.
func (e *LocalExecutionEnvironment) unsandboxedScratchDir() string {
	e.scratchMu.Lock()
	defer e.scratchMu.Unlock()
	if dir := e.existingScratchLocked(); dir != "" || e.unsandboxedScratchFailed {
		return dir
	}
	scratch, err := e.newSessionScratch(nil, e.scratchRoot, e.scratchSession, e.scratchRecordedBase)
	if err != nil {
		e.unsandboxedScratchFailed = true
		return ""
	}
	e.unsandboxedScratch = scratch
	return scratch.Dir
}

// newSessionScratch creates a fresh per-session scratch directory for this env, in
// the first temp base that serves policy, nil for no sandbox.
// Minting runs inside commandEnvironment's overlay, so it must not spawn
// anything: a spawn re-enters unsandboxedScratchDir and blocks on the scratch
// mutex its caller holds.
//
// root, session and recorded are the env's scratch name and recorded base, read by
// the caller under scratchMu (ScratchIdentity and recordedScratchBase, or the
// fields directly while holding it).
func (e *LocalExecutionEnvironment) newSessionScratch(policy *sandbox.ResolvedPolicy, root, session, recorded string) (*sandbox.SessionScratch, error) {
	base, err := policy.ScratchBase(e.sandboxTmpBase, recorded, root, session)
	if err != nil {
		return nil, err
	}
	if root != "" && session != "" {
		if s, err := sandbox.OpenSessionScratch(base, root, session); err == nil {
			return s, nil
		}
		// A named scratch that cannot be opened (another process holds it, or its
		// path is refused) falls back to a disposable one: the session runs, it
		// just does not get its old directory back.
	}
	return sandbox.NewSessionScratch(base)
}

// EnsureSessionScratch provisions this env's per-session scratch directory
// eagerly and returns it, along with whether this call provisioned it (false
// when an earlier call or EnableSandbox already owns one).
//
// Unlike unsandboxedScratchDir it never latches a failure and never falls back
// to a disposable directory for a NAMED session: a session's durable
// attachment materialization must land in its own scratch tree — the directory
// the hub serves documents from and the session reopens on resume — so a
// transient refusal (another process's lease, a refused path) returns the
// error and leaves the env ready to retry once it clears. Only an unnamed
// environment, which has no tree to land in, mints a disposable directory.
//
// The scratch it provisions is the same directory this env's spawned commands
// receive as $EVENER_SCRATCH_DIR and its file tools are granted: it is stored
// on the env, so every later accessor and the session's teardown see it.
func (e *LocalExecutionEnvironment) EnsureSessionScratch() (dir string, created bool, err error) {
	if e == nil {
		return "", false, errors.New("execenv: nil environment has no session scratch")
	}
	if e.Wrapper != nil {
		if scratch := e.Wrapper.ScratchDir(); scratch != "" {
			return scratch, false, nil
		}
	}
	e.scratchMu.Lock()
	defer e.scratchMu.Unlock()
	if dir := e.existingScratchLocked(); dir != "" {
		return dir, false, nil
	}
	var unsandboxed *sandbox.ResolvedPolicy
	base, err := unsandboxed.ScratchBase(e.sandboxTmpBase, e.scratchRecordedBase, e.scratchRoot, e.scratchSession)
	if err != nil {
		return "", false, err
	}
	var scratch *sandbox.SessionScratch
	if e.scratchRoot != "" && e.scratchSession != "" {
		scratch, err = sandbox.OpenSessionScratch(base, e.scratchRoot, e.scratchSession)
	} else {
		scratch, err = sandbox.NewSessionScratch(base)
	}
	if err != nil {
		return "", false, err
	}
	e.unsandboxedScratch = scratch
	return scratch.Dir, true, nil
}

// SetScratchIdentity names the session this env's scratch belongs to: rootID is
// the top-level session of the tree, sessionID this session (the root's own ID
// for the root). Call it before the env mints a scratch — before EnableSandbox
// for a sandboxed env — so the scratch is that session's directory in its root's
// tree, kept across the session's ends and reopened on resume.
func (e *LocalExecutionEnvironment) SetScratchIdentity(rootID, sessionID string) {
	e.scratchMu.Lock()
	defer e.scratchMu.Unlock()
	e.scratchRoot, e.scratchSession = rootID, sessionID
}

// ScratchIdentity reports the session this env's scratch belongs to, as set by
// SetScratchIdentity; both are empty when it was never named.
func (e *LocalExecutionEnvironment) ScratchIdentity() (rootID, sessionID string) {
	e.scratchMu.Lock()
	defer e.scratchMu.Unlock()
	return e.scratchRoot, e.scratchSession
}

// SetRecordedScratchBase names the temp base the session's last run recorded
// (SessionMeta.ScratchTempDir), where its scratch is looked for besides the bases a
// new one can go in. Like SetScratchIdentity, call it before the env mints one.
func (e *LocalExecutionEnvironment) SetRecordedScratchBase(base string) {
	e.scratchMu.Lock()
	defer e.scratchMu.Unlock()
	e.scratchRecordedBase = base
}

func (e *LocalExecutionEnvironment) recordedScratchBase() string {
	e.scratchMu.Lock()
	defer e.scratchMu.Unlock()
	return e.scratchRecordedBase
}

// ScratchOwnerSession reports the session whose named scratch directory this
// env's spawned commands actually write into. A re-rooted clone
// (WithWorkingDirectory) shares its parent's kernel wrapper and writes into
// the parent's scratch even though its own mint identity names the clone, so
// the wrapper arm reads the owner from the wrapper's scratch path — the
// directory's own name, and "" for the disposable scratch no tree holds —
// while a wrapperless env mints under its own identity, which therefore names
// the directory the next mint reopens even before any exists.
func (e *LocalExecutionEnvironment) ScratchOwnerSession() string {
	if e.Wrapper != nil {
		return sandbox.SessionScratchOwnerOf(e.Wrapper.ScratchDir())
	}
	e.scratchMu.Lock()
	defer e.scratchMu.Unlock()
	return e.scratchSession
}

// EndSessionScratch settles this env's directories at a session's end — close,
// idle retirement, a delegate's teardown or idle release. A named scratch
// (SetScratchIdentity) is kept with its lease released so resume reopens it;
// permanent delegate disposal, root archive, or aged-empty sweep removes it.
// A disposable scratch is removed. The temp directory is removed unless a
// detached command still uses it. Call it only on an env the caller owns.
func (e *LocalExecutionEnvironment) EndSessionScratch() error {
	return e.settleSessionScratch((*sandbox.SessionScratch).End)
}

// settleSessionScratch hands each scratch this env owns to settle, drops its
// ownership, and ends the temp directories.
func (e *LocalExecutionEnvironment) settleSessionScratch(settle func(*sandbox.SessionScratch) error) error {
	e.invalidateSandboxFS()
	e.scratchMu.Lock()
	defer e.scratchMu.Unlock()
	var errs []error
	if scratch := e.ownedScratch; scratch != nil {
		e.ownedScratch = nil
		errs = append(errs, settle(scratch))
	}
	if scratch := e.unsandboxedScratch; scratch != nil {
		e.unsandboxedScratch = nil
		errs = append(errs, settle(scratch))
	}
	errs = append(errs, e.endTmpsLocked())
	return errors.Join(errs...)
}

// RetainSessionScratch releases the lease of every per-session directory this
// env provisioned — the scratch it owns from EnableSandbox, the one an
// unsandboxed env mints lazily on its first command, and its temp directories —
// without removing them. Cleanup calls it once the env's processes are gone; the
// session's end then settles the directories (EndSessionScratch).
func (e *LocalExecutionEnvironment) RetainSessionScratch() {
	e.invalidateSandboxFS()
	// Releasing a lease mutates it, and two teardowns can retain the same env
	// at once (a swap rolling back onto the parked restore environment while
	// close retains it), so the release itself runs under scratchMu.
	e.scratchMu.Lock()
	defer e.scratchMu.Unlock()
	_ = e.ownedScratch.Retain()
	_ = e.unsandboxedScratch.Retain()
	for _, tmp := range e.tmps {
		_ = tmp.Retain()
	}
}

// EnableSandbox provisions this env for a sandboxed session from an already-
// resolved policy: it opens the session's scratch directory (the session's named
// one, or a fresh disposable one) and its temp directory, both owned by the env
// and both outside every root the policy lets the session write, attaches the
// policy, and builds the kernel wrapper from the policy, the probed backend
// binary, and those two directories. It is the single "provision at env
// construction, settle at session end" wiring point.
//
// A nil or non-enforced (off) policy builds no wrapper; only a write-blocked one
// provisions anything, so an off env stays byte-identical to today. On any
// failure what this call opened is disposed and the env is left unsandboxed so a
// half-wired sandbox never runs.
//
// An environment whose re-root was refused keeps that refusal: no later policy
// makes it usable.
func (e *LocalExecutionEnvironment) EnableSandbox(policy *sandbox.ResolvedPolicy) error {
	if e.sandboxReRootErr != nil {
		return e.sandboxReRootErr
	}
	// EnableSandbox establishes the COMPLETE sandbox state, so it always resets,
	// on the off path, any policy/wrapper a prior
	// WithWorkingDirectory re-rooted onto this env — a delegate's box must be a pure
	// function of ITS OWN policy, never a parent's leaked one. The policy is being
	// replaced, so drop the cached fd layer, and release (but retain) any tmp a prior
	// call owned so a second EnableSandbox never silently deletes handed-off work.
	e.invalidateSandboxFS()
	e.scratchMu.Lock()
	prior := e.ownedScratch
	e.ownedScratch = nil
	_ = prior.Retain()
	e.scratchMu.Unlock()
	if policy == nil || !policy.Enforced() {
		e.Sandbox = policy
		e.Wrapper = nil
		// A write-blocked off policy has no OS sandbox to provision but still confines
		// the file tools, whose only writable places are the session's scratch and
		// temp. Provision both here rather than on first use so the scratch path is
		// available to the session prompt that tells the delegate where it may write —
		// a prompt render must not create directories, so it can only report one that
		// already exists. The env OWNS them, exactly as the enforced path below does,
		// so a spawn that fails after this point disposes them (DisposeSandboxScratch)
		// instead of leaking directories AND the flock leases that keep the
		// crashed-scratch sweeper away from them.
		//
		// Best-effort, each on its own: losing one costs the delegate that writable
		// place, which denies writes — the fail-closed direction — and must not block
		// a spawn.
		if policy != nil && policy.FileToolConfined() {
			root, session := e.ScratchIdentity()
			if scratch, err := e.newSessionScratch(policy, root, session, e.recordedScratchBase()); err == nil {
				e.setOwnedScratch(scratch)
			}
			e.ownedTmp()
		}
		return nil
	}
	root, session := e.ScratchIdentity()
	scratch, err := e.newSessionScratch(policy, root, session, e.recordedScratchBase())
	if err != nil {
		// Leave the env unsandboxed: a half-wired sandbox must never run, and the
		// prior policy/wrapper (torn down above) must not silently persist.
		e.Sandbox = nil
		e.Wrapper = nil
		return err
	}
	var openedTmp bool
	fail := func(err error) error {
		_ = scratch.End()
		if openedTmp {
			e.scratchMu.Lock()
			_ = e.endTmpsLocked()
			e.scratchMu.Unlock()
		}
		e.Sandbox = nil
		e.Wrapper = nil
		return err
	}
	// Provision the kernel wrapper for whichever backend resolved — bubblewrap on
	// Linux, sandbox-exec (Seatbelt) on macOS. An enforced policy always resolves to
	// a real backend; one with no usable backend binary fails closed (unconfined
	// spawns would half-enforce and the enforcement line would overstate) rather
	// than run half-wired.
	binPath := policy.HostBinaryPath()
	if binPath == "" {
		return fail(&sandbox.RefusalError{
			Mode: policy.Mode, Net: policy.Network, RequiredBackend: policy.Backend.String(),
			Reason: fmt.Sprintf("--sandbox %s: no %s backend binary is available to provision kernel confinement", policy.Mode, policy.Backend),
		})
	}
	e.scratchMu.Lock()
	tmp, openedTmp, err := e.openTmpLocked(policy)
	e.scratchMu.Unlock()
	if err != nil {
		return fail(err)
	}
	w, err := sandbox.NewWrapper(*policy, binPath, sandbox.SessionDirs{Scratch: scratch.Dir, Tmp: tmp.Dir})
	if err != nil {
		return fail(err)
	}
	e.Wrapper = w
	e.Sandbox = policy
	e.setOwnedScratch(scratch)
	return nil
}

func (e *LocalExecutionEnvironment) setOwnedScratch(scratch *sandbox.SessionScratch) {
	e.scratchMu.Lock()
	e.ownedScratch = scratch
	e.scratchMu.Unlock()
}

// DisposeSandboxScratch removes the scratch and temp directories and releases the
// cached file-tool fds this env provisioned via EnableSandbox, WITHOUT the process
// teardown Cleanup performs. A spawn path that EnableSandbox'd a FRESH env (a
// re-rooted or cloned one) and then failed before a session adopts it calls this so
// the directories are not leaked — the failed env is never handed to a session that
// would Cleanup it. It must run only on such a freshly-provisioned env, never on the
// shared parent env, whose live children's caches point into ITS directories; a
// fresh re-rooted clone owns nothing of the parent's (WithWorkingDirectory does
// not copy them), so disposing a clone's own cannot touch the parent's.
func (e *LocalExecutionEnvironment) DisposeSandboxScratch() {
	e.invalidateSandboxFS()
	// Under scratchMu for the same reason RetainSessionScratch releases under
	// it: a concurrent retain of the same env must not race the lease release
	// inside Cleanup. That holds scratchMu across the RemoveAll, which the
	// field's "never across a subprocess" invariant permits: no command runs
	// here, and Dispose's contract is a fresh environment no session adopted,
	// so nothing else is minting or reading its directories meanwhile.
	e.scratchMu.Lock()
	defer e.scratchMu.Unlock()
	scratch := e.ownedScratch
	e.ownedScratch = nil
	_ = scratch.Cleanup()
	_ = e.endTmpsLocked()
}

// DisposeUnsandboxedScratch releases the lazily minted per-session scratch this
// env provisioned and removes it, WITHOUT the process teardown Cleanup performs.
// The next spawned command lazily mints a replacement.
//
// The session temp directory is deliberately NOT touched here: this env keeps
// working, so its TMPDIR must keep naming a live directory for the children it
// already spawned. The env's own end settles it.
func (e *LocalExecutionEnvironment) DisposeUnsandboxedScratch() {
	e.scratchMu.Lock()
	defer e.scratchMu.Unlock()
	if tmp := e.unsandboxedScratch; tmp != nil {
		e.unsandboxedScratch = nil
		_ = tmp.Cleanup()
	}
}

// DisposeSessionScratch removes every per-session directory this env owns: the
// scratch EnableSandbox provisioned, the scratch an unsandboxed env mints on its
// first command, and the temp directories. A temp directory a detached command
// was given is kept, lease released, because the command still uses it; the
// crashed-scratch sweep reclaims it later. Call it only on an environment the
// caller owns, never on a parent's shared one whose live children point into its
// directories. Idempotent.
func (e *LocalExecutionEnvironment) DisposeSessionScratch() error {
	return e.settleSessionScratch((*sandbox.SessionScratch).Cleanup)
}

// endTmpsLocked removes the temp directories. One that a detached command still
// uses has its lease released and is left for the crashed-scratch sweep. The
// caller holds scratchMu.
func (e *LocalExecutionEnvironment) endTmpsLocked() error {
	var errs []error
	var kept []*envTmp
	for _, tmp := range e.tmps {
		if tmp.usedByDetached.Load() {
			errs = append(errs, tmp.Retain())
			kept = append(kept, tmp)
			continue
		}
		errs = append(errs, tmp.Remove())
	}
	e.tmps = kept
	return errors.Join(errs...)
}

// AdoptSessionScratch moves every per-session directory from `from` — the
// scratch EnableSandbox provisioned, the one an unsandboxed env minted on its
// first command, and the temp directory — onto this env, leases included,
// leaving `from` owning none. A session that swaps its environment for a
// re-rooted clone (a worktree enter, exit, or re-entry on resume) keeps working
// in the scratch the original provisioned: the clone's re-rooted kernel wrapper carries the same
// directories, and an unsandboxed clone exports whatever it is handed. Exactly
// one environment owns each directory, and it must be the one the session's own
// teardown reaches, so ownership follows the swap.
//
// A kind this env already owns stays put. Live commands on this env may be
// using it — a child spawned with no working_dir shares its parent's
// environment object, and mints a scratch there while the parent is away on a
// clone — so this env's path stays stable for them and the incoming one is
// retained instead: its lease released, its directory kept for the handoff,
// as with any scratch a session hands off. Nothing is ever dropped unreleased.
//
// The temp directory moves too, so a session's swaps reuse one, and whatever
// build cache its commands put there. If this env already exports one, it goes
// on exporting that one, to the session as well, and the incoming one is held
// behind it, lease and all, and removed when this env ends: a released one would
// sit on disk until the crashed-scratch sweep. The last one held is the one that
// moves, so an env holding two keeps exporting its own and hands the session's
// on, and repeated swaps between the same environments never add more.
func (e *LocalExecutionEnvironment) AdoptSessionScratch(from *LocalExecutionEnvironment) {
	if from == nil || from == e {
		return
	}
	// The two envs' locks are never held together, so swaps in opposite
	// directions cannot deadlock; whatever this env keeps is retained after
	// both are released.
	//
	// Between the two, `from` owns nothing, and a command a child sharing it
	// spawns there mints a scratch this move never sees. That interval needs no
	// bookkeeping of its own: its outcome is the one a spawn landing just AFTER
	// the move produces, which is how an emptied source already behaves. The
	// one thing it does not reproduce is timing, not outcome — the source's
	// invalidateSandboxFS below runs after the interval, so a layer the mint
	// had just built is retired where the later ordering would have kept it,
	// costing one lazy rebuild and nothing else.
	//
	// What accounts for the scratch is the ENVIRONMENT, not the move. A session
	// keeps every environment it swapped away from within its close's reach:
	// worktreeRestoreEnv or abandonedEnvs, and swapEnvAndRefresh writes the
	// install and BOTH records under one s.mu hold, which close reads under the
	// same lock — so a close can never observe an installed target without the
	// source recorded. That record is what releases the lease. A "moving" flag
	// making the mint wait would change no outcome, and it would put a blocking
	// wait in commandEnvironment's overlay, which every spawn on every
	// environment goes through.
	from.scratchMu.Lock()
	owned, unsandboxed := from.ownedScratch, from.unsandboxedScratch
	from.ownedScratch, from.unsandboxedScratch = nil, nil
	var tmp *envTmp
	if last := len(from.tmps) - 1; last >= 0 {
		tmp = from.tmps[last]
		from.tmps = from.tmps[:last]
	}
	window := from.scratchMovedOut
	root, session, recorded := from.scratchRoot, from.scratchSession, from.scratchRecordedBase
	from.scratchMu.Unlock()
	if window != nil {
		window()
	}
	e.scratchMu.Lock()
	// The session's name moves with it too, so a scratch first minted on this
	// env is still the session's own directory rather than a disposable one.
	if e.scratchRoot == "" {
		e.scratchRoot, e.scratchSession, e.scratchRecordedBase = root, session, recorded
	}
	if e.ownedScratch == nil {
		e.ownedScratch, owned = owned, nil
	}
	if e.unsandboxedScratch == nil {
		e.unsandboxedScratch, unsandboxed = unsandboxed, nil
	}
	if tmp != nil {
		e.tmps = append(e.tmps, tmp)
	}
	e.scratchMu.Unlock()
	// Safe outside scratchMu: both pointers were taken out of from exclusively
	// under from.scratchMu, so no environment references them any more and no
	// concurrent retain can reach them.
	_ = owned.Retain()
	_ = unsandboxed.Retain()
	// The file-tool layers each env built around the scratch it held go through
	// the same drain a rebuild uses. The source's go unconditionally: it no
	// longer owns the scratch whatever root its layers recorded (a wrapper
	// reports the same directories before and after the move), and it may never
	// be touched again (a clone discarded on exit), so without this its root
	// descriptors would stay open for the daemon's uptime. The target's go only
	// if its effective path changed; it is the environment the session now
	// works in.
	from.invalidateSandboxFS()
	e.retireStaleFileToolLayers()
}

// retireStaleFileToolLayers retires every cached file-tool layer whose roots no
// longer match this env's effective session directories — the layers a scratch
// move left behind — so they close once drained instead of waiting for a lookup
// that may never come.
func (e *LocalExecutionEnvironment) retireStaleFileToolLayers() {
	e.sbMu.Lock()
	defer e.sbMu.Unlock()
	dirs := e.sessionDirPaths()
	if e.sbfs != nil && e.sbfsDirs != dirs {
		e.retireFileToolLayerLocked(e.sbfs)
		e.sbfs = nil
		e.sbfsDirs = sandbox.SessionDirs{}
	}
	if e.scratchFS != nil && e.scratchFSRoot != dirs.Scratch {
		e.retireFileToolLayerLocked(e.scratchFS)
		e.scratchFS = nil
		e.scratchFSRoot = ""
	}
}
