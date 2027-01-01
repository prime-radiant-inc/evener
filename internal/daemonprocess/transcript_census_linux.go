package daemonprocess

import (
	"bufio"
	"bytes"
	"context"
	"debug/elf"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func transcriptPIDs(ctx context.Context) ([]int, error) {
	self, err := os.Readlink("/proc/self")
	if err != nil || self != strconv.Itoa(os.Getpid()) {
		return nil, errTranscriptVisibility
	}
	mounts, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	defer func() { _ = mounts.Close() }()
	if !transcriptProcVisible(mounts) {
		return nil, errTranscriptVisibility
	}
	dir, err := os.Open("/proc")
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	var pids []int
	for ctx.Err() == nil {
		names, err := dir.Readdirnames(256)
		for _, name := range names {
			if pid, err := strconv.Atoi(name); err == nil {
				pids = append(pids, pid)
			}
		}
		if err == io.EOF {
			return pids, nil
		}
		if err != nil {
			return nil, err
		}
	}
	return nil, ctx.Err()
}

// hidepid can silently omit even same-user processes. A mount over a PID
// directory or its files can also substitute unrelated image evidence.
func transcriptProcVisible(mounts io.Reader) bool {
	s := bufio.NewScanner(mounts)
	found := false
	for s.Scan() {
		f := strings.Fields(s.Text())
		if len(f) < 10 {
			return false
		}
		if f[4] == "/proc" {
			if found || f[3] != "/" || f[len(f)-3] != "proc" || strings.Contains(f[len(f)-1], "hidepid=") {
				return false
			}
			found = true
		}
		if child, ok := strings.CutPrefix(f[4], "/proc/"); ok {
			name, _, _ := strings.Cut(child, "/")
			if _, err := strconv.Atoi(name); err == nil || name == "self" {
				return false
			}
		}
	}
	return found && s.Err() == nil
}

func transcriptProc(pid int) string { return "/proc/" + strconv.Itoa(pid) }

func transcriptLocalUser(pid int) (bool, error) {
	f, err := os.Open(transcriptProc(pid) + "/status")
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	return transcriptLinuxUser(f, os.Geteuid())
}

// Read all four kernel UIDs instead of inferring a different user from stat.
func transcriptLinuxUser(status io.Reader, uid int) (bool, error) {
	s := bufio.NewScanner(status)
	for s.Scan() {
		if !strings.HasPrefix(s.Text(), "Uid:") {
			continue
		}
		fields := strings.Fields(s.Text())
		if len(fields) != 5 {
			break
		}
		// A normal Evener launch cannot run with root effective, saved
		// and filesystem UIDs like a setuid-root mount helper.
		if uid != 0 && fields[1] == strconv.Itoa(uid) && fields[2] == "0" && fields[3] == "0" && fields[4] == "0" {
			return false, nil
		}
		matches := 0
		for _, field := range fields[1:] {
			id, err := strconv.ParseUint(field, 10, 32)
			if err != nil {
				return false, errTranscriptVisibility
			}
			if int(id) == uid {
				matches++
			}
		}
		if matches == 0 || matches == 4 {
			return matches == 4, nil
		}
		break
	}
	return false, errTranscriptVisibility
}

type transcriptImageID struct{ dev, ino uint64 }

func transcriptRunningID(pid int) (transcriptImageID, error) {
	return transcriptLinuxImageID(transcriptProc(pid))
}

func transcriptLinuxImageID(root string) (transcriptImageID, error) {
	var st unix.Stat_t
	err := unix.Stat(root+"/exe", &st)
	// Kernel threads share root's UIDs but have no executable. A missing
	// executable alone cannot exclude a userspace writer with a dead leader.
	if err == unix.ENOENT || err == unix.EACCES || err == unix.EPERM {
		const linuxPFKthread = 0x00200000
		if raw, readErr := os.ReadFile(root + "/stat"); readErr == nil {
			if _, flags, statErr := linuxStatFacts(raw); statErr == nil && flags&linuxPFKthread != 0 {
				return transcriptImageID{}, errProtectedProcess
			}
		}
	}
	if errors.Is(err, os.ErrPermission) && transcriptProtectedProcess(root) {
		return transcriptImageID{}, errProtectedProcess
	}
	return transcriptImageID{st.Dev, st.Ino}, err
}

// Linux task_dump_owner assigns the exe link to the effective UID for
// ordinary launches. Root ownership can also mean the thread leader has
// lost its address space, so require a live mm after observing the link.
// The caller brackets this observation with UID checks and a final pidfd poll.
func transcriptProtectedProcess(root string) bool {
	uid := os.Geteuid()
	var link unix.Stat_t
	if uid == 0 || unix.Lstat(root+"/exe", &link) != nil || link.Mode&unix.S_IFMT != unix.S_IFLNK {
		return false
	}
	data, err := os.ReadFile(root + "/statm")
	if err != nil {
		return false
	}
	size, _, ok := strings.Cut(string(data), " ")
	pages, err := strconv.ParseUint(size, 10, 64)
	if !ok || err != nil || pages == 0 {
		return false
	}
	status, err := os.ReadFile(root + "/status")
	if err != nil {
		return false
	}
	local, err := transcriptLinuxUser(bytes.NewReader(status), uid)
	if err != nil || !local {
		return false
	}
	return link.Uid == 0 || (int(link.Uid) == uid && transcriptPrivilegedTask(root, status))
}

// Linux can deny access to a dumpable task whose permitted capabilities
// exceed the observer's. Only count privileges with a full identity UID map:
// ordinary users can gain capabilities inside a restricted user namespace.
func transcriptPrivilegedTask(root string, status []byte) bool {
	mapping, err := os.ReadFile(root + "/uid_map")
	if err != nil || strings.Join(strings.Fields(string(mapping)), " ") != "0 0 4294967295" {
		return false
	}
	_, rest, ok := strings.Cut(string(status), "\nCapPrm:\t")
	mask, _, complete := strings.Cut(rest, "\n")
	if !ok || !complete || len(mask) != 16 {
		return false
	}
	permitted, err := strconv.ParseUint(mask, 16, 64)
	return err == nil && permitted != 0
}

func transcriptOpenImage(pid int, id transcriptImageID) (*os.File, error) {
	f, err := os.Open(transcriptProc(pid) + "/exe")
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if unix.Fstat(int(f.Fd()), &st) != nil || st.Dev != id.dev || st.Ino != id.ino {
		_ = f.Close()
		return nil, errTranscriptVisibility
	}
	return f, nil
}

func transcriptClassify(r io.ReaderAt, _ transcriptImageID) transcriptClass {
	image, err := elf.NewFile(r)
	if err != nil || image.Section(".text") == nil {
		return transcriptUnknown
	}
	if image.Section(".go.buildinfo") == nil && image.Section(".gopclntab") == nil && image.Section(".note.go.buildid") == nil {
		return transcriptUnrelated
	}
	return transcriptGoClass(r)
}

func transcriptArguments(pid int) ([]string, error) {
	f, err := os.Open(transcriptProc(pid) + "/cmdline")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) == 0 || len(data) > limit || data[len(data)-1] != 0 {
		return nil, errTranscriptVisibility
	}
	var argv []string
	for arg := range bytes.SplitSeq(data[:len(data)-1], []byte{0}) {
		argv = append(argv, string(arg))
	}
	return argv, nil
}

func transcriptOwnsLog(t Target) (bool, error) { return linuxOwnsLog(transcriptProc(t.PID), t) }
