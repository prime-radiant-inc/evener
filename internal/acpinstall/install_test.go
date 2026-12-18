package acpinstall

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestCloseOutputPreservesWriteOrCloseFailure(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "artifact"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	closeOutput(f, &err)
	if !errors.Is(err, os.ErrClosed) {
		t.Fatalf("close error = %v", err)
	}
	err = syscall.ENOSPC
	closeOutput(f, &err)
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("write error = %v", err)
	}
}

func TestWrappedMissingExecutableIsRechecked(t *testing.T) {
	_, err := snapshot(t.TempDir(), []artifact{{name: "absent"}})
	if err == nil {
		t.Fatal("snapshot accepted missing executable")
	}
	if observedDamage("", "", fmt.Errorf("inspect: %w", err)).unchanged() {
		t.Fatal("missing executable damage was cached")
	}
}

func TestKnownNestedDamageStaysCheapWhileBytesHold(t *testing.T) {
	dst := t.TempDir()
	bin := filepath.Join(dst, "bin")
	if err := os.MkdirAll(filepath.Join(bin, "node_modules"), 0700); err != nil {
		t.Fatal(err)
	}
	adapter := artifact{name: "adapter", sha256: "component-pin"}
	if err := os.WriteFile(filepath.Join(bin, "adapter"), []byte("adapter"), 0700); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(bin, "node_modules", "lib.js")
	sum := func(data string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(data))) }
	if err := os.WriteFile(nested, []byte("one"), 0700); err != nil {
		t.Fatal(err)
	}
	receipt, err := json.Marshal(map[string]string{"@adapter": adapter.sha256, "adapter": sum("adapter"), "node_modules/lib.js": sum("one")})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "receipt.json"), receipt, 0600); err != nil {
		t.Fatal(err)
	}
	arts := []artifact{adapter}
	if ok, err := inspect(dst, arts); !ok || err != nil {
		t.Fatalf("healthy fixture: %v %v", ok, err)
	}

	// Overwritten in place: the recorded name survives with different bytes.
	if err := os.WriteFile(nested, []byte("two"), 0700); err != nil {
		t.Fatal(err)
	}
	_, changed := inspect(dst, arts)
	held := observedDamage("", "", changed)
	// Past the one-second window that once shared concurrent rechecks: known
	// damage must stay blocked by its own cheap guard, not pay another full
	// byte walk on every registry read.
	time.Sleep(1100 * time.Millisecond)
	if !held.unchanged() {
		t.Fatal("changed-file damage lost its guard after the sharing window")
	}
	// The guard watches the bytes: once the file changes again, the full
	// recheck is what decides.
	if err := os.WriteFile(nested, []byte("three"), 0700); err != nil {
		t.Fatal(err)
	}
	if held.unchanged() {
		t.Fatal("changed-file guard held after the damaged bytes changed")
	}

	// Deleted: the recorded name is gone entirely, and the same discipline
	// holds — absence itself is the guard.
	if err := os.Remove(nested); err != nil {
		t.Fatal(err)
	}
	_, absent := inspect(dst, arts)
	missing := observedDamage("", "", absent)
	time.Sleep(1100 * time.Millisecond)
	if !missing.unchanged() {
		t.Fatal("deleted-file damage lost its guard after the sharing window")
	}
	if err := os.WriteFile(nested, []byte("three"), 0700); err != nil {
		t.Fatal(err)
	}
	if missing.unchanged() {
		t.Fatal("deleted-file guard held after the recorded name returned")
	}
}

const piEntryPoint = "node_modules/pi-acp/dist/index.js"

// seedManagedPi writes the managed-Pi shape the launch-admission tests use:
// the three recipe executables and a receipt covering them plus the recorded
// entrypoint the vendor reads at startup.
func seedManagedPi(t *testing.T) (root, entry string) {
	t.Helper()
	root = t.TempDir()
	bin := filepath.Join(root, "harnesses", "pi", "bin")
	entry = filepath.Join(bin, piEntryPoint)
	if err := os.MkdirAll(filepath.Dir(entry), 0700); err != nil {
		t.Fatal(err)
	}
	sum := func(data string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(data))) }
	receipt := map[string]string{"@pi-acp": "pin"}
	for _, name := range []string{"pi-acp", piEntryPoint} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(name), 0700); err != nil {
			t.Fatal(err)
		}
		receipt[name] = sum(name)
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "harnesses", "pi", "receipt.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	return root, entry
}

