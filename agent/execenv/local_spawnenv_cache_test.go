package execenv

import (
	"os"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
)

// cacheTestEnv is an unsandboxed environment whose scratch and world-usable
// temp container are confined to the test's own temp dirs, so a test can
// derive and re-derive child environments without reading or littering the
// machine's real temp.
func cacheTestEnv(t *testing.T) *LocalExecutionEnvironment {
	t.Helper()
	env := NewLocalExecutionEnvironment(t.TempDir())
	env.sandboxTmpBase = t.TempDir()
	worldTempForTest(t)
	t.Cleanup(env.Cleanup)
	return env
}

// TestCommandEnvironment_ReusesDerivedBase pins the cache: after the first
// spawn derives this environment's base child environment, later spawns reuse
// it and pay only for the per-call parts — the inherited-environment snapshot,
// one output slice, and the caller's extra map. Rebuilding the filtered base
// (a secret-name scan of every inherited variable) allocates far more.
//
// Not parallel: AllocsPerRun pins GOMAXPROCS to 1.
func TestCommandEnvironment_ReusesDerivedBase(t *testing.T) {
	env := cacheTestEnv(t)
	extra := map[string]string{"EVENER_CALLER": "1"}
	_ = env.commandEnvironment(extra) // first derivation fills the cache

	const maxAllocs = 4
	if allocs := testing.AllocsPerRun(20, func() { _ = env.commandEnvironment(extra) }); allocs > maxAllocs {
		t.Fatalf("commandEnvironment allocates %.1f times per call once the base is cached, want <=%d: the filtered base is being rebuilt", allocs, maxAllocs)
	}
}

// TestCommandEnvironment_CacheInvalidatesOnEnvPolicyChange: EnvPolicy is an
// input to the filtered base, so changing it must reach the next spawn. A
// cache that ignored the policy would keep handing the child the variables the
// new policy excludes.
func TestCommandEnvironment_CacheInvalidatesOnEnvPolicyChange(t *testing.T) {
	t.Setenv("EVENER_CACHE_POLICY_MARKER", "present")
	env := cacheTestEnv(t)
	if got := envToMap(env.commandEnvironment(nil)); got["EVENER_CACHE_POLICY_MARKER"] != "present" {
		t.Fatalf("first command environment lacks the inherited marker: %v", got)
	}

	env.EnvPolicy = EnvPolicyNone
	got := envToMap(env.commandEnvironment(nil))
	if _, ok := got["EVENER_CACHE_POLICY_MARKER"]; ok {
		t.Fatalf("EnvPolicyNone still inherited EVENER_CACHE_POLICY_MARKER: the cached base ignored the policy change")
	}
	if _, ok := got["HOME"]; ok {
		t.Fatalf("EnvPolicyNone still inherited HOME: the cached base ignored the policy change")
	}
}

// TestCommandEnvironment_CacheInvalidatesOnLoginPATHChange: LoginPATH is an
// input to the derived base, so setting it (or clearing it) must reach the
// next spawn, and the override must still appear exactly once.
func TestCommandEnvironment_CacheInvalidatesOnLoginPATHChange(t *testing.T) {
	t.Setenv("PATH", "/inherited/bin")
	env := cacheTestEnv(t)
	if got := envToMap(env.commandEnvironment(nil))["PATH"]; got != "/inherited/bin" {
		t.Fatalf("PATH = %q, want the inherited value before any LoginPATH override", got)
	}

	env.LoginPATH = "/login/bin:/usr/bin"
	overridden := env.commandEnvironment(nil)
	if got := envToMap(overridden)["PATH"]; got != env.LoginPATH {
		t.Fatalf("PATH = %q, want the new LoginPATH %q: the cached base ignored the PATH change", got, env.LoginPATH)
	}
	if n := countKey(overridden, "PATH"); n != 1 {
		t.Fatalf("PATH appears %d times, want the override to replace the inherited value", n)
	}

	env.LoginPATH = ""
	if got := envToMap(env.commandEnvironment(nil))["PATH"]; got != "/inherited/bin" {
		t.Fatalf("PATH = %q after clearing LoginPATH, want the inherited value back", got)
	}
}

