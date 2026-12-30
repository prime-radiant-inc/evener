package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func transparentResultsSession(t *testing.T) (*Session, *sessionCodeBridgeHost) {
	t.Helper()
	stateDir := t.TempDir()
	sess := newSession(t, withConfig(SessionConfig{
		CodeMode:       true,
		AgentsDocPath:  filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}), withStateDir(stateDir))
	_ = drainEvents(sess)
	host := sess.newCodeBridgeHost(context.Background(), "outer-tr", "cell-tr", nil)
	return sess, host
}

func transparentResultsArtifactOp(t *testing.T, host *sessionCodeBridgeHost, req codemode.BridgeArtifactRequest) (map[string]any, error) {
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
	target, err := locateLocalJobRetainedTarget(stateDir, jobID)
	if err != nil {
		t.Fatalf("locate seeded job: %v", err)
	}
	meta, err := readLocalJobRetainedMetadata(target)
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
		matches, _ := search["matches"].([]artifactSearchMatch)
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
		matches, _ := search["matches"].([]artifactSearchMatch)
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
		if !errors.As(err, &artErr) || artErr.Code != codeErrToolError || !strings.Contains(artErr.Message, "output_unavailable") {
			t.Fatalf("read(offsetBytes=0 on pruned job) err = %v, want tool_error with output_unavailable", err)
		}
		_, err = host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{
			Op:          "search",
			Ref:         "job:" + jobID,
			Pattern:     "line 099",
			OffsetBytes: 0,
			OffsetSet:   true,
		})
		if !errors.As(err, &artErr) || artErr.Code != codeErrToolError || !strings.Contains(artErr.Message, "output_unavailable") {
			t.Fatalf("search(offsetBytes=0 on pruned job) err = %v, want tool_error with output_unavailable", err)
		}
		_, err = host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{
			Op:          "read",
			Ref:         "job:" + jobID,
			OffsetBytes: total + 1,
			OffsetSet:   true,
		})
		if !errors.As(err, &artErr) || artErr.Code != codeErrValidation {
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
		m1, _ := sr1["matches"].([]artifactSearchMatch)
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
		m2, _ := sr2["matches"].([]artifactSearchMatch)
		if len(m2) != 1 || m2[0].ByteOffset != wantOff98 {
			t.Fatalf("search page 2 matches = %#v, want 1 match at lifetime ByteOffset %d", m2, wantOff98)
		}

		// PreToolUse updatedInput.offset_bytes with lifetime coordinate on pruned job via last:shell and artifacts.last.
		targetOff := retained + 17
		preCmd := fmt.Sprintf(`python3 -c 'import json,sys; d=json.load(sys.stdin); ti=d.get("tool_input",{}); print(json.dumps({"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"offset_bytes":%d}}}) if ti.get("transcript_ref") else "{}")'`, targetOff)
		cfgJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PreToolUse": []any{
					map[string]any{
						"matcher": "read_transcript",
						"hooks":   []any{map[string]any{"type": "command", "command": preCmd}},
					},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		hookSess, _ := intg_hookSession(t, string(cfgJSON))
		if err := hookSess.reg.Register(tool.RegisteredTool{
			Definition: defRunCode(),
			Exec:       func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) { return "ok", nil },
		}); err != nil {
			t.Fatalf("register run_code: %v", err)
		}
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
		hookHost := hookSess.newCodeBridgeHost(context.Background(), "outer-pruned-hook", "cell-pruned-hook", nil)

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
		target, err := locateLocalJobRetainedTarget(sess.stateDir, jobID)
		if err != nil {
			t.Fatalf("locate job: %v", err)
		}
		meta, err := readLocalJobRetainedMetadata(target)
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
		m1, _ := sr1["matches"].([]artifactSearchMatch)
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
		m2, _ := sr2["matches"].([]artifactSearchMatch)
		if len(m2) != 1 {
			t.Fatalf("page 2 matches = %#v, want 1 match", m2)
		}
		if m2[0].Line != m1[0].Line+1 {
			t.Fatalf("adjacent matches have non-adjacent line numbers: page1=%d page2=%d", m1[0].Line, m2[0].Line)
		}
		for idx, match := range []artifactSearchMatch{m1[0], m2[0]} {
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
			if !errors.As(err, &artErr) || artErr.Code != codeErrValidation {
				t.Fatalf("stat(%q) err = %v, want ArtifactHostError(code=%q)", ref, err, codeErrValidation)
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
		if !errors.As(err, &artErr) || artErr.Code != codeErrToolError {
			t.Fatalf("read call:missing err = %v, want ArtifactHostError(code=%q)", err, codeErrToolError)
		}
		if _, err := host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "last", Ref: "grep"}); !errors.As(err, &artErr) || artErr.Code != codeErrToolError {
			t.Fatalf("last with only errored candidates err = %v, want %q", err, codeErrToolError)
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
	if !errors.As(err, &artErr) || artErr.Code != codeErrPolicyDenied {
		t.Fatalf("read call:c-apilog err = %v, want ArtifactHostError(code=%q)", err, codeErrPolicyDenied)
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
			MaxBytes: maxArtifactReadBytes,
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
		if !errors.As(err, &artErr) || artErr.Code != codeErrPolicyDenied {
			t.Fatalf("read call:c-apilog-exec err = %v, want ArtifactHostError(code=%q)", err, codeErrPolicyDenied)
		}
		list, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "list"})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if entries, _ := list["entries"].([]map[string]any); len(entries) != 0 {
			t.Fatalf("list entries = %#v, want empty when only excluded api_log call ran", entries)
		}
		if _, err := host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "last"}); !errors.As(err, &artErr) || artErr.Code != codeErrToolError {
			t.Fatalf("last with only excluded api_log call err = %v, want %q", err, codeErrToolError)
		}
	})

	t.Run("session close clears outerToolResults ring", func(t *testing.T) {
		t.Parallel()
		sess, _ := transparentResultsSession(t)
		sess.noteOuterToolResult(transparentResultsCall("c-close", "shell", `{}`), nil, transparentResultsExecResult("shell", "c-close", "retained bytes", false), "")
		sess.Close()
		sess.mu.Lock()
		entries, visible := sess.outerToolResultHistory.List(codemode.ResultHistoryEntryCap)
		sess.mu.Unlock()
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
		if entry, ok := sess.lastOuterToolResult("shell"); !ok || entry.Output != "" || entry.Ref != missingRef {
			t.Fatalf("ring entry = %+v (ok=%v), want empty inline Output and Ref=%q", entry, ok, missingRef)
		}

		_, readErr := host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "read", Ref: "last:shell"})
		_, lastErr := host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "last", Ref: "shell"})
		var readHostErr, lastHostErr *codemode.ArtifactHostError
		if !errors.As(readErr, &readHostErr) || readHostErr.Code != codeErrToolError {
			t.Fatalf("read(last:shell) on missing handle err = %v, want ArtifactHostError(code=%q)", readErr, codeErrToolError)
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
		sess.mu.Lock()
		entries, _ := sess.outerToolResultHistory.List(codemode.ResultHistoryEntryCap)
		sess.mu.Unlock()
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
		cfgJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PreToolUse": []any{
					map[string]any{
						"matcher": "read_transcript",
						"hooks":   []any{map[string]any{"type": "command", "command": `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"blocked by policy"}}'`}},
					},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		hookSess, _ := intg_hookSession(t, string(cfgJSON))
		hookHost := hookSess.newCodeBridgeHost(context.Background(), "outer-deny", "cell-deny", nil)

		for _, op := range []string{"list", "last"} {
			_, opErr := hookHost.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: op})
			var artErr *codemode.ArtifactHostError
			if !errors.As(opErr, &artErr) || artErr.Code != codeErrRejected {
				t.Fatalf("artifacts.%s under PreToolUse deny err = %v, want ArtifactHostError(code=%q)", op, opErr, codeErrRejected)
			}
		}
	})

	t.Run("PostToolUse continue=false stops cell on artifacts.list", func(t *testing.T) {
		t.Parallel()
		cfgJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PostToolUse": []any{
					map[string]any{
						"matcher": "read_transcript",
						"hooks":   []any{map[string]any{"type": "command", "command": `echo '{"continue":false,"stopReason":"stop-after-list"}'`}},
					},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		hookSess, _ := intg_hookSession(t, string(cfgJSON))
		hookHost := hookSess.newCodeBridgeHost(context.Background(), "outer-stop", "cell-stop", nil)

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

func TestRunCodeDescriptionsExposeShippedAPIsOnly(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		desc string
	}{
		{name: "hybrid", desc: defRunCodeForMode(false).Description},
		{name: "code_mode_only", desc: defRunCodeForMode(true).Description},
	} {
		for _, wantToken := range []string{
			"tools.shell",
			"artifacts.last",
			"artifacts.list",
			".stdout",
			"globalThis.image",
			"globalThis.chunks",
			"llm.query",
			"llm.map",
			"agents.run",
			"agents.spawn",
			"agents.send",
		} {
			if !strings.Contains(tc.desc, wantToken) {
				t.Errorf("%s run_code description missing shipped API token %q:\n%s", tc.name, wantToken, tc.desc)
			}
		}
		for _, absentToken := range []string{
			"using-code-mode",
		} {
			if strings.Contains(tc.desc, absentToken) {
				t.Errorf("%s run_code description advertises unshipped API token %q:\n%s", tc.name, absentToken, tc.desc)
			}
		}
		if tc.name == "code_mode_only" {
			if strings.Contains(tc.desc, `artifacts.last("shell")`) {
				t.Errorf("code_mode_only run_code description must not advertise misleading artifacts.last(\"shell\"):\n%s", tc.desc)
			}
			if !strings.Contains(tc.desc, "r.transcript_ref") {
				t.Errorf("code_mode_only run_code description missing r.transcript_ref API token:\n%s", tc.desc)
			}
		}
	}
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
		dir := t.TempDir()
		stateDir := t.TempDir()
		sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withStateDir(stateDir), withConfig(SessionConfig{
			CodeMode:       true,
			AgentsDocPath:  filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
		}))
		_ = drainEvents(sess)
		host := sess.newCodeBridgeHost(context.Background(), "outer-seq", "cell-seq", nil)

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
		matches, _ := search["matches"].([]artifactSearchMatch)
		if len(matches) != 1 || matches[0].Text != "2500" || matches[0].Line != 2500 {
			t.Fatalf("artifacts.search(last, ^2500$) matches = %#v, want line 2500 in the middle of un-elided job output", matches)
		}
	})

	t.Run("job_status preserves its JSON metadata instead of resolving to the shell job output", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		stateDir := t.TempDir()
		sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withStateDir(stateDir), withConfig(SessionConfig{
			CodeMode:       true,
			AgentsDocPath:  filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
		}))
		_ = drainEvents(sess)
		host := sess.newCodeBridgeHost(context.Background(), "outer-js", "cell-js", nil)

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
			rec, err := findJobRecord(sess.jobManager, bgState.JobID)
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
		dir := t.TempDir()
		stateDir := t.TempDir()
		sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withStateDir(stateDir), withConfig(SessionConfig{
			CodeMode:       true,
			AgentsDocPath:  filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
		}))
		_ = drainEvents(sess)
		host := sess.newCodeBridgeHost(context.Background(), "outer-bg-bytes", "cell-bg-bytes", nil)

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
			rec, err := findJobRecord(sess.jobManager, bgState.JobID)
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
		if _, ok := sess.lastOuterToolResult(""); ok {
			t.Fatal("a session without run_code must not capture outer tool results in the ring")
		}
	})

	t.Run("code mode session captures", func(t *testing.T) {
		t.Parallel()
		sess, _ := transparentResultsSession(t)
		record(sess)
		if _, ok := sess.lastOuterToolResult(""); !ok {
			t.Fatal("a code-mode session must keep capturing outer tool results for artifacts.*")
		}
	})

	t.Run("closing session refuses late ring writes", func(t *testing.T) {
		t.Parallel()
		sess, _ := transparentResultsSession(t)
		sess.Close()
		record(sess)
		sess.mu.Lock()
		entries, _ := sess.outerToolResultHistory.List(codemode.ResultHistoryEntryCap)
		sess.mu.Unlock()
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
			if !errors.As(err, &artErr) || artErr.Code != codeErrPolicyDenied {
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
		cfgJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PreToolUse": []any{
					map[string]any{
						"matcher": "read_transcript",
						"hooks": []any{map[string]any{
							"type":    "command",
							"command": `python3 -c 'import json,sys; d=json.load(sys.stdin); ref=d.get("tool_input",{}).get("transcript_ref",""); print(json.dumps({"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"job denied"}}) if ref.startswith("job:") else "{}")'`,
						}},
					},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		hookSess, _ := intg_hookSession(t, string(cfgJSON))
		hookSess.reg.Register(tool.RegisteredTool{
			Definition: defRunCode(),
			Exec:       func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) { return "ok", nil },
		})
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
		hookHost := hookSess.newCodeBridgeHost(context.Background(), "outer-ind", "cell-ind", nil)

		for _, tc := range []codemode.BridgeArtifactRequest{
			{Op: "read", Ref: jobID},
			{Op: "read", Ref: "last"},
			{Op: "read", Ref: "call:c-job-ind"},
			{Op: "last", Ref: "shell"},
		} {
			_, opErr := hookHost.ArtifactOp(context.Background(), tc)
			var artErr *codemode.ArtifactHostError
			if !errors.As(opErr, &artErr) || artErr.Code != codeErrRejected {
				t.Fatalf("ArtifactOp(%+v) err = %v, want ArtifactHostError(code=%q)", tc, opErr, codeErrRejected)
			}
		}
	})

	t.Run("updatedInput transcript_ref rejects list and alias targets while preserving concrete handle rewrites", func(t *testing.T) {
		t.Parallel()
		listReq := codemode.BridgeArtifactRequest{Op: "list"}
		if err := applyArtifactHookUpdatedInput(&listReq, nil, "", json.RawMessage(`{"transcript_ref":"artifact:0123456789abcdef0123456789abcdef"}`)); err == nil {
			t.Fatal("applyArtifactHookUpdatedInput(list, transcript_ref) = nil, want error")
		}
		for _, badRef := range []string{"last", "last:other", "call:c1", "bogus"} {
			req := codemode.BridgeArtifactRequest{Op: "read", Ref: "artifact:0123456789abcdef0123456789abcdef"}
			err := applyArtifactHookUpdatedInput(&req, nil, req.Ref, json.RawMessage(fmt.Sprintf(`{"transcript_ref":%q}`, badRef)))
			if err == nil {
				t.Fatalf("applyArtifactHookUpdatedInput(read, %q) = nil, want error", badRef)
			}
		}
		// Inline selector with offset_bytes-only hook keeps call:<id> untouched.
		inlineReq := codemode.BridgeArtifactRequest{Op: "read", Ref: "last:shell"}
		inlineBacking := ""
		if err := applyArtifactHookUpdatedInput(&inlineReq, &inlineBacking, "call:c-inline", json.RawMessage(`{"transcript_ref":"call:c-inline","offset_bytes":4}`)); err != nil {
			t.Fatalf("applyArtifactHookUpdatedInput(inline offset_bytes): %v", err)
		}
		if inlineBacking != "" || !inlineReq.OffsetSet || inlineReq.OffsetBytes != 4 {
			t.Fatalf("inline rewrite state = backing=%q offsetSet=%v offsetBytes=%d, want empty/true/4", inlineBacking, inlineReq.OffsetSet, inlineReq.OffsetBytes)
		}
		// Backed last allows concrete transcript_ref rewrite.
		lastReq := codemode.BridgeArtifactRequest{Op: "last", Ref: "shell"}
		lastBacking := "job:job_old"
		if err := applyArtifactHookUpdatedInput(&lastReq, &lastBacking, "job:job_old", json.RawMessage(`{"transcript_ref":"artifact:0123456789abcdef0123456789abcdef"}`)); err != nil {
			t.Fatalf("applyArtifactHookUpdatedInput(last concrete rewrite): %v", err)
		}
		if lastBacking != "artifact:0123456789abcdef0123456789abcdef" {
			t.Fatalf("lastBacking = %q, want rewritten concrete artifact ref", lastBacking)
		}
	})

	t.Run("PostToolUse delivery failure surfaces rejected error from ArtifactOp", func(t *testing.T) {
		t.Parallel()
		cfgJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PostToolUse": []any{
					map[string]any{
						"matcher": "read_transcript",
						"hooks": []any{map[string]any{
							"type":    "command",
							"command": `echo '{"hookSpecificOutput":{"hookEventName":"PostToolUse","additionalContext":"context-for-closed-hook"}}'`,
						}},
					},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		hookSess, _ := intg_hookSession(t, string(cfgJSON))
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
		hookHost := hookSess.newCodeBridgeHost(context.Background(), "outer-early-post", "cell-early-post", nil)
		_, opErr := hookHost.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "list"})
		var artErr *codemode.ArtifactHostError
		if !errors.As(opErr, &artErr) || artErr.Code != codeErrRejected {
			t.Fatalf("PostToolUse earlyPost err = %v, want ArtifactHostError(code=%q)", opErr, codeErrRejected)
		}
	})

	t.Run("PreToolUse updatedInput offset_bytes on artifacts.last starts read at offset and reaches PostToolUse", func(t *testing.T) {
		t.Parallel()
		postInputPath := filepath.Join(t.TempDir(), "post-tool-input.json")
		preCmd := `python3 -c 'import json,sys; d=json.load(sys.stdin); ti=d.get("tool_input",{}); print(json.dumps({"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"offset_bytes":6}}}) if ti.get("transcript_ref") else "{}")'`
		postCmd := fmt.Sprintf(`python3 -c 'import json,sys; d=json.load(sys.stdin); open(%q,"w").write(json.dumps(d.get("tool_input",{}))); print("{}")'`, postInputPath)
		cfgJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PreToolUse": []any{
					map[string]any{
						"matcher": "read_transcript",
						"hooks":   []any{map[string]any{"type": "command", "command": preCmd}},
					},
				},
				"PostToolUse": []any{
					map[string]any{
						"matcher": "read_transcript",
						"hooks":   []any{map[string]any{"type": "command", "command": postCmd}},
					},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		hookSess, _ := intg_hookSession(t, string(cfgJSON))
		if err := hookSess.reg.Register(tool.RegisteredTool{
			Definition: defRunCode(),
			Exec:       func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) { return "ok", nil },
		}); err != nil {
			t.Fatalf("register run_code: %v", err)
		}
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
		hookHost := hookSess.newCodeBridgeHost(context.Background(), "outer-last-off", "cell-last-off", nil)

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
		if !errors.As(oobErr, &artErr) || artErr.Code != codeErrValidation {
			t.Fatalf("artifacts.last(shell) out-of-range offset_bytes err = %v, want ArtifactHostError(code=%q)", oobErr, codeErrValidation)
		}
	})

	t.Run("backed last:shell and artifacts.last invoke PreToolUse exactly once with concrete backing handle", func(t *testing.T) {
		t.Parallel()
		logPath := filepath.Join(t.TempDir(), "pre-hook-calls.jsonl")
		preCmd := fmt.Sprintf(`python3 -c 'import json,sys; d=json.load(sys.stdin); open(%q,"a").write(json.dumps({"id":d.get("tool_use_id",""),"input":d.get("tool_input",{})})+"\n"); print("{}")'`, logPath)
		cfgJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PreToolUse": []any{
					map[string]any{
						"matcher": "read_transcript",
						"hooks":   []any{map[string]any{"type": "command", "command": preCmd}},
					},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		hookSess, _ := intg_hookSession(t, string(cfgJSON))
		if err := hookSess.reg.Register(tool.RegisteredTool{
			Definition: defRunCode(),
			Exec:       func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) { return "ok", nil },
		}); err != nil {
			t.Fatalf("register run_code: %v", err)
		}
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
		hookHost := hookSess.newCodeBridgeHost(context.Background(), "outer-single", "cell-single", nil)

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
				cfgJSON, err := json.Marshal(map[string]any{
					"hooks": map[string]any{
						"PreToolUse": []any{
							map[string]any{
								"matcher": "read_transcript",
								"hooks":   []any{map[string]any{"type": "command", "command": preCmd}},
							},
						},
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				hookSess, _ := intg_hookSession(t, string(cfgJSON))
				if err := hookSess.reg.Register(tool.RegisteredTool{
					Definition: defRunCode(),
					Exec:       func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) { return "ok", nil },
				}); err != nil {
					t.Fatalf("register run_code: %v", err)
				}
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
				hookHost := hookSess.newCodeBridgeHost(context.Background(), "outer-alias-rw", "cell-alias-rw", nil)

				for _, req := range []codemode.BridgeArtifactRequest{
					{Op: "read", Ref: "last:shell"},
					{Op: "read", Ref: "job:" + jobID},
					{Op: "last", Ref: "shell"},
				} {
					_, opErr := hookHost.ArtifactOp(context.Background(), req)
					var artErr *codemode.ArtifactHostError
					if !errors.As(opErr, &artErr) || artErr.Code != codeErrValidation {
						t.Fatalf("ArtifactOp(%+v) with alias rewrite %q err = %v, want ArtifactHostError(code=%q)", req, aliasRef, opErr, codeErrValidation)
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
		cfgJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PreToolUse": []any{
					map[string]any{
						"matcher": "read_transcript",
						"hooks":   []any{map[string]any{"type": "command", "command": preCmd}},
					},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		hookSess, _ := intg_hookSession(t, string(cfgJSON))
		if err := hookSess.reg.Register(tool.RegisteredTool{
			Definition: defRunCode(),
			Exec:       func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) { return "ok", nil },
		}); err != nil {
			t.Fatalf("register run_code: %v", err)
		}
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
		hookHost := hookSess.newCodeBridgeHost(context.Background(), "outer-rw-pruned", "cell-rw-pruned", nil)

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
		if !errors.As(err, &artErr) || artErr.Code != codeErrToolError || !strings.Contains(artErr.Message, "output_unavailable") {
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
				cfgJSON, err := json.Marshal(map[string]any{
					"hooks": map[string]any{
						"PreToolUse": []any{
							map[string]any{
								"matcher": "read_transcript",
								"hooks":   []any{map[string]any{"type": "command", "command": preCmd}},
							},
						},
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				hookSess, _ := intg_hookSession(t, string(cfgJSON))
				if err := hookSess.reg.Register(tool.RegisteredTool{
					Definition: defRunCode(),
					Exec:       func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) { return "ok", nil },
				}); err != nil {
					t.Fatalf("register run_code: %v", err)
				}
				hookSess.noteOuterToolResult(transparentResultsCall("c-inline-secret", "shell", `{}`), nil, transparentResultsExecResult("shell", "c-inline-secret", "original-inline-secret", false), "")
				hookHost := hookSess.newCodeBridgeHost(context.Background(), "outer-redir-miss", "cell-redir-miss", nil)

				_, readErr := hookHost.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "read", Ref: "last:shell"})
				lastVal, lastErr := hookHost.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "last", Ref: "shell"})
				var readHostErr, lastHostErr *codemode.ArtifactHostError
				if !errors.As(readErr, &readHostErr) || readHostErr.Code != codeErrToolError {
					t.Fatalf("read(last:shell -> %s) err = %v, want ArtifactHostError(code=%q)", tc.targetRef, readErr, codeErrToolError)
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
		cfgJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PreToolUse": []any{
					map[string]any{
						"matcher": "read_transcript",
						"hooks":   []any{map[string]any{"type": "command", "command": preCmd}},
					},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		hookSess, _ := intg_hookSession(t, string(cfgJSON))
		if err := hookSess.reg.Register(tool.RegisteredTool{
			Definition: defRunCode(),
			Exec:       func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) { return "ok", nil },
		}); err != nil {
			t.Fatalf("register run_code: %v", err)
		}
		utf8Ref, err := hookSess.artifactStore.Put([]byte("redirected-utf8-body\n"))
		if err != nil {
			t.Fatalf("Put artifact: %v", err)
		}
		if err := os.WriteFile(targetFile, []byte(utf8Ref), 0o600); err != nil {
			t.Fatal(err)
		}
		hookSess.noteOuterToolResult(transparentResultsCall("c-bin-redir", "shell", `{}`), nil, transparentResultsExecResult("shell", "c-bin-redir", string([]byte{0xff, 0xfe, 0x00, 0x01}), false), "")
		hookHost := hookSess.newCodeBridgeHost(context.Background(), "outer-bin-redir", "cell-bin-redir", nil)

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
		dir := t.TempDir()
		stateDir := t.TempDir()
		sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withStateDir(stateDir), withConfig(SessionConfig{
			CodeMode:       true,
			AgentsDocPath:  filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
			codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
		}))
		_ = drainEvents(sess)
		host := sess.newCodeBridgeHost(context.Background(), "outer-bin-inline", "cell-bin-inline", nil)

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
		if !errors.As(err, &artErr) || artErr.Code != codeErrCanceled {
			t.Fatalf("canceled artifacts.last err = %v, want ArtifactHostError(code=%q)", err, codeErrCanceled)
		}
	})
}

