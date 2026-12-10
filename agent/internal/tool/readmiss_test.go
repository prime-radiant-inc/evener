package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"syscall"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/llm"
)

func newReadMissTestRegistry(t *testing.T, handler func(path string) (any, error)) (*Registry, *int) {
	t.Helper()
	r := NewRegistry()
	execCalls := 0
	if err := r.Register(RegisteredTool{
		Definition: DefReadFile(),
		ReadOnly:   true,
		Exec: func(_ context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			execCalls++
			path, _ := args["file_path"].(string)
			return handler(path)
		},
	}); err != nil {
		t.Fatalf("Register(read_file): %v", err)
	}
	if err := r.Register(RegisteredTool{
		Definition: DefListDir(),
		ReadOnly:   true,
		Exec: func(_ context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			path, _ := args["path"].(string)
			if path == "missing_dir" {
				return "", fs.ErrNotExist
			}
			return StructuredResult{
				Output: "existing.go\n",
				Value:  map[string]any{"entries": []string{"existing.go"}, "truncated": false},
			}, nil
		},
	}); err != nil {
		t.Fatalf("Register(list_dir): %v", err)
	}
	if err := r.Register(RegisteredTool{
		Definition: DefGlob(),
		ReadOnly:   true,
		Exec: func(_ context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			pat, _ := args["pattern"].(string)
			if pat == "none" {
				return StructuredResult{Output: "", Value: map[string]any{"paths": []string{}, "truncated": false}}, nil
			}
			if pat == "found_c" {
				return StructuredResult{Output: "pkg/c/found.go", Value: map[string]any{"paths": []string{"pkg/c/found.go"}, "truncated": false}}, nil
			}
			if pat == "found_d4" {
				return StructuredResult{Output: "d4/004.md", Value: map[string]any{"paths": []string{"d4/004.md"}, "truncated": false}}, nil
			}
			return "a.go", nil
		},
	}); err != nil {
		t.Fatalf("Register(glob): %v", err)
	}
	return r, &execCalls
}

func readMissCall(id, path string) llm.ToolCallData {
	args, _ := json.Marshal(map[string]any{"file_path": path})
	return llm.ToolCallData{
		ID:        id,
		Name:      "read_file",
		Arguments: args,
		Type:      "function",
	}
}

