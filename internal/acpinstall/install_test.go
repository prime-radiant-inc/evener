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
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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

const managedPiBody = "pi-acp release executable"

// seedManagedPi writes a current managed Pi publication: the release
// executable and the receipt covering it.
func seedManagedPi(t *testing.T) (root, executable string) {
	t.Helper()
	arts := components("pi")
	if len(arts) == 0 {
		t.Skip("pi connector is unavailable on this platform")
	}
	root = t.TempDir()
	bin := filepath.Join(root, "harnesses", "pi", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	executable = filepath.Join(bin, "pi-acp")
	if err := os.WriteFile(executable, []byte(managedPiBody), 0700); err != nil {
		t.Fatal(err)
	}
	receipt := map[string]string{
		"@pi-acp": arts[0].sha256,
		"pi-acp":  fmt.Sprintf("%x", sha256.Sum256([]byte(managedPiBody))),
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "harnesses", "pi", "receipt.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	return root, executable
}

func TestLaunchBlockedRequiresRecordedFilesBeforeFirstScan(t *testing.T) {
	root, executable := seedManagedPi(t)
	if LaunchBlocked(root, "pi") {
		t.Fatal("healthy managed Pi blocked before any scan")
	}
	// The recorded executable is gone: a first launch that arrives before
	// Settings has scanned the installation must not be admitted.
	if err := os.Remove(executable); err != nil {
		t.Fatal(err)
	}
	if !LaunchBlocked(root, "pi") {
		t.Fatal("first launch admitted without the recorded executable")
	}
	if err := os.WriteFile(executable, []byte(managedPiBody), 0700); err != nil {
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
	root, executable := seedManagedPi(t)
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
	if err := os.Chmod(executable, 0000); err != nil {
		t.Fatal(err)
	}
	if !LaunchBlocked(root, "pi") {
		t.Fatal("first launch admitted with an unreadable recorded executable")
	}
	if err := os.Chmod(executable, 0700); err != nil {
		t.Fatal(err)
	}
	if LaunchBlocked(root, "pi") {
		t.Fatal("blocked after the executable became readable again")
	}
}

// TestRecordedFilesFingerprintCarriesPermissionIdentity pins the reinspection
// trigger the ambient Settings scan relies on: a permission change on a
// recorded file must alter the signal even though size and mtime are
// unchanged, so the scan re-runs the full inspection instead of skipping it.
func TestRecordedFilesFingerprintCarriesPermissionIdentity(t *testing.T) {
	root, executable := seedManagedPi(t)
	before := RecordedFilesFingerprint(root, "pi")
	if before == "" {
		t.Fatal("healthy installation has no readable recorded shape")
	}
	if err := os.Chmod(executable, 0640); err != nil {
		t.Fatal(err)
	}
	if got := RecordedFilesFingerprint(root, "pi"); got == before {
		t.Fatal("permission change left the inspection signal unchanged")
	}
	if err := os.Chmod(executable, 0700); err != nil {
		t.Fatal(err)
	}
	if got := RecordedFilesFingerprint(root, "pi"); got != before {
		t.Fatal("restored permissions changed the signal")
	}
}

func TestCurrentPiReceiptPassesInspectionAndLaunch(t *testing.T) {
	root, _ := seedManagedPi(t)
	if ok, err := Inspect(root, "pi"); !ok || err != nil {
		t.Fatalf("current receipt failed inspection: ok=%v err=%v", ok, err)
	}
	if LaunchBlocked(root, "pi") {
		t.Fatal("current receipt blocked its launch")
	}
	if Leftover(root, "pi") {
		t.Fatal("current receipt reported as a leftover")
	}
}

// TestOldPiReceiptsRequireReplacement pins the replacement contract: receipts
// written for the retired npm-lock adapter, or for the pre-split private-Node
// bundle, cannot be launched or upgraded in place. The cheap pre-launch check
// and full inspection both refuse them with a repairable pi-acp component.
func TestOldPiReceiptsRequireReplacement(t *testing.T) {
	for name, seed := range map[string]func(*testing.T) string{
		"npm-lock adapter": func(t *testing.T) string {
			return seedOldPiNpmLock(t)
		},
		"npm-lock adapter with dependency files removed": func(t *testing.T) string {
			root := seedOldPiNpmLock(t)
			if err := os.RemoveAll(filepath.Join(root, "harnesses", "pi", "bin", "node_modules", "cross-spawn")); err != nil {
				t.Fatal(err)
			}
			return root
		},
		"private-node bundle": func(t *testing.T) string {
			return seedPiBundle(t, oldPiLauncher, map[string]string{"pi": "agent", "node": "runtime"})
		},
		"removed components with current launcher": func(t *testing.T) string {
			return seedPiBundle(t, oldPiNpmLauncher, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := seed(t)
			if !LaunchBlocked(root, "pi") {
				t.Fatal("old receipt admitted before first inspection")
			}
			ok, err := Inspect(root, "pi")
			if ok || RepairComponent(err) != "pi-acp" || FailureReason(err) != "verification" {
				t.Fatalf("old receipt inspected as ok=%v err=%v", ok, err)
			}
			if !LaunchBlocked(root, "pi") {
				t.Fatal("old receipt admitted after inspection")
			}
		})
	}
}

func TestManagedPiComponentDamageRequiresRepair(t *testing.T) {
	root, executable := seedManagedPi(t)
	if ok, err := Inspect(root, "pi"); !ok || err != nil {
		t.Fatalf("healthy managed Pi failed inspection: ok=%v err=%v", ok, err)
	}
	if err := os.WriteFile(executable, []byte("tampered"), 0700); err != nil {
		t.Fatal(err)
	}
	if ok, err := Inspect(root, "pi"); ok || RepairComponent(err) != "pi-acp" {
		t.Fatalf("changed connector admitted: ok=%v err=%v", ok, err)
	}
}

func TestOperatorPiWithoutReceiptStaysLaunchable(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "harnesses", "pi", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "pi-acp"), []byte("operator pi-acp"), 0700); err != nil {
		t.Fatal(err)
	}
	if LaunchBlocked(root, "pi") {
		t.Fatal("operator-provided Pi without a receipt was blocked")
	}
}

func TestPiReplacementRequiresExplicitRemoveThenInstall(t *testing.T) {
	arts := components("pi")
	if len(arts) != 1 || arts[0].name != "pi-acp" || arts[0].member != "pi-acp" || arts[0].format != "zip" {
		t.Fatalf("pi recipe = %+v, want one pi-acp ZIP executable", arts)
	}
	data := []byte("#!/bin/sh\nexit 0\n")
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	w, err := z.Create("pi-acp")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write(data)
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	archive := b.Bytes()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive) }))
	defer srv.Close()
	arts = slices.Clone(arts)
	arts[0].url = srv.URL
	arts[0].sha256 = fmt.Sprintf("%x", sha256.Sum256(archive))
	root := seedOldPiNpmLock(t)
	dst := filepath.Join(root, "harnesses", "pi")
	if err := Install(t.Context(), root, "pi"); err == nil || RepairComponent(err) != "pi-acp" {
		t.Fatalf("in-place install over retired receipt = %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dst, "bin", "node_modules", "cross-spawn", "index.js")); err != nil || string(got) != "dependency" {
		t.Fatalf("refused install changed the retired publication: %q, %v", got, err)
	}
	if err := install(t.Context(), dst, arts); err == nil || RepairComponent(err) != "pi-acp" {
		t.Fatalf("in-place recipe install over retired receipt = %v", err)
	}
	if err := Remove(root, "pi"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Remove left the publication behind: %v", err)
	}
	if err := install(t.Context(), dst, arts); err != nil {
		t.Fatal(err)
	}
	if ok, err := inspect(dst, arts); !ok || err != nil {
		t.Fatalf("replacement verified=%v: %v", ok, err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "bin", "pi-acp"))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("installed executable = %q, %v", got, err)
	}
	sums, err := readReceipt(dst)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"@pi-acp": arts[0].sha256,
		"pi-acp":  fmt.Sprintf("%x", sha256.Sum256(data)),
	}
	if !maps.Equal(sums, want) {
		t.Fatalf("replacement receipt = %v, want %v", sums, want)
	}
}

