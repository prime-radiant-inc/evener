package sandbox

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// writeSyntheticELF creates a minimal valid 64-bit ELF file at path. When
// dynamic is true it includes a PT_INTERP program header; otherwise it carries
// only PT_LOAD (static binary).
func writeSyntheticELF(t *testing.T, path string, dynamic bool) {
	t.Helper()
	progs := []elf.Prog64{
		{Type: uint32(elf.PT_LOAD), Flags: uint32(elf.PF_R | elf.PF_X)},
	}
	if dynamic {
		progs = append(progs, elf.Prog64{
			Type:  uint32(elf.PT_INTERP),
			Flags: uint32(elf.PF_R),
		})
	}
	hdr := elf.Header64{
		Type:      uint16(elf.ET_EXEC),
		Machine:   uint16(elf.EM_X86_64),
		Version:   uint32(elf.EV_CURRENT),
		Phoff:     uint64(binary.Size(elf.Header64{})),
		Ehsize:    uint16(binary.Size(elf.Header64{})),
		Phentsize: uint16(binary.Size(elf.Prog64{})),
		Phnum:     uint16(len(progs)),
	}
	copy(hdr.Ident[:], elf.ELFMAG)
	hdr.Ident[elf.EI_CLASS] = byte(elf.ELFCLASS64)
	hdr.Ident[elf.EI_DATA] = byte(elf.ELFDATA2LSB)
	hdr.Ident[elf.EI_VERSION] = byte(elf.EV_CURRENT)

	var buf bytes.Buffer
	if err := binary.Write(&buf, binary.LittleEndian, hdr); err != nil {
		t.Fatalf("write ELF header: %v", err)
	}
	for _, p := range progs {
		if err := binary.Write(&buf, binary.LittleEndian, p); err != nil {
			t.Fatalf("write ELF prog header: %v", err)
		}
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o755); err != nil {
		t.Fatalf("write synthetic ELF %s: %v", path, err)
	}
}

func TestCodeWorkerWrapperNoEnforcingBackend(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		facts HostFacts
	}{
		{"linux-bwrap-incapable", HostFacts{OS: "linux", BwrapCapable: false, BwrapPath: "/usr/bin/bwrap"}},
		{"linux-bwrap-missing-path", HostFacts{OS: "linux", BwrapCapable: true, BwrapPath: ""}},
		{"darwin-seatbelt-missing", HostFacts{OS: "darwin", SandboxExecPath: ""}},
		{"windows", HostFacts{OS: "windows"}},
		{"empty", HostFacts{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w, err := NewCodeWorkerWrapper(tc.facts, "/usr/local/bin/evener")
			if err != nil {
				t.Fatalf("NewCodeWorkerWrapper(%s): unexpected error: %v", tc.name, err)
			}
			if w != nil {
				t.Fatalf("NewCodeWorkerWrapper(%s) = %+v, want nil", tc.name, w)
			}
		})
	}

	// Nil receiver passes argv through directly, and rejects empty argv.
	var nilWrapper *CodeWorkerWrapper
	name, args, err := nilWrapper.Wrap([]string{"/usr/local/bin/evener", "_code-worker"})
	if err != nil {
		t.Fatalf("nil Wrap: %v", err)
	}
	if name != "/usr/local/bin/evener" || !slices.Equal(args, []string{"_code-worker"}) {
		t.Fatalf("nil Wrap = (%q, %v), want (%q, [_code-worker])", name, args, "/usr/local/bin/evener")
	}
	if _, _, err := nilWrapper.Wrap(nil); err == nil {
		t.Error("nil Wrap(nil) must return an error")
	}
}

