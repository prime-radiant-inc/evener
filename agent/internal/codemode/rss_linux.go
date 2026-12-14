//go:build linux

package codemode

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

const cgroupV2Root = "/sys/fs/cgroup"

var (
	selfCgroupOnce sync.Once
	selfCgroupPath string
	selfCgroupOK   bool
)

func cachedSelfCgroupV2Path() (string, bool) {
	selfCgroupOnce.Do(func() {
		selfCgroupPath, selfCgroupOK = readCgroupV2Path("/proc/self/cgroup")
	})
	return selfCgroupPath, selfCgroupOK
}

// measureSubtreeRSS measures resident memory in bytes for pid and all of its
// descendants on Linux. When the worker lives inside a dedicated non-root
// cgroup v2 distinct from the host process's cgroup, it reads cgroup v2
// memory.current directly; otherwise it walks the process tree in /proc
// and sums /proc/<p>/statm resident pages.
func measureSubtreeRSS(pid int) (int64, error) {
	if pid <= 0 {
		return 0, fmt.Errorf("invalid pid %d", pid)
	}
	if bytes, ok := readDedicatedCgroupV2Memory(pid); ok {
		return bytes, nil
	}
	return measureProcSubtreeRSS(pid)
}

func readDedicatedCgroupV2Memory(pid int) (int64, bool) {
	workerCG, ok := readCgroupV2Path(fmt.Sprintf("/proc/%d/cgroup", pid))
	if !ok || workerCG == "" || workerCG == "/" || strings.Contains(workerCG, "..") {
		return 0, false
	}
	selfCG, ok := cachedSelfCgroupV2Path()
	if !ok || workerCG == selfCG {
		// Shared cgroup with host daemon: memory.current would include the
		// entire host/desktop slice rather than just the worker subtree.
		return 0, false
	}
	memPath := filepath.Join(cgroupV2Root, strings.TrimPrefix(workerCG, "/"), "memory.current")
	data, err := os.ReadFile(memPath)
	if err != nil {
		return 0, false
	}
	val, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || val < 0 {
		return 0, false
	}
	return val, true
}

func readCgroupV2Path(path string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if after, ok := strings.CutPrefix(line, "0::"); ok {
			return strings.TrimSpace(after), true
		}
	}
	return "", false
}

func measureProcSubtreeRSS(rootPID int) (int64, error) {
	childrenOf := readProcChildren
	if _, err := os.Stat("/proc/thread-self/children"); os.IsNotExist(err) {
		// Kernels without CONFIG_PROC_CHILDREN need one parent index per sample.
		children := readProcChildIndex()
		childrenOf = func(pid int) []int { return children[pid] }
	}
	pageSize := int64(os.Getpagesize())
	visited := map[int]struct{}{rootPID: {}}
	queue := []int{rootPID}
	var total int64

	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]

		rss, err := readProcStatmRSS(p, pageSize)
		if err != nil {
			if p == rootPID {
				return 0, err
			}
			continue
		}
		total += rss

		for _, c := range childrenOf(p) {
			if c <= 0 {
				continue
			}
			if _, seen := visited[c]; seen {
				continue
			}
			visited[c] = struct{}{}
			queue = append(queue, c)
		}
	}
	return total, nil
}

func readProcStatmRSS(pid int, pageSize int64) (int64, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/statm", pid))
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return 0, fmt.Errorf("unexpected /proc/%d/statm format", pid)
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return 0, err
	}
	if pages < 0 {
		return 0, nil
	}
	return pages * pageSize, nil
}

func readProcChildIndex() map[int][]int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	children := make(map[int][]int)
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "status"))
		if err != nil {
			continue
		}
		_, rest, ok := strings.Cut(string(data), "\nPPid:")
		if !ok {
			continue
		}
		value, _, _ := strings.Cut(rest, "\n")
		if parent, err := strconv.Atoi(strings.TrimSpace(value)); err == nil {
			children[parent] = append(children[parent], pid)
		}
	}
	return children
}

func readProcChildren(pid int) []int {
	taskDir := fmt.Sprintf("/proc/%d/task", pid)
	entries, err := os.ReadDir(taskDir)
	if err != nil {
		return nil
	}
	var out []int
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(taskDir, entry.Name(), "children"))
		if err != nil {
			continue
		}
		for field := range strings.FieldsSeq(string(data)) {
			if c, err := strconv.Atoi(field); err == nil && c > 0 {
				out = append(out, c)
			}
		}
	}
	return out
}
