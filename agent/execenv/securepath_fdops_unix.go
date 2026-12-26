//go:build linux || darwin

package execenv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/execsupport/fsatomic"
)

// This file holds sandboxFS's fd-anchored enforcement operations — everything
// that touches raw fds, openat-family syscalls, or errno classification. The
// policy/classification logic they share stays in securepath.go, which builds
// on every platform; securepath_other.go supplies fail-closed stand-ins for
// the operations on platforms without a supported enforcement primitive.

var (
	secureOpenat         = unix.Openat
	secureWrite          = unix.Write
	secureSync           = syncFd
	secureClose          = unix.Close
	secureRenameat       = unix.Renameat
	secureUnlinkat       = unix.Unlinkat
	secureReadDirEntries = readDirEntries
	secureEntryInfo      = fstatatEntryInfo
)

// fstatatEntryInfo resolves a directory entry's size and permission bits BENEATH
// dirFd (fstatat, AT_SYMLINK_NOFOLLOW), never through a path. readDirEntries wraps
// a dup of dirFd as os.NewFile(fd, ""), whose DirEntry.Info() would lstat("/"+name)
// against the host root; resolving beneath the fd keeps the metadata anchored to
// the directory actually being listed.
func fstatatEntryInfo(dirFd int, name string) (int64, os.FileMode, time.Time, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(dirFd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return 0, 0, time.Time{}, err
	}
	// unix.Stat_t has Mtim on both darwin and linux (x/sys defines it for each);
	// Mtim.Unix() returns (sec, nsec), which is time.Unix's argument pair.
	return st.Size, statFileMode(st.Mode), time.Unix(st.Mtim.Unix()), nil
}

// statFileMode converts a stat st_mode to an os.FileMode carrying the permission
// bits and the file type, so FileMode.IsRegular is true only for a regular file.
// It is generic because st_mode is uint16 on darwin and uint32 on linux.
func statFileMode[M uint16 | uint32](st M) os.FileMode {
	raw := uint32(st)
	mode := os.FileMode(raw & 0o777)
	if raw&unix.S_ISUID != 0 {
		mode |= os.ModeSetuid
	}
	if raw&unix.S_ISGID != 0 {
		mode |= os.ModeSetgid
	}
	if raw&unix.S_ISVTX != 0 {
		mode |= os.ModeSticky
	}
	switch raw & unix.S_IFMT {
	case unix.S_IFREG:
	case unix.S_IFDIR:
		mode |= os.ModeDir
	case unix.S_IFLNK:
		mode |= os.ModeSymlink
	case unix.S_IFIFO:
		mode |= os.ModeNamedPipe
	case unix.S_IFSOCK:
		mode |= os.ModeSocket
	case unix.S_IFCHR:
		mode |= os.ModeDevice | os.ModeCharDevice
	case unix.S_IFBLK:
		mode |= os.ModeDevice
	default:
		mode |= os.ModeIrregular
	}
	return mode
}

// close releases every cached root fd. Safe to call more than once.
func (s *sandboxFS) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed.Store(true)
	for k, fd := range s.rootFds {
		_ = unix.Close(fd)
		delete(s.rootFds, k)
	}
	s.closeStaleFdsLocked()
}

// closeStaleFds closes the carve-out root fds dropped from the cache, once no
// operation holds the layer. The count is checked again under s.mu: an
// operation that began after release saw zero may already hold a root fd that
// a later one moved to staleFds, and every fd an operation can still reach was
// handed out under s.mu, which this holds.
func (s *sandboxFS) closeStaleFds() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inUse.Load() == 0 {
		s.closeStaleFdsLocked()
	}
}

func (s *sandboxFS) closeStaleFdsLocked() {
	for _, fd := range s.staleFds {
		_ = unix.Close(fd)
	}
	s.staleFds = nil
}

// mapOpenErr turns a raw open error into a typed denial when it is a
// sandbox-caused refusal (a symlink traversal or a root escape) and otherwise
// returns it verbatim so genuine ENOENT/EACCES surface exactly as today.
func (s *sandboxFS) mapOpenErr(tool, p string, err error) error {
	switch {
	case errors.Is(err, unix.ELOOP), errors.Is(err, sandbox.ErrSymlinkComponent):
		return s.deny(tool, p, denyReasonSymlink)
	case errors.Is(err, unix.EXDEV), errors.Is(err, sandbox.ErrEscapesRoot):
		return s.deny(tool, p, denyReasonEscape)
	default:
		return err
	}
}

// rootFd returns the cached O_DIRECTORY fd for a canonical allowed root, opening
// and caching it on first use. The fd is captured once so a later swap of the
// root directory cannot redirect resolution beneath it.
func (s *sandboxFS) rootFd(root string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	carveOut := slices.Contains(s.policy.UnmaskedRoots, root)
	if fd, ok := s.rootFds[root]; ok {
		// A carve-out can stop holding its pinned place after its fd was
		// cached (moved aside and recreated, or a mask linked into it), so it
		// is judged on every use. This keeps the grant correct as the files
		// around it change; another local process rearranging them is
		// trusted (docs/internals/sandbox-internals.md, "Threat model"), not raced. A stale fd is dropped and the root opened
		// afresh below, which reads a directory recreated in place and refuses
		// (without caching) while a mask still points into it.
		if !carveOut || s.carveOutFdValid(root, fd) {
			return fd, nil
		}
		delete(s.rootFds, root)
		s.staleFds = append(s.staleFds, fd)
	}
	// A carve-out root swapped for a symlink after resolution would otherwise be
	// followed here; it must still resolve to its own place under its mask.
	if carveOut && !s.policy.CarveOutIntact(root) {
		return -1, sandbox.ErrEscapesRoot
	}
	var fd int
	var err error
	if s.apps != nil && root == s.apps.Name() {
		fd, err = openRelativeToFile(s.apps, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC)
	} else {
		fd, err = s.openRecordedRoot(root, carveOut)
	}
	if err != nil {
		return -1, err
	}
	// The directory actually opened is judged too, since the root could be
	// swapped between the check above and the open.
	if carveOut && !s.carveOutFdValid(root, fd) {
		_ = unix.Close(fd)
		return -1, sandbox.ErrEscapesRoot
	}
	s.rootFds[root] = fd
	return fd, nil
}

// openRecordedRoot opens root at the canonical path recorded when the policy
// was built, with no symlink anywhere in it, so a root replaced by a link, or
// a root missing then and later created as one, is refused rather than
// followed. A carve-out follows its spelling and is validated against its
// pinned place by the caller; a policy not built by Resolve records nothing,
// so its roots open as spelled.
func (s *sandboxFS) openRecordedRoot(root string, carveOut bool) (int, error) {
	if canon, ok := s.policy.FileToolRootAt(root); ok && !carveOut {
		return sandbox.OpenNoSymlinks(canon, sandbox.DirOpenFlags, 0)
	}
	return openRootDir(root)
}

// carveOutFdValid reports whether fd, a directory opened for the carve-out
// root, is still the root's own place under its mask with no mask pointing
// into it. The canonical path is required on every platform: without it a swap
// cannot be ruled out.
func (s *sandboxFS) carveOutFdValid(root string, fd int) bool {
	canon, err := canonicalPathForFd(fd)
	return err == nil && canon != "" && s.policy.CarveOutResolvesTo(root, canon)
}