func TestLaunchBlockedRequiresRecordedFilesBeforeFirstScan(t *testing.T) {
	root, entry := seedManagedPi(t)
	if LaunchBlocked(root, "pi") {
		t.Fatal("healthy managed Pi blocked before any scan")
	}
	// The executables survive but the recorded entrypoint is gone: a first
	// launch that arrives before Settings has scanned the installation must
	// not be admitted, or the vendor dies mid-start and the keyed draft stays
	// blocked after the file is restored.
	if err := os.Remove(entry); err != nil {
		t.Fatal(err)
	}
	if !LaunchBlocked(root, "pi") {
		t.Fatal("first launch admitted without the recorded entrypoint")
	}
	if err := os.WriteFile(entry, []byte(piEntryPoint), 0700); err != nil {
		t.Fatal(err)
	}
	if LaunchBlocked(root, "pi") {
		t.Fatal("blocked after repair")
	}
}

// TestLaunchBlockedRefusesUnreadableRecordedFile pins the other half of the
// admission contract: a permissions change that leaves size and mtime intact
// must still refuse a first launch before the process starts — the vendor
// reads the entrypoint as the same account and dies mid-start otherwise, and
// the keyed draft stays blocked until the permissions are restored.
func TestLaunchBlockedRefusesUnreadableRecordedFile(t *testing.T) {
	root, entry := seedManagedPi(t)
	// POSIX read enforcement probe, the testperm convention: root and
	// CAP_DAC_OVERRIDE holders read through mode 000, so the admission gate
	// is only asserted where the read is actually refused.
	probe := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(probe, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(probe, 0000); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(probe)
	if err == nil {
		_ = f.Close()
		t.Skip("POSIX read enforcement unavailable (root or CAP_DAC_OVERRIDE)")
	}
	if err := os.Chmod(entry, 0000); err != nil {
		t.Fatal(err)
	}
	if !LaunchBlocked(root, "pi") {
		t.Fatal("first launch admitted with an unreadable recorded entrypoint")
	}
	if err := os.Chmod(entry, 0700); err != nil {
		t.Fatal(err)
	}
	if LaunchBlocked(root, "pi") {
		t.Fatal("blocked after the entrypoint became readable again")
	}
}

// TestRecordedFilesFingerprintCarriesPermissionIdentity pins the reinspection
// trigger the ambient Settings scan relies on: a permission change on a
// recorded file must alter the signal even though size and mtime are
// unchanged, so the scan re-runs the full inspection instead of skipping it.
func TestRecordedFilesFingerprintCarriesPermissionIdentity(t *testing.T) {
	root, entry := seedManagedPi(t)
	before := RecordedFilesFingerprint(root, "pi")
	if before == "" {
		t.Fatal("healthy installation has no readable recorded shape")
	}
	if err := os.Chmod(entry, 0640); err != nil {
		t.Fatal(err)
	}
	if got := RecordedFilesFingerprint(root, "pi"); got == before {
		t.Fatal("permission change left the inspection signal unchanged")
	}
	if err := os.Chmod(entry, 0700); err != nil {
		t.Fatal(err)
	}
	if got := RecordedFilesFingerprint(root, "pi"); got != before {
		t.Fatal("restored permissions changed the signal")
	}
}

// seedPreUpgradePi writes the managed directory shape the pre-split bundle
// left behind: the current connector plus the pi and node components and Node
// runtime the catalog no longer ships, all recorded in one receipt.
func seedPreUpgradePi(t *testing.T, keepLegacy bool) (root string) {
	t.Helper()
	arts := components("pi")
	if len(arts) == 0 {
		t.Skip("pi connector is unavailable on this platform")
	}
	root = t.TempDir()
	bin := filepath.Join(root, "harnesses", "pi", "bin")
	if err := os.MkdirAll(filepath.Join(bin, "node_modules", "pi-acp", "dist"), 0700); err != nil {
		t.Fatal(err)
	}
	sum := func(data string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(data))) }
	receipt := map[string]string{"@pi-acp": arts[0].sha256, "@pi": "pin", "@node": "pin"}
	files := map[string]string{"pi-acp": piLauncher, piEntryPoint: "entrypoint"}
	if keepLegacy {
		files["pi"], files["node"] = "agent", "runtime"
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(data), 0700); err != nil {
			t.Fatal(err)
		}
		receipt[name] = sum(data)
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "harnesses", "pi", "receipt.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	return root
}