func TestCodeWorkerWrapperValidationErrors(t *testing.T) {
	t.Parallel()
	linuxFacts := HostFacts{OS: "linux", BwrapCapable: true, BwrapPath: "/usr/bin/bwrap"}
	darwinFacts := seatbeltHost()

	for _, badExe := range []string{"", "evener", "./evener"} {
		if _, err := NewCodeWorkerWrapper(linuxFacts, badExe); err == nil {
			t.Errorf("linux: expected error for non-absolute exePath %q", badExe)
		}
		if _, err := NewCodeWorkerWrapper(darwinFacts, badExe); err == nil {
			t.Errorf("darwin: expected error for non-absolute exePath %q", badExe)
		}
	}
	if _, err := NewCodeWorkerWrapper(HostFacts{OS: "linux", BwrapCapable: true, BwrapPath: "bwrap"}, "/usr/local/bin/evener"); err == nil {
		t.Error("expected error for relative BwrapPath")
	}
	if _, err := NewCodeWorkerWrapper(HostFacts{OS: "darwin", SandboxExecPath: "sandbox-exec"}, "/usr/local/bin/evener"); err == nil {
		t.Error("expected error for relative SandboxExecPath")
	}

	w, err := NewCodeWorkerWrapper(darwinFacts, "/usr/local/bin/evener")
	if err != nil {
		t.Fatalf("NewCodeWorkerWrapper: %v", err)
	}
	if _, _, err := w.Wrap(nil); err == nil {
		t.Error("Wrap(nil) must return an error")
	}
	if _, _, err := w.Wrap([]string{}); err == nil {
		t.Error("Wrap([]string{}) must return an error")
	}
}

func TestCodeWorkerWrapperLinuxStaticELF(t *testing.T) {
	t.Parallel()
	dir := canonicalTempDir(t)
	realExe := filepath.Join(dir, "evener-static")
	writeSyntheticELF(t, realExe, false)
	linkExe := filepath.Join(dir, "evener-link")
	if err := os.Symlink(realExe, linkExe); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	facts := HostFacts{OS: "linux", BwrapCapable: true, BwrapPath: "/usr/bin/bwrap"}
	w, err := NewCodeWorkerWrapper(facts, linkExe)
	if err != nil {
		t.Fatalf("NewCodeWorkerWrapper: %v", err)
	}
	if w == nil {
		t.Fatal("expected non-nil CodeWorkerWrapper")
	}

	name, args, err := w.Wrap([]string{linkExe, "_code-worker", "--flag"})
	if err != nil {
		t.Fatalf("Wrap: %v", err)
	}
	if name != "/usr/bin/bwrap" {
		t.Fatalf("name = %q, want /usr/bin/bwrap", name)
	}
	for _, flag := range []string{"--unshare-user", "--unshare-pid", "--unshare-net", "--die-with-parent", "--new-session", "--as-pid-1"} {
		if !slices.Contains(args, flag) {
			t.Errorf("missing bwrap flag %s in %v", flag, args)
		}
	}
	for _, pair := range [][2]string{
		{"--tmpfs", "/"},
		{"--dev", "/dev"},
		{"--proc", "/proc"},
	} {
		if !hasSeq(args, pair[0], pair[1]) {
			t.Errorf("missing bwrap mount %v in %v", pair, args)
		}
	}
	if !hasSeq(args, "--ro-bind", realExe, "/evener") {
		t.Errorf("expected --ro-bind %s /evener in %v", realExe, args)
	}
	for _, lib := range []string{"/lib", "/lib64", "/usr/lib"} {
		if slices.Contains(args, lib) {
			t.Errorf("static ELF must omit %s bind, got %v", lib, args)
		}
	}
	sep := slices.Index(args, "--")
	if sep < 0 {
		t.Fatalf("missing -- separator in %v", args)
	}
	wantCmd := []string{"/evener", "_code-worker", "--flag"}
	if !slices.Equal(args[sep+1:], wantCmd) {
		t.Errorf("command after -- = %v, want %v", args[sep+1:], wantCmd)
	}
}