// openRead opens abs for reading per the policy's file-tool read shape, returning
// an fd (caller closes) or a typed denial. A read that lands within a granted root
// is resolved the SAME way writes are — anchored at the cached root fd, walking
// only the in-root relative tail (RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS on Linux; an
// O_NOFOLLOW tail walk on darwin) — so a symlinked ANCESTOR of the root is
// tolerated while a symlink COMPONENT inside the root is still refused. The two
// shapes differ only in what falls outside every granted root:
//   - ReadWorktreeOnly (restricted): an out-of-root target is denied.
//   - ReadAnywhere (read-only/workspace-write): an out-of-root target is opened with
//     RESOLVE_NO_SYMLINKS from "/" (refused if masked), never following any symlink.
func (s *sandboxFS) openRead(tool, abs string, flags int) (int, error) {
	abs = filepath.Clean(abs)
	// A per-invocation grant permits EXACTLY this one leaf at its approved target,
	// opened from "/" with every symlink refused (parent and leaf) — the same
	// anywhere-minus-denylist shape an out-of-root read uses, restricted to the
	// one target. It never anchors on an unvetted parent directory, so a symlink
	// cannot redirect the grant off the approved target; masking still applies to
	// both spellings.
	if s.isGranted(abs) {
		target, err := s.approvedTarget(tool, abs)
		if err != nil {
			return -1, err
		}
		if s.underMasked(abs) {
			return -1, s.deny(tool, abs, denyReasonMasked)
		}
		return s.openAnywhereMinusMasked(tool, target, flags)
	}
	if s.policy.FileTool.Read == sandbox.ReadWorktreeOnly {
		root, rel, ok := containingRoot(s.policy.FileTool.ReadRoots, abs)
		if !ok {
			return -1, s.denyOutsideRoots(tool, abs, denyReasonOutsideRead, false)
		}
		return s.openInRoot(tool, abs, root, rel, flags)
	}

	// ReadAnywhere: anchor an in-root read at its granted root exactly like a write,
	// so a symlinked ancestor of the root does not make an in-root file unreadable.
	// The writable roots come first (the worktree and any extra writable roots).
	// The write-blocked shapes — read-only, and the degraded read-only delegate —
	// have none, so their worktree arrives as a READ root instead; without an anchor
	// every read would take the "/"-anchored no-symlinks path below and a workspace
	// reached through a symlinked ancestor would be entirely unreadable. Anchoring
	// widens nothing: reads are already allowed anywhere minus the denylist, and
	// openInRoot still refuses a symlink component INSIDE the root and re-checks
	// masking against the opened fd.
	if root, rel, ok := containingRoot(s.policy.FileTool.WriteRoots, abs); ok {
		return s.openInRoot(tool, abs, root, rel, flags)
	}
	if root, rel, ok := containingRoot(s.policy.FileTool.ReadRoots, abs); ok {
		return s.openInRoot(tool, abs, root, rel, flags)
	}

	// A target outside every granted root: allowed anywhere minus masked.
	return s.openAnywhereMinusMasked(tool, abs, flags)
}

// openAnywhereMinusMasked opens abs from "/" refusing EVERY symlink
// (RESOLVE_NO_SYMLINKS), so the cleaned textual denylist check is authoritative and
// no symlink anywhere in the path is followed. Shared by the ReadAnywhere
// out-of-root read shape and the per-invocation grant — both must open a path that
// lies outside every anchored root without ever trusting a symlinked component.
func (s *sandboxFS) openAnywhereMinusMasked(tool, abs string, flags int) (int, error) {
	if s.underMasked(abs) {
		return -1, s.deny(tool, abs, denyReasonMasked)
	}
	fd, err := sandbox.OpenNoSymlinks(abs, flags, 0)
	if err != nil {
		return -1, s.mapOpenErr(tool, abs, err)
	}
	if rerr := s.recheckMaskedFd(tool, abs, fd); rerr != nil {
		_ = unix.Close(fd)
		return -1, rerr
	}
	return fd, nil
}

// openInRoot opens rel (a cleaned, "..-free" slash-relative tail) beneath the
// cached fd for a granted root, the shared root-fd-anchored path both read shapes
// and every write use. It refuses a symlink component inside the root while
// tolerating a symlinked ancestor of the root itself, and enforces the masked
// denylist both textually before the open and against the fd's canonical path after.
func (s *sandboxFS) openInRoot(tool, abs, root, rel string, flags int) (int, error) {
	masked := s.underMasked
	if flags&(unix.O_WRONLY|unix.O_RDWR|unix.O_CREAT|unix.O_TRUNC) != 0 {
		masked = s.underMaskedForWrite // the carve-outs are read-only
	}
	if masked(abs) {
		return -1, s.deny(tool, abs, denyReasonMasked)
	}
	rootFd, err := s.rootFd(root)
	if err != nil {
		return -1, s.mapOpenErr(tool, abs, err)
	}
	fd, err := openBeneathRoot(rootFd, rel, flags, 0)
	if err != nil {
		return -1, s.mapOpenErr(tool, abs, err)
	}
	if rerr := s.recheckFdAgainst(tool, abs, fd, masked); rerr != nil {
		_ = unix.Close(fd)
		return -1, rerr
	}
	return fd, nil
}

// recheckMaskedFd re-runs the masked-path denylist against the kernel's canonical
// path for an already-open fd. On a case- or normalization-insensitive filesystem
// the pre-open textual check is not authoritative (the kernel resolved ".SSH" to
// ".ssh"); re-checking the fd's true path — reported with real casing — closes
// that bypass while staying TOCTOU-safe (the fd is pinned to the opened inode).
// Where canonicalization is unavailable it fails closed only on platforms that
// require it (darwin); on Linux the textual pre-check already held.
func (s *sandboxFS) recheckMaskedFd(tool, orig string, fd int) error {
	return s.recheckFdAgainst(tool, orig, fd, s.underMasked)
}

// recheckFdAgainst is recheckMaskedFd with the masking question supplied (the
// write variant for a write).
func (s *sandboxFS) recheckFdAgainst(tool, orig string, fd int, masked func(string) bool) error {
	canon, err := canonicalPathForFd(fd)
	if err != nil || canon == "" {
		if s.canonicalRecheck {
			return s.deny(tool, orig, denyReasonMasked)
		}
		return nil
	}
	if masked(canon) {
		return s.deny(tool, orig, denyReasonMasked)
	}
	return nil
}

func (s *sandboxFS) recheckFdPolicy(tool, orig string, fd int, leaf string, subtree bool) error {
	canon, err := canonicalPathForFd(fd)
	if err != nil || canon == "" {
		if s.canonicalRecheck {
			return s.deny(tool, orig, denyReasonProtected)
		}
		return nil
	}
	if leaf != "" {
		canon = filepath.Join(canon, leaf)
	}
	return s.denyPathPolicy(tool, orig, canon, s.canonicalRecheck, subtree)
}