// TestPreUpgradeReceiptComponentsAreLeftovers pins the migration contract: a
// receipt naming components the current catalog no longer ships is inert. The
// recorded pi and node files are never damage, whether the old bundle's files
// are still on disk or already gone, and the recorded shape stays non-empty so
// first-launch admission is not refused.
func TestPreUpgradeReceiptComponentsAreLeftovers(t *testing.T) {
	for _, keepLegacy := range []bool{true, false} {
		t.Run(fmt.Sprintf("legacy-files-present=%t", keepLegacy), func(t *testing.T) {
			root := seedPreUpgradePi(t, keepLegacy)
			if ok, err := Inspect(root, "pi"); !ok || err != nil {
				t.Fatalf("pre-upgrade receipt failed inspection: ok=%v err=%v", ok, err)
			}
			if RecordedFilesFingerprint(root, "pi") == "" {
				t.Fatal("pre-upgrade receipt has no readable recorded shape")
			}
			if LaunchBlocked(root, "pi") {
				t.Fatal("pre-upgrade receipt blocked its first launch")
			}
		})
	}
}

// TestPreUpgradeReceiptKeepsCurrentComponentDamage pins the other half: a
// component the catalog still ships keeps every existing damage rule even
// beside leftovers.
func TestPreUpgradeReceiptKeepsCurrentComponentDamage(t *testing.T) {
	root := seedPreUpgradePi(t, true)
	path := filepath.Join(root, "harnesses", "pi", "bin", "pi-acp")
	if err := os.WriteFile(path, []byte("tampered"), 0700); err != nil {
		t.Fatal(err)
	}
	if ok, err := Inspect(root, "pi"); ok || RepairComponent(err) != "pi-acp" {
		t.Fatalf("changed connector admitted: ok=%v err=%v", ok, err)
	}
}

func TestLeftoverReportsPreUpgradeBundleAndNativeDirectories(t *testing.T) {
	t.Run("pre-upgrade receipt", func(t *testing.T) {
		if root := seedPreUpgradePi(t, true); !Leftover(root, "pi") {
			t.Fatal("pre-upgrade components were not reported as leftovers")
		}
	})
	t.Run("current catalog", func(t *testing.T) {
		root, _ := seedManagedPi(t)
		if Leftover(root, "pi") {
			t.Fatal("current receipt was reported as a leftover")
		}
	})
	t.Run("native harness directory", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "harnesses", "opencode", "bin"), 0700); err != nil {
			t.Fatal(err)
		}
		if !Leftover(root, "opencode") {
			t.Fatal("native harness directory was not reported as a leftover")
		}
	})
	t.Run("absent directory", func(t *testing.T) {
		if Leftover(t.TempDir(), "pi") {
			t.Fatal("absent managed directory was reported as a leftover")
		}
	})
}

// TestLaunchBlockedIgnoresNativeHarness pins that a leftover managed directory
// for a harness with no connector is inert rather than a blocked launch.
func TestLaunchBlockedIgnoresNativeHarness(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "harnesses", "opencode", "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if LaunchBlocked(root, "opencode") {
		t.Fatal("native harness directory blocked a launch")
	}
}

func TestConnectorReportsTheCatalogAdapter(t *testing.T) {
	for id, want := range map[string]struct{ name, version string }{
		"pi":     {"pi-acp", "0.0.35"},
		"claude": {"claude-agent-acp", "0.113.0"},
		"codex":  {"codex-acp", "2.12.1"},
	} {
		name, version, ok := Connector(id)
		if !ok || name != want.name || version != want.version {
			t.Fatalf("Connector(%q) = %q %q %v, want %q %q", id, name, version, ok, want.name, want.version)
		}
	}
	if _, _, ok := Connector("opencode"); ok {
		t.Fatal("native harness reported a connector")
	}
}

