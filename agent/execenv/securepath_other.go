//go:build !linux && !darwin

package execenv

import (
	"context"
	"errors"
	"os"

	"primeradiant.com/evener/agent/sandbox"
)

// This platform has no supported race-safe file-tool enforcement primitive, so
// every operation below fails closed — READS included. A sandboxFS built here
// would not be a confined file-tool layer, it would be a broken one.
//
// Two resolver rules keep one from being built, and both are load-bearing:
//   - the fail-closed backend floor refuses every sandboxed MODE off Linux/Darwin
//     (chooseBackend), so no enforced policy exists here;
//   - Resolve refuses a write-blocked OFF policy — the one shape that confines the
//     file tools with no backend behind it — wherever FileToolEnforceable is false.
//
// Without the second rule the degraded read-only delegate would resolve here and
// hand back a delegate whose every file operation errors. If a third shape ever
// gains file-tool confinement, it must be refused here too.

const canonicalRecheckRequired = false

// policyNeedsCaseRecheck returns false on unsupported platforms where no
// sandboxFS is ever constructed.
func policyNeedsCaseRecheck(*sandbox.ResolvedPolicy) bool { return false }

func openBeneathRoot(rootFd int, rel string, flags int, mode uint32) (int, error) {
	return -1, errSandboxUnsupported()
}

// errSandboxUnsupportedPlatform is the single failure value every stub returns.
// Returning the sentinel through errSandboxUnsupported, rather than allocating a
// fresh error in each stub, keeps one errors.Is-able value for the platform and
// leaves the always-fails property a runtime fact that staticcheck's SA4023
// analysis cannot use to call the shared callers' error checks unreachable
// (#3731).
var errSandboxUnsupportedPlatform = errors.New("sandbox file-tool enforcement is unsupported on this platform")

func errSandboxUnsupported() error {
	return errSandboxUnsupportedPlatform
}

// The fd-anchored sandboxFS operations live in securepath_fdops_unix.go /
// securepath_browse_fdops_unix.go. These stand-ins mirror openBeneathRoot's
// contract above: unreachable in practice (no sandboxFS is ever built here),
// fail closed if somehow reached.

func (s *sandboxFS) close() { s.closed.Store(true) }

// closeStaleFds has nothing to close where no root fds are cached.
func (s *sandboxFS) closeStaleFds() {}

func (s *sandboxFS) rootFd(root string) (int, error) {
	return -1, errSandboxUnsupported()
}

// fdUnlinked is the no-descriptor stand-in: no sandboxFS is ever built here (see
// the file comment), so there is no root descriptor whose link count to judge.
func fdUnlinked(fd int) bool { return false }

func (s *sandboxFS) readFile(tool, abs string) ([]byte, error) {
	return nil, errSandboxUnsupported()
}

// readFileCtx is the ctx-carrying variant's stand-in; like readFile above, this
// platform never builds a sandboxFS, so it fails closed.
func (s *sandboxFS) readFileCtx(ctx context.Context, tool, abs string) ([]byte, error) {
	return nil, errSandboxUnsupported()
}

func (s *sandboxFS) writeFile(tool, abs string, data []byte, perm os.FileMode) error {
	return errSandboxUnsupported()
}

func (s *sandboxFS) writeOrAppendNodeFile(tool, abs string, data []byte, perm os.FileMode, explicitPerm, appendMode, exclusive bool) error {
	return errSandboxUnsupported()
}

func (s *sandboxFS) remove(tool, abs string) error {
	return errSandboxUnsupported()
}

func (s *sandboxFS) removeRegularFile(tool, abs string) error {
	return errSandboxUnsupported()
}

func (s *sandboxFS) removeEmptyDirectory(tool, abs string) error {
	return errSandboxUnsupported()
}

func (s *sandboxFS) rename(tool, oldAbs, newAbs string) error {
	return errSandboxUnsupported()
}

