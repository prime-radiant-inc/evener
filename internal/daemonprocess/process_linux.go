package daemonprocess

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
	"primeradiant.com/evener/agent/schema"
)

type linuxProcess struct{ pid, fd int }

// NewController creates the native daemon identity verifier.
func NewController() Controller { return controller{bind: nativeBind} }

// nativeBind opens this platform's generation-bound handle on a process.
var nativeBind = openLinuxProcess

func openLinuxProcess(pid int) (processHandle, error) {
	fd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil, ErrExited
	}
	if err != nil {
		return nil, fmt.Errorf("open daemon pidfd: %w", err)
	}
	return &linuxProcess{pid: pid, fd: fd}, nil
}
func (p *linuxProcess) close() error { return unix.Close(p.fd) }
func (p *linuxProcess) kill() error {
	err := unix.PidfdSendSignal(p.fd, unix.SIGKILL, nil, 0)
	if errors.Is(err, unix.ESRCH) {
		return ErrExited
	}
	return err
}
func (p *linuxProcess) exited() (bool, error) {
	return p.exitPoll(unix.Poll, 0)
}

// waitExit parks on the pidfd until it reports the exit, so an explicit waiter
// costs one wakeup instead of one per tick. The poll timeout is only how often
// the caller's cancellation is re-checked: a pidfd has no interruptible receive,
// so cancellation has to be noticed between waits.
func (p *linuxProcess) waitExit(ctx context.Context) error {
	const cancelPoll = 200 * time.Millisecond
	for {
		gone, err := p.exitPollUntil(unix.Poll, time.Now().Add(cancelPoll))
		if err != nil {
			return err
		}
		if gone {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// exitedWith is exitPoll with the poll function injected for tests.
func (p *linuxProcess) exitedWith(poll func([]unix.PollFd, int) (int, error)) (bool, error) {
	return p.exitPoll(poll, 0)
}

// exitPoll polls the pidfd for readiness, which is this platform's proof of
// exit, and reports whether the process is gone.
func (p *linuxProcess) exitPoll(poll func([]unix.PollFd, int) (int, error), timeoutMillis int) (bool, error) {
	fds := []unix.PollFd{{Fd: int32(p.fd), Events: unix.POLLIN}}
	var err error
	for {
		_, err = poll(fds, timeoutMillis)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		return false, err
	}
	if fds[0].Revents&unix.POLLNVAL != 0 {
		return false, os.ErrClosed
	}
	return fds[0].Revents&(unix.POLLIN|unix.POLLHUP) != 0, nil
}

// exitPollUntil is exitPoll with the timeout treated as a DEADLINE rather than a
// per-attempt budget: an interrupted poll is retried with the time already spent
// subtracted. A signal storm therefore still returns to the waiter's
// cancellation check within one timeout, where restarting the full timeout on
// every EINTR would hold a cancellable wait past its deadline.
func (p *linuxProcess) exitPollUntil(poll func([]unix.PollFd, int) (int, error), deadline time.Time) (bool, error) {
	fds := []unix.PollFd{{Fd: int32(p.fd), Events: unix.POLLIN}}
	for {
		remaining := time.Until(deadline).Milliseconds()
		if remaining <= 0 {
			// The budget is spent. Report not-gone rather than an error, so the
			// caller runs its own cancellation check instead of reading elapsed
			// time as a poll failure.
			return false, nil
		}
		_, err := poll(fds, int(remaining))
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return false, err
		}
		if fds[0].Revents&unix.POLLNVAL != 0 {
			return false, os.ErrClosed
		}
		return fds[0].Revents&(unix.POLLIN|unix.POLLHUP) != 0, nil
	}
}

func (p *linuxProcess) inspect(t Target) (identity, error) {
	gone, err := p.exited()
	if err != nil {
		return identity{}, err
	}
	if gone {
		return identity{}, ErrExited
	}
	root := "/proc/" + strconv.Itoa(p.pid)
	var procStat unix.Stat_t
	if err := unix.Stat(root, &procStat); err != nil {
		return identity{}, p.inspectionError(err)
	}
	// The read order is load-bearing: cmdline before stat. In do_exit the
	// kernel sets PF_EXITING (exit_signals) before it releases the memory
	// the command line is read from (exit_mm), so a command line read empty
	// here guarantees the stat read below reports the process exiting. Read
	// the other way round, a daemon that began exiting between the two reads
	// would show an empty command line and exiting=false (#3339).
	argv, err := os.ReadFile(filepath.Join(root, "cmdline"))
	if err != nil {
		return identity{}, p.inspectionError(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "stat"))
	if err != nil {
		return identity{}, p.inspectionError(err)
	}
	ticks, exiting, err := linuxStatFacts(raw)
	if err != nil {
		return identity{}, err
	}
	hz, err := linuxClockHZ()
	if err != nil {
		return identity{}, err
	}
	tick, err := linuxTicksDuration(1, hz)
	if err != nil {
		return identity{}, err
	}
	base, err := linuxBootEpoch(unix.ClockGettime, tick)
	if err != nil {
		return identity{}, err
	}
	// The end of the kernel's reported clock tick is a conservative upper bound
	// on process start. Do not accept a reused PID within that tick.
	lower, upper, err := linuxStartOffsetBounds(ticks, hz)
	if err != nil {
		return identity{}, err
	}
	started, startedLower := base.Add(upper), base.Add(lower)
	// A retiring target never needs log ownership (judge doesn't read it),
	// and a retiring daemon is closing its files, so scanning them could
	// only add failures.
	owns := false
	if !t.Retiring {
		owns, err = linuxOwnsLog(root, t)
		if err != nil {
			return identity{}, p.inspectionError(err)
		}
	}
	gone, err = p.exited()
	if err != nil {
		return identity{}, err
	}
	if gone {
		return identity{}, ErrExited
	}
	return identity{generation: strconv.FormatUint(ticks, 10), uid: int(procStat.Uid), startedAt: started, startedAtLower: startedLower, argv: strings.Split(strings.TrimSuffix(string(argv), "\x00"), "\x00"), ownsLog: owns, exiting: exiting}, nil
}

// linuxClockReadAttempts bounds how many clock pairs linuxBootEpoch reads
// before giving up on a quiet one.
const linuxClockReadAttempts = 8

// linuxClockReadBudgetTicks bounds the boot time linuxBootEpoch spends
// retrying a preempted pair. A preempted pair is exactly what the retry
// exists for, so a bound on attempts alone can stack those gaps on the
// roster path; four ticks covers an ordinary scheduler hiccup and refuses
// the rest.
const linuxClockReadBudgetTicks = 4

// linuxBootEpochGapTicks is the largest gap between linuxBootEpoch's two
// CLOCK_BOOTTIME reads it accepts into a start estimate. One tick is the
// start's own resolution; linuxStartSettle uses the same band so a fixture
// published after it cannot drift from this guarantee.
const linuxBootEpochGapTicks = 1

// linuxBootEpoch is the wall-clock instant CLOCK_BOOTTIME counts from,
// estimated from two CLOCK_BOOTTIME reads framing one CLOCK_REALTIME read.
// The reads are sequential, so a preempted pair over-estimates the epoch by
// the gap between them; that inflates the process start estimate and can
// report a live daemon as possibly newer than its rendezvous (#5746). Retry
// until the pair is read within linuxBootEpochGapTicks - the start's own
// resolution - and refuse rather than vouch with a bound the read cannot
// justify. A tick the caller already derived is passed in rather than
// recomputed.
func linuxBootEpoch(get func(int32, *unix.Timespec) error, tick time.Duration) (time.Time, error) {
	var start time.Duration
	for attempt := range linuxClockReadAttempts {
		var before, wall, after unix.Timespec
		if err := get(unix.CLOCK_BOOTTIME, &before); err != nil {
			return time.Time{}, err
		}
		if err := get(unix.CLOCK_REALTIME, &wall); err != nil {
			return time.Time{}, err
		}
		if err := get(unix.CLOCK_BOOTTIME, &after); err != nil {
			return time.Time{}, err
		}
		if attempt == 0 {
			start = time.Duration(before.Nano())
		}
		if time.Duration(after.Nano()-before.Nano()) <= linuxBootEpochGapTicks*tick {
			return time.Unix(wall.Sec, wall.Nsec).Add(-time.Duration(before.Nano())), nil
		}
		if time.Duration(after.Nano())-start > linuxClockReadBudgetTicks*tick {
			break
		}
	}
	return time.Time{}, errors.New("daemon process start clock read interrupted")
}

// linuxPFExiting is the kernel's PF_EXITING task flag: set when a process
// begins exiting, before its pidfd polls readable.
const linuxPFExiting = 0x4

// linuxStatFacts reads a process's start time in clock ticks (field 22) and
// whether it has begun exiting (PF_EXITING in field 9) from one
// /proc/<pid>/stat read. Fields count from the last ')', since the command
// field may hold spaces and parentheses.
func linuxStatFacts(raw []byte) (ticks uint64, exiting bool, err error) {
	_, afterComm, found := bytes.CutLast(raw, []byte(")"))
	if !found {
		return 0, false, errors.New("malformed process stat")
	}
	fields := strings.Fields(string(afterComm))
	if len(fields) < 20 {
		return 0, false, errors.New("incomplete process stat")
	}
	flags, err := strconv.ParseUint(fields[6], 10, 64)
	if err != nil {
		return 0, false, err
	}
	ticks, err = strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return 0, false, err
	}
	return ticks, flags&linuxPFExiting != 0, nil
}
func (p *linuxProcess) inspectionError(err error) error {
	if gone, e := p.exited(); e == nil && gone {
		return ErrExited
	}
	return err
}

func linuxOwnsLog(root string, t Target) (bool, error) {
	var expected unix.Stat_t
	path := t.proofPath
	if path == "" {
		path = schema.SessionAPILogPath(t.StateDir, t.SessionID)
	}
	if err := unix.Lstat(path, &expected); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if expected.Mode&unix.S_IFMT != unix.S_IFREG {
		return false, nil
	}
	entries, err := os.ReadDir(filepath.Join(root, "fd"))
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		var candidate unix.Stat_t
		if err := unix.Stat(filepath.Join(root, "fd", entry.Name()), &candidate); err != nil {
			if errors.Is(err, unix.ENOENT) {
				continue
			}
			return false, err
		}
		if candidate.Dev != expected.Dev || candidate.Ino != expected.Ino {
			continue
		}
		evidence, err := os.ReadFile(filepath.Join(root, "fdinfo", entry.Name()))
		if err != nil {
			// The descriptor closed after the directory was read, as the
			// Stat above allows.
			if errors.Is(err, unix.ENOENT) {
				continue
			}
			return false, err
		}
		if linuxOwnsLock(evidence, t.PID, expected.Dev, expected.Ino) {
			return true, nil
		}
	}
	return false, nil
}