func TestArtifactsCanonicalToolFilterEmptyOutputAndJobReaderBounds(t *testing.T) {
	t.Parallel()

	t.Run("toolFilter canonicalizes provider aliases and formats missing error with colon", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		sess.noteOuterToolResult(transparentResultsCall("c-sh1", "shell", `{}`), nil, transparentResultsExecResult("shell", "c-sh1", "ok", false), "")

		last, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last", Ref: "exec_command"})
		if err != nil {
			t.Fatalf("last(exec_command): %v", err)
		}
		if last["callId"] != "c-sh1" {
			t.Fatalf("last(exec_command) = %#v, want c-sh1", last)
		}
		_, err = host.ArtifactOp(context.Background(), codemode.BridgeArtifactRequest{Op: "last", Ref: "grep"})
		if err == nil || !strings.Contains(err.Error(), `"last:grep"`) {
			t.Fatalf("missing last:grep err = %v, want quoted \"last:grep\"", err)
		}
	})

	t.Run("cross-provider wire aliases resolve on Google and OpenAI profiles", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			profile     *provider.Profile
			captureName string
			queryAlias  string
		}{
			{
				name:        "google session resolves openai exec_command alias",
				profile:     newGeminiProfile("gemini-2.5-pro"),
				captureName: "run_shell_command",
				queryAlias:  "exec_command",
			},
			{
				name:        "openai session resolves google run_shell_command alias",
				profile:     NewOpenAIProfile("gpt-5.2"),
				captureName: "exec_command",
				queryAlias:  "run_shell_command",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				sess := newSession(t,
					withProfile(tc.profile),
					withStateDir(t.TempDir()),
					withConfig(SessionConfig{
						CodeMode:       true,
						AgentsDocPath:  filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
						codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
					}),
				)
				_ = drainEvents(sess)
				host := sess.newCodeBridgeHost(context.Background(), "outer-alias", "cell-alias", nil)

				sess.noteOuterToolResult(
					transparentResultsCall("c-cross", tc.captureName, `{}`),
					nil,
					transparentResultsExecResult("shell", "c-cross", "cross-provider-ok", false),
					"",
				)

				last, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last", Ref: tc.queryAlias})
				if err != nil {
					t.Fatalf("artifacts.last(%q): %v", tc.queryAlias, err)
				}
				if last["callId"] != "c-cross" || last["data"] != "cross-provider-ok" {
					t.Fatalf("artifacts.last(%q) = %#v, want c-cross", tc.queryAlias, last)
				}
				rd, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "read", Ref: "last:" + tc.queryAlias})
				if err != nil {
					t.Fatalf("artifacts.read(last:%s): %v", tc.queryAlias, err)
				}
				if rd["data"] != "cross-provider-ok" {
					t.Fatalf("artifacts.read(last:%s) = %#v, want cross-provider-ok", tc.queryAlias, rd)
				}
			})
		}
	})

	t.Run("empty 0-byte inline output is readable via last and read", func(t *testing.T) {
		t.Parallel()
		sess, host := transparentResultsSession(t)
		res := tool.ExecResult{
			ToolName:   "shell",
			CallID:     "c-empty",
			Output:     "[exit 0]",
			FullOutput: "[exit 0]",
			ToolState:  json.RawMessage(`{"type":"command","status":"completed","mode":"foreground","exit_code":0,"output":""}`),
		}
		sess.noteOuterToolResult(transparentResultsCall("c-empty", "shell", `{}`), nil, res, "")

		last, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "last", Ref: "shell"})
		if err != nil {
			t.Fatalf("last(shell) empty: %v", err)
		}
		if v, ok := last["data"].(string); !ok || v != "" {
			t.Fatalf("last(shell) empty data = %#v (ok=%v), want empty string", last["data"], ok)
		}
		rd, err := transparentResultsArtifactOp(t, host, codemode.BridgeArtifactRequest{Op: "read", Ref: "last"})
		if err != nil {
			t.Fatalf("read(last) empty: %v", err)
		}
		if rd["data"] != "" || rd["totalBytes"] != int64(0) || rd["eof"] != true {
			t.Fatalf("read(last) empty = %#v, want empty data, totalBytes=0, eof=true", rd)
		}
	})

	t.Run("jobRetainedReaderAt enforces ReaderAt bounds", func(t *testing.T) {
		t.Parallel()
		sess, _ := transparentResultsSession(t)
		owner := identifier.MustNewSessionID()
		jobID, _, _ := transparentResultsSeedJob(t, sess, owner, "abcdef", 1<<20)
		target, err := locateLocalJobRetainedTarget(sess.stateDir, jobID)
		if err != nil {
			t.Fatal(err)
		}
		r := &jobRetainedReaderAt{source: localJobSearchSource{target: target}, base: 0, total: 6}

		buf := make([]byte, 4)
		if _, err := r.ReadAt(buf, -1); err == nil || errors.Is(err, io.EOF) {
			t.Fatalf("ReadAt(-1) err = %v, want non-EOF negative-offset error", err)
		}
		if n, err := r.ReadAt(nil, 0); n != 0 || err != nil {
			t.Fatalf("ReadAt(empty, 0) = (%d, %v), want (0, nil)", n, err)
		}
		if n, err := r.ReadAt(buf, 6); n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("ReadAt(4, 6) = (%d, %v), want (0, io.EOF)", n, err)
		}
		big := make([]byte, 10)
		if n, err := r.ReadAt(big, 4); n != 2 || !errors.Is(err, io.EOF) || string(big[:n]) != "ef" {
			t.Fatalf("ReadAt(10, 4) = (%d, %v, %q), want (2, io.EOF, \"ef\")", n, err, string(big[:n]))
		}
	})
}
