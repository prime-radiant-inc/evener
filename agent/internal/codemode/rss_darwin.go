//go:build darwin

package codemode

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const darwinPSProbeTimeout = 2 * time.Second

// measureSubtreeRSS measures resident memory in bytes for pid and all of its
// descendants on macOS without cgo by parsing `ps -ax -o pid=,ppid=,rss=`.
func measureSubtreeRSS(pid int) (int64, error) {
	if pid <= 0 {
		return 0, fmt.Errorf("invalid pid %d", pid)
	}
	ctx, cancel := context.WithTimeout(context.Background(), darwinPSProbeTimeout)
	defer cancel()

	out, err := exec.CommandContext(ctx, "/bin/ps", "-ax", "-o", "pid=,ppid=,rss=").Output()
	if err != nil {
		return 0, err
	}
	return parseDarwinPSOutput(out, pid)
}

func parseDarwinPSOutput(out []byte, rootPID int) (int64, error) {
	children := make(map[int][]int)
	rssKiB := make(map[int]int64)

	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		p, err1 := strconv.Atoi(fields[0])
		pp, err2 := strconv.Atoi(fields[1])
		rss, err3 := strconv.ParseInt(fields[2], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		rssKiB[p] = rss
		children[pp] = append(children[pp], p)
	}

	if _, ok := rssKiB[rootPID]; !ok {
		return 0, os.ErrProcessDone
	}

	visited := map[int]struct{}{rootPID: {}}
	queue := []int{rootPID}
	var totalBytes int64
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		if r := rssKiB[p]; r > 0 {
			totalBytes += r * 1024
		}
		for _, c := range children[p] {
			if _, seen := visited[c]; seen {
				continue
			}
			visited[c] = struct{}{}
			queue = append(queue, c)
		}
	}
	return totalBytes, nil
}
