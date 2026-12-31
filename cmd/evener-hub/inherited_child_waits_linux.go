//go:build linux

package hub

import (
	"os"
	"strconv"
	"strings"
)

// snapshotDirectChildPIDs lists this process's direct children from the
// kernel. At hub process entry no command has spawned a child, and the exec
// left every inherited child, zombies included, under the surviving leader
// task. Where procfs does not expose that children file, scan procfs for
// processes whose parent PID is this process.
func snapshotDirectChildPIDs() []int {
	self := os.Getpid()
	data, err := os.ReadFile("/proc/self/task/" + strconv.Itoa(self) + "/children")
	if err == nil {
		return parseChildPIDList(data, self)
	}
	return scanProcDirectChildPIDs(self)
}

func parseChildPIDList(data []byte, self int) []int {
	var pids []int
	for _, field := range strings.Fields(string(data)) {
		pid, err := strconv.Atoi(field)
		if err != nil || pid <= 0 || pid == self {
			continue
		}
		pids = append(pids, pid)
	}
	return pids
}

func scanProcDirectChildPIDs(self int) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		data, err := os.ReadFile("/proc/" + entry.Name() + "/stat")
		if err != nil {
			continue
		}
		// The command name can contain spaces and parentheses, so read the
		// fields after its final ')'.
		text := string(data)
		end := strings.LastIndexByte(text, ')')
		if end < 0 {
			continue
		}
		fields := strings.Fields(text[end+1:])
		if len(fields) < 2 {
			continue
		}
		ppid, err := strconv.Atoi(fields[1])
		if err != nil || ppid != self {
			continue
		}
		pids = append(pids, pid)
	}
	return pids
}