// grantFdRecheckRefuses reports whether the fd-anchored recheck a grant applies
// after Allow would refuse target. The approval card is gated on it so a
// spelling the textual checks cannot distinguish — another letter case on a
// case-insensitive volume, the macOS data-volume firmlink — never offers a card
// the grant then refuses (#6115). It opens what the grant would open (the
// parent directory for a write, the target itself for a read) with every
// symlink refused, runs the same recheck, and treats an open failure as a
// refusal because the grant could not complete at that target either.
func (s *sandboxFS) grantFdRecheckRefuses(target string, write bool) bool {
	if write {
		parentFd, err := sandbox.OpenNoSymlinks(filepath.Dir(target), unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if err != nil {
			return true
		}
		defer func() { _ = unix.Close(parentFd) }()
		return s.recheckFdPolicy("write_file", target, parentFd, filepath.Base(target), false) != nil
	}
	fd, err := sandbox.OpenNoSymlinks(target, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return true
	}
	defer func() { _ = unix.Close(fd) }()
	return s.recheckMaskedFd("read_file", target, fd) != nil
}

// openWriteParent resolves the parent directory of abs beneath a writable root,
// returning that directory fd (caller closes) and the leaf name. Writes never
// happen "anywhere": WriteRoots is always the confining set (empty ⇒ read-only
// mode ⇒ all writes denied). When create is true, missing intermediate
// directories are created beneath the root fd (each component openat'd with
// O_NOFOLLOW so a symlinked component is refused, never followed).
func (s *sandboxFS) openWriteParent(tool, abs string, create bool) (int, string, error) {
	return s.openWriteParentPolicy(tool, abs, create, false)
}

func (s *sandboxFS) openWriteParentPolicy(tool, abs string, create, subtree bool) (int, string, error) {
	abs = filepath.Clean(abs)
	// A per-invocation grant permits EXACTLY this one leaf at its approved target,
	// even in read-only mode (empty WriteRoots): the target's parent is opened from
	// "/" with every symlink refused, so a symlink cannot redirect the write off
	// the approved target, and no out-of-policy intermediate directory is created.
	// Masking, git-protection, and the leaf's symlink refusal still apply.
	if s.isGranted(abs) {
		parentFd, leaf, err := s.grantedWriteParent(tool, abs)
		if err != nil {
			return -1, "", err
		}
		if subtree {
			if err := s.denyPathPolicy(tool, abs, abs, s.canonicalRecheck, true); err != nil {
				_ = unix.Close(parentFd)
				return -1, "", err
			}
			if err := s.recheckFdPolicy(tool, abs, parentFd, leaf, true); err != nil {
				_ = unix.Close(parentFd)
				return -1, "", err
			}
		}
		return parentFd, leaf, nil
	}
	if len(s.policy.FileTool.WriteRoots) == 0 {
		return -1, "", s.denyOutsideRoots(tool, abs, denyReasonWriteDenied, true)
	}
	root, rel, ok := containingRoot(s.policy.FileTool.WriteRoots, abs)
	if !ok {
		return -1, "", s.denyOutsideRoots(tool, abs, denyReasonOutsideWrite, true)
	}
	if err := s.denyPathPolicy(tool, abs, abs, s.canonicalRecheck, subtree); err != nil {
		return -1, "", err
	}
	if joined := filepath.Join(root, filepath.FromSlash(rel)); joined != abs {
		if err := s.denyPathPolicy(tool, abs, joined, s.canonicalRecheck, subtree); err != nil {
			return -1, "", err
		}
	}
	dir, leaf := splitLeaf(rel)
	if leaf == "" {
		return -1, "", s.deny(tool, abs, denyReasonRootTarget)
	}
	rootFd, err := s.rootFd(root)
	if err != nil {
		return -1, "", s.mapOpenErr(tool, abs, err)
	}
	if create {
		if err := s.ensureDirsBeneath(tool, abs, rootFd, dir, 0o755, false, false); err != nil {
			return -1, "", s.mapOpenErr(tool, abs, err)
		}
	}
	parentFd, err := openBeneathRoot(rootFd, dirOrDot(dir), unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return -1, "", s.mapOpenErr(tool, abs, err)
	}
	if rerr := s.recheckFdPolicy(tool, abs, parentFd, leaf, subtree); rerr != nil {
		_ = unix.Close(parentFd)
		return -1, "", rerr
	}
	return parentFd, leaf, nil
}

// grantedWriteParent opens the parent directory of the single granted leaf's
// approved target WITHOUT following any symlink: sandbox.OpenNoSymlinks refuses every
// symlink in that parent path (a symlinked component → ELOOP → typed denial), so
// the grant can never redirect the write off the approved target. It does NOT
// create missing intermediate directories — an out-of-policy path's parents are
// not the grant's to create — and still enforces masking and git-protection on
// both the requested spelling and the target (the grant widens containment
// only). The leaf's own symlink refusal is enforced by writeFile's
// AT_SYMLINK_NOFOLLOW Fstatat, exactly as for an in-root write.
func (s *sandboxFS) grantedWriteParent(tool, abs string) (int, string, error) {
	target, err := s.approvedTarget(tool, abs)
	if err != nil {
		return -1, "", err
	}
	if s.underMaskedForWrite(abs) || s.underMaskedForWrite(target) {
		return -1, "", s.deny(tool, abs, denyReasonMasked)
	}
	if s.underProtected(abs) || s.underProtected(target) {
		return -1, "", s.deny(tool, abs, denyReasonProtected)
	}
	leaf := filepath.Base(target)
	if leaf == "" || leaf == "." || leaf == string(filepath.Separator) {
		return -1, "", s.deny(tool, abs, denyReasonRootTarget)
	}
	parentFd, err := sandbox.OpenNoSymlinks(filepath.Dir(target), unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return -1, "", s.mapOpenErr(tool, abs, err)
	}
	if rerr := s.recheckFdPolicy(tool, abs, parentFd, leaf, false); rerr != nil {
		_ = unix.Close(parentFd)
		return -1, "", rerr
	}
	return parentFd, leaf, nil
}

// admitReadFD is the sandboxed arm's entry to admitOpenedFD, the single
// admission constructor (open_regular_unix.go). It is a variable so a test can
// swap the admission seam; production wires it straight to the core, so both
// arms classify the opened descriptor identically.
var admitReadFD = func(fd int, name string, allowDir, streamed bool) (*os.File, error) {
	return admitOpenedFD(fd, name, admitOptions{allowDir: allowDir}, streamed)
}

// readFile reads the whole file at abs through a race-safe fd, admitted by
// admitReadFD: a FIFO would otherwise block at open and a never-ending special
// file would allocate without bound. The read is capped at
// MaxWholeFileReadBytes, so an oversized or hostile regular file — procfs
// specials stat regular at terabyte sizes — fails fast instead of loading
// (issue #4556). A regular the admission routes as a stream can block in
// read(2) although it stats regular, so that read is also bounded in time by
// grepReadStallTimeout and cancellation-observable (see readFileCtx). This
// context-less entry is the Background default for callers without one.
func (s *sandboxFS) readFile(tool, abs string) ([]byte, error) {
	return s.readFileCtx(context.Background(), tool, abs)
}

// readFileCtx is readFile with the caller's context threaded to the read, so a
// cancelled tool call ends the read instead of parking it on a stream. The
// read itself goes through readBounded, the single bounded-read constructor
// that arms the byte cap, the stall deadline, and the ctx watcher together.
func (s *sandboxFS) readFileCtx(ctx context.Context, tool, abs string) ([]byte, error) {
	f, size, err := s.openAdmittedReadCtx(ctx, tool, abs)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	// Refuse at the stat size before reading a byte, matching the off arm's
	// fstat refusal; readBounded still bounds the read for a file that grows
	// past the cap after this check.
	if size > MaxWholeFileReadBytes {
		return nil, &ReadLimitError{Limit: MaxWholeFileReadBytes}
	}
	data, over, rerr := readBounded(ctx, f, f, MaxWholeFileReadBytes)
	if rerr != nil {
		if errors.Is(rerr, errGrepStreamStalled) {
			return nil, fmt.Errorf("read %q: %w", abs, errGrepStreamStalled)
		}
		return nil, rerr
	}
	// A whole-file read REFUSES past the cap, unlike a windowed grep scan that
	// truncates-and-discloses: an input whose stat size lies (a procfs special,
	// a stream) must fail with the same typed refusal the off arm returns, not
	// hand back the first cap+1 bytes as if they were the file (#4556).
	if over {
		return nil, &ReadLimitError{Limit: MaxWholeFileReadBytes}
	}
	return data, nil
}

// openAdmittedReadCtx opens abs beneath the sandbox roots, admits the returned
// descriptor, and reports the size it stats at. Every sandboxed read_file entry
// shares it — the whole-file read and the offset/limit window — so a change to
// the open, admission or stat sequence reaches both and cannot land in one copy
// only. The caller owns the returned handle and must close it.
func (s *sandboxFS) openAdmittedReadCtx(ctx context.Context, tool, abs string) (*os.File, int64, error) {
	// A cancelled call answers before touching the filesystem, mirroring the
	// off arm's pre-open fence.
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	fd, err := s.openRead(tool, abs, unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return nil, 0, err
	}
	f, err := admitReadFD(fd, abs, false, isPseudoFsPath(abs))
	if err != nil {
		return nil, 0, fmt.Errorf("read %q: %w", abs, err)
	}
	info, serr := f.Stat()
	if serr != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("read %q: %w", abs, serr)
	}
	return f, info.Size(), nil
}