func TestReadMiss_ThreeConsecutiveMissesLatchAndResetOnNewTurn(t *testing.T) {
	t.Parallel()
	existing := map[string]bool{
		"pkg/b/real.go":     true,
		"pkg/a/after.go":    true,
		"pkg/a/existing.go": true,
	}
	r, execCalls := newReadMissTestRegistry(t, func(path string) (any, error) {
		if existing[path] {
			return "ok\n", nil
		}
		return "", fmt.Errorf("open %s: %w", path, fs.ErrNotExist)
	})

	ctx := context.Background()
	for i := 1; i <= 3; i++ {
		res := r.ExecuteCall(ctx, nil, readMissCall(fmt.Sprintf("m%d", i), fmt.Sprintf("pkg/a/missing_%d.go", i)))
		if !res.IsError || res.Rejected {
			t.Fatalf("miss %d: IsError=%v Rejected=%v, want IsError=true Rejected=false", i, res.IsError, res.Rejected)
		}
	}
	if *execCalls != 3 {
		t.Fatalf("execCalls after 3 misses = %d, want 3", *execCalls)
	}

	// Subsequent guesses (and even an existing file) in pkg/a stay refused until turn reset.
	for i := 4; i <= 20; i++ {
		res := r.ExecuteCall(ctx, nil, readMissCall(fmt.Sprintf("m%d", i), fmt.Sprintf("pkg/a/missing_%d.go", i)))
		if !res.IsError || !res.Rejected {
			t.Fatalf("latched miss %d: IsError=%v Rejected=%v, want IsError=true Rejected=true", i, res.IsError, res.Rejected)
		}
	}
	latchedExisting := r.ExecuteCall(ctx, nil, readMissCall("existing", "pkg/a/existing.go"))
	if !latchedExisting.IsError || !latchedExisting.Rejected {
		t.Fatalf("latched existing read: IsError=%v Rejected=%v, want IsError=true Rejected=true", latchedExisting.IsError, latchedExisting.Rejected)
	}
	if *execCalls != 3 {
		t.Fatalf("execCalls after latched refusals = %d, want 3", *execCalls)
	}

	// Reads in pkg/b remain unaffected.
	other := r.ExecuteCall(ctx, nil, readMissCall("other", "pkg/b/real.go"))
	if other.IsError || other.Rejected {
		t.Fatalf("pkg/b read failed: %+v", other)
	}
	if *execCalls != 4 {
		t.Fatalf("execCalls after pkg/b read = %d, want 4", *execCalls)
	}

	// Next turn resets the tracker.
	r.ResetTurnState()
	afterReset := r.ExecuteCall(ctx, nil, readMissCall("after", "pkg/a/after.go"))
	if afterReset.IsError || afterReset.Rejected {
		t.Fatalf("pkg/a read after ResetTurnState failed: %+v", afterReset)
	}
	if *execCalls != 5 {
		t.Fatalf("execCalls after turn reset = %d, want 5", *execCalls)
	}

	// Finding 1: list_dir or non-empty glob clears the latch for the discovered directory.
	for i := 1; i <= 3; i++ {
		r.ExecuteCall(ctx, nil, readMissCall(fmt.Sprintf("ld_m%d", i), fmt.Sprintf("pkg/a/ld_m%d.go", i)))
	}
	listArgs, _ := json.Marshal(map[string]any{"path": "pkg/a"})
	listRes := r.ExecuteCall(ctx, nil, llm.ToolCallData{ID: "ld", Name: "list_dir", Arguments: listArgs, Type: "function"})
	if listRes.IsError {
		t.Fatalf("list_dir failed: %+v", listRes)
	}
	afterList := r.ExecuteCall(ctx, nil, readMissCall("after_list", "pkg/a/existing.go"))
	if afterList.IsError || afterList.Rejected {
		t.Fatalf("pkg/a read after list_dir failed: %+v", afterList)
	}

	for i := 1; i <= 3; i++ {
		r.ExecuteCall(ctx, nil, readMissCall(fmt.Sprintf("c%d", i), fmt.Sprintf("pkg/c/m%d.go", i)))
	}
	emptyGlob, _ := json.Marshal(map[string]any{"pattern": "none", "path": "pkg/c"})
	r.ExecuteCall(ctx, nil, llm.ToolCallData{ID: "g_empty", Name: "glob", Arguments: emptyGlob, Type: "function"})
	stillLatched := r.ExecuteCall(ctx, nil, readMissCall("c_latched", "pkg/c/m4.go"))
	if !stillLatched.Rejected {
		t.Fatalf("pkg/c read after empty glob: Rejected=%v, want true", stillLatched.Rejected)
	}
	foundGlob, _ := json.Marshal(map[string]any{"pattern": "found_c", "path": "pkg/c"})
	r.ExecuteCall(ctx, nil, llm.ToolCallData{ID: "g_found", Name: "glob", Arguments: foundGlob, Type: "function"})
	afterGlob := r.ExecuteCall(ctx, nil, readMissCall("c_found", "pkg/c/m4.go"))
	if afterGlob.Rejected {
		t.Fatalf("pkg/c read after non-empty glob: Rejected=%v, want false", afterGlob.Rejected)
	}
}

func TestReadMiss_InterleavedHitResetsUnlatchedPrefix(t *testing.T) {
	t.Parallel()
	existing := map[string]bool{"pkg/a/real.go": true}
	r, execCalls := newReadMissTestRegistry(t, func(path string) (any, error) {
		if existing[path] {
			return "ok\n", nil
		}
		return "", fmt.Errorf("open %s: %w", path, fs.ErrNotExist)
	})

	ctx := context.Background()
	seq := []string{
		"pkg/a/m1.go",
		"pkg/a/m2.go",
		"pkg/a/real.go", // resets counter before latching
		"pkg/a/m3.go",
		"pkg/a/m4.go",
	}
	for i, path := range seq {
		res := r.ExecuteCall(ctx, nil, readMissCall(fmt.Sprintf("c%d", i), path))
		if res.Rejected {
			t.Fatalf("step %d (%s) unexpectedly rejected", i, path)
		}
	}
	if *execCalls != 5 {
		t.Fatalf("execCalls = %d, want 5", *execCalls)
	}

	// The 3rd consecutive miss after the hit executes and latches the prefix.
	third := r.ExecuteCall(ctx, nil, readMissCall("c5", "pkg/a/m5.go"))
	if !third.IsError || third.Rejected {
		t.Fatalf("3rd consecutive miss after hit: IsError=%v Rejected=%v, want IsError=true Rejected=false", third.IsError, third.Rejected)
	}
	fourth := r.ExecuteCall(ctx, nil, readMissCall("c6", "pkg/a/m6.go"))
	if !fourth.IsError || !fourth.Rejected {
		t.Fatalf("4th consecutive miss after hit: IsError=%v Rejected=%v, want IsError=true Rejected=true", fourth.IsError, fourth.Rejected)
	}
	if *execCalls != 6 {
		t.Fatalf("execCalls = %d, want 6", *execCalls)
	}
}

