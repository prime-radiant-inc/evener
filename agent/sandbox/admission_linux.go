//go:build linux

package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// mountKind is what a checked mount must show.
type mountKind int

const (
	mountOfOpened  mountKind = iota // a bind of a source evener opened: its identity
	mountOfDevNull                  // a file mask: /dev/null
	mountOfTmpfs                    // a directory mask or private tree: a tmpfs
	mountUnopened                   // a bind of a source evener could not open: refused
)

// mountCheck is one mount bubblewrap was asked to make, as the sandbox must
// show it at path.
type mountCheck struct {
	path     string
	kind     mountKind
	id       fileIdentity
	readOnly bool
}

// pendingAdmission is the parent's side of a confined bubblewrap command's
// handshake: bubblewrap reports its child on info and holds the command until a
// byte arrives on block.
type pendingAdmission struct {
	info     *os.File
	infoRead []byte
	block    int // write end; closing it lets a held command run, so it is closed only once nothing unchecked is held
	blockFd  int // the block fd's number in bubblewrap
	checks   []mountCheck
	policy   ResolvedPolicy
}

var (
	pendingMu sync.Mutex
	pending   = map[*exec.Cmd]*pendingAdmission{}
)

// holdForAdmission makes bubblewrap report its child and hold the command
// before exec, and records what Admit must find mounted: every mount in the
// wrapped argv, by the identity of its source or as a mask.
func (w *Wrapper) holdForAdmission(cmd *exec.Cmd, argv []string) ([]string, error) {
	ids, err := openBindSources(w.policy, argv[1:])
	if err != nil {
		return nil, err
	}
	leadOwnProcessGroup(cmd)
	infoR, infoW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	var block [2]int
	if err := unix.Pipe2(block[:], unix.O_CLOEXEC); err != nil {
		_, _ = infoR.Close(), infoW.Close()
		return nil, err
	}
	infoFd := childEnvFdBase + len(cmd.ExtraFiles)
	cmd.ExtraFiles = append(cmd.ExtraFiles, infoW, os.NewFile(uintptr(block[0]), "sandbox-block"))
	pendingMu.Lock()
	pending[cmd] = &pendingAdmission{info: infoR, block: block[1], blockFd: infoFd + 1, checks: mountChecks(argv[1:], ids), policy: w.policy}
	pendingMu.Unlock()
	return append([]string{argv[0], "--info-fd", strconv.Itoa(infoFd), "--block-fd", strconv.Itoa(infoFd + 1)}, argv[1:]...), nil
}

// leadOwnProcessGroup starts bubblewrap as the leader of a process group,
// unless cmd already starts one. A held sandbox stays in bubblewrap's group
// until its command runs, so killing the group stops every sandbox bubblewrap
// made, whether or not it named it.
func leadOwnProcessGroup(cmd *exec.Cmd) {
	attr := cmd.SysProcAttr
	if attr != nil && (attr.Setsid || (attr.Setpgid && attr.Pgid == 0)) {
		return
	}
	var own syscall.SysProcAttr
	if attr != nil {
		own = *attr
	}
	own.Setpgid, own.Pgid = true, 0
	cmd.SysProcAttr = &own
}

// fileIdentity is a file's device and inode.
type fileIdentity struct{ dev, ino uint64 }

// argvMount is one mount a bubblewrap argv asks for. An overlay lower
// (--overlay-src) has a source only, a tmpfs a destination only.
type argvMount struct{ flag, src, dst string }

// argvMounts yields the mounts in flags, in order, up to the command. Every
// value before the command is an absolute path or a number, so none is mistaken
// for a flag.
func argvMounts(flags []string) iter.Seq[argvMount] {
	return func(yield func(argvMount) bool) {
		for i := 0; i < len(flags); i++ {
			m := argvMount{flag: flags[i]}
			switch m.flag {
			case "--argv0", "--args", "--":
				return
			case "--bind", "--ro-bind":
				m.src, m.dst = flags[i+1], flags[i+2]
				i += 2
			case "--overlay-src":
				m.src = flags[i+1]
				i++
			case "--tmpfs":
				m.dst = flags[i+1]
				i++
			default:
				continue
			}
			if !yield(m) {
				return
			}
		}
	}
}

// openBindSources looks the source of every bind and overlay lower in flags up,
// from the filesystem root down without following links, and returns what it
// found at each. Each source is a path recorded when the policy was built, so
// one that is now a link refuses the command: a bind shows only what was at its
// recorded path. A bind source that cannot be reached is left out, so its mount
// fails admission. Overlay lowers are checked here, not at admission.
func openBindSources(rp ResolvedPolicy, flags []string) (map[string]fileIdentity, error) {
	ids := make(map[string]fileIdentity)
	chain, err := openDirChain("/")
	if err != nil {
		return nil, err
	}
	defer chain.close()
	for m := range argvMounts(flags) {
		if _, opened := ids[m.src]; opened || m.src == "" || m.src == os.DevNull {
			continue
		}
		st, link, err := chain.stat(filepath.Clean(m.src))
		if link != "" {
			return nil, linkRefusal(rp, m.src)
		}
		if err == nil {
			ids[m.src] = fileIdentity{dev: st.Dev, ino: st.Ino}
		}
	}
	return ids, nil
}