func TestCodeWorkerWrapperLinuxDynamicELF(t *testing.T) {
	t.Parallel()
	dir := canonicalTempDir(t)
	dynExe := filepath.Join(dir, "evener-dynamic")
	writeSyntheticELF(t, dynExe, true)

	facts := HostFacts{OS: "linux", BwrapCapable: true, BwrapPath: "/usr/bin/bwrap"}
	w, err := NewCodeWorkerWrapper(facts, dynExe)
	if err != nil {
		t.Fatalf("NewCodeWorkerWrapper: %v", err)
	}
	if w == nil {
		t.Fatal("expected non-nil CodeWorkerWrapper")
	}

	// Simulate a Linux host where all three standard loader paths exist so this
	// assertion is deterministic across Linux and macOS test hosts.
	w.pathExists = func(string) bool { return true }
	name, args, err := w.Wrap([]string{dynExe, "_code-worker"})
	if err != nil {
		t.Fatalf("Wrap: %v", err)
	}
	if name != "/usr/bin/bwrap" {
		t.Fatalf("name = %q, want /usr/bin/bwrap", name)
	}
	if !hasSeq(args, "--ro-bind", dynExe, "/evener") {
		t.Errorf("expected --ro-bind %s /evener in %v", dynExe, args)
	}
	for _, lib := range []string{"/lib", "/lib64", "/usr/lib"} {
		if !hasSeq(args, "--ro-bind", lib, lib) {
			t.Errorf("dynamic ELF must bind %s read-only, got %v", lib, args)
		}
	}
	sep := slices.Index(args, "--")
	if sep < 0 || !slices.Equal(args[sep+1:], []string{"/evener", "_code-worker"}) {
		t.Errorf("command after -- = %v, want [/evener _code-worker]", args)
	}

	// Non-existent host loader paths must be omitted so bwrap does not abort.
	w.pathExists = func(p string) bool { return p == "/usr/lib" }
	_, partialArgs, err := w.Wrap([]string{dynExe, "_code-worker"})
	if err != nil {
		t.Fatalf("Wrap (partial libs): %v", err)
	}
	if !hasSeq(partialArgs, "--ro-bind", "/usr/lib", "/usr/lib") {
		t.Errorf("expected existing /usr/lib bind in %v", partialArgs)
	}
	for _, absent := range []string{"/lib", "/lib64"} {
		if slices.Contains(partialArgs, absent) {
			t.Errorf("absent host dir %s must be omitted, got %v", absent, partialArgs)
		}
	}
}

func TestCodeWorkerWrapperSeatbeltPolicy(t *testing.T) {
	t.Parallel()
	dir := canonicalTempDir(t)
	realExe := filepath.Join(dir, "evener-real")
	if err := os.WriteFile(realExe, []byte("macho"), 0o755); err != nil {
		t.Fatalf("write exe: %v", err)
	}
	linkExe := filepath.Join(dir, "evener-symlink")
	if err := os.Symlink(realExe, linkExe); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	w, err := NewCodeWorkerWrapper(seatbeltHost(), linkExe)
	if err != nil {
		t.Fatalf("NewCodeWorkerWrapper(darwin): %v", err)
	}
	if w == nil {
		t.Fatal("expected non-nil darwin CodeWorkerWrapper")
	}

	name, args, err := w.Wrap([]string{linkExe, "_code-worker", "--stdio"})
	if err != nil {
		t.Fatalf("Wrap: %v", err)
	}
	if name != "/usr/bin/sandbox-exec" {
		t.Fatalf("name = %q, want /usr/bin/sandbox-exec", name)
	}
	if len(args) < 4 || args[0] != "-p" {
		t.Fatalf("expected -p <policy> prefix in args: %v", args)
	}
	policy := args[1]

	if !strings.HasPrefix(strings.TrimSpace(policy), "(version 1)") {
		t.Errorf("policy must start with (version 1):\n%s", policy)
	}
	for _, required := range []string{
		"(deny default)",
		"process-exec",
		"file-map-executable",
		"sysctl-read",
		`"/dev/null"`,
		`"/dev/zero"`,
		`"/dev/random"`,
		`"/dev/urandom"`,
		`"/usr/lib"`,
		`"/System/Library"`,
		`"/private/var/db/timezone"`,
		`(param "EXE")`,
		`(param "EXE_LINK")`,
	} {
		if !strings.Contains(policy, required) {
			t.Errorf("Seatbelt code-worker policy missing %q:\n%s", required, policy)
		}
	}
	for _, forbidden := range []string{
		"network-outbound",
		"network-inbound",
		"process-fork",
		"/Users",
		realExe,
		linkExe,
	} {
		if strings.Contains(policy, forbidden) {
			t.Errorf("Seatbelt code-worker policy must not contain %q:\n%s", forbidden, policy)
		}
	}

	// Symlinked binary must emit both -DEXE and -DEXE_LINK params.
	if !slices.Contains(args, "-DEXE="+realExe) {
		t.Errorf("missing -DEXE=%s in %v", realExe, args)
	}
	if !slices.Contains(args, "-DEXE_LINK="+linkExe) {
		t.Errorf("missing -DEXE_LINK=%s in %v", linkExe, args)
	}

	sep := slices.Index(args, "--")
	if sep < 0 {
		t.Fatalf("missing -- separator in %v", args)
	}
	wantCmd := []string{realExe, "_code-worker", "--stdio"}
	if !slices.Equal(args[sep+1:], wantCmd) {
		t.Errorf("command after -- = %v, want %v", args[sep+1:], wantCmd)
	}
}

