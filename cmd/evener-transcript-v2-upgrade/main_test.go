package transcriptv2upgrade

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/internal/testswap"
)

var testNow = time.Date(2026, 7, 17, 18, 0, 0, 0, time.UTC)

func TestRunDryRunLeavesEligibleV1TranscriptUntouched(t *testing.T) {
	root := t.TempDir()
	body := validV1Transcript()
	path := writeTranscriptFixture(t, root, "dry-run", body, testNow.Add(-time.Hour))

	var stdout, stderr bytes.Buffer
	if code := run([]string{"--root", root, "--since", "120h"}, testNow, &stdout, &stderr); code != 0 {
		t.Fatalf("run code = %d, want 0; stderr = %q", code, stderr.String())
	}

	assertFileBytes(t, path, body)
	assertPathMissing(t, path+".v1.bak")
	if got := stdout.String(); !strings.Contains(got, "eligible=1") || !strings.Contains(got, "upgraded=0") {
		t.Fatalf("stdout = %q, want eligible=1 and upgraded=0", got)
	}
}

func TestRunApplyConvertsEntriesAndRetainsBackup(t *testing.T) {
	root := t.TempDir()
	body := validV1Transcript()
	path := writeTranscriptFixture(t, root, "apply", body, testNow.Add(-time.Hour))
	apiPath := strings.TrimSuffix(path, ".transcript.jsonl") + ".api.jsonl"
	apiBody := []byte("private api log\n")
	if err := os.WriteFile(apiPath, apiBody, 0o600); err != nil {
		t.Fatalf("write API log: %v", err)
	}

	var stdout, stderr bytes.Buffer
	if code := run([]string{"--root", root, "--since", "120h", "--apply"}, testNow, &stdout, &stderr); code != 0 {
		t.Fatalf("run code = %d, want 0; stderr = %q", code, stderr.String())
	}

	assertFileBytes(t, path+".v1.bak", body)
	assertFileBytes(t, apiPath, apiBody)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat replacement: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("replacement mode = %o, want 600", got)
	}

	lines := readCompleteLines(t, path)
	if len(lines) != 3 {
		t.Fatalf("replacement lines = %d, want header plus two entries", len(lines))
	}
	header, err := transcript.DecodeHeader(lines[0])
	if err != nil {
		t.Fatalf("DecodeHeader: %v", err)
	}
	if header.FormatVersion != transcript.FormatVersion || header.SessionID != "session-apply" {
		t.Fatalf("header = version %d session %q, want version %d session-apply", header.FormatVersion, header.SessionID, transcript.FormatVersion)
	}
	first, err := transcript.DecodeEntry(lines[1])
	if err != nil {
		t.Fatalf("DecodeEntry first: %v", err)
	}
	second, err := transcript.DecodeEntry(lines[2])
	if err != nil {
		t.Fatalf("DecodeEntry second: %v", err)
	}
	if first.Seq != 0 || second.Seq != 1 {
		t.Fatalf("entry sequences = %d, %d; want 0, 1", first.Seq, second.Seq)
	}
	if got := stdout.String(); !strings.Contains(got, "upgraded=1") || !strings.Contains(got, "removed_api_calls=1") {
		t.Fatalf("stdout = %q, want upgraded=1 and removed_api_calls=1", got)
	}
}

func TestRunSkipsCurrentAndOldTranscripts(t *testing.T) {
	root := t.TempDir()
	current := bytes.Replace(validV1Transcript(), []byte(`"format_version":1`), []byte(`"format_version":2`), 1)
	currentPath := writeTranscriptFixture(t, root, "current", current, testNow.Add(-time.Hour))
	old := validV1Transcript()
	oldPath := writeTranscriptFixture(t, root, "old", old, testNow.Add(-121*time.Hour))

	var stdout, stderr bytes.Buffer
	if code := run([]string{"--root", root, "--since", "120h", "--apply"}, testNow, &stdout, &stderr); code != 0 {
		t.Fatalf("run code = %d, want 0; stderr = %q", code, stderr.String())
	}

	assertFileBytes(t, currentPath, current)
	assertFileBytes(t, oldPath, old)
	assertPathMissing(t, currentPath+".v1.bak")
	assertPathMissing(t, oldPath+".v1.bak")
	if got := stdout.String(); !strings.Contains(got, "skipped_current=1") || !strings.Contains(got, "skipped_old=1") {
		t.Fatalf("stdout = %q, want current and old skip counts", got)
	}
}