func TestInstallPublishesOnlyCompleteVerifiedRecipe(t *testing.T) {
	data := []byte("#!/bin/sh\nexit 0\n")
	for _, format := range []string{"tgz", "zip"} {
		t.Run(format, func(t *testing.T) {
			var b bytes.Buffer
			switch format {
			case "tgz":
				z := gzip.NewWriter(&b)
				w := tar.NewWriter(z)
				if err := w.WriteHeader(&tar.Header{Name: "release/adapter", Size: int64(len(data)), Mode: 0755}); err != nil {
					t.Fatal(err)
				}
				_, _ = w.Write(data)
				_ = w.Close()
				_ = z.Close()
			case "zip":
				z := zip.NewWriter(&b)
				w, err := z.Create("release/adapter")
				if err != nil {
					t.Fatal(err)
				}
				_, _ = w.Write(data)
				_ = z.Close()
			}
			requests := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { requests++; _, _ = w.Write(b.Bytes()) }))
			defer srv.Close()
			root := t.TempDir()
			a := artifact{name: "adapter", version: "1", url: srv.URL, sha256: fmt.Sprintf("%x", sha256.Sum256(b.Bytes())), format: format, member: "release/adapter"}
			second := a
			second.name = "runtime"
			second.sha256 = "invalid"
			dst := filepath.Join(root, "demo")
			if err := install(t.Context(), dst, []artifact{a, second}); err == nil || FailureReason(err) != "verification" {
				t.Fatalf("corrupted companion: %v", err)
			}
			if _, err := os.Lstat(dst); !os.IsNotExist(err) {
				t.Fatal(err)
			}
			second.sha256 = a.sha256
			arts := []artifact{a, second}
			if err := install(t.Context(), dst, arts); err != nil {
				t.Fatal(err)
			}
			if ok, err := inspect(dst, arts); !ok || err != nil {
				t.Fatalf("verified=%v: %v", ok, err)
			}
			p := filepath.Join(dst, "bin", "runtime")
			got, err := os.ReadFile(p)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("content=%q: %v", got, err)
			}
			count := requests
			bin := filepath.Dir(p)
			other := filepath.Join(root, "other")
			if err := os.Rename(bin, other); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(other, bin); err != nil {
				t.Fatal(err)
			}
			if ok, err := inspect(dst, arts); ok || err == nil {
				t.Fatal("accepted redirected installation")
			}
			if err := os.Remove(bin); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(other, bin); err != nil {
				t.Fatal(err)
			}
			if err := install(t.Context(), dst, arts); err != nil || requests != count {
				t.Fatalf("replayed successful install: %v", err)
			}
			if err := os.WriteFile(p, []byte("manually modified"), 0755); err != nil {
				t.Fatal(err)
			}
			if ok, err := inspect(dst, arts); ok || RepairComponent(err) != second.name {
				t.Fatal("accepted changed runtime")
			}
			if err := install(t.Context(), dst, arts); err == nil || requests != count {
				t.Fatal("reinstalled over changed runtime")
			}
		})
	}
}

func TestDownloadFailureReasons(t *testing.T) {
	for _, tc := range []struct {
		status    int
		truncated bool
	}{{503, false}, {200, true}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if tc.truncated {
				w.Header().Set("Content-Length", "1000")
			}
			w.WriteHeader(tc.status)
		}))
		err := install(t.Context(), filepath.Join(t.TempDir(), "demo"), []artifact{{name: "adapter", url: srv.URL + "/private", sha256: "pin"}})
		srv.Close()
		if err == nil || FailureReason(err) != "download" {
			t.Fatalf("status %d: %v", tc.status, err)
		}
	}
	for _, tc := range []struct {
		cause error
		want  string
	}{{syscall.ENOSPC, "disk_full"}, {syscall.EACCES, "other"}} {
		err := fmt.Errorf("extract adapter: %w", &os.PathError{Op: "write", Path: "/private", Err: tc.cause})
		if got := FailureReason(err); got != tc.want {
			t.Errorf("wrapped %v: %s", tc.cause, got)
		}
	}
}

