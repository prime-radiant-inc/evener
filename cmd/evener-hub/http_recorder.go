package hub

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"primeradiant.com/evener/envvars"
)

// httpRecorderMaxBodyBytes caps the request-body copy a recording keeps. The
// downstream handler still receives the full body; only the recorded copy is
// bounded so a large upload cannot blow up the recording file or memory.
const httpRecorderMaxBodyBytes = 64 << 10

var (
	httpRecorderOpenFile = os.OpenFile
	httpRecorderMarshal  = json.Marshal
)

// recordedHTTPRequest is one JSONL line in hub-http.jsonl.
type recordedHTTPRequest struct {
	Method  string              `json:"method"`
	Path    string              `json:"path"`
	Query   string              `json:"query,omitempty"`
	Headers map[string][]string `json:"headers,omitempty"`
	Body    string              `json:"body,omitempty"`
}

// newHTTPRequestRecorder returns middleware that appends every inbound request
// to <stateRoot>/hub-http.jsonl for fuzz-corpus harvesting. It is opt-in via
// EVENER_RECORD_HTTP and default-off: when unset (or the file cannot be opened) it
// returns the identity middleware, so the handler stack is byte-identical to the
// unrecorded one. Recording is side-effect-only — a failed write is swallowed
// and never changes the response.
func newHTTPRequestRecorder(stateRoot string) func(http.Handler) http.Handler {
	identity := func(next http.Handler) http.Handler { return next }
	if !envvars.RecorderEnabled(envvars.EVENERRecordHTTP) {
		return identity
	}
	f, err := httpRecorderOpenFile(filepath.Join(stateRoot, "hub-http.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return identity
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close() //nolint:errcheck // best-effort; recording remains disabled if its mode cannot be secured
		return identity
	}
	var mu sync.Mutex
	write := func(rec recordedHTTPRequest) {
		line, err := httpRecorderMarshal(rec)
		if err != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		f.Write(append(line, '\n')) //nolint:errcheck // best-effort; recording never affects the response
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path := r.URL.Path
			segments := strings.Split(path, "/")
			if len(segments) > 2 && segments[1] == "auth" {
				segments[2] = "[redacted]"
				path = strings.Join(segments, "/")
			}
			query := r.URL.Query()
			if _, ok := query["token"]; ok {
				query.Set("token", "[redacted]")
			}
			headers := make(http.Header, len(r.Header))
			for name, values := range r.Header {
				if strings.EqualFold(name, "Authorization") || strings.EqualFold(name, "Cookie") || strings.EqualFold(name, "Set-Cookie") {
					headers[name] = []string{"[redacted]"}
					continue
				}
				headers[name] = append([]string(nil), values...)
			}
			rec := recordedHTTPRequest{
				Method:  r.Method,
				Path:    path,
				Query:   query.Encode(),
				Headers: headers,
			}
			// Inspection submissions contain a single-use claim credential and private browser observations.
			if r.Body != nil && !strings.HasPrefix(path, "/api/html-debug/") {
				// Read a capped copy for the recording, then restore the body so the
				// downstream handler still sees every byte.
				capped, _ := io.ReadAll(io.LimitReader(r.Body, httpRecorderMaxBodyBytes)) //nolint:errcheck
				rec.Body = string(capped)
				r.Body = struct {
					io.Reader
					io.Closer
				}{Reader: io.MultiReader(bytes.NewReader(capped), r.Body), Closer: r.Body}
			}
			write(rec)
			next.ServeHTTP(w, r)
		})
	}
}
