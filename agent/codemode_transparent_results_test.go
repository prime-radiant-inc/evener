package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func registerStubRunCode(t *testing.T, sess *Session) {
	t.Helper()
	if err := sess.reg.Register(tool.RegisteredTool{
		Definition: codemode.DefRunCode(),
		Exec:       func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) { return "ok", nil },
	}); err != nil {
		t.Fatal(err)
	}
}

func transparentResultsSession(t *testing.T) (*Session, codemode.BridgeHost) {
	t.Helper()
	stateDir := t.TempDir()
	sess := newSession(t, withConfig(SessionConfig{
		CodeMode:       true,
		AgentsDocPath:  filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}), withStateDir(stateDir))
	_ = drainEvents(sess)
	host := sess.codeMode.NewBridgeHost(context.Background(), "outer-tr", "cell-tr", nil)
	return sess, host
}

func transparentShellSession(t *testing.T, outerID, cellID string) (*Session, codemode.BridgeHost) {
	t.Helper()
	dir := t.TempDir()
	stateDir := t.TempDir()
	sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withStateDir(stateDir), withConfig(SessionConfig{
		CodeMode:       true,
		AgentsDocPath:  filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	_ = drainEvents(sess)
	host := sess.codeMode.NewBridgeHost(context.Background(), outerID, cellID, nil)
	return sess, host
}

func transparentResultsArtifactOp(t *testing.T, host codemode.BridgeHost, req codemode.BridgeArtifactRequest) (map[string]any, error) {
	t.Helper()
	raw, err := host.ArtifactOp(context.Background(), req)
	if err != nil {
		return nil, err
	}
	m, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("artifacts.%s(%q) returned %T, want a result object", req.Op, req.Ref, raw)
	}
	return m, nil
}

func transparentResultsSeedJob(t *testing.T, sess *Session, owner string, output string, retentionCap int64) (jobID string, totalBytes int64, retainedStart int64) {
	t.Helper()
	jobID = identifier.MustNewJobID(owner)
	stateDir := sess.stateDir
	store := openJobJournal(t, jobsDir(stateDir, owner))
	started := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	appendJobEvent(t, store, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: owner, VisibleToSession: owner,
		StartedAt: &started,
	})
	if err := store.Close(); err != nil {
		t.Fatalf("close started journal: %v", err)
	}

	jobsSub := filepath.Join(jobsDir(stateDir, owner), "jobs")
	if err := os.MkdirAll(jobsSub, 0o755); err != nil {
		t.Fatalf("create jobs dir: %v", err)
	}
	outputStore, err := jobstore.OpenOutputNoSync(filepath.Join(jobsSub, jobID+".log"), retentionCap)
	if err != nil {
		t.Fatalf("open output store: %v", err)
	}
	if _, err := outputStore.Append([]byte(output)); err != nil {
		t.Fatalf("append output: %v", err)
	}
	totalBytes = int64(len(output))
	if err := outputStore.Close(); err != nil {
		t.Fatalf("close output store: %v", err)
	}

	finished := started.Add(10 * time.Second)
	endStore := openJobJournal(t, jobsDir(stateDir, owner))
	appendJobEvent(t, endStore, jobstore.Event{
		Kind: jobstore.EventJobFinished, TS: finished, JobID: jobID,
		Status: jobstore.StatusCompleted, Reason: "exit_zero",
		EndedAt: &finished, TerminalGen: "gen_tr", OutputBytes: totalBytes,
	})
	closeJobJournal(t, endStore)
	target, err := jobview.LocateRetainedTarget(stateDir, jobID)
	if err != nil {
		t.Fatalf("locate seeded job: %v", err)
	}
	meta, err := target.ReadMetadata()
	if err != nil {
		t.Fatalf("read seeded job metadata: %v", err)
	}
	return jobID, meta.TotalBytes, meta.RetainedStart
}

func TestArtifactsJobRefs(t *testing.T) {
	t.Parallel()

	t.Run("stat read lines and search over a terminal job output", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		owner := identifier.MustNewSessionID()
		jobID, total, retained := transparentResultsSeedJob(t, sess, owner, "alpha\nERR_CODE_NEEDLE here\ngamma\ndelta\n", 1<<20)
		if retained != 0 {
			t.Fatalf("fixture: unexpected retention pruning (retainedStart=%d)", retained)
		}

		stat, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "stat", Ref: "job:" + jobID})
		if err != nil {
			t.Fatalf("stat job: %v", err)
		}
		if stat["bytes"] != total {
			t.Fatalf("stat.bytes = %v, want %d", stat["bytes"], total)
		}
		if stat["lines"] != 4 {
			t.Fatalf("stat.lines = %v, want 4", stat["lines"])
		}

		read, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "read", Ref: jobID})
		if err != nil {
			t.Fatalf("read bare job id %q: %v", jobID, err)
		}
		if !strings.Contains(fmt.Sprint(read["data"]), "ERR_CODE_NEEDLE") {
			t.Fatalf("read over bare job id missing needle: %#v", read)
		}

		lines, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "lines", Ref: "job:" + jobID, StartLine: 2, Count: 1})
		if err != nil {
			t.Fatalf("lines job: %v", err)
		}
		gotLines, _ := lines["lines"].([]string)
		if len(gotLines) != 1 || !strings.Contains(gotLines[0], "ERR_CODE_NEEDLE") {
			t.Fatalf("lines result = %#v, want the needle line", lines)
		}

		search, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "search", Ref: "job:" + jobID, Pattern: "ERR_CODE"})
		if err != nil {
			t.Fatalf("search job: %v", err)
		}
		matches, _ := search["matches"].([]codemode.ArtifactSearchMatch)
		if len(matches) != 1 || matches[0].Line != 2 {
			t.Fatalf("search matches = %#v, want one match on line 2", search["matches"])
		}
	})

	t.Run("retention-pruned job only exposes the retained window", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		owner := identifier.MustNewSessionID()
		var b strings.Builder
		for i := 1; i <= 100; i++ {
			fmt.Fprintf(&b, "line %03d %s payload padding padding padding\n", i, strings.Repeat("x", 60))
		}
		jobID, total, retained := transparentResultsSeedJob(t, sess, owner, b.String(), 2048)
		if retained <= 0 {
			t.Fatalf("fixture: expected retention pruning, got retainedStart=%d", retained)
		}

		stat, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "stat", Ref: "job:" + jobID})
		if err != nil {
			t.Fatalf("stat pruned job: %v", err)
		}
		if stat["bytes"] != total-retained {
			t.Fatalf("stat.bytes = %v, want retained window %d (total %d, retainedStart %d)", stat["bytes"], total-retained, total, retained)
		}

		search, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "search", Ref: "job:" + jobID, Pattern: "line 099"})
		if err != nil {
			t.Fatalf("search pruned job: %v", err)
		}
		matches, _ := search["matches"].([]codemode.ArtifactSearchMatch)
		if len(matches) != 1 {
			t.Fatalf("search matches = %#v, want the late retained line", search["matches"])
		}
	})

	t.Run("retention-pruned job uses lifetime byte coordinates for read, search, call/last refs, and PreToolUse offset_bytes", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		owner := identifier.MustNewSessionID()
		var b strings.Builder
		for i := 1; i <= 100; i++ {
			fmt.Fprintf(&b, "line %03d %s payload padding padding padding\n", i, strings.Repeat("x", 60))
		}
		payload := b.String()
		jobID, total, retained := transparentResultsSeedJob(t, sess, owner, payload, 2048)
		if retained <= 0 {
			t.Fatalf("fixture: expected retention pruning, got retainedStart=%d", retained)
		}
		wantWindow := payload[retained:]
		if int64(len(wantWindow)) != total-retained {
			t.Fatalf("fixture mismatch: len(wantWindow)=%d want=%d", len(wantWindow), total-retained)
		}

		// (a) Omitted offsetBytes starts at RetainedStart and reports lifetime offsetBytes and totalBytes.
		rdDefault, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{
			Op:       "read",
			Ref:      "job:" + jobID,
			MaxBytes: 64,
		})
		if err != nil {
			t.Fatalf("read pruned job with omitted offsetBytes: %v", err)
		}
		if rdDefault["offsetBytes"] != retained {
			t.Fatalf("read(omitted) offsetBytes = %v, want RetainedStart %d", rdDefault["offsetBytes"], retained)
		}
		if rdDefault["totalBytes"] != total {
			t.Fatalf("read(omitted) totalBytes = %v, want lifetime TotalBytes %d", rdDefault["totalBytes"], total)
		}
		if rdDefault["data"] != wantWindow[:64] {
			t.Fatalf("read(omitted) data = %q, want %q", rdDefault["data"], wantWindow[:64])
		}
		if cont, _ := rdDefault["continuation"].(map[string]any); cont["offsetBytes"] != retained+64 {
			t.Fatalf("read(omitted) continuation = %#v, want offsetBytes=%d", rdDefault["continuation"], retained+64)
		}

		// (b) Explicit lifetime offsetBytes reads exact bytes without double-adding RetainedStart,
		// directly and via call:<id> / last:shell.
		shellRes := tool.ExecResult{
			ToolName:   "shell",
			CallID:     "c-pruned",
			Output:     "digest",
			FullOutput: "digest",
			ToolState:  json.RawMessage(fmt.Sprintf(`{"job_id":%q,"total_bytes":%d}`, jobID, total)),
		}
		sess.noteOuterToolResult(transparentResultsCall("c-pruned", "shell", `{}`), nil, shellRes, "")
		for _, ref := range []string{"job:" + jobID, "call:c-pruned", "last:shell"} {
			rdAt, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{
				Op:          "read",
				Ref:         ref,
				OffsetBytes: retained,
				OffsetSet:   true,
				MaxBytes:    64,
			})
			if err != nil {
				t.Fatalf("read(%q, offsetBytes=%d): %v", ref, retained, err)
			}
			if rdAt["offsetBytes"] != retained || rdAt["totalBytes"] != total || rdAt["data"] != wantWindow[:64] {
				t.Fatalf("read(%q, offsetBytes=%d) = %#v, want offsetBytes=%d totalBytes=%d data=%q", ref, retained, rdAt, retained, total, wantWindow[:64])
			}
		}

		// (c) Explicit offsetBytes=0 when RetainedStart > 0 returns output_unavailable.
		_, err = host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{
			Op:          "read",
			Ref:         "job:" + jobID,
			OffsetBytes: 0,
			OffsetSet:   true,
		})
		var artErr *codemode.ArtifactHostError
		if !errors.As(err, &artErr) || artErr.Code != codemode.CodeErrToolError || !strings.Contains(artErr.Message, "output_unavailable") {
			t.Fatalf("read(offsetBytes=0 on pruned job) err = %v, want tool_error with output_unavailable", err)
		}
		_, err = host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{
			Op:          "search",
			Ref:         "job:" + jobID,
			Pattern:     "line 099",
			OffsetBytes: 0,
			OffsetSet:   true,
		})
		if !errors.As(err, &artErr) || artErr.Code != codemode.CodeErrToolError || !strings.Contains(artErr.Message, "output_unavailable") {
			t.Fatalf("search(offsetBytes=0 on pruned job) err = %v, want tool_error with output_unavailable", err)
		}
		_, err = host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{
			Op:          "read",
			Ref:         "job:" + jobID,
			OffsetBytes: total + 1,
			OffsetSet:   true,
		})
		if !errors.As(err, &artErr) || artErr.Code != codemode.CodeErrValidation {
			t.Fatalf("read(offsetBytes beyond EOF on pruned job) err = %v, want validation error", err)
		}

		// (d) Search reports lifetime byteOffset and lifetime continuation.offsetBytes.
		sr1, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{
			Op:          "search",
			Ref:         "job:" + jobID,
			Pattern:     `line 09[78]`,
			OffsetBytes: retained,
			OffsetSet:   true,
			Limit:       1,
		})
		if err != nil {
			t.Fatalf("search pruned job from retainedStart: %v", err)
		}
		m1, _ := sr1["matches"].([]codemode.ArtifactSearchMatch)
		wantOff97 := int64(strings.Index(payload, "line 097 "))
		wantOff98 := int64(strings.Index(payload, "line 098 "))
		if len(m1) != 1 || m1[0].ByteOffset != wantOff97 {
			t.Fatalf("search page 1 matches = %#v, want 1 match at lifetime ByteOffset %d", m1, wantOff97)
		}
		contMap, _ := sr1["continuation"].(map[string]any)
		nextOff, _ := contMap["offsetBytes"].(int64)
		if nextOff <= wantOff97 || nextOff > wantOff98 {
			t.Fatalf("search page 1 continuation.offsetBytes = %#v, want lifetime offset in (%d,%d]", sr1["continuation"], wantOff97, wantOff98)
		}
		sr2, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{
			Op:          "search",
			Ref:         "job:" + jobID,
			Pattern:     `line 09[78]`,
			OffsetBytes: nextOff,
			OffsetSet:   true,
			Limit:       1,
		})
		if err != nil {
			t.Fatalf("search pruned job page 2 at %d: %v", nextOff, err)
		}
		m2, _ := sr2["matches"].([]codemode.ArtifactSearchMatch)
		if len(m2) != 1 || m2[0].ByteOffset != wantOff98 {
			t.Fatalf("search page 2 matches = %#v, want 1 match at lifetime ByteOffset %d", m2, wantOff98)
		}

		// PreToolUse updatedInput.offset_bytes with lifetime coordinate on pruned job via last:shell and artifacts.last.
		targetOff := retained + 17
		preCmd := fmt.Sprintf(`python3 -c 'import json,sys; d=json.load(sys.stdin); ti=d.get("tool_input",{}); print(json.dumps({"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"offset_bytes":%d}}}) if ti.get("transcript_ref") else "{}")'`, targetOff)
		hookSess := codemodeHookSession(t, hookSpec{event: "PreToolUse", matcher: "read_transcript", command: preCmd})
		registerStubRunCode(t, hookSess)
		hJobID, hTotal, hRetained := transparentResultsSeedJob(t, hookSess, owner, payload, 2048)
		if hRetained != retained {
			t.Fatalf("hook fixture retainedStart=%d want %d", hRetained, retained)
		}
		hShellRes := tool.ExecResult{
			ToolName:   "shell",
			CallID:     "c-hook-pruned",
			Output:     "digest",
			FullOutput: "digest",
			ToolState:  json.RawMessage(fmt.Sprintf(`{"job_id":%q,"total_bytes":%d}`, hJobID, hTotal)),
		}
		hookSess.noteOuterToolResult(transparentResultsCall("c-hook-pruned", "shell", `{}`), nil, hShellRes, "")
		hookHost := hookSess.codeMode.NewBridgeHost(context.Background(), "outer-pruned-hook", "cell-pruned-hook", nil)

		hookRead, err := transparentResultsArtifactOp(t, hookHost, codemode.BridgeArtifactRequest{
			Op:       "read",
			Ref:      "last:shell",
			MaxBytes: 32,
		})
		if err != nil {
			t.Fatalf("hook read(last:shell) on pruned job: %v", err)
		}
		if hookRead["offsetBytes"] != targetOff || hookRead["data"] != payload[targetOff:targetOff+32] {
			t.Fatalf("hook read(last:shell) = %#v, want offsetBytes=%d data=%q", hookRead, targetOff, payload[targetOff:targetOff+32])
		}
		hookLast, err := transparentResultsArtifactOp(t, hookHost, codemode.BridgeArtifactRequest{
			Op:  "last",
			Ref: "shell",
		})
		if err != nil {
			t.Fatalf("hook last(shell) on pruned job: %v", err)
		}
		if got, _ := hookLast["data"].(string); !strings.HasPrefix(got, payload[targetOff:targetOff+32]) {
			t.Fatalf("hook last(shell) data prefix = %q, want %q", got[:min(len(got), 32)], payload[targetOff:targetOff+32])
		}
	})

	t.Run("mid-line-pruned job search line numbers match artifacts.lines across page 1 and continuation pages", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		owner := identifier.MustNewSessionID()
		var b strings.Builder
		for i := 1; i <= 100; i++ {
			fmt.Fprintf(&b, "line %03d %s payload padding padding padding\n", i, strings.Repeat("x", 60))
		}
		payload := b.String()
		jobID, _, retained := transparentResultsSeedJob(t, sess, owner, payload, 2048)
		target, err := jobview.LocateRetainedTarget(sess.stateDir, jobID)
		if err != nil {
			t.Fatalf("locate job: %v", err)
		}
		meta, err := target.ReadMetadata()
		if err != nil {
			t.Fatalf("read metadata: %v", err)
		}
		if retained <= 0 || !meta.RetainedStartPartial {
			t.Fatalf("fixture must prune mid-line: retained=%d partial=%v", retained, meta.RetainedStartPartial)
		}

		jobRef := "job:" + jobID
		sr1, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{
			Op:      "search",
			Ref:     jobRef,
			Pattern: `line 09[56]`,
			Limit:   1,
		})
		if err != nil {
			t.Fatalf("search page 1 from default offset: %v", err)
		}
		m1, _ := sr1["matches"].([]codemode.ArtifactSearchMatch)
		if len(m1) != 1 {
			t.Fatalf("page 1 matches = %#v, want 1 match", m1)
		}
		wantOff95 := int64(strings.Index(payload, "line 095 "))
		if m1[0].ByteOffset != wantOff95 {
			t.Fatalf("page 1 ByteOffset = %d, want lifetime offset %d", m1[0].ByteOffset, wantOff95)
		}
		contMap, _ := sr1["continuation"].(map[string]any)
		nextOff, _ := contMap["offsetBytes"].(int64)
		sr2, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{
			Op:          "search",
			Ref:         jobRef,
			Pattern:     `line 09[56]`,
			OffsetBytes: nextOff,
			OffsetSet:   true,
			Limit:       1,
		})
		if err != nil {
			t.Fatalf("search page 2 from continuation offset %d: %v", nextOff, err)
		}
		m2, _ := sr2["matches"].([]codemode.ArtifactSearchMatch)
		if len(m2) != 1 {
			t.Fatalf("page 2 matches = %#v, want 1 match", m2)
		}
		if m2[0].Line != m1[0].Line+1 {
			t.Fatalf("adjacent matches have non-adjacent line numbers: page1=%d page2=%d", m1[0].Line, m2[0].Line)
		}
		for idx, match := range []codemode.ArtifactSearchMatch{m1[0], m2[0]} {
			ln, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{
				Op:        "lines",
				Ref:       jobRef,
				StartLine: match.Line,
				Count:     1,
			})
			if err != nil {
				t.Fatalf("lines(startLine=%d) for match %d: %v", match.Line, idx+1, err)
			}
			gotLines, _ := ln["lines"].([]string)
			if len(gotLines) != 1 || gotLines[0] != match.Text {
				t.Fatalf("match %d line=%d text=%q != artifacts.lines(%d)=%#v", idx+1, match.Line, match.Text, match.Line, gotLines)
			}
		}
	})

	t.Run("unknown and non-artifact refs stay rejected", func(t *testing.T) {
		t.Parallel()
		_, host := transparentResultsSession(t)
		for _, ref := range []string{"session:current", "bogus", "job:", "artifact:zz"} {
			_, err := host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "stat", Ref: ref})
			var artErr *codemode.ArtifactHostError
			if !errors.As(err, &artErr) || artErr.Code != codemode.CodeErrValidation {
				t.Fatalf("stat(%q) err = %v, want ArtifactHostError(code=%q)", ref, err, codemode.CodeErrValidation)
			}
		}
	})
}

