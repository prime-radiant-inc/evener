package sandbox

import (
	"maps"
	"path/filepath"
	"slices"

	"primeradiant.com/evener/identifier"
)

// ReRoot re-resolves this policy against a different working directory, returning
// a fresh *ResolvedPolicy whose grants are anchored at cwd — the single
// re-rooting primitive every env re-root funnels through (subagent/delegate lane
// spawn, delegate resume, managed-worktree switch). It re-runs the M1 root +
// gitdir resolution against cwd from the policy's RETAINED inputs
// (mode/net/denylist-deltas/extra-roots + host facts), so a child delegate in its
// own worktree is confined to THAT worktree with fresh gitdir resolution — never
// to the parent's roots, which a plain pointer-copy would leak (a containment
// hole). It fails closed: a target the host cannot enforce (e.g. a mode+net the
// backend cannot serve) returns the same typed *RefusalError Resolve does, which
// the caller surfaces (a spawn errors, a resume is marked not-resumable, a
// worktree switch is refused) rather than silently downgrading.
//
//   - nil receiver → nil, nil (off is a no-op; the env carries no policy).
//   - an ENFORCED policy that retained no inputs (a hand-built literal, only
//     reachable in tests) → a typed *RefusalError. Re-rooting is a containment
//     boundary, so an un-re-rootable enforced policy fails CLOSED rather than
//     silently passing the source's worktree-anchored roots through to the child.
//     A Resolve-produced enforced policy always retains its inputs, so this never
//     fires in production.
func (rp *ResolvedPolicy) ReRoot(cwd string) (*ResolvedPolicy, error) {
	if rp == nil {
		return nil, nil
	}
	if err := rp.reRootableInputs(); err != nil {
		return nil, err
	}
	out, err := Resolve(rp.resolveInputs, rp.resolveHost, cwd)
	if err != nil {
		return nil, err
	}
	out, err = rp.AcceptDerived(out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// AcceptDerived holds a policy derived from this one's session tree (a
// re-root, a control policy, a delegate's own box, a delegate restore) to the
// repository the user chose. On canonical paths as the filesystem spells them,
// child is accepted when:
//
//   - its common dir is the root session's, and classification accepted it
//     (a worktree switch, a delegate lane, the control policy of a linked
//     worktree), but a folder that was narrowed to (GitLayout.narrowedTo) must
//     also be inside this policy's worktree root or the folder the root session
//     was narrowed to; or
//   - its worktree root is at or inside this policy's worktree root, and its
//     common dir lies inside that root too or it grants nothing outside its
//     own worktree (a repository made during the session, a submodule, a
//     subdirectory).
//
// Comparing the first rule against the root session, not this policy, keeps
// every step in that repository. A child at this
// policy's own worktree root must also find its .git to be the link this policy
// recorded, or no link when it recorded none. Unless this policy's commands
// write nothing, a child must also find each link both policies protect to be
// as this policy recorded it. An accepted child writes git data only where this
// policy recorded it, or inside this policy's worktree root. It inherits the
// root's common dir and, unless it is in the root's repository, whose surfaces
// it lists itself, this policy's protected git surfaces, which a write root
// inside the workspace can hold. It gets no read root for a Go toolchain that a
// restricted policy has none for: that policy's commands may write it, being
// admitted with their worktree. Anything else is a *RefusalError. A nil or off
// policy, write-blocked or not, grants no workspace and constrains nothing.
func (rp *ResolvedPolicy) AcceptDerived(child ResolvedPolicy) (ResolvedPolicy, error) {
	if rp == nil || rp.Mode == ModeOff {
		return child, nil
	}
	if r, ok := relocatedRoot(rp.spawnedReadRootsAt, child.spawnedReadRootsAt); !ok {
		return ResolvedPolicy{}, relocatedRefusal(child, r)
	}
	if r, ok := relocatedRoot(rp.extraRootsAt, child.extraRootsAt); !ok {
		return ResolvedPolicy{}, relocatedRefusal(child, r)
	}
	g := child.Git
	workspace, worktree, common := onDiskSpelling(rp.Git.WorktreeRoot), onDiskSpelling(g.WorktreeRoot), onDiskSpelling(g.CommonDir)
	rootCommon := rp.rootCommonDir != "" && common == onDiskSpelling(rp.rootCommonDir)
	sameRepository := rootCommon && !g.OutsideRefused && (g.narrowedFrom == "" ||
		identifier.PathUnder(worktree, workspace) || rp.rootFolder != "" && identifier.PathUnder(worktree, onDiskSpelling(rp.rootFolder)))
	inside := identifier.PathUnder(worktree, workspace) &&
		(g.CommonDir == "" || identifier.PathUnder(common, workspace) || !grantsOutsideWorktree(g))
	if !sameRepository && !inside {
		reason := g.WorktreeRoot + " is outside the repository and workspace this session's sandbox was chosen for"
		if g.pointerLinked() && rootCommon {
			reason = g.outsideRefusal()
		}
		return ResolvedPolicy{}, child.refuse(RefusalDefinitive, reason)
	}
	for _, link := range slices.Concat(rp.Git.links, g.links) {
		recorded := rp.Git.linkAt(link.entry)
		if len(rp.Spawned.WriteRoots) == 0 || recorded.sameAs(g.linkAt(link.entry)) || !slices.Contains(rp.Git.ProtectedPaths, link.entry) || !slices.Contains(g.ProtectedPaths, link.entry) {
			continue
		}
		if recorded == (gitLink{}) {
			return ResolvedPolicy{}, relocatedRefusal(child, link.entry)
		}
		return ResolvedPolicy{}, changedGitLinkRefusal(child, recorded)
	}
	entry := filepath.Join(rp.Git.WorktreeRoot, ".git")
	now, recorded := g.linkAt(filepath.Join(g.WorktreeRoot, ".git")), rp.Git.linkAt(entry)
	if worktree == workspace && (now.target != recorded.target || !samePlace(now.place, recorded.place)) {
		return ResolvedPolicy{}, relocatedRefusal(child, entry)
	}
	if !sameRepository {
		child.Git.links = slices.Compact(slices.Concat(g.links, rp.Git.links))
		child.Git.ProtectedPaths = dedupeRoots(slices.Concat(g.ProtectedPaths, rp.Git.ProtectedPaths))
		child.Git.otherConfigs = dedupeRoots(slices.Concat(g.otherConfigs, rp.Git.otherConfigs))
		child.registries = dedupeRoots(slices.Concat(child.registries, rp.registries))
	}
	if goRoot := child.resolveHost.GoRoot; rp.Mode == ModeRestricted && !slices.Contains(rp.Spawned.ReadRoots, goRoot) {
		child.Spawned.ReadRoots = slices.DeleteFunc(slices.Clone(child.Spawned.ReadRoots), func(r string) bool { return r == goRoot })
	}
	child.gitWritesAt = maps.Clone(child.gitWritesAt)
	for p, at := range child.gitWritesAt {
		if recorded, ok := rp.gitWritesAt[p]; ok {
			child.gitWritesAt[p] = recorded
		} else if !identifier.PathUnder(at, workspace) {
			child.gitWritesAt[p] = p
		}
	}
	child.rootCommonDir, child.rootFolder = rp.rootCommonDir, rp.rootFolder
	return child, nil
}

// relocatedRoot reports the first root both maps record at different canonical
// locations, and ok when there is none: a derived policy reuses where its
// parent recorded each root.
func relocatedRoot(parent, child map[string]string) (string, bool) {
	for _, r := range slices.Sorted(maps.Keys(parent)) {
		if at, ok := child[r]; ok && at != parent[r] {
			return r, false
		}
	}
	return "", true
}

func relocatedRefusal(child ResolvedPolicy, root string) error {
	return child.refuse(RefusalDefinitive, root+" no longer resolves where it did when this session's sandbox was built")
}

// grantsOutsideWorktree reports whether a layout grants a read or write outside
// its own worktree root.
func grantsOutsideWorktree(l GitLayout) bool {
	outside := func(p string) bool { return !identifier.PathUnder(p, l.WorktreeRoot) }
	return slices.ContainsFunc(l.ReadGrantPaths, outside) || slices.ContainsFunc(l.WritablePaths, outside)
}

// reRootableInputs fails closed when an enforced policy carries no retained
// resolve inputs (not produced by Resolve). Off policies re-resolve trivially, so
// they are exempt.
func (rp *ResolvedPolicy) reRootableInputs() error {
	if rp.Mode != ModeOff && rp.resolveInputs.Mode == ModeOff {
		return rp.refuse(RefusalDefinitive,
			"cannot re-root a sandbox policy that retained no resolve inputs (it was not produced by Resolve); refusing rather than leaking the source worktree's roots")
	}
	return nil
}

// ControlPolicy returns the manage_worktree main-repo control variant of this
// policy: re-resolved at mainRepoRoot (so its grants anchor at the MAIN repo, not
// the current linked-worktree tool root) with the worktree registry
// (<main>/.git/worktrees) granted to the file tools so the lifecycle ops can
// edit registry entries. Its spawned commands reach the registry through the
// worktree or common-dir bind; a bubblewrap command under any other policy sees
// it read-only (readOnlyRegistries). .git/config and hooks stay in
// Git.ProtectedPaths — write-denied by the enforcement layers (the bwrap backend
// re-binds ProtectedPaths read-only AFTER the writable binds; the in-process
// file-tool layer refuses a write to any protected surface), even though they sit
// under the writable main-repo root, exactly as a normal workspace-write
// worktree's own .git/config does today.
//
// Only writable modes manage worktrees: a read-only session's control env stays
// read-only (it can list/status worktrees but never create/remove one), so the
// registry is granted ONLY when the re-resolved policy already grants writes.
//
// worktreeDirs are worktrees outside the main repo that the caller is about to
// add, by their canonical paths. They are granted alongside the registry, under
// the same condition, to the file tools and to spawned commands.
//
//   - nil receiver → nil, nil.
//   - an enforced policy with no retained inputs → typed *RefusalError (fail closed).
//   - a host that cannot enforce the mode at mainRepoRoot → typed *RefusalError.
//   - off / read-only / a non-enforced result → returned re-rooted, un-widened.
func (rp *ResolvedPolicy) ControlPolicy(mainRepoRoot string, worktreeDirs ...string) (*ResolvedPolicy, error) {
	out, err := rp.ReRoot(mainRepoRoot)
	if err != nil || out == nil {
		return nil, err
	}
	// No writes to widen: off, read-only, a git dir we could not classify, or
	// one outside the worktree that did not prove it belongs to it.
	if !out.Enforced() || out.Git.CommonDir == "" || out.Git.OutsideRefused || len(out.Spawned.WriteRoots) == 0 {
		return out, nil
	}
	registry := worktreeRegistry(out.Git.CommonDir)
	// Only the file tools get the registry as a root of its own: a
	// submodule's registry can lie outside its control root. Spawned commands
	// reach it through the worktree or common-dir bind, which the backends
	// bind by canonical path, and bubblewrap must not cover it read-only.
	out.registries = slices.DeleteFunc(out.registries, func(r string) bool { return r == registry })
	fileGrants := slices.Concat([]string{registry}, worktreeDirs)
	out.FileTool.WriteRoots = dedupeRoots(slices.Concat(out.FileTool.WriteRoots, fileGrants))
	out.Spawned.WriteRoots = dedupeRoots(slices.Concat(out.Spawned.WriteRoots, worktreeDirs))
	// Uphold the fail-closed invariant: never grant a masked path.
	out.FileTool.WriteRoots = filterMasked(out.FileTool.WriteRoots, *out)
	out.Spawned.WriteRoots = filterMasked(out.Spawned.WriteRoots, *out)
	if err := refuseWritableState(*out, out.resolveHost); err != nil {
		return nil, err
	}
	out.fileToolRootsAt = recordRoots(out.fileToolRootsAt, &pathReads{}, fileGrants...)
	return out, nil
}

// WithReadOnlyRoots returns a copy of rp with dirs added to Spawned.ReadRoots
// (filtered against Masked), leaving all write roots unchanged. It lets a
// restricted control env — or a workspace-write control env inspecting a path
// hidden by Bubblewrap's private /tmp or /dev/shm mounts — read a verified
// Evener-managed worktree outside the main checkout without granting write
// access to it.
func (rp ResolvedPolicy) WithReadOnlyRoots(dirs ...string) ResolvedPolicy {
	if !rp.Enforced() || rp.Mode == ModeReadOnly || len(dirs) == 0 {
		return rp
	}
	rp.Spawned.ReadRoots = filterMasked(dedupeRoots(slices.Concat(rp.Spawned.ReadRoots, dirs)), rp)
	return rp
}

// WithSessionScratch returns a copy of rp with dir folded into the file-tool
// layer's grants: a write root always (every mode's file-tool "temp only"/"+
// temp" carve-out per docs/internals/sandbox-internals.md IS this grant — without it read-only
// has no writable file-tool root at all), and a read root too when the mode is
// worktree-confined (restricted), whose ReadRoots would otherwise exclude a
// directory the session just wrote into.
//
// Resolve cannot grant dir directly: EnableSandbox creates the concrete scratch
// directory only AFTER resolving the policy (the directory does not exist yet at
// resolve time), so this is the one late-bound file-tool grant — the execenv
// package calls it when it builds the file-tool enforcement layer, passing the
// concrete directory. It grants the session's temp directory the same way. The
// kernel-wrapped spawned-process layer needs no equivalent: it takes both
// directories separately from rp.Spawned (buildBwrapArgv, SeatbeltPolicy), so
// Spawned's roots are left untouched here.
//
// A blank dir, or a policy whose file tools are not confined at all (plain off),
// returns rp unchanged. The gate is FileToolConfined rather than Enforced because
// this grant belongs to the FILE-TOOL layer: a write-blocked off policy (the
// degraded read-only delegate) builds that layer with no write root, so without
// the scratch grant it would have nowhere writable at all. The result still
// upholds the "never grant a masked path" invariant (filterMasked), though a
// freshly created session-private directory is never itself denylisted.
func (rp ResolvedPolicy) WithSessionScratch(dir string) ResolvedPolicy {
	if dir == "" || !rp.FileToolConfined() {
		return rp
	}
	rp.FileTool.WriteRoots = filterMasked(
		dedupeRoots(append(append([]string{}, rp.FileTool.WriteRoots...), dir)), rp)
	if rp.FileTool.Read == ReadWorktreeOnly {
		rp.FileTool.ReadRoots = filterMasked(
			dedupeRoots(append(append([]string{}, rp.FileTool.ReadRoots...), dir)), rp)
	}
	rp.fileToolRootsAt = recordRoots(rp.fileToolRootsAt, &pathReads{}, dir)
	return rp
}

// Inputs returns the backend-independent policy REQUEST this policy was resolved
// from (mode, network, denylist deltas, extra roots). It is what a delegate
// descriptor persists so a resumed delegate can RE-RESOLVE against its lane plus
// freshly-probed host facts — never the worktree-anchored resolved roots, which a
// config that loosened between evener runs must not be able to widen. Zero for a
// hand-built literal (not Resolve-produced).
func (rp ResolvedPolicy) Inputs() SandboxPolicy { return rp.resolveInputs }

// HostBwrapPath returns the probed bubblewrap binary path the policy was resolved
// against (empty when none / off / non-Linux), so the env layer can build the
// kernel wrapper from a resolved policy without separately threading host facts.
func (rp ResolvedPolicy) HostBwrapPath() string { return rp.resolveHost.BwrapPath }

// HostBinaryPath returns the probed backend-binary path the policy was resolved
// against, matching its Backend: bubblewrap on Linux, /usr/bin/sandbox-exec on
// macOS. Empty for off / a non-enforcing policy or a backend with no binary, so
// the env layer can provision the wrapper for whichever backend resolved without
// re-threading host facts.
func (rp ResolvedPolicy) HostBinaryPath() string {
	switch rp.Backend {
	case BackendBwrap:
		return rp.resolveHost.BwrapPath
	case BackendSeatbelt:
		return rp.resolveHost.SandboxExecPath
	default:
		return ""
	}
}

// WithPolicy returns a copy of the wrapper enforcing rp instead of its current
// policy, keeping the same probed bwrap binary and session directories. It is how
// the manage_worktree control env swaps in the ControlPolicy variant without
// re-provisioning them. A nil receiver returns nil.
func (w *Wrapper) WithPolicy(rp ResolvedPolicy) (*Wrapper, error) {
	if w == nil {
		return nil, nil
	}
	return NewWrapper(rp, w.binaryPath, w.dirs)
}

// ReRoot re-roots the kernel wrapper to cwd: it re-resolves the wrapper's policy
// against cwd (fresh gitdir resolution for the target lane) and rebuilds the
// bwrap invocation from that, keeping the same probed bwrap binary and session
// directories. A delegate in its own worktree thus spawns processes confined to
// THAT worktree, not the parent's. A nil receiver returns nil (no confinement);
// a target the host cannot enforce returns the typed *RefusalError from the
// resolve, which the caller surfaces.
func (w *Wrapper) ReRoot(cwd string) (*Wrapper, error) {
	if w == nil {
		return nil, nil
	}
	rerooted, err := w.policy.ReRoot(cwd)
	if err != nil {
		return nil, err
	}
	return NewWrapper(*rerooted, w.binaryPath, w.dirs)
}