func TestLeftoverReportsPreUpgradeBundleAndNativeDirectories(t *testing.T) {
	t.Run("pre-upgrade receipt", func(t *testing.T) {
		if root := seedPiBundle(t, oldPiLauncher, map[string]string{"pi": "agent", "node": "runtime"}); !Leftover(root, "pi") {
			t.Fatal("pre-upgrade components were not reported as leftovers")
		}
	})
	t.Run("old npm-lock receipt", func(t *testing.T) {
		if root := seedOldPiNpmLock(t); !Leftover(root, "pi") {
			t.Fatal("old npm-lock components were not reported as leftovers")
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
		"pi":     {"pi-acp", "0.1.23"},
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

// oldPiNpmLauncher is the retired npm-lock recipe's launcher: it runs the
// adapter on the operator's Node from PATH.
const oldPiNpmLauncher = "#!/bin/sh\nexec node \"${0%/*}/node_modules/pi-acp/dist/index.js\" \"$@\"\n"

const oldPiNpmSHA = "c80baacb62975ab906a92063246eddfcfaa15d7b6bf7fe235a1ec40c8f3f709e"

const oldPiEntryPoint = "node_modules/pi-acp/dist/index.js"

// seedOldPiNpmLock writes a managed Pi directory backed by the retired
// npm-lock recipe: its npm adapter pin, dependency pins, launcher, and
// extracted node_modules tree.
func seedOldPiNpmLock(t *testing.T) (root string) {
	t.Helper()
	root = t.TempDir()
	bin := filepath.Join(root, "harnesses", "pi", "bin")
	sum := func(data string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(data))) }
	files := map[string]string{
		"pi-acp":                            oldPiNpmLauncher,
		"node_modules/pi-acp/dist/index.js": "adapter",
		"node_modules/cross-spawn/index.js": "dependency",
	}
	receipt := map[string]string{
		"@pi-acp":                   oldPiNpmSHA,
		"@@agentclientprotocol/sdk": "dependency-pin",
		"@cross-spawn":              "dependency-pin",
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

// seedPiBundle writes one managed Pi directory from the retired private-Node
// bundle: its launcher and adapter entrypoint plus extra recorded files, under
// a receipt that pins the connector plus the removed pi and node components
// the bundle shipped.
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
	files := map[string]string{"pi-acp": launcher, oldPiEntryPoint: "entrypoint"}
	maps.Copy(files, extra)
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

// TestPreUpgradePiTarballTreeIsALeftoverThatStillRequiresReplacement pins the
// migration classification: the old pi tarball unpacked its own package tree
// at the managed bin root, and none of those files belongs to a component the
// catalog still ships. Deleting or rewriting one is inert in the recorded
// shape, but the retired receipt still backs an older Pi publication and must
// be replaced explicitly.
func TestPreUpgradePiTarballTreeIsALeftoverThatStillRequiresReplacement(t *testing.T) {
	root := seedPiBundle(t, oldPiLauncher, map[string]string{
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
	if ok, err := Inspect(root, "pi"); ok || RepairComponent(err) != "pi-acp" {
		t.Fatalf("retired receipt inspected as ok=%v err=%v", ok, err)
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
	if err := os.Remove(filepath.Join(bin, "node_modules", "@openai", "codex", "package.json")); err != nil {
		t.Fatal(err)
	}
	if got := RecordedFilesFingerprint(root, "codex"); got != before {
		t.Fatal("the old agent package changed the recorded shape")
	}
	if ok, err := Inspect(root, "codex"); !ok || err != nil {
		t.Fatalf("the old agent package was treated as damage: ok=%v err=%v", ok, err)
	}
	if err := os.WriteFile(filepath.Join(bin, "codex-acp"), []byte("tampered"), 0700); err != nil {
		t.Fatal(err)
	}
	if ok, err := Inspect(root, "codex"); ok || RepairComponent(err) != "codex-acp" {
		t.Fatalf("changed codex connector beside a leftover: ok=%v err=%v", ok, err)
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