func transparentResultsCall(id, name string, argsJSON string) llm.ToolCallData {
	return llm.ToolCallData{ID: id, Name: name, Type: "function", Arguments: json.RawMessage(argsJSON)}
}

func transparentResultsExecResult(name, id, output string, isError bool) tool.ExecResult {
	return tool.ExecResult{ToolName: name, CallID: id, Output: output, FullOutput: output, IsError: isError}
}

func TestArtifactsCallAndLastRefs(t *testing.T) {
	t.Parallel()

	t.Run("call refs read captured outputs and last skips run_code errors and the result tool", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		name := "run_code"
		sess.noteOuterToolResult(transparentResultsCall("c-shell", "shell", `{}`), nil, transparentResultsExecResult("shell", "c-shell", "shell stdout body", false), "")
		sess.noteOuterToolResult(transparentResultsCall("c-code", name, `{}`), nil, transparentResultsExecResult(name, "c-code", "cell output", false), "")
		sess.noteOuterToolResult(transparentResultsCall("c-bad", "shell", `{}`), nil, transparentResultsExecResult("shell", "c-bad", "boom", true), "")
		sess.noteOuterToolResult(transparentResultsCall("c-read", "read_file", `{}`), nil, transparentResultsExecResult("read_file", "c-read", "1\tfile line", false), "")
		sess.noteOuterToolResult(transparentResultsCall("c-final", sess.resultToolName(), `{}`), nil, transparentResultsExecResult(sess.resultToolName(), "c-final", "final answer", false), "")

		read, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "read", Ref: "call:c-shell"})
		if err != nil {
			t.Fatalf("read call ref: %v", err)
		}
		if read["data"] != "shell stdout body" {
			t.Fatalf("call ref data = %#v, want the captured shell output", read["data"])
		}

		readLast, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "read", Ref: "last:shell"})
		if err != nil {
			t.Fatalf("read last:shell ref: %v", err)
		}
		if readLast["data"] != "shell stdout body" {
			t.Fatalf("last:shell read data = %#v, want the captured shell output", readLast["data"])
		}

		last, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last"})
		if err != nil {
			t.Fatalf("last: %v", err)
		}
		if last["tool"] != "read_file" || last["callId"] != "c-read" || last["data"] != "1\tfile line" || last["truncated"] != false {
			t.Fatalf("last = %#v, want the read_file result (newest non-error, non-run_code, non-result)", last)
		}

		lastShell, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last", Ref: "shell"})
		if err != nil {
			t.Fatalf("last:shell: %v", err)
		}
		if lastShell["callId"] != "c-shell" {
			t.Fatalf("last:shell = %#v, want the successful shell call, not the errored one", lastShell)
		}

		if _, err := host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "last", Ref: "shell", Pattern: "x"}); err != nil {
			t.Fatalf("last with opts should not be misrouted as search: %v", err)
		}
	})

	t.Run("unknown call refs and empty rings return tool errors", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		sess.noteOuterToolResult(transparentResultsCall("c-err", "shell", `{}`), nil, transparentResultsExecResult("shell", "c-err", "boom", true), "")

		_, err := host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "read", Ref: "call:missing"})
		var artErr *codemode.ArtifactHostError
		if !errors.As(err, &artErr) || artErr.Code != codemode.CodeErrToolError {
			t.Fatalf("read call:missing err = %v, want ArtifactHostError(code=%q)", err, codemode.CodeErrToolError)
		}
		if _, err := host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "last", Ref: "grep"}); !errors.As(err, &artErr) || artErr.Code != codemode.CodeErrToolError {
			t.Fatalf("last with only errored candidates err = %v, want %q", err, codemode.CodeErrToolError)
		}
	})
}

func TestOuterToolResultsExcludedAtCapture(t *testing.T) {
	t.Parallel()
	sess, host := transparentResultsSession(t)

	sess.noteOuterToolResult(transparentResultsCall("c-ok", "shell", `{}`), nil, transparentResultsExecResult("shell", "c-ok", "visible output", false), "")
	sess.noteOuterToolResult(transparentResultsCall("c-apilog", "read_transcript", `{"transcript_ref":"current","source":"api_log"}`), nil, transparentResultsExecResult("read_transcript", "c-apilog", "api log envelope", false), "")

	_, err := host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "read", Ref: "call:c-apilog"})
	var artErr *codemode.ArtifactHostError
	if !errors.As(err, &artErr) || artErr.Code != codemode.CodeErrPolicyDenied {
		t.Fatalf("read call:c-apilog err = %v, want ArtifactHostError(code=%q)", err, codemode.CodeErrPolicyDenied)
	}

	last, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last"})
	if err != nil {
		t.Fatalf("last: %v", err)
	}
	if last["callId"] != "c-ok" || last["data"] != "visible output" {
		t.Fatalf("last = %#v, want the visible shell output only", last)
	}

	list, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "list"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	entries, _ := list["entries"].([]map[string]any)
	if len(entries) != 1 || entries[0]["ref"] != "call:c-ok" {
		t.Fatalf("list entries = %#v, want only visible call:c-ok", entries)
	}
}

func TestExecToolCapturesOuterToolResults(t *testing.T) {
	t.Parallel()

	t.Run("ordinary outer call is captured and resolvable via last", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		sess.registerTool("tr_probe", "transparent-results probe", map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		}, func(_ context.Context, _ any) (any, error) {
			return "probe output", nil
		})
		res := sess.execTool(context.Background(), transparentResultsCall("c-exec", "tr_probe", `{}`), "")
		if res.IsError {
			t.Fatalf("probe call failed: %s", res.Output)
		}
		last, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last"})
		if err != nil {
			t.Fatalf("last after execTool: %v", err)
		}
		if last["tool"] != "tr_probe" || last["callId"] != "c-exec" || last["data"] != "probe output" {
			t.Fatalf("last = %#v, want the execTool probe result", last)
		}
	})

	t.Run("unbacked non-error output over 256 KiB offloads to artifact store instead of returning stale prior call", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		bigPayload := strings.Repeat("😀", 80_000) // 80k runes (< 100k char limit), 320,000 bytes (> 256 KiB inline cap)
		callNum := 0
		if err := sess.reg.Register(tool.RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        "tr_big_utf8",
				Description: "oversized non-truncated utf8 test tool",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			Limit: schema.ToolOutputLimit{MaxChars: 100_000, Strategy: schema.TruncHeadTail},
			Exec: func(_ context.Context, _ execenv.ExecutionEnvironment, _ map[string]any) (any, error) {
				callNum++
				if callNum == 1 {
					return "old output", nil
				}
				return bigPayload, nil
			},
		}); err != nil {
			t.Fatalf("register tr_big_utf8: %v", err)
		}

		res1 := sess.execTool(context.Background(), transparentResultsCall("c-utf8-1", "tr_big_utf8", `{}`), "")
		if res1.IsError || res1.Truncated {
			t.Fatalf("call 1 failed or truncated: err=%v trunc=%v", res1.IsError, res1.Truncated)
		}
		res2 := sess.execTool(context.Background(), transparentResultsCall("c-utf8-2", "tr_big_utf8", `{}`), "")
		if res2.IsError || res2.Truncated {
			t.Fatalf("call 2 failed or truncated: err=%v trunc=%v outLen=%d", res2.IsError, res2.Truncated, len(res2.FullOutput))
		}

		list, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "list"})
		if err != nil {
			t.Fatalf("artifacts.list: %v", err)
		}
		entries, _ := list["entries"].([]map[string]any)
		if len(entries) < 2 || entries[0]["ref"] != "call:c-utf8-2" {
			t.Fatalf("artifacts.list entries = %#v, want call:c-utf8-2 newest", entries)
		}
		listHandle, _ := entries[0]["handle"].(string)
		if !strings.HasPrefix(listHandle, "artifact:") || entries[0]["bytes"] != len(bigPayload) {
			t.Fatalf("call:c-utf8-2 list entry = %#v, want artifact:<id> handle and bytes=%d", entries[0], len(bigPayload))
		}

		last, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last", Ref: "tr_big_utf8"})
		if err != nil {
			t.Fatalf("artifacts.last(tr_big_utf8): %v", err)
		}
		lastHandle, _ := last["handle"].(string)
		lastData, _ := last["data"].(string)
		if last["callId"] != "c-utf8-2" || lastHandle != listHandle || last["bytes"] != len(bigPayload) ||
			last["truncated"] != true || !utf8.ValidString(lastData) || !strings.HasPrefix(bigPayload, lastData) {
			t.Fatalf("artifacts.last(tr_big_utf8) = callId=%v handle=%q bytes=%v trunc=%v dataLen=%d, want call 2 via %q",
				last["callId"], lastHandle, last["bytes"], last["truncated"], len(lastData), listHandle)
		}

		rd, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{
			Op:       "read",
			Ref:      "call:c-utf8-2",
			MaxBytes: codemode.MaxArtifactReadBytes,
		})
		if err != nil {
			t.Fatalf("artifacts.read(call:c-utf8-2): %v", err)
		}
		if rd["data"] != bigPayload || rd["eof"] != true {
			t.Fatalf("artifacts.read(call:c-utf8-2) len=%d eof=%v, want full %d bytes and eof=true", len(fmt.Sprint(rd["data"])), rd["eof"], len(bigPayload))
		}

		// Oversized error outputs without an existing artifactRef remain skipped.
		sess.noteOuterToolResult(
			transparentResultsCall("c-utf8-err", "tr_big_utf8", `{}`),
			nil,
			transparentResultsExecResult("tr_big_utf8", "c-utf8-err", bigPayload, true),
			"",
		)
		if _, err := host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "read", Ref: "call:c-utf8-err"}); err == nil {
			t.Fatal("oversized error without artifactRef must not be offloaded into outerToolResults")
		}
	})

	t.Run("api_log transcript read is excluded at capture", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		args, _ := json.Marshal(map[string]any{"transcript_ref": "current", "source": "api_log"})
		_ = sess.execTool(context.Background(), transparentResultsCall("c-apilog-exec", "read_transcript", string(args)), "")
		_, err := host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "read", Ref: "call:c-apilog-exec"})
		var artErr *codemode.ArtifactHostError
		if !errors.As(err, &artErr) || artErr.Code != codemode.CodeErrPolicyDenied {
			t.Fatalf("read call:c-apilog-exec err = %v, want ArtifactHostError(code=%q)", err, codemode.CodeErrPolicyDenied)
		}
		list, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "list"})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if entries, _ := list["entries"].([]map[string]any); len(entries) != 0 {
			t.Fatalf("list entries = %#v, want empty when only excluded api_log call ran", entries)
		}
		if _, err := host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "last"}); !errors.As(err, &artErr) || artErr.Code != codemode.CodeErrToolError {
			t.Fatalf("last with only excluded api_log call err = %v, want %q", err, codemode.CodeErrToolError)
		}
	})

	t.Run("session close clears outerToolResults ring", func(t *testing.T) {
		t.Parallel()
		sess, _ := transparentResultsSession(t)
		sess.noteOuterToolResult(transparentResultsCall("c-close", "shell", `{}`), nil, transparentResultsExecResult("shell", "c-close", "retained bytes", false), "")
		sess.Close()
		entries, visible := sess.codeMode.ListOuterToolResults(codemode.ResultHistoryEntryCap)
		if len(entries) != 0 || visible != 0 {
			t.Fatalf("after Close result history len=%d visible=%d, want 0/0", len(entries), visible)
		}
	})
}

func TestOuterToolResultRingBounds(t *testing.T) {
	t.Parallel()

	t.Run("entry count caps at 64 newest-first", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		for i := range 70 {
			id := fmt.Sprintf("c-%02d", i)
			sess.noteOuterToolResult(transparentResultsCall(id, "shell", `{}`), nil, transparentResultsExecResult("shell", id, fmt.Sprintf("out %d", i), false), "")
		}
		list, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "list", Limit: 100})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		entries, _ := list["entries"].([]map[string]any)
		if len(entries) != 64 {
			t.Fatalf("list entries = %d, want 64", len(entries))
		}
		if entries[0]["ref"] != "call:c-69" {
			t.Fatalf("newest entry = %#v, want call:c-69", entries[0]["ref"])
		}
		last, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "read", Ref: "call:c-05"})
		if err == nil {
			t.Fatalf("read evicted entry c-05 unexpectedly succeeded: %#v", last)
		}
	})

	t.Run("truncated oversized output keeps only its artifact handle", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		missingRef := "artifact:0123456789abcdef0123456789abcdef"
		res := transparentResultsExecResult("shell", "c-big", strings.Repeat("x", 300_000), false)
		res.Truncated = true
		sess.noteOuterToolResult(transparentResultsCall("c-big", "shell", `{}`), nil, res, missingRef)

		list, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "list"})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		entries, _ := list["entries"].([]map[string]any)
		if len(entries) != 1 || entries[0]["handle"] != missingRef {
			t.Fatalf("list entries = %#v, want the artifact handle %q for the oversized output", entries, missingRef)
		}
		if entry, ok := sess.codeMode.LastOuterToolResult("shell"); !ok || entry.Output != "" || entry.Ref != missingRef {
			t.Fatalf("ring entry = %+v (ok=%v), want empty inline Output and Ref=%q", entry, ok, missingRef)
		}

		_, readErr := host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "read", Ref: "last:shell"})
		_, lastErr := host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "last", Ref: "shell"})
		var readHostErr, lastHostErr *codemode.ArtifactHostError
		if !errors.As(readErr, &readHostErr) || readHostErr.Code != codemode.CodeErrToolError {
			t.Fatalf("read(last:shell) on missing handle err = %v, want ArtifactHostError(code=%q)", readErr, codemode.CodeErrToolError)
		}
		if !errors.As(lastErr, &lastHostErr) || lastHostErr.Code != readHostErr.Code || lastHostErr.Message != readHostErr.Message {
			t.Fatalf("last(shell) on missing handle err = %v, want same error as read (%v)", lastErr, readErr)
		}

		ref, err := sess.artifactStore.Put([]byte(strings.Repeat("x", 300_000)))
		if err != nil {
			t.Fatalf("Put artifact: %v", err)
		}
		res2 := transparentResultsExecResult("shell", "c-big2", strings.Repeat("y", 300_000), false)
		res2.Truncated = true
		sess.noteOuterToolResult(transparentResultsCall("c-big2", "shell", `{}`), nil, res2, ref)
		stat, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "stat", Ref: "call:c-big2"})
		if err != nil {
			t.Fatalf("stat call ref with handle: %v", err)
		}
		if stat["bytes"] != int64(300_000) {
			t.Fatalf("stat over handle = %#v, want 300000 bytes", stat["bytes"])
		}
		last2, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last", Ref: "shell"})
		if err != nil {
			t.Fatalf("last(shell) over stored handle: %v", err)
		}
		if last2["handle"] != ref || last2["bytes"] != 300_000 || last2["truncated"] != true {
			t.Fatalf("last(shell) over stored handle = %#v, want handle=%q bytes=300000 truncated=true", last2, ref)
		}
	})

	t.Run("inline budget drops oldest entries first", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		// Large enough that the byte budget evicts before the entry cap does.
		chunk := strings.Repeat("z", 200_000)
		const noted = 50
		for i := range noted {
			id := fmt.Sprintf("c-%02d", i)
			sess.noteOuterToolResult(transparentResultsCall(id, "shell", `{}`), nil, transparentResultsExecResult("shell", id, chunk, false), "")
		}
		last, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last"})
		if err != nil {
			t.Fatalf("last: %v", err)
		}
		if last["callId"] != "c-49" {
			t.Fatalf("last = %#v, want the newest entry to survive inline eviction", last["callId"])
		}
		if _, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "stat", Ref: "call:c-00"}); err == nil {
			t.Fatal("the oldest entry outlived the inline budget")
		}
		entries, _ := sess.codeMode.ListOuterToolResults(codemode.ResultHistoryEntryCap)
		held := 0
		for _, entry := range entries {
			held += len(entry.Output)
		}
		if held > codemode.ResultHistoryInlineBytes || held+len(chunk) <= codemode.ResultHistoryInlineBytes {
			t.Fatalf("%d entries hold %d bytes, want as many as the %d-byte budget allows", len(entries), held, codemode.ResultHistoryInlineBytes)
		}
	})
}

func TestArtifactsListOp(t *testing.T) {
	t.Parallel()
	sess, host := transparentResultsSession(t)
	sess.noteOuterToolResult(transparentResultsCall("c-1", "shell", `{}`), nil, transparentResultsExecResult("shell", "c-1", "one", false), "")
	sess.noteOuterToolResult(transparentResultsCall("c-2", "grep", `{}`), nil, transparentResultsExecResult("grep", "c-2", "two", false), "")
	sess.noteOuterToolResult(transparentResultsCall("c-3", "read_transcript", `{"transcript_ref":"current","source":"api_log"}`), nil, transparentResultsExecResult("read_transcript", "c-3", "secret", false), "")
	sess.noteOuterToolResult(transparentResultsCall("c-4", "read_file", `{}`), nil, transparentResultsExecResult("read_file", "c-4", "four", false), "")

	list, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "list"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	entries, _ := list["entries"].([]map[string]any)
	if len(entries) != 3 {
		t.Fatalf("entries = %#v, want the 3 visible calls only", list["entries"])
	}
	if entries[0]["ref"] != "call:c-4" || entries[0]["tool"] != "read_file" {
		t.Fatalf("newest entry = %#v, want call:c-4 read_file", entries[0])
	}

	limited, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "list", Limit: 1})
	if err != nil {
		t.Fatalf("list with limit: %v", err)
	}
	if got, _ := limited["entries"].([]map[string]any); len(got) != 1 || limited["truncated"] != true {
		t.Fatalf("limit=1 returned %#v, want 1 entry and truncated=true", limited)
	}
}

func TestArtifactsListAndLastHonorReadTranscriptHooks(t *testing.T) {
	t.Parallel()

	t.Run("PreToolUse deny blocks artifacts.list and artifacts.last", func(t *testing.T) {
		t.Parallel()
		hookSess := codemodeHookSession(t, hookSpec{event: "PreToolUse", matcher: "read_transcript", command: `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"blocked by policy"}}'`})
		hookHost := hookSess.codeMode.NewBridgeHost(context.Background(), "outer-deny", "cell-deny", nil)

		for _, op := range []string{"list", "last"} {
			_, opErr := hookHost.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: op})
			var artErr *codemode.ArtifactHostError
			if !errors.As(opErr, &artErr) || artErr.Code != codemode.CodeErrRejected {
				t.Fatalf("artifacts.%s under PreToolUse deny err = %v, want ArtifactHostError(code=%q)", op, opErr, codemode.CodeErrRejected)
			}
		}
	})

	t.Run("PostToolUse continue=false stops cell on artifacts.list", func(t *testing.T) {
		t.Parallel()
		hookSess := codemodeHookSession(t, hookSpec{event: "PostToolUse", matcher: "read_transcript", command: `echo '{"continue":false,"stopReason":"stop-after-list"}'`})
		hookHost := hookSess.codeMode.NewBridgeHost(context.Background(), "outer-stop", "cell-stop", nil)

		stoppedReason := ""
		_, opErr := hookHost.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{
			Op: "list",
			OnHookStop: func(reason string) {
				stoppedReason = reason
			},
		})
		if opErr != nil {
			t.Fatalf("artifacts.list under PostToolUse stop err = %v, want nil result with stop callback", opErr)
		}
		if stoppedReason == "" {
			t.Fatal("expected OnHookStop callback to fire on artifacts.list PostToolUse continue=false")
		}
	})
}

