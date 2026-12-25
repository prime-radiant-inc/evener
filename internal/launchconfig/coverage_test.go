package launchconfig

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/spf13/afero"
)

func TestValidateRepoRelativePathResolutionError(t *testing.T) {
	errSentinel := errors.New("rel failed")
	err := validateRepoRelativePath("/repo", "child", func(string, string) (string, error) {
		return "", errSentinel
	})
	if !errors.Is(err, errSentinel) || !strings.Contains(err.Error(), "path resolution") {
		t.Fatalf("validateRepoRelativePath error = %v", err)
	}
}

func TestCanonicalHashEncodeError(t *testing.T) {
	sentinel := errors.New("encode failed")
	_, err := canonicalHashTOML([]byte("model = \"x\""), func(io.Writer, Layer) error {
		return sentinel
	})
	if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "canonical hash: encode") {
		t.Fatalf("canonicalHashTOML error = %v", err)
	}
}

// A launch must not run without settings the user saved, such as a sandbox, so it
// stops. Listing MCP servers runs nothing under them, so it goes on and names the
// file it could not read.
func TestResolveMalformedLegacyProjectFile(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := t.TempDir()
	paths, err := PathsFor(stateRoot, cwd)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, paths.LegacyProject, "sandbox = \"restricted\"\ninvalid {{{")
	writeFile(t, paths.Global, `model = "my/model"`)

	if _, err := Resolve(stateRoot, cwd, Layer{}); !errors.Is(err, errProjectSettingsUnusable) {
		t.Fatalf("Resolve error = %v, want the launch stopped", err)
	}
	got, err := ResolveForMCPListing(stateRoot, cwd)
	if err != nil || got.Effective.Model != "my/model" {
		t.Fatalf("model = %q, err = %v, want the rest of the configuration listed", got.Effective.Model, err)
	}
	if notes := got.MCPDiagnostics(); len(notes) != 1 || !strings.Contains(notes[0], paths.LegacyProject) {
		t.Fatalf("MCP diagnostics = %q, want the unusable file named", notes)
	}

	writeFile(t, paths.Global, "invalid {{{")
	if _, err := ResolveForMCPListing(stateRoot, cwd); err == nil {
		t.Fatal("listing hid an unusable global file")
	}
}

func TestLoadProjectLayerLegacyStatError(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := t.TempDir()
	paths, err := PathsFor(stateRoot, cwd)
	if err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("legacy stat failed")
	fs := &statFailureFS{Fs: afero.NewMemMapFs(), path: paths.LegacyProject, err: sentinel}
	_, diags, err := loadLegacyProjectLayerFS(fs, paths)
	if !errors.Is(err, sentinel) || !hasDiagnostic(diags, LayerProject, legacyProjectLaunchFile) {
		t.Fatalf("error = %v, diagnostics = %#v, want the stat failure reported", err, diags)
	}
}

type statFailureFS struct {
	afero.Fs
	path string
	err  error
}

func (fs *statFailureFS) Stat(name string) (os.FileInfo, error) {
	if name == fs.path {
		return nil, fs.err
	}
	return fs.Fs.Stat(name)
}

func TestComputeTrustStateUnknownDecision(t *testing.T) {
	meta := Meta{Trust: MetaTrust{Hashes: []string{"hash"}, Decision: "pending"}}
	if got := ComputeTrustState("hash", meta.Trust); got != TrustUntrusted {
		t.Fatalf("ComputeTrustState = %q, want %q", got, TrustUntrusted)
	}
}
