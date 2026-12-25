package hub

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubedge"
	"primeradiant.com/evener/envvars"
)

// readHTTPRecordings parses hub-http.jsonl into its recorded entries.
func readHTTPRecordings(t *testing.T, path string) []recordedHTTPRequest {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open recording: %v", err)
	}
	defer f.Close() //nolint:errcheck
	var out []recordedHTTPRequest
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec recordedHTTPRequest
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode line %q: %v", line, err)
		}
		out = append(out, rec)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan recording: %v", err)
	}
	return out
}

// With EVENER_RECORD_HTTP unset the middleware is identity: no file is written and
// the wrapped handler's behavior is byte-identical.
func TestHTTPRecorderDisabledIsNoOp(t *testing.T) {
	t.Setenv(envvars.EVENERRecordHTTP.Name, "")
	root := t.TempDir()

	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body) //nolint:errcheck
		w.WriteHeader(http.StatusTeapot)
		w.Write([]byte("seen:" + string(body))) //nolint:errcheck
	})
	mw := newHTTPRequestRecorder(root)
	handler := mw(inner)

	req := httptest.NewRequest(http.MethodPost, "/api/health?x=1", strings.NewReader("payload"))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusTeapot || rec.Body.String() != "seen:payload" {
		t.Fatalf("behavior changed with recorder disabled: code=%d body=%q", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, "hub-http.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("recording file created while disabled: err=%v", err)
	}
}

// With EVENER_RECORD_HTTP set the middleware records each request and still passes
// the request through unchanged (the body remains readable downstream).
func TestHTTPRecorderRecordsAndPreservesBody(t *testing.T) {
	t.Setenv(envvars.EVENERRecordHTTP.Name, "1")
	root := t.TempDir()

	var seenBody string
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body) //nolint:errcheck
		seenBody = string(body)
		w.WriteHeader(http.StatusOK)
	})
	handler := newHTTPRequestRecorder(root)(inner)

	req := httptest.NewRequest(http.MethodPost, "/api/health?foo=bar", strings.NewReader("hello-body"))
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if seenBody != "hello-body" {
		t.Fatalf("downstream body altered: %q", seenBody)
	}

	recs := readHTTPRecordings(t, filepath.Join(root, "hub-http.jsonl"))
	if len(recs) != 1 {
		t.Fatalf("got %d recordings, want 1", len(recs))
	}
	got := recs[0]
	if got.Method != http.MethodPost || got.Path != "/api/health" || got.Query != "foo=bar" || got.Body != "hello-body" {
		t.Fatalf("recording mismatch: %+v", got)
	}
	if got.Headers["Hx-Request"][0] != "true" {
		t.Fatalf("headers not recorded: %+v", got.Headers)
	}
}

func TestHTTPRecorderRedactsCredentials(t *testing.T) {
	t.Setenv(envvars.EVENERRecordHTTP.Name, "1")
	root := t.TempDir()
	handler := newHTTPRequestRecorder(root)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	req := httptest.NewRequest(http.MethodGet, "/auth/SECRET?token=QUERYSECRET&keep=yes", nil)
	req.Header.Set("Authorization", "Bearer SECRET")
	req.Header.Set("Cookie", "session=COOKIESECRET")
	req.Header.Set("Set-Cookie", "session=SETCOOKIESECRET; HttpOnly")
	req.Header.Set("X-Request-Id", "request-123")
	handler.ServeHTTP(httptest.NewRecorder(), req)

	path := filepath.Join(root, "hub-http.jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read recording: %v", err)
	}
	line := string(data)
	for _, secret := range []string{"SECRET", "COOKIESECRET", "SETCOOKIESECRET", "QUERYSECRET"} {
		if strings.Contains(line, secret) {
			t.Errorf("recording contains secret %q: %s", secret, line)
		}
	}
	recs := readHTTPRecordings(t, path)
	if len(recs) != 1 {
		t.Fatalf("got %d recordings, want 1", len(recs))
	}
	got := recs[0]
	if got.Method != http.MethodGet || got.Path != "/auth/[redacted]" || got.Query != "keep=yes&token=%5Bredacted%5D" {
		t.Errorf("recording mismatch: %+v", got)
	}
	for _, header := range []string{"Authorization", "Cookie", "Set-Cookie"} {
		if got.Headers[header][0] != "[redacted]" {
			t.Errorf("%s not redacted: %+v", header, got.Headers[header])
		}
	}
	if got.Headers["X-Request-Id"][0] != "request-123" {
		t.Errorf("non-secret header not recorded: %+v", got.Headers)
	}

	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, hubedge.SignInCodePath+"SIGNINCODE", nil))
	recs = readHTTPRecordings(t, path)
	if len(recs) != 2 || strings.Contains(recs[1].Path, "SIGNINCODE") {
		t.Errorf("sign-in code not redacted: %+v", recs)
	}

	other := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	handler.ServeHTTP(httptest.NewRecorder(), other)
	recs = readHTTPRecordings(t, path)
	if len(recs) != 3 || recs[2].Path != "/api/health" {
		t.Errorf("non-secret path not recorded: %+v", recs)
	}
}