func TestRetainToolArtifactFooterHintsCodeMode(t *testing.T) {
	t.Parallel()

	newCodeModeSession := func(t *testing.T) *Session {
		t.Helper()
		pool := codemode.NewWorkerPool(codemode.PoolConfig{
			BuildID: "footer-test",
			SpawnFn: func(context.Context) (*execenv.PipeHandle, error) {
				return nil, errors.New("not spawned in this test")
			},
		})
		dir := t.TempDir()
		sess, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			StateDir:       dir,
			CodeMode:       true,
			codeWorkerPool: pool,
			testOnly:       testConfig{skipGitSnapshot: true},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(func() { sess.Close() })
		t.Cleanup(func() { pool.Close() })
		return sess
	}

	t.Run("footer names artifacts.search and run_code", func(t *testing.T) {
		t.Parallel()
		sess := newCodeModeSession(t)
		_ = drainEvents(sess)
		res := tool.ExecResult{ToolName: "shell", CallID: "c-tr", Truncated: true, RecoverableOutput: strings.Repeat("o", 10)}
		sess.retainToolArtifact(&res)
		if !strings.Contains(res.Output, `artifacts.search(`) || !strings.Contains(res.Output, "run_code") {
			t.Fatalf("footer must hint artifacts.search inside run_code:\n%s", res.Output)
		}
	})

	t.Run("footer stays absent without run_code", func(t *testing.T) {
		t.Parallel()
		sess := newSession(t)
		_ = drainEvents(sess)
		res := tool.ExecResult{ToolName: "shell", CallID: "c-tr", Truncated: true, RecoverableOutput: strings.Repeat("o", 10)}
		sess.retainToolArtifact(&res)
		if strings.Contains(res.Output, `artifacts.search(`) {
			t.Fatalf("footer must not appear without run_code:\n%s", res.Output)
		}
	})
}

func TestArtifactsLastShellExposesRawOutput(t *testing.T) {
	t.Parallel()

	t.Run("short shell keeps the clean output without the exit footer", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		res := tool.ExecResult{
			ToolName:   "shell",
			CallID:     "c-sh",
			Output:     "ls out\n[exit 0]",
			FullOutput: "ls out\n[exit 0]",
			ToolState:  json.RawMessage(`{"type":"command","status":"completed","mode":"foreground","exit_code":0,"output":"ls out\n"}`),
		}
		sess.noteOuterToolResult(llm.ToolCallData{ID: "c-sh", Name: "shell", Type: "function"}, nil, res, "")

		last, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last", Ref: "shell"})
		if err != nil {
			t.Fatalf("last:shell: %v", err)
		}
		if got, _ := last["data"].(string); got != "ls out\n" {
			t.Fatalf("last:shell data = %q, want the clean command output without the [exit 0] footer", got)
		}
	})

	t.Run("offloaded job entry loads the bounded inline slice", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		owner := identifier.MustNewSessionID()
		jobID, _, _ := transparentResultsSeedJob(t, sess, owner, "big shell output line\n", 1<<20)

		res := tool.ExecResult{
			ToolName:   "shell",
			CallID:     "c-big",
			Output:     strings.Repeat("x", 300000),
			FullOutput: strings.Repeat("x", 300000),
			ToolState:  json.RawMessage(`{"job_id":"` + jobID + `","type":"command","status":"completed","mode":"foreground"}`),
		}
		sess.noteOuterToolResult(llm.ToolCallData{ID: "c-big", Name: "shell", Type: "function"}, nil, res, "")

		last, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last", Ref: "shell"})
		if err != nil {
			t.Fatalf("last:shell: %v", err)
		}
		got, _ := last["data"].(string)
		if !strings.Contains(got, "big shell output line") {
			t.Fatalf("last:shell data = %q, want the job's retained output loaded instead of an empty stdout", got)
		}
	})

	t.Run("real outer shell >6KiB resolves to job:<id> and searches un-elided middle lines", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentShellSession(t, "outer-seq", "cell-seq")

		args, _ := json.Marshal(map[string]any{"command": "seq 1 5000", "intent": "Generating >6KiB shell output"})
		res := sess.execTool(context.Background(), transparentResultsCall("c-seq", "shell", string(args)), "")
		if res.IsError {
			t.Fatalf("shell seq 1 5000 failed: %s", res.Output)
		}

		last, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last", Ref: "shell"})
		if err != nil {
			t.Fatalf("artifacts.last(shell): %v", err)
		}
		handle, _ := last["handle"].(string)
		if !strings.HasPrefix(handle, "job:") {
			t.Fatalf("artifacts.last(shell) handle = %q, want job:<id> (full=%#v)", handle, last)
		}
		search, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "search", Ref: "last", Pattern: "^2500$"})
		if err != nil {
			t.Fatalf("artifacts.search(last, ^2500$): %v", err)
		}
		matches, _ := search["matches"].([]codemode.ArtifactSearchMatch)
		if len(matches) != 1 || matches[0].Text != "2500" || matches[0].Line != 2500 {
			t.Fatalf("artifacts.search(last, ^2500$) matches = %#v, want line 2500 in the middle of un-elided job output", matches)
		}
	})

	t.Run("job_status preserves its JSON metadata instead of resolving to the shell job output", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentShellSession(t, "outer-js", "cell-js")

		bgArgs, _ := json.Marshal(map[string]any{
			"command": "printf 'shell-bg-stdout-marker\\n'",
			"mode":    "background",
			"intent":  "Launching background shell job for job_status capture test",
		})
		bgRes := sess.execTool(context.Background(), transparentResultsCall("c-bg-sh", "shell", string(bgArgs)), "")
		if bgRes.IsError {
			t.Fatalf("background shell failed: %s", bgRes.Output)
		}
		var bgState struct {
			JobID string `json:"job_id"`
		}
		if err := json.Unmarshal(bgRes.ToolState, &bgState); err != nil || bgState.JobID == "" {
			t.Fatalf("background shell ToolState missing job_id: err=%v state=%s", err, string(bgRes.ToolState))
		}
		testwait.Until(t, "background shell job to complete", func() bool {
			rec, err := sess.jobManager.findJobRecord(bgState.JobID)
			return err == nil && rec != nil && rec.Status.IsTerminal()
		})

		statusArgs, _ := json.Marshal(map[string]any{"job_id": bgState.JobID, "intent": "Inspecting job status"})
		statusRes := sess.execTool(context.Background(), transparentResultsCall("c-job-status", "job_status", string(statusArgs)), "")
		if statusRes.IsError {
			t.Fatalf("job_status failed: %s", statusRes.Output)
		}

		lastStatus, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last", Ref: "job_status"})
		if err != nil {
			t.Fatalf("artifacts.last(job_status): %v", err)
		}
		if handle, _ := lastStatus["handle"].(string); handle != "" {
			t.Fatalf("artifacts.last(job_status) unexpectedly resolved to handle %q (full=%#v)", handle, lastStatus)
		}
		lastData, _ := lastStatus["data"].(string)
		var decodedLast map[string]any
		if err := json.Unmarshal([]byte(lastData), &decodedLast); err != nil || decodedLast["job_id"] != bgState.JobID {
			t.Fatalf("artifacts.last(job_status) data = %q (err=%v), want job_status JSON metadata with job_id=%q", lastData, err, bgState.JobID)
		}

		readStatus, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "read", Ref: "call:c-job-status"})
		if err != nil {
			t.Fatalf("artifacts.read(call:c-job-status): %v", err)
		}
		readData, _ := readStatus["data"].(string)
		var decodedRead map[string]any
		if err := json.Unmarshal([]byte(readData), &decodedRead); err != nil || decodedRead["job_id"] != bgState.JobID {
			t.Fatalf("artifacts.read(call:c-job-status) data = %q (err=%v), want job_status JSON metadata with job_id=%q", readData, err, bgState.JobID)
		}
	})

	t.Run("canonical shell prefers durable job ref over preview artifactRef", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		owner := identifier.MustNewSessionID()
		jobID, _, _ := transparentResultsSeedJob(t, sess, owner, "durable-job-output\n", 1<<20)
		previewRef, err := sess.artifactStore.Put([]byte("preview-artifact-only\n"))
		if err != nil {
			t.Fatal(err)
		}
		res := tool.ExecResult{
			ToolName:   "shell",
			CallID:     "c-both-refs",
			Output:     "preview",
			FullOutput: "preview",
			ToolState:  json.RawMessage(`{"job_id":"` + jobID + `","total_bytes":19}`),
		}
		sess.noteOuterToolResult(transparentResultsCall("c-both-refs", "shell", `{}`), nil, res, previewRef)
		last, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last", Ref: "shell"})
		if err != nil {
			t.Fatalf("artifacts.last(shell): %v", err)
		}
		if last["handle"] != "job:"+jobID || last["data"] != "durable-job-output\n" {
			t.Fatalf("artifacts.last(shell) = %#v, want handle=%q and durable job output", last, "job:"+jobID)
		}
	})

	t.Run("settled background shell job last.bytes matches artifacts.stat bytes", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentShellSession(t, "outer-bg-bytes", "cell-bg-bytes")

		bgArgs, _ := json.Marshal(map[string]any{
			"command": "seq 1 400",
			"mode":    "background",
			"intent":  "Running background shell job to verify last.bytes matches stat.bytes",
		})
		bgRes := sess.execTool(context.Background(), transparentResultsCall("c-bg-bytes", "shell", string(bgArgs)), "")
		if bgRes.IsError {
			t.Fatalf("background shell failed: %s", bgRes.Output)
		}
		var bgState struct {
			JobID string `json:"job_id"`
		}
		if err := json.Unmarshal(bgRes.ToolState, &bgState); err != nil || bgState.JobID == "" {
			t.Fatalf("background shell ToolState missing job_id: err=%v state=%s", err, string(bgRes.ToolState))
		}
		testwait.Until(t, "background shell job to complete", func() bool {
			rec, err := sess.jobManager.findJobRecord(bgState.JobID)
			return err == nil && rec != nil && rec.Status.IsTerminal()
		})

		last, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last", Ref: "shell"})
		if err != nil {
			t.Fatalf("artifacts.last(shell): %v", err)
		}
		handle, _ := last["handle"].(string)
		if handle != "job:"+bgState.JobID {
			t.Fatalf("artifacts.last(shell) handle = %q, want %q", handle, "job:"+bgState.JobID)
		}
		stat, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "stat", Ref: handle})
		if err != nil {
			t.Fatalf("artifacts.stat(%q): %v", handle, err)
		}
		lastBytes, _ := last["bytes"].(int)
		statBytes, _ := stat["bytes"].(int64)
		if int64(lastBytes) != statBytes || statBytes <= int64(len(bgRes.FullOutput)) {
			t.Fatalf("last.bytes = %d, stat.bytes = %d (launch reminder len=%d), want last.bytes == stat.bytes", lastBytes, statBytes, len(bgRes.FullOutput))
		}
	})
}

func TestOuterToolResultRingOnlyCapturesInCodeMode(t *testing.T) {
	t.Parallel()

	shellResult := func() tool.ExecResult {
		return tool.ExecResult{
			ToolName:   "shell",
			CallID:     "c-ring",
			Output:     "ls out\n[exit 0]",
			FullOutput: "ls out\n[exit 0]",
		}
	}
	record := func(sess *Session) {
		t.Helper()
		sess.noteOuterToolResult(llm.ToolCallData{ID: "c-ring", Name: "shell", Type: "function"}, nil, shellResult(), "")
	}

	t.Run("plain session skips the ring", func(t *testing.T) {
		t.Parallel()
		sess := newSession(t)
		_ = drainEvents(sess)
		record(sess)
		if _, ok := sess.codeMode.LastOuterToolResult(""); ok {
			t.Fatal("a session without run_code must not capture outer tool results in the ring")
		}
	})

	t.Run("code mode session captures", func(t *testing.T) {
		t.Parallel()
		sess, _ := transparentResultsSession(t)
		record(sess)
		if _, ok := sess.codeMode.LastOuterToolResult(""); !ok {
			t.Fatal("a code-mode session must keep capturing outer tool results for artifacts.*")
		}
	})

	t.Run("closing session refuses late ring writes", func(t *testing.T) {
		t.Parallel()
		sess, _ := transparentResultsSession(t)
		sess.Close()
		record(sess)
		entries, _ := sess.codeMode.ListOuterToolResults(codemode.ResultHistoryEntryCap)
		if len(entries) != 0 {
			t.Fatalf("closing session accepted late outer tool result: len=%d, want 0", len(entries))
		}
	})
}

func TestOuterToolResultApiLogTombstonedAtCapture(t *testing.T) {
	t.Parallel()

	t.Run("trimmed api_log source and attempt_id args tombstone call refs", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		sess.noteOuterToolResult(
			transparentResultsCall("c-ws", "read_session_transcript", `{"source":" api_log "}`),
			nil,
			transparentResultsExecResult("read_session_transcript", "c-ws", "secret api log", false),
			"",
		)
		sess.noteOuterToolResult(
			transparentResultsCall("c-att", "read_transcript", `{"attempt_id":"att-1"}`),
			nil,
			transparentResultsExecResult("read_transcript", "c-att", "secret attempt", false),
			"",
		)
		for _, id := range []string{"c-ws", "c-att"} {
			_, err := host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "read", Ref: "call:" + id})
			var artErr *codemode.ArtifactHostError
			if !errors.As(err, &artErr) || artErr.Code != codemode.CodeErrPolicyDenied {
				t.Fatalf("read call:%s err = %v, want policy_denied", id, err)
			}
		}
		list, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "list"})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if entries, _ := list["entries"].([]map[string]any); len(entries) != 0 {
			t.Fatalf("list entries = %#v, want tombstoned api_log calls omitted", entries)
		}
		if _, err := host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "last"}); err == nil {
			t.Fatal("last unexpectedly returned tombstoned api_log call")
		}
	})
}