func linuxOwnsLock(data []byte, pid int, dev, ino uint64) bool {
	writable, locked := false, false
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "flags:" {
			flags, err := strconv.ParseUint(fields[1], 8, 64)
			writable = err == nil && flags&unix.O_ACCMODE != unix.O_RDONLY && flags&unix.O_CLOEXEC != 0
		}
		if len(fields) != 9 || fields[0] != "lock:" || fields[2] != "FLOCK" || fields[3] != "ADVISORY" || fields[4] != "WRITE" || fields[5] != strconv.Itoa(pid) || fields[7] != "0" || fields[8] != "EOF" {
			continue
		}
		parts := strings.Split(fields[6], ":")
		if len(parts) != 3 {
			continue
		}
		major, e1 := strconv.ParseUint(parts[0], 16, 32)
		minor, e2 := strconv.ParseUint(parts[1], 16, 32)
		inode, e3 := strconv.ParseUint(parts[2], 10, 64)
		if e1 == nil && e2 == nil && e3 == nil && unix.Mkdev(uint32(major), uint32(minor)) == dev && inode == ino {
			locked = true
		}
	}
	return writable && locked
}

// linuxClockHZ is the kernel's clock tick rate, read once from this
// process's auxiliary vector (AT_CLKTCK).
var linuxClockHZ = sync.OnceValues(func() (uint64, error) {
	auxv, err := os.ReadFile("/proc/self/auxv")
	if err != nil {
		return 0, err
	}
	return linuxClockTicks(auxv, int(unsafe.Sizeof(uintptr(0))))
})

