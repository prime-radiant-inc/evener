//go:build linux

package hub

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
)

func inheritedChildState(pid int) (exists, zombie bool, detail string) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, false, fmt.Sprintf("pid %d gone", pid)
		}
		return true, false, fmt.Sprintf("pid %d stat: %v", pid, err)
	}
	text := string(data)
	end := strings.LastIndexByte(text, ')')
	if end < 0 || end+2 >= len(text) {
		return true, false, fmt.Sprintf("pid %d malformed stat", pid)
	}
	state := text[end+2]
	return true, state == 'Z', fmt.Sprintf("pid %d state %c", pid, state)
}