// writeFile atomically writes data to abs: it resolves the parent beneath a
// writable root, creates a temp file in that directory fd, writes it, and
// renameat's it onto the leaf beneath the SAME directory fd. The rename target is
// never re-resolved by path, so a concurrent swap of the parent cannot land the
// write outside a writable root.
func (s *sandboxFS) writeFile(tool, abs string, data []byte, perm os.FileMode) error {
	parentFd, leaf, err := s.openWriteParent(tool, abs, true)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(parentFd) }()
	var st unix.Stat_t
	if serr := unix.Fstatat(parentFd, leaf, &st, unix.AT_SYMLINK_NOFOLLOW); serr == nil {
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFLNK:
			// The leaf is a symlink. Refuse rather than replace it: the off path
			// (O_TRUNC) would follow it and write to its (possibly out-of-tree)
			// target, and silently clobbering it with a fresh in-tree file would be
			// a surprising, ambiguous result. A symlink leaf is a denial.
			return s.deny(tool, abs, denyReasonSymlink)
		case unix.S_IFREG:
			// Preserve an existing regular file's mode: the off path rewrites in
			// place (O_TRUNC keeps the mode), but the atomic temp+rename creates a
			// fresh inode, so without this an edit would silently strip a script's
			// executable bit or loosen a restrictive mode. A fresh file keeps the
			// caller's perm.
			perm = os.FileMode(st.Mode & 0o777)
		}
	}
	return atomicWriteAt(parentFd, leaf, data, perm)
}

func createModeFor(perm os.FileMode, explicitPerm bool, def uint32) uint32 {
	if explicitPerm {
		return uint32(perm.Perm())
	}
	return def
}

func checkWriteFileType[M uint16 | uint32](mode M, denySymlink func() error) error {
	switch uint32(mode) & unix.S_IFMT {
	case unix.S_IFLNK:
		if denySymlink != nil {
			return denySymlink()
		}
		return syscall.EINVAL
	case unix.S_IFDIR:
		return syscall.EISDIR
	case unix.S_IFREG:
		return nil
	default:
		return syscall.EINVAL
	}
}

// openAndWriteRegular handles atomic O_CREAT|O_EXCL create-or-reopen beneath
// dirFd with O_NOFOLLOW|O_NONBLOCK, FIFO/dir/symlink/hard-link/canonical-fd
// checks, race-free chmod/truncate, clearing O_NONBLOCK, and writing data.
func (s *sandboxFS) openAndWriteRegular(tool, abs string, dirFd int, leaf string, data []byte, perm os.FileMode, explicitPerm, appendMode, exclusive bool) error {
	flags := unix.O_WRONLY | unix.O_CLOEXEC | unix.O_NONBLOCK | unix.O_NOFOLLOW
	if appendMode {
		flags |= unix.O_APPEND
	}
	created := false
	fd, err := secureOpenat(dirFd, leaf, flags|unix.O_CREAT|unix.O_EXCL, createModeFor(perm, explicitPerm, 0o666))
	if err == nil {
		created = true
	} else if errors.Is(err, unix.EEXIST) {
		if exclusive {
			return os.ErrExist
		}
		if _, _, eerr := s.checkExistingWriteLeaf(tool, abs, dirFd, leaf); eerr != nil {
			return eerr
		}
		if fd, err = secureOpenat(dirFd, leaf, flags, 0); err != nil {
			if errors.Is(err, unix.ENXIO) {
				return syscall.EINVAL
			}
		}
	}
	if err != nil {
		return s.mapOpenErr(tool, abs, err)
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if err := checkWriteFileType(st.Mode, nil); err != nil {
		return err
	}
	if appendMode && st.Nlink > 1 {
		return s.deny(tool, abs, denyReasonSymlink)
	}
	if err := s.recheckFdPolicy(tool, abs, fd, "", false); err != nil {
		return err
	}
	if created && explicitPerm {
		if err := unix.Fchmod(fd, uint32(perm.Perm())); err != nil {
			return err
		}
	} else if !created && !appendMode {
		if err := unix.Ftruncate(fd, 0); err != nil {
			return err
		}
	}
	if fl, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0); err != nil {
		return err
	} else if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFL, fl&^unix.O_NONBLOCK); err != nil {
		return err
	}
	return writeAllFd(fd, data)
}

func plainUnlinkNode(abs string) error { return unix.Unlink(abs) }

func (s *sandboxFS) checkExistingWriteLeaf(tool, abs string, parentFd int, leaf string) (os.FileMode, bool, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(parentFd, leaf, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, err
	}
	if err := checkWriteFileType(st.Mode, func() error { return s.deny(tool, abs, denyReasonSymlink) }); err != nil {
		return 0, false, err
	}
	return os.FileMode(st.Mode & 0o777), true, nil
}

func (s *sandboxFS) writeOrAppendNodeFile(tool, abs string, data []byte, perm os.FileMode, explicitPerm, appendMode, exclusive bool) error {
	parentFd, leaf, err := s.openWriteParent(tool, abs, false)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(parentFd) }()
	if !appendMode && !exclusive {
		if existingPerm, exists, serr := s.checkExistingWriteLeaf(tool, abs, parentFd, leaf); serr != nil {
			return serr
		} else if exists {
			perm, explicitPerm = existingPerm, true
		}
		return atomicWriteAtMode(parentFd, leaf, data, perm, explicitPerm)
	}
	return s.openAndWriteRegular(tool, abs, parentFd, leaf, data, perm, explicitPerm, appendMode, exclusive)
}

// remove deletes abs if it is beneath a writable root. A path outside the
// writable set (or under a masked/protected surface) is a typed denial; an
// in-root unlink that fails because the target is absent is not an error
// (matching apply_patch's best-effort delete). Every other unlink failure —
// permission, a read-only filesystem, a nonempty directory — is returned, so a
// delete that did not happen is never reported as success (issue #2376).
func (s *sandboxFS) remove(tool, abs string) error {
	return s.removeWithPolicy(tool, abs, false)
}

// removeRegularFile admits only a regular leaf through the authorized parent fd.
// A replacement non-directory entry can still be unlinked after admission, but
// cannot redirect traversal. A replacement directory is never removed.
func (s *sandboxFS) removeRegularFile(tool, abs string) error {
	return s.removeWithPolicy(tool, abs, true)
}

// openRemoveParent opens abs's authorized parent for a removal. gone reports
// that the parent is simply absent, so the target is already gone: best-effort
// delete, matching off-mode RemovePath (which swallows a missing target), makes
// a missing-parent ENOENT/ENOTDIR a no-op success rather than a failed
// apply_patch. Genuine policy denials (outside a writable root, masked,
// git-protected, a refused symlink component) still propagate.
func (s *sandboxFS) openRemoveParent(tool, abs string) (parentFd int, leaf string, gone bool, err error) {
	parentFd, leaf, err = s.openWriteParent(tool, abs, false)
	if err != nil {
		var denied *sandbox.DeniedError
		if !errors.As(err, &denied) && isAbsentRemove(err) {
			return -1, "", true, nil
		}
		return -1, "", false, err
	}
	return parentFd, leaf, false, nil
}

func (s *sandboxFS) removeWithPolicy(tool, abs string, regularOnly bool) error {
	parentFd, leaf, gone, err := s.openRemoveParent(tool, abs)
	if err != nil || gone {
		return err
	}
	defer func() { _ = unix.Close(parentFd) }()
	if regularOnly {
		var st unix.Stat_t
		if err := unix.Fstatat(parentFd, leaf, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if isAbsentRemove(err) {
				return nil
			}
			return fmt.Errorf("remove %s: %w", abs, err)
		}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFLNK:
			return s.deny(tool, abs, denyReasonSymlink)
		case unix.S_IFREG:
			// Admission needs metadata only, never read permission or body I/O.
		default:
			return fmt.Errorf("remove %s: %w", abs, errNotRegularFile)
		}
	}
	uerr := secureUnlinkat(parentFd, leaf, 0)
	if uerr == nil {
		return nil
	}
	// The target vanished between opening its parent and unlinking it: already
	// gone, so a best-effort delete stays a no-op success.
	if isAbsentRemove(uerr) {
		return nil
	}
	if regularOnly {
		return fmt.Errorf("remove %s: %w", abs, uerr)
	}
	// The leaf is not a plain file — try removing it as a directory. Linux and
	// Darwin differ on unlink(dir)'s errno (EISDIR vs EPERM), so the fallback
	// cannot key on EISDIR alone; instead mirror os.Remove: attempt the directory
	// removal unconditionally, and when both fail report the rmdir error unless it
	// is ENOTDIR (rmdir(file) is ENOTDIR on both), in which case the unlink error
	// is the real one.
	derr := secureUnlinkat(parentFd, leaf, unix.AT_REMOVEDIR)
	if derr == nil {
		return nil
	}
	if !errors.Is(derr, unix.ENOTDIR) {
		uerr = derr
	}
	// A target that raced away between the two calls is still already gone.
	if isAbsentRemove(uerr) {
		return nil
	}
	return fmt.Errorf("remove %s: %w", abs, uerr)
}

