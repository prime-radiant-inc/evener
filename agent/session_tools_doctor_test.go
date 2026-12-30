package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/doctor"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcripttool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// writeTestFile writes content creating parent dirs.
func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeDoctorFixtureSession(t *testing.T, bucket string) string {
	t.Helper()
	sid := identifier.MustNewSessionID()
	transcripttest.WriteTranscript(t, bucket, sid)
	return sid
}

func doctorToolForTest(t *testing.T, stateHome string) *tool.RegisteredTool {
	t.Helper()
	sess := newSession(t, withConfig(minimalTestSessionConfig(t)), withStateDir(stateHome))
	rt := sess.reg.Get("doctor_evener")
	if rt == nil {
		t.Fatal("session has no doctor_evener tool")
	}
	return rt
}

// TestDoctorEvener_LocateResolvesSelector proves the tool executes a locate
// against the session's own state root with no state_dir argument: the
// invocation class that failed with `evener: command not found` when the
// skill shelled out.
func TestDoctorEvener_LocateResolvesSelector(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	sid := writeDoctorFixtureSession(t, bucket)

	rt := doctorToolForTest(t, stateHome)
	out, err := rt.Exec(context.Background(), nil, map[string]any{
		"command":  "locate",
		"selector": sid,
	})
	if err != nil {
		t.Fatalf("doctor_evener locate: %v", err)
	}
	paths, ok := out.(doctor.Paths)
	if !ok {
		t.Fatalf("locate result = %T, want doctor.Paths", out)
	}
	if paths.SessionID != sid {
		t.Errorf("session_id = %q, want fixture sid %q", paths.SessionID, sid)
	}
	if !strings.HasSuffix(paths.TranscriptPath, sid+".transcript.jsonl") {
		t.Errorf("transcript_path = %q, want flat SID-prefixed path", paths.TranscriptPath)
	}
}

// The registry uses ReadOnly for parallel batching and Limit for rendering.
func TestDoctorEvener_ReadOnlyEnforced(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	rt := doctorToolForTest(t, stateHome)
	if !rt.ReadOnly {
		t.Fatal("doctor_evener must be registered ReadOnly:true")
	}
	if want := (schema.ToolOutputLimit{MaxChars: transcripttool.MaxChars, Strategy: schema.TruncTail}); rt.Limit != want {
		t.Errorf("doctor_evener output limit = %+v, want %+v", rt.Limit, want)
	}
}

// TestDoctorEvener_LocateFromBucketStateDirSweepsSiblingBuckets proves the
// daemon's own invocation shape (the session's state dir is its project
// bucket directory — see userdirs.StateHomeForBucketDir): a bare-id locate
// with no state_dir argument must still resolve a session living in a
// sibling project bucket — the forensic scenario the doctoring diagnosis
// hit, where a sibling-bucket session was invisible to every bare-id lookup.
func TestDoctorEvener_LocateFromBucketStateDirSweepsSiblingBuckets(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	bucketA := transcripttest.NewBucketUnder(t, stateHome)
	bucketB := transcripttest.NewBucketUnder(t, stateHome)
	sidA := writeDoctorFixtureSession(t, bucketA)
	writeDoctorFixtureSession(t, bucketB)

	// The session's own state dir is bucketB — the per-project bucket shape.
	rt := doctorToolForTest(t, bucketB)
	out, err := rt.Exec(context.Background(), nil, map[string]any{
		"command": "locate", "selector": sidA,
	})
	if err != nil {
		t.Fatalf("doctor_evener locate from bucket state dir: %v", err)
	}
	paths, ok := out.(doctor.Paths)
	if !ok {
		t.Fatalf("locate result = %T, want doctor.Paths", out)
	}
	if want := filepath.Join(bucketA, "sessions", sidA+".transcript.jsonl"); paths.TranscriptPath != want {
		t.Errorf("transcript_path = %q, want sibling-bucket path %q", paths.TranscriptPath, want)
	}
	if paths.ProjectID != filepath.Base(bucketA) {
		t.Errorf("project_id = %q, want sibling bucket dir name %q", paths.ProjectID, filepath.Base(bucketA))
	}
}

// TestDoctorTranscriptTurnNumbersAgreeWithReadTranscript pins one coordinate
// system for both transcript readers. doctor_evener's transcript rows carry
// read_transcript's turn numbers, its range selects by them, and an entry
// read_transcript omits (here a notice) carries no turn number. A number read
// in one tool and passed to the other names the same turn.
func TestDoctorTranscriptTurnNumbersAgreeWithReadTranscript(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, stateHome)
	sid := identifier.MustNewSessionID()
	transcripttest.SeedTranscript(t, bucket, schema.SessionMeta{ID: sid},
		schema.NewTurn(schema.TurnUserInput, llm.User("first ask")),
		schema.Turn{Kind: schema.TurnNotice, Notice: &schema.NoticeInfo{
			Kind:       schema.NoticeToolRepair,
			ToolRepair: &schema.ToolRepairNotice{ToolName: "shell", CallID: "call_shell_1", Changes: []string{"drop_unknown:timeout:dropped timeout"}},
		}},
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("the reply")),
		schema.NewTurn(schema.TurnUserInput, llm.User("second ask")),
	)
	transcripttest.SaveSessionSpec(t, bucket, transcripttest.SessionSpec{ID: sid, Name: "coordinates", UpdatedAt: time.Now().UTC()})

	whole, err := doctor.Transcript(t.Context(), stateHome, sid, doctor.TranscriptOpts{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, row := range whole.Turns {
		number := "-"
		if row.Turn != nil {
			number = strconv.Itoa(*row.Turn)
		}
		got = append(got, number+" "+row.Text)
	}
	want := []string{"0 first ask", "- ", "1 the reply", "2 second ask"}
	if !slices.Equal(got, want) {
		t.Fatalf("doctor rows = %q, want %q", got, want)
	}
	if whole.TurnsTotal != 3 || whole.TurnsRendered != 3 || whole.Elided != 0 {
		t.Fatalf("doctor counts total/rendered/elided = %d/%d/%d, want 3/3/0", whole.TurnsTotal, whole.TurnsRendered, whole.Elided)
	}

	deps := &transcripttool.Sources{StateDir: bucket, SessionID: "02wMz5TxvFpYrooBkiqxAp"}
	for _, row := range whole.Turns {
		if row.Turn == nil {
			continue
		}
		window := fmt.Sprintf("%d-%d", *row.Turn, *row.Turn)
		narrowed, err := doctor.Transcript(t.Context(), stateHome, sid, doctor.TranscriptOpts{Range: window})
		if err != nil {
			t.Fatal(err)
		}
		if len(narrowed.Turns) == 0 || narrowed.Turns[0].Turn == nil || *narrowed.Turns[0].Turn != *row.Turn || narrowed.TurnsRendered != 1 {
			t.Fatalf("doctor range %s = %+v, want turn %d first and alone among turns", window, narrowed.Turns, *row.Turn)
		}
		var env transcriptview.MarkdownEnvelope
		readBoundTranscript(t, deps, map[string]any{"transcript_ref": "local:" + sid, "range": window}, &env)
		content := env.Content
		if !strings.Contains(content, fmt.Sprintf("## Turn %d ", *row.Turn)) || !strings.Contains(content, row.Text) {
			t.Errorf("read_transcript range %s does not show doctor's turn %d (%q):\n%s", window, *row.Turn, row.Text, content)
		}
	}
}
