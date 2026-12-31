//go:build linux

package hub

import (
	"bytes"
	"encoding/base64"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// Run with -- transcript-catalog-cost in a private PID namespace and managed
// installation, with release linker settings and the hub's normal GOGC. Measure
// two complete passes without sleeping; report the timer budget separately.
// Append burst for consecutive near-limit pairs, images for binary results,
// or structured for a single dense array in each of two otherwise small files.
// Append task, skill, skills, schema, update, terminal, warnings or results
// for 60 to 64 MiB of delegate payloads alongside the idle pair.
func TestTranscriptCatchupCatalogCost(t *testing.T) {
	if flag.Arg(0) != "transcript-catalog-cost" {
		t.Skip("requires disposable installed hub and isolated procfs")
	}
	if err := runMain([]string{"--help"}, io.Discard, defaultMainDeps()); err != nil {
		t.Fatal(err)
	}
	const count = 24679
	pairs := []string{"short"}
	var journal string
	switch flag.Arg(1) {
	case "":
	case "task", "skill", "skills", "schema", "update", "terminal", "warnings", "results":
		journal = flag.Arg(1)
	case "burst":
		pairs = append(pairs, "text", "tool")
	case "images", "structured":
		pairs = []string{flag.Arg(1)}
	default:
		t.Fatal("unknown catalog workload")
	}
	large := 2 * len(pairs)
	f := newTranscriptCatchupStore(t)
	seed, child := populateTranscriptCatalog(t, f, count, pairs, journal)
	web := f.web()
	rows, gen := web.cfg.Past.Installed()
	if !transcriptInstallReady(web) || gen == 0 || len(rows) != count {
		t.Fatalf("installed=%t generation=%d rows=%d", transcriptInstallReady(web), gen, len(rows))
	}
	if child != "" {
		transcriptFamilyEntry(t, rows, seed.stateDir, seed.id)
		transcriptFamilyEntry(t, rows, seed.stateDir, child)
	}
	descriptors := func() int {
		files, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		return len(files)
	}
	// Linux clear_refs mode 5 resets only this test process's resident high
	// water mark. Exclude both fixture construction and catalog installation.
	debug.FreeOSMemory()
	if err := os.WriteFile("/proc/self/clear_refs", []byte("5"), 0); err != nil {
		t.Fatal(err)
	}
	base, fds := transcriptCatalogRSS(t, "VmRSS"), descriptors()
	var peak int64
	measurePeak := func() int64 {
		peak = max(peak, transcriptCatalogRSS(t, "VmHWM")-base)
		return peak
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	var worker transcriptCatchup
	defer worker.close()
	for pass, want := range []int{large + 1, 0} {
		start := time.Now()
		var prep, wakes, inspected, attempted, archived int
		var first time.Duration
		for {
			batch, err := worker.step(t.Context(), web)
			if err != nil || batch.inspected > 128 || batch.attempted > 2 || prep+wakes > count {
				t.Fatalf("pass %d: prep=%d wakes=%d batch=%+v: %v", pass, prep, wakes, batch, err)
			}
			if batch.preparing {
				if batch.inspected != 0 || batch.attempted != 0 || batch.wrapped {
					t.Fatalf("unexpected work in preparation: %+v", batch)
				}
				prep++
				continue
			}
			if pass == 0 && wakes < large/2 && batch.archived != 2 {
				t.Fatalf("wake %d did not publish both large histories: %+v", wakes, batch)
			}
			if wakes == 0 {
				first = time.Since(start)
				if child != "" && !worker.families.evidence.claims[child].ownsExactly(seed) {
					t.Fatalf("pass %d: missing or ambiguous journal claim for %s", pass, child)
				}
				t.Logf("pass=%d first=%s prep_slices=%d first_batch=%+v peak_delta=%d", pass, first, prep, batch, measurePeak())
			}
			wakes++
			inspected += batch.inspected
			attempted += batch.attempted
			archived += batch.archived
			if batch.wrapped {
				break
			}
		}
		elapsed := time.Since(start)
		prepRest := time.Duration(prep) * transcriptPrepRest
		t.Logf("pass=%d wakes=%d inspected=%d attempted=%d archived=%d active=%s rest_to_first=%s rest_to_wrap=%s peak_delta=%d", pass, wakes, inspected, attempted, archived, elapsed, prepRest, prepRest+time.Duration(wakes-1)*time.Minute, measurePeak())
		if _, now := web.cfg.Past.Installed(); now != gen || inspected != count || attempted != want || archived != want {
			t.Fatalf("pass %d: generation=%d, want %d visits and %d conversions at generation %d", pass, now, count, want, gen)
		}
	}
	worker.close()
	measurePeak()
	debug.FreeOSMemory()
	runtime.ReadMemStats(&after)
	retained := transcriptCatalogRSS(t, "VmRSS") - base
	growth := descriptors() - fds
	runtime.KeepAlive(web)
	t.Logf("base_RSS=%d peak_extra_RSS=%d retained_RSS=%d retained_heap=%d allocated=%d fd_delta=%d", base, peak, retained, int64(after.HeapAlloc)-int64(before.HeapAlloc), after.TotalAlloc-before.TotalAlloc, growth)
	if growth != 0 || peak > 128<<20 {
		t.Fatalf("worker peak=%d bytes, descriptor growth=%d", peak, growth)
	}
}

func transcriptCatalogRSS(t *testing.T, field string) int64 {
	t.Helper()
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, field+":"); ok {
			var kib int64
			if _, err := fmt.Sscanf(value, "%d kB", &kib); err != nil {
				t.Fatal(err)
			}
			return kib * 1024
		}
	}
	t.Fatalf("missing %s", field)
	return 0
}