// removeEmptyDirectory removes abs, an empty directory, through its
// authorized parent fd. rmdir itself refuses a nonempty directory and a
// non-directory leaf, a symlink included, so nothing else is ever removed.
func (s *sandboxFS) removeEmptyDirectory(tool, abs string) error {
	parentFd, leaf, gone, err := s.openRemoveParent(tool, abs)
	if err != nil || gone {
		return err
	}
	defer func() { _ = unix.Close(parentFd) }()
	// Only ENOENT is a vanished leaf here: rmdir of a symlink or file is
	// ENOTDIR, which must stop the caller's climb rather than read as gone.
	if err := secureUnlinkat(parentFd, leaf, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove directory %s: %w", abs, err)
	}
	return nil
}

// rename moves oldAbs to newAbs. Both endpoints must resolve beneath a writable
// root; the destination's parents are created beneath its root fd. The rename is
// a single renameat between the two checked directory fds.
func (s *sandboxFS) rename(tool, oldAbs, newAbs string) error {
	return s.renameWithCreate(tool, oldAbs, newAbs, true)
}

func (s *sandboxFS) renameWithCreate(tool, oldAbs, newAbs string, createDstParent bool) error {
	return s.betweenWriteParentsWithCreate(tool, oldAbs, newAbs, createDstParent, unix.Renameat)
}

func (s *sandboxFS) unlinkNode(tool, abs string) error {
	parentFd, leaf, err := s.openWriteParent(tool, abs, false)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(parentFd) }()
	return secureUnlinkat(parentFd, leaf, 0)
}

func (s *sandboxFS) rmNode(tool, abs string, recursive, force bool) error {
	abs = filepath.Clean(abs)
	ignoreAbsent := func(err error) error {
		var denied *sandbox.DeniedError
		if err != nil && force && !errors.As(err, &denied) && isAbsentRemove(err) {
			return nil
		}
		return err
	}
	parentFd, leaf, err := s.openWriteParentPolicy(tool, abs, false, true)
	if err != nil {
		return ignoreAbsent(err)
	}
	defer func() { _ = unix.Close(parentFd) }()
	var st unix.Stat_t
	if serr := unix.Fstatat(parentFd, leaf, &st, unix.AT_SYMLINK_NOFOLLOW); serr != nil {
		return ignoreAbsent(serr)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return ignoreAbsent(secureUnlinkat(parentFd, leaf, 0))
	}
	if !recursive {
		return syscall.EISDIR
	}
	dirFd, oerr := secureOpenat(parentFd, leaf, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if oerr != nil {
		return ignoreAbsent(s.mapOpenErr(tool, abs, oerr))
	}
	defer func() { _ = unix.Close(dirFd) }()
	if err := s.recheckFdPolicy(tool, abs, dirFd, "", true); err != nil {
		return err
	}
	if err := s.walkRemoveTreeFd(tool, abs, dirFd, false); err != nil {
		return err
	}
	return ignoreAbsent(secureUnlinkat(parentFd, leaf, unix.AT_REMOVEDIR))
}

// walkRemoveTreeFd deletes everything in dirFd, following no link. The entries
// named in last go after the others, in that order. With readOnlyToo, a directory
// that denies its owner the deletion is no obstacle.
func (s *sandboxFS) walkRemoveTreeFd(tool, orig string, dirFd int, readOnlyToo bool, last ...string) error {
	if readOnlyToo {
		grantOwnerAccess(dirFd)
	}
	ents, err := readDirEntries(dirFd)
	if err != nil {
		return err
	}
	slices.SortStableFunc(ents, func(a, b os.DirEntry) int {
		return slices.Index(last, a.Name()) - slices.Index(last, b.Name())
	})
	for _, ent := range ents {
		name := ent.Name()
		var st unix.Stat_t
		if serr := unix.Fstatat(dirFd, name, &st, unix.AT_SYMLINK_NOFOLLOW); serr != nil {
			if isAbsentRemove(serr) {
				continue
			}
			return serr
		}
		unlinkFlag := 0
		if st.Mode&unix.S_IFMT == unix.S_IFDIR {
			childFd, oerr := secureOpenat(dirFd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if oerr != nil {
				if isAbsentRemove(oerr) {
					continue
				}
				return s.mapOpenErr(tool, orig, oerr)
			}
			rerr := s.walkRemoveTreeFd(tool, orig, childFd, readOnlyToo)
			_ = unix.Close(childFd)
			if rerr != nil {
				return rerr
			}
			unlinkFlag = unix.AT_REMOVEDIR
		}
		if uerr := secureUnlinkat(dirFd, name, unlinkFlag); uerr != nil && !isAbsentRemove(uerr) {
			return uerr
		}
	}
	return nil
}

// grantOwnerAccess lets the owner of the open directory dirFd change what is in it.
// On somebody else's directory it does nothing, and what needed the access fails.
func grantOwnerAccess(dirFd int) {
	var st unix.Stat_t
	if unix.Fstat(dirFd, &st) == nil && st.Mode&unix.S_IRWXU != unix.S_IRWXU {
		_ = unix.Fchmod(dirFd, uint32(statFileMode(st.Mode).Perm())|unix.S_IRWXU)
	}
}

// link gives the file at oldAbs the second name newAbs, with the same
// checks as rename. Unlike rename, it never replaces newAbs: an existing
// newAbs fails with EEXIST, which matches fs.ErrExist.
func (s *sandboxFS) link(tool, oldAbs, newAbs string) error {
	return s.betweenWriteParents(tool, oldAbs, newAbs, func(oldParent int, oldLeaf string, newParent int, newLeaf string) error {
		return unix.Linkat(oldParent, oldLeaf, newParent, newLeaf, 0)
	})
}

// betweenWriteParents runs op on the checked parent fds and leaves of oldAbs
// and newAbs, creating newAbs's parents beneath its root fd.
func (s *sandboxFS) betweenWriteParents(tool, oldAbs, newAbs string, op func(oldParent int, oldLeaf string, newParent int, newLeaf string) error) error {
	return s.betweenWriteParentsWithCreate(tool, oldAbs, newAbs, true, op)
}

func (s *sandboxFS) betweenWriteParentsWithCreate(tool, oldAbs, newAbs string, createDstParent bool, op func(oldParent int, oldLeaf string, newParent int, newLeaf string) error) error {
	oldParent, oldLeaf, err := s.openWriteParentPolicy(tool, oldAbs, false, true)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(oldParent) }()
	newParent, newLeaf, err := s.openWriteParentPolicy(tool, newAbs, createDstParent, true)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(newParent) }()
	return op(oldParent, oldLeaf, newParent, newLeaf)
}

func (s *sandboxFS) mkdirAll(tool, abs string) error {
	return s.mkdirNode(tool, abs, 0o755, false, true)
}

