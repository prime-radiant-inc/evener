package tool

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/llm"
)

const (
	readMissLimit    = 3
	readMissMaxSlots = 8
)

type readMissSlot struct {
	dir    string
	misses int
}

type readMissStem struct {
	stem, dir string
	nums      []int
	crosses   bool
}

type latchedStem struct {
	stem   string
	minNum int
}

// readMissTracker gates turn-scoped read_file ENOENT guessing storms per
// directory prefix (8-slot LRU) and lockstep-numbered basenames.
type readMissTracker struct {
	mu           sync.Mutex
	lastTurnGen  uint64
	slots        []readMissSlot
	lastStem     readMissStem
	latchedStems []latchedStem
}

func (t *readMissTracker) reset() {
	t.mu.Lock()
	t.slots = nil
	t.lastStem = readMissStem{}
	t.latchedStems = nil
	t.mu.Unlock()
}

func (t *readMissTracker) resetForGeneration(gen uint64) {
	if gen == 0 {
		return
	}
	t.mu.Lock()
	if gen != t.lastTurnGen {
		t.lastTurnGen = gen
		t.slots = nil
		t.lastStem = readMissStem{}
		t.latchedStems = nil
	}
	t.mu.Unlock()
}

func (t *readMissTracker) isLatched(env execenv.ExecutionEnvironment, rawPath string) bool {
	dir, stem, num, hasNum := readMissKey(env, rawPath)
	if dir == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.isLatchedLocked(dir, stem, num, hasNum)
}

func (t *readMissTracker) isLatchedLocked(dir, stem string, num int, hasNum bool) bool {
	if slices.ContainsFunc(t.slots, func(s readMissSlot) bool { return s.dir == dir && s.misses >= readMissLimit }) {
		return true
	}
	return hasNum && slices.ContainsFunc(t.latchedStems, func(ls latchedStem) bool {
		return ls.stem == stem && num > ls.minNum
	})
}

func (t *readMissTracker) touchSlotLocked(dir string, create bool) int {
	if i := slices.IndexFunc(t.slots, func(s readMissSlot) bool { return s.dir == dir }); i >= 0 {
		s := t.slots[i]
		t.slots = append(slices.Delete(t.slots, i, i+1), s)
		return len(t.slots) - 1
	}
	if !create {
		return -1
	}
	if len(t.slots) >= readMissMaxSlots {
		t.slots = t.slots[1:]
	}
	t.slots = append(t.slots, readMissSlot{dir: dir})
	return len(t.slots) - 1
}

func (t *readMissTracker) record(env execenv.ExecutionEnvironment, rawPath string, isErr bool, err error) {
	dir, stem, num, hasNum := readMissKey(env, rawPath)
	if dir == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !isErr {
		if idx := t.touchSlotLocked(dir, false); idx >= 0 && t.slots[idx].misses < readMissLimit {
			t.slots[idx].misses = 0
		}
		t.lastStem = readMissStem{}
		return
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return
	}
	idx := t.touchSlotLocked(dir, true)
	t.slots[idx].misses++
	if !hasNum {
		t.lastStem = readMissStem{}
		return
	}
	if t.lastStem.stem == stem {
		t.lastStem.crosses = t.lastStem.crosses || t.lastStem.dir != dir
		if !slices.Contains(t.lastStem.nums, num) {
			t.lastStem.nums = append(t.lastStem.nums, num)
			if len(t.lastStem.nums) > readMissLimit {
				t.lastStem.nums = t.lastStem.nums[1:]
			}
		}
	} else {
		t.lastStem = readMissStem{stem: stem, dir: dir, nums: []int{num}}
	}
	if len(t.lastStem.nums) == readMissLimit {
		sorted := slices.Clone(t.lastStem.nums)
		slices.Sort(sorted)
		if sorted[readMissLimit-1]-sorted[0] != readMissLimit-1 {
			return
		}
		maxNum := sorted[readMissLimit-1]
		if t.lastStem.crosses {
			if !slices.ContainsFunc(t.latchedStems, func(ls latchedStem) bool { return ls.stem == stem }) {
				if len(t.latchedStems) >= readMissMaxSlots {
					t.latchedStems = t.latchedStems[1:]
				}
				t.latchedStems = append(t.latchedStems, latchedStem{stem: stem, minNum: maxNum})
			}
		} else {
			t.slots[idx].misses = max(t.slots[idx].misses, readMissLimit)
		}
		t.lastStem = readMissStem{}
	}
}