func TestReadMiss_NonNotExistErrorsIgnored(t *testing.T) {
	t.Parallel()
	errs := []error{
		fs.ErrPermission,
		syscall.EISDIR,
		ErrCompleteOutputExceedsLimit,
		errors.New("sandbox denied"),
		errors.New("binary file"),
	}
	idx := 0
	r, execCalls := newReadMissTestRegistry(t, func(_ string) (any, error) {
		err := errs[idx%len(errs)]
		idx++
		return "", err
	})

	ctx := context.Background()
	for i := range 6 {
		res := r.ExecuteCall(ctx, nil, readMissCall(fmt.Sprintf("e%d", i), fmt.Sprintf("pkg/a/file_%d.go", i)))
		if !res.IsError || res.Rejected {
			t.Fatalf("non-ENOENT call %d: IsError=%v Rejected=%v, want IsError=true Rejected=false", i, res.IsError, res.Rejected)
		}
	}
	if *execCalls != 6 {
		t.Fatalf("execCalls = %d, want 6", *execCalls)
	}
}

func TestReadMiss_LockstepNumberedBasenamesLatchAcrossDirs(t *testing.T) {
	t.Parallel()
	r, execCalls := newReadMissTestRegistry(t, func(path string) (any, error) {
		return "", fmt.Errorf("open %s: %w", path, fs.ErrNotExist)
	})

	ctx := context.Background()
	for i := 1; i <= 3; i++ {
		res := r.ExecuteCall(ctx, nil, readMissCall(fmt.Sprintf("n%d", i), fmt.Sprintf("d%d/00%d.md", i, i)))
		if !res.IsError || res.Rejected {
			t.Fatalf("numbered miss %d: IsError=%v Rejected=%v, want IsError=true Rejected=false", i, res.IsError, res.Rejected)
		}
	}
	res4 := r.ExecuteCall(ctx, nil, readMissCall("n4", "d4/004.md"))
	if !res4.IsError || !res4.Rejected {
		t.Fatalf("4th lockstep numbered miss: IsError=%v Rejected=%v, want IsError=true Rejected=true", res4.IsError, res4.Rejected)
	}
	if *execCalls != 3 {
		t.Fatalf("execCalls = %d, want 3", *execCalls)
	}
	// Finding 3: cross-directory stem latch must not force-latch d3/ for unrelated filenames.
	unrelated := r.ExecuteCall(ctx, nil, readMissCall("n_readme", "d3/README.md"))
	if unrelated.Rejected {
		t.Fatalf("d3/README.md after cross-dir stem latch: Rejected=%v, want false", unrelated.Rejected)
	}
	if *execCalls != 4 {
		t.Fatalf("execCalls after d3/README.md = %d, want 4", *execCalls)
	}

	// Round 2 Finding 1: discovering d4/004.md via glob clears the matching stem latch.
	globD4, _ := json.Marshal(map[string]any{"pattern": "found_d4", "path": "d4"})
	r.ExecuteCall(ctx, nil, llm.ToolCallData{ID: "g_d4", Name: "glob", Arguments: globD4, Type: "function"})
	afterStemGlob := r.ExecuteCall(ctx, nil, readMissCall("n4_after_glob", "d4/004.md"))
	if afterStemGlob.Rejected {
		t.Fatalf("d4/004.md after glob discovery: Rejected=%v, want false", afterStemGlob.Rejected)
	}

	// Out-of-order completion within a parallel wave (e.g. 002, 003, 001) still latches.
	r.ResetTurnState()
	*execCalls = 0
	for i, path := range []string{"d2/002.md", "d3/003.md", "d1/001.md"} {
		res := r.ExecuteCall(ctx, nil, readMissCall(fmt.Sprintf("o%d", i), path))
		if !res.IsError || res.Rejected {
			t.Fatalf("out-of-order miss %s: IsError=%v Rejected=%v, want IsError=true Rejected=false", path, res.IsError, res.Rejected)
		}
	}
	res4o := r.ExecuteCall(ctx, nil, readMissCall("o4", "d4/004.md"))
	if !res4o.IsError || !res4o.Rejected {
		t.Fatalf("4th after out-of-order lockstep misses: IsError=%v Rejected=%v, want IsError=true Rejected=true", res4o.IsError, res4o.Rejected)
	}
}