func TestNewHTTPRequestRecorderRepairsFileMode(t *testing.T) {
	t.Setenv(envvars.EVENERRecordHTTP.Name, "1")
	root := t.TempDir()
	path := filepath.Join(root, "hub-http.jsonl")
	if err := os.WriteFile(path, nil, 0o664); err != nil {
		t.Fatalf("create recording: %v", err)
	}
	if err := os.Chmod(path, 0o664); err != nil {
		t.Fatalf("set recording mode: %v", err)
	}
	newHTTPRequestRecorder(root)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat recording: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("recording mode = %04o, want 0600", got)
	}
}

// Oversized bodies are capped, not buffered without bound, and the downstream
// handler still sees the full body.
func TestHTTPRecorderCapsBody(t *testing.T) {
	t.Setenv(envvars.EVENERRecordHTTP.Name, "on")
	root := t.TempDir()

	big := strings.Repeat("A", httpRecorderMaxBodyBytes+5000)
	var seenLen int
	handler := newHTTPRequestRecorder(root)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body) //nolint:errcheck
		seenLen = len(body)
	}))
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(big))
	handler.ServeHTTP(httptest.NewRecorder(), req)

	if seenLen != len(big) {
		t.Fatalf("downstream saw %d bytes, want full %d", seenLen, len(big))
	}
	recs := readHTTPRecordings(t, filepath.Join(root, "hub-http.jsonl"))
	if len(recs) != 1 || len(recs[0].Body) != httpRecorderMaxBodyBytes {
		t.Fatalf("body not capped to %d: got %d recordings, body len %d", httpRecorderMaxBodyBytes, len(recs), bodyLen(recs))
	}
}

// TestReadHTTPRecordings_ScanErrorFailsTest verifies that a scan failure
// while reading hub-http.jsonl (here, a line exceeding the 16MB buffer cap
// set on the scanner) fails the test loudly rather than silently returning
// whatever was decoded before the error - Scan() returns false identically
// for a clean EOF and a real read error, so only scanner.Err() tells them
// apart.
//
// readHTTPRecordings calls t.Fatalf on its own T, and a failing subtest
// always marks its parent as failed too, so the only way to observe "did it
// fail correctly" without permanently red-ing this test binary is to run
// the failing case in a subprocess and check its exit status.
const scanErrorSubprocEnv = "EVENER_TEST_SCANERROR_SUBPROC"

func TestReadHTTPRecordings_ScanErrorFailsTest(t *testing.T) {
	// In the subprocess, use the fixture path the parent already wrote -
	// don't regenerate it, or a fresh t.TempDir() path would never match
	// and we'd recurse into another subprocess forever.
	if path := os.Getenv(scanErrorSubprocEnv); path != "" {
		readHTTPRecordings(t, path)
		return
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "hub-http.jsonl")
	tooLong := strings.Repeat("x", 16*1024*1024+10)
	if err := os.WriteFile(path, []byte(tooLong+"\n"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestReadHTTPRecordings_ScanErrorFailsTest$")
	cmd.Env = append(os.Environ(), scanErrorSubprocEnv+"="+path)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected readHTTPRecordings to fail the test on a scan error, but the subprocess exited cleanly:\n%s", out)
	}
}

func bodyLen(recs []recordedHTTPRequest) int {
	if len(recs) == 0 {
		return -1
	}
	return len(recs[0].Body)
}

// A recording file that cannot be opened turns the recorder off entirely: the
// request still reaches the handler and nothing is ever recorded.
func TestHTTPRecorderOpenFailureDisablesRecording(t *testing.T) {
	t.Setenv(envvars.EVENERRecordHTTP.Name, "1")
	previousOpen, previousMarshal := httpRecorderOpenFile, httpRecorderMarshal
	t.Cleanup(func() { httpRecorderOpenFile, httpRecorderMarshal = previousOpen, previousMarshal })
	httpRecorderOpenFile = func(string, int, os.FileMode) (*os.File, error) { return nil, errors.New("open refused") }
	marshals := 0
	httpRecorderMarshal = func(v any) ([]byte, error) {
		marshals++
		return json.Marshal(v)
	}

	rr := httptest.NewRecorder()
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) })
	newHTTPRequestRecorder(t.TempDir())(next).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	if rr.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want the handler's %d", rr.Code, http.StatusAccepted)
	}
	if marshals != 0 {
		t.Fatalf("recorder tried to record %d request(s) after its file failed to open", marshals)
	}
}

// A request that cannot be encoded is skipped: the response is unchanged and no
// partial line reaches the recording file.
func TestHTTPRecorderMarshalFailureWritesNothing(t *testing.T) {
	t.Setenv(envvars.EVENERRecordHTTP.Name, "1")
	previousMarshal := httpRecorderMarshal
	t.Cleanup(func() { httpRecorderMarshal = previousMarshal })
	httpRecorderMarshal = func(any) ([]byte, error) { return nil, errors.New("marshal refused") }
	root := t.TempDir()

	rr := httptest.NewRecorder()
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) })
	newHTTPRequestRecorder(root)(next).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	if rr.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want the handler's %d", rr.Code, http.StatusAccepted)
	}
	recorded, err := os.ReadFile(filepath.Join(root, "hub-http.jsonl"))
	if err != nil || len(recorded) != 0 {
		t.Fatalf("recording after a marshal failure = %q, %v, want an empty file", recorded, err)
	}
}
