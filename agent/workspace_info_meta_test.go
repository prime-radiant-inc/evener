//go:build unix

package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func writeWorkspaceFile(t *testing.T, root, rel string, body []byte) {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestScanWorkspaceTreatsSpecialBuildHintFilesAsAbsent pins that a FIFO or a
// device at a build-hint name neither stalls the scan nor feeds the prompt,
// while the workspace's healthy hints are still reported.
func TestScanWorkspaceTreatsSpecialBuildHintFilesAsAbsent(t *testing.T) {
	t.Parallel()

	healthy := map[string][]byte{
		"go.mod":       []byte("module example.com/healthy\n\ngo 1.24\n"),
		"package.json": []byte(`{"scripts":{"healthy-script":"true"}}`),
		"Makefile":     []byte("healthy-target:\n\t@true\n"),
	}
	healthyHint := map[string]string{
		"go.mod":       "example.com/healthy",
		"package.json": "healthy-script",
		"Makefile":     "healthy-target",
	}

	special := map[string]func(t *testing.T, path string){
		"fifo": func(t *testing.T, path string) {
			if err := syscall.Mkfifo(path, 0o644); err != nil {
				t.Fatalf("mkfifo: %v", err)
			}
		},
		"device symlink": func(t *testing.T, path string) {
			if err := os.Symlink("/dev/zero", path); err != nil {
				t.Fatalf("symlink: %v", err)
			}
		},
	}

	for kind, makeSpecial := range special {
		for specialName := range healthy {
			t.Run(kind+"/"+specialName, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				for name, body := range healthy {
					if name != specialName {
						writeWorkspaceFile(t, root, name, body)
					}
				}
				makeSpecial(t, filepath.Join(root, specialName))

				buildInfo := ScanWorkspace(root).BuildInfo

				for name, hint := range healthyHint {
					present := strings.Contains(buildInfo, hint)
					if name == specialName && present {
						t.Errorf("%s hint %q reported from a special file: %q", name, hint, buildInfo)
					}
					if name != specialName && !present {
						t.Errorf("healthy %s hint %q missing: %q", name, hint, buildInfo)
					}
				}
			})
		}
	}
}

// TestScanWorkspaceDoesNotReadBuildHintsThroughLinksOutsideWorkspace pins the
// workspace boundary for go.mod and package.json: a link that leaves the
// workspace reads as absent, and a link that stays inside it still counts.
func TestScanWorkspaceDoesNotReadBuildHintsThroughLinksOutsideWorkspace(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	root := filepath.Join(parent, "workspace")
	writeWorkspaceFile(t, parent, "outside/go.mod", []byte("module example.com/outside\n"))
	writeWorkspaceFile(t, parent, "outside/package.json", []byte(`{"scripts":{"outside-script":"true"}}`))
	writeWorkspaceFile(t, root, "tools/Makefile", []byte("inside-target:\n"))

	if err := os.Symlink(filepath.Join(parent, "outside", "go.mod"), filepath.Join(root, "go.mod")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../outside/package.json", filepath.Join(root, "package.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("tools/Makefile", filepath.Join(root, "Makefile")); err != nil {
		t.Fatal(err)
	}

	buildInfo := ScanWorkspace(root).BuildInfo

	for _, outside := range []string{"example.com/outside", "outside-script"} {
		if strings.Contains(buildInfo, outside) {
			t.Errorf("hint %q read through a link outside the workspace: %q", outside, buildInfo)
		}
	}
	if !strings.Contains(buildInfo, "inside-target") {
		t.Errorf("hint behind a link inside the workspace missing: %q", buildInfo)
	}
}

// largePackageJSON builds a monorepo-shaped package.json of at least minBytes:
// many scripts plus a large dependency listing.
func largePackageJSON(minBytes int) []byte {
	var scripts, deps bytes.Buffer
	for i := 0; scripts.Len()+deps.Len() < minBytes; i++ {
		if i > 0 {
			scripts.WriteString(",\n")
			deps.WriteString(",\n")
		}
		fmt.Fprintf(&scripts, "    \"build:pkg-%05d\": \"turbo run build --filter=@monorepo/pkg-%05d\"", i, i)
		fmt.Fprintf(&deps, "    \"@monorepo/pkg-%05d\": \"workspace:^1.0.0\"", i)
	}
	return fmt.Appendf(nil, "{\n  \"name\": \"monorepo\",\n  \"private\": true,\n  \"scripts\": {\n%s\n  },\n  \"dependencies\": {\n%s\n  }\n}\n", scripts.Bytes(), deps.Bytes())
}

// TestScanWorkspaceReadsLargeRealShapedBuildHints pins that the size backstop
// sits far above real monorepo build files.
func TestScanWorkspaceReadsLargeRealShapedBuildHints(t *testing.T) {
	t.Parallel()
	root := t.TempDir()

	writeWorkspaceFile(t, root, "package.json", largePackageJSON(6<<20))

	var gomod bytes.Buffer
	gomod.WriteString("module example.com/monorepo\n\ngo 1.24\n\nrequire (\n")
	for i := 0; gomod.Len() < 3<<20; i++ {
		fmt.Fprintf(&gomod, "\texample.com/dep%06d v1.%d.0 // indirect\n", i, i%50)
	}
	gomod.WriteString(")\n")
	writeWorkspaceFile(t, root, "go.mod", gomod.Bytes())

	var makefile bytes.Buffer
	for i := 0; makefile.Len() < 4<<20; i++ {
		fmt.Fprintf(&makefile, "VAR_%06d := value-%06d\n", i, i)
	}
	makefile.WriteString("release-all:\n\t@echo release\n")
	writeWorkspaceFile(t, root, "Makefile", makefile.Bytes())

	buildInfo := ScanWorkspace(root).BuildInfo

	for _, want := range []string{"build:pkg-00000", "example.com/monorepo", "release-all"} {
		if !strings.Contains(buildInfo, want) {
			t.Errorf("hint %q missing from large real-shaped workspace", want)
		}
	}
}

// TestScanWorkspaceSkipsOversizedBuildHintWithDiagnostic pins the size
// backstop: a build-hint file over the cap reads as absent, logs a warning
// naming it, and leaves the other hints in place.
//
// Not parallel: replaces the default slog logger to capture the warning.
func TestScanWorkspaceSkipsOversizedBuildHintWithDiagnostic(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	root := t.TempDir()
	writeWorkspaceFile(t, root, "package.json", largePackageJSON(maxWorkspaceMetaFileBytes+1))
	writeWorkspaceFile(t, root, "go.mod", []byte("module example.com/healthy\n"))

	buildInfo := ScanWorkspace(root).BuildInfo

	if strings.Contains(buildInfo, "build:pkg-00000") {
		t.Errorf("oversized package.json was read: %.200q", buildInfo)
	}
	if !strings.Contains(buildInfo, "example.com/healthy") {
		t.Errorf("healthy go.mod hint missing: %q", buildInfo)
	}

	var warned bool
	for line := range strings.Lines(logs.String()) {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decoding log line %q: %v", line, err)
		}
		if rec["level"] == "WARN" && rec["file"] == "package.json" {
			warned = true
		}
	}
	if !warned {
		t.Errorf("no warning names the skipped file; logs: %s", logs.String())
	}
}