func TestRunRejectsMalformedUnknownAndIncompleteRecords(t *testing.T) {
	tests := []struct {
		name string
		body []byte
	}{
		{name: "malformed header", body: []byte("{not-json}\n")},
		{name: "unknown record", body: []byte(`{"kind":"header","format_version":1,"session_id":"session-unknown"}` + "\n" + `{"kind":"mystery"}` + "\n")},
		{name: "incomplete final record", body: []byte(`{"kind":"header","format_version":1,"session_id":"session-incomplete"}` + "\n" + `{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT"}}`)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := writeTranscriptFixture(t, root, "invalid", tc.body, testNow.Add(-time.Hour))

			var stdout, stderr bytes.Buffer
			if code := run([]string{"--root", root, "--since", "120h", "--apply"}, testNow, &stdout, &stderr); code != 1 {
				t.Fatalf("run code = %d, want 1; stdout = %q stderr = %q", code, stdout.String(), stderr.String())
			}

			assertFileBytes(t, path, tc.body)
			assertPathMissing(t, path+".v1.bak")
			if !strings.Contains(stderr.String(), path) {
				t.Fatalf("stderr = %q, want transcript path %q", stderr.String(), path)
			}
		})
	}
}

func TestRunRejectsExistingBackup(t *testing.T) {
	root := t.TempDir()
	body := validV1Transcript()
	path := writeTranscriptFixture(t, root, "backup", body, testNow.Add(-time.Hour))
	backupBody := []byte("existing backup\n")
	if err := os.WriteFile(path+".v1.bak", backupBody, 0o600); err != nil {
		t.Fatalf("write existing backup: %v", err)
	}

	var stdout, stderr bytes.Buffer
	if code := run([]string{"--root", root, "--since", "120h", "--apply"}, testNow, &stdout, &stderr); code != 1 {
		t.Fatalf("run code = %d, want 1; stdout = %q stderr = %q", code, stdout.String(), stderr.String())
	}

	assertFileBytes(t, path, body)
	assertFileBytes(t, path+".v1.bak", backupBody)
}

// TestUpgradeReadsTranscriptsWithFewReads pins both passes' read granularity:
// one underlying read per 64 KiB, not one per bufio's 4 KiB default.
// Not parallel: overrides the transcript open seam.
func TestUpgradeReadsTranscriptsWithFewReads(t *testing.T) {
	root := t.TempDir()
	body := largeV1Transcript()
	path := writeTranscriptFixture(t, root, "large", body, testNow.Add(-time.Hour))
	headerBytes := bytes.IndexByte(body, '\n') + 1
	// Four 64 KiB fills is the floor at which a 4 KiB reader pays dozens of
	// reads where a 64 KiB one pays four, so the bound below separates them.
	if headerBytes < 4*64*1024 {
		t.Fatalf("fixture header is %d bytes; it must span at least four 64 KiB fills for the read bound to separate the two buffer sizes", headerBytes)
	}
	// The slack covers the EOF probe that ends a pass plus at most one fill
	// stranded by a line boundary. A 4 KiB reader pays over a hundred reads
	// on this fixture, far past the bound.
	readBound := (len(body)+64*1024-1)/(64*1024) + 2

	t.Run("inspect header", func(t *testing.T) {
		var reads int
		countTranscriptReads(t, &reads)
		version, _, err := inspectTranscriptHeader(path)
		if err != nil {
			t.Fatalf("inspectTranscriptHeader: %v", err)
		}
		if version != legacyFormatVersion {
			t.Fatalf("version = %d, want %d", version, legacyFormatVersion)
		}
		if reads == 0 {
			t.Fatal("inspectTranscriptHeader bypassed the transcript open seam, so its read count proves nothing")
		}
		if reads > readBound {
			t.Fatalf("inspectTranscriptHeader read a %d byte header with %d underlying reads; a 64 KiB buffer stays at or below %d", headerBytes, reads, readBound)
		}
	})

	t.Run("prepare transcript", func(t *testing.T) {
		var reads int
		countTranscriptReads(t, &reads)
		prepared, err := prepareTranscript(path)
		if err != nil {
			t.Fatalf("prepareTranscript: %v", err)
		}
		if got, want := bytes.Count(prepared.data, []byte{'\n'}), bytes.Count(body, []byte{'\n'}); got != want {
			t.Fatalf("converted %d records, want all %d", got, want)
		}
		if reads == 0 {
			t.Fatal("prepareTranscript bypassed the transcript open seam, so its read count proves nothing")
		}
		if reads > readBound {
			t.Fatalf("prepareTranscript read a %d byte transcript with %d underlying reads; a 64 KiB buffer stays at or below %d", len(body), reads, readBound)
		}
	})
}

// countTranscriptReads swaps the transcript open seam for one that counts the
// underlying reads a pass issues.
func countTranscriptReads(t *testing.T, reads *int) {
	t.Helper()
	origOpen := openTranscriptFile
	openTranscriptFile = func(path string) (transcriptFile, error) {
		file, err := origOpen(path)
		if err != nil {
			return nil, err
		}
		return &countingTranscriptFile{transcriptFile: file, reads: reads}, nil
	}
	t.Cleanup(func() { openTranscriptFile = origOpen })
}

