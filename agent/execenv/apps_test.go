//go:build linux || darwin

package execenv

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/testfs"
)

func TestCommandEnvironmentSessionApps(t *testing.T) {
	e := cacheTestEnv(t)
	key := envvars.EVENERAppsDir.Name
	e.inheritedEnv = func() []string { return []string{key + "=inherited"} }
	for _, extra := range []map[string]string{nil, {key: "override"}} {
		if got := e.commandEnvironment(extra); countKey(got, key) != 0 {
			t.Fatalf("unbound command environment leaked %s", key)
		}
	}
	if err := e.BindAppsDir(t.TempDir(), "sessions/test/apps"); err != nil {
		t.Fatal(err)
	}
	defer e.CloseAppsDir()
	extra := map[string]string{key: "override"}
	for _, vars := range []map[string]string{nil, extra} {
		got := e.commandEnvironment(vars)
		if countKey(got, key) != 1 || envToMap(got)[key] != e.AppsDir() {
			t.Fatalf("app directory = %q", envToMap(got)[key])
		}
	}
	if extra[key] != "override" {
		t.Fatal("modified caller environment")
	}
}

func TestSessionApps(t *testing.T) {
	state := t.TempDir()
	root := testfs.CanonicalTempDir(t)
	for _, writable := range []bool{true, false} {
		e := NewLocalExecutionEnvironment(root)
		scope := sandbox.AccessScope{Read: sandbox.ReadWorktreeOnly, ReadRoots: []string{root}}
		if writable {
			scope.WriteRoots = []string{root}
		}
		e.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeRestricted, FileTool: scope, Spawned: scope, WriteBlocked: !writable}
		if err := e.BindAppsDir(state, "sessions/session/apps"); err != nil {
			t.Fatal(err)
		}
		dir := e.AppsDir()
		path := filepath.Join(dir, "counter.html")
		if e.EnsureCommandWorkingDirectory(dir) != nil || e.EnsureCommandWorkingDirectory(filepath.Dir(dir)) == nil {
			t.Fatal("cwd scope")
		}
		if !slices.Contains(e.commandEnvironment(nil), envvars.EVENERAppsDir.Assignment(dir)) {
			t.Fatal("missing export")
		}
		if _, err := e.WriteFile(path, "one"); (err == nil) != writable {
			t.Fatalf("write %t: %v", writable, err)
		}
		if writable {
			if _, err := e.EditFile(path, "one", "two", false); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("counter.html", filepath.Join(dir, "link.html")); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := e.ReadFile(path, nil, nil); err != nil {
			t.Fatal(err)
		}
		if entries, err := e.ListDirectory(dir, 1); err != nil || len(entries) == 0 {
			t.Fatalf("list %v %v", entries, err)
		}
		if found, err := e.Glob(context.Background(), "*.html", dir); err != nil || len(found) == 0 {
			t.Fatalf("glob %v %v", found, err)
		}
		if !slices.Contains(e.Sandbox.Spawned.ReadRoots, dir) || slices.Contains(e.Sandbox.Spawned.WriteRoots, dir) != writable {
			t.Fatal("spawn scope")
		}
		hits, err := e.Grep(context.Background(), "two", dir, "*.html", false, 10, "files_with_matches")
		if err != nil || !strings.Contains(hits, "counter.html") {
			t.Fatalf("grep: %q %v", hits, err)
		}
		p := *e.Sandbox
		p.Backend = sandbox.BackendBwrap
		w, err := sandbox.NewWrapper(p, "/usr/bin/bwrap", sandbox.SessionDirs{})
		if err != nil {
			t.Fatal(err)
		}
		e.Wrapper = w
		if got := envToMap(e.commandEnvironment(nil))[envvars.EVENERAppsDir.Name]; got != dir {
			t.Fatalf("sandboxed directory = %q", got)
		}
		args := w.Wrap([]string{"true"}, root)
		hasBind := func(flag string) bool {
			for i := 0; i+2 < len(args); i++ {
				if args[i] == flag && args[i+1] == dir && args[i+2] == dir {
					return true
				}
			}
			return false
		}
		// A writable directory is bound writable alone; a read-only one read-only.
		if hasBind("--ro-bind") == writable || hasBind("--bind") != writable {
			t.Fatalf("incorrect apps bind: %v", args)
		}
		_, params := sandbox.SeatbeltPolicy(p, sandbox.SessionDirs{}, func(s string) string { return s })
		read, write := false, false
		for _, p := range params {
			if p.Path == dir {
				read = read || strings.HasPrefix(p.Key, "READABLE_ROOT_")
				write = write || strings.HasPrefix(p.Key, "WRITABLE_ROOT_")
			}
		}
		if !read || write != writable {
			t.Fatalf("incorrect seatbelt params: %v", params)
		}
		f, err := e.OpenHTMLApp("counter.html")
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(f)
		f.Close()
		if err != nil || string(b) != "two" {
			t.Fatalf("display %q %v", b, err)
		}
		if f, err := e.OpenHTMLApp("link.html"); err == nil {
			f.Close()
			t.Fatal("symlink accepted")
		}
		e.Cleanup()
	}
}