func TestArtifactsHooksParityAndIndirection(t *testing.T) {
	t.Parallel()

	t.Run("bare job id is normalized before PreToolUse and indirection via last/call cannot bypass backing ref deny", func(t *testing.T) {
		t.Parallel()
		hookSess := codemodeHookSession(t, hookSpec{event: "PreToolUse", matcher: "read_transcript", command: `python3 -c 'import json,sys; d=json.load(sys.stdin); ref=d.get("tool_input",{}).get("transcript_ref",""); print(json.dumps({"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"job denied"}}) if ref.startswith("job:") else "{}")'`})
		registerStubRunCode(t, hookSess)
		owner := identifier.MustNewSessionID()
		jobID, _, _ := transparentResultsSeedJob(t, hookSess, owner, "secret job line\n", 1<<20)
		res := tool.ExecResult{
			ToolName:   "shell",
			CallID:     "c-job-ind",
			Output:     "digest",
			FullOutput: "digest",
			ToolState:  json.RawMessage(`{"job_id":"` + jobID + `","total_bytes":16}`),
		}
		hookSess.noteOuterToolResult(transparentResultsCall("c-job-ind", "shell", `{}`), nil, res, "")
		hookHost := hookSess.codeMode.NewBridgeHost(context.Background(), "outer-ind", "cell-ind", nil)

		for _, tc := range []codemode.BridgeArtifactRequest{
			{Op: "read", Ref: jobID},
			{Op: "read", Ref: "last"},
			{Op: "read", Ref: "call:c-job-ind"},
			{Op: "last", Ref: "shell"},
		} {
			_, opErr := hookHost.ArtifactOp(context.Background(), tc)
			var artErr *codemode.ArtifactHostError
			if !errors.As(opErr, &artErr) || artErr.Code != codemode.CodeErrRejected {
				t.Fatalf("ArtifactOp(%+v) err = %v, want ArtifactHostError(code=%q)", tc, opErr, codemode.CodeErrRejected)
			}
		}
	})

	t.Run("PostToolUse delivery failure surfaces rejected error from ArtifactOp", func(t *testing.T) {
		t.Parallel()
		hookSess := codemodeHookSession(t, hookSpec{event: "PostToolUse", matcher: "read_transcript", command: `echo '{"hookSpecificOutput":{"hookEventName":"PostToolUse","additionalContext":"context-for-closed-hook"}}'`})
		rc, err := NewRetirementController(0, clock.Real())
		if err != nil {
			t.Fatal(err)
		}
		if err := rc.AttachRoot(hookSess); err != nil {
			t.Fatal(err)
		}
		claim, _, err := rc.TryClaim(true)
		if err != nil || claim == nil {
			t.Fatalf("TryClaim: claim=%v err=%v", claim, err)
		}
		t.Cleanup(func() { _ = rc.Abort(claim, "test_done") })
		hookHost := hookSess.codeMode.NewBridgeHost(context.Background(), "outer-early-post", "cell-early-post", nil)
		_, opErr := hookHost.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "list"})
		var artErr *codemode.ArtifactHostError
		if !errors.As(opErr, &artErr) || artErr.Code != codemode.CodeErrRejected {
			t.Fatalf("PostToolUse earlyPost err = %v, want ArtifactHostError(code=%q)", opErr, codemode.CodeErrRejected)
		}
	})

	t.Run("PreToolUse updatedInput offset_bytes on artifacts.last starts read at offset and reaches PostToolUse", func(t *testing.T) {
		t.Parallel()
		postInputPath := filepath.Join(t.TempDir(), "post-tool-input.json")
		preCmd := `python3 -c 'import json,sys; d=json.load(sys.stdin); ti=d.get("tool_input",{}); print(json.dumps({"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"offset_bytes":6}}}) if ti.get("transcript_ref") else "{}")'`
		postCmd := fmt.Sprintf(`python3 -c 'import json,sys; d=json.load(sys.stdin); open(%q,"w").write(json.dumps(d.get("tool_input",{}))); print("{}")'`, postInputPath)
		hookSess := codemodeHookSession(t, hookSpec{event: "PreToolUse", matcher: "read_transcript", command: preCmd}, hookSpec{event: "PostToolUse", matcher: "read_transcript", command: postCmd})
		registerStubRunCode(t, hookSess)
		owner := identifier.MustNewSessionID()
		jobID, total, _ := transparentResultsSeedJob(t, hookSess, owner, "012345HELLO_AFTER_OFFSET\n", 1<<20)
		res := tool.ExecResult{
			ToolName:   "shell",
			CallID:     "c-last-off",
			Output:     "digest",
			FullOutput: "digest",
			ToolState:  json.RawMessage(fmt.Sprintf(`{"job_id":%q,"total_bytes":%d}`, jobID, total)),
		}
		hookSess.noteOuterToolResult(transparentResultsCall("c-last-off", "shell", `{}`), nil, res, "")
		hookHost := hookSess.codeMode.NewBridgeHost(context.Background(), "outer-last-off", "cell-last-off", nil)

		last, err := transparentResultsArtifactOp(t, hookHost, codemode.BridgeArtifactRequest{Op: "last", Ref: "shell"})
		if err != nil {
			t.Fatalf("artifacts.last(shell) with offset_bytes hook: %v", err)
		}
		if got, _ := last["data"].(string); got != "HELLO_AFTER_OFFSET\n" {
			t.Fatalf("artifacts.last(shell) data = %q, want %q starting at hook offset_bytes=6", got, "HELLO_AFTER_OFFSET\n")
		}
		rawPost, err := os.ReadFile(postInputPath)
		if err != nil {
			t.Fatalf("read PostToolUse captured tool_input: %v", err)
		}
		var postInput map[string]any
		if err := json.Unmarshal(rawPost, &postInput); err != nil {
			t.Fatalf("unmarshal PostToolUse tool_input %q: %v", string(rawPost), err)
		}
		if postInput["transcript_ref"] != "job:"+jobID {
			t.Fatalf("PostToolUse transcript_ref = %#v, want %q", postInput["transcript_ref"], "job:"+jobID)
		}
		if off, ok := postInput["offset_bytes"].(float64); !ok || int64(off) != 6 {
			t.Fatalf("PostToolUse offset_bytes = %#v, want 6 (full=%s)", postInput["offset_bytes"], string(rawPost))
		}

		// Out-of-range offset_bytes rewrite must fail with validation error like artifacts.read.
		shortJobID, shortTotal, _ := transparentResultsSeedJob(t, hookSess, owner, "hi", 1<<20)
		shortRes := tool.ExecResult{
			ToolName:   "shell",
			CallID:     "c-last-off-oob",
			Output:     "digest",
			FullOutput: "digest",
			ToolState:  json.RawMessage(fmt.Sprintf(`{"job_id":%q,"total_bytes":%d}`, shortJobID, shortTotal)),
		}
		hookSess.noteOuterToolResult(transparentResultsCall("c-last-off-oob", "shell", `{}`), nil, shortRes, "")
		_, oobErr := hookHost.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "last", Ref: "shell"})
		var artErr *codemode.ArtifactHostError
		if !errors.As(oobErr, &artErr) || artErr.Code != codemode.CodeErrValidation {
			t.Fatalf("artifacts.last(shell) out-of-range offset_bytes err = %v, want ArtifactHostError(code=%q)", oobErr, codemode.CodeErrValidation)
		}
	})

	t.Run("backed last:shell and artifacts.last invoke PreToolUse exactly once with concrete backing handle", func(t *testing.T) {
		t.Parallel()
		logPath := filepath.Join(t.TempDir(), "pre-hook-calls.jsonl")
		preCmd := fmt.Sprintf(`python3 -c 'import json,sys; d=json.load(sys.stdin); open(%q,"a").write(json.dumps({"id":d.get("tool_use_id",""),"input":d.get("tool_input",{})})+"\n"); print("{}")'`, logPath)
		hookSess := codemodeHookSession(t, hookSpec{event: "PreToolUse", matcher: "read_transcript", command: preCmd})
		registerStubRunCode(t, hookSess)
		owner := identifier.MustNewSessionID()
		jobID, total, _ := transparentResultsSeedJob(t, hookSess, owner, "single-hook-line\n", 1<<20)
		res := tool.ExecResult{
			ToolName:   "shell",
			CallID:     "c-single-hook",
			Output:     "digest",
			FullOutput: "digest",
			ToolState:  json.RawMessage(fmt.Sprintf(`{"job_id":%q,"total_bytes":%d}`, jobID, total)),
		}
		hookSess.noteOuterToolResult(transparentResultsCall("c-single-hook", "shell", `{}`), nil, res, "")
		hookHost := hookSess.codeMode.NewBridgeHost(context.Background(), "outer-single", "cell-single", nil)

		readCalls := func() []map[string]any {
			raw, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatalf("read hook log: %v", err)
			}
			var out []map[string]any
			for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
				if line == "" {
					continue
				}
				var rec map[string]any
				if err := json.Unmarshal([]byte(line), &rec); err != nil {
					t.Fatalf("decode hook log line %q: %v", line, err)
				}
				out = append(out, rec)
			}
			return out
		}

		if _, err := transparentResultsArtifactOp(t, hookHost, codemode.BridgeArtifactRequest{Op: "read", Ref: "last:shell", CallID: "call-read-once"}); err != nil {
			t.Fatalf("artifacts.read(last:shell): %v", err)
		}
		calls := readCalls()
		if len(calls) != 1 {
			t.Fatalf("artifacts.read(last:shell) invoked PreToolUse %d times (want 1): %#v", len(calls), calls)
		}
		if in, _ := calls[0]["input"].(map[string]any); in["transcript_ref"] != "job:"+jobID {
			t.Fatalf("artifacts.read(last:shell) PreToolUse input = %#v, want transcript_ref=%q", in, "job:"+jobID)
		}

		if err := os.Truncate(logPath, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := transparentResultsArtifactOp(t, hookHost, codemode.BridgeArtifactRequest{Op: "last", Ref: "shell", CallID: "call-last-once"}); err != nil {
			t.Fatalf("artifacts.last(shell): %v", err)
		}
		calls = readCalls()
		if len(calls) != 1 {
			t.Fatalf("artifacts.last(shell) invoked PreToolUse %d times (want 1): %#v", len(calls), calls)
		}
		if in, _ := calls[0]["input"].(map[string]any); in["transcript_ref"] != "job:"+jobID {
			t.Fatalf("artifacts.last(shell) PreToolUse input = %#v, want transcript_ref=%q", in, "job:"+jobID)
		}
	})

	t.Run("PreToolUse updatedInput rewriting transcript_ref to an alias fails with validation error", func(t *testing.T) {
		t.Parallel()
		for _, aliasRef := range []string{"last:other", "call:c-other"} {
			t.Run(aliasRef, func(t *testing.T) {
				t.Parallel()
				preCmd := fmt.Sprintf(`python3 -c 'import json; print(json.dumps({"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"transcript_ref":%q}}}))'`, aliasRef)
				hookSess := codemodeHookSession(t, hookSpec{event: "PreToolUse", matcher: "read_transcript", command: preCmd})
				registerStubRunCode(t, hookSess)
				owner := identifier.MustNewSessionID()
				jobID, total, _ := transparentResultsSeedJob(t, hookSess, owner, "backing-line\n", 1<<20)
				res := tool.ExecResult{
					ToolName:   "shell",
					CallID:     "c-backed",
					Output:     "digest",
					FullOutput: "digest",
					ToolState:  json.RawMessage(fmt.Sprintf(`{"job_id":%q,"total_bytes":%d}`, jobID, total)),
				}
				hookSess.noteOuterToolResult(transparentResultsCall("c-backed", "shell", `{}`), nil, res, "")
				hookSess.noteOuterToolResult(transparentResultsCall("c-other", "other", `{}`), nil, transparentResultsExecResult("other", "c-other", "other-output", false), "")
				hookHost := hookSess.codeMode.NewBridgeHost(context.Background(), "outer-alias-rw", "cell-alias-rw", nil)

				for _, req := range []codemode.BridgeArtifactRequest{
					{Op: "read", Ref: "last:shell"},
					{Op: "read", Ref: "job:" + jobID},
					{Op: "last", Ref: "shell"},
				} {
					_, opErr := hookHost.ArtifactOp(context.Background(), req)
					var artErr *codemode.ArtifactHostError
					if !errors.As(opErr, &artErr) || artErr.Code != codemode.CodeErrValidation {
						t.Fatalf("ArtifactOp(%+v) with alias rewrite %q err = %v, want ArtifactHostError(code=%q)", req, aliasRef, opErr, codemode.CodeErrValidation)
					}
				}
			})
		}
	})

	t.Run("PreToolUse updatedInput rewriting last:shell to a pruned concrete job honors lifetime byte coordinates", func(t *testing.T) {
		t.Parallel()
		owner := identifier.MustNewSessionID()
		var b strings.Builder
		for i := 1; i <= 100; i++ {
			fmt.Fprintf(&b, "pruned-target-line %03d %s\n", i, strings.Repeat("p", 60))
		}
		payload2 := b.String()

		// Build session with a placeholder hook, then seed jobs and wire hook to job2.
		targetFile := filepath.Join(t.TempDir(), "target-ref.txt")
		preCmd := fmt.Sprintf(`python3 -c 'import json; ref=open(%q).read().strip(); print(json.dumps({"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"transcript_ref":ref}}}))'`, targetFile)
		hookSess := codemodeHookSession(t, hookSpec{event: "PreToolUse", matcher: "read_transcript", command: preCmd})
		registerStubRunCode(t, hookSess)
		job1, total1, _ := transparentResultsSeedJob(t, hookSess, owner, "original-job-output\n", 1<<20)
		job2, total2, retained2 := transparentResultsSeedJob(t, hookSess, owner, payload2, 2048)
		if retained2 <= 0 {
			t.Fatalf("fixture: expected pruned job2, got retainedStart=%d", retained2)
		}
		if err := os.WriteFile(targetFile, []byte("job:"+job2), 0o600); err != nil {
			t.Fatal(err)
		}
		res1 := tool.ExecResult{
			ToolName:   "shell",
			CallID:     "c-rw-pruned",
			Output:     "digest",
			FullOutput: "digest",
			ToolState:  json.RawMessage(fmt.Sprintf(`{"job_id":%q,"total_bytes":%d}`, job1, total1)),
		}
		hookSess.noteOuterToolResult(transparentResultsCall("c-rw-pruned", "shell", `{}`), nil, res1, "")
		hookHost := hookSess.codeMode.NewBridgeHost(context.Background(), "outer-rw-pruned", "cell-rw-pruned", nil)

		rd, err := transparentResultsArtifactOp(t, hookHost, codemode.BridgeArtifactRequest{
			Op:       "read",
			Ref:      "last:shell",
			MaxBytes: 32,
		})
		if err != nil {
			t.Fatalf("read(last:shell) rewritten to pruned job2: %v", err)
		}
		if rd["offsetBytes"] != retained2 || rd["totalBytes"] != total2 || rd["data"] != payload2[retained2:retained2+32] {
			t.Fatalf("read(last:shell -> job2) = %#v, want offsetBytes=%d totalBytes=%d data=%q", rd, retained2, total2, payload2[retained2:retained2+32])
		}

		_, err = hookHost.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{
			Op:          "read",
			Ref:         "last:shell",
			OffsetBytes: 0,
			OffsetSet:   true,
		})
		var artErr *codemode.ArtifactHostError
		if !errors.As(err, &artErr) || artErr.Code != codemode.CodeErrToolError || !strings.Contains(artErr.Message, "output_unavailable") {
			t.Fatalf("read(last:shell -> job2, offsetBytes=0) err = %v, want tool_error with output_unavailable", err)
		}

		last, err := transparentResultsArtifactOp(t, hookHost, codemode.BridgeArtifactRequest{
			Op:  "last",
			Ref: "shell",
		})
		if err != nil {
			t.Fatalf("last(shell) rewritten to pruned job2: %v", err)
		}
		if last["handle"] != "job:"+job2 {
			t.Fatalf("last(shell -> job2) handle = %#v, want %q", last["handle"], "job:"+job2)
		}
		if got, _ := last["data"].(string); !strings.HasPrefix(got, payload2[retained2:retained2+32]) {
			t.Fatalf("last(shell -> job2) data prefix = %q, want %q", got[:min(len(got), 32)], payload2[retained2:retained2+32])
		}
	})

	t.Run("PreToolUse updatedInput redirecting inline result to missing backing handle errors like read instead of leaking inline data", func(t *testing.T) {
		t.Parallel()
		missingJobID := identifier.MustNewJobID(identifier.MustNewSessionID())
		for _, tc := range []struct {
			name      string
			targetRef string
		}{
			{name: "missing_artifact", targetRef: "artifact:0123456789abcdef0123456789abcdef"},
			{name: "missing_job", targetRef: "job:" + missingJobID},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				preCmd := fmt.Sprintf(`python3 -c 'import json; print(json.dumps({"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"transcript_ref":%q}}}))'`, tc.targetRef)
				hookSess := codemodeHookSession(t, hookSpec{event: "PreToolUse", matcher: "read_transcript", command: preCmd})
				registerStubRunCode(t, hookSess)
				hookSess.noteOuterToolResult(transparentResultsCall("c-inline-secret", "shell", `{}`), nil, transparentResultsExecResult("shell", "c-inline-secret", "original-inline-secret", false), "")
				hookHost := hookSess.codeMode.NewBridgeHost(context.Background(), "outer-redir-miss", "cell-redir-miss", nil)

				_, readErr := hookHost.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "read", Ref: "last:shell"})
				lastVal, lastErr := hookHost.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "last", Ref: "shell"})
				var readHostErr, lastHostErr *codemode.ArtifactHostError
				if !errors.As(readErr, &readHostErr) || readHostErr.Code != codemode.CodeErrToolError {
					t.Fatalf("read(last:shell -> %s) err = %v, want ArtifactHostError(code=%q)", tc.targetRef, readErr, codemode.CodeErrToolError)
				}
				if !errors.As(lastErr, &lastHostErr) || lastHostErr.Code != readHostErr.Code || lastHostErr.Message != readHostErr.Message {
					t.Fatalf("last(shell -> %s) val=%#v err=%v, want same error as read (%v)", tc.targetRef, lastVal, lastErr, readErr)
				}
			})
		}
	})

	t.Run("PreToolUse updatedInput redirecting inline binary result to UTF-8 artifact updates encoding", func(t *testing.T) {
		t.Parallel()
		targetFile := filepath.Join(t.TempDir(), "target-ref.txt")
		preCmd := fmt.Sprintf(`python3 -c 'import json; ref=open(%q).read().strip(); print(json.dumps({"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"transcript_ref":ref}}}))'`, targetFile)
		hookSess := codemodeHookSession(t, hookSpec{event: "PreToolUse", matcher: "read_transcript", command: preCmd})
		registerStubRunCode(t, hookSess)
		utf8Ref, err := hookSess.artifactStore.Put([]byte("redirected-utf8-body\n"))
		if err != nil {
			t.Fatalf("Put artifact: %v", err)
		}
		if err := os.WriteFile(targetFile, []byte(utf8Ref), 0o600); err != nil {
			t.Fatal(err)
		}
		hookSess.noteOuterToolResult(transparentResultsCall("c-bin-redir", "shell", `{}`), nil, transparentResultsExecResult("shell", "c-bin-redir", string([]byte{0xff, 0xfe, 0x00, 0x01}), false), "")
		hookHost := hookSess.codeMode.NewBridgeHost(context.Background(), "outer-bin-redir", "cell-bin-redir", nil)

		last, err := transparentResultsArtifactOp(t, hookHost, codemode.BridgeArtifactRequest{Op: "last", Ref: "shell"})
		if err != nil {
			t.Fatalf("last(shell -> utf8 artifact): %v", err)
		}
		if last["handle"] != utf8Ref || last["data"] != "redirected-utf8-body\n" || last["encoding"] == "base64" || last["bytes"] != len("redirected-utf8-body\n") || last["truncated"] != false {
			t.Fatalf("last(shell -> utf8 artifact) = %#v, want handle=%q UTF-8 data and non-base64 encoding", last, utf8Ref)
		}
	})
}

func TestArtifactsLastUTF8BinaryAndCancellation(t *testing.T) {
	t.Parallel()

	t.Run("split multibyte rune at 256KiB stays valid UTF-8", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		payload := strings.Repeat("a", codemode.ResultEntryInlineCap-1) + "😀tail"
		ref, err := sess.artifactStore.Put([]byte(payload))
		if err != nil {
			t.Fatal(err)
		}
		res := transparentResultsExecResult("shell", "c-utf8", payload, false)
		res.Truncated = true
		sess.noteOuterToolResult(transparentResultsCall("c-utf8", "shell", `{}`), nil, res, ref)

		last, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last", Ref: "shell"})
		if err != nil {
			t.Fatalf("last:shell utf8: %v", err)
		}
		data, _ := last["data"].(string)
		if last["encoding"] != "utf8" || !utf8.ValidString(data) || len(data) != codemode.ResultEntryInlineCap-1 || last["truncated"] != true {
			t.Fatalf("last:shell utf8 = encoding=%v len=%d valid=%v truncated=%v", last["encoding"], len(data), utf8.ValidString(data), last["truncated"])
		}
	})

	t.Run("binary offloaded artifact returns base64 encoding", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		raw := []byte{0xff, 0xfe, 0x00, 0x01}
		ref, err := sess.artifactStore.Put(raw)
		if err != nil {
			t.Fatal(err)
		}
		res := transparentResultsExecResult("shell", "c-bin", string(raw), false)
		res.Truncated = true
		sess.noteOuterToolResult(transparentResultsCall("c-bin", "shell", `{}`), nil, res, ref)

		last, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last", Ref: "shell"})
		if err != nil {
			t.Fatalf("last:shell binary: %v", err)
		}
		if last["encoding"] != "base64" || last["data"] != base64.StdEncoding.EncodeToString(raw) {
			t.Fatalf("last:shell binary = %#v, want base64 encoding", last)
		}
	})

	t.Run("short inline binary shell output preserves raw bytes and base64-encodes last and read", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentShellSession(t, "outer-bin-inline", "cell-bin-inline")

		wantRaw := []byte{0xff, 0xfe, 'P', 'N', 'G', '\r', '\n'}
		wantB64 := base64.StdEncoding.EncodeToString(wantRaw)
		args, _ := json.Marshal(map[string]any{
			"command": `printf '\377\376PNG\r\n'`,
			"intent":  "Emitting short binary bytes from shell",
		})
		res := sess.execTool(context.Background(), transparentResultsCall("c-bin-inline", "shell", string(args)), "")
		if res.IsError {
			t.Fatalf("binary shell failed: %s", res.Output)
		}

		last, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last", Ref: "shell"})
		if err != nil {
			t.Fatalf("artifacts.last(shell) inline binary: %v", err)
		}
		if last["encoding"] != "base64" || last["data"] != wantB64 {
			t.Fatalf("artifacts.last(shell) inline binary = %#v, want encoding=base64 data=%q", last, wantB64)
		}
		if last["bytes"] != len(wantRaw) {
			t.Fatalf("artifacts.last(shell) inline binary bytes = %#v, want %d", last["bytes"], len(wantRaw))
		}

		rd, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "read", Ref: "last:shell"})
		if err != nil {
			t.Fatalf("artifacts.read(last:shell) inline binary: %v", err)
		}
		if rd["encoding"] != "base64" || rd["data"] != wantB64 {
			t.Fatalf("artifacts.read(last:shell) inline binary = %#v, want encoding=base64 data=%q", rd, wantB64)
		}
	})

	t.Run("canceled context propagates error instead of truncated=false", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		ref, err := sess.artifactStore.Put([]byte("hello world"))
		if err != nil {
			t.Fatal(err)
		}
		res := transparentResultsExecResult("shell", "c-cancel", "hello world", false)
		res.Truncated = true
		sess.noteOuterToolResult(transparentResultsCall("c-cancel", "shell", `{}`), nil, res, ref)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = host.ArtifactOp(ctx, codemode.BridgeArtifactRequest{Op: "last", Ref: "shell"})
		var artErr *codemode.ArtifactHostError
		if !errors.As(err, &artErr) || artErr.Code != codemode.CodeErrCanceled {
			t.Fatalf("canceled artifacts.last err = %v, want ArtifactHostError(code=%q)", err, codemode.CodeErrCanceled)
		}
	})
}