func (s *sandboxFS) mkdirNode(tool, abs string, perm os.FileMode, explicitPerm, recursive bool) error {
	abs = filepath.Clean(abs)
	if !recursive {
		parentFd, leaf, err := s.openWriteParent(tool, abs, false)
		if err != nil {
			return err
		}
		defer func() { _ = unix.Close(parentFd) }()
		if err := unix.Mkdirat(parentFd, leaf, createModeFor(perm, explicitPerm, 0o777)); err != nil {
			return err
		}
		if explicitPerm && perm.Perm()&0o400 != 0 {
			if fd, oerr := unix.Openat(parentFd, leaf, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0); oerr == nil {
				_ = unix.Fchmod(fd, uint32(perm.Perm()))
				_ = unix.Close(fd)
			}
		}
		return nil
	}
	if len(s.policy.FileTool.WriteRoots) == 0 {
		return s.deny(tool, abs, denyReasonWriteDenied)
	}
	root, rel, ok := containingRoot(s.policy.FileTool.WriteRoots, abs)
	if !ok {
		return s.deny(tool, abs, denyReasonOutsideWrite)
	}
	if err := s.denyPathPolicy(tool, abs, abs, s.canonicalRecheck, false); err != nil {
		return err
	}
	if joined := filepath.Join(root, filepath.FromSlash(rel)); joined != abs {
		if err := s.denyPathPolicy(tool, abs, joined, s.canonicalRecheck, false); err != nil {
			return err
		}
	}
	rootFd, err := s.rootFd(root)
	if err != nil {
		return s.mapOpenErr(tool, abs, err)
	}
	if err := s.ensureDirsBeneath(tool, abs, rootFd, rel, perm, explicitPerm, true); err != nil {
		return s.mapOpenErr(tool, abs, err)
	}
	return nil
}

