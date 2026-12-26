package hub

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

func TestImageRoutesRevalidateWithoutResendingBytes(t *testing.T) {
	image := append(bytes.Clone(sessionImageTestPNG), make([]byte, (64<<10)-len(sessionImageTestPNG))...)
	sha := imageSha(image)
	etag := `"` + sha + `"`
	cwd := t.TempDir()
	path := filepath.Join(cwd, "shot.png")
	if err := os.WriteFile(path, image, 0o600); err != nil {
		t.Fatal(err)
	}
	past := seedSessionImageSession(t, cwd, image, "image/png")
	srv, seen := newRemoteSessionImageServer(t, hubcore.WebConfig{Past: past}, appwire.SessionImageResponse{
		MediaType: "image/png", Size: int64(len(image)), SHA: sha, Data: image,
	})
	read := func(t *testing.T, path, header string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("If-None-Match", header)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp, body
	}
	for _, route := range []struct{ name, path string }{
		{"local file", "/doc/image?session=" + sessionImageTestSession + "&path=shot.png"},
		{"local transcript", "/s/" + sessionImageTestSession + "/images/" + sha},
		{"remote file", "/doc/image?session=h1%3At1&path=shot.png"},
		{"remote transcript", "/s/h1:t1/images/" + sha},
	} {
		t.Run(route.name, func(t *testing.T) {
			for _, tc := range []struct {
				name, header string
				status, size int
			}{
				{"initial", "", http.StatusOK, len(image)},
				{"matching", etag, http.StatusNotModified, 0},
				{"weak", "W/" + etag, http.StatusNotModified, 0},
				{"list", `"other", W/` + etag, http.StatusNotModified, 0},
				{"any", "*", http.StatusNotModified, 0},
				{"stale", `"other"`, http.StatusOK, len(image)},
			} {
				t.Run(tc.name, func(t *testing.T) {
					resp, body := read(t, route.path, tc.header)
					if resp.StatusCode != tc.status || len(body) != tc.size || resp.Header.Get("ETag") != etag {
						t.Errorf("status=%d body=%d bytes ETag=%q, want status=%d body=%d bytes ETag=%q", resp.StatusCode, len(body), resp.Header.Get("ETag"), tc.status, tc.size, etag)
					}
					if tc.size > 0 && !bytes.Equal(body, image) {
						t.Error("image response changed")
					}
				})
			}
		})
	}
	if calls := len(seen()); calls != 12 {
		t.Fatalf("remote reads=%d, want one validated read per remote request (12)", calls)
	}
	for _, tc := range []struct {
		name   string
		data   []byte
		status int
	}{
		{"changed", append(bytes.Clone(image), 1), http.StatusOK},
		{"invalid", []byte("not an image"), http.StatusNotFound},
		{"missing", nil, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.data == nil {
				err = os.Remove(path)
			} else {
				err = os.WriteFile(path, tc.data, 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			resp, body := read(t, "/doc/image?session="+sessionImageTestSession+"&path=shot.png", etag)
			if resp.StatusCode != tc.status || resp.Header.Get("ETag") == etag {
				t.Fatalf("status=%d ETag=%q, want status=%d and no old validator", resp.StatusCode, resp.Header.Get("ETag"), tc.status)
			}
			if tc.status == http.StatusOK && !bytes.Equal(body, tc.data) {
				t.Fatal("changed image did not return current bytes")
			}
		})
	}
	for _, method := range []string{http.MethodHead, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			web := NewWebServer(hubcore.WebConfig{Past: past})
			req := httptest.NewRequest(method, "/", nil)
			req.Header.Set("If-None-Match", etag)
			rec := httptest.NewRecorder()
			web.handleSessionImage(rec, req, sessionImageTestSession, sha)
			status, size := http.StatusNotModified, 0
			if method == http.MethodPost {
				status, size = http.StatusOK, len(image)
			}
			if rec.Code != status || rec.Body.Len() != size {
				t.Fatalf("status=%d body=%d bytes, want status=%d body=%d bytes", rec.Code, rec.Body.Len(), status, size)
			}
		})
	}
}

func TestImageRevalidationPreservesRemoteRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reply  any
		status int
	}{
		{"invalid bytes", appwire.SessionImageResponse{MediaType: "image/png", Size: 1, SHA: sessionImageRouteSha, Data: []byte{1}}, http.StatusNotFound},
		{"missing", appwire.ResourceNotFound("image missing"), http.StatusNotFound},
		{"unavailable", appwire.WireError{Code: appwire.CodeUnavailable, Message: "host unavailable"}, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, seen := newRemoteSessionImageServer(t, hubcore.WebConfig{}, tc.reply)
			req, err := http.NewRequest(http.MethodGet, srv.URL+"/s/h1:t1/images/"+sessionImageRouteSha, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("If-None-Match", "*")
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.status || len(seen()) != 1 {
				t.Fatalf("status=%d reads=%d, want status=%d reads=1", resp.StatusCode, len(seen()), tc.status)
			}
		})
	}
}