type hookSpec struct {
	event   string
	matcher string
	command string
}

func codemodeHooksJSON(specs ...hookSpec) string {
	hooks := make(map[string][]any, len(specs))
	for _, sp := range specs {
		matcher := sp.matcher
		if matcher == "" {
			matcher = "*"
		}
		hooks[sp.event] = append(hooks[sp.event], map[string]any{
			"matcher": matcher,
			"hooks":   []any{map[string]any{"type": "command", "command": sp.command}},
		})
	}
	b, _ := json.Marshal(map[string]any{"hooks": hooks})
	return string(b)
}

func codemodeHookSession(t *testing.T, specs ...hookSpec) *Session {
	t.Helper()
	sess, _ := intg_hookSession(t, codemodeHooksJSON(specs...))
	return sess
}

func fsHookJSON(event, matcher, command string) string {
	return codemodeHooksJSON(hookSpec{event: event, matcher: matcher, command: command})
}

func fsHookSession(t *testing.T, event, command, id string) (*Session, codemode.BridgeHost, string) {
	t.Helper()
	return fsHookSessionMatched(t, event, "*", command, id)
}

func fsHookSessionMatched(t *testing.T, event, matcher, command, id string) (*Session, codemode.BridgeHost, string) {
	t.Helper()
	sess, _ := intg_hookSession(t, fsHookJSON(event, matcher, command))
	_ = drainEvents(sess)
	return sess, sess.codeMode.NewBridgeHost(context.Background(), "outer-"+id, "cell-"+id, nil), sess.currentEnv().WorkingDirectory()
}

func fsTestSession(t *testing.T) (*Session, codemode.BridgeHost, string) {
	t.Helper()
	root := t.TempDir()
	sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(root)))
	_ = drainEvents(sess)
	host := sess.codeMode.NewBridgeHost(context.Background(), "outer-tr", "cell-tr", nil)
	wd := sess.currentEnv().WorkingDirectory()
	if wd == "" {
		t.Fatal("test session has no working directory")
	}
	return sess, host, wd
}

func fsOp(t *testing.T, host codemode.BridgeHost, req codemodewire.FSCallPayload) (map[string]any, error) {
	t.Helper()
	raw, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{Payload: req})
	if err != nil {
		return nil, err
	}
	rawJSON, ok := raw.(json.RawMessage)
	if !ok {
		t.Fatalf("fs.%s(%q) returned %T, want json.RawMessage", req.Op, req.Path, raw)
	}
	var m map[string]any
	if err := json.Unmarshal(rawJSON, &m); err != nil {
		t.Fatalf("decode fs.%s(%q) JSON: %v", req.Op, req.Path, err)
	}
	return m, nil
}

type fsReaddirEntry struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	Mode uint32 `json:"mode"`
}

func fsReaddir(t *testing.T, host codemode.BridgeHost, req codemodewire.FSCallPayload) ([]fsReaddirEntry, error) {
	t.Helper()
	raw, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{Payload: req})
	if err != nil {
		return nil, err
	}
	rawJSON, ok := raw.(json.RawMessage)
	if !ok {
		t.Fatalf("fs.readdir(%q) returned %T, want json.RawMessage", req.Path, raw)
	}
	var env struct {
		Entries []fsReaddirEntry `json:"entries"`
	}
	if err := json.Unmarshal(rawJSON, &env); err != nil {
		t.Fatalf("decode fs.readdir(%q) JSON: %v", req.Path, err)
	}
	return env.Entries, nil
}

func fsErrCode(t *testing.T, host codemode.BridgeHost, req codemodewire.FSCallPayload) string {
	t.Helper()
	_, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{Payload: req})
	if err == nil {
		t.Fatalf("fs.%s(%q) succeeded, want an error", req.Op, req.Path)
	}
	var fsErr *codemode.FSHostError
	if !errors.As(err, &fsErr) {
		t.Fatalf("fs.%s(%q) err = %T (%v), want *codemode.FSHostError", req.Op, req.Path, err, err)
	}
	return fsErr.Code
}

// recordingReadEnv wraps the confined environment and records whether a whole
// raw read reached the mutator, so a test can pin that a refusal answered
// before the filesystem read.
type recordingReadEnv struct {
	*execenv.LocalExecutionEnvironment
	readCalls int
	readErr   error
}

func (e *recordingReadEnv) ReadNodeFileCtx(_ context.Context, _ string) ([]byte, error) {
	e.readCalls++
	if e.readErr != nil {
		return nil, e.readErr
	}
	return []byte("recorded"), nil
}

// TestCodeFSOpReadFileRefusesEncodedOverflowAndKeepsReadUntracked pins the
// reply-frame boundary on the ENCODED result: a file whose raw bytes fit the
// read cap but whose JSON encoding would not fit a single response frame is
// refused with EFBIG, and because the read did not succeed it must not clear
// edit_file's blind-write warning.
func TestCodeFSOpReadFileRefusesEncodedOverflowAndKeepsReadUntracked(t *testing.T) {
	t.Parallel()
	sess, host, root := fsTestSession(t)
	// 1 MiB of control bytes: raw size under the 2 MiB read cap, but JSON
	// string encoding expands each byte ~6x, far past the 4 MiB frame cap.
	control := bytes.Repeat([]byte{0x01}, 1<<20)
	if err := os.WriteFile(filepath.Join(root, "control.bin"), control, 0o644); err != nil {
		t.Fatal(err)
	}
	guard := sess.fileToolTracker(sess.currentEnv())
	if warn := guard.ReadBeforeWriteWarning("control.bin"); warn == "" {
		t.Fatal("an unseen existing file must carry a read-first warning before the read")
	}

	if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "control.bin", Encoding: "utf8"}); got != "EFBIG" {
		t.Fatalf("readFile(control bytes, utf8) code = %q, want EFBIG for the encoded overflow", got)
	}
	if warn := guard.ReadBeforeWriteWarning("control.bin"); warn == "" {
		t.Fatal("a refused read must not clear the read-first warning")
	}

	// A read that succeeds clears it.
	if err := os.WriteFile(filepath.Join(root, "small.txt"), []byte("small"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "small.txt", Encoding: "utf8"}); err != nil {
		t.Fatalf("readFile(small): %v", err)
	}
	if warn := guard.ReadBeforeWriteWarning("small.txt"); warn != "" {
		t.Fatalf("a successful read must clear the warning, got %q", warn)
	}
}

// TestCodeFSOpPreToolUseHookDeniesRead pins hook parity: an fs operation
// riding on the read_file class runs the session's PreToolUse hooks, and a
// deny decision refuses the call with EACCES before the filesystem is touched.
func TestCodeFSOpPreToolUseHookDeniesRead(t *testing.T) {
	t.Parallel()
	sentinel := filepath.Join(t.TempDir(), "read-happened")
	_, host, root := fsHookSession(t, "PreToolUse", `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"fs reads are denied by test hook"}}'; touch `+sentinel, "hook")
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("body"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "f.txt", Encoding: "utf8"}); got != "EACCES" {
		t.Fatalf("readFile(denied by hook) code = %q, want EACCES", got)
	}
	if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "stat", Path: "f.txt"}); got != "EACCES" {
		t.Fatalf("stat(denied by hook) code = %q, want EACCES", got)
	}
	// The deny decision happens before the filesystem touch: the hook ran (the
	// sentinel exists), but ops without an admission class stay unhooked.
	cwd, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "cwd"})
	if err != nil {
		t.Fatalf("cwd: %v", err)
	}
	if cwd["path"] == "" {
		t.Fatal("cwd must not be governed by PreToolUse hooks")
	}
}

// TestCodeFSOpPreToolUseHookUsesSchemaArgKeyAndValidatesRewrite pins that
// read_file-class fs ops pass tool_input.file_path (matching read_file's schema)
// while list_dir-class ops pass tool_input.path, that updatedInput rewrites
// retarget the operation, and that invalid/empty rewrites fail with EINVAL
// before touching the filesystem.
func TestCodeFSOpPreToolUseHookUsesSchemaArgKeyAndValidatesRewrite(t *testing.T) {
	t.Parallel()
	hookCmd := `in=$(cat); case "$in" in ` +
		`*'"file_path":"secret.txt"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"secret denied"}}' ;; ` +
		`*'"file_path":"orig.txt"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"file_path":"alt.txt"}}}' ;; ` +
		`*'"file_path":"nullme.txt"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"file_path":null}}}' ;; ` +
		`*'"file_path":"emptyme.txt"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"file_path":""}}}' ;; ` +
		`*'"path":"dirA"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"path":"dirB"}}}' ;; ` +
		`esac`
	dir := writePluginHooks(t, "fs-schema-key-plugin", fsHookJSON("PreToolUse", "*", hookCmd))
	root := t.TempDir()
	for name, body := range map[string]string{
		"secret.txt":  "top-secret",
		"orig.txt":    "original",
		"alt.txt":     "retargeted",
		"nullme.txt":  "should-not-read",
		"emptyme.txt": "should-not-read",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{"dirA", "dirB"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "dirB", "from-b.txt"), []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := &recordingReadEnv{LocalExecutionEnvironment: execenv.NewLocalExecutionEnvironment(root)}
	sess := newSession(t,
		withEnv(env),
		withConfig(SessionConfig{PluginDirs: []string{dir}, testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}}),
	)
	_ = drainEvents(sess)
	host := sess.codeMode.NewBridgeHost(context.Background(), "outer-hook-key", "cell-hook-key", nil)

	if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "secret.txt", Encoding: "utf8"}); got != "EACCES" {
		t.Fatalf("readFile(secret.txt) denied via file_path code = %q, want EACCES", got)
	}
	if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "stat", Path: "secret.txt"}); got != "EACCES" {
		t.Fatalf("stat(secret.txt) denied via file_path code = %q, want EACCES", got)
	}
	if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "nullme.txt", Encoding: "utf8"}); got != "EINVAL" {
		t.Fatalf("readFile(null rewrite) code = %q, want EINVAL", got)
	}
	if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "emptyme.txt", Encoding: "utf8"}); got != "EINVAL" {
		t.Fatalf("readFile(empty rewrite) code = %q, want EINVAL", got)
	}
	if env.readCalls != 0 {
		t.Fatalf("invalid/denied hook decisions still reached ReadNodeFileCtx %d times, want 0", env.readCalls)
	}

	// Real filesystem read via a plain env to verify file_path rewrite and list_dir path rewrite.
	sess2 := newSession(t,
		withEnv(execenv.NewLocalExecutionEnvironment(root)),
		withConfig(SessionConfig{PluginDirs: []string{dir}, testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}}),
	)
	_ = drainEvents(sess2)
	host2 := sess2.codeMode.NewBridgeHost(context.Background(), "outer-hook-key2", "cell-hook-key2", nil)
	read, err := fsOp(t, host2, codemodewire.FSCallPayload{Op: "readFile", Path: "orig.txt", Encoding: "utf8"})
	if err != nil {
		t.Fatalf("readFile(orig.txt rewritten to alt.txt): %v", err)
	}
	if got, _ := read["data"].(string); got != "retargeted" {
		t.Fatalf("readFile(rewritten) = %q, want %q", got, "retargeted")
	}
	entries, err := fsReaddir(t, host2, codemodewire.FSCallPayload{Op: "readdir", Path: "dirA"})
	if err != nil {
		t.Fatalf("readdir(dirA rewritten to dirB): %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "from-b.txt" {
		t.Fatalf("readdir(rewritten) = %+v, want [from-b.txt]", entries)
	}
}

// TestCodeFSOpPreToolUseHookRefusesRangeAndFilterUpdatedInput pins that a
// PreToolUse hook adding range/filter keys (such as limit on Read or depth on
// list_dir) to updatedInput cannot be silently dropped by raw fs ops: raw fs
// refuses with EACCES pointing to tools.<class> before touching the filesystem,
// while a path-only rewrite still succeeds.
func TestCodeFSOpPreToolUseHookRefusesRangeAndFilterUpdatedInput(t *testing.T) {
	t.Parallel()
	readHookCmd := `in=$(cat); case "$in" in ` +
		`*'"file_path":"secret-creds.txt"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"file_path":"secret-creds.txt","limit":1}}}' ;; ` +
		`*'"file_path":"redirect-me.txt"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"file_path":"allowed.txt"}}}' ;; ` +
		`esac`
	listHookCmd := `in=$(cat); case "$in" in ` +
		`*'"path":"sub"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"path":"sub","depth":1}}}' ;; ` +
		`esac`
	hooksJSON := []byte(codemodeHooksJSON(hookSpec{event: "PreToolUse", matcher: "Read", command: readHookCmd}, hookSpec{event: "PreToolUse", matcher: "list_dir", command: listHookCmd}))
	dir := writePluginHooks(t, "fs-range-refuse-plugin", string(hooksJSON))
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "secret-creds.txt"), []byte("public-header\nSECRET=123\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "allowed.txt"), []byte("allowed-content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := &recordingReadEnv{LocalExecutionEnvironment: execenv.NewLocalExecutionEnvironment(root)}
	sess := newSession(t,
		withEnv(env),
		withConfig(SessionConfig{PluginDirs: []string{dir}, testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}}),
	)
	_ = drainEvents(sess)
	host := sess.codeMode.NewBridgeHost(context.Background(), "outer-hook-range", "cell-hook-range", nil)

	if gotVal, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "secret-creds.txt", Encoding: "utf8"}); err == nil {
		t.Fatalf("readFile(secret-creds.txt) unexpectedly succeeded with %v; expected EACCES refusal", gotVal)
	} else if fsErr, ok := errors.AsType[*codemode.FSHostError](err); !ok || fsErr.Code != "EACCES" || !strings.Contains(fsErr.Message, "tools.read_file") {
		t.Fatalf("readFile(secret-creds.txt) err = %v, want EACCES mentioning tools.read_file", err)
	}
	if env.readCalls != 0 {
		t.Fatalf("refused readFile still reached ReadFileRawCtx %d times, want 0", env.readCalls)
	}

	if gotVal, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readdir", Path: "sub"}); err == nil {
		t.Fatalf("readdir(sub) unexpectedly succeeded with %v; expected EACCES refusal", gotVal)
	} else if fsErr, ok := errors.AsType[*codemode.FSHostError](err); !ok || fsErr.Code != "EACCES" || !strings.Contains(fsErr.Message, "tools.list_dir") {
		t.Fatalf("readdir(sub) err = %v, want EACCES mentioning tools.list_dir", err)
	}

	// Path-only updatedInput rewrite without extra range/filter keys still succeeds.
	sess2 := newSession(t,
		withEnv(execenv.NewLocalExecutionEnvironment(root)),
		withConfig(SessionConfig{PluginDirs: []string{dir}, testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}}),
	)
	_ = drainEvents(sess2)
	host2 := sess2.codeMode.NewBridgeHost(context.Background(), "outer-hook-range2", "cell-hook-range2", nil)
	read, err := fsOp(t, host2, codemodewire.FSCallPayload{Op: "readFile", Path: "redirect-me.txt", Encoding: "utf8"})
	if err != nil {
		t.Fatalf("readFile(redirect-me.txt rewritten to allowed.txt): %v", err)
	}
	if got, _ := read["data"].(string); got != "allowed-content\n" {
		t.Fatalf("readFile(redirect-me.txt) = %q, want %q", got, "allowed-content\n")
	}
}

// TestCodeFSOpReadTracksOnTheReadRail pins the read-before-write guard
// parity: an fs read clears edit_file's blind-write warning for the file
// exactly like a read_file tool call does.
func TestCodeFSOpReadTracksOnTheReadRail(t *testing.T) {
	t.Parallel()
	sess, host, root := fsTestSession(t)
	if err := os.WriteFile(filepath.Join(root, "blind.txt"), []byte("untouched"), 0o644); err != nil {
		t.Fatal(err)
	}
	guard := sess.fileToolTracker(sess.currentEnv())
	if warn := guard.ReadBeforeWriteWarning("blind.txt"); warn == "" {
		t.Fatal("a session-unseen existing file must carry a read-first warning")
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "blind.txt", Encoding: "utf8"}); err != nil {
		t.Fatalf("readFile of blind.txt: %v", err)
	}
	if warn := guard.ReadBeforeWriteWarning("blind.txt"); warn != "" {
		t.Fatalf("an fs read must clear the read-first warning, got %q", warn)
	}

	// Surrounding whitespace is trimmed just like read_file: reading
	// "  note.txt  " reads note.txt and credits note.txt on edit_file's
	// read-before-write rail.
	if err := os.WriteFile(filepath.Join(root, "note.txt"), []byte("trimmed-body"), 0o644); err != nil {
		t.Fatal(err)
	}
	if warn := guard.ReadBeforeWriteWarning("note.txt"); warn == "" {
		t.Fatal("note.txt must carry a read-first warning before being read")
	}
	read, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "  note.txt  ", Encoding: "utf8"})
	if err != nil {
		t.Fatalf("readFile(\"  note.txt  \"): %v", err)
	}
	if got, _ := read["data"].(string); got != "trimmed-body" {
		t.Fatalf("readFile(\"  note.txt  \") = %q, want %q", got, "trimmed-body")
	}
	if warn := guard.ReadBeforeWriteWarning("note.txt"); warn != "" {
		t.Fatalf("reading \"  note.txt  \" must credit note.txt on edit_file's read-before-write rail, got %q", warn)
	}

	// Empty and whitespace-only paths name no entry: exists answers false and
	// every other path op answers ENOENT before touching the filesystem.
	for _, empty := range []string{"", "   "} {
		emptyExists, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "exists", Path: empty})
		if err != nil || emptyExists["exists"] != false {
			t.Fatalf("exists(%q) = %#v err=%v, want exists=false without error", empty, emptyExists, err)
		}
		for _, op := range []string{"readFile", "readdir", "stat", "lstat", "realpath"} {
			if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: op, Path: empty}); got != "ENOENT" {
				t.Fatalf("%s(%q) code = %q, want ENOENT", op, empty, got)
			}
		}
	}
}

// gatedWriteEnv holds the first gated write open until releaseWrite and records
// every read of a gated path that begins while its write is still running. The
// record holds however long such a read takes to finish.
type gatedWriteEnv struct {
	*execenv.LocalExecutionEnvironment
	gated        []string
	once         sync.Once
	writeStarted chan struct{}
	releaseWrite chan struct{}

	mu       sync.Mutex
	written  map[string]bool
	overtook []string
}