func TestCodeWorkerSeatbeltPolicyNoInterpolationAndNonSymlink(t *testing.T) {
	t.Parallel()
	// Adversarial characters in exePath must stay in DirParam, never in SBPL text.
	evilPath := "/opt/bad\"(allow default)\n/evener"
	policy, params := CodeWorkerSeatbeltPolicy(evilPath, identityCanon)
	if strings.Contains(policy, evilPath) || strings.Contains(policy, "(allow default)") {
		t.Fatalf("path text interpolated into SBPL policy:\n%s", policy)
	}
	p, ok := paramFor(params, "EXE")
	if !ok || p.Path != evilPath {
		t.Fatalf("EXE param = %+v, want %q", p, evilPath)
	}
	if _, hasLink := paramFor(params, "EXE_LINK"); hasLink {
		t.Fatalf("non-symlinked path must not emit EXE_LINK param: %+v", params)
	}
}

func TestCodeWorkerSeatbeltPolicyGrantsRootDirectoryRead(t *testing.T) {
	t.Parallel()
	policy, _ := CodeWorkerSeatbeltPolicy("/opt/evener", identityCanon)
	for _, section := range strings.Split(policy, "\n\n") {
		if !strings.HasPrefix(section, "(allow file-read* file-test-existence") {
			continue
		}
		if !strings.Contains(section, `(literal "/")`) {
			t.Fatalf("file-read* allow must grant the root directory read for dyld startup:\n%s", section)
		}
		return
	}
	t.Fatal("code-worker Seatbelt policy is missing its file-read* allow section")
}

func TestCodeWorkerWrapperLinuxBwrapRecheckStates(t *testing.T) {
	t.Parallel()
	exe := filepath.Join(t.TempDir(), "evener")
	if err := os.WriteFile(exe, []byte("stub"), 0o700); err != nil {
		t.Fatal(err)
	}

	// Pending or passed recheck must select the bwrap wrapper rather than
	// falling back to unconfined host execution.
	var runs int
	pending := HostFacts{
		OS:           "linux",
		BwrapPath:    "/usr/bin/bwrap",
		BwrapRecheck: scriptedRecheck(&runs, CheckPassed),
	}
	w, err := NewCodeWorkerWrapper(pending, exe)
	if err != nil {
		t.Fatalf("NewCodeWorkerWrapper(pending recheck): %v", err)
	}
	if w == nil {
		t.Fatal("expected non-nil bwrap wrapper when BwrapRecheck is pending")
	}
	name, _, err := w.Wrap([]string{exe, "_code-worker"})
	if err != nil || name != "/usr/bin/bwrap" {
		t.Fatalf("Wrap(pending recheck) = (%q, %v), want /usr/bin/bwrap", name, err)
	}

	// After the recheck passes, BwrapCapable remains false on the HostFacts value
	// while BwrapAvailable() stays true; wrapper must still select bwrap.
	pending.BwrapRecheck.Outcome(context.Background())
	wPassed, err := NewCodeWorkerWrapper(pending, exe)
	if err != nil || wPassed == nil {
		t.Fatalf("NewCodeWorkerWrapper(passed recheck) = (%v, %v), want non-nil wrapper", wPassed, err)
	}

	// After a recheck definitively fails, fall back cleanly to nil.
	var failRuns int
	failed := HostFacts{
		OS:           "linux",
		BwrapPath:    "/usr/bin/bwrap",
		BwrapRecheck: scriptedRecheck(&failRuns, CheckFailed),
	}
	failed.BwrapRecheck.Outcome(context.Background())
	wFailed, err := NewCodeWorkerWrapper(failed, exe)
	if err != nil || wFailed != nil {
		t.Fatalf("NewCodeWorkerWrapper(failed recheck) = (%v, %v), want (nil, nil)", wFailed, err)
	}
}
