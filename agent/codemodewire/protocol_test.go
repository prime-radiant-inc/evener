package codemodewire_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/codemodewire"
)

func TestBuildIdentity(t *testing.T) {
	t.Parallel()

	tmp := filepath.Join(t.TempDir(), "fake-bin")
	if err := os.WriteFile(tmp, []byte("v1"), 0o700); err != nil {
		t.Fatal(err)
	}

	// Stamped release builds use versionLong verbatim.
	releaseID := codemodewire.BuildIdentity("abc1234 (2026-11-28T00:00:00Z)", tmp)
	if releaseID != "abc1234 (2026-11-28T00:00:00Z)" {
		t.Fatalf("release identity = %q, want versionLong verbatim", releaseID)
	}

	// Unstamped dev builds include file size/mtime fingerprint and change on rebuild.
	dev1 := codemodewire.BuildIdentity("dev (no build info)", tmp)
	if !strings.Contains(dev1, "|size=2|mtime=") {
		t.Fatalf("dev identity %q missing size/mtime fingerprint", dev1)
	}
	if err := os.WriteFile(tmp, []byte("v2-longer"), 0o700); err != nil {
		t.Fatal(err)
	}
	dev2 := codemodewire.BuildIdentity("dev (no build info)", tmp)
	if dev1 == dev2 {
		t.Fatalf("expected dev identity to change after binary rewrite, both = %q", dev1)
	}

	// Empty or missing exePath falls back cleanly.
	fallbackEmpty := codemodewire.BuildIdentity("dev (no build info)", "")
	if fallbackEmpty != "dev (no build info)" {
		t.Fatalf("empty exePath fallback = %q", fallbackEmpty)
	}
	fallbackMissing := codemodewire.BuildIdentity("dev (no build info)", filepath.Join(t.TempDir(), "missing"))
	if fallbackMissing != "dev (no build info)" {
		t.Fatalf("missing exePath fallback = %q", fallbackMissing)
	}
}

func TestFrameReader_EnforcesMaxBytes(t *testing.T) {
	t.Parallel()

	oversized := bytes.Repeat([]byte("a"), 2048)
	var wire bytes.Buffer
	wire.WriteString(`{"type":"eval_cell","payload":{"code":"`)
	wire.Write(oversized)
	wire.WriteString(`"}}` + "\n")

	fr := codemodewire.NewFrameReader(&wire, 512)
	_, err := fr.ReadFrame()
	if !errors.Is(err, codemodewire.ErrFrameTooLarge) {
		t.Fatalf("ReadFrame err = %v, want ErrFrameTooLarge", err)
	}

	// Exact boundary including trailing newline: payload+newline == maxBytes succeeds,
	// payload+newline == maxBytes+1 fails with ErrFrameTooLarge.
	validLine := `{"type":"shutdown","req_id":"r1"}` // 33 bytes
	exactFR := codemodewire.NewFrameReader(strings.NewReader(validLine+"\n"), len(validLine)+1)
	got, err := exactFR.ReadFrame()
	if err != nil || got.Type != codemodewire.FrameShutdown || got.ReqID != "r1" {
		t.Fatalf("exact boundary ReadFrame = (%+v, %v), want shutdown r1", got, err)
	}

	tooLongByNewline := codemodewire.NewFrameReader(strings.NewReader(validLine+"\n"), len(validLine))
	if _, err := tooLongByNewline.ReadFrame(); !errors.Is(err, codemodewire.ErrFrameTooLarge) {
		t.Fatalf("newline-over-limit err = %v, want ErrFrameTooLarge", err)
	}

	// Blank-line skipping, unterminated trailing frame, and clean io.EOF.
	stream := "\n   \r\n" + validLine + "\n\n" + `{"type":"shutdown","req_id":"r2"}`
	blankFR := codemodewire.NewFrameReader(strings.NewReader(stream), 256)
	f1, err := blankFR.ReadFrame()
	if err != nil || f1.ReqID != "r1" {
		t.Fatalf("frame 1 = (%+v, %v), want r1", f1, err)
	}
	f2, err := blankFR.ReadFrame()
	if err != nil || f2.ReqID != "r2" {
		t.Fatalf("frame 2 = (%+v, %v), want r2", f2, err)
	}
	if _, err := blankFR.ReadFrame(); !errors.Is(err, io.EOF) {
		t.Fatalf("frame 3 err = %v, want io.EOF", err)
	}
}