// TestCommandEnvironment_CacheInvalidatesOnSandboxChange: the TMPDIR export
// depends on whether this env's file tools are confined, so adding a
// file-tool-confining policy without a kernel wrapper must move TMPDIR from
// the world-usable container to the session scratch on the next spawn.
func TestCommandEnvironment_CacheInvalidatesOnSandboxChange(t *testing.T) {
	requireContainerPlatform(t)
	env := cacheTestEnv(t)
	first := envToMap(env.commandEnvironment(nil))
	scratch := first["EVENER_SCRATCH_DIR"]
	container := first["TMPDIR"]
	if scratch == "" || container == "" || container == scratch {
		t.Fatalf("unconfined env exported scratch=%q tmpdir=%q, want distinct scratch and container", scratch, container)
	}

	// A write-blocked off policy has no kernel wrapper but still confines the
	// file tools, which is the shape whose TMPDIR is the session scratch.
	env.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeReadOnly}
	second := envToMap(env.commandEnvironment(nil))
	if got := second["TMPDIR"]; got != second["EVENER_SCRATCH_DIR"] {
		t.Fatalf("TMPDIR = %q after the file tools became confined, want the session scratch %q: the cached base ignored the sandbox change", got, second["EVENER_SCRATCH_DIR"])
	}
}

// TestCommandEnvironment_CacheSeesScratchReplacement: a scratch this env
// stops owning (DisposeUnsandboxedScratch removes it) must not come back from
// the cache; the next spawn mints a fresh one and exports that.
func TestCommandEnvironment_CacheSeesScratchReplacement(t *testing.T) {
	env := cacheTestEnv(t)
	first := envToMap(env.commandEnvironment(nil))["EVENER_SCRATCH_DIR"]
	if first == "" {
		t.Fatal("unsandboxed command environment exported no EVENER_SCRATCH_DIR")
	}
	env.DisposeUnsandboxedScratch()
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Fatalf("disposed scratch %q still exists: %v", first, err)
	}

	second := envToMap(env.commandEnvironment(nil))["EVENER_SCRATCH_DIR"]
	if second == "" || second == first {
		t.Fatalf("EVENER_SCRATCH_DIR = %q after the scratch was disposed (was %q), want a freshly minted directory", second, first)
	}
	if _, err := os.Stat(second); err != nil {
		t.Fatalf("freshly exported scratch %q does not exist: %v", second, err)
	}
}

// TestCommandEnvironment_CacheSeesAdoptedScratch: a scratch moved onto this
// env (AdoptSessionScratch) must be exported by the next spawn even though a
// base was derived earlier. The env here starts with provisioning failed, so
// its cached base has no EVENER_SCRATCH_DIR to return.
func TestCommandEnvironment_CacheSeesAdoptedScratch(t *testing.T) {
	source := cacheTestEnv(t)
	source.inheritedEnv = cacheTestInherited
	want := envToMap(source.commandEnvironment(nil))["EVENER_SCRATCH_DIR"]
	if want == "" {
		t.Fatal("source env exported no EVENER_SCRATCH_DIR")
	}

	target := cacheTestEnv(t)
	target.inheritedEnv = cacheTestInherited
	target.scratchMu.Lock()
	target.unsandboxedScratchFailed = true
	target.scratchMu.Unlock()
	if got := envToMap(target.commandEnvironment(nil))["EVENER_SCRATCH_DIR"]; got != "" {
		t.Fatalf("target exported scratch %q although its provisioning had failed", got)
	}

	target.scratchMu.Lock()
	target.unsandboxedScratchFailed = false
	target.scratchMu.Unlock()
	target.AdoptSessionScratch(source)

	if got := envToMap(target.commandEnvironment(nil))["EVENER_SCRATCH_DIR"]; got != want {
		t.Fatalf("EVENER_SCRATCH_DIR = %q after adopting %q, want the adopted scratch: the cached base ignored the move", got, want)
	}
}

// TestCommandEnvironment_CacheSeesProcessEnvChange: the process environment is
// itself an input, so a variable added after the base was derived must reach
// the next spawn. This is what lets the cache be invisible in behavior rather
// than a snapshot the environment can never escape.
func TestCommandEnvironment_CacheSeesProcessEnvChange(t *testing.T) {
	env := cacheTestEnv(t)
	if _, ok := envToMap(env.commandEnvironment(nil))["EVENER_CACHE_LATE_MARKER"]; ok {
		t.Fatal("EVENER_CACHE_LATE_MARKER was inherited before it was set")
	}

	t.Setenv("EVENER_CACHE_LATE_MARKER", "late")
	if got := envToMap(env.commandEnvironment(nil))["EVENER_CACHE_LATE_MARKER"]; got != "late" {
		t.Fatalf("EVENER_CACHE_LATE_MARKER = %q after being set, want the new value from the next spawn", got)
	}
}