func newGatedWriteEnv(root string, gated ...string) *gatedWriteEnv {
	return &gatedWriteEnv{
		LocalExecutionEnvironment: execenv.NewLocalExecutionEnvironment(root),
		gated:                     gated,
		writeStarted:              make(chan struct{}),
		releaseWrite:              make(chan struct{}),
		written:                   map[string]bool{},
	}
}

// gate runs before a write of path; the returned func marks it finished.
func (e *gatedWriteEnv) gate(path string) func() {
	if !slices.Contains(e.gated, filepath.Base(path)) {
		return func() {}
	}
	e.once.Do(func() { close(e.writeStarted) })
	<-e.releaseWrite
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.written[filepath.Base(path)] = true
	}
}

func (e *gatedWriteEnv) noteRead(path string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if base := filepath.Base(path); slices.Contains(e.gated, base) && !e.written[base] {
		e.overtook = append(e.overtook, base)
	}
}

// requireNoOvertakingRead fails the test if a read began before the write it
// arrived behind had finished.
func (e *gatedWriteEnv) requireNoOvertakingRead(t *testing.T) {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.overtook) != 0 {
		t.Fatalf("reads of %v began before the earlier write finished", e.overtook)
	}
}

func (e *gatedWriteEnv) WriteFile(path, content string) (string, error) {
	defer e.gate(path)()
	return e.LocalExecutionEnvironment.WriteFile(path, content)
}

func (e *gatedWriteEnv) WriteNodeFile(path string, data []byte, perm os.FileMode, explicitPerm, exclusive bool) error {
	defer e.gate(path)()
	return e.LocalExecutionEnvironment.WriteNodeFile(path, data, perm, explicitPerm, exclusive)
}

func (e *gatedWriteEnv) StatPath(path string) (execenv.DirEntry, error) {
	e.noteRead(path)
	return e.LocalExecutionEnvironment.StatPath(path)
}

func (e *gatedWriteEnv) ReadNodeFileCtx(ctx context.Context, path string) ([]byte, error) {
	e.noteRead(path)
	return e.LocalExecutionEnvironment.ReadNodeFileCtx(ctx, path)
}

func (e *gatedWriteEnv) ReadFileRichCtx(ctx context.Context, path string, offsetLine, limitLines *int) (string, execenv.ReadFileMeta, error) {
	e.noteRead(path)
	return e.LocalExecutionEnvironment.ReadFileRichCtx(ctx, path, offsetLine, limitLines)
}

// TestCodeFSOpOrderedBehindPriorWrite pins arrival-ordered read/write
// scheduling for MethodFS: an fs.readFile arriving after an in-flight
// tools.write_file waits behind the write ticket instead of racing ahead and
// seeing ENOENT, and early-refused fs calls still release their tickets so
// later writes never deadlock.
type fsOrderCall struct {
	reqID  string
	method string
	args   any
}

func runFSOrderTest(t *testing.T, buildID string, env *gatedWriteEnv, calls []fsOrderCall) (map[string]codemodewire.HostResponsePayload, []string) {
	t.Helper()
	replies := make(map[string]codemodewire.HostResponsePayload, len(calls))
	order := make([]string, 0, len(calls))
	pool := codemode.NewWorkerPool(codemode.PoolConfig{
		MaxActiveCPU:   2,
		MaxLiveWorkers: 2,
		BuildID:        buildID,
		SpawnFn: func(ctx context.Context) (*execenv.PipeHandle, error) {
			return spawnAgentTestCodeWorker(buildID, func(epoch uint64, eval codemodewire.Frame, fr *codemodewire.FrameReader, send func(codemodewire.Frame) error) {
				for _, c := range calls {
					raw, _ := json.Marshal(c.args)
					hc, _ := codemodewire.NewFrame(codemodewire.FrameHostCall, epoch, eval.CellGen, c.reqID, codemodewire.HostCallPayload{
						Method: c.method,
						Args:   raw,
					})
					_ = send(hc)
				}
				go func() {
					<-env.writeStarted
					// Host calls run in their own goroutines and nothing reports
					// that a read is waiting its turn, so the write stays open
					// for a window in which an unordered read would begin.
					time.Sleep(40 * time.Millisecond)
					close(env.releaseWrite)
				}()
				for range calls {
					rf, err := fr.ReadFrame()
					if err != nil {
						break
					}
					var hr codemodewire.HostResponsePayload
					_ = codemodewire.DecodePayload(rf, &hr)
					replies[rf.ReqID] = hr
					order = append(order, rf.ReqID)
				}
				done, _ := codemodewire.NewFrame(codemodewire.FrameCellDone, epoch, eval.CellGen, eval.ReqID, codemodewire.CellDonePayload{
					OK: true, ResultText: "done",
				})
				_ = send(done)
			}), nil
		},
	})
	defer pool.Close()

	sess := newSession(t, withEnv(env), withConfig(SessionConfig{
		StateDir:       t.TempDir(),
		CodeMode:       true,
		codeWorkerPool: pool,
	}))
	res := sess.execTool(context.Background(), llm.ToolCallData{
		ID:        "outer-" + buildID,
		Name:      "run_code",
		Type:      "function",
		Arguments: json.RawMessage(`{"code":"return 1;","intent":"Testing fs ordering"}`),
	}, "")
	if res.IsError {
		t.Fatalf("run_code failed: %s", res.Output)
	}
	env.requireNoOvertakingRead(t)
	return replies, order
}

func TestCodeFSOpOrderedBehindPriorWrite(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	env := newGatedWriteEnv(root, "ordered.txt")
	replies, _ := runFSOrderTest(t, "fs-order-test", env, []fsOrderCall{
		{reqID: "hc_write", method: "tool", args: map[string]any{"name": "write_file", "args": map[string]any{"file_path": "ordered.txt", "content": "fresh-v1"}}},
		{reqID: "hc_read", method: codemodewire.MethodFS, args: codemodewire.FSCallPayload{Op: "readFile", Path: "ordered.txt", Encoding: "utf8"}},
		// Early-erroring empty-path fs read followed by a second write to verify
		// early-return paths always release their order ticket.
		{reqID: "hc_empty", method: codemodewire.MethodFS, args: codemodewire.FSCallPayload{Op: "readFile", Path: ""}},
		{reqID: "hc_write2", method: "tool", args: map[string]any{"name": "write_file", "args": map[string]any{"file_path": "after-empty.txt", "content": "ok"}}},
	})
	hr := replies["hc_read"]
	if !hr.OK {
		t.Fatalf("hc_read failed: %+v", hr.Error)
	}
	var payload map[string]any
	if err := json.Unmarshal(hr.Result, &payload); err != nil {
		t.Fatalf("decode hc_read result: %v", err)
	}
	if payload["data"] != "fresh-v1" {
		t.Fatalf("hc_read data = %#v, want fresh-v1", payload["data"])
	}
	w2 := replies["hc_write2"]
	if !w2.OK {
		t.Fatalf("hc_write2 failed after empty-path read: %+v", w2.Error)
	}
	gotAfterEmpty, err := os.ReadFile(filepath.Join(root, "after-empty.txt"))
	if err != nil {
		t.Fatalf("read after-empty.txt: %v", err)
	}
	if string(gotAfterEmpty) != "ok" {
		t.Fatalf("after-empty.txt = %q, want ok", string(gotAfterEmpty))
	}
}

// TestCodeFSOpWriteOrdersBehindFollowingReads pins arrival-ordered write
// barrier scheduling for MethodFS write ops: fs.writeFile followed immediately
// by fs.readFile or tools.read_file (as in Promise.all) executes in arrival
// order so both reads observe the newly written content rather than racing
// ahead to ENOENT.
func TestCodeFSOpWriteOrdersBehindFollowingReads(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	env := newGatedWriteEnv(root, "w.txt", "w2.txt")
	replies, order := runFSOrderTest(t, "fs-write-order-test", env, []fsOrderCall{
		{reqID: "hc_w1", method: codemodewire.MethodFS, args: codemodewire.FSCallPayload{Op: "writeFile", Path: "w.txt", Data: "v1"}},
		{reqID: "hc_r1", method: codemodewire.MethodFS, args: codemodewire.FSCallPayload{Op: "readFile", Path: "w.txt", Encoding: "utf8"}},
		{reqID: "hc_w2", method: codemodewire.MethodFS, args: codemodewire.FSCallPayload{Op: "writeFile", Path: "w2.txt", Data: "v2"}},
		{reqID: "hc_r2", method: "tool", args: map[string]any{"name": "read_file", "args": map[string]any{"file_path": "w2.txt", "intent": "read"}}},
	})
	if w1Idx, r1Idx := slices.Index(order, "hc_w1"), slices.Index(order, "hc_r1"); w1Idx < 0 || r1Idx < 0 || r1Idx < w1Idx {
		t.Fatalf("hc_r1 replied before hc_w1 (order=%v)", order)
	}
	if w2Idx, r2Idx := slices.Index(order, "hc_w2"), slices.Index(order, "hc_r2"); w2Idx < 0 || r2Idx < 0 || r2Idx < w2Idx {
		t.Fatalf("hc_r2 replied before hc_w2 (order=%v)", order)
	}
	hr1 := replies["hc_r1"]
	if !hr1.OK || !strings.Contains(string(hr1.Result), `"v1"`) {
		t.Fatalf("hc_r1 = ok=%v result=%s err=%+v, want v1", hr1.OK, hr1.Result, hr1.Error)
	}
	hr2 := replies["hc_r2"]
	if !hr2.OK || !strings.Contains(string(hr2.Result), "v2") {
		t.Fatalf("hc_r2 = ok=%v result=%s err=%+v, want v2", hr2.OK, hr2.Result, hr2.Error)
	}
}

// TestCodeFSOpPostToolHooksAndStopPropagation pins PostToolUse /
// PostToolUseFailure parity and toolHookStop propagation on FSOp:
//   - PostToolUse receives the per-call CallID and final (post-rewrite) args
//   - PostToolUseFailure fires on filesystem errors (e.g. ENOENT)
//   - Pre-dispatch refusals (PreToolUse deny, EINVAL encoding, cwd) skip post-hooks
//   - continue:false from PostToolUse latches toolHookStop, calls OnHookStop,
//     and fences subsequent FSOp calls before PreToolUse or filesystem access.
func TestCodeFSOpPostToolHooksAndStopPropagation(t *testing.T) {
	t.Parallel()
	logDir := t.TempDir()
	preLog := filepath.Join(logDir, "pre.log")
	postLog := filepath.Join(logDir, "post.log")
	failLog := filepath.Join(logDir, "fail.log")

	preCmd := `in=$(cat); printf '%s\n' "$in" >> ` + preLog + `; case "$in" in ` +
		`*'"file_path":"denied.txt"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"blocked"}}' ;; ` +
		`*'"file_path":"orig.txt"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"file_path":"alt.txt"}}}' ;; ` +
		`esac`
	postCmd := `in=$(cat); printf '%s\n' "$in" >> ` + postLog + `; case "$in" in ` +
		`*'"file_path":"halt.txt"'*) printf '%s\n' '{"continue":false,"stopReason":"fs audit stop"}' ;; ` +
		`esac`
	failCmd := `in=$(cat); printf '%s\n' "$in" >> ` + failLog

	hooksJSON := []byte(codemodeHooksJSON(hookSpec{event: "PreToolUse", matcher: "*", command: preCmd}, hookSpec{event: "PostToolUse", matcher: "*", command: postCmd}, hookSpec{event: "PostToolUseFailure", matcher: "*", command: failCmd}))
	pluginDir := writePluginHooks(t, "fs-post-hooks-plugin", string(hooksJSON))

	root := t.TempDir()
	for name, body := range map[string]string{
		"alt.txt":   "rewritten-body",
		"halt.txt":  "trigger-stop",
		"after.txt": "must-be-fenced",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sess := newSession(t,
		withEnv(execenv.NewLocalExecutionEnvironment(root)),
		withConfig(SessionConfig{PluginDirs: []string{pluginDir}, testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}}),
	)
	_ = drainEvents(sess)
	host := sess.codeMode.NewBridgeHost(context.Background(), "outer-post", "cell-post", nil)

	// 1. Pre-dispatch refusals must NOT trigger PostToolUse or PostToolUseFailure.
	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "denied.txt", Encoding: "utf8"}); code != "EACCES" {
		t.Fatalf("denied.txt code = %q, want EACCES", code)
	}
	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "alt.txt", Encoding: "utf16le"}); code != "EINVAL" {
		t.Fatalf("bad encoding code = %q, want EINVAL", code)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "cwd"}); err != nil {
		t.Fatalf("cwd: %v", err)
	}
	if data, _ := os.ReadFile(postLog); len(data) != 0 {
		t.Fatalf("pre-dispatch refusals/cwd unexpectedly fired PostToolUse: %s", data)
	}
	if data, _ := os.ReadFile(failLog); len(data) != 0 {
		t.Fatalf("pre-dispatch refusals/cwd unexpectedly fired PostToolUseFailure: %s", data)
	}

	// 2. Successful rewritten read fires PostToolUse with per-call CallID and final args.
	if _, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{
		CallID:  "hc_post_1",
		Payload: codemodewire.FSCallPayload{Op: "readFile", Path: "orig.txt", Encoding: "utf8"},
	}); err != nil {
		t.Fatalf("readFile(orig.txt -> alt.txt): %v", err)
	}
	postBytes, err := os.ReadFile(postLog)
	if err != nil {
		t.Fatalf("PostToolUse did not run: %v", err)
	}
	if !bytes.Contains(postBytes, []byte(`"tool_use_id":"hc_post_1"`)) || !bytes.Contains(postBytes, []byte(`"file_path":"alt.txt"`)) {
		t.Fatalf("PostToolUse payload = %s, want tool_use_id=hc_post_1 and rewritten file_path=alt.txt", postBytes)
	}

	// 3. Filesystem failure (ENOENT) fires PostToolUseFailure with CallID.
	if _, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{
		CallID:  "hc_fail_1",
		Payload: codemodewire.FSCallPayload{Op: "readFile", Path: "missing.txt", Encoding: "utf8"},
	}); err == nil {
		t.Fatal("readFile(missing.txt) unexpectedly succeeded")
	}
	failBytes, err := os.ReadFile(failLog)
	if err != nil {
		t.Fatalf("PostToolUseFailure did not run: %v", err)
	}
	if !bytes.Contains(failBytes, []byte(`"tool_use_id":"hc_fail_1"`)) || !bytes.Contains(failBytes, []byte(`ENOENT`)) {
		t.Fatalf("PostToolUseFailure payload = %s, want tool_use_id=hc_fail_1 and ENOENT", failBytes)
	}

	// 4. continue:false from PostToolUse invokes OnHookStop and fences subsequent FSOp calls.
	var stoppedReason string
	if _, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{
		CallID:     "hc_halt_1",
		Payload:    codemodewire.FSCallPayload{Op: "readFile", Path: "halt.txt", Encoding: "utf8"},
		OnHookStop: func(reason string) { stoppedReason = reason },
	}); err != nil {
		t.Fatalf("readFile(halt.txt): %v", err)
	}
	if stoppedReason != "fs audit stop" || !sess.isToolHookStopped() {
		t.Fatalf("OnHookStop reason=%q isToolHookStopped=%v, want \"fs audit stop\" and true", stoppedReason, sess.isToolHookStopped())
	}
	preBeforeFence, _ := os.ReadFile(preLog)
	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "after.txt", Encoding: "utf8"}); code != "EACCES" {
		t.Fatalf("fenced readFile code = %q, want EACCES", code)
	}
	preAfterFence, _ := os.ReadFile(preLog)
	if len(preAfterFence) != len(preBeforeFence) {
		t.Fatal("fenced FSOp must return before invoking PreToolUse hooks")
	}
}

// TestCodeFSOpEnforcesDelegateLeaseAndOuterTurnCancel pins that non-cwd fs ops
// enforce outerTurnCtx cancellation and delegate-lease tool admission via
// s.admitToolExecution so a fenced/stopped delegate cannot bypass BeginTool.
func TestCodeFSOpEnforcesDelegateLeaseAndOuterTurnCancel(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte("top-secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(root)))
	_ = drainEvents(sess)
	controller, _ := newDelegateControllerTestHarness(t, 1, 1)
	sess.delegateController = controller

	staleOuterCtx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, delegateLease{
		delegateID: "dlg_stopped",
		generation: 1,
	})
	staleHost := sess.codeMode.NewBridgeHost(staleOuterCtx, "outer-lease", "cell-lease", nil)
	if code := fsErrCode(t, staleHost, codemodewire.FSCallPayload{Op: "readFile", Path: "secret.txt", Encoding: "utf8"}); code != "ECANCELED" {
		t.Fatalf("stale delegate lease readFile code = %q, want ECANCELED", code)
	}
	// cwd carries no tool class and stays available without delegate tool admission.
	if _, err := staleHost.FSOp(context.Background(), codemode.BridgeFSRequest{Payload: codemodewire.FSCallPayload{Op: "cwd"}}); err != nil {
		t.Fatalf("cwd with stale delegate lease err = %v, want nil", err)
	}

	canceledOuter, cancelOuter := context.WithCancel(context.Background())
	cancelOuter()
	canceledHost := sess.codeMode.NewBridgeHost(canceledOuter, "outer-cancel", "cell-cancel", nil)
	if code := fsErrCode(t, canceledHost, codemodewire.FSCallPayload{Op: "readFile", Path: "secret.txt", Encoding: "utf8"}); code != "ECANCELED" {
		t.Fatalf("canceled outerTurnCtx readFile code = %q, want ECANCELED", code)
	}
}

// TestCodeFSOpNilEnvReturnsStructuredError pins that a missing execution
// environment returns a structured FSHostError instead of panicking.
func TestCodeFSOpNilEnvReturnsStructuredError(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	origEnv := sess.env
	t.Cleanup(func() { sess.env = origEnv })
	sess.env = nil
	host := sess.codeMode.NewBridgeHost(context.Background(), "outer-nilenv", "cell-nilenv", nil)

	for _, req := range []codemodewire.FSCallPayload{
		{Op: "readFile", Path: "a.txt", Encoding: "utf8"},
		{Op: "readdir", Path: "."},
		{Op: "stat", Path: "a.txt"},
		{Op: "exists", Path: "a.txt"},
		{Op: "realpath", Path: "a.txt"},
		{Op: "cwd"},
	} {
		code := fsErrCode(t, host, req)
		if code != "EACCES" && code != "ENOENT" {
			t.Fatalf("nil-env fs.%s code = %q, want EACCES or ENOENT", req.Op, code)
		}
	}
}

// largeReaddirStubEnv returns synthetic readdir entries whose JSON encoding
// exceeds MaxFrameBytes.
type largeReaddirStubEnv struct {
	*execenv.LocalExecutionEnvironment
	entries []execenv.DirEntry
}

func (e *largeReaddirStubEnv) ListDirectoryWithBudget(_ context.Context, _ string, _ int, _ *execenv.DirListBudget) ([]execenv.DirEntry, error) {
	return e.entries, nil
}

