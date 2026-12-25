package hub

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// writeMCPFixture writes a minimal .mcp.json file with one stdio server and
// one http server, matching mcpprobe's own test fixtures for a
// deterministic available/unreachable pair.
func writeMCPFixture(t *testing.T, dir, stdioCommand, httpURL string) string {
	t.Helper()
	path := filepath.Join(dir, "mcp.json")
	data := `{"mcpServers": {
		"local-tool": {"command": "` + stdioCommand + `"},
		"remote-api": {"type": "http", "url": "` + httpURL + `"}
	}}`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("writing mcp.json fixture: %v", err)
	}
	return path
}

// refusedURL returns an http:// URL nobody is listening on: bind a loopback
// listener, then close it immediately, mirroring mcpprobe's own
// TestProbe_ConnectionRefused_Unreachable fixture.
//
// The port is picked on 127.0.0.2 because the kernel can hand a port freed on
// 127.0.0.1 to a parallel httptest server before the probe dials it, which
// turns a refused-connection probe into a success. A socket bound to 127.0.0.1
// does not answer connections addressed to 127.0.0.2, so no such server can
// answer this one. A dial to the closed 127.0.0.2 port is refused immediately
// rather than dropped, so the probe still reports the connection failure its
// callers assert. A host that cannot bind the alias skips rather than fails.
func refusedURL(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.2:0")
	if errors.Is(err, syscall.EADDRNOTAVAIL) {
		t.Skipf("host cannot bind loopback alias: %v", err)
	}
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("closing listener: %v", err)
	}
	return "http://" + addr
}

func TestTildeHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, tc := range []struct {
		name string
		path string
		want string
	}{
		{name: "under home", path: filepath.Join(home, "projects", "evener"), want: "~/projects/evener"},
		{name: "home itself", path: home, want: "~"},
		{name: "outside home", path: "/etc/passwd", want: "/etc/passwd"},
		{name: "sibling sharing the home prefix", path: home + "b", want: home + "b"},
		{name: "below a sibling sharing the home prefix", path: filepath.Join(home+"b", "x"), want: filepath.Join(home+"b", "x")},
	} {
		if got := tildeHome(tc.path); got != tc.want {
			t.Errorf("%s: tildeHome(%q) = %q, want %q", tc.name, tc.path, got, tc.want)
		}
	}
}

func TestFileSizeHuman(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, tc := range []struct {
		size int64
		want string
	}{
		{0, "0 B"},
		{1<<10 - 1, "1023 B"},
		{1 << 10, "1 KB"},
		{2 << 10, "2 KB"},
		{1<<20 - 1, "1023 KB"},
		{1 << 20, "1 MB"},
		{2 << 20, "2 MB"},
		{1<<30 - 1, "1023 MB"},
		{1 << 30, "1 GB"},
	} {
		path := filepath.Join(dir, fmt.Sprintf("size-%d", tc.size))
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		// A sparse file reaches the gigabyte boundary without writing the bytes.
		if err := os.Truncate(path, tc.size); err != nil {
			t.Fatal(err)
		}
		if got := fileSizeHuman(path); got != tc.want {
			t.Errorf("fileSizeHuman(%d bytes) = %q, want %q", tc.size, got, tc.want)
		}
	}
	if got := fileSizeHuman(filepath.Join(dir, "missing")); got != "" {
		t.Errorf("fileSizeHuman(missing) = %q, want empty", got)
	}
}

// Files younger than two minutes read alike. Older ones count minutes for two
// hours, then hours for two days, then days, so ages one unit apart read
// differently up to each boundary.
func TestFileAgeHuman(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	aged := func(age time.Duration) string {
		t.Helper()
		path := filepath.Join(dir, fmt.Sprintf("aged-%d", age))
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-age)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
		return fileAgeHuman(path)
	}
	recent := aged(0)
	if recent == "" {
		t.Fatal("fileAgeHuman(just written) is empty, want an age")
	}
	if got := aged(time.Minute); got != recent {
		t.Errorf("fileAgeHuman(1m) = %q, want the %q of a file just written", got, recent)
	}
	seen := map[string]time.Duration{recent: 0}
	for _, age := range []time.Duration{
		5 * time.Minute, 6 * time.Minute, 90 * time.Minute, 91 * time.Minute,
		3 * time.Hour, 46 * time.Hour, 47 * time.Hour,
		72 * time.Hour, 120 * time.Hour,
	} {
		got := aged(age)
		if previous, dup := seen[got]; dup {
			t.Errorf("fileAgeHuman(%v) = %q, the same as for %v", age, got, previous)
		}
		seen[got] = age
	}
	if got := fileAgeHuman(filepath.Join(dir, "missing")); got != "" {
		t.Errorf("fileAgeHuman(missing) = %q, want empty", got)
	}
}