func TestInstallLeavesUnmanagedDirectoryAlone(t *testing.T) {
	root := t.TempDir()
	dst := filepath.Join(root, "demo")
	if err := os.Mkdir(dst, 0700); err != nil {
		t.Fatal(err)
	}
	if err := install(t.Context(), dst, []artifact{{name: "adapter", url: "invalid"}}); err == nil || FailureReason(err) != "other" {
		t.Fatalf("unmanaged directory: %v", err)
	}
	names, err := os.ReadDir(dst)
	if err != nil || len(names) != 0 {
		t.Fatal(names, err)
	}
}

// oldPiLauncher is the pre-split launcher: it execs the Node runtime the old
// bundle shipped beside the adapter.
const oldPiLauncher = "#!/bin/sh\nexec \"${0%/*}/node\" \"${0%/*}/node_modules/pi-acp/dist/index.js\" \"$@\"\n"

// seedPiBundle writes one managed Pi directory with the given launcher and
// extra recorded files, under a receipt that pins the connector plus the
// removed pi and node components the old bundle shipped.
func seedPiBundle(t *testing.T, launcher string, extra map[string]string) (root string) {
	t.Helper()
	arts := components("pi")
	if len(arts) == 0 {
		t.Skip("pi connector is unavailable on this platform")
	}
	root = t.TempDir()
	bin := filepath.Join(root, "harnesses", "pi", "bin")
	sum := func(data string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(data))) }
	receipt := map[string]string{"@pi-acp": arts[0].sha256, "@pi": "pin", "@node": "pin"}
	files := map[string]string{"pi-acp": launcher, piEntryPoint: "entrypoint"}
	for name, data := range extra {
		files[name] = data
	}
	for name, data := range files {
		path := filepath.Join(bin, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0700); err != nil {
			t.Fatal(err)
		}
		receipt[name] = sum(data)
	}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "harnesses", "pi", "receipt.json"), encoded, 0600); err != nil {
		t.Fatal(err)
	}
	return root
}

// TestPreUpgradePiLauncherIsDamage pins the launcher repair: the old bundle's
// receipt matches its own private-node launcher, so only a comparison against
// the current launcher shape catches it and routes the row to repair.
func TestPreUpgradePiLauncherIsDamage(t *testing.T) {
	root := seedPiBundle(t, oldPiLauncher, nil)
	if ok, err := Inspect(root, "pi"); ok || RepairComponent(err) != "pi-acp" {
		t.Fatalf("pre-upgrade launcher: ok=%v err=%v", ok, err)
	}
	// The launcher the installer writes today is admitted.
	current := seedPiBundle(t, piLauncher, nil)
	if ok, err := Inspect(current, "pi"); !ok || err != nil {
		t.Fatalf("current launcher: ok=%v err=%v", ok, err)
	}
}

// TestPreUpgradePiTarballTreeFilesAreLeftovers pins the migration classification:
// the old pi tarball unpacked its own package tree at the managed bin root, and
// none of those files belongs to a component the catalog still ships. Deleting
// or rewriting one is inert, so it never blocks the connector.
func TestPreUpgradePiTarballTreeFilesAreLeftovers(t *testing.T) {
	root := seedPiBundle(t, piLauncher, map[string]string{
		"package.json":           "{}",
		"photon_rs_bg.wasm":      "wasm",
		"README.md":              "readme",
		"CHANGELOG.md":           "changes",
		"assets/logo.png":        "png",
		"docs/guide.md":          "guide",
		"examples/demo.sh":       "#!/bin/sh\n",
		"export-html/index.html": "<html></html>",
		"theme/dark.json":        "{}",
		"node_modules/@mariozechner/packages/package.json": "{}",
	})
	if !Leftover(root, "pi") {
		t.Fatal("pre-split tree was not reported as a leftover")
	}
	before := RecordedFilesFingerprint(root, "pi")
	if before == "" {
		t.Fatal("pre-split tree has no readable recorded shape")
	}
	if ok, err := Inspect(root, "pi"); !ok || err != nil {
		t.Fatalf("current connector with a pre-split tree: ok=%v err=%v", ok, err)
	}
	bin := filepath.Join(root, "harnesses", "pi", "bin")
	for _, name := range []string{"package.json", "assets/logo.png", "node_modules/@mariozechner/packages/package.json"} {
		if err := os.Remove(filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "README.md"), []byte("rewritten and longer"), 0700); err != nil {
		t.Fatal(err)
	}
	if got := RecordedFilesFingerprint(root, "pi"); got != before {
		t.Fatal("a leftover changed the recorded shape")
	}
	if ok, err := Inspect(root, "pi"); !ok || err != nil {
		t.Fatalf("a leftover was treated as damage: ok=%v err=%v", ok, err)
	}
}

