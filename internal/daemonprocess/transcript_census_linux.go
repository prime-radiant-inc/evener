package daemonprocess

import (
	"bufio"
	"bytes"
	"context"
	"debug/elf"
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

// /proc/PID directory ownership changes when a process is nondumpable.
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
	var st unix.Stat_t
	err := unix.Stat(transcriptProc(pid)+"/exe", &st)
	return transcriptImageID{st.Dev, st.Ino}, err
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