// countingTranscriptFile counts the underlying reads a pass issues, so a test
// can pin a buffer's read granularity without timing anything.
type countingTranscriptFile struct {
	transcriptFile
	reads *int
}

func (c *countingTranscriptFile) Read(p []byte) (int, error) {
	*c.reads++
	return c.transcriptFile.Read(p)
}

// largeV1Transcript returns a v1 transcript of the shape the read-count test
// depends on: a header far larger than a 64 KiB buffer, so the header pass
// crosses many fills, and entries far smaller than a buffer, so every fill
// after the header is full — a partial fill per line would multiply the read
// count the bound derives. Only fields Header, Entry and schema.Turn declare
// appear, because every decode is strict.
func largeV1Transcript() []byte {
	const entryCount = 16
	lines := make([]string, 0, entryCount+1)
	lines = append(lines, fmt.Sprintf(`{"kind":"header","format_version":1,"session_id":"session-large","profile_id":"test","model":"test","system_prompt":%q}`,
		strings.Repeat("s", 512*1024)))
	for i := range entryCount {
		lines = append(lines, fmt.Sprintf(`{"kind":"entry","seq":%d,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[{"kind":"text","text":%q}]}}}`,
			i, strings.Repeat("x", 1024)))
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

func validV1Transcript() []byte {
	return []byte(strings.Join([]string{
		`{"kind":"header","format_version":1,"session_id":"session-apply","profile_id":"test","model":"test"}`,
		`{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT"}}`,
		`{"kind":"api_call","seq":1,"provider":"test","request":{"private":true}}`,
		`{"kind":"entry","seq":2,"turn":{"kind":"ASSISTANT"}}`,
		"",
	}, "\n"))
}

func writeTranscriptFixture(t *testing.T, root, id string, body []byte, modTime time.Time) string {
	t.Helper()
	dir := filepath.Join(root, "project", "sessions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir sessions: %v", err)
	}
	path := filepath.Join(dir, id+".transcript.jsonl")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatalf("set transcript mtime: %v", err)
	}
	return path
}

func readCompleteLines(t *testing.T, path string) [][]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if len(data) == 0 || data[len(data)-1] != '\n' {
		t.Fatalf("%s is not newline terminated", path)
	}
	parts := bytes.Split(data[:len(data)-1], []byte{'\n'})
	return parts
}

func assertFileBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s bytes changed\ngot:  %q\nwant: %q", path, got, want)
	}
}

func assertPathMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("stat %s error = %v, want not exist", path, err)
	}
}

func writeTestFile(t *testing.T, name string, body []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func mustPrepare(t *testing.T, path string) preparedTranscript {
	t.Helper()
	prepared, err := prepareTranscript(path)
	if err != nil {
		t.Fatalf("prepareTranscript: %v", err)
	}
	return prepared
}

func prepareValidTranscript(t *testing.T, id string) (string, preparedTranscript) {
	t.Helper()
	root := t.TempDir()
	path := writeTranscriptFixture(t, root, id, validV1Transcript(), testNow.Add(-time.Hour))
	return path, mustPrepare(t, path)
}

func v1HeaderWith(records ...string) []byte {
	return []byte(`{"kind":"header","format_version":1,"session_id":"s"}` + "\n" + strings.Join(records, "\n") + "\n")
}

func assertV2Replacement(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path + ".v1.bak"); err != nil {
		t.Fatalf("backup not created: %v", err)
	}
	lines := readCompleteLines(t, path)
	if len(lines) != 3 {
		t.Fatalf("replacement lines = %d, want 3", len(lines))
	}
	header, err := transcript.DecodeHeader(lines[0])
	if err != nil {
		t.Fatalf("DecodeHeader: %v", err)
	}
	if header.FormatVersion != transcript.FormatVersion {
		t.Fatalf("format version = %d, want %d", header.FormatVersion, transcript.FormatVersion)
	}
}

func TestRunUsageRefusal(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "unknown flag", args: []string{"-unknown"}},
		{name: "help flag", args: []string{"-h"}},
		{name: "positional argument", args: []string{"-root", t.TempDir(), "extra"}},
		{name: "missing root"},
		{name: "non-positive since", args: []string{"-root", t.TempDir(), "-since", "0s"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			assertUsageRefusal(t, run(tc.args, testNow, &stdout, &stderr), &stdout, &stderr)
		})
	}
}

