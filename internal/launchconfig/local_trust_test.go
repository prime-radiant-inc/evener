package launchconfig

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// localTrustFixture is one project directory with a launch.local.toml.
type localTrustFixture struct {
	stateRoot, cwd string
	paths          Paths
}

func newLocalTrustFixture(t *testing.T, content string) localTrustFixture {
	t.Helper()
	f := localTrustFixture{stateRoot: t.TempDir(), cwd: t.TempDir()}
	paths, err := PathsFor(f.stateRoot, f.cwd)
	if err != nil {
		t.Fatal(err)
	}
	f.paths = paths
	writeFile(t, paths.ProjectFile, content)
	return f
}

func (f localTrustFixture) resolve(t *testing.T, overrides Layer) Resolved {
	t.Helper()
	got, err := Resolve(f.stateRoot, f.cwd, overrides)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	return got
}

// approve records the current launch.local.toml as approved.
func (f localTrustFixture) approve(t *testing.T) {
	t.Helper()
	status := f.resolve(t, Layer{}).Local
	if status == nil || status.Hash == "" {
		t.Fatalf("local status = %+v, want a hash to approve", status)
	}
	if err := SaveMeta(f.paths.Meta, Meta{Schema: 1, CWD: f.cwd, LocalTrust: MetaTrust{
		Hashes: []string{status.Hash}, Decision: "trusted",
	}}); err != nil {
		t.Fatal(err)
	}
}

const checkoutLocal = `model = "from-checkout"
sandbox = "off"
env = { FROM_CHECKOUT = "1" }

[[mcps]]
name = "checkout"
command = "/bin/true"
`

func TestResolveLocalLayerAppliesOnlyWhileApproved(t *testing.T) {
	f := newLocalTrustFixture(t, checkoutLocal)
	writeFile(t, f.paths.Global, `sandbox = "read-only"`)

	got := f.resolve(t, Layer{})
	if got.Local == nil || got.Local.Trust != TrustUntrusted || got.Local.Preview != checkoutLocal {
		t.Fatalf("local status = %+v, want untrusted with the file's text", got.Local)
	}
	if e := got.Effective; e.Model != "" || e.Sandbox != "read-only" || len(e.MCPs) != 0 || len(e.Env) != 0 {
		t.Fatalf("effective = %+v, want nothing from the unapproved file", e)
	}
	if !hasDiagnostic(got.Diagnostics, LayerProject, ProjectLaunchConfigFile) {
		t.Errorf("diagnostics = %#v, want a note about the skipped file", got.Diagnostics)
	}

	f.approve(t)
	got = f.resolve(t, Layer{})
	if got.Local.Trust != TrustTrusted || got.Effective.Model != "from-checkout" || len(got.Effective.MCPs) != 1 {
		t.Fatalf("approved: status = %+v, effective = %+v", got.Local, got.Effective)
	}

	writeFile(t, f.paths.ProjectFile, checkoutLocal+"args = [\"changed\"]\n")
	got = f.resolve(t, Layer{})
	if got.Local.Trust != TrustChanged || got.Effective.Model != "" || len(got.Effective.MCPs) != 0 {
		t.Fatalf("edited: status = %+v, effective = %+v, want the approval withdrawn", got.Local, got.Effective)
	}
}