func TestWriteFrame_PreservesXMLWithoutHTMLEscapingExpansion(t *testing.T) {
	t.Parallel()

	// 2 MiB of compact XML fragments would expand past the 4 MiB frame cap if
	// encoded with Go's default HTML escaping ('<'/'&'/'>' -> 6 bytes each).
	xmlChunk := strings.Repeat("<tag>a&b</tag>", 140_000) // ~1.96 MiB raw
	snap, err := codemodewire.MarshalNoEscapeHTML(map[string]any{"xml": xmlChunk})
	if err != nil {
		t.Fatalf("MarshalNoEscapeHTML: %v", err)
	}
	frame, err := codemodewire.NewFrame(codemodewire.FrameCellDone, 1, 1, "req-xml", codemodewire.CellDonePayload{
		OK:                true,
		WorkspaceSnapshot: snap,
	})
	if err != nil {
		t.Fatalf("NewFrame: %v", err)
	}
	var wire bytes.Buffer
	if err := codemodewire.WriteFrame(&wire, frame); err != nil {
		t.Fatalf("WriteFrame(2 MiB XML snapshot) failed: %v", err)
	}
	if bytes.Contains(wire.Bytes(), []byte(`\u003c`)) || bytes.Contains(wire.Bytes(), []byte(`\u0026`)) {
		t.Fatal("WriteFrame HTML-escaped angle brackets or ampersands in wire payload")
	}
	fr := codemodewire.NewFrameReader(&wire, codemodewire.MaxFrameBytes)
	got, err := fr.ReadFrame()
	if err != nil {
		t.Fatalf("ReadFrame: %v", err)
	}
	var done codemodewire.CellDonePayload
	if err := codemodewire.DecodePayload(got, &done); err != nil {
		t.Fatalf("DecodePayload: %v", err)
	}
	if !bytes.Equal(done.WorkspaceSnapshot, snap) {
		t.Fatalf("round-tripped snapshot len=%d != original len=%d", len(done.WorkspaceSnapshot), len(snap))
	}
}

func TestMethodFSHostCallRoundTrip(t *testing.T) {
	t.Parallel()

	args, err := json.Marshal(codemodewire.FSCallPayload{Op: "readFile", Path: "notes/a.txt"})
	if err != nil {
		t.Fatalf("marshal fs call args: %v", err)
	}

	// A confined Node fs host call carries its op, path, and requested text
	// encoding; an empty encoding decodes back as the binary-mode (Buffer)
	// shape.
	frame, err := codemodewire.NewFrame(codemodewire.FrameHostCall, 1, 1, "req-fs", codemodewire.HostCallPayload{
		Method: codemodewire.MethodFS,
		Args:   args,
	})
	if err != nil {
		t.Fatalf("NewFrame: %v", err)
	}
	if !bytes.Contains(frame.Payload, []byte(`"method":"fs"`)) {
		t.Fatalf("fs host call payload = %s, want method %q", frame.Payload, codemodewire.MethodFS)
	}
	var hc codemodewire.HostCallPayload
	if err := json.Unmarshal(frame.Payload, &hc); err != nil {
		t.Fatalf("decode host call: %v", err)
	}
	if hc.Method != codemodewire.MethodFS {
		t.Fatalf("host call method = %q, want %q", hc.Method, codemodewire.MethodFS)
	}
	var call codemodewire.FSCallPayload
	if err := json.Unmarshal(hc.Args, &call); err != nil {
		t.Fatalf("decode fs call args: %v", err)
	}
	if call.Op != "readFile" || call.Path != "notes/a.txt" || call.Encoding != "" {
		t.Fatalf("fs call = %+v, want op readFile path notes/a.txt with no encoding", call)
	}
}