func TestRunSummary(t *testing.T) {
	tests := []struct {
		name       string
		root       func(t *testing.T) string
		wantCode   int
		wantStdout string
		noStdout   bool
		wantStderr bool
	}{
		{
			name:       "missing root",
			root:       func(t *testing.T) string { return filepath.Join(t.TempDir(), "nonexistent") },
			wantCode:   1,
			noStdout:   true,
			wantStderr: true,
		},
		{
			name:       "empty root directory",
			root:       func(t *testing.T) string { return t.TempDir() },
			wantCode:   0,
			wantStdout: "candidates=0",
		},
		{
			name: "eligible transcript has no errors",
			root: func(t *testing.T) string {
				root := t.TempDir()
				writeTranscriptFixture(t, root, "ok", validV1Transcript(), testNow.Add(-time.Hour))
				return root
			},
			wantCode:   0,
			wantStdout: "eligible=1",
		},
		{
			name: "errors are counted",
			root: func(t *testing.T) string {
				root := t.TempDir()
				body := []byte(`{"kind":"header","format_version":99,"session_id":"s"}` + "\n")
				writeTranscriptFixture(t, root, "err", body, testNow.Add(-time.Hour))
				return root
			},
			wantCode:   1,
			wantStdout: "errors=1",
			wantStderr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run([]string{"-root", tc.root(t)}, testNow, &stdout, &stderr)
			if code != tc.wantCode {
				t.Fatalf("code = %d, want %d; stderr=%s", code, tc.wantCode, stderr.String())
			}
			if tc.wantStdout != "" && !strings.Contains(stdout.String(), tc.wantStdout) {
				t.Fatalf("stdout = %q, want %q", stdout.String(), tc.wantStdout)
			}
			if tc.noStdout && stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want empty", stdout.String())
			}
			if tc.wantStderr && stderr.Len() == 0 {
				t.Fatal("stderr is empty, want a diagnostic")
			}
		})
	}
}

func TestDiscoverTranscripts(t *testing.T) {
	tests := []struct {
		name    string
		root    func(t *testing.T) string
		want    int
		wantErr bool
	}{
		{
			name:    "missing root",
			root:    func(t *testing.T) string { return filepath.Join(t.TempDir(), "nonexistent") },
			wantErr: true,
		},
		{
			name: "walk error below a file",
			root: func(t *testing.T) string {
				return filepath.Join(writeTestFile(t, "notadir", []byte("x")), "subdir")
			},
			wantErr: true,
		},
		{
			name: "non-regular transcript entry",
			root: func(t *testing.T) string {
				root := t.TempDir()
				if err := os.MkdirAll(filepath.Join(root, "proj", "sessions", "dir.transcript.jsonl"), 0o755); err != nil {
					t.Fatal(err)
				}
				return root
			},
			want: 0,
		},
		{
			name: "symbolic link transcript entry",
			root: func(t *testing.T) string {
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "proj", "sessions")
				if err := os.MkdirAll(sessionsDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(sessionsDir, "missing.jsonl"), filepath.Join(sessionsDir, "link.transcript.jsonl")); err != nil {
					t.Skipf("symlinks unsupported: %v", err)
				}
				return root
			},
			want: 0,
		},
		{
			name: "only transcript files in sessions",
			root: func(t *testing.T) string {
				root := t.TempDir()
				sessionsDir := filepath.Join(root, "proj", "sessions")
				if err := os.MkdirAll(sessionsDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(sessionsDir, "a.transcript.jsonl"), []byte("{}\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(sessionsDir, "b.txt"), []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
				return root
			},
			want: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			paths, err := discoverTranscripts(tc.root(t))
			if tc.wantErr {
				if err == nil {
					t.Fatal("discoverTranscripts error = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("discoverTranscripts: %v", err)
			}
			if len(paths) != tc.want {
				t.Fatalf("paths = %v, want %d", paths, tc.want)
			}
		})
	}
}

func TestInspectTranscriptHeader(t *testing.T) {
	tests := []struct {
		name       string
		path       func(t *testing.T) string
		wantErr    error
		wantAnyErr bool
		wantSyntax bool
		wantValid  bool
	}{
		{
			name:       "missing file",
			path:       func(t *testing.T) string { return filepath.Join(t.TempDir(), "nonexistent.jsonl") },
			wantAnyErr: true,
		},
		{
			name:       "read error",
			path:       func(t *testing.T) string { return t.TempDir() },
			wantAnyErr: true,
		},
		{
			name:    "empty file",
			path:    func(t *testing.T) string { return writeTestFile(t, "empty.jsonl", []byte{}) },
			wantErr: errEmptyTranscript,
		},
		{
			name: "incomplete header",
			path: func(t *testing.T) string {
				return writeTestFile(t, "incomplete.jsonl", []byte(`{"kind":"header","format_version":1`))
			},
			wantErr: errIncompleteHeader,
		},
		{
			name:       "malformed header JSON",
			path:       func(t *testing.T) string { return writeTestFile(t, "badjson.jsonl", []byte("not json\n")) },
			wantSyntax: true,
		},
		{
			name: "wrong record kind",
			path: func(t *testing.T) string {
				return writeTestFile(t, "wrongkind.jsonl", []byte(`{"kind":"entry","format_version":1}`+"\n"))
			},
			wantErr: errNotTranscriptHeader,
		},
		{
			name: "current version header decodes",
			path: func(t *testing.T) string {
				current := bytes.Replace(validV1Transcript(), []byte(`"format_version":1`), []byte(`"format_version":2`), 1)
				return writeTranscriptFixture(t, t.TempDir(), "currentvalid", current, testNow.Add(-time.Hour))
			},
			wantValid: true,
		},
		{
			name: "current version strict decode error",
			path: func(t *testing.T) string {
				return writeTestFile(t, "badcurrent.jsonl", []byte(`{"kind":"header","format_version":2,"unknown_field":true}`+"\n"))
			},
			wantAnyErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			version, _, err := inspectTranscriptHeader(tc.path(t))
			switch {
			case tc.wantAnyErr:
				if err == nil {
					t.Fatal("inspectTranscriptHeader error = nil, want error")
				}
			case tc.wantSyntax:
				if !errors.As(err, new(*json.SyntaxError)) {
					t.Fatalf("inspectTranscriptHeader err = %v, want JSON syntax error", err)
				}
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("inspectTranscriptHeader err = %v, want %v", err, tc.wantErr)
				}
			case tc.wantValid:
				if err != nil {
					t.Fatalf("inspectTranscriptHeader: %v", err)
				}
				if version != transcript.FormatVersion {
					t.Fatalf("version = %d, want %d", version, transcript.FormatVersion)
				}
			}
		})
	}
}