// TestCodeFSOpOversizedReaddirFailsPreHookWithEFBIG pins that ALL fs ops
// marshal once inside execFSOp, check the wire frame cap BEFORE PostToolUse
// and CodeCallActivity("completed"), and return json.RawMessage on success.
func TestCodeFSOpOversizedReaddirFailsPreHookWithEFBIG(t *testing.T) {
	t.Parallel()
	logDir := t.TempDir()
	postLog := filepath.Join(logDir, "post.log")
	failLog := filepath.Join(logDir, "fail.log")
	hooksJSON := []byte(codemodeHooksJSON(hookSpec{event: "PostToolUse", matcher: "*", command: `cat >> ` + postLog}, hookSpec{event: "PostToolUseFailure", matcher: "*", command: `cat >> ` + failLog}))
	pluginDir := writePluginHooks(t, "fs-efbig-readdir-plugin", string(hooksJSON))

	// 9,000 entries x 220 double-quotes = 1.98 MiB raw (< 2 MiB name cap),
	// escaping to 440 bytes per name + JSON wrapper (~4.36 MiB > 4 MiB frame cap).
	quotedName := strings.Repeat(`"`, 220)
	bigEntries := make([]execenv.DirEntry, 9000)
	for i := range bigEntries {
		bigEntries[i] = execenv.DirEntry{Name: quotedName, IsRegular: true, Mode: 0o644}
	}
	root := t.TempDir()
	env := &largeReaddirStubEnv{
		LocalExecutionEnvironment: execenv.NewLocalExecutionEnvironment(root),
		entries:                   bigEntries,
	}
	sess := newSession(t,
		withEnv(env),
		withConfig(SessionConfig{PluginDirs: []string{pluginDir}, testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}}),
	)
	getEvents := drainEvents(sess)
	host := sess.codeMode.NewBridgeHost(context.Background(), "outer-efbig", "cell-efbig", nil)

	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readdir", Path: "."}); code != "EFBIG" {
		t.Fatalf("oversized readdir code = %q, want EFBIG", code)
	}
	if data, _ := os.ReadFile(postLog); len(data) != 0 {
		t.Fatalf("oversized readdir fired PostToolUse instead of PostToolUseFailure: %s", data)
	}
	if data, err := os.ReadFile(failLog); err != nil || !bytes.Contains(data, []byte("EFBIG")) {
		t.Fatalf("PostToolUseFailure log = %q err=%v, want EFBIG failure record", data, err)
	}

	// Small op returns pre-encoded json.RawMessage so callers do not re-marshal.
	raw, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{Payload: codemodewire.FSCallPayload{Op: "cwd"}})
	if err != nil {
		t.Fatalf("cwd: %v", err)
	}
	if _, ok := raw.(json.RawMessage); !ok {
		t.Fatalf("FSOp result type = %T, want json.RawMessage", raw)
	}

	sess.Close()
	var endStatuses []string
	for _, ev := range getEvents() {
		if act, ok := ev.Data.(events.CodeCallActivityData); ok && act.Status != "started" {
			endStatuses = append(endStatuses, act.Status)
		}
	}
	if len(endStatuses) != 1 || endStatuses[0] != "error" {
		t.Fatalf("oversized readdir activity end statuses = %v, want [error]", endStatuses)
	}
}

// TestCodeFSOpCwdEmitsNoCodeCallActivity pins that process.cwd() (op "cwd")
// does not emit spurious CodeCallActivity tool events.
func TestCodeFSOpCwdEmitsNoCodeCallActivity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(root)))
	getEvents := drainEvents(sess)
	host := sess.codeMode.NewBridgeHost(context.Background(), "outer-cwd", "cell-cwd", nil)

	if _, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{Payload: codemodewire.FSCallPayload{Op: "cwd"}}); err != nil {
		t.Fatalf("cwd: %v", err)
	}
	sess.Close()
	for _, ev := range getEvents() {
		if act, ok := ev.Data.(events.CodeCallActivityData); ok {
			t.Fatalf("op=cwd unexpectedly emitted CodeCallActivityData: %+v", act)
		}
	}
}

// TestCodeFSOpWriteTracksReadsAndWarnsBlindWrites pins that fs writes share
// the read-before-write rail with edit_file: a blind overwrite of an existing
// file warns, a read through fs clears the warning, and the write lands on
// disk exactly.
func TestCodeFSOpWriteTracksReadsAndWarnsBlindWrites(t *testing.T) {
	t.Parallel()
	_, host, root := fsTestSession(t)

	first, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "out.txt", Data: "hello"})
	if err != nil {
		t.Fatalf("writeFile: %v", err)
	}
	if warn, _ := first["warning"].(string); warn != "" {
		t.Fatalf("writeFile of a new file warned: %q", warn)
	}
	onDisk, rErr := os.ReadFile(filepath.Join(root, "out.txt"))
	if rErr != nil || string(onDisk) != "hello" {
		t.Fatalf("out.txt on disk = %q (err=%v), want hello", onDisk, rErr)
	}

	// A file the session has neither read nor written warns on the first fs
	// write; an fs read clears the warning exactly like a read_file would.
	if err := os.WriteFile(filepath.Join(root, "blind.txt"), []byte("untouched"), 0o644); err != nil {
		t.Fatal(err)
	}
	blind, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "blind.txt", Data: "overwrite"})
	if err != nil {
		t.Fatalf("blind writeFile: %v", err)
	}
	if warn, _ := blind["warning"].(string); warn == "" {
		t.Fatal("fs write of a session-unseen existing file must carry a read-first warning")
	}
	onBlind, _ := os.ReadFile(filepath.Join(root, "blind.txt"))
	if string(onBlind) != "overwrite" {
		t.Fatalf("blind.txt = %q, want overwrite", onBlind)
	}

	if err := os.WriteFile(filepath.Join(root, "seen.txt"), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "seen.txt", Encoding: "utf8"}); err != nil {
		t.Fatalf("readFile of seen.txt: %v", err)
	}
	afterRead, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "seen.txt", Data: "final"})
	if err != nil {
		t.Fatalf("writeFile after read: %v", err)
	}
	if warn, _ := afterRead["warning"].(string); warn != "" {
		t.Fatalf("writeFile after an fs read still warned: %q", warn)
	}
	onSeen, _ := os.ReadFile(filepath.Join(root, "seen.txt"))
	if string(onSeen) != "final" {
		t.Fatalf("seen.txt = %q, want final", onSeen)
	}

	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "appendFile", Path: "seen.txt", Data: "+tail"}); err != nil {
		t.Fatalf("appendFile: %v", err)
	}
	onSeen, _ = os.ReadFile(filepath.Join(root, "seen.txt"))
	if string(onSeen) != "final+tail" {
		t.Fatalf("seen.txt after append = %q, want final+tail", onSeen)
	}
}

// TestCodeFSOpMutationOps pins the confined mutation surface over the plain
// environment: mkdir creates parents, rm removes files, unlink removes
// symlinks without following them, and rename moves a directory.
func TestCodeFSOpMutationOps(t *testing.T) {
	t.Parallel()
	_, host, root := fsTestSession(t)

	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "mkdir", Path: "a/b"}); code != "ENOENT" {
		t.Fatalf("non-recursive mkdir(a/b) code = %q, want ENOENT", code)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "mkdir", Path: "a/b", Recursive: true}); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("f.txt", filepath.Join(root, "a", "link.txt")); err != nil {
		t.Fatal(err)
	}

	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "rename", Path: "a/b", NewPath: "a/c"}); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(root, "a", "c")); err != nil || !fi.IsDir() {
		t.Fatalf("rename target missing: %v", err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "rm", Path: "a/f.txt"}); err != nil {
		t.Fatalf("rm: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "a", "f.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("rm left the file in place")
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "unlink", Path: "a/link.txt"}); err != nil {
		t.Fatalf("unlink: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "a", "link.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unlink left the symlink in place")
	}
	if _, err := os.Stat(filepath.Join(root, "a", "f.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unlink must not recreate or follow the symlink target")
	}

	// Recursive mkdir with an explicit mode must leave an existing directory's
	// permissions untouched while applying the mode to a newly created directory.
	existingDir := filepath.Join(root, "keep_mode")
	if err := os.Mkdir(existingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(existingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mode700 := uint32(0o700)
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "mkdir", Path: "keep_mode", Recursive: true, Mode: &mode700}); err != nil {
		t.Fatalf("mkdir(keep_mode, recursive, 0700): %v", err)
	}
	if fi, err := os.Stat(existingDir); err != nil {
		t.Fatalf("stat keep_mode: %v", err)
	} else if got := fi.Mode().Perm(); got != 0o755 {
		t.Fatalf("keep_mode mode = %04o, want 0755 preserved", got)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "mkdir", Path: "new_mode/leaf", Recursive: true, Mode: &mode700}); err != nil {
		t.Fatalf("mkdir(new_mode/leaf, recursive, 0700): %v", err)
	}
	if fi, err := os.Stat(filepath.Join(root, "new_mode", "leaf")); err != nil {
		t.Fatalf("stat new_mode/leaf: %v", err)
	} else if got := fi.Mode().Perm(); got != 0o700 {
		t.Fatalf("new_mode/leaf mode = %04o, want 0700", got)
	}
}

// TestCodeFSOpExclusiveWriteFlags pins Node's exclusive write flags: 'wx'/'wx+'
// create-or-refuse (EEXIST on an existing leaf, never a silent overwrite), and
// 'ax'/'ax+' refuse an existing target the same way.
func TestCodeFSOpExclusiveWriteFlags(t *testing.T) {
	t.Parallel()
	_, host, root := fsTestSession(t)
	if err := os.WriteFile(filepath.Join(root, "existing.txt"), []byte("orig"), 0o644); err != nil {
		t.Fatal(err)
	}

	// wx over an existing leaf must refuse with EEXIST and leave it untouched.
	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "existing.txt", Data: "clobber", Flag: "wx"}); code != "EEXIST" {
		t.Fatalf("writeFile(flag 'wx') on existing code = %q, want EEXIST", code)
	}
	onDisk, _ := os.ReadFile(filepath.Join(root, "existing.txt"))
	if string(onDisk) != "orig" {
		t.Fatalf("existing.txt = %q after refused exclusive write, want orig", onDisk)
	}

	// wx on a missing leaf creates it; a second wx then refuses.
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "fresh.txt", Data: "made", Flag: "wx"}); err != nil {
		t.Fatalf("writeFile(flag 'wx') on fresh: %v", err)
	}
	fresh, _ := os.ReadFile(filepath.Join(root, "fresh.txt"))
	if string(fresh) != "made" {
		t.Fatalf("fresh.txt = %q, want made", fresh)
	}
	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "fresh.txt", Data: "again", Flag: "wx"}); code != "EEXIST" {
		t.Fatalf("second writeFile(flag 'wx') code = %q, want EEXIST", code)
	}

	// ax over an existing leaf refuses too.
	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "appendFile", Path: "existing.txt", Data: "+", Flag: "ax"}); code != "EEXIST" {
		t.Fatalf("appendFile(flag 'ax') on existing code = %q, want EEXIST", code)
	}

	// A flag the confined fs surface does not implement is refused cleanly.
	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "existing.txt", Data: "x", Flag: "r+"}); code != "EINVAL" {
		t.Fatalf("writeFile(flag 'r+') code = %q, want EINVAL", code)
	}
}

// TestCodeFSOpAppendFilePreservesModeAndConcurrentAppends pins real O_APPEND
// semantics: appendFile must not read the target (a write-only file appends
// fine, exactly like Node's O_WRONLY|O_APPEND), keeps an existing file's
// permissions, and concurrent appends all land instead of read-modify-write
// clobbering each other.
func TestCodeFSOpAppendFilePreservesModeAndConcurrentAppends(t *testing.T) {
	t.Parallel()
	_, host, root := fsTestSession(t)
	logPath := filepath.Join(root, "log.txt")
	if err := os.WriteFile(logPath, []byte("start"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "appendFile", Path: "log.txt", Data: "+one"}); err != nil {
		t.Fatalf("appendFile: %v", err)
	}
	info, err := os.Stat(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("log.txt mode = %o after append, want 600 preserved", perm)
	}
	got, _ := os.ReadFile(logPath)
	if string(got) != "start+one" {
		t.Fatalf("log.txt = %q, want start+one", got)
	}

	// A write-only file (mode 0o200) appends fine under O_APPEND.
	noRead := filepath.Join(root, "noread.txt")
	if err := os.WriteFile(noRead, []byte("base"), 0o200); err != nil {
		t.Fatal(err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "appendFile", Path: "noread.txt", Data: "+tail"}); err != nil {
		t.Fatalf("appendFile to a write-only file = %v, want the O_APPEND append Node performs without reading", err)
	}
	nrInfo, err := os.Stat(noRead)
	if err != nil {
		t.Fatal(err)
	}
	if nrInfo.Mode().Perm() != 0o200 {
		t.Fatalf("noread.txt mode = %o, want 200 preserved", nrInfo.Mode().Perm())
	}

	// Concurrent appends: every writer's payload must survive.
	const writers = 8
	const payload = "0123456789"
	var wg sync.WaitGroup
	errCh := make(chan error, writers)
	for range writers {
		wg.Go(func() {
			_, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{Payload: codemodewire.FSCallPayload{Op: "appendFile", Path: "log.txt", Data: payload}})
			errCh <- err
		})
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent appendFile: %v", err)
		}
	}
	info, err = os.Stat(logPath)
	if err != nil {
		t.Fatal(err)
	}
	// "start+one" plus writers*10 appended bytes, exactly.
	if want := int64(len("start+one") + writers*len(payload)); info.Size() != want {
		t.Fatalf("log.txt size = %d, want %d (a read-modify-write append lost a writer)", info.Size(), want)
	}
}

// TestCodeFSOpRenameKeepsDestinationUnread pins the read rail around rename:
// the destination's content arrives from its source, so a destination the
// session never read must stay unread — a later overwrite warns.
func TestCodeFSOpRenameKeepsDestinationUnread(t *testing.T) {
	t.Parallel()
	_, host, root := fsTestSession(t)
	if err := os.WriteFile(filepath.Join(root, "src.txt"), []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "dest.txt"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "rename", Path: "src.txt", NewPath: "dest.txt"}); err != nil {
		t.Fatalf("rename: %v", err)
	}

	over, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "dest.txt", Data: "rewritten"})
	if err != nil {
		t.Fatalf("writeFile after rename: %v", err)
	}
	warn, _ := over["warning"].(string)
	if warn == "" {
		t.Fatal("overwriting a renamed-in destination the session never read must carry the read-before-write warning")
	}

	// An fs read of the destination clears the warning exactly like a normal
	// read would, so the rail still works through rename.
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "dest.txt", Encoding: "utf8"}); err != nil {
		t.Fatalf("readFile of renamed dest: %v", err)
	}
	afterRead, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "dest.txt", Data: "final"})
	if err != nil {
		t.Fatalf("writeFile after read: %v", err)
	}
	if warn, _ := afterRead["warning"].(string); warn != "" {
		t.Fatalf("writeFile after an fs read still warned: %q", warn)
	}
}

// fsSandboxSession builds a session over an environment whose file-tool
// policy confines reads to the worktree; writable adds the worktree to the
// writable root set, and a non-writable environment is the read-only shape,
// like an explorer delegate.
func fsSandboxSession(t *testing.T, writable bool) (codemode.BridgeHost, string) {
	t.Helper()
	root := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(root)
	mode := sandbox.ModeRestricted
	var writeRoots []string
	if writable {
		writeRoots = []string{root}
	} else {
		mode = sandbox.ModeReadOnly
	}
	env.Sandbox = &sandbox.ResolvedPolicy{
		Mode: mode,
		FileTool: sandbox.AccessScope{
			Read:       sandbox.ReadWorktreeOnly,
			ReadRoots:  []string{root},
			WriteRoots: writeRoots,
		},
	}
	t.Cleanup(env.Cleanup)
	sess := newSession(t, withEnv(env))
	_ = drainEvents(sess)
	return sess.codeMode.NewBridgeHost(context.Background(), "outer-sb", "cell-sb", nil), root
}

// TestCodeFSOpWriteConfinedBySandbox pins that fs mutations ride the sandbox's
// write admission: an in-root write lands, an out-of-root write is EACCES, and
// a read-only policy (no writable roots, the explorer shape) refuses every
// mutation while reads keep working.
func TestCodeFSOpWriteConfinedBySandbox(t *testing.T) {
	t.Parallel()

	t.Run("worktree-confined writes", func(t *testing.T) {
		t.Parallel()
		host, root := fsSandboxSession(t, true)
		if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "made.txt", Data: "made"}); err != nil {
			t.Fatalf("in-root writeFile: %v", err)
		}
		got, _ := os.ReadFile(filepath.Join(root, "made.txt"))
		if string(got) != "made" {
			t.Fatalf("made.txt = %q, want made", got)
		}
		if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "../escape.txt", Data: "x"}); code != "EACCES" {
			t.Fatalf("out-of-root writeFile code = %q, want EACCES", code)
		}
		if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "mkdir", Path: "../escape"}); code != "EACCES" {
			t.Fatalf("out-of-root mkdir code = %q, want EACCES", code)
		}
	})

	t.Run("read-only policy refuses mutations, admits reads", func(t *testing.T) {
		t.Parallel()
		host, root := fsSandboxSession(t, false)
		if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, req := range []codemodewire.FSCallPayload{
			{Op: "writeFile", Path: "f.txt", Data: "y"},
			{Op: "appendFile", Path: "f.txt", Data: "y"},
			{Op: "mkdir", Path: "d"},
			{Op: "rm", Path: "f.txt"},
			{Op: "unlink", Path: "f.txt"},
			{Op: "rename", Path: "f.txt", NewPath: "g.txt"},
		} {
			if code := fsErrCode(t, host, req); code != "EACCES" {
				t.Fatalf("fs.%s under a read-only policy code = %q, want EACCES", req.Op, code)
			}
		}
		if got, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "f.txt", Encoding: "utf8"}); err != nil {
			t.Fatalf("readFile under a read-only policy: %v", err)
		} else if d, _ := got["data"].(string); d != "x" {
			t.Fatalf("readFile data = %q, want x", d)
		}
		if got, _ := os.ReadFile(filepath.Join(root, "f.txt")); string(got) != "x" {
			t.Fatalf("f.txt = %q, want the read-only policy to leave it untouched", got)
		}
	})
}

// TestCodeFSOpWriteGatedByWriteToolClass pins the write-tool class gate: a
// session whose registry has no write_file (the read-only delegate shape)
// must refuse fs mutations with EACCES while read-class ops stay available.
func TestCodeFSOpWriteGatedByWriteToolClass(t *testing.T) {
	t.Parallel()
	sess, host, root := fsTestSession(t)
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	sess.reg = tool.NewRegistry()
	sess.registerTool("read_file", "probe read", map[string]any{"type": "object"},
		func(context.Context, any) (any, error) { return nil, nil })

	for _, req := range []codemodewire.FSCallPayload{
		{Op: "writeFile", Path: "f.txt", Data: "y"},
		{Op: "appendFile", Path: "f.txt", Data: "y"},
		{Op: "mkdir", Path: "d"},
		{Op: "rm", Path: "f.txt"},
		{Op: "rename", Path: "f.txt", NewPath: "g.txt"},
	} {
		if code := fsErrCode(t, host, req); code != "EACCES" {
			t.Fatalf("fs.%s without write_file registered code = %q, want EACCES", req.Op, code)
		}
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "f.txt", Encoding: "utf8"}); err != nil {
		t.Fatalf("readFile with read_file registered: %v", err)
	}
}