// TestCommandEnvironment_CacheSeesInheritedSourceChange: the test seam that
// stands in for the process environment is an input too, so a source whose
// answer changes between spawns must invalidate the base.
func TestCommandEnvironment_CacheSeesInheritedSourceChange(t *testing.T) {
	inherited := []string{"PATH=/usr/bin", "EVENER_CACHE_SOURCE=first"}
	env := NewLocalExecutionEnvironment(t.TempDir())
	env.sandboxTmpBase = t.TempDir()
	worldTempForTest(t)
	env.inheritedEnv = func() []string { return inherited }
	t.Cleanup(env.Cleanup)

	if got := envToMap(env.commandEnvironment(nil))["EVENER_CACHE_SOURCE"]; got != "first" {
		t.Fatalf("EVENER_CACHE_SOURCE = %q, want first", got)
	}
	inherited = []string{"PATH=/usr/bin", "EVENER_CACHE_SOURCE=second"}
	if got := envToMap(env.commandEnvironment(nil))["EVENER_CACHE_SOURCE"]; got != "second" {
		t.Fatalf("EVENER_CACHE_SOURCE = %q after the source changed, want second: the cached base ignored the new source", got)
	}
}

// cacheTestInherited is a fixed inherited environment, so a test that reads
// EVENER_SCRATCH_DIR observes only what this env exports rather than the
// ambient session scratch the test process itself carries.
func cacheTestInherited() []string { return []string{"PATH=/usr/bin:/bin"} }

// TestCommandEnvironment_CallerExtraLayersOverCachedBase: the caller's extra
// map stays per-call. It overrides the cached base (login PATH, scratch vars,
// inherited vars), filters a secret-named key under the default policy, and
// leaves the cache untouched for the next spawn.
func TestCommandEnvironment_CallerExtraLayersOverCachedBase(t *testing.T) {
	t.Setenv("PATH", "/inherited/bin")
	env := cacheTestEnv(t)
	_ = env.commandEnvironment(nil) // fill the cache

	gotEnv := env.commandEnvironment(map[string]string{
		"PATH":                 "/explicit/bin",
		"EVENER_SCRATCH_DIR":   "/explicit/scratch",
		"EVENER_CALLER_ONLY":   "1",
		"EVENER_CALLER_SECRET": "secret",
	})
	got := envToMap(gotEnv)
	if got["PATH"] != "/explicit/bin" {
		t.Fatalf("PATH = %q, want the caller's override", got["PATH"])
	}
	paths := 0
	for _, kv := range gotEnv {
		if strings.HasPrefix(kv, "PATH=") {
			paths++
		}
	}
	if paths != 1 {
		t.Fatalf("child environment carries %d PATH entries, want one: an override must replace the base entry, not shadow it", paths)
	}
	if got["EVENER_SCRATCH_DIR"] != "/explicit/scratch" {
		t.Fatalf("EVENER_SCRATCH_DIR = %q, want the caller's override", got["EVENER_SCRATCH_DIR"])
	}
	if got["EVENER_CALLER_ONLY"] != "1" {
		t.Fatalf("EVENER_CALLER_ONLY = %q, want the caller's value", got["EVENER_CALLER_ONLY"])
	}
	if _, ok := got["EVENER_CALLER_SECRET"]; ok {
		t.Fatal("default policy passed a secret-named caller variable through")
	}

	again := envToMap(env.commandEnvironment(nil))
	if again["PATH"] != "/inherited/bin" {
		t.Fatalf("PATH = %q after a caller override, want the cached base unchanged", again["PATH"])
	}
	if _, ok := again["EVENER_CALLER_ONLY"]; ok {
		t.Fatal("a caller-only variable leaked into the cached base")
	}

	// CoreOnly restricts inherited entries to the core set but has always
	// passed explicitly supplied entries through, secret-named or not: the
	// caller named the variable, so the policy does not second-guess it.
	env.EnvPolicy = EnvPolicyCoreOnly
	t.Setenv("EVENER_INHERITED_ONLY", "1")
	core := envToMap(env.commandEnvironment(map[string]string{
		"EXTRA_SECRET": "explicit-is-allowed",
	}))
	if core["EXTRA_SECRET"] != "explicit-is-allowed" {
		t.Fatalf("EnvPolicyCoreOnly dropped an explicitly supplied secret-named variable: %q", core["EXTRA_SECRET"])
	}
	if _, ok := core["EVENER_INHERITED_ONLY"]; ok {
		t.Fatal("EnvPolicyCoreOnly passed a non-core inherited variable through")
	}
}