func TestReadMiss_LRUBoundsAndWaveSplit(t *testing.T) {
	t.Parallel()
	r, execCalls := newReadMissTestRegistry(t, func(path string) (any, error) {
		return "", fmt.Errorf("open %s: %w", path, fs.ErrNotExist)
	})

	// Latch 10 distinct directories (exceeding the 8-slot LRU cap); ensure no panic and bounded slots.
	ctx := context.Background()
	for d := range 10 {
		for m := range 3 {
			res := r.ExecuteCall(ctx, nil, readMissCall(fmt.Sprintf("d%d_%d", d, m), fmt.Sprintf("dir%d/f%d.go", d, m)))
			if !res.IsError || res.Rejected {
				t.Fatalf("dir%d miss %d: IsError=%v Rejected=%v", d, m, res.IsError, res.Rejected)
			}
		}
	}
	r.ResetTurnState()
	*execCalls = 0

	// 15 parallel read_file calls in docs/adr plus 1 glob call.
	calls := make([]llm.ToolCallData, 0, 16)
	batch := make([]int, 0, 16)
	calls = append(calls, llm.ToolCallData{ID: "g0", Name: "glob", Arguments: json.RawMessage(`{"pattern":"*.md"}`), Type: "function"})
	batch = append(batch, 0)
	for i := 1; i <= 15; i++ {
		calls = append(calls, readMissCall(fmt.Sprintf("r%d", i), fmt.Sprintf("docs/adr/%04d-%c.md", 400+i, rune('a'+i-1))))
		batch = append(batch, i)
	}

	wave1, deferred := r.SplitReadMissWave(nil, calls, batch)
	if len(wave1) != 4 || len(deferred) != 12 {
		t.Fatalf("wave1=%d deferred=%d, want 4 and 12", len(wave1), len(deferred))
	}
	for _, idx := range wave1 {
		r.ExecuteCall(ctx, nil, calls[idx])
	}
	// After wave 1, glob + 3 read_file misses ran; docs/adr is now latched.
	if *execCalls != 3 {
		t.Fatalf("execCalls after wave1 = %d, want 3", *execCalls)
	}

	wave2, deferred2 := r.SplitReadMissWave(nil, calls, deferred)
	if len(wave2) != 12 || len(deferred2) != 0 {
		t.Fatalf("wave2=%d deferred2=%d, want 12 and 0", len(wave2), len(deferred2))
	}
	for _, idx := range wave2 {
		res := r.ExecuteCall(ctx, nil, calls[idx])
		if !res.IsError || !res.Rejected {
			t.Fatalf("wave2 call %d: IsError=%v Rejected=%v, want IsError=true Rejected=true", idx, res.IsError, res.Rejected)
		}
	}
	if *execCalls != 3 {
		t.Fatalf("execCalls after wave2 = %d, want 3", *execCalls)
	}

	// Round 3 Finding 3: when discovery (list_dir/glob) shares a batch with reads in
	// a latched directory, latched reads must be deferred behind the discovery wave
	// so discovery cannot clear the latch mid-wave and let >3 misses execute.
	mixedCalls := make([]llm.ToolCallData, 0, 10)
	mixedBatch := make([]int, 0, 10)
	ldArgs, _ := json.Marshal(map[string]any{"path": "docs/adr"})
	mixedCalls = append(mixedCalls, llm.ToolCallData{ID: "ld", Name: "list_dir", Arguments: ldArgs, Type: "function"})
	mixedBatch = append(mixedBatch, 0)
	for i := 1; i <= 9; i++ {
		mixedCalls = append(mixedCalls, readMissCall(fmt.Sprintf("m%d", i), fmt.Sprintf("docs/adr/g%d.md", i)))
		mixedBatch = append(mixedBatch, i)
	}
	mixedWave1, mixedDeferred := r.SplitReadMissWave(nil, mixedCalls, mixedBatch)
	if len(mixedWave1) != 1 || len(mixedDeferred) != 9 {
		t.Fatalf("discovery+latched-reads wave1=%d deferred=%d, want 1 and 9", len(mixedWave1), len(mixedDeferred))
	}

	// Round 4 Finding 2: alias-form calls ("path") in an unlatched directory must
	// still be charged against the wave budget rather than bypassing wave splitting.
	aliasCalls := make([]llm.ToolCallData, 0, 10)
	aliasBatch := make([]int, 0, 10)
	for i := 1; i <= 10; i++ {
		args, _ := json.Marshal(map[string]any{"path": fmt.Sprintf("alias_dir/f%d.md", i)})
		aliasCalls = append(aliasCalls, llm.ToolCallData{ID: fmt.Sprintf("a%d", i), Name: "read_file", Arguments: args, Type: "function"})
		aliasBatch = append(aliasBatch, i-1)
	}
	aliasWave, aliasDeferred := r.SplitReadMissWave(nil, aliasCalls, aliasBatch)
	if len(aliasWave) != 3 || len(aliasDeferred) != 7 {
		t.Fatalf("alias-form wave=%d deferred=%d, want 3 and 7", len(aliasWave), len(aliasDeferred))
	}
}