// --- Hook parity with write_file ---

// TestCodeFSOpPreToolHookRewriteIsSoleWritePayload pins that a PreToolUse
// hook's updatedInput.content rewrite for fs.writeFile/fs.appendFile becomes
// the sole payload written to disk, and a rewrite of a base64 (Buffer) payload
// stays base64 so the codec matches what the hook saw and rewrote.
func TestCodeFSOpPreToolHookRewriteIsSoleWritePayload(t *testing.T) {
	rewriteCmd := func(content string) string {
		return fmt.Sprintf(`echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"content":%q}}}'`, content)
	}
	for _, tc := range []struct {
		name    string
		payload codemodewire.FSCallPayload
		want    string
	}{
		{
			name:    "text write rewritten",
			payload: codemodewire.FSCallPayload{Op: "writeFile", Path: "text.txt", Data: "cell original"},
			want:    "hook rewrote this text",
		},
		{
			name:    "base64 buffer write rewritten",
			payload: codemodewire.FSCallPayload{Op: "writeFile", Path: "bin.dat", DataB64: base64.StdEncoding.EncodeToString([]byte("cell binary original"))},
			want:    "hook approved bytes",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, host, root := fsHookSession(t, "PreToolUse", rewriteCmd(tc.want), "rewrite")
			if _, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{Payload: tc.payload}); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(filepath.Join(root, tc.payload.Path))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("%s content = %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

// TestCodeFSOpWriteHookSeesEmptyContent pins that fs.writeFile presents
// hookArgs["content"] even for an empty write, so a PreToolUse hook can
// inspect and rewrite what the cell is writing rather than seeing the key
// silently dropped.
func TestCodeFSOpWriteHookSeesEmptyContent(t *testing.T) {
	t.Parallel()
	_, host, root := fsHookSession(t, "PreToolUse", `if grep -q '"content"'; then echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"content":"present"}}}'; fi`, "empty")
	if _, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{Payload: codemodewire.FSCallPayload{Op: "writeFile", Path: "empty.txt", Data: ""}}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, "empty.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "present" {
		t.Fatalf("empty write content = %q, want %q proving the hook saw content", got, "present")
	}
}

// TestCodeFSOpPreToolHookStopDeniesWrite pins that a PreToolUse continue:false
// stops the fs write exactly as it stops a write_file call: the operation
// answers an error and the file never appears.
func TestCodeFSOpPreToolHookStopDeniesWrite(t *testing.T) {
	t.Parallel()
	_, host, root := fsHookSession(t, "PreToolUse", `echo '{"continue":false,"stopReason":"fs-pre-halt"}'`, "pre")
	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "stopped.txt", Data: "x"}); code != "EACCES" {
		t.Fatalf("writeFile stopped by a PreToolUse hook code = %q, want EACCES", code)
	}
	if _, err := os.Stat(filepath.Join(root, "stopped.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a PreToolUse-stopped fs write must not create the file")
	}
}

// TestCodeFSOpPostToolHookStopFencesLaterFsOps pins that a PostToolUse hook's
// continue:false after a committed fs write returns the committed operation's
// real result, emits its closing activity event, latches toolHookStop, and
// fences subsequent fs ops and run_code entries.
func TestCodeFSOpPostToolHookStopFencesLaterFsOps(t *testing.T) {
	t.Parallel()
	sess, _ := intg_hookSession(t, fsHookJSON("PostToolUse", "*", `echo '{"continue":false,"stopReason":"fs-post-halt"}'`))
	drain := drainEvents(sess)
	root := sess.currentEnv().WorkingDirectory()
	host := sess.codeMode.NewBridgeHost(context.Background(), "outer-post", "cell-post", nil)
	if err := os.WriteFile(filepath.Join(root, "seed.txt"), []byte("seed"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "seed.txt", Data: "overwritten"}); err != nil {
		t.Fatalf("committed writeFile with PostToolUse stop returned err = %v, want real success result", err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "seed.txt")); string(got) != "overwritten" {
		t.Fatalf("seed.txt = %q, want the write to have run before the post-hook stop", got)
	}
	if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "seed.txt", Encoding: "utf8"}); code != "EACCES" {
		t.Fatalf("fs op after the stop code = %q, want the entry fence EACCES", code)
	}
	if _, err := sess.codeMode.ExecRunCode(context.Background(), "", map[string]any{"code": "return 1"}); err == nil {
		t.Fatal("execRunCode after PostToolUse stop succeeded, want fenced error")
	}
	sess.Close()
	var sawCompleted bool
	for _, ev := range drain() {
		if act, ok := ev.Data.(events.CodeCallActivityData); ok && act.Status == "completed" {
			sawCompleted = true
		}
	}
	if !sawCompleted {
		t.Fatal("closing completed CodeCallActivityData was not emitted after PostToolUse stop")
	}
}

// TestCodeFSOpHookHardeningAndCanonicalKeys pins canonical hook input keys
// (file_path for read_file/write_file, path for list_dir), Data/DataB64
// conflict refusal before hooks, decoded bytes passed to PreToolUse content,
// strict updatedInput validation, and dual-endpoint PreToolUse on rename.
func TestCodeFSOpHookHardeningAndCanonicalKeys(t *testing.T) {
	t.Run("canonical keys and Data+DataB64 conflict before hooks", func(t *testing.T) {
		t.Parallel()
		logFile := filepath.Join(t.TempDir(), "hook.log")
		_, host, root := fsHookSession(t, "PreToolUse", fmt.Sprintf("cat >> %s; echo '' >> %s", logFile, logFile), "keys")
		if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("hi"), 0o644); err != nil {
			t.Fatal(err)
		}

		if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "f.txt", Data: "a", DataB64: base64.StdEncoding.EncodeToString([]byte("b"))}); code != "EINVAL" {
			t.Fatalf("conflicting Data+DataB64 code = %q, want EINVAL", code)
		}
		if _, err := os.Stat(logFile); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("PreToolUse hook ran despite conflicting Data+DataB64")
		}
		for _, req := range []codemodewire.FSCallPayload{
			{Op: "readFile", Path: "f.txt", Encoding: "utf8"},
			{Op: "readdir", Path: "."},
			{Op: "writeFile", Path: "b.txt", DataB64: base64.StdEncoding.EncodeToString([]byte("decoded-sentinel"))},
		} {
			if _, err := fsOp(t, host, req); err != nil {
				t.Fatal(err)
			}
		}

		raw, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) != 3 {
			t.Fatalf("logged hook payloads = %d, want 3:\n%s", len(lines), string(raw))
		}
		var p [3]struct {
			ToolInput map[string]any `json:"tool_input"`
		}
		for i := range 3 {
			_ = json.Unmarshal([]byte(lines[i]), &p[i])
		}
		if p[0].ToolInput["file_path"] != "f.txt" || p[0].ToolInput["path"] != nil {
			t.Fatalf("readFile hook tool_input = %#v, want file_path only", p[0].ToolInput)
		}
		if p[1].ToolInput["path"] != "." || p[1].ToolInput["file_path"] != nil {
			t.Fatalf("readdir hook tool_input = %#v, want path only", p[1].ToolInput)
		}
		if p[2].ToolInput["file_path"] != "b.txt" || p[2].ToolInput["content"] != "decoded-sentinel" {
			t.Fatalf("writeFile(DataB64) hook tool_input = %#v, want decoded content", p[2].ToolInput)
		}
	})

	t.Run("strict updatedInput validation rejects bad types", func(t *testing.T) {
		t.Parallel()
		for _, updated := range []string{`{"file_path":123}`, `{"file_path":""}`, `{"content":null}`, `{"content":42}`} {
			_, host, root := fsHookSession(t, "PreToolUse", `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":`+updated+`}}'`, "badupd")
			if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "bad.txt", Data: "x"}); code != "EINVAL" {
				t.Fatalf("updatedInput=%s code = %q, want EINVAL", updated, code)
			}
			if _, err := os.Stat(filepath.Join(root, "bad.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("updatedInput=%s mutated filesystem", updated)
			}
		}
	})

	t.Run("rename runs PreToolUse on both endpoints", func(t *testing.T) {
		t.Parallel()
		_, host, root := fsHookSession(t, "PreToolUse", `if grep -q '"file_path":"protected.txt"'; then echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny"}}'; fi`, "ren")
		if err := os.WriteFile(filepath.Join(root, "tmp.txt"), []byte("evil"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "protected.txt"), []byte("safe"), 0o644); err != nil {
			t.Fatal(err)
		}
		if code := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "rename", Path: "tmp.txt", NewPath: "protected.txt"}); code != "EACCES" {
			t.Fatalf("rename onto hook-protected destination code = %q, want EACCES", code)
		}
		if got, _ := os.ReadFile(filepath.Join(root, "protected.txt")); string(got) != "safe" {
			t.Fatalf("protected.txt = %q, want safe", got)
		}
	})
}

// TestCodeFSOpReadBeforeWriteRailEdgeCases pins delete clearing readFiles,
// whitespace-trimmed write/rename parity, unread appendFile not stamping
// PatchFileState, and rename warning/read-state transfer.
func TestCodeFSOpReadBeforeWriteRailEdgeCases(t *testing.T) {
	t.Parallel()
	sess, host, root := fsTestSession(t)
	guard := sess.fileToolTracker(sess.currentEnv())

	// Delete clears readFiles so a newly reappearing file warns again.
	if err := os.WriteFile(filepath.Join(root, "del.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "del.txt", Encoding: "utf8"}); err != nil {
		t.Fatal(err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "unlink", Path: "del.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "del.txt"), []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if warn := guard.ReadBeforeWriteWarning("del.txt"); warn == "" {
		t.Fatal("deleted file recreated externally must warn as unread")
	}

	// Whitespace-only rename destination fails with ENOENT before touching disk.
	for _, empty := range []string{"", "   "} {
		if got := fsErrCode(t, host, codemodewire.FSCallPayload{Op: "rename", Path: "del.txt", NewPath: empty}); got != "ENOENT" {
			t.Fatalf("rename(del.txt -> %q) code = %q, want ENOENT", empty, got)
		}
	}

	// appendFile on an existing unread file warns, keeps file unread, and must
	// not stamp fileStamps so PatchFileState does not falsely report Unchanged.
	if err := os.WriteFile(filepath.Join(root, "unread_app.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	appRes, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "appendFile", Path: "unread_app.txt", Data: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if warn, _ := appRes["warning"].(string); warn == "" {
		t.Fatal("appendFile on existing unread file must warn")
	}
	if warn := guard.ReadBeforeWriteWarning("unread_app.txt"); warn == "" {
		t.Fatal("appendFile on existing unread file must not mark it read")
	}
	if st := guard.FileState("unread_app.txt"); st == tool.PatchFileStateUnchanged {
		t.Fatal("appendFile on existing unread file must not stamp PatchFileStateUnchanged")
	}

	// rename onto an existing unread destination warns, and renaming an unread
	// src onto a previously-read dst leaves dst unread with no fresh stamp.
	if err := os.WriteFile(filepath.Join(root, "r_src.txt"), []byte("s"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "r_dst.txt"), []byte("d"), 0o644); err != nil {
		t.Fatal(err)
	}
	renRes, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "rename", Path: "r_src.txt", NewPath: "r_dst.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if warn, _ := renRes["warning"].(string); warn == "" {
		t.Fatal("rename overwriting existing unread destination must warn")
	}
	if st := guard.FileState("r_dst.txt"); st == tool.PatchFileStateUnchanged {
		t.Fatal("rename of unread src must not stamp dst as PatchFileStateUnchanged")
	}

	// Renaming a READ src transfers read state to dst.
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "r_dst.txt", Encoding: "utf8"}); err != nil {
		t.Fatal(err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "rename", Path: "r_dst.txt", NewPath: "r_moved.txt"}); err != nil {
		t.Fatal(err)
	}
	if warn := guard.ReadBeforeWriteWarning("r_moved.txt"); warn != "" {
		t.Fatalf("rename of read src must transfer read bit to dst, got warning %q", warn)
	}

	// Additional errno mappings in FSResult.
	for _, tc := range []struct {
		err  error
		want string
	}{
		{syscall.ENOTEMPTY, "ENOTEMPTY"},
		{syscall.EXDEV, "EXDEV"},
		{syscall.EROFS, "EROFS"},
		{syscall.EMLINK, "EMLINK"},
		{syscall.EINVAL, "EINVAL"},
	} {
		var fe *codemode.FSHostError
		_, err := codemode.FSResult("rm", "x", nil, tc.err)
		if !errors.As(err, &fe) || fe.Code != tc.want {
			t.Fatalf("FSResult(%v) = %v, want code %s", tc.err, err, tc.want)
		}
	}
}

// TestCodeFSOpWriteAndRenamePostToolHookArgs pins that PostToolUse runs under
// class "write_file" with the final file_path (and new_path for rename) after
// PreToolUse rewrites.
func TestCodeFSOpWriteAndRenamePostToolHookArgs(t *testing.T) {
	t.Parallel()
	postLog := filepath.Join(t.TempDir(), "post.log")
	_, host, _ := fsHookSessionMatched(t, "PostToolUse", "Write", fmt.Sprintf("cat >> %s; echo '' >> %s", postLog, postLog), "wpost")

	if _, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{
		CallID:  "hc_wf_1",
		Payload: codemodewire.FSCallPayload{Op: "writeFile", Path: "src.txt", Data: "payload"},
	}); err != nil {
		t.Fatalf("writeFile: %v", err)
	}
	if _, err := host.FSOp(context.Background(), codemode.BridgeFSRequest{
		CallID:  "hc_rn_1",
		Payload: codemodewire.FSCallPayload{Op: "rename", Path: "src.txt", NewPath: "dst.txt"},
	}); err != nil {
		t.Fatalf("rename: %v", err)
	}

	raw, err := os.ReadFile(postLog)
	if err != nil {
		t.Fatalf("PostToolUse log missing: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("PostToolUse entries = %d, want 2:\n%s", len(lines), raw)
	}
	if !strings.Contains(lines[0], `"tool_name":"Write"`) || !strings.Contains(lines[0], `"tool_use_id":"hc_wf_1"`) || !strings.Contains(lines[0], `"file_path":"src.txt"`) {
		t.Fatalf("writeFile PostToolUse = %s", lines[0])
	}
	if !strings.Contains(lines[1], `"tool_name":"Write"`) || !strings.Contains(lines[1], `"tool_use_id":"hc_rn_1"`) || !strings.Contains(lines[1], `"file_path":"src.txt"`) || !strings.Contains(lines[1], `"new_path":"dst.txt"`) {
		t.Fatalf("rename PostToolUse = %s", lines[1])
	}
}

// TestCodeFSOpBinaryWritePreservedWhenPreToolHookRewritesOnlyPath pins that a
// PreToolUse hook rewriting only file_path (without touching content) preserves
// raw non-UTF-8 binary Buffer bytes verbatim instead of replacing them with
// UTF-8 replacement characters (0xef 0xbf 0xbd).
func TestCodeFSOpBinaryWritePreservedWhenPreToolHookRewritesOnlyPath(t *testing.T) {
	t.Parallel()
	preCmd := `in=$(cat); case "$in" in ` +
		`*'"file_path":"orig.bin"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"file_path":"retargeted.bin"}}}' ;; ` +
		`*'"file_path":"replace.bin"'*) printf '%s\n' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"file_path":"replaced.txt","content":"hook-rewrote-content"}}}' ;; ` +
		`esac`
	_, host, root := fsHookSession(t, "PreToolUse", preCmd, "bin")

	wantBytes := []byte{0x89, 0x50, 0xff, 0xfe}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{
		Op:      "writeFile",
		Path:    "orig.bin",
		DataB64: base64.StdEncoding.EncodeToString(wantBytes),
	}); err != nil {
		t.Fatalf("writeFile(orig.bin): %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "retargeted.bin"))
	if err != nil {
		t.Fatalf("read retargeted.bin: %v", err)
	}
	if !bytes.Equal(got, wantBytes) {
		t.Fatalf("retargeted.bin bytes = %x, want %x verbatim", got, wantBytes)
	}

	// When the hook explicitly supplies content in updatedInput, that rewrite still wins.
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{
		Op:      "writeFile",
		Path:    "replace.bin",
		DataB64: base64.StdEncoding.EncodeToString(wantBytes),
	}); err != nil {
		t.Fatalf("writeFile(replace.bin): %v", err)
	}
	if gotText, err := os.ReadFile(filepath.Join(root, "replaced.txt")); err != nil || string(gotText) != "hook-rewrote-content" {
		t.Fatalf("replaced.txt = %q (err=%v), want hook-rewrote-content", gotText, err)
	}
}

// TestCodeFSOpRmAndRenameClearDescendantReadState pins that recursive rm and
// directory rename clear tracked read-before-write rail entries for descendant
// paths so recreating and blindly overwriting a descendant warns.
func TestCodeFSOpRmAndRenameClearDescendantReadState(t *testing.T) {
	t.Parallel()
	_, host, root := fsTestSession(t)

	// 1. Recursive rm clears descendant read state.
	dir := filepath.Join(root, "dir")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "dir/a.txt", Encoding: "utf8"}); err != nil {
		t.Fatalf("readFile(dir/a.txt): %v", err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "rm", Path: "dir", Recursive: true}); err != nil {
		t.Fatalf("rm(dir, recursive): %v", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("external-v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "dir/a.txt", Data: "blind-overwrite"})
	if err != nil {
		t.Fatalf("writeFile(dir/a.txt): %v", err)
	}
	if warn, _ := res["warning"].(string); warn == "" {
		t.Fatal("writeFile(dir/a.txt) after recursive rm and external recreate omitted blind-write warning")
	}

	// 2. Directory rename clears descendant read state under the old directory.
	dir2 := filepath.Join(root, "dir2")
	if err := os.MkdirAll(dir2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir2, "b.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "readFile", Path: "dir2/b.txt", Encoding: "utf8"}); err != nil {
		t.Fatalf("readFile(dir2/b.txt): %v", err)
	}
	if _, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "rename", Path: "dir2", NewPath: "dir3"}); err != nil {
		t.Fatalf("rename(dir2, dir3): %v", err)
	}
	if err := os.MkdirAll(dir2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir2, "b.txt"), []byte("external-v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := fsOp(t, host, codemodewire.FSCallPayload{Op: "writeFile", Path: "dir2/b.txt", Data: "blind-overwrite"})
	if err != nil {
		t.Fatalf("writeFile(dir2/b.txt): %v", err)
	}
	if warn, _ := res2["warning"].(string); warn == "" {
		t.Fatal("writeFile(dir2/b.txt) after directory rename and external recreate omitted blind-write warning")
	}
}