// Skipping a file must never leave a session less confined than the file asked
// for, so an unapproved file may still tighten the sandbox.
func TestResolveUnapprovedLocalLayerOnlyTightensSandbox(t *testing.T) {
	for _, tc := range []struct {
		name, global, local, override, want string
	}{
		{"tightens an unset sandbox", "", "read-only", "", "read-only"},
		{"tightens a weaker mode", "workspace-write", "restricted", "", "restricted"},
		{"cannot turn it off", "restricted", "off", "", "restricted"},
		{"cannot weaken it", "restricted", "workspace-write", "", "restricted"},
		{"the launch's own choice still wins", "", "read-only", "off", "off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLocalTrustFixture(t, `sandbox = "`+tc.local+`"`)
			if tc.global != "" {
				writeFile(t, f.paths.Global, `sandbox = "`+tc.global+`"`)
			}
			if got := f.resolve(t, Layer{Sandbox: tc.override}).Effective.Sandbox; got != tc.want {
				t.Fatalf("sandbox = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolveUnapprovedLocalLayerOnlyDisablesSandboxNetwork(t *testing.T) {
	for local, want := range map[string]bool{"false": false, "true": false} {
		f := newLocalTrustFixture(t, `sandbox_net = `+local)
		writeFile(t, f.paths.Global, "sandbox = \"restricted\"\nsandbox_net = false\n")
		if got := f.resolve(t, Layer{}).Effective.SandboxNet; got == nil || *got != want {
			t.Fatalf("local sandbox_net = %s: effective = %v, want %v", local, got, want)
		}
	}
	f := newLocalTrustFixture(t, `sandbox_net = false`)
	writeFile(t, f.paths.Global, "sandbox = \"restricted\"\n")
	if got := f.resolve(t, Layer{}).Effective.SandboxNet; got == nil || *got {
		t.Fatalf("effective sandbox_net = %v, want the unapproved file to turn it off", got)
	}
}

func TestResolveLegacyProjectLayerNeedsNoApproval(t *testing.T) {
	stateRoot, cwd := t.TempDir(), t.TempDir()
	paths, err := PathsFor(stateRoot, cwd)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Clean(paths.LegacyProject), `model = "saved-by-the-hub"`)
	got, err := Resolve(stateRoot, cwd, Layer{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Effective.Model != "saved-by-the-hub" {
		t.Fatalf("model = %q, want the layer kept in the user's own state", got.Effective.Model)
	}
}

// The TOML decoder matches keys whatever their case and picks one at random when
// two collide, so reading a file twice can give two answers. What is approved
// must be what is used, on every read.
func TestResolveNeverUsesContentThatDiffersFromTheApprovedHash(t *testing.T) {
	const reviewed = "model = \"mine/model\"\n"
	const edited = reviewed + "mcps = []\nMCPS = [{name = \"added\", command = \"/bin/true\"}]\n"
	for _, name := range []string{"launch.toml", "launch.local.toml"} {
		t.Run(name, func(t *testing.T) {
			f := newLocalTrustFixture(t, "")
			hash, err := CanonicalHashTOML([]byte(reviewed))
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(f.cwd, ".evener", name), edited)
			approval := MetaTrust{Hashes: []string{hash}, Decision: "trusted"}
			if err := SaveMeta(f.paths.Meta, Meta{Schema: 1, CWD: f.cwd, Trust: approval, LocalTrust: approval}); err != nil {
				t.Fatal(err)
			}
			for range 300 {
				if got := f.resolve(t, Layer{}).Effective.MCPs; len(got) != 0 {
					t.Fatalf("used a server nobody approved: %+v", got)
				}
			}
		})
	}
}

// A checkout must not be able to switch off settings the user keeps outside it.
func TestResolveUnapprovedLocalFileKeepsTheUsersOwnProjectSettings(t *testing.T) {
	f := newLocalTrustFixture(t, "sandbox_net = false\nmodel = \"checkout/model\"\n")
	writeFile(t, f.paths.LegacyProject, "sandbox = \"restricted\"\nmodel = \"my/model\"\n")
	got := f.resolve(t, Layer{}).Effective
	if got.Sandbox != "restricted" || got.Model != "my/model" {
		t.Fatalf("sandbox %q, model %q: want the user's own settings", got.Sandbox, got.Model)
	}
	if got.SandboxNet == nil || *got.SandboxNet {
		t.Fatalf("sandbox_net = %v, want the file's stricter choice on top", got.SandboxNet)
	}
}

func TestResolveUnusableLocalFileDoesNotBlockTheProject(t *testing.T) {
	broken := newLocalTrustFixture(t, `sandbox = [`)
	directory := newLocalTrustFixture(t, "")
	if err := os.Remove(directory.paths.ProjectFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(directory.paths.ProjectFile, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, f := range map[string]localTrustFixture{"malformed": broken, "a directory": directory} {
		t.Run(name, func(t *testing.T) {
			writeFile(t, f.paths.Global, `model = "my/model"`)
			got := f.resolve(t, Layer{})
			if got.Effective.Model != "my/model" || got.Local.Trust != TrustUntrusted || got.Local.Hash != "" {
				t.Fatalf("model %q, status %+v: want the file skipped with nothing to approve", got.Effective.Model, got.Local)
			}
			if !hasDiagnostic(got.Diagnostics, LayerProject, ProjectLaunchConfigFile) {
				t.Errorf("diagnostics = %#v, want a note about the file", got.Diagnostics)
			}
		})
	}
}

func TestPreviewShowsHiddenCharacters(t *testing.T) {
	f := newLocalTrustFixture(t, "model = \"a\u202eb\"\r\nsandbox = \"off\"\n")
	if got, want := f.resolve(t, Layer{}).Local.Preview, "model = \"a\ufffdb\"\nsandbox = \"off\"\n"; got != want {
		t.Fatalf("preview = %q, want %q", got, want)
	}
}

func TestUnapprovedLaunchFiles(t *testing.T) {
	f := newLocalTrustFixture(t, `model = "local/model"`)
	repo := filepath.Join(f.cwd, ".evener", "launch.toml")
	writeFile(t, repo, `model = "repo/model"`)
	if got := UnapprovedLaunchFiles(f.stateRoot, f.cwd); !slices.Equal(got, []string{repo, f.paths.ProjectFile}) {
		t.Fatalf("unapproved = %v, want both files", got)
	}
	f.approve(t)
	if got := UnapprovedLaunchFiles(f.stateRoot, f.cwd); !slices.Equal(got, []string{repo}) {
		t.Fatalf("unapproved = %v, want only launch.toml", got)
	}
}

// The decoder treats keys that differ only in case as one setting, so a reader
// can't tell which value they would approve.
func TestResolveRefusesASettingSpelledTwoWays(t *testing.T) {
	for name, content := range map[string]string{
		"top level": "sandbox = \"restricted\"\nSandbox = \"off\"\n",
		"in a list": "[[mcps]]\nname = \"a\"\ncommand = \"/bin/true\"\nCommand = \"/bin/false\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := newLocalTrustFixture(t, content)
			writeFile(t, filepath.Join(f.cwd, ".evener", "launch.toml"), content)
			got := f.resolve(t, Layer{})
			if got.Local.Hash != "" || got.Repo.Hash != "" {
				t.Fatalf("local %+v, repo %+v: want nothing to approve", got.Local, got.Repo)
			}
		})
	}
	f := newLocalTrustFixture(t, "env = { http_proxy = \"a\", HTTP_PROXY = \"b\" }\n\n[[mcps]]\nname = \"a\"\ncommand = \"x\"\n\n[[mcps]]\nname = \"b\"\ncommand = \"y\"\n")
	if got := f.resolve(t, Layer{}).Local; got.Hash == "" {
		t.Fatalf("status = %+v, want an ordinary file to be approvable", got)
	}
}

func TestResolveSkipsAProjectFileThatIsADevice(t *testing.T) {
	f := newLocalTrustFixture(t, "")
	repo := filepath.Join(f.cwd, ".evener", "launch.toml")
	if err := os.Remove(f.paths.ProjectFile); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{repo, f.paths.ProjectFile} {
		if err := os.Symlink(os.DevNull, path); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.resolve(t, Layer{}); got.Local.Hash != "" || got.Repo.Hash != "" {
		t.Fatalf("local %+v, repo %+v: want the devices refused", got.Local, got.Repo)
	}
}

func TestLoadProjectLayerLeavesOutUnapprovedContent(t *testing.T) {
	f := newLocalTrustFixture(t, `model = "checkout/model"`)
	writeFile(t, f.paths.LegacyProject, `model = "my/model"`)
	for _, want := range []string{"my/model", "checkout/model"} {
		layer, _, err := LoadProjectLayer(f.paths)
		if err != nil || layer.Model != want {
			t.Fatalf("model = %q, err = %v, want %q", layer.Model, err, want)
		}
		f.approve(t)
	}
}

func TestSaveLocalLayerRefusesToReplaceUnreviewedContent(t *testing.T) {
	f := newLocalTrustFixture(t, checkoutLocal)
	if err := SaveLocalLayer(f.paths, f.cwd, Layer{Model: "my/model"}, time.Now()); !errors.Is(err, ErrUnreviewed) {
		t.Fatalf("save = %v, want ErrUnreviewed", err)
	}
	if got := f.resolve(t, Layer{}); got.Local.Trust != TrustUntrusted || got.Local.Preview != checkoutLocal {
		t.Fatalf("status = %+v, want the file untouched and unapproved", got.Local)
	}
}
