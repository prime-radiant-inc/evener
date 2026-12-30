//go:build evenerfuzz

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/fuzz/schemagen"
)

// FuzzTranscriptReplay drives the transcript write/read and resume-replay seam
// (transcript.Writer + transcriptview.ReadTranscript/transcriptview.ReadTranscriptFull + ResumeHistory). Input
// is a transcript JSONL blob. Beyond no-panic it asserts:
//
//   - Write→read round-trip: every Turn survives the real Append + read path
//     (the daemon writes turns; the hub/resume reads them back). A dropped or
//     mis-tagged content field shows up as a turn divergence.
//   - ResumeHistory idempotence: re-resuming a resumed history is a fixed point.
//     A compaction-scan or orphan-repair regression breaks it.
func FuzzTranscriptReplay(f *testing.F) {
	seeds := []string{
		// Header + user + assistant(thinking/text/tool_call) + tool_results.
		`{"kind":"header","format_version":2,"session_id":"s1","created_at":"2026-06-01T10:00:00Z","profile_id":"openai","model":"gpt-5.5"}
{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[{"kind":"text","text":"hello"}]},"timestamp":"2026-06-01T10:00:00Z"}}
{"kind":"entry","seq":1,"turn":{"kind":"ASSISTANT","message":{"role":"assistant","content":[{"kind":"thinking","thinking":{"text":"hmm"}},{"kind":"text","text":"hi"},{"kind":"tool_call","tool_call":{"id":"c1","name":"shell","arguments":{"command":"ls"}}}]},"timestamp":"2026-06-01T10:00:01Z"}}
{"kind":"entry","seq":2,"turn":{"kind":"TOOL_RESULTS","message":{"role":"tool","content":[{"kind":"tool_result","tool_result":{"tool_call_id":"c1","name":"shell","content":"out","is_error":false}}]},"timestamp":"2026-06-01T10:00:02Z"}}`,
		// Compaction turn (SUMMARY) exercises the ResumeHistory compaction branch.
		`{"kind":"header","format_version":2,"session_id":"s2","created_at":"2026-06-01T10:00:00Z","profile_id":"openai","model":"gpt-5.5"}
{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[{"kind":"text","text":"old"}]},"timestamp":"2026-06-01T10:00:00Z"}}
{"kind":"entry","seq":1,"turn":{"kind":"SUMMARY","message":{"role":"assistant","content":[{"kind":"text","text":"summary so far"}]},"timestamp":"2026-06-01T10:00:01Z"}}
{"kind":"entry","seq":2,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[{"kind":"text","text":"new"}]},"timestamp":"2026-06-01T10:00:02Z"}}`,
		// Orphaned tool result (no preceding tool_call) exercises orphan repair.
		`{"kind":"header","format_version":2,"session_id":"s3","created_at":"2026-06-01T10:00:00Z","profile_id":"openai","model":"gpt-5.5"}
{"kind":"entry","seq":0,"turn":{"kind":"TOOL_RESULTS","message":{"role":"tool","content":[{"kind":"tool_result","tool_result":{"tool_call_id":"orphan","content":"dangling"}}]},"timestamp":"2026-06-01T10:00:00Z"}}`,
		// Orphaned tool CALL (assistant tool_call with no following tool_result)
		// forces ResumeHistory to insert a synthetic result (repairs > 0), which
		// exercises the post-repair re-scan invariant.
		`{"kind":"header","format_version":2,"session_id":"s5","created_at":"2026-06-01T10:00:00Z","profile_id":"openai","model":"gpt-5.5"}
{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[{"kind":"text","text":"go"}]},"timestamp":"2026-06-01T10:00:00Z"}}
{"kind":"entry","seq":1,"turn":{"kind":"ASSISTANT","message":{"role":"assistant","content":[{"kind":"tool_call","tool_call":{"id":"c9","name":"shell","arguments":{"command":"ls"}}}]},"timestamp":"2026-06-01T10:00:01Z"}}`,
		// Header only.
		`{"kind":"header","format_version":2,"session_id":"s4","created_at":"2026-06-01T10:00:00Z","profile_id":"openai","model":"gpt-5.5"}`,
		`not a transcript`,
		``,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, raw []byte) {
		inPath, data, err := readFuzzTranscript(t, raw)
		if err != nil {
			return // no header / unreadable: no-panic floor proven, stop
		}

		assertTranscriptWriteReadRoundTrip(t, filepath.Dir(inPath), data)
		assertResumeHistoryIdempotent(t, data.Entries)
		assertSemanticTranscriptJSONL(t, inPath, len(data.Entries))
		probeStrictChildReaders(inPath, data.Header.SessionID)
	})
}