// Two projects, paired idle histories, one ordinary idle one and a large
// recent population with matching physical headers, metadata and sidecars.
func populateTranscriptCatalog(t *testing.T, f *transcriptFamilyFixture, count int, pairs []string, journal string) (transcriptFamilyKey, string) {
	a, b := f.bucket(transcriptFamilyProjectA), f.bucket(transcriptFamilyProjectB)
	ids := sortedTranscriptIDs(t, count)
	large := 2 * len(pairs)
	for i, id := range ids[:large] {
		f.idle(a, id, schema.SessionMeta{})
		growTranscriptCostHistory(t, a, id, pairs[i/2])
	}
	f.idle(b, ids[count-1], schema.SessionMeta{})
	seed := ids[large]
	f.session(a, seed, schema.SessionMeta{})
	others := ids[large+1 : count-1]
	var child string
	if journal != "" {
		child, others = others[0], others[1:]
		f.session(a, child, schema.SessionMeta{IsSubagent: true, ParentSessionID: seed, JobTreeRootSessionID: seed})
		d := transcriptFamilyDelegateFixture{DelegateID: "dlg-child", ChildID: child, VisibleSessionID: seed}
		switch journal {
		case "task":
			d.Task = strings.Repeat("t", 60<<20)
		case "skill":
			d.FrozenSkillBodies = []string{strings.Repeat("s", 60<<20)}
		case "skills":
			d.FrozenSkillBodies = make([]string, 1<<20)
			body := strings.Repeat("s", 57)
			for i := range d.FrozenSkillBodies {
				d.FrozenSkillBodies[i] = body
			}
		case "schema":
			d.ResultSchema = map[string]any{"type": "object", "description": strings.Repeat("s", 60<<20)}
		}
		events := transcriptFamilyCreations(seed, d)
		switch journal {
		case "update", "terminal", "warnings", "results":
			n := 1
			packet := map[string]any{"kind": "reported", "message": "done"}
			switch journal {
			case "terminal":
				packet["message"] = strings.Repeat("m", 60<<20)
			case "warnings":
				warnings := make([]string, 5<<20)
				for i := range warnings {
					warnings[i] = "123456789"
				}
				packet["warnings"] = warnings
			case "results":
				n = 63
				packet["structured_result"] = strings.Repeat("s", (1<<20)-2)
			}
			late := events[0]
			delegates := make([]transcriptFamilyDelegateFixture, n)
			for i, id := range others[:n] {
				f.session(a, id, schema.SessionMeta{IsSubagent: true, ParentSessionID: seed, JobTreeRootSessionID: seed})
				delegates[i] = transcriptFamilyDelegateFixture{DelegateID: "dlg-" + id, ChildID: id, VisibleSessionID: seed}
			}
			others = others[n:]
			events = transcriptFamilyCreations(seed, delegates...)
			for _, delegate := range delegates {
				post := func(kind string, payload map[string]any) {
					events = append(events, map[string]any{"kind": "delegate_" + kind, "seq": len(events) + 1, "delegate_id": delegate.DelegateID, kind: payload})
				}
				post("run_started", map[string]any{"generation": 1, "trigger": "initial", "started_at": "2026-01-01T00:00:00Z"})
				if journal == "update" {
					post("update_posted", map[string]any{"generation": 1, "message": strings.Repeat("m", 60<<20)})
				} else {
					post("terminal_prepared", map[string]any{"generation": 1, "packet": packet})
				}
			}
			late["seq"] = len(events) + 1
			events = append(events, late)
		}
		path := f.journalEvents(a, seed, events)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() <= 60<<20 || info.Size() > 64<<20 {
			t.Fatalf("unexpected journal size: %d", info.Size())
		}
		t.Logf("journal=%s seed=%s child=%s bytes=%d", journal, seed, child, info.Size())
	}
	for _, name := range []func(string, string) string{schema.SessionMetaPath, schema.SessionTranscriptPath} {
		data, err := os.ReadFile(name(a, seed))
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range others {
			if err := os.WriteFile(name(a, id), bytes.ReplaceAll(data, []byte(seed), []byte(id)), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, id := range ids[large : count-1] {
		for _, path := range []string{schema.SessionAPILogPath(a, id), schema.SessionLogPath(a, id), filepath.Join(schema.SessionsDir(a), id+schema.SessionMetaLockSuffix)} {
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.MkdirAll(schema.SessionWorkDir(a, id), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return newTranscriptFamilyKey(a, seed), child
}

func growTranscriptCostHistory(t *testing.T, dir, id, kind string) {
	t.Helper()
	path := schema.SessionTranscriptPath(dir, id)
	writer, _, err := transcript.OpenWriterForSession(path, id)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	var turn schema.Turn
	var target int64 = 63 << 20
	switch kind {
	case "short":
		turn = schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat("content", 16384)))
	case "structured":
		target = 4 << 20
		turn = schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("call", "array", make([]int, 2<<20), false))
	case "text", "tool", "images":
		// Each of eight records spans nearly two frames. Independent frames
		// cannot reuse prior records, even with a deterministic payload.
		data := make([]byte, (63<<20)/8*3/4)
		if _, err := rand.NewChaCha8([32]byte{}).Read(data); err != nil {
			t.Fatal(err)
		}
		switch kind {
		case "text":
			turn = schema.NewTurn(schema.TurnUserInput, llm.User(base64.StdEncoding.EncodeToString(data)))
		case "tool":
			turn = schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("call", "exec_command", base64.StdEncoding.EncodeToString(data), false))
		case "images":
			msg := llm.ToolResultNamed("call", "read_file", "", false)
			msg.Content[0].ToolResult.ImageData = data
			turn = schema.NewTurn(schema.TurnToolResults, msg)
		}
	default:
		t.Fatal("unknown history workload")
	}
	for writer.RecordedLength() < target {
		if _, err := writer.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	if writer.RecordedLength() >= 64<<20 {
		t.Fatalf("history exceeds the admission cap: %d", writer.RecordedLength())
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}