// mountChecks lists the mounts flags asks bubblewrap to make that Admit
// verifies, keeping for each destination only the last mount and dropping any
// that a later mount at an enclosing path covers.
func mountChecks(flags []string, ids map[string]fileIdentity) []mountCheck {
	var all []mountCheck
	for m := range argvMounts(flags) {
		c := mountCheck{path: m.dst, readOnly: m.flag == "--ro-bind", kind: mountUnopened}
		switch id, opened := ids[m.src]; {
		case m.flag == "--overlay-src":
			continue
		case m.flag == "--tmpfs":
			c.kind = mountOfTmpfs
		case m.src == os.DevNull:
			c.kind = mountOfDevNull
		case opened:
			c.kind, c.id = mountOfOpened, id
		}
		all = append(all, c)
	}
	var checks []mountCheck
	later := make(map[string]bool, len(all))
	for _, c := range slices.Backward(all) {
		path := filepath.Clean(c.path)
		if !atOrUnderAny(path, later) {
			checks = append(checks, c)
		}
		later[path] = true
	}
	return checks
}

// atOrUnderAny reports whether path, or a directory above it, is in dirs. All
// of them are absolute and clean, so cutting a path at its last slash gives its
// parent.
func atOrUnderAny(path string, dirs map[string]bool) bool {
	for p := path; ; p = p[:max(strings.LastIndexByte(p, '/'), 1)] {
		if dirs[p] {
			return true
		}
		if len(p) <= 1 {
			return false
		}
	}
}

// admitPending runs cmd's handshake, if Confine prepared one.
func admitPending(ctx context.Context, cmd *exec.Cmd) error {
	pendingMu.Lock()
	a := pending[cmd]
	delete(pending, cmd)
	pendingMu.Unlock()
	if a == nil {
		return nil
	}
	defer func() { _ = a.info.Close() }()
	var err error
	if cmd.Process != nil {
		err = a.admit(ctx, cmd.Process.Pid)
	}
	_ = unix.Close(a.block)
	return err
}

// heldState is how a wait for the sandbox to hold its command ended.
type heldState int

const (
	sandboxHeld         heldState = iota
	sandboxExited                 // it exited before it was held, running nothing
	sandboxCancelled              // the spawn's context ended first
	sandboxUnobservable           // the host does not let evener see whether it is held
)

// admit writes the byte that lets the held command run once every checked
// mount is in place. Otherwise it kills bubblewrap's process group, which
// holds every sandbox bubblewrap made until its command runs, waits for
// bubblewrap to exit, and returns a refusal, or ctx's error when the spawn's
// context ended first. The caller closes the block fd only after that,
// because bubblewrap runs the command on end-of-file too. A sandbox that
// exits on its own before it is held ran nothing, and bubblewrap reports why
// to Wait.
func (a *pendingAdmission) admit(ctx context.Context, bwrapPid int) error {
	var once sync.Once
	stop := func() {
		once.Do(func() {
			_ = unix.Kill(-bwrapPid, unix.SIGKILL)
			awaitExit(bwrapPid)
		})
	}
	// Once bubblewrap is stopped its report ends, so the read below needs
	// no deadline of its own.
	stopOnCancel := context.AfterFunc(ctx, stop)
	child, err := a.readChild()
	stopOnCancel()
	switch {
	case ctx.Err() != nil:
		stop()
		return ctx.Err()
	case errors.Is(err, io.EOF):
		// bubblewrap exited without naming a sandbox; one it made before
		// it exited is still in its group.
		stop()
		return nil
	case err != nil:
		stop()
		return a.unconfirmed()
	}
	childFd, err := unix.PidfdOpen(child, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	if err != nil {
		stop()
		return a.unconfirmed()
	}
	defer func() { _ = unix.Close(childFd) }()
	switch a.awaitHeld(ctx, child, childFd) {
	case sandboxExited:
		return nil
	case sandboxCancelled:
		stop()
		return ctx.Err()
	case sandboxUnobservable:
		stop()
		return a.unobservable()
	}
	if err := a.verify(child); err != nil {
		stop()
		return err
	}
	if _, err := unix.Write(a.block, []byte{0}); err != nil {
		stop()
		return a.unconfirmed()
	}
	return nil
}

// awaitExit waits until the child pid has exited, leaving it for Wait to reap.
func awaitExit(pid int) {
	var info unix.Siginfo
	for errors.Is(unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil), unix.EINTR) {
	}
}