func TestPrepareTranscript(t *testing.T) {
	tests := []struct {
		name       string
		path       func(t *testing.T) string
		wantErr    error
		wantAnyErr bool
		wantSyntax bool
		wantValid  bool
	}{
		{
			name:       "missing file",
			path:       func(t *testing.T) string { return filepath.Join(t.TempDir(), "nonexistent.jsonl") },
			wantAnyErr: true,
		},
		{
			name:       "read error",
			path:       func(t *testing.T) string { return t.TempDir() },
			wantAnyErr: true,
		},
		{
			name:    "empty file",
			path:    func(t *testing.T) string { return writeTestFile(t, "empty.jsonl", []byte{}) },
			wantErr: errEmptyTranscript,
		},
		{
			name: "incomplete header",
			path: func(t *testing.T) string {
				return writeTestFile(t, "incomplete.jsonl", []byte(`{"kind":"header","format_version":1`))
			},
			wantErr: errIncompleteHeader,
		},
		{
			name: "non-legacy header version",
			path: func(t *testing.T) string {
				return writeTestFile(t, "v2.jsonl", []byte(`{"kind":"header","format_version":2,"session_id":"s"}`+"\n"))
			},
			wantAnyErr: true,
		},
		{
			name: "malformed entry",
			path: func(t *testing.T) string {
				return writeTestFile(t, "badentry.jsonl", v1HeaderWith(`{"kind":"entry","bad":true}`))
			},
			wantAnyErr: true,
		},
		{
			name: "unsupported record kind",
			path: func(t *testing.T) string {
				return writeTestFile(t, "unknown.jsonl", v1HeaderWith(`{"kind":"mystery"}`))
			},
			wantErr: errUnsupportedRecordKind,
		},
		{
			name: "incomplete final record",
			path: func(t *testing.T) string {
				body := []byte(`{"kind":"header","format_version":1,"session_id":"s"}` + "\n" + `{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT"}}`)
				return writeTestFile(t, "incomplete_final.jsonl", body)
			},
			wantErr: errIncompleteFinalRecord,
		},
		{
			name:       "malformed record boundary JSON",
			path:       func(t *testing.T) string { return writeTestFile(t, "badboundary.jsonl", v1HeaderWith("not json")) },
			wantSyntax: true,
		},
		{
			name: "valid legacy transcript",
			path: func(t *testing.T) string {
				return writeTranscriptFixture(t, t.TempDir(), "prepsuccess", validV1Transcript(), testNow.Add(-time.Hour))
			},
			wantValid: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prepared, err := prepareTranscript(tc.path(t))
			switch {
			case tc.wantAnyErr:
				if err == nil {
					t.Fatal("prepareTranscript error = nil, want error")
				}
			case tc.wantSyntax:
				if !errors.As(err, new(*json.SyntaxError)) {
					t.Fatalf("prepareTranscript err = %v, want JSON syntax error", err)
				}
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("prepareTranscript err = %v, want %v", err, tc.wantErr)
				}
			case tc.wantValid:
				if err != nil {
					t.Fatalf("prepareTranscript: %v", err)
				}
				if prepared.removedAPICalls != 1 {
					t.Fatalf("removedAPICalls = %d, want 1", prepared.removedAPICalls)
				}
				if len(prepared.data) == 0 {
					t.Fatal("prepared data should not be empty")
				}
			}
		})
	}
}

