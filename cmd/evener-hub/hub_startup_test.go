package hub

import (
	"bytes"
	"io/fs"
	"log/slog"
	"strings"
	"testing"
	"testing/fstest"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubedge"
	"primeradiant.com/evener/internal/hubendpoint"
)

// unbuiltDist is the embed a plain `go build` produces: only PLACEHOLDER, so
// no page route can serve the app shell.
func unbuiltDist() fs.FS {
	return fstest.MapFS{"PLACEHOLDER": &fstest.MapFile{Data: []byte("run make build-web")}}
}

func TestAnnounceHubWarnsWhenWebAppUnbuilt(t *testing.T) {
	record := hubendpoint.Record{
		BoundAddr:           "127.0.0.1:9180",
		RequestedListenAddr: "127.0.0.1:9180",
		ListenSource:        "config",
	}
	hostname := func() (string, error) { return "hub.example", nil }
	announce := func(dist fs.FS) string {
		var buf bytes.Buffer
		announceHub(t.Context(), &buf, record, "/run/dir", "/state/root", hubedge.LoadBrowserSessions("", "auth-token", slog.New(slog.DiscardHandler)).CreateSignInCode, hostname, dist)
		return buf.String()
	}

	built := announce(spaDist())
	unbuilt := announce(unbuiltDist())
	var warning bytes.Buffer
	warnUnbuiltWebApp(&warning, unbuiltDist())
	if warning.Len() == 0 {
		t.Fatal("unbuilt dist wrote no warning")
	}
	if strings.HasSuffix(built, warning.String()) {
		t.Fatal("built announcement emitted the unbuilt warning")
	}
	if extra := strings.TrimPrefix(unbuilt, built); extra != warning.String() {
		t.Fatalf("unbuilt announcement trailing output = %q, want exactly the helper's warning %q", extra, warning.String())
	}
}

func TestWarnUnbuiltWebApp(t *testing.T) {
	var buf bytes.Buffer
	warnUnbuiltWebApp(&buf, unbuiltDist())
	if strings.TrimSpace(buf.String()) == "" {
		t.Fatal("unbuilt dist wrote no warning")
	}

	buf.Reset()
	warnUnbuiltWebApp(&buf, spaDist())
	if buf.Len() != 0 {
		t.Fatalf("built dist wrote a warning: %q", buf.String())
	}
}