func (s *sandboxFS) renameWithCreate(string, string, string, bool) error {
	return errSandboxUnsupported()
}
func (s *sandboxFS) unlinkNode(tool, abs string) error       { return errSandboxUnsupported() }
func (s *sandboxFS) rmNode(string, string, bool, bool) error { return errSandboxUnsupported() }
func (s *sandboxFS) mkdirAll(tool, abs string) error         { return errSandboxUnsupported() }
func (s *sandboxFS) mkdirNode(string, string, os.FileMode, bool, bool) error {
	return errSandboxUnsupported()
}
func plainUnlinkNode(abs string) error { return os.Remove(abs) }

func (s *sandboxFS) link(tool, oldAbs, newAbs string) error {
	return errSandboxUnsupported()
}
func (s *sandboxFS) stat(tool, abs string, follow bool) (DirEntry, error) {
	return DirEntry{}, errSandboxUnsupported()
}

func (s *sandboxFS) realpath(tool, abs string) (string, error) {
	return "", errSandboxUnsupported()
}

func (s *sandboxFS) exists(tool, abs string) bool { return false }

func (s *sandboxFS) listDir(tool, abs string, depth int, visibleOnly bool) ([]DirEntry, error) {
	return nil, errSandboxUnsupported()
}

func (s *sandboxFS) listDirBudgeted(ctx context.Context, tool, abs string, depth int, budget *DirListBudget) ([]DirEntry, error) {
	return nil, errSandboxUnsupported()
}

func (s *sandboxFS) glob(ctx context.Context, tool, base, pattern string, includeIgnored bool, budget *GlobBudget) ([]string, int, error) {
	return nil, 0, errSandboxUnsupported()
}

// globCached is the same fail-closed stub as glob: this platform never builds a
// sandboxFS, so the cache its callers thread in is never read. It exists so the
// off-Unix build keeps compiling against the same call sites.
func (s *sandboxFS) globCached(ctx context.Context, tool, base, pattern string, includeIgnored bool, budget *GlobBudget, cache *ignoreMatcherCache) ([]string, int, error) {
	return nil, 0, errSandboxUnsupported()
}

func (s *sandboxFS) grepNative(ctx context.Context, pattern, base, globFilter string, caseInsensitive bool, maxResults int, outputMode string, ctxLines int, skip func(rel string) bool, cache *ignoreMatcherCache, displayRoot ...string) (string, error) {
	return "", errSandboxUnsupported()
}

func (s *sandboxFS) grepNativeStructured(ctx context.Context, pattern, base, globFilter string, caseInsensitive bool, maxResults int, outputMode string, ctxLines int, skip func(rel string) bool, cache *ignoreMatcherCache, displayRoot ...string) (StructuredGrepResult, error) {
	return StructuredGrepResult{}, errSandboxUnsupported()
}

func (s *sandboxFS) grepConfinedNative(ctx context.Context, pattern, base, globFilter string, caseInsensitive bool, maxResults int, outputMode string, ctxLines int, skip func(rel string) bool, cache *ignoreMatcherCache, outputRoot string) (string, error) {
	return "", errSandboxUnsupported()
}

// grantFdRecheckRefuses has no fd-canonical recheck to run here: this platform
// never builds a sandboxFS, so the card decision is unreachable.
func (s *sandboxFS) grantFdRecheckRefuses(string, bool) bool { return false }

func (s *sandboxFS) checkReadableFile(string, string, *os.File) error {
	return errSandboxUnsupported()
}

// MakeEmptyDirBelow needs a no-follow open, which this platform lacks; no
// sandbox runs here to ask for it.
func MakeEmptyDirBelow(base, rel string) (dir string, made bool, err error) {
	return "", false, errors.New("sandboxed directory creation is unsupported on this platform")
}

// CheckWorktreeRemovable and RemoveWorktree serve sandboxed sessions, which this
// platform has none of.
func (e *LocalExecutionEnvironment) CheckWorktreeRemovable(string) error {
	return errSandboxUnsupported()
}

func (e *LocalExecutionEnvironment) RemoveWorktree(string, func(string) error) error {
	return errSandboxUnsupported()
}