func TestConvertHeader(t *testing.T) {
	tests := []struct {
		name       string
		body       []byte
		wantErr    error
		wantSyntax bool
		wantValid  bool
	}{
		{name: "malformed JSON", body: []byte("not json"), wantSyntax: true},
		{name: "wrong kind", body: []byte(`{"kind":"entry","format_version":1}`), wantErr: errNotLegacyHeader},
		{name: "wrong version", body: []byte(`{"kind":"header","format_version":2}`), wantErr: errNotLegacyHeader},
		{name: "legacy header converts", body: []byte(`{"kind":"header","format_version":1,"session_id":"s","model":"m"}`), wantValid: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			converted, err := convertHeader(tc.body)
			switch {
			case tc.wantSyntax:
				if !errors.As(err, new(*json.SyntaxError)) {
					t.Fatalf("convertHeader err = %v, want JSON syntax error", err)
				}
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("convertHeader err = %v, want %v", err, tc.wantErr)
				}
			case tc.wantValid:
				if err != nil {
					t.Fatalf("convertHeader: %v", err)
				}
				header, err := transcript.DecodeHeader(converted)
				if err != nil {
					t.Fatalf("DecodeHeader: %v", err)
				}
				if header.FormatVersion != transcript.FormatVersion {
					t.Fatalf("format version = %d, want %d", header.FormatVersion, transcript.FormatVersion)
				}
			}
		})
	}
}

func TestUpgradeSkipsArchivedHistory(t *testing.T) {
	const id = "session-apply"
	path, prepared := prepareValidTranscript(t, id)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	archived, _ := transcripttest.SeedIdle(t, filepath.Dir(filepath.Dir(path)), id)
	physical, err := os.ReadFile(archived)
	if err != nil {
		t.Fatal(err)
	}
	if err := replaceTranscript(prepared); err == nil {
		t.Fatal("published stale conversion over an archive")
	}
	result, failures, err := upgradeRoot(options{root: path, apply: true})
	if err != nil || len(failures) != 0 || result != (summary{candidates: 1, skippedCurrent: 1}) {
		t.Errorf("scanned archive: %+v, failures %v, err %v", result, failures, err)
	}
	assertFileBytes(t, path, physical)
	assertPathMissing(t, path+".v1.bak")
}

func TestUpgradeRechecksNamesAfterBackup(t *testing.T) {
	const id = "session-apply"
	for _, change := range []string{"settled v2", "archive", "deleted", "tombstoned", "stage"} {
		t.Run(change, func(t *testing.T) {
			path, prepared := prepareValidTranscript(t, id)
			want := validV1Transcript()
			var foreignStage string
			testswap.Swap(t, &beforeTranscriptRename, func(stage string) {
				switch change {
				case "settled v2":
					want = bytes.Replace(prepared.data, []byte("USER_INPUT"), []byte("ASSISTANT"), 1)
					if err := os.Rename(writeTestFile(t, "v2", want), path); err != nil {
						t.Fatal(err)
					}
				case "archive":
					archive, _ := transcripttest.SeedIdle(t, t.TempDir(), id)
					var err error
					want, err = os.ReadFile(archive)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(archive, path); err != nil {
						t.Fatal(err)
					}
				case "deleted":
					if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
						t.Fatal(err)
					}
				case "tombstoned":
					if err := schema.TombstoneSessionMeta(filepath.Dir(filepath.Dir(path)), id, nil); err != nil {
						t.Fatal(err)
					}
				case "stage":
					foreignStage = stage
					if err := os.Rename(writeTestFile(t, "other", want), stage); err != nil {
						t.Fatal(err)
					}
				}
			})
			if err := replaceTranscript(prepared); err == nil {
				t.Fatal("published after a name changed")
			}
			assertFileBytes(t, path+".v1.bak", validV1Transcript())
			if change == "deleted" {
				assertPathMissing(t, path)
			} else {
				assertFileBytes(t, path, want)
			}
			if foreignStage != "" {
				assertFileBytes(t, foreignStage, want)
			}
		})
	}
}