// TestPreUpgradeCodexAgentFileIsALeftover is the same contract for the old
// @openai/codex package: its recorded files are inert beside the current
// connector, and only files the current catalog ships keep a damage rule.
func TestPreUpgradeCodexAgentFileIsALeftover(t *testing.T) {
	arts := components("codex")
	if len(arts) == 0 {
		t.Skip("codex connector is unavailable on this platform")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "harnesses", "codex", "bin")
	sum := func(data string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(data))) }
	files := map[string]string{
		"codex-acp": "connector",
		"node_modules/@openai/codex/package.json": "{}",
	}
	receipt := map[string]string{"@codex-acp": arts[0].sha256, "@@openai/codex": "pin"}
	for name, data := range files {
		path := filepath.Join(bin, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0700); err != nil {
			t.Fatal(err)
		}
		receipt[name] = sum(data)
	}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "harnesses", "codex", "receipt.json"), encoded, 0600); err != nil {
		t.Fatal(err)
	}
	before := RecordedFilesFingerprint(root, "codex")
	if before == "" {
		t.Fatal("old codex package has no readable recorded shape")
	}
	if err := os.Remove(filepath.Join(bin, "node_modules/@openai/codex/package.json")); err != nil {
		t.Fatal(err)
	}
	if got := RecordedFilesFingerprint(root, "codex"); got != before {
		t.Fatal("the old agent package changed the recorded shape")
	}
	if ok, err := Inspect(root, "codex"); !ok || err != nil {
		t.Fatalf("the old agent package was treated as damage: ok=%v err=%v", ok, err)
	}
}

func TestRemoveDeletesOnlyThePublicationItNames(t *testing.T) {
	stateDir := t.TempDir()
	stage := func(id string) string {
		bin := filepath.Join(stateDir, "harnesses", id, "bin")
		if err := os.MkdirAll(bin, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "codex-acp"), []byte("connector"), 0700); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(stateDir, "harnesses", id)
	}
	published, sibling := stage("codex"), stage("sibling")
	if err := Remove(stateDir, "codex"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(published); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("publication survived removal: %v", err)
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Fatalf("removal touched a sibling publication: %v", err)
	}
	if err := Remove(stateDir, "codex"); err != nil {
		t.Fatalf("repeated removal: %v", err)
	}
	// Removal is filesystem work, not a catalog lookup: an id with no managed
	// directory is an idempotent no-op even for a native harness.
	if err := Remove(stateDir, "not-a-recipe"); err != nil {
		t.Fatalf("removing an absent directory: %v", err)
	}
}

// A symlinked harnesses directory would let a relative publication name
// address a tree outside the state root.
func TestRemoveRefusesASymlinkedHarnessesDirectory(t *testing.T) {
	stateDir, elsewhere := t.TempDir(), t.TempDir()
	published := filepath.Join(elsewhere, "codex", "bin")
	if err := os.MkdirAll(published, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(published, "codex-acp"), []byte("connector"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(stateDir, "harnesses")); err != nil {
		t.Fatal(err)
	}
	if err := Remove(stateDir, "codex"); err == nil {
		t.Fatal("removed through a symlinked harnesses directory")
	}
	if _, err := os.Stat(filepath.Join(elsewhere, "codex")); err != nil {
		t.Fatalf("removal reached outside the state root: %v", err)
	}
}