func readFuzzTranscript(t *testing.T, raw []byte) (string, transcriptview.Data, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "in.jsonl")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("write input transcript: %v", err)
	}
	data, err := transcriptview.ReadTranscriptFull(context.Background(), path, "")
	return path, data, err
}

// Session match, mismatch and per-line size rejection must never panic.
func probeStrictChildReaders(path, sid string) {
	_, _ = transcriptview.ReadStrictChildTranscript(path, "", sid, transcript.DefaultMaxLineBytes)
	_, _ = transcriptview.ValidateStrictChildTranscript(path, "", sid, transcript.DefaultMaxLineBytes)
	_, _ = transcriptview.ReadStrictChildTranscript(path, "", sid+"_mismatch", transcript.DefaultMaxLineBytes)
	_, _ = transcriptview.ReadStrictChildTranscript(path, "", sid, 4)
}

func assertSemanticTranscriptJSONL(t *testing.T, path string, entryCount int) {
	t.Helper()
	rangeSpec := ""
	if entryCount > 0 {
		rangeSpec = fmt.Sprintf("0-%d", entryCount-1)
	}
	envelope, err := transcriptview.ReadRaw(context.Background(), path, "", "", transcriptview.RawOptions{Range: rangeSpec})
	if err != nil {
		t.Fatalf("read semantic transcript JSONL: %v", err)
	}
	content := envelope.Content
	if strings.Contains(content, `"kind":"api_call"`) || strings.Contains(content, `"system_prompt"`) {
		t.Fatalf("semantic transcript JSONL exposed private records: %s", content)
	}
	for _, line := range strings.Split(strings.TrimSpace(content), "\n") {
		var record struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("decode semantic transcript JSONL: %v", err)
		}
		if record.Kind != "header" && record.Kind != "entry" {
			t.Fatalf("semantic transcript record kind = %q", record.Kind)
		}
	}
}