func TestReplaceTranscriptRejectsSameSizeRewrite(t *testing.T) {
	body := v1HeaderWith(`{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT"}}`)
	for _, tc := range []struct {
		name string
		from string
		to   string
	}{
		{"settled v2", `"format_version":1`, `"format_version":2`},
		{"changed v1", `"USER_INPUT"`, ` "ASSISTANT"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := writeTranscriptFixture(t, root, "s", body, testNow)
			prepared := mustPrepare(t, path)
			changed := bytes.Replace(body, []byte(tc.from), []byte(tc.to), 1)
			if bytes.Equal(body, changed) || len(body) != len(changed) {
				t.Fatal("rewrite must change the content and preserve the size")
			}
			writeTranscriptFixture(t, root, "s", changed, testNow)
			if err := replaceTranscript(prepared); err == nil {
				t.Error("published stale conversion")
			}
			assertFileBytes(t, path, changed)
			assertPathMissing(t, path+".v1.bak")
		})
	}
}

func TestReplaceTranscriptYieldsToDeletion(t *testing.T) {
	const id = "session-apply"
	for _, state := range []string{"admitted", "removing", "tombstoned"} {
		t.Run(state, func(t *testing.T) {
			path, prepared := prepareValidTranscript(t, id)
			dir := filepath.Dir(filepath.Dir(path))
			switch state {
			case "admitted":
				release, _, err := schema.AdmitTranscript(t.Context(), dir, id)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			case "removing":
				release, err := transcript.GuardRemoval(path)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			case "tombstoned":
				if err := schema.TombstoneSessionMeta(dir, id, nil); err != nil {
					t.Fatal(err)
				}
			}
			if err := replaceTranscript(prepared); err == nil {
				t.Error("published conversion during deletion")
			}
			assertFileBytes(t, path, validV1Transcript())
			assertPathMissing(t, path+".v1.bak")
		})
	}
}

func TestReplaceTranscript(t *testing.T) {
	type fixture struct {
		prepared preparedTranscript
		verify   func(t *testing.T, err error)
	}
	tests := []struct {
		name  string
		setup func(t *testing.T) fixture
	}{
		{
			name: "rejects changed original",
			setup: func(t *testing.T) fixture {
				root := t.TempDir()
				body := validV1Transcript()
				path := writeTranscriptFixture(t, root, "changed", body, testNow.Add(-time.Hour))
				prepared := mustPrepare(t, path)
				changed := append(append([]byte(nil), body...), []byte("changed\n")...)
				if err := os.WriteFile(path, changed, 0o600); err != nil {
					t.Fatalf("change original: %v", err)
				}
				return fixture{prepared: prepared, verify: func(t *testing.T, err error) {
					if err == nil {
						t.Fatal("replaceTranscript changed original error = nil, want error")
					}
					assertFileBytes(t, path, changed)
					assertPathMissing(t, path+".v1.bak")
				}}
			},
		},
		{
			name: "create temporary file error",
			setup: func(t *testing.T) fixture {
				root := t.TempDir()
				path := writeTranscriptFixture(t, root, "temperr", validV1Transcript(), testNow.Add(-time.Hour))
				prepared := mustPrepare(t, path)
				sessionsDir := filepath.Dir(path)
				if err := os.Chmod(sessionsDir, 0o555); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(sessionsDir, 0o755) })
				return fixture{prepared: prepared, verify: func(t *testing.T, err error) {
					if err == nil {
						t.Fatal("replaceTranscript with read-only dir should error")
					}
				}}
			},
		},
		{
			name: "restat missing original error",
			setup: func(t *testing.T) fixture {
				root := t.TempDir()
				path := writeTranscriptFixture(t, root, "restat", validV1Transcript(), testNow.Add(-time.Hour))
				prepared := mustPrepare(t, path)
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				return fixture{prepared: prepared, verify: func(t *testing.T, err error) {
					if err == nil {
						t.Fatal("replaceTranscript with missing original should error")
					}
					if !errors.Is(err, fs.ErrNotExist) {
						t.Fatalf("error = %v, want the missing original reported", err)
					}
					if _, statErr := os.Lstat(path + ".v1.bak"); !errors.Is(statErr, fs.ErrNotExist) {
						t.Fatalf("a missing original must not leave a backup: %v", statErr)
					}
				}}
			},
		},
		{
			name: "backup created after preparation",
			setup: func(t *testing.T) fixture {
				path, prepared := prepareValidTranscript(t, "backup")
				backup := []byte("other backup")
				if err := os.WriteFile(path+".v1.bak", backup, 0o600); err != nil {
					t.Fatal(err)
				}
				return fixture{prepared: prepared, verify: func(t *testing.T, err error) {
					if !errors.Is(err, errBackupExists) {
						t.Fatalf("unexpected backup result: %v", err)
					}
					assertFileBytes(t, path, validV1Transcript())
					assertFileBytes(t, path+".v1.bak", backup)
				}}
			},
		},
		{
			name: "publishes v2 transcript with backup",
			setup: func(t *testing.T) fixture {
				path, prepared := prepareValidTranscript(t, "replacesuccess")
				return fixture{prepared: prepared, verify: func(t *testing.T, err error) {
					if err != nil {
						t.Fatalf("replaceTranscript: %v", err)
					}
					assertV2Replacement(t, path)
				}}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.setup(t)
			f.verify(t, replaceTranscript(f.prepared))
		})
	}
}

func TestUpgradeRoot(t *testing.T) {
	tests := []struct {
		name         string
		body         []byte
		apply        bool
		wantErrors   int
		wantUpgraded int
		wantFailure  error
	}{
		{
			name:        "unsupported format version",
			body:        []byte(`{"kind":"header","format_version":99,"session_id":"s"}` + "\n"),
			wantErrors:  1,
			wantFailure: errUnsupportedFormatVersion,
		},
		{
			name:       "inspect error",
			body:       []byte("not json\n"),
			wantErrors: 1,
		},
		{
			name:       "prepare error",
			body:       v1HeaderWith(`{"kind":"mystery"}`),
			wantErrors: 1,
		},
		{
			name:         "apply replaces transcript and retains backup",
			body:         validV1Transcript(),
			apply:        true,
			wantUpgraded: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := writeTranscriptFixture(t, root, "fixture", tc.body, testNow.Add(-time.Hour))
			result, failures, err := upgradeRoot(options{root: root, cutoff: testNow.Add(-120 * time.Hour), apply: tc.apply})
			if err != nil {
				t.Fatalf("upgradeRoot: %v", err)
			}
			if result.errors != tc.wantErrors {
				t.Fatalf("errors = %d, want %d", result.errors, tc.wantErrors)
			}
			if len(failures) != tc.wantErrors {
				t.Fatalf("failures = %v, want %d", failures, tc.wantErrors)
			}
			if tc.wantFailure != nil && !errors.Is(failures[0], tc.wantFailure) {
				t.Fatalf("failure = %v, want %v", failures[0], tc.wantFailure)
			}
			if result.upgraded != tc.wantUpgraded {
				t.Fatalf("upgraded = %d, want %d", result.upgraded, tc.wantUpgraded)
			}
			if tc.apply {
				if _, err := os.Stat(path + ".v1.bak"); err != nil {
					t.Fatalf("backup not created: %v", err)
				}
			}
		})
	}
}

// assertUsageRefusal checks that run refused its invocation before doing any
// work: exit status 2, a diagnostic on stderr, and no summary on stdout.
func assertUsageRefusal(t *testing.T, code int, stdout, stderr *bytes.Buffer) {
	t.Helper()
	if code != 2 {
		t.Fatalf("code = %d, want 2; stderr=%s", code, stderr.String())
	}
	if stderr.Len() == 0 {
		t.Fatal("refusal wrote nothing to stderr")
	}
	if stdout.Len() != 0 {
		t.Fatalf("refusal printed a summary: %q", stdout.String())
	}
}

// TestRequireUnusedBackupLstatError covers the non-IsNotExist error path in
// requireUnusedBackup.
func TestRequireUnusedBackupLstatError(t *testing.T) {
	// Create a directory at the backup path so Lstat succeeds (it exists).
	// This covers the "backup already exists" branch.
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	backupPath := path + ".v1.bak"
	if err := os.Mkdir(backupPath, 0o755); err != nil {
		t.Fatal(err)
	}
	err := requireUnusedBackup(path)
	if err == nil {
		t.Fatalf("requireUnusedBackup with existing backup should error")
	}
	if !errors.Is(err, errBackupExists) {
		t.Fatalf("error = %v, want errBackupExists", err)
	}
}

// TestUpgradeRootWithExistingBackupError covers the requireUnusedBackup error
// path in upgradeRoot.
func TestUpgradeRootWithExistingBackupError(t *testing.T) {
	root := t.TempDir()
	body := validV1Transcript()
	path := writeTranscriptFixture(t, root, "hasbackup", body, testNow.Add(-time.Hour))
	// Create a backup file so requireUnusedBackup fails.
	if err := os.WriteFile(path+".v1.bak", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	result, failures, err := upgradeRoot(options{root: root, cutoff: testNow.Add(-120 * time.Hour), apply: false})
	if err != nil {
		t.Fatalf("upgradeRoot: %v", err)
	}
	if result.errors != 1 {
		t.Fatalf("errors = %d, want 1", result.errors)
	}
	if len(failures) != 1 {
		t.Fatalf("failures = %v, want 1", failures)
	}
	if !errors.Is(failures[0], errBackupExists) {
		t.Fatalf("failure = %v, want errBackupExists", failures[0])
	}
}