// readChild reads the pid bubblewrap reports on the info fd.
func (a *pendingAdmission) readChild() (int, error) {
	buf := make([]byte, 512)
	for !bytes.ContainsRune(a.infoRead, '}') {
		n, err := a.info.Read(buf)
		a.infoRead = append(a.infoRead, buf[:n]...)
		if err != nil {
			return 0, err
		}
	}
	var info struct {
		ChildPid int `json:"child-pid"` //nolint:tagliatelle // bubblewrap's --info-fd key
	}
	if err := json.Unmarshal(a.infoRead, &info); err != nil || info.ChildPid <= 0 {
		return 0, fmt.Errorf("sandbox: unreadable bubblewrap info %q", a.infoRead)
	}
	return info.ChildPid, nil
}

// awaitHeld waits until the child is blocked reading the block fd, has
// exited, the spawn's context ends, or reading what the child is blocked in
// keeps failing for observationFailureLimit.
func (a *pendingAdmission) awaitHeld(ctx context.Context, child, childFd int) heldState {
	want := fmt.Sprintf("%d 0x%x ", unix.SYS_READ, a.blockFd)
	var failingSince time.Time
	for pause := 50 * time.Microsecond; ; pause = min(2*pause, 2*time.Millisecond) {
		if ctx.Err() != nil {
			return sandboxCancelled
		}
		if n, _ := unix.Poll([]unix.PollFd{{Fd: int32(childFd), Events: unix.POLLIN}}, 0); n > 0 {
			return sandboxExited
		}
		sc, err := readHeldSyscall(child)
		switch {
		case err == nil && strings.HasPrefix(string(sc), want):
			return sandboxHeld
		case err == nil:
			failingSince = time.Time{}
		case failingSince.IsZero():
			failingSince = time.Now()
		case time.Since(failingSince) > observationFailureLimit:
			return sandboxUnobservable
		}
		time.Sleep(pause)
	}
}

// observationFailureLimit is how long reading what a sandbox is blocked in
// may keep failing before the host counts as one that never allows it. A
// process changing its credentials is briefly unreadable.
const observationFailureLimit = time.Second

// readHeldSyscall reads the system call pid is blocked in. It is a seam for
// tests: a host that denies reading it cannot be arranged without privilege.
var readHeldSyscall = func(pid int) ([]byte, error) {
	return os.ReadFile("/proc/" + strconv.Itoa(pid) + "/syscall")
}

// verify checks every mount through the held child's root, which is the
// sandbox's root while the child is held, and refuses the command at the first
// mount that does not show what evener opened.
func (a *pendingAdmission) verify(pid int) error {
	root, err := unix.Open("/proc/"+strconv.Itoa(pid)+"/root", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return a.unconfirmed()
	}
	defer func() { _ = unix.Close(root) }()
	for _, c := range a.checks {
		if !c.holds(root) {
			return a.mismatch(c.path)
		}
	}
	return nil
}

// holds reports whether the sandbox shows c at its path: reached without a
// link, the root of a mount, read-only where asked, and holding what was
// mounted there.
func (c mountCheck) holds(root int) bool {
	if c.kind == mountUnopened {
		return false
	}
	rel := strings.TrimPrefix(c.path, "/")
	if rel == "" {
		rel = "."
	}
	fd, err := openat2Retry(root, rel, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return false
	}
	defer func() { _ = unix.Close(fd) }()
	var stx unix.Statx_t
	var fs unix.Statfs_t
	if unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_TYPE|unix.STATX_INO, &stx) != nil || unix.Fstatfs(fd, &fs) != nil {
		return false
	}
	if stx.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT != 0 && stx.Attributes&unix.STATX_ATTR_MOUNT_ROOT == 0 {
		return false
	}
	if c.readOnly && fs.Flags&unix.ST_RDONLY == 0 {
		return false
	}
	switch c.kind {
	case mountOfOpened:
		return fileIdentity{dev: unix.Mkdev(stx.Dev_major, stx.Dev_minor), ino: stx.Ino} == c.id
	case mountOfDevNull:
		return stx.Mode&unix.S_IFMT == unix.S_IFCHR && unix.Mkdev(stx.Rdev_major, stx.Rdev_minor) == unix.Mkdev(1, 3)
	default:
		return fs.Type == unix.TMPFS_MAGIC
	}
}

// mismatch refuses a command whose sandbox did not show the mount at path as
// evener opened it.
func (a *pendingAdmission) mismatch(path string) error {
	return a.policy.refuse(RefusalMountMismatch,
		fmt.Sprintf("the sandbox's mount at %s is not the one evener opened, so the command did not run; retry it", path))
}

// unconfirmed refuses a command whose sandbox could not be checked. A retry
// gets a new sandbox and a new check.
func (a *pendingAdmission) unconfirmed() error {
	return a.policy.refuse(RefusalUnconfirmed,
		"the sandbox could not be checked before its command ran, so the command did not run; retry it")
}

// unobservable refuses a command on a host that does not let evener see when
// a sandbox is ready to be checked, which stays so until the host changes.
func (a *pendingAdmission) unobservable() error {
	return a.policy.refuse(RefusalDefinitive,
		"this host does not let evener inspect a sandbox's processes (for example, a ptrace restriction), so sandboxed commands cannot be checked before they run")
}