func linuxClockTicks(data []byte, word int) (uint64, error) {
	for len(data) >= word*2 {
		var tag, value uint64
		switch word {
		case 8:
			tag = binary.NativeEndian.Uint64(data)
			value = binary.NativeEndian.Uint64(data[word:])
		case 4:
			tag = uint64(binary.NativeEndian.Uint32(data))
			value = uint64(binary.NativeEndian.Uint32(data[word:]))
		default:
			return 0, errors.New("unsupported auxiliary vector word size")
		}
		if tag == 17 && value > 0 {
			return value, nil
		}
		if tag == 0 {
			break
		}
		data = data[word*2:]
	}
	return 0, errors.New("process clock frequency unavailable")
}

// linuxStartOffsetBounds is the tick's two bounds, ticks/hz and (ticks+1)/hz:
// the process started no earlier than the first and no later than the second.
func linuxStartOffsetBounds(ticks, hz uint64) (lower, upper time.Duration, err error) {
	if hz == 0 || ticks == math.MaxUint64 {
		return 0, 0, errors.New("invalid process start ticks or clock frequency")
	}
	lower, err = linuxTicksDuration(ticks, hz)
	if err != nil {
		return 0, 0, err
	}
	upper, err = linuxTicksDuration(ticks+1, hz)
	if err != nil {
		return 0, 0, err
	}
	return lower, upper, nil
}

func linuxTicksDuration(ticks, hz uint64) (time.Duration, error) {
	// Keep the full product until division: even valid durations exceed a
	// uint64 nanosecond intermediate on long-running hosts at ordinary HZ.
	high, low := bits.Mul64(ticks, uint64(time.Second))
	if high >= hz {
		return 0, errors.New("process start offset exceeds duration range")
	}
	nanos, _ := bits.Div64(high, low, hz)
	if nanos > math.MaxInt64 {
		return 0, errors.New("process start offset exceeds duration range")
	}
	return time.Duration(nanos), nil
}