func TestFSClass(t *testing.T) {
	t.Parallel()
	cases := []struct {
		op        string
		wantClass string
		wantOK    bool
	}{
		{"readFile", "read_file", true},
		{"stat", "read_file", true},
		{"lstat", "read_file", true},
		{"exists", "read_file", true},
		{"realpath", "read_file", true},
		{"readdir", "list_dir", true},
		{"cwd", "", true},
		{"writeFile", "write_file", true},
		{"appendFile", "write_file", true},
		{"mkdir", "write_file", true},
		{"rm", "write_file", true},
		{"unlink", "write_file", true},
		{"rename", "write_file", true},
		{"unknown", "", false},
	}
	for _, tc := range cases {
		if got, ok := codemodewire.FSClass(tc.op); got != tc.wantClass || ok != tc.wantOK {
			t.Errorf("FSClass(%q) = (%q, %v), want (%q, %v)", tc.op, got, ok, tc.wantClass, tc.wantOK)
		}
	}
}

func TestFSCallPayloadWriteFieldsRoundTrip(t *testing.T) {
	t.Parallel()

	mode := uint32(0o600)
	args, err := json.Marshal(codemodewire.FSCallPayload{
		Op:        "writeFile",
		Path:      "out.txt",
		NewPath:   "renamed.txt",
		Data:      "payload",
		DataB64:   "cGF5bG9hZA==",
		Encoding:  "utf8",
		Flag:      "wx",
		Mode:      &mode,
		Recursive: true,
		Force:     true,
	})
	if err != nil {
		t.Fatalf("marshal fs write args: %v", err)
	}
	for _, want := range []string{
		`"op":"writeFile"`, `"path":"out.txt"`, `"new_path":"renamed.txt"`,
		`"data":"payload"`, `"data_base64":"cGF5bG9hZA=="`, `"encoding":"utf8"`,
		`"flag":"wx"`, `"mode":384`, `"recursive":true`, `"force":true`,
	} {
		if !bytes.Contains(args, []byte(want)) {
			t.Fatalf("fs write args = %s, want %s present", args, want)
		}
	}

	var call codemodewire.FSCallPayload
	if err := json.Unmarshal(args, &call); err != nil {
		t.Fatalf("decode fs write args: %v", err)
	}
	if call.Op != "writeFile" || call.Path != "out.txt" || call.NewPath != "renamed.txt" ||
		call.Data != "payload" || call.DataB64 != "cGF5bG9hZA==" || call.Encoding != "utf8" ||
		call.Flag != "wx" || call.Mode == nil || *call.Mode != 0o600 || !call.Recursive || !call.Force {
		t.Fatalf("fs write call = %+v, want every write field preserved", call)
	}

	// Explicit zero mode round-trips as non-nil *uint32(0).
	zero := uint32(0)
	zeroArgs, err := json.Marshal(codemodewire.FSCallPayload{Op: "writeFile", Path: "z.txt", Mode: &zero})
	if err != nil {
		t.Fatalf("marshal zero mode: %v", err)
	}
	if !bytes.Contains(zeroArgs, []byte(`"mode":0`)) {
		t.Fatalf("zero mode args = %s, want explicit mode:0", zeroArgs)
	}
	var zeroCall codemodewire.FSCallPayload
	if err := json.Unmarshal(zeroArgs, &zeroCall); err != nil || zeroCall.Mode == nil || *zeroCall.Mode != 0 {
		t.Fatalf("zero mode decoded = %+v (err=%v), want Mode=0", zeroCall, err)
	}

	readArgs, err := json.Marshal(codemodewire.FSCallPayload{Op: "readFile", Path: "a.txt"})
	if err != nil {
		t.Fatalf("marshal fs read args: %v", err)
	}
	for _, absent := range []string{"new_path", "data", "data_base64", "flag", "mode", "recursive", "force"} {
		if bytes.Contains(readArgs, []byte(absent)) {
			t.Fatalf("fs read args = %s, want %q omitted", readArgs, absent)
		}
	}
}