// exists reports whether abs names an existing, sandbox-reachable file or
// directory. A masked/out-of-policy path, a symlinked leaf (refused), or a
// genuinely absent entry all report false — without leaking which.
func (s *sandboxFS) exists(tool, abs string) bool {
	abs = filepath.Clean(abs)
	if s.underMasked(abs) {
		return false
	}
	// A granted root's parent may be outside policy, so judge the root by
	// opening it; a root not created yet does not exist.
	if s.isGrantedRoot(abs) {
		_, err := s.rootFd(abs)
		return err == nil
	}
	// Resolve the parent for reading, then Fstatat the leaf without following a
	// final symlink. A symlinked leaf reports false (sandbox refuses symlinks).
	parent := filepath.Dir(abs)
	leaf := filepath.Base(abs)
	fd, err := s.openRead(tool, parent, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return false
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstatat(fd, leaf, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return false
	}
	_, rerr := s.recheckMaskedLeaf(tool, abs, fd, leaf)
	return rerr == nil
}

// stat reports the entry at abs without following the final symlink, using
// the same fd-anchored parent admission exists() performs. follow is honored
// by refusing a symlink leaf exactly like the sandbox read surface, so a
// following stat on a symlink answers the denial while lstat reports the
// link itself.
func (s *sandboxFS) stat(tool, abs string, follow bool) (DirEntry, error) {
	abs = filepath.Clean(abs)
	if s.underMasked(abs) {
		return DirEntry{}, s.deny(tool, abs, denyReasonMasked)
	}
	// A granted root's parent lies outside the policy (statSync(".") on the
	// workspace root), so the root itself is judged by opening it directly
	// and fstat-ing the fd — the same shape exists() uses.
	if s.isGrantedRoot(abs) || abs == "/" {
		return s.statOpenedFd(tool, abs)
	}
	leaf, size, mode, modTime, _, err := s.statNonRootLeaf(tool, abs)
	if err != nil {
		return DirEntry{}, err
	}
	if follow && mode&os.ModeSymlink != 0 {
		return DirEntry{}, s.deny(tool, abs, denyReasonSymlink)
	}
	return dirEntryFromStat(leaf, size, mode, modTime), nil
}

// statOpenedFd stats abs by opening it directly and fstat-ing the fd, for
// targets whose parent is not resolvable under the policy (granted roots).
func (s *sandboxFS) statOpenedFd(tool, abs string) (DirEntry, error) {
	fd, err := s.openRead(tool, abs, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return DirEntry{}, err
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if ferr := unix.Fstat(fd, &st); ferr != nil {
		return DirEntry{}, ferr
	}
	return dirEntryFromStat(filepath.Base(abs), st.Size, statFileMode(st.Mode), time.Unix(st.Mtim.Unix())), nil
}

// statNonRootLeaf resolves a non-root target's parent directory under read
// admission, reads the leaf's metadata beneath the parent fd, and runs the
// masked-leaf canonical recheck. Shared by stat and realpath.
func (s *sandboxFS) statNonRootLeaf(tool, abs string) (leaf string, size int64, mode os.FileMode, modTime time.Time, canonLeaf string, err error) {
	parent := filepath.Dir(abs)
	leaf = filepath.Base(abs)
	parentFd, err := s.openRead(tool, parent, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return "", 0, 0, time.Time{}, "", err
	}
	defer func() { _ = unix.Close(parentFd) }()
	size, mode, modTime, err = secureEntryInfo(parentFd, leaf)
	if err != nil {
		return "", 0, 0, time.Time{}, "", err
	}
	canonLeaf, err = s.recheckMaskedLeaf(tool, abs, parentFd, leaf)
	if err != nil {
		return "", 0, 0, time.Time{}, "", err
	}
	return leaf, size, mode, modTime, canonLeaf, nil
}

// recheckMaskedLeaf re-runs the masked denylist against the leaf itself,
// through an fd: on a case- or normalization-insensitive filesystem the
// pre-open textual check judged the REQUESTED spelling, which can differ from
// the stored spelling enough to miss a mask (s.canonicalRecheck), and on
// any Unix platform a workspace reached through a symlinked ancestor has a
// canonical parent path that differs from the requested spelling. Checking the
// admitted parent fd's canonical path joined with leaf closes symlinked-ancestor
// masks with no extra leaf open; platforms that require leaf canonicalization
// also open the leaf non-blocking + no-follow and return its kernel-canonical
// path so realpath reuses it without a second openat or canonicalPathForFd.
func (s *sandboxFS) recheckMaskedLeaf(tool, abs string, parentFd int, leaf string) (string, error) {
	canonJoined := ""
	if canonParent, err := canonicalPathForFd(parentFd); err == nil && canonParent != "" {
		canonJoined = filepath.Join(canonParent, leaf)
		if s.underMasked(canonJoined) {
			return "", s.deny(tool, abs, denyReasonMasked)
		}
	}
	if !s.canonicalRecheck {
		return canonJoined, nil
	}
	leafFd, err := secureOpenat(parentFd, leaf, unix.O_RDONLY|unix.O_NONBLOCK|secureStatLeafFlags, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = unix.Close(leafFd) }()
	canonLeaf, err := canonicalPathForFd(leafFd)
	if err != nil || canonLeaf == "" {
		return "", s.deny(tool, abs, denyReasonMasked)
	}
	if s.underMasked(canonLeaf) {
		return "", s.deny(tool, abs, denyReasonMasked)
	}
	return canonLeaf, nil
}

// realpath resolves abs to its canonical path under read admission, refusing
// masked, missing, out-of-root, and symlink targets just like stat(follow=true).
func (s *sandboxFS) realpath(tool, abs string) (string, error) {
	abs = filepath.Clean(abs)
	if s.underMasked(abs) {
		return "", s.deny(tool, abs, denyReasonMasked)
	}
	if s.isGrantedRoot(abs) || abs == "/" {
		fd, err := s.openRead(tool, abs, unix.O_RDONLY|unix.O_DIRECTORY)
		if err != nil {
			return "", err
		}
		defer func() { _ = unix.Close(fd) }()
		if canon, err := canonicalPathForFd(fd); err == nil && canon != "" {
			return canon, nil
		}
		return resolveDanglingSymlinks(abs), nil
	}
	_, _, mode, _, canonLeaf, err := s.statNonRootLeaf(tool, abs)
	if err != nil {
		return "", err
	}
	if mode&os.ModeSymlink != 0 {
		return "", s.deny(tool, abs, denyReasonSymlink)
	}
	if canonLeaf != "" {
		return canonLeaf, nil
	}
	return resolveDanglingSymlinks(abs), nil
}

// listDir returns the entries beneath abs, recursing up to depth levels, using
// only fd-anchored operations: the top directory is resolved beneath the correct
// root, and each subdirectory is re-opened beneath its parent's fd with
// O_NOFOLLOW — never re-resolved from the root by a joined path. Masked entries
// are skipped so a denylisted subtree is never enumerated.
func (s *sandboxFS) listDir(tool, abs string, depth int, visibleOnly bool) ([]DirEntry, error) {
	abs = filepath.Clean(abs)
	if s.underMasked(abs) {
		return nil, s.deny(tool, abs, denyReasonMasked)
	}
	fd, baseAbs, err := s.openReadBaseFd(tool, abs)
	if err != nil {
		return nil, err
	}
	var out []DirEntry
	if err := s.walkDirFd(fd, "", baseAbs, depth, visibleOnly, &out); err != nil { // walkDirFd closes fd
		return nil, err
	}
	return out, nil
}

// listDirBudgeted is listDir with a context and a budget (#2375): the same
// fd-anchored walk, policy checks and refusal surface, but each listing is
// read in charged chunks and the walk stops once the page need is met.
func (s *sandboxFS) listDirBudgeted(ctx context.Context, tool, abs string, depth int, budget *DirListBudget) ([]DirEntry, error) {
	// The root open below resolves the requested path component by component
	// and is this arm's one filesystem touch before the walk's own checks — a
	// resolution over an unavailable mount is exactly the unbounded wait the
	// budget exists to prevent — so an already-cancelled call answers before
	// it, mirroring the off-sandbox arm's pre-open fence.
	if cerr := ctx.Err(); cerr != nil {
		return nil, cerr
	}
	abs = filepath.Clean(abs)
	if s.underMasked(abs) {
		return nil, s.deny(tool, abs, denyReasonMasked)
	}
	fd, baseAbs, err := s.openReadBaseFd(tool, abs)
	if err != nil {
		// The resolver's raw errno does not say which path was wrong, and the
		// legacy walk returns it just as bare — but this walk is the one the
		// tool calls, so an ordinary filesystem error names the requested
		// path the way the off-sandbox arm's errors do, with the underlying
		// error preserved. A typed sandbox denial never wraps: its own
		// message is the disclosure contract — the requested path reduced to
		// a basename, or omitted entirely for a sensitive denial — and an
		// fs.PathError shell would print the FULL requested path around
		// whatever the denial chose to disclose, defeating the redaction
		// exactly where the masking policy needs it.
		if _, ok := errors.AsType[*sandbox.DeniedError](err); ok {
			return nil, err
		}
		return nil, &fs.PathError{Op: "open", Path: abs, Err: err}
	}
	var out []DirEntry
	if err := s.walkDirFdBudgeted(ctx, fd, "", baseAbs, depth, false, &out, budget); err != nil { // walkDirFdBudgeted closes fd
		return nil, err
	}
	return out, nil
}

// walkDirFd reads the entries of the directory referenced by dirFd (which it
// closes), appends them to out, and recurses into real subdirectories beneath
// dirFd. relPrefix is the path prefix reported to the caller; baseAbs is the real
// absolute path of dirFd, used only to skip masked entries. visibleOnly skips
// dot entries, so a dot directory is never opened.
func (s *sandboxFS) walkDirFd(dirFd int, relPrefix, baseAbs string, depth int, visibleOnly bool, out *[]DirEntry) error {
	return s.walkDirFdBudgeted(context.Background(), dirFd, relPrefix, baseAbs, depth, visibleOnly, out, nil)
}

// walkDirFdBudgeted is walkDirFd with a context and, when budget is non-nil,
// the budgeted list_dir walk (#2375): every listing is charged to the budget
// and read in cancellation-checked chunks through the shared chunked reader
// (see secureListDirChunked), the walk stops the moment the page need is met,
// and ctx is checked between entries. The entries an offset skips are
// charged and discarded rather than held, and a subdirectory whose entry
// fills the need is never opened, so a huge one beyond the page cannot fail
// a call whose page is already valid. A nil budget is the legacy walk
// exactly — the whole-directory read through secureReadDirEntries, no
// charges, no stops — which is the path ListVisibleDirectory and the
// fd-edge tests pin.
func (s *sandboxFS) walkDirFdBudgeted(ctx context.Context, dirFd int, relPrefix, baseAbs string, depth int, visibleOnly bool, out *[]DirEntry, budget *DirListBudget) error {
	defer func() { _ = unix.Close(dirFd) }()
	var ents []fs.DirEntry
	if budget == nil {
		osEnts, err := secureReadDirEntries(dirFd)
		if err != nil {
			return err
		}
		ents = make([]fs.DirEntry, len(osEnts))
		copy(ents, osEnts)
	} else {
		if berr := budget.glob.listing(true); berr != nil {
			return berr
		}
		var err error
		ents, err = secureListDirChunked(ctx, dirFd, listDirListingName(relPrefix), budget)
		if err != nil {
			return err
		}
		budget.listings++
		if budget.onListing != nil {
			budget.onListing()
		}
	}
	slices.SortStableFunc(ents, compareDirEntriesByName)
	for _, ent := range ents {
		if budget != nil {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			if !budget.room() {
				budget.stopWalk()
				return nil
			}
		}
		// A discarded entry is charged but never assembled or retained; a
		// discarded DIRECTORY still descends, because its descendants are part
		// of the DFS sequence the skip counts through. The dot and masked
		// skips come first, as in the legacy walk: a masked subtree is never
		// entered — not even to count it — and neither skip is ever charged.
		name := ent.Name()
		if visibleOnly && IsDotPath(name) {
			continue
		}
		childAbs := filepath.Join(baseAbs, name)
		if s.underMasked(childAbs) {
			continue
		}
		relName := name
		if relPrefix != "" {
			relName = filepath.Join(relPrefix, name)
		}
		retained := budget == nil || !budget.discard()
		if retained {
			de := newDirEntry(relName, ent)
			if !ent.IsDir() {
				if size, mode, modTime, ierr := secureEntryInfo(dirFd, name); ierr == nil {
					de.setFileInfo(size, mode, modTime)
				}
			}
			*out = append(*out, de)
			if budget != nil && budget.collect(de) {
				// The window holds the page plus its lookahead; nothing beyond
				// it can be shown, so stop before openat-ing any child.
				budget.stopWalk()
				return nil
			}
		}
		if ent.IsDir() && depth > 1 {
			// Re-open the subdir beneath dirFd (O_NOFOLLOW): a symlinked dir is
			// refused, and resolution stays anchored at the checked parent.
			childFd, cerr := secureOpenat(dirFd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if cerr != nil {
				continue // unreadable/symlinked subdir: skip, keep listing
			}
			if err := s.walkDirFdBudgeted(ctx, childFd, relName, childAbs, depth-1, visibleOnly, out, budget); err != nil {
				return err
			}
		}
	}
	return nil
}

// secureListDirChunked lists the directory referenced by dirFd through
// readDirChunked — the same chunked reader the off-sandbox list_dir arm and
// the glob and native grep walkers use — over a dup of dirFd, so the confined
// walk reuses the reader's per-chunk cancellation and per-directory entry and
// live-entry budget charges instead of materializing a directory whole. dir
// names the listing for the budget's accounting (see listDirListingName).
// The caller keeps ownership of dirFd: only the dup is read and closed,
// leaving dirFd valid for the walk's openat recursion and fd-anchored entry
// info. The entries handed back are backed by that dup and must not be asked
// for Info() — os.NewFile(dup, dir) makes dirEntry.Info lstat a path relative
// to the process working directory, not the sandbox (see fstatatEntryInfo) —
// so the walk resolves metadata with secureEntryInfo beneath dirFd, exactly
// as the legacy walk does.
func secureListDirChunked(ctx context.Context, dirFd int, dir string, budget *DirListBudget) ([]fs.DirEntry, error) {
	dup, err := unix.FcntlInt(uintptr(dirFd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	df := os.NewFile(uintptr(dup), dir)
	defer func() { _ = df.Close() }()
	return readDirChunked(ctx, df, dir, budget.glob)
}

// openReadBaseFd resolves a browse base directory (list_dir/glob/grep) beneath the policy,
// returning a directory fd (caller closes) and the canonical absolute base path.
// It applies the same read-shape check as file reads, so a base outside the
// readable roots (restricted) or under the denylist (any mode) is refused.
func (s *sandboxFS) openReadBaseFd(tool, base string) (int, string, error) {
	base = filepath.Clean(base)
	fd, err := s.openRead(tool, base, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return -1, "", err
	}
	return fd, browseBasePath(fd, base), nil
}

// browseBasePath returns the opened directory's own path as the kernel reports
// it, falling back to the spelled path when canonicalization is unavailable.
// Descendants reached by a browse (list_dir, glob, grep) are judged against
// masks by joining this path, so a caller that spelled a directory in another
// letter case than the filesystem stores (a case-insensitive volume) cannot
// make a mask listed in the stored spelling miss every entry beneath it. The
// open itself already rechecked the base fd; this extends the same canonical
// spelling to the walk.
func browseBasePath(fd int, spelled string) string {
	if canonical, err := canonicalPathForFd(fd); err == nil && canonical != "" {
		return canonical
	}
	return spelled
}

// atomicWriteAt writes data to a temp file created in dirFd, then renameat's it
// onto leaf within the SAME dirFd. On any failure the temp file is unlinked. All
// operations use dirFd — the path is never re-resolved after the parent check.
//
// Contents that replace a file reach the disk before the rename does, so a power
// cut leaves the old file or the new one, whole. A new file has no earlier work
// to lose and is not synced.
func atomicWriteAt(dirFd int, leaf string, data []byte, perm os.FileMode) error {
	return atomicWriteAtMode(dirFd, leaf, data, perm, true)
}

func atomicWriteAtMode(dirFd int, leaf string, data []byte, perm os.FileMode, explicitPerm bool) error {
	tmp := tempName()
	fd, err := secureOpenat(dirFd, tmp, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, createModeFor(perm, explicitPerm, 0o666))
	if err != nil {
		return err
	}
	if explicitPerm {
		if chmodErr := unix.Fchmod(fd, uint32(perm.Perm())); chmodErr != nil {
			_ = unix.Close(fd)
			_ = unix.Unlinkat(dirFd, tmp, 0)
			return chmodErr
		}
	}
	if werr := writeAllFd(fd, data); werr != nil {
		_ = unix.Close(fd)
		_ = unix.Unlinkat(dirFd, tmp, 0)
		return werr
	}
	var replaced unix.Stat_t
	if unix.Fstatat(dirFd, leaf, &replaced, unix.AT_SYMLINK_NOFOLLOW) == nil {
		if serr := secureSync(fd); serr != nil && !fsatomic.SyncUnsupported(serr) {
			_ = unix.Close(fd)
			_ = unix.Unlinkat(dirFd, tmp, 0)
			return serr
		}
	}
	if cerr := secureClose(fd); cerr != nil {
		_ = unix.Unlinkat(dirFd, tmp, 0)
		return cerr
	}
	if rerr := secureRenameat(dirFd, tmp, dirFd, leaf); rerr != nil {
		_ = unix.Unlinkat(dirFd, tmp, 0)
		return rerr
	}
	return nil
}

// syncFd puts what fd's file holds on the device, the way os.File.Sync does on
// each platform.
func syncFd(fd int) error {
	dup, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(dup), "")
	defer func() { _ = f.Close() }()
	return f.Sync()
}

// writeAllFd writes all of data to fd, retrying short writes and EINTR.
func writeAllFd(fd int, data []byte) error {
	for len(data) > 0 {
		n, err := secureWrite(fd, data)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return err
		}
		data = data[n:]
	}
	return nil
}

// readDirEntries reads all directory entries from dirFd without consuming it: it
// dups the fd (F_DUPFD_CLOEXEC), reads through the dup, and closes only the dup,
// leaving dirFd valid for subsequent openat recursion.
func readDirEntries(dirFd int) ([]os.DirEntry, error) {
	dup, err := unix.FcntlInt(uintptr(dirFd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(dup), "")
	defer func() { _ = f.Close() }()
	return f.ReadDir(-1)
}

// ensureDirsBeneath creates each component of relDir beneath rootFd if missing,
// descending one component at a time with O_NOFOLLOW and rechecking every
// component against MaskedPaths and Git.ProtectedPaths. Existing non-directory
// non-symlink components return EEXIST (on the leaf when leafNonDirEEXIST is
// true) or ENOTDIR (on intermediates) instead of a symlink denial.
func (s *sandboxFS) ensureDirsBeneath(tool, orig string, rootFd int, relDir string, perm os.FileMode, explicitPerm, leafNonDirEEXIST bool) error {
	comps := sandbox.RelComponents(relDir)
	if len(comps) == 0 {
		return nil
	}
	cur := rootFd
	curOwned := false
	closeCur := func() {
		if curOwned {
			_ = unix.Close(cur)
		}
	}
	createMode := uint32(perm.Perm())
	for i, comp := range comps {
		if comp == ".." {
			closeCur()
			return sandbox.ErrEscapesRoot
		}
		if rerr := s.recheckFdPolicy(tool, orig, cur, comp, false); rerr != nil {
			closeCur()
			return rerr
		}
		created := false
		if err := unix.Mkdirat(cur, comp, createMode); err == nil {
			created = true
		} else if !errors.Is(err, unix.EEXIST) {
			closeCur()
			return err
		}
		next, err := unix.Openat(cur, comp, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			if errors.Is(err, unix.ELOOP) {
				err = sandbox.ErrSymlinkComponent
			} else if errors.Is(err, unix.ENOTDIR) {
				var st unix.Stat_t
				if serr := unix.Fstatat(cur, comp, &st, unix.AT_SYMLINK_NOFOLLOW); serr == nil && st.Mode&unix.S_IFMT != unix.S_IFLNK && st.Mode&unix.S_IFMT != unix.S_IFDIR {
					if leafNonDirEEXIST && i == len(comps)-1 {
						err = syscall.EEXIST
					}
				} else {
					err = sandbox.ErrSymlinkComponent
				}
			}
			closeCur()
			return err
		}
		if created && explicitPerm {
			_ = unix.Fchmod(next, uint32(perm.Perm()))
		}
		closeCur()
		cur, curOwned = next, true
	}
	closeCur()
	return nil
}

// MakeEmptyDirBelow makes the empty directory rel beneath base and returns its
// path with base resolved, for a sandbox to bind. It follows symlinks in base
// only: any at or below rel refuses, as does a directory that already holds
// files. made reports whether this call created the leaf.
func MakeEmptyDirBelow(base, rel string) (dir string, made bool, err error) {
	if err := os.MkdirAll(base, 0o755); err != nil {
		return "", false, err
	}
	dir, err = filepath.EvalSymlinks(base)
	if err != nil {
		return "", false, err
	}
	fd := -1
	for component := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
		dir = filepath.Join(dir, component)
		mkErr := os.Mkdir(dir, 0o755)
		if mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return "", false, mkErr
		}
		made = mkErr == nil
		if fd >= 0 {
			_ = unix.Close(fd)
		}
		if fd, err = sandbox.OpenNoSymlinks(dir, unix.O_RDONLY|unix.O_DIRECTORY, 0); err != nil {
			return "", false, fmt.Errorf("open %q without following symlinks: %w", dir, err)
		}
	}
	leaf := os.NewFile(uintptr(fd), dir)
	defer func() { _ = leaf.Close() }()
	if _, err := leaf.Readdirnames(1); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("directory is not empty")
		}
		return "", false, fmt.Errorf("%q: %w", dir, err)
	}
	return dir, made, nil
}