func assertTranscriptWriteReadRoundTrip(t *testing.T, dir string, data transcriptview.Data) {
	t.Helper()
	out := filepath.Join(dir, "out.jsonl")
	w, err := transcript.NewWriter(out, data.Header)
	if err != nil {
		t.Fatalf("new writer: %v", err)
	}
	for _, e := range data.Entries {
		if _, err := w.Record(e.Turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatalf("append turn: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	_, got, _, err := transcriptview.ReadTranscript(context.Background(), out, "")
	if err != nil {
		t.Fatalf("re-read transcript: %v", err)
	}
	if eq, a, b := jsonEqual(t, turnsOf(data.Entries), turnsOf(got)); !eq {
		t.Fatalf("transcript write/read round-trip diverged:\n in =%s\n out=%s", a, b)
	}
}

func assertResumeHistoryIdempotent(t *testing.T, entries []transcript.Entry) {
	t.Helper()
	h1 := ResumeHistory(entries)
	h2 := ResumeHistory(transcripttest.Entries(h1))
	if eq, a, b := jsonEqual(t, h1, h2); !eq {
		t.Fatalf("ResumeHistory is not idempotent:\n once =%s\n twice=%s", a, b)
	}
}

// transcriptStructuredSeeds steer the generator across its branches from the
// first bytes; the empty seed exercises the exhaustion-default path (header
// only).
var transcriptStructuredSeeds = [][]byte{
	{},
	{0x00},
	{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08},
	bytes.Repeat([]byte{0xff}, 32),
	[]byte("structured-but-adversarial-transcript-seed"),
	{0x02, 0x02, 0x01, 0x05, 0x02, 0x07, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10},
	// Found by search: deterministically drives torn_tail=true (issue #156)
	// with one clean entry ahead of the torn one (header decodes, Entries==1,
	// Skipped==1), so a seed-only run (no -fuzz) exercises Gate A of
	// FuzzTranscriptReadersAgree against a torn tail without waiting on the
	// fuzzer to find one.
	{
		0x4f, 0x8e, 0x01, 0x15, 0xc4, 0xfe, 0x47, 0xd1, 0x3f, 0x11,
		0xe2, 0xcf, 0x2b, 0x75, 0x64, 0x1e, 0x48, 0xd4, 0x82, 0xea,
		0xc4, 0xe2, 0x27, 0x04, 0x42, 0x8e, 0x9c, 0x13, 0x21, 0x09,
	},
}

// FuzzTranscriptReplayStructured is roadmap lane 8.4: a structure-aware sibling of
// FuzzTranscriptReplay. It consumes fuzz bytes through generateTranscript to
// synthesize a valid-but-adversarial transcript, then drives it through the REAL
// transcriptview.ReadTranscriptFull / write-read / ResumeHistory / strict-child-reader path and
// asserts the IDENTICAL oracles as the raw-byte target: never panic, write→read
// round-trip fixed point and ResumeHistory idempotence.
// Because the transcripts are structurally valid, this target reaches the entry
// decoders, orphan-repair, and compaction-scan logic that random bytes almost
// never construct — see TestTranscriptGenReachesDeeper for the gap. A
// failure here on a valid transcript is a real bug, not a test artifact.
func FuzzTranscriptReplayStructured(f *testing.F) {
	for _, seed := range transcriptStructuredSeeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		raw, err := generateTranscript(schemagen.NewByteSource(data))
		if err != nil {
			// A transcript that won't even marshal is a generator defect.
			t.Fatalf("generateTranscript: %v", err)
		}

		inPath, d, err := readFuzzTranscript(t, raw)
		if err != nil {
			return // no header / unreadable: no-panic floor proven, stop
		}

		assertTranscriptWriteReadRoundTrip(t, filepath.Dir(inPath), d)
		assertResumeHistoryIdempotent(t, d.Entries)
		probeStrictChildReaders(inPath, d.Header.SessionID)
	})
}

// FuzzTranscriptReadersAgree checks that every semantic v2 reader returns the
// same header and entries for inputs accepted by the shared strict decoder.
func FuzzTranscriptReadersAgree(f *testing.F) {
	for _, seed := range transcriptStructuredSeeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		raw, err := generateTranscript(schemagen.NewByteSource(data))
		if err != nil {
			t.Fatalf("generateTranscript: %v", err)
		}

		path, full, fullErr := readFuzzTranscript(t, raw)
		if fullErr != nil {
			return // no valid header line: outside the agreement domain
		}

		// Gate A: the lenient scanner readers must agree on header + entries.
		lh, lentries, _, lerr := transcriptview.ReadTranscript(context.Background(), path, "")
		if lerr != nil {
			t.Fatalf("ReadTranscriptFull accepted the file but ReadTranscript rejected it: %v\n  transcript=%s", lerr, raw)
		}
		assertReaderHeadersEqual(t, "ReadTranscript", lh, "ReadTranscriptFull", full.Header, raw)
		assertReaderEntriesEqual(t, "ReadTranscript", lentries, "ReadTranscriptFull", full.Entries, raw)

		// Gate B: when every line decoded cleanly, the strict reader must also
		// accept and agree on header and entries.
		if full.Skipped != 0 {
			return
		}
		strict, strictErr := transcriptview.ReadStrictChildTranscript(path, "", full.Header.SessionID, transcript.DefaultMaxLineBytes)
		if strictErr != nil {
			t.Fatalf("full reader saw a clean transcript (0 skipped) but strict reader rejected it: %v\n  transcript=%s", strictErr, raw)
		}
		if strict.Skipped != 0 {
			t.Fatalf("strict reader skipped %d clean lines that the full reader accepted\n  transcript=%s", strict.Skipped, raw)
		}
		assertReaderHeadersEqual(t, "ReadTranscriptFull", full.Header, "strict", strict.Header, raw)
		assertReaderEntriesEqual(t, "ReadTranscriptFull", full.Entries, "strict", strict.Entries, raw)
	})
}