func (t *readMissTracker) splitWave(env execenv.ExecutionEnvironment, calls []llm.ToolCallData, batch []int) (wave, deferred []int) {
	if len(batch) <= 1 {
		return batch, nil
	}
	hasDiscovery := slices.ContainsFunc(batch, func(idx int) bool {
		return calls[idx].Name == "list_dir" || calls[idx].Name == "glob"
	})
	t.mu.Lock()
	defer t.mu.Unlock()
	var dirBudget, stemBudget map[string]int
	for _, idx := range batch {
		if calls[idx].Name != "read_file" {
			wave = append(wave, idx)
			continue
		}
		dir, stem, num, hasNum := readMissKey(env, readMissRawFilePath(calls[idx].WireArguments()))
		if dir == "" {
			wave = append(wave, idx)
			continue
		}
		if t.isLatchedLocked(dir, stem, num, hasNum) {
			if hasDiscovery {
				deferred = append(deferred, idx)
			} else {
				wave = append(wave, idx)
			}
			continue
		}
		if dirBudget == nil {
			dirBudget = make(map[string]int, len(batch))
		}
		rem, seen := dirBudget[dir]
		if !seen {
			rem = readMissLimit
			if i := slices.IndexFunc(t.slots, func(s readMissSlot) bool { return s.dir == dir }); i >= 0 {
				rem = max(readMissLimit-t.slots[i].misses, 1)
			}
		}
		if rem <= 0 {
			deferred = append(deferred, idx)
			continue
		}
		if hasNum {
			if stemBudget == nil {
				stemBudget = make(map[string]int, len(batch))
			}
			srem, sseen := stemBudget[stem]
			if !sseen {
				srem = readMissLimit
				if t.lastStem.stem == stem {
					srem = max(readMissLimit-len(t.lastStem.nums), 1)
				}
			}
			if srem <= 0 {
				deferred = append(deferred, idx)
				continue
			}
			stemBudget[stem] = srem - 1
		}
		dirBudget[dir] = rem - 1
		wave = append(wave, idx)
	}
	return wave, deferred
}

func (t *readMissTracker) recordDiscovery(env execenv.ExecutionEnvironment, name string, args map[string]any, res ExecResult) {
	if res.IsError {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	switch name {
	case "list_dir":
		rawDir, _ := args["path"].(string)
		if strings.TrimSpace(rawDir) == "" {
			rawDir = "."
		}
		dir := normalizeReadMissDir(env, rawDir)
		depth, _ := args["depth"].(float64)
		t.clearDirLocked(dir, int(depth) > 1)
		sv, _ := res.StructuredValue.(map[string]any)
		switch entries := sv["entries"].(type) {
		case []execenv.DirEntry:
			for _, e := range entries {
				if _, stem, _, hasNum := readMissKey(env, filepath.Join(dir, e.Name)); hasNum {
					t.clearStemLocked(stem)
				}
			}
		case []string:
			for _, name := range entries {
				if _, stem, _, hasNum := readMissKey(env, filepath.Join(dir, name)); hasNum {
					t.clearStemLocked(stem)
				}
			}
		}
	case "glob":
		sv, _ := res.StructuredValue.(map[string]any)
		paths, _ := sv["paths"].([]string)
		for _, p := range paths {
			if dir, stem, _, hasNum := readMissKey(env, p); dir != "" {
				t.clearDirLocked(dir, false)
				if hasNum {
					t.clearStemLocked(stem)
				}
			}
		}
	}
}

func (t *readMissTracker) clearStemLocked(stem string) {
	t.latchedStems = slices.DeleteFunc(t.latchedStems, func(ls latchedStem) bool { return ls.stem == stem })
}

func (t *readMissTracker) clearDirLocked(dir string, recursive bool) {
	prefix := dir + string(filepath.Separator)
	t.slots = slices.DeleteFunc(t.slots, func(s readMissSlot) bool {
		return s.dir == dir || (recursive && (dir == "." || strings.HasPrefix(s.dir, prefix)))
	})
}

func normalizeReadMissDir(env execenv.ExecutionEnvironment, rawDir string) string {
	p := strings.TrimSpace(rawDir)
	if !filepath.IsAbs(p) && env != nil && env.WorkingDirectory() != "" {
		p = filepath.Join(env.WorkingDirectory(), p)
	}
	return filepath.Clean(p)
}

func readMissKey(env execenv.ExecutionEnvironment, rawPath string) (dir, stem string, num int, hasNum bool) {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "", "", 0, false
	}
	if !filepath.IsAbs(p) && env != nil && env.WorkingDirectory() != "" {
		p = filepath.Join(env.WorkingDirectory(), p)
	}
	clean := filepath.Clean(p)
	base := filepath.Base(clean)
	end := len(base)
	for end > 0 && (base[end-1] < '0' || base[end-1] > '9') {
		end--
	}
	if end > 0 {
		start := end
		for start > 0 && base[start-1] >= '0' && base[start-1] <= '9' {
			start--
		}
		if n, err := strconv.Atoi(base[start:end]); err == nil {
			stem, num, hasNum = base[:start]+"\x00"+base[end:], n, true
		}
	}
	return filepath.Dir(clean), stem, num, hasNum
}

func readMissRawFilePath(raw string) string {
	var args struct {
		FilePath string `json:"file_path"`
		Path     string `json:"path"`
		Filepath string `json:"filepath"`
		Filename string `json:"filename"`
	}
	_ = json.Unmarshal([]byte(raw), &args)
	for _, p := range []string{args.FilePath, args.Path, args.Filepath, args.Filename} {
		if p != "" {
			return p
		}
	}
	return ""
}

func readMissParkText(env execenv.ExecutionEnvironment, rawPath string) string {
	dir, _, _, _ := readMissKey(env, rawPath)
	return fmt.Sprintf("%sread_file stopped after %d consecutive not-found misses in %q; inspect directory contents with list_dir or glob before reading more paths there.", ParkPrefix, readMissLimit, dir)
}
