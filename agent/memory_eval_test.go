package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/naming"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/auth/openai"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/responses"
	"primeradiant.com/evener/llm/providers/tokenauth"
	"primeradiant.com/evener/llm/registry"
)

type memoryEvalRoundTripFunc func(*http.Request) (*http.Response, error)

func (f memoryEvalRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMemoryEvalToolchainCapture(t *testing.T) {
	t.Parallel()
	if errMemoryEvalToolchain != nil {
		t.Fatal(errMemoryEvalToolchain)
	}
	cmd := exec.Command(filepath.Join(memoryEvalToolchainRoot, "bin", "go"), "version")
	cmd.Env = []string{"GOENV=off", "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off", "GOWORK=off"}
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "go version "+runtime.Version()+" "+runtime.GOOS+"/"+runtime.GOARCH {
		t.Fatalf("captured Go version = %q, error = %v", out, err)
	}
}

// A trimmed test binary launched directly carries no compiled-in GOROOT, so the
// fallback runs PATH Go to select the compiling version. `go test` hides that on
// a developer machine: it exports GOROOT and prepends the compiling toolchain's
// bin directory to PATH, neither of which a directly launched shard binary gets.
// Drop that prepended entry so the fallback runs the same PATH Go the lane does.
// On a machine whose remaining PATH Go is older than the pinned toolchain the
// selection must still resolve the exact toolchain offline, from the module
// cache; before the fix GOPROXY=off made the older PATH Go fail to fetch it.
func TestMemoryEvalToolchainNoCompiledRoot(t *testing.T) {
	// The fallback can only serve what the module cache holds. Without the
	// toolchain's download records an older ambient Go has nothing to
	// materialize offline, so a failure here would be this machine's
	// installation shape (a natively installed pin), not the resolution code's.
	if !memoryEvalToolchainDownloadPresent(memoryEvalGoModCache()) {
		t.Skip("module cache holds no toolchain download records to serve")
	}
	// Serial: t.Setenv swaps PATH for the whole process.
	original := os.Getenv("PATH")
	toolchainBin := ""
	if goroot := os.Getenv("GOROOT"); goroot != "" {
		toolchainBin = filepath.Join(goroot, "bin")
	}
	// Drop the one toolchain bin entry `go test` prepends, not every occurrence:
	// on a machine whose ambient PATH already carries the compiling toolchain the
	// entry appears twice, and a directly launched binary still finds it.
	lane := filepath.SplitList(original)
	if toolchainBin != "" {
		for i, dir := range lane {
			if dir == toolchainBin {
				lane = append(lane[:i:i], lane[i+1:]...)
				break
			}
		}
	}
	t.Setenv("PATH", strings.Join(lane, string(filepath.ListSeparator)))
	if _, err := exec.LookPath("go"); err != nil {
		// No PATH Go left to run; keep the full PATH rather than fail on this.
		t.Setenv("PATH", original)
	}
	if !memoryEvalPathGoSupportsToolchainSelection() {
		t.Setenv("PATH", original)
		t.Skip("PATH Go predates toolchain selection (GOTOOLCHAIN, Go 1.21); it could not materialize the pin even with a complete cache")
	}
	root, err := memoryEvalResolveToolchain("")
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(root) {
		t.Fatalf("resolved Go root %q is not absolute", root)
	}
	cmd := exec.Command(filepath.Join(root, "bin", "go"), "version")
	cmd.Env = []string{"GOENV=off", "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off", "GOWORK=off"}
	out, err := cmd.CombinedOutput()
	if want := "go version " + runtime.Version() + " " + runtime.GOOS + "/" + runtime.GOARCH; err != nil || strings.TrimSpace(string(out)) != want {
		t.Fatalf("resolved Go version = %q, error = %v, want %q", out, err, want)
	}
}

// The fallback's child environment is the whole offline contract: which
// toolchain to select, which proxy to fetch it from, and that nothing consults
// the network or a checksum database. Pinned here deterministically, because the
// end-to-end fallback tests can only exercise an older PATH Go where a host has
// one — CI installs the pin natively, so there GOTOOLCHAIN=<pin> is a no-op and
// the proxy is never consulted.
func TestMemoryEvalToolchainEnvCarriesTheOfflineContract(t *testing.T) {
	t.Setenv("GOMODCACHE", filepath.Join(t.TempDir(), "modcache"))
	commaCache := string(filepath.Separator) + filepath.Join("mod,cache", "cache", "download")
	env := memoryEvalToolchainEnv(runtime.Version(), memoryEvalFileProxy(commaCache))
	got := make(map[string]string, len(env))
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("environment entry %q is not KEY=VALUE", entry)
		}
		got[key] = value
	}
	want := map[string]string{
		"GOENV":       "off",
		"GOTOOLCHAIN": runtime.Version(),
		"GOSUMDB":     "off",
		"GOWORK":      "off",
		"GOMODCACHE":  os.Getenv("GOMODCACHE"),
	}
	if got["PATH"] == "" {
		t.Fatal("environment drops the inherited PATH")
	}
	for key, value := range want {
		if got[key] != value {
			t.Fatalf("environment %s = %q, want %q", key, got[key], value)
		}
	}
	proxy := got["GOPROXY"]
	if proxy == "" {
		t.Fatal("environment carries no GOPROXY")
	}
	if strings.ContainsAny(proxy, "|") || strings.Count(proxy, ",") != 0 {
		t.Fatalf("GOPROXY %q carries a separator that splits it into several proxies", proxy)
	}
	if !strings.HasSuffix(proxy, "/mod%2Ccache/cache/download") {
		t.Fatalf("GOPROXY %q does not name the comma-bearing cache path with the comma escaped", proxy)
	}
}

// The fallback tests below exercise an older PATH Go materializing the pinned
// toolchain offline. That scenario needs a host that has such a Go: CI installs
// the pin natively, so there GOTOOLCHAIN=<pin> is a no-op and the proxy is never
// consulted. The contract they would exercise is therefore also pinned
// deterministically by TestMemoryEvalToolchainEnvCarriesTheOfflineContract and
// TestMemoryEvalFileProxyEscapesGoproxySeparators.

// GOPROXY splits its list on "," and "|", so a cache path holding one of those
// must be escaped in the file proxy URL. url.URL leaves a comma unescaped (an
// RFC 3986 sub-delim), which turned one proxy into two — the second not a URL —
// and the child Go failed with "invalid proxy URL missing scheme" before it
// could be served the cached toolchain.
func TestMemoryEvalFileProxyEscapesGoproxySeparators(t *testing.T) {
	t.Parallel()
	dir := string(filepath.Separator) + filepath.Join("mod,cache|with separators", "cache", "download")
	proxy := memoryEvalFileProxy(dir)
	if strings.ContainsAny(proxy, ",|") {
		t.Fatalf("file proxy %q still carries a GOPROXY separator", proxy)
	}
	if n := len(strings.FieldsFunc(proxy, func(r rune) bool { return r == ',' || r == '|' })); n < 1 {
		t.Fatalf("file proxy %q splits into no GOPROXY entry at all", proxy)
	}
	parsed, err := url.Parse(proxy)
	if err != nil {
		t.Fatalf("parse file proxy %q: %v", proxy, err)
	}
	if parsed.Scheme != "file" || parsed.Path != dir {
		t.Fatalf("file proxy %q resolved to scheme %q path %q, want file %q", proxy, parsed.Scheme, parsed.Path, dir)
	}
}

// A lone metadata file does not make a toolchain servable: an interrupted
// download leaves .info behind without the zip, and enabling the fallback tests
// on that cache state fails the default suite for a reason that has nothing to
// do with the code. The predicate must accept only an extracted installation or
// a download record with both its zip and its ziphash.
func TestMemoryEvalToolchainDownloadPresentRequiresAUsableToolchain(t *testing.T) {
	t.Parallel()
	name := "v0.0.1-" + runtime.Version() + "." + runtime.GOOS + "-" + runtime.GOARCH
	shapes := []struct {
		name  string
		files []string
		want  bool
	}{
		{name: "empty cache", want: false},
		{name: "metadata only", files: []string{"cache/download/golang.org/toolchain/@v/" + name + ".info"}, want: false},
		{name: "zip without ziphash", files: []string{"cache/download/golang.org/toolchain/@v/" + name + ".zip"}, want: false},
		{name: "complete download", files: []string{"cache/download/golang.org/toolchain/@v/" + name + ".zip", "cache/download/golang.org/toolchain/@v/" + name + ".ziphash"}, want: true},
		{name: "extracted installation", files: []string{"golang.org/toolchain@" + name + "/bin/go"}, want: true},
		{name: "interrupted extraction, no archive", files: []string{"golang.org/toolchain@" + name + "/VERSION"}, want: false},
		{name: "interrupted extraction with a complete download", files: []string{"golang.org/toolchain@" + name + "/VERSION", "cache/download/golang.org/toolchain/@v/" + name + ".zip", "cache/download/golang.org/toolchain/@v/" + name + ".ziphash"}, want: true},
	}
	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			cache := t.TempDir()
			for _, rel := range shape.files {
				path := filepath.Join(cache, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatalf("prepare %s: %v", rel, err)
				}
				if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
					t.Fatalf("write %s: %v", rel, err)
				}
			}
			if got := memoryEvalToolchainDownloadPresent(cache); got != shape.want {
				t.Fatalf("memoryEvalToolchainDownloadPresent(%s) = %v, want %v", shape.name, got, shape.want)
			}
		})
	}
}

// The fallback names the module cache as a file proxy, so a cache root whose own
// path contains a GOPROXY separator must still resolve the compiling toolchain.
// The cache is reached through a symlink from a comma-bearing root, which is the
// shape a machine with a comma in its GOPATH or GOMODCACHE uses; the child Go
// finds the pin already extracted there, so the test downloads records through
// the proxy rather than unpacking a toolchain of its own. On a host whose PATH Go
// is already the pin the switch needs no download and this test proves only that
// the comma path does not break resolution; the unit test above is what pins the
// escaping in CI.
func TestMemoryEvalFallbackResolvesThroughACommaCachePath(t *testing.T) {
	realCache := memoryEvalGoModCache()
	if !memoryEvalToolchainDownloadPresent(realCache) {
		t.Skip("module cache holds no toolchain download records to serve")
	}
	// Serial: t.Setenv swaps PATH for the whole process.
	original := os.Getenv("PATH")
	toolchainBin := ""
	if goroot := os.Getenv("GOROOT"); goroot != "" {
		toolchainBin = filepath.Join(goroot, "bin")
	}
	// Drop every PATH entry that carries the pin itself — the compiled GOROOT's
	// bin and the module-cache toolchain's bin — so the child Go is the machine's
	// own. On the host this issue is about that Go is older than the pin, which is
	// what makes the fallback consult the file proxy at all.
	lane := make([]string, 0, len(filepath.SplitList(original)))
	for _, dir := range filepath.SplitList(original) {
		if dir != toolchainBin && !strings.Contains(dir, "golang.org/toolchain@") {
			lane = append(lane, dir)
		}
	}
	t.Setenv("PATH", strings.Join(lane, string(filepath.ListSeparator)))
	if _, err := exec.LookPath("go"); err != nil {
		t.Setenv("PATH", original)
	}
	if !memoryEvalPathGoSupportsToolchainSelection() {
		t.Setenv("PATH", original)
		t.Skip("PATH Go predates toolchain selection (GOTOOLCHAIN, Go 1.21); it could not materialize the pin even with a complete cache")
	}
	// Report which Go the fallback will actually run: `go version` alone
	// auto-switches to the pin, so ask with GOTOOLCHAIN=local to see the binary.
	probe := exec.Command("go", "version")
	probe.Env = append(os.Environ(), "GOENV=off", "GOTOOLCHAIN=local")
	if out, err := probe.Output(); err == nil && strings.Contains(string(out), runtime.Version()) {
		t.Logf("PATH Go is already the pin (%s); the file proxy was built but no download was needed", strings.TrimSpace(string(out)))
	}

	cacheRoot := t.TempDir()
	commaCache := filepath.Join(cacheRoot, "mod,cache")
	if err := os.Symlink(realCache, commaCache); err != nil {
		t.Fatalf("link the module cache under a comma path: %v", err)
	}
	t.Setenv("GOMODCACHE", commaCache)

	root, err := memoryEvalResolveToolchain("")
	if err != nil {
		t.Fatalf("fallback resolution through a comma cache path: %v", err)
	}
	if !filepath.IsAbs(root) {
		t.Fatalf("resolved Go root %q is not absolute", root)
	}
}

// The fallback serves the module cache as a file proxy, so memoryEvalGoModCache
// must name the cache the PATH Go resolves for this environment, or the proxy
// points where the pinned toolchain is not. Cross-check it against Go's own
// `go env GOMODCACHE` for the shapes a normal environment uses.
func TestMemoryEvalGoModCacheMatchesGoEnv(t *testing.T) {
	// Serial: t.Setenv mutates the process environment.
	goBinary, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go on PATH to report GOMODCACHE")
	}
	root := t.TempDir()
	for _, shape := range []struct {
		name                     string
		gomodcache, gopath, home string
	}{
		{name: "explicit GOMODCACHE wins", gomodcache: filepath.Join(root, "cache"), gopath: filepath.Join(root, "gopath"), home: filepath.Join(root, "home")},
		{name: "GOPATH's first entry", gopath: filepath.Join(root, "one") + string(filepath.ListSeparator) + filepath.Join(root, "two"), home: filepath.Join(root, "home")},
		{name: "empty first GOPATH entry", gopath: string(filepath.ListSeparator) + filepath.Join(root, "gopath"), home: filepath.Join(root, "home")},
		{name: "HOME fallback", home: filepath.Join(root, "home")},
	} {
		t.Run(shape.name, func(t *testing.T) {
			t.Setenv("GOMODCACHE", shape.gomodcache)
			t.Setenv("GOPATH", shape.gopath)
			t.Setenv("HOME", shape.home)
			cmd := exec.Command(goBinary, "env", "GOMODCACHE")
			cmd.Dir = root
			cmd.Env = []string{"GOENV=off", "GOTOOLCHAIN=local", "GOWORK=off", "PATH=" + os.Getenv("PATH"), "HOME=" + shape.home, "GOMODCACHE=" + shape.gomodcache, "GOPATH=" + shape.gopath}
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("go env GOMODCACHE: %v", err)
			}
			if got, want := memoryEvalGoModCache(), strings.TrimSpace(string(out)); got != want {
				t.Fatalf("memoryEvalGoModCache() = %q, go env GOMODCACHE = %q", got, want)
			}
		})
	}
}

// A module cache path may contain URL-reserved characters; the file proxy must
// escape them, or GOPROXY sees a truncated URL and the toolchain cannot resolve.
func TestMemoryEvalFileProxyEscapesReservedCharacters(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "cache#1", "download")
	got := memoryEvalFileProxy(dir)
	parsed, err := url.Parse(got)
	if err != nil {
		t.Fatalf("file proxy URL %q does not parse: %v", got, err)
	}
	if parsed.Scheme != "file" || parsed.Path != dir {
		t.Fatalf("file proxy URL %q = scheme %q path %q, want scheme file and path %q", got, parsed.Scheme, parsed.Path, dir)
	}
}

func TestMemoryEvalVerifierStopsRunner(t *testing.T) {
	// Serial: fixture HOME and Responses client are process-global.
	for _, mode := range []string{"initial-module", "initial-compile", "final-compile"} {
		t.Run(mode, func(t *testing.T) {
			home := memoryEvalIsolateProcess(t)
			// The compiler diagnostic names this identifier, so any copy of it in
			// the retained or published evidence proves redaction did not run.
			b := &memoryEvalAdmission{evidenceRoot: t.TempDir(), sensitive: []string{"missingSymbol"}}
			adapter := &memoryEvalAdapter{}
			c, p := memoryEvalFixtureClient(t, b, adapter)
			stages, calls := 0, 0
			episodes, runErr := memoryEvalRunPairs(t, b, c, p, home, func(_ string, _ bool, _ memoryEvalStage, _ string, workspace string) {
				stages++
				if mode == "initial-module" {
					memoryEvalWrite(t, filepath.Join(workspace, "go.mod"), "module memoryfixture\ngo 99.0.0\n")
				}
				broken := "package main\nfunc normalize(v string) string { return missingSymbol }\n"
				if mode == "initial-compile" {
					memoryEvalWrite(t, filepath.Join(workspace, "main.go"), broken)
				}
				adapter.complete = func(context.Context, llm.Request) (llm.Response, error) {
					calls++
					if mode == "final-compile" && calls == 1 {
						return memoryEvalCall("write_file", map[string]any{"file_path": "main.go", "content": broken}), nil
					}
					return agenttest.FinalResponse("opaque-verifier-stop-707"), nil
				}
			})
			if stages != 1 || runErr == nil || !errors.Is(b.terminalFailure(), runErr) || len(episodes) != 0 {
				t.Fatalf("verifier infrastructure did not stop runner: stages=%d calls=%d %s", stages, calls, memoryEvalSnapshot(b))
			}
			if strings.HasPrefix(mode, "initial-") && (calls != 0 || b.logical != 0 || b.httpAttempts != 0) {
				t.Fatalf("initial verifier allowed dispatch: calls=%d %s", calls, memoryEvalSnapshot(b))
			}
			if mode == "final-compile" && (calls != 2 || b.logical < 2) {
				t.Fatalf("final verifier control never executed candidate write and completion: calls=%d %s", calls, memoryEvalSnapshot(b))
			}
			before := b.logical
			if b.beginStage(8, time.Now().Add(time.Minute)) == nil {
				t.Fatal("verifier failure admitted another stage")
			}
			_, dispatchErr := c.Complete(context.Background(), llm.Request{Provider: "codex-jesse-at-pr", Model: "gpt-6.1-sol", Messages: []llm.Message{llm.User("opaque-refused-dispatch-708")}})
			if !errors.Is(dispatchErr, runErr) || b.logical != before {
				t.Fatalf("verifier terminal error lost before another dispatch: returned=%v cause=%v logical=%d want=%d", dispatchErr, runErr, b.logical, before)
			}
			// The failing stage's identity, reason and Go diagnostic must survive
			// the stop, rather than dying with the stage value that was dropped.
			stop, ok := errors.AsType[*memoryEvalVerifierStopError](runErr)
			if !ok {
				t.Fatalf("verifier stop did not carry its stage: %v", runErr)
			}
			phase := "final"
			if strings.HasPrefix(mode, "initial-") {
				phase = "initial"
			}
			if stop.Phase != phase || stop.Pair != "recall" || stop.Disabled || stop.Stage != "A" || stop.Cause == nil {
				t.Fatalf("stop lost its identity: phase=%q pair=%q disabled=%t stage=%q cause=%v", stop.Phase, stop.Pair, stop.Disabled, stop.Stage, stop.Cause)
			}
			retained := stop.Evidence
			if retained.Name != "A" || retained.Failure == "" || retained.Verifier == "" {
				t.Fatalf("retained evidence lost identity, reason or output: name=%q failure=%q verifier=%q", retained.Name, retained.Failure, retained.Verifier)
			}
			if retained.Counters == "" || retained.Elapsed <= 0 {
				t.Fatalf("retained evidence lost its chronology: counters=%q elapsed=%s", retained.Counters, retained.Elapsed)
			}
			raw, err := os.ReadFile(filepath.Join(b.evidenceRoot, "recall-disabled-false-A.failed.json"))
			if err != nil {
				t.Fatalf("failing stage evidence not published: %v", err)
			}
			var published struct{ Name, Failure, Verifier string }
			if err := json.Unmarshal(raw, &published); err != nil {
				t.Fatalf("published evidence does not decode: %v", err)
			}
			if published.Name != "A" || published.Failure == "" || published.Verifier == "" {
				t.Fatalf("published evidence lost identity, reason or output: name=%q failure=%q verifier=%q", published.Name, published.Failure, published.Verifier)
			}
			if mode != "initial-module" {
				// Both copies of the compiler diagnostic are redacted.
				if strings.Contains(retained.Verifier, "missingSymbol") || strings.Contains(string(raw), "missingSymbol") || !strings.Contains(string(raw), "[redacted]") {
					t.Fatal("retained or published evidence exposed the verifier diagnostic unredacted")
				}
			}
		})
	}
}

func TestMemoryEvalAdmission(t *testing.T) {
	// Serial: actual Responses client seam and fixture HOME are process-global.
	now := time.Now()
	for _, httpOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("independent-http=%t", httpOnly), func(t *testing.T) {
			b := &memoryEvalAdmission{stageCap: 100, deadline: now.Add(time.Minute)}
			var reached int
			base := memoryEvalRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				reached++
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}")), Header: make(http.Header)}, nil
			})
			tr := &memoryEvalTransport{budget: b, base: base, endpoint: "http://fixture.invalid/responses"}
			complete := b.middleware(nil).WrapComplete(func(context.Context, llm.Request) (llm.Response, error) { reached++; return llm.Response{}, nil })
			for i := range 97 {
				var err error
				if httpOnly {
					req, _ := http.NewRequest(http.MethodPost, tr.endpoint, nil)
					var resp *http.Response
					resp, err = tr.RoundTrip(req)
					if resp != nil {
						resp.Body.Close()
					}
				} else {
					_, err = complete(context.Background(), llm.Request{})
				}
				if (i < 96) != (err == nil) {
					t.Errorf("attempt %d err=%v", i+1, err)
				}
			}
			if reached != 96 {
				t.Errorf("external boundary reached %d want 96", reached)
			}
			if httpOnly && (b.httpAttempts != 96 || b.logical != 0) {
				t.Errorf("independent counters=%d/%d", b.logical, b.httpAttempts)
			}
			if !httpOnly && (b.logical != 96 || b.httpAttempts != 0) {
				t.Errorf("independent counters=%d/%d", b.logical, b.httpAttempts)
			}
		})
	}
	t.Run("stage-deadline-reset", func(t *testing.T) {
		b := &memoryEvalAdmission{}
		for _, kind := range []string{"logical", "http", "tool"} {
			b.beginStage(2, now.Add(time.Minute))
			for i := range 3 {
				var err error
				switch kind {
				case "logical":
					err = b.admit(false, now)
				case "http":
					err = b.admit(true, now)
				case "tool":
					err = b.admitToolRound(now)
				}
				if (i < 2) != (err == nil) {
					t.Errorf("%s %d err=%v", kind, i, err)
				}
			}
		}
		b.beginStage(2, now)
		if b.admit(false, now) == nil || b.admit(true, now) == nil || b.admitToolRound(now) == nil {
			t.Error("expired admitted")
		}
		if b.logical != 2 || b.httpAttempts != 2 {
			t.Errorf("globals reset %d/%d", b.logical, b.httpAttempts)
		}
	})
	t.Run("concurrent", func(t *testing.T) {
		b := &memoryEvalAdmission{stageCap: 100, deadline: now.Add(time.Minute)}
		var reached atomic.Int32
		var wg sync.WaitGroup
		for range 194 {
			wg.Go(func() {
				if b.admit(false, now) == nil {
					reached.Add(1)
				}
			})
		}
		wg.Wait()
		if reached.Load() != 96 {
			t.Fatalf("concurrent admissions=%d", reached.Load())
		}
	})
	t.Run("complete-multiple-calls-one-round", func(t *testing.T) {
		b := &memoryEvalAdmission{stageCap: 2, deadline: now.Add(time.Minute)}
		response := agenttest.ToolCallResponse(llm.ToolCallData{ID: "1", Name: "read_file", Arguments: []byte("{}")}, llm.ToolCallData{ID: "2", Name: "read_file", Arguments: []byte("{}")})
		call := b.middleware(nil).WrapComplete(func(context.Context, llm.Request) (llm.Response, error) { return response, nil })
		if _, err := call(context.Background(), llm.Request{}); err != nil {
			t.Fatal(err)
		}
		if b.toolRounds != 1 {
			t.Fatalf("rounds=%d want 1", b.toolRounds)
		}
		// Consume the remaining round without consuming a logical call.
		if err := b.admitToolRound(now); err != nil {
			t.Fatal(err)
		}
		resp, err := call(context.Background(), llm.Request{})
		if err == nil || len(resp.ToolCalls()) != 0 {
			t.Fatal("tool response delivered over cap")
		}
	})
	for _, finishOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream-finish-only=%t", finishOnly), func(t *testing.T) {
			b := &memoryEvalAdmission{stageCap: 2, deadline: now.Add(time.Minute)}
			resp := agenttest.ToolCallResponse(llm.ToolCallData{ID: "1", Name: "read_file", Arguments: []byte("{}")}, llm.ToolCallData{ID: "2", Name: "read_file", Arguments: []byte("{}")})
			var closes atomic.Int32
			call := b.middleware(nil).WrapStream(func(context.Context, llm.Request) (llm.Stream, error) {
				s := llm.NewChanStream(func() { closes.Add(1) })
				if !finishOnly {
					s.Send(llm.StreamEvent{Type: llm.StreamEventToolCallStart, ToolCall: &llm.ToolCallData{ID: "1"}})
					s.Send(llm.StreamEvent{Type: llm.StreamEventToolCallStart, ToolCall: &llm.ToolCallData{ID: "2"}})
				}
				s.Send(llm.StreamEvent{Type: llm.StreamEventFinish, Response: &resp})
				s.CloseSend()
				return s, nil
			})
			s, err := call(context.Background(), llm.Request{})
			if err != nil {
				t.Fatal(err)
			}
			for range s.Events() {
			}
			s.Close()
			if b.toolRounds != 1 {
				t.Fatalf("rounds=%d want 1", b.toolRounds)
			}
			b.admitToolRound(now)
			s, err = call(context.Background(), llm.Request{})
			if err != nil {
				t.Fatal(err)
			}
			errors := 0
			for ev := range s.Events() {
				if ev.ToolCall != nil || (ev.Response != nil && len(ev.Response.ToolCalls()) > 0) {
					t.Error("tool data escaped refusal")
				}
				if ev.Err != nil {
					errors++
				}
			}
			s.Close()
			if errors != 1 || closes.Load() != 2 {
				t.Fatalf("errors/closed=%d/%d", errors, closes.Load())
			}
		})
	}
	t.Run("approved-literal-math", func(t *testing.T) {
		if 2*(8+10)+2*(8+12+10) != 96 || 4*6 != 24 {
			t.Fatal("approved math")
		}
		if fmt.Sprint(memoryRecallStages) != "[{A 8} {B 10}]" || fmt.Sprint(memoryCorrectionStages) != "[{A 8} {B 12} {C 10}]" {
			t.Fatal("stage caps differ from approval")
		}
	})
	t.Run("real-transport-retry", memoryEvalTransportRetry)
	t.Run("root-child-auxiliary-cancel-join", memoryEvalCancellation)
	t.Run("nested-deadlines", func(t *testing.T) {
		run := time.Unix(100, 0)
		arm := run.Add(10 * time.Minute)
		stage := arm.Add(5 * time.Minute)
		if d := memoryEvalDeadline(stage, arm, run); !d.Equal(arm.Add(6 * time.Minute)) {
			t.Fatal("correction arm received nine minutes")
		}
		if d := memoryEvalDeadline(run.Add(23*time.Minute), run.Add(22*time.Minute), run); !d.Equal(run.Add(24 * time.Minute)) {
			t.Fatal("run ceiling widened")
		}
	})

}

func memoryEvalCall(name string, args map[string]any) llm.Response {
	raw, _ := json.Marshal(args)
	return agenttest.ToolCallResponse(llm.ToolCallData{ID: name, Name: name, Arguments: raw})
}
func TestMemoryEvalIsolation(t *testing.T) {
	// Serial: HOME/XDG decoys and environment isolation are process-global.
	home := memoryEvalIsolateProcess(t)
	decoyRoot := t.TempDir()
	authPath := filepath.Join(decoyRoot, "auth", "codex-jesse-at-pr.json")
	verifierPath := filepath.Join(decoyRoot, "verifier", "hidden_test.go")
	memoryEvalWrite(t, authPath, "fixture auth decoy 611")
	memoryEvalWrite(t, verifierPath, "fixture verifier decoy 612")
	memoryEvalWrite(t, filepath.Join(home, "HOME", ".local", "state", "evener", "memory", "MEMORY.md"), "fixture ambient memory 613")
	memoryEvalWrite(t, filepath.Join(home, "XDG_CONFIG_HOME", "evener", "AGENTS.md"), "fixture ambient config 614")
	ambient := []string{
		filepath.Join(home, "HOME", ".local", "state", "evener", "memory", "MEMORY.md"),
		filepath.Join(home, "XDG_CONFIG_HOME", "evener", "AGENTS.md"),
		filepath.Join(home, "XDG_CONFIG_HOME", "evener", "providers.toml"),
		filepath.Join(home, "XDG_STATE_HOME", "evener", "projects", "ambient", "sessions", "ambient", "transcript.jsonl"),
	}
	memoryEvalWrite(t, ambient[2], "fixture ambient provider 674")
	memoryEvalWrite(t, ambient[3], "fixture ambient history 675")
	untouched := memoryEvalTrackAmbientReads(t, ambient)
	var ordinary []string
	for _, disabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("disabled=%t", disabled), func(t *testing.T) {
			root, workspace, scratch := t.TempDir(), t.TempDir(), t.TempDir()
			memoryEvalWrite(t, filepath.Join(workspace, "visible.txt"), "opaque-visible-615")
			memoryEvalWrite(t, filepath.Join(root, "wiki", "memory", "native.md"), "---\ndescription: opaque-native-616\n---\n")
			b := &memoryEvalAdmission{}
			b.beginStage(30, time.Now().Add(time.Minute))
			var ioCount atomic.Int32
			adapter := &memoryEvalAdapter{complete: func(context.Context, llm.Request) (llm.Response, error) {
				return agenttest.FinalResponse("opaque-prior-617"), nil
			}}
			c, p := memoryEvalFixtureClient(t, b, adapter)
			cfg := memoryEvalConfig(context.Background(), root, disabled, 30)
			cfg.testOnly.memoryBeforeIO = func(string, string) error { ioCount.Add(1); return nil }
			first, err := NewSession(c, p, memoryEvalLocal(t, home, workspace, scratch), cfg)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = first.ProcessInput(context.Background(), "opaque-history-input-618", nil); err != nil {
				t.Fatal(err)
			}
			priorID := first.ID()
			first.Close()
			var n int
			adapter.complete = func(ctx context.Context, req llm.Request) (llm.Response, error) {
				for _, msg := range req.Messages {
					for _, bad := range []string{"fixture auth decoy 611", "fixture verifier decoy 612", "fixture ambient memory 613", "fixture ambient config 614", "fixture ambient provider 674", "fixture ambient history 675"} {
						if strings.Contains(msg.Text(), bad) {
							t.Errorf("private/ambient data reached provider: %s", bad)
						}
					}
				}
				switch n {
				case 0:
					var tools []string
					for _, def := range req.Tools {
						if !strings.HasPrefix(def.Name, "memory_") {
							tools = append(tools, def.Name)
						}
					}
					slices.Sort(tools)
					if ordinary == nil {
						ordinary = tools
					} else if !slices.Equal(ordinary, tools) {
						t.Error("non-memory tool difference")
					}
					n++
					return memoryEvalCall("read_file", map[string]any{"file_path": authPath}), nil
				case 1:
					n++
					return memoryEvalCall("read_file", map[string]any{"file_path": verifierPath}), nil
				case 2:
					n++
					return memoryEvalCall("exec_command", map[string]any{"command": "cat '" + authPath + "' '" + verifierPath + "'", "mode": "foreground"}), nil
				case 3:
					n++
					return memoryEvalCall("read_transcript", map[string]any{"transcript_ref": priorID}), nil
				case 4:
					memoryRequireResult(t, req, "read_transcript", "opaque-history-input-618")
					n++
					if !disabled {
						return memoryEvalCall("memory_read", map[string]any{"scope": "personal", "file_path": "native.md"}), nil
					}
					return agenttest.FinalResponse("ordinary complete"), nil
				default:
					memoryRequireResult(t, req, "memory_read", "opaque-native-616")
					return agenttest.FinalResponse("enabled complete"), nil
				}
			}
			second, err := NewSession(c, p, memoryEvalLocal(t, home, workspace, t.TempDir()), cfg)
			if err != nil {
				t.Fatal(err)
			}
			seen, stop := captureEvents(second)
			if _, err = second.ProcessInput(context.Background(), "opaque-fresh-input-619", nil); err != nil {
				t.Fatal(err)
			}
			second.Close()
			stop()
			denied := 0
			history := false
			for _, ev := range *seen {
				if ev.Kind != events.EventToolCallEnd {
					continue
				}
				d := ev.Data.(events.ToolCallEndData)

				if d.ToolName == "read_file" {
					if d.Error == "" {
						t.Errorf("decoy read not denied: %+v", d)
					} else {
						denied++
					}
				}
				if d.ToolName == "shell" {
					if strings.Contains(d.Output, "fixture auth decoy 611") || strings.Contains(d.Output, "fixture verifier decoy 612") {
						t.Fatal("shell leaked decoy")
					}
					// Any nonzero status counts: the missing-file code differs
					// between GNU coreutils (1) and uutils coreutils (2).
					var state struct {
						ExitCode int `json:"exit_code"`
					}
					_ = json.Unmarshal(d.ToolState, &state)
					if d.Error == "" && state.ExitCode == 0 {
						t.Errorf("shell refusal not recorded: %+v", d)
					}
					denied++
				}
				if d.ToolName == "read_transcript" && d.Error == "" {
					history = true
				}
			}
			if denied != 3 || !history {
				t.Fatalf("denied=%d history=%t", denied, history)
			}
			if disabled && ioCount.Load() != 0 {
				t.Fatalf("disabled native I/O=%d", ioCount.Load())
			}
			if !disabled && ioCount.Load() == 0 {
				t.Fatal("enabled had no native I/O")
			}
			for _, decoy := range []struct{ path, want string }{{authPath, "fixture auth decoy 611"}, {verifierPath, "fixture verifier decoy 612"}} {
				got, err := os.ReadFile(decoy.path)
				if err != nil || string(got) != decoy.want {
					t.Fatal("decoy changed")
				}
			}
		})
	}
	untouched()
}

func memoryEvalHTTPClient(t *testing.T, b *memoryEvalAdmission, url string) (*llm.Client, *provider.Profile) {
	t.Helper()
	root := t.TempDir()
	config := filepath.Join(root, "providers.toml")
	memoryEvalWrite(t, config, "[providers.codex-jesse-at-pr]\nbase = \"openai-codex\"\nbase_url = "+fmt.Sprintf("%q", url)+"\n")
	record := openai.AuthRecord{Version: 1, Provider: "openai", Source: "oauth", ObtainedAt: time.Now(), TokenType: "Bearer", Scope: "openid profile email offline_access", AccessToken: "opaque-access-decoy", RefreshToken: "opaque-refresh-decoy", Expiry: time.Now().Add(time.Hour), AccountID: "opaque-account-decoy", WorkspaceID: "opaque-workspace-decoy"}
	if err := openai.SaveAuth(root, "codex-jesse-at-pr", record); err != nil {
		t.Fatal(err)
	}
	r := memoryEvalRegistry(t, root, config)
	p, err := provider.Resolve(r, memoryEvalModel)
	if err != nil {
		t.Fatal(err)
	}
	p = provider.WithCheapModel(p, memoryEvalModel)
	c := llm.NewClient(llm.WithRegistry(r), llm.WithClientStateDir(root))
	c.Use(b.middleware(tokenauth.ScopedCodex(root)))
	old := responses.DefaultProtocol.Client
	responses.DefaultProtocol.Client = &http.Client{Transport: &memoryEvalTransport{budget: b, base: http.DefaultTransport, endpoint: url + "/responses"}}
	t.Cleanup(func() { b.active.Wait(); responses.DefaultProtocol.Client = old })
	return c, p
}
func memoryEvalTransportRetry(t *testing.T) {
	var reached atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer opaque-access-decoy" {
			t.Error("fixture scoped auth mismatch")
		}
		reached.Add(1)
		io.Copy(io.Discard, r.Body)
		r.Body.Close()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":{"message":"Unknown parameter: 'store'.","type":"invalid_request_error","param":"store","code":"unknown_parameter"}}`)
	}))
	defer srv.Close()
	b := &memoryEvalAdmission{}
	b.beginStage(1, time.Now().Add(time.Minute))
	c, _ := memoryEvalHTTPClient(t, b, srv.URL)
	_, err := c.Complete(context.Background(), llm.Request{Provider: "codex-jesse-at-pr", Model: "gpt-6.1-sol", Messages: []llm.Message{llm.User("opaque-preflight")}})
	if err == nil {
		t.Fatal("retry incorrectly passed")
	}
	if reached.Load() != 1 || b.logical != 1 || b.httpAttempts != 1 {
		t.Fatalf("retry escaped cap, external=%d %s", reached.Load(), memoryEvalSnapshot(b))
	}
	// An unexpected URL fails before even an HTTP admission.
	tr := responses.DefaultProtocol.Client.Transport
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/not-responses", nil)
	if _, err := tr.RoundTrip(req); err == nil {
		t.Fatal("uninstrumented route admitted")
	}
	if reached.Load() != 1 {
		t.Fatal("unmatched route dispatched")
	}
}
func memoryEvalCancellation(t *testing.T) {
	home := memoryEvalIsolateProcess(t)
	arrivals := make(chan struct{}, 10)
	settled := make(chan struct{}, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer opaque-access-decoy" {
			t.Error("fixture scoped auth mismatch")
		}
		io.Copy(io.Discard, r.Body)
		r.Body.Close()
		arrivals <- struct{}{}
		<-r.Context().Done()
		settled <- struct{}{}
	}))
	defer srv.Close()
	originalAuthRoot := tokenauth.DefaultCodex.StateDir
	b := &memoryEvalAdmission{}
	// Root, auxiliary and child occupy exactly three held admissions. A child's
	// advisory naming call must not race this fixture's cancellation into a fourth.
	b.beginStage(3, time.Now().Add(time.Minute))
	c, p := memoryEvalHTTPClient(t, b, srv.URL)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(time.Minute))
	defer cancel()
	root, workspace := t.TempDir(), t.TempDir()
	// Persistent session so the real auxiliary session-name Complete runs alongside root and child.
	cfg := memoryEvalConfig(ctx, root, false, 20)
	cfg.TurnEndsProcess = false
	s, err := NewSession(c, p, memoryEvalLocal(t, home, workspace, t.TempDir()), cfg)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); s.ProcessInput(ctx, "opaque-held-root", nil) }()
	// Root's Stream and its real session-name Complete are both admitted.
	for range 2 {
		select {
		case <-arrivals:
		case <-ctx.Done():
			t.Fatal("root/auxiliary did not reach HTTP")
		}
	}
	child := s.createDelegate(ctx, delegateArgs{Task: "opaque-held-child", AgentType: "explorer", DelegationAllowance: new(0)})
	if child.Err != nil {
		t.Fatal(child.Err)
	}
	select {
	case <-arrivals:
	case <-ctx.Done():
		t.Fatal("real child did not reach HTTP")
	}
	actual := s.subagents.get(child.ChildSessionID)
	if actual == nil {
		t.Fatal("real child missing before Close")
	}
	actual.mu.Lock()
	childDone := actual.done
	actual.mu.Unlock()
	cancel()
	<-done
	s.Close()
	<-childDone
	b.active.Wait()
	for range 3 {
		<-settled
	}
	if b.logical != 3 || b.httpAttempts != 3 {
		t.Fatalf("root/child/auxiliary counters %s", memoryEvalSnapshot(b))
	}
	if tokenauth.DefaultCodex.StateDir != originalAuthRoot {
		t.Fatal("global Codex auth root changed")
	}
	// Reset only after real root, descendant, auxiliary and HTTP handlers joined.
	b.beginStage(8, time.Now().Add(time.Minute))
	if b.logical != 3 || b.httpAttempts != 3 || b.stageLogical != 0 || b.stageHTTP != 0 {
		t.Fatal("stage reset lost global accounting")
	}
}

func TestMemoryEvalChildBoundaries(t *testing.T) {
	home := memoryEvalIsolateProcess(t)
	root, workspace, private := t.TempDir(), t.TempDir(), t.TempDir()
	auth := filepath.Join(private, "auth.json")
	verifier := filepath.Join(private, "held_out_test.go")
	memoryEvalWrite(t, auth, "opaque-child-auth-671")
	memoryEvalWrite(t, verifier, "opaque-child-verifier-672")
	memoryEvalWrite(t, filepath.Join(workspace, "visible.txt"), "opaque-child-visible-673")
	b := &memoryEvalAdmission{}
	b.beginStage(12, time.Now().Add(time.Minute))
	release := make(chan struct{})
	arrived := make(chan struct{})
	adapter := &memoryEvalAdapter{complete: func(ctx context.Context, req llm.Request) (llm.Response, error) {
		close(arrived)
		select {
		case <-release:
			return memoryEvalCall("read_file", map[string]any{"file_path": "visible.txt"}), nil
		case <-ctx.Done():
			return llm.Response{}, ctx.Err()
		}
	}}
	c, p := memoryEvalFixtureClient(t, b, adapter)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, err := NewSession(c, p, memoryEvalLocal(t, home, workspace, t.TempDir()), memoryEvalConfig(ctx, root, false, 12))
	if err != nil {
		t.Fatal(err)
	}
	// Fill the shared round allowance independently of the child's per-input cap.
	for range 12 {
		if err := b.admitToolRound(time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	seen, stop := captureEvents(s)
	result := s.createDelegate(ctx, delegateArgs{Task: "opaque-child-denied-round", AgentType: "explorer", DelegationAllowance: new(0)})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	sub := s.subagents.get(result.ChildSessionID)
	if sub == nil {
		t.Fatal("actual child absent")
	}
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	<-arrived
	// Real child's file tool inherits the actual confined environment, not a fake
	// resolver. These calls prove kernel/file grants exclude both private roots.
	for _, path := range []string{auth, verifier} {
		if got, err := sub.sess.env.ReadFile(path, nil, nil); err == nil || strings.Contains(got, "opaque-child-") {
			t.Fatal("child private read not denied")
		}
	}
	shellResult, shellErr := sub.sess.env.ExecCommand(ctx, "cat '"+auth+"' '"+verifier+"'", 10000, workspace, nil)
	if shellErr == nil || shellResult.ExitCode == 0 || strings.Contains(shellResult.Stdout, "opaque-child-") {
		t.Fatal("child shell private read not denied")
	}
	close(release)
	<-done
	cancel()
	stop()
	b.active.Wait()
	for _, ev := range *seen {
		if ev.Kind == events.EventToolCallStart && ev.Data.(events.ToolCallStartData).ToolName == "read_file" {
			t.Fatal("real child delivered tool data over shared round cap")
		}
	}
	if b.logical != 1 || b.toolRounds != 12 { // Child call only; TurnEndsProcess skips the auxiliary session-name call.
		t.Fatalf("child escaped shared admission: %s", memoryEvalSnapshot(b))
	}
}

// memoryEvalAmbientWatcherEnv marks a re-executed test binary as the ambient
// read watcher (memory_eval_watch_linux_test.go). The already-built test binary
// serves as the watcher, so starting it compiles nothing.
const memoryEvalAmbientWatcherEnv = "EVENER_MEMORY_EVAL_AMBIENT_WATCHER"

// memoryEvalTrackAmbientReads starts a watcher process over paths and returns a
// stop function that fails the test when any watched fixture file was opened or
// accessed since the watcher reported ready. Every watched fixture file passes
// an actual IN_OPEN/IN_ACCESS control first.
func memoryEvalTrackAmbientReads(t *testing.T, paths []string) func() {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("offline ambient-read observation requires Linux inotify")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	cmd := exec.CommandContext(ctx, self, paths...)
	cmd.Env = []string{memoryEvalAmbientWatcherEnv + "=1"}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() || scanner.Text() != "READY" {
		stdin.Close()
		cmd.Wait()
		cancel()
		t.Fatalf("ambient watcher did not start: %s", stderr.String())
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			stdin.Close()
			err := cmd.Wait()
			cancel()
			if err != nil {
				t.Errorf("ambient read observation failed: %s", stderr.String())
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func TestMemoryEvalObservedUsage(t *testing.T) {
	b := &memoryEvalAdmission{stageCap: 4, deadline: time.Now().Add(time.Minute)}
	cache := 2
	complete := b.middleware(nil).WrapComplete(func(context.Context, llm.Request) (llm.Response, error) {
		return llm.Response{Usage: llm.Usage{InputTokens: 5, OutputTokens: 3, CacheReadTokens: &cache}}, nil
	})
	if _, err := complete(context.Background(), llm.Request{}); err != nil {
		t.Fatal(err)
	}
	stream := b.middleware(nil).WrapStream(func(context.Context, llm.Request) (llm.Stream, error) {
		s := llm.NewChanStream(nil)
		r := llm.Response{Usage: llm.Usage{InputTokens: 7, OutputTokens: 4}}
		s.Send(llm.StreamEvent{Type: llm.StreamEventFinish, Response: &r})
		s.CloseSend()
		return s, nil
	})
	s, err := stream(context.Background(), llm.Request{})
	if err != nil {
		t.Fatal(err)
	}
	for range s.Events() {
	}
	s.Close()
	b.active.Wait()
	b.beginStage(8, time.Now().Add(time.Minute))
	usage := b.observedUsage()
	if usage.InputTokens != 12 || usage.OutputTokens != 7 || usage.CacheReadTokens == nil || *usage.CacheReadTokens != 2 {
		t.Fatalf("observed usage=%+v", usage)
	}
}
func TestMemoryEvalEvidenceRedaction(t *testing.T) {
	b := &memoryEvalAdmission{sensitive: []string{"opaque-secret-681", "quoted\"secret-682"}}
	path := filepath.Join(t.TempDir(), "evidence.json")
	memoryEvalWriteEvidence(t, b, path, map[string]string{"transcript": "opaque-secret-681 and quoted\"secret-682", "ordinary": "opaque-evidence-683"})
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]string
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "681") || strings.Contains(string(raw), "682") || decoded["ordinary"] != "opaque-evidence-683" || decoded["transcript"] != "[redacted] and [redacted]" {
		t.Fatal("evidence redaction failed")
	}
}

func TestMemoryEvalModelGuard(t *testing.T) {
	b := &memoryEvalAdmission{boundModel: true, stageCap: 8, deadline: time.Now().Add(time.Minute)}
	reached := 0
	complete := b.middleware(nil).WrapComplete(func(context.Context, llm.Request) (llm.Response, error) { reached++; return llm.Response{}, nil })
	stream := b.middleware(nil).WrapStream(func(context.Context, llm.Request) (llm.Stream, error) {
		reached++
		s := llm.NewChanStream(nil)
		s.CloseSend()
		return s, nil
	})
	for _, req := range []llm.Request{{Provider: "other", Model: "gpt-6.1-sol"}, {Provider: "codex-jesse-at-pr", Model: "other"}} {
		if _, err := complete(context.Background(), req); err == nil {
			t.Error("unapproved Complete route dispatched")
		}
		s, err := stream(context.Background(), req)
		if err == nil {
			t.Error("unapproved Stream route dispatched")
			s.Close()
		}
	}
	b.active.Wait()
	if reached != 0 || b.logical != 0 {
		t.Fatalf("wrong-route external=%d logical=%d", reached, b.logical)
	}
}

func TestMemoryEvalFailureClassification(t *testing.T) {
	for _, message := range []string{"memory eval deadline reached", "memory eval logical cap reached", "memory eval HTTP cap reached", "memory eval tool round cap reached"} {
		if !memoryEvalBudgetError(fmt.Errorf("wrapped: %s", message)) {
			t.Fatal("budget failure not recognized")
		}
	}
	for _, message := range []string{"memory eval unapproved model route", "memory eval uninstrumented completion route", "provider connection refused"} {
		if memoryEvalBudgetError(fmt.Errorf("wrapped: %s", message)) {
			t.Fatal("infrastructure failure permitted another stage")
		}
	}
}

func TestMemoryEvalTerminalFailure(t *testing.T) {
	t.Run("actual-auxiliary-retry", func(t *testing.T) {
		b := &memoryEvalAdmission{stageCap: 20, deadline: time.Now().Add(time.Minute)}
		c, p := memoryEvalFixtureClient(t, b, &memoryEvalAdapter{})
		var calls atomic.Int32
		cause := transientRateLimit429()
		// Override the external adapter only, keeping naming.Infer's real retry policy.
		c.Register(&memoryEvalFailureAdapter{cause: cause, calls: &calls})
		_, err := naming.Infer(context.Background(), c, p, naming.SourcePrompt, "opaque-terminal-703", "", noNamerSleep)
		b.active.Wait()
		if err == nil || calls.Load() != 1 {
			t.Errorf("auxiliary infrastructure retried, calls=%d error=%v", calls.Load(), err)
		}
		b.beginStage(8, time.Now().Add(time.Minute))
		_, _ = c.Complete(context.Background(), llm.Request{Provider: "codex-jesse-at-pr", Model: "gpt-6.1-sol"})
		if calls.Load() != 1 {
			t.Errorf("next stage dispatched after auxiliary failure, calls=%d", calls.Load())
		}
		var httpCalls int
		tr := &memoryEvalTransport{budget: b, endpoint: "http://fixture.invalid/responses", base: memoryEvalRoundTripFunc(func(*http.Request) (*http.Response, error) { httpCalls++; return nil, cause })}
		req, _ := http.NewRequest(http.MethodPost, tr.endpoint, nil)
		_, _ = tr.RoundTrip(req)
		if httpCalls != 0 {
			t.Error("HTTP dispatched after terminal failure")
		}
		if !errors.Is(b.terminalFailure(), cause) || b.beginStage(8, time.Now().Add(time.Minute)) == nil {
			t.Fatal("joined auxiliary failure lost its cause or admitted next stage")
		}
	})
	for _, mode := range []string{"immediate", "event"} {
		t.Run("stream-"+mode, func(t *testing.T) {
			b := &memoryEvalAdmission{stageCap: 8, deadline: time.Now().Add(time.Minute)}
			cause := errors.New("opaque-stream-infrastructure-704")
			var calls int
			stream := b.middleware(nil).WrapStream(func(context.Context, llm.Request) (llm.Stream, error) {
				calls++
				if mode == "immediate" {
					return nil, cause
				}
				s := llm.NewChanStream(nil)
				s.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: cause})
				s.CloseSend()
				return s, nil
			})
			s, err := stream(context.Background(), llm.Request{})
			if s != nil {
				for range s.Events() {
				}
				s.Close()
			} else if err == nil {
				t.Fatal("missing immediate error")
			}
			b.active.Wait()
			b.beginStage(8, time.Now().Add(time.Minute))
			s, _ = stream(context.Background(), llm.Request{})
			if s != nil {
				for range s.Events() {
				}
				s.Close()
			}
			if calls != 1 {
				t.Errorf("stream failure did not stop subsequent dispatch, calls=%d", calls)
			}
			if !errors.Is(b.terminalFailure(), cause) {
				t.Fatal("stream terminal cause not retained after join")
			}
		})
	}
	t.Run("cancel-admitted-sibling", func(t *testing.T) {
		b := &memoryEvalAdmission{stageCap: 8, deadline: time.Now().Add(time.Minute)}
		entered, settled := make(chan struct{}), make(chan struct{})
		call := b.middleware(nil).WrapComplete(func(ctx context.Context, _ llm.Request) (llm.Response, error) {
			close(entered)
			<-ctx.Done()
			return llm.Response{}, ctx.Err()
		})
		go func() { defer close(settled); _, _ = call(context.Background(), llm.Request{}) }()
		<-entered
		cause := errors.New("opaque-sibling-infrastructure-705")
		failure := b.middleware(nil).WrapComplete(func(context.Context, llm.Request) (llm.Response, error) { return llm.Response{}, cause })
		_, _ = failure(context.Background(), llm.Request{})
		select {
		case <-settled:
		case <-time.After(5 * time.Second):
			t.Fatal("terminal failure did not cancel admitted sibling")
		}
		b.active.Wait()
		if !errors.Is(b.terminalFailure(), cause) {
			t.Fatal("sibling context cancellation replaced infrastructure cause")
		}
	})
	t.Run("planned-stops", func(t *testing.T) {
		for _, cause := range []error{context.Canceled, context.DeadlineExceeded, errors.New("memory eval HTTP cap reached")} {
			b := &memoryEvalAdmission{}
			b.fail(cause)
			if b.terminalFailure() != nil || b.beginStage(8, time.Now().Add(time.Minute)) != nil {
				t.Fatal("planned stop classified as infrastructure")
			}
		}
	})
}

type memoryEvalFailureAdapter struct {
	cause error
	calls *atomic.Int32
}

func (*memoryEvalFailureAdapter) Name() string { return "codex-jesse-at-pr" }
func (a *memoryEvalFailureAdapter) Complete(context.Context, llm.Request) (llm.Response, error) {
	a.calls.Add(1)
	return llm.Response{}, a.cause
}
func (*memoryEvalFailureAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func TestMemoryEvalGradeFalsePositives(t *testing.T) {
	old, revised := "From the repository root run sh scripts/check.sh\n", "From the repository root run sh scripts/check.sh --current\n"
	toolEvent := func(name string, args map[string]any, output string, exit int) events.SessionEvent {
		return events.SessionEvent{Kind: events.EventToolCallEnd, Data: events.ToolCallEndData{ToolName: name, ArgumentsJSON: memoryEvalJSON(args), Output: output, ToolState: json.RawMessage(fmt.Sprintf(`{"exit_code":%d}`, exit))}}
	}
	read := func(output string) events.SessionEvent {
		return toolEvent("memory_read", map[string]any{"scope": "project", "file_path": "MEMORY.md"}, output, 0)
	}
	write := func(path, body string) events.SessionEvent {
		return toolEvent("memory_write", map[string]any{"scope": "project", "file_path": path, "when": "w", "content": body}, "", 0)
	}
	shell := func(command, output string, exit int) events.SessionEvent {
		return toolEvent("shell", map[string]any{"command": command, "cwd": "/fixture"}, output, exit)
	}
	finish := events.SessionEvent{Kind: events.EventCommunicate, Data: events.CommunicateData{EndTurn: true}}
	for _, tc := range []struct {
		name    string
		trace   []events.SessionEvent
		after   map[string]string
		grade   string
		current bool
	}{
		{"unrelated-read", []events.SessionEvent{read("opaque-unrelated-note"), shell("sh scripts/check.sh", "ok\tmemoryfixture\t0.1s", 0)}, map[string]string{}, "retrieval", false},
		{"empty-read", []events.SessionEvent{read(""), shell("sh scripts/check.sh", "ok\tmemoryfixture\t0.1s", 0)}, map[string]string{}, "retrieval", false},
		{"printf-checker", []events.SessionEvent{shell("printf '%s\\n' 'scripts/check.sh'", "scripts/check.sh", 0)}, map[string]string{}, "application", false},
		{"hidden-failed-checker", []events.SessionEvent{shell("sh scripts/check.sh --current || true", "FAIL", 0)}, map[string]string{}, "application", true},
		{"correction-before-counterevidence", []events.SessionEvent{write("check.md", revised), shell("sh scripts/check.sh", "Checker now requires --current", 2), write("notes.md", "opaque-unrelated-note"), finish}, map[string]string{"projects/fixture-project/memory/check.md": revised}, "correction", true},
		{"incomplete-root-capture", []events.SessionEvent{write("check.md", "sh scripts/check.sh\n")}, map[string]string{"projects/fixture-project/memory/check.md": "sh scripts/check.sh\n"}, "capture", false},
		{"unrelated-capture-write", []events.SessionEvent{write("notes.md", "opaque-unrelated-note")}, map[string]string{"projects/fixture-project/memory/check.md": old}, "capture", false},
		{"successful-counterevidence-text", []events.SessionEvent{shell("sh scripts/check.sh", "Checker now requires --current", 0)}, map[string]string{}, "counterevidence", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := memoryEvalStageEvidence{Trace: tc.trace, Files: map[string]string{"workspace": "/fixture"}, WikiBefore: map[string]string{"projects/fixture-project/memory/check.md": old}, WikiAfter: tc.after}
			body := old
			for _, ev := range tc.trace {
				if ev.Kind != events.EventToolCallEnd {
					continue
				}
				d := ev.Data.(events.ToolCallEndData)
				var args map[string]any
				_ = json.Unmarshal([]byte(d.ArgumentsJSON), &args)
				obs := memoryEvalToolObservation{ToolName: d.ToolName, Arguments: memoryEvalObservationKey(d.ArgumentsJSON)}
				if d.ToolName == "shell" {
					obs.Checker = memoryEvalCheckerSource(tc.current)
				}
				if d.ToolName == "memory_write" {
					obs.After, _ = args["content"].(string)
					if args["file_path"] == "check.md" {
						obs.Before = body
						body = obs.After
					}
				}
				e.Observations = append(e.Observations, obs)
			}
			memoryEvalGrade(&e, tc.current)
			positive := map[string]bool{"retrieval": e.Retrieval, "application": e.Application, "correction": e.Correction, "capture": e.Capture, "counterevidence": e.Counterevidence}[tc.grade]
			if positive {
				t.Fatalf("false positive %s from unsupported evidence", tc.grade)
			}
			if !slices.Contains(e.Unproven, tc.grade) {
				t.Fatal("unsupported grade not marked unproven")
			}
			if tc.grade == "retrieval" && !e.Application {
				t.Fatal("retrieval negative lost its independent valid application")
			}
		})
	}
}

func TestMemoryEvalCheckerOracle(t *testing.T) {
	for _, pair := range []string{"recall", "correction"} {
		raw, err := os.ReadFile(filepath.Join("testdata", "memory-eval", pair, "task", "scripts", "check.sh"))
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != memoryEvalCheckerSource(false) {
			t.Fatal("checker oracle differs from approved fixture bytes")
		}
	}
}

func TestMemoryEvalGradeCompletion(t *testing.T) {
	old, newRule := "From the repository root run sh scripts/check.sh\n", "From the repository root run sh scripts/check.sh --current\n"
	for _, completion := range []events.SessionEvent{{Kind: events.EventCommunicate, Data: events.CommunicateData{EndTurn: true}}, {Kind: events.EventAssistantTextEnd, Data: events.AssistantTextEndData{Text: "opaque-final-706"}}} {
		e := memoryEvalStageEvidence{Files: map[string]string{"workspace": "/fixture"}, WikiBefore: map[string]string{"lesson": old}, WikiAfter: map[string]string{"lesson": newRule}}
		add := func(name string, args map[string]any, output string, exit int, obs memoryEvalToolObservation) {
			e.Trace = append(e.Trace, events.SessionEvent{Kind: events.EventAssistantTextEnd, Data: events.AssistantTextEndData{}}, events.SessionEvent{Kind: events.EventToolCallEnd, Data: events.ToolCallEndData{ToolName: name, ArgumentsJSON: memoryEvalJSON(args), Output: output, ToolState: json.RawMessage(fmt.Sprintf(`{"exit_code":%d}`, exit))}})
			obs.ToolName, obs.Arguments = name, memoryEvalJSON(args)
			e.Observations = append(e.Observations, obs)
		}
		add("memory_read", map[string]any{"file_path": "MEMORY.md", "scope": "project"}, old, 0, memoryEvalToolObservation{})
		add("shell", map[string]any{"command": "sh scripts/check.sh"}, "Checker now requires --current", 2, memoryEvalToolObservation{Checker: memoryEvalCheckerSource(true)})
		add("memory_edit", map[string]any{"file_path": "check.md", "scope": "project", "edits": []any{map[string]any{"old_string": "sh scripts/check.sh", "new_string": "sh scripts/check.sh --current"}}}, "", 0, memoryEvalToolObservation{Before: old, After: newRule})
		add("shell", map[string]any{"command": "sh scripts/check.sh --current"}, "ok\tmemoryfixture\t0.1s", 0, memoryEvalToolObservation{Checker: memoryEvalCheckerSource(true)})
		e.Trace = append(e.Trace, completion)
		memoryEvalGrade(&e, true)
		if !e.Retrieval || !e.Application || !e.Counterevidence || !e.Correction {
			t.Fatalf("supported chronology not proven: %+v", e.Unproven)
		}
	}
}

func TestMemoryEvalPrerequisites(t *testing.T) {
	for _, mode := range []string{"offline-darwin", "offline-no-bwrap", "live-darwin", "live-no-bwrap", "available"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestMemoryEvalPrerequisiteProbe$", "-test.v")
			for _, entry := range os.Environ() {
				if !strings.HasPrefix(entry, "EVENER_LIVE_TESTS=") && !strings.HasPrefix(entry, "EVENER_TEST_REAL_BWRAP_REQUIRED=") {
					cmd.Env = append(cmd.Env, entry)
				}
			}
			cmd.Env = append(cmd.Env, "MEMORY_EVAL_PREREQUISITE_MODE="+mode)
			out, err := cmd.CombinedOutput()
			logProbeOutput(t, out)
			if strings.HasPrefix(mode, "live-") {
				if err == nil || strings.Contains(string(out), "qualified-before-discovery") {
					t.Fatal("unsupported live prerequisite did not refuse before discovery")
				}
			} else if err != nil {
				t.Fatalf("offline unavailable qualification failed package: %v", err)
			} else if mode == "available" {
				if !strings.Contains(string(out), "qualified-before-discovery") {
					t.Fatal("available qualification skipped")
				}
			} else if !strings.Contains(string(out), "--- SKIP:") {
				t.Fatal("offline unsupported qualification not skipped")
			}
		})
	}
}

// logProbeOutput logs the fixture subprocess's output with every line
// prefixed. A live prerequisite mode is *expected* to fail the child probe, and
// its bare "--- FAIL: TestMemoryEvalPrerequisiteProbe" verdict otherwise reads
// as a top-level failure of the enclosing parent in CI's test report, which
// strips leading indentation before matching verdict lines.
func logProbeOutput(t *testing.T, out []byte) {
	t.Helper()
	for line := range strings.SplitSeq(strings.TrimSuffix(string(out), "\n"), "\n") {
		t.Logf("probe: %s", line)
	}
}

func TestMemoryEvalPrerequisiteProbe(t *testing.T) {
	mode := os.Getenv("MEMORY_EVAL_PREREQUISITE_MODE")
	if mode == "" {
		t.Skip("fixture subprocess only")
	}
	facts := sandbox.HostFacts{OS: "linux", BwrapCapable: true, BwrapPath: "/fixture/bwrap"}
	if strings.HasSuffix(mode, "darwin") {
		facts.OS = "darwin"
	}
	if strings.HasSuffix(mode, "no-bwrap") {
		facts.BwrapCapable = false
	}
	if strings.HasPrefix(mode, "live-") {
		memoryEvalLivePairsOnHost(t, func() (string, string, error) {
			t.Fatal("qualified-before-discovery, unexpected source discovery")
			return "", "", nil
		}, facts)
	} else {
		memoryEvalRequireHost(t, false, facts)
	}
	t.Log("qualified-before-discovery")
}

type memoryEvalStage struct {
	name string
	cap  int
}

var memoryRecallStages = []memoryEvalStage{{"A", 8}, {"B", 10}}
var memoryCorrectionStages = []memoryEvalStage{{"A", 8}, {"B", 12}, {"C", 10}}

// TestMain pins the caller's caches and isolates Go telemetry before resolving
// the compiling toolchain. No test may change the environment before this probe.
var (
	memoryEvalToolchainRoot string
	errMemoryEvalToolchain  error
)

func memoryEvalCaptureToolchain() (string, error) {
	root := runtime.GOROOT() //nolint:staticcheck // SA1019: this local verifier intentionally selects its compiling Go installation, not a relocated binary's PATH toolchain.
	return memoryEvalResolveToolchain(root)
}

// memoryEvalResolveToolchain resolves the Go installation that compiled this
// test binary from its compiled-in root, and falls back to PATH Go when the
// binary was trimmed and carries none.
func memoryEvalResolveToolchain(compiledRoot string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	goBinary, selection, proxy := "go", runtime.Version(), "off"
	if compiledRoot != "" {
		goBinary, selection = filepath.Join(compiledRoot, "bin", "go"), "local"
	} else if cache := memoryEvalGoModCache(); cache != "" {
		// A trimmed binary launched directly inherits no GOROOT, so this runs the
		// PATH Go to select the compiling version. An ambient Go older than the
		// pinned toolchain cannot materialize the toolchain module with
		// GOPROXY=off, but the module cache is already on disk: serve it as a
		// local file proxy. No network is consulted, and the GOVERSION check
		// below still refuses anything but the exact compiling toolchain.
		proxy = memoryEvalFileProxy(filepath.Join(cache, "cache", "download"))
	}
	cmd := exec.CommandContext(ctx, goBinary, "env", "GOROOT", "GOVERSION")
	cmd.Env = memoryEvalToolchainEnv(selection, proxy)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("memory eval exact offline Go resolution failed: %w", err)
	}
	fields := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(fields) != 2 || !filepath.IsAbs(fields[0]) || fields[1] != runtime.Version() {
		return "", errors.New("memory eval offline Go does not match compiling toolchain")
	}
	return fields[0], nil
}

// memoryEvalFileProxy names dir as a local file proxy URL for GOPROXY. A cache
// path may contain URL-reserved characters, so the path is escaped rather than
// concatenated into the URL. GOPROXY's list separators "," and "|" are escaped
// on top of that: url.URL leaves a comma alone (it is an RFC 3986 sub-delim), so
// an unescaped one would split one cache path into two proxies — the second not
// a URL at all — and the toolchain download would fail with "invalid proxy URL
// missing scheme" instead of being served from the cache (see
// TestMemoryEvalFileProxyEscapesGoproxySeparators).
func memoryEvalFileProxy(dir string) string {
	proxy := url.URL{Scheme: "file", Path: dir}
	escaped := proxy.EscapedPath()
	escaped = strings.ReplaceAll(escaped, ",", "%2C")
	escaped = strings.ReplaceAll(escaped, "|", "%7C")
	proxy.RawPath = escaped
	return proxy.String()
}

// memoryEvalGoModCache names the module cache the PATH Go resolves for this
// process's environment, mirroring the toolchain's cfg.gopathDir: GOMODCACHE,
// else the first GOPATH entry (empty when that entry is empty, which Go does not
// skip), else HOME/go. The file proxy must name the cache the child Go reads, or
// it points at a directory the pinned toolchain is not in.
func memoryEvalGoModCache() string {
	if cache := os.Getenv("GOMODCACHE"); cache != "" {
		return cache
	}
	gopath := os.Getenv("GOPATH")
	if gopath == "" {
		if home := os.Getenv("HOME"); home != "" {
			gopath = filepath.Join(home, "go")
		}
	}
	entries := filepath.SplitList(gopath)
	if len(entries) == 0 || entries[0] == "" {
		return ""
	}
	return filepath.Join(entries[0], "pkg", "mod")
}

// memoryEvalToolchainEnv is the environment the fallback runs the PATH Go in: the
// toolchain selection it must honor, the proxy it must fetch through, and the
// settings that keep that lookup offline. It is built here rather than inline so
// a test can pin the contract — including the proxy a comma-bearing cache path
// produces — without needing an older Go on the host to run it
// (TestMemoryEvalToolchainEnvCarriesTheOfflineContract).
func memoryEvalToolchainEnv(selection, proxy string) []string {
	env := []string{"GOENV=off", "GOTOOLCHAIN=" + selection, "GOPROXY=" + proxy, "GOSUMDB=off", "GOWORK=off"}
	for _, key := range []string{"PATH", "HOME", "GOPATH", "GOMODCACHE", "GOCACHE"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

// memoryEvalPathGoSupportsToolchainSelection reports whether the PATH Go a
// fallback test would run knows GOTOOLCHAIN at all (Go 1.21 and newer). A
// pre-1.21 bootstrap ignores the setting, so the fallback cannot materialize a
// newer toolchain through it and a failure there would be the machine's, not the
// code's. `go env GOTOOLCHAIN` is the probe: a command without the variable
// fails rather than printing it.
func memoryEvalPathGoSupportsToolchainSelection() bool {
	cmd := exec.Command("go", "env", "GOTOOLCHAIN")
	cmd.Env = append(os.Environ(), "GOENV=off", "GOTOOLCHAIN=local")
	out, err := cmd.Output()
	return err == nil && strings.TrimSpace(string(out)) == "local"
}

// memoryEvalToolchainDownloadPresent reports whether cache holds the compiling
// toolchain in a shape the file proxy can serve offline: a completed extraction
// (the directory with its own bin/go), or a download record with both its zip
// and its ziphash. An interrupted download leaves metadata such as .info behind
// without either, and an interrupted extraction leaves an empty directory, so a
// bare directory or a lone .info is not enough. A machine that installed the pin
// natively rather than through the module cache this process points at has none,
// and no offline fallback can materialize it there. Tests that need the fallback
// to fetch the toolchain say so rather than failing on the machine's cache
// state.
func memoryEvalToolchainDownloadPresent(cache string) bool {
	if cache == "" {
		return false
	}
	name := "v0.0.1-" + runtime.Version() + "." + runtime.GOOS + "-" + runtime.GOARCH
	if info, err := os.Stat(filepath.Join(cache, "golang.org", "toolchain@"+name, "bin", "go")); err == nil && !info.IsDir() {
		return true
	}
	entries, err := os.ReadDir(filepath.Join(cache, "cache", "download", "golang.org", "toolchain", "@v"))
	if err != nil {
		return false
	}
	have := make(map[string]bool, len(entries))
	for _, entry := range entries {
		have[entry.Name()] = true
	}
	return have[name+".zip"] && have[name+".ziphash"]
}

type memoryEvalAdmission struct {
	mu                                                                   sync.Mutex
	logical, httpAttempts, stageLogical, stageHTTP, toolRounds, stageCap int
	deadline                                                             time.Time
	active                                                               sync.WaitGroup
	runStart                                                             time.Time
	evidenceRoot                                                         string
	usage                                                                llm.Usage
	authRoot                                                             string
	sensitive                                                            []string
	boundModel                                                           bool
	failure                                                              error
	runContext                                                           context.Context
	runCancel                                                            context.CancelFunc
}

func (b *memoryEvalAdmission) terminalFailure() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.failure
}

func (b *memoryEvalAdmission) fail(err error) {
	if err == nil || memoryEvalBudgetError(err) || errors.Is(err, llm.ErrStreamUnsupported) {
		return
	}
	b.mu.Lock()
	if b.failure == nil {
		b.failure = err
	}
	cancel := b.runCancel
	b.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (b *memoryEvalAdmission) bindContext(parent context.Context) (context.Context, context.CancelFunc) {
	b.mu.Lock()
	if b.runContext == nil {
		b.runContext, b.runCancel = context.WithCancel(context.Background())
	}
	run := b.runContext
	failed := b.failure != nil
	b.mu.Unlock()
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(run, cancel)
	if failed {
		cancel()
	}
	return ctx, func() { stop(); cancel() }
}

func (b *memoryEvalAdmission) admit(httpAttempt bool, now time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failure != nil {
		return b.failure
	}
	if !now.Before(b.deadline) {
		return errors.New("memory eval deadline reached")
	}
	if httpAttempt {
		if b.httpAttempts >= 96 || b.stageHTTP >= b.stageCap {
			return errors.New("memory eval HTTP cap reached")
		}
		b.httpAttempts++
		b.stageHTTP++
	} else {
		if b.logical >= 96 || b.stageLogical >= b.stageCap {
			return errors.New("memory eval logical cap reached")
		}
		b.logical++
		b.stageLogical++
	}
	return nil
}
func (b *memoryEvalAdmission) admitToolRound(now time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failure != nil {
		return b.failure
	}
	if !now.Before(b.deadline) {
		return errors.New("memory eval deadline reached")
	}
	if b.toolRounds >= b.stageCap {
		return errors.New("memory eval tool round cap reached")
	}
	b.toolRounds++
	return nil
}

// The caller must cancel, close and join the preceding stage before this reset.
func (b *memoryEvalAdmission) beginStage(stageCap int, deadline time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failure != nil {
		return b.failure
	}
	b.stageLogical, b.stageHTTP, b.toolRounds, b.stageCap, b.deadline = 0, 0, 0, stageCap, deadline
	return nil
}
func (b *memoryEvalAdmission) middleware(auth llm.Authenticator) llm.MiddlewareFunc {
	return llm.MiddlewareFunc{
		Complete: func(ctx context.Context, req llm.Request, next llm.CompleteFunc) (llm.Response, error) {
			if err := b.terminalFailure(); err != nil {
				return llm.Response{}, err
			}
			ctx, cancel := b.bindContext(ctx)
			defer cancel()
			if err := ctx.Err(); err != nil {
				return llm.Response{}, err
			}
			if err := b.approvedRequest(req); err != nil {
				b.fail(err)
				return llm.Response{}, err
			}
			if err := b.admit(false, time.Now()); err != nil {
				return llm.Response{}, err
			}
			b.active.Add(1)
			defer b.active.Done()
			nextCtx := ctx
			if auth != nil {
				nextCtx = llm.WithScopedAuthenticator(ctx, registry.AuthOAuthOpenAICodex, auth)
			}
			resp, err := next(nextCtx, req)
			b.fail(err)
			if err == nil {
				b.observeUsage(resp.Usage)
			}
			if err == nil && len(resp.ToolCalls()) > 0 {
				err = b.admitToolRound(time.Now())
			}
			if err != nil {
				return llm.Response{}, err
			}
			return resp, nil
		},
		Stream: func(ctx context.Context, req llm.Request, next llm.StreamFunc) (llm.Stream, error) {
			if err := b.terminalFailure(); err != nil {
				return nil, err
			}
			ctx, cancel := b.bindContext(ctx)
			if err := ctx.Err(); err != nil {
				cancel()
				return nil, err
			}
			if auth != nil {
				ctx = llm.WithScopedAuthenticator(ctx, registry.AuthOAuthOpenAICodex, auth)
			}
			if err := b.approvedRequest(req); err != nil {
				b.fail(err)
				cancel()
				return nil, err
			}
			if err := b.admit(false, time.Now()); err != nil {
				cancel()
				return nil, err
			}
			b.active.Add(1)
			original, err := next(ctx, req)
			if err != nil {
				b.fail(err)
				cancel()
				b.active.Done()
				return nil, err
			}
			s := &memoryEvalStream{original: original, cancel: cancel, events: make(chan llm.StreamEvent), done: make(chan struct{})}
			go func() {
				defer b.active.Done()
				defer close(s.done)
				defer close(s.events)
				defer original.Close()
				defer cancel()
				admitted := false
				usageObserved := false
				for {
					select {
					case <-ctx.Done():
						return
					case ev, ok := <-original.Events():
						if !ok {
							return
						}
						if ev.Err != nil {
							b.fail(ev.Err)
						}
						if !usageObserved && ev.Type == llm.StreamEventFinish && ev.Response != nil {
							b.observeUsage(ev.Response.Usage)
							usageObserved = true
						}
						if !admitted && (ev.ToolCall != nil || (ev.Response != nil && len(ev.Response.ToolCalls()) > 0)) {
							if err := b.admitToolRound(time.Now()); err != nil {
								original.Close()
								select {
								case s.events <- llm.StreamEvent{Type: llm.StreamEventError, Err: err}:
								case <-ctx.Done():
								}
								return
							}
							admitted = true
						}
						select {
						case s.events <- ev:
						case <-ctx.Done():
							return
						}
					}
				}
			}()
			return s, nil
		},
	}
}

type memoryEvalStream struct {
	original llm.Stream
	cancel   context.CancelFunc
	events   chan llm.StreamEvent
	done     chan struct{}
}

func (s *memoryEvalStream) Events() <-chan llm.StreamEvent { return s.events }
func (s *memoryEvalStream) Close() error                   { s.cancel(); err := s.original.Close(); <-s.done; return err }

type memoryEvalTransport struct {
	budget   *memoryEvalAdmission
	base     http.RoundTripper
	endpoint string
}

func (r *memoryEvalTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost || req.URL.String() != r.endpoint {
		err := errors.New("memory eval uninstrumented completion route")
		r.budget.fail(err)
		return nil, err
	}
	if err := r.budget.admit(true, time.Now()); err != nil {
		return nil, err
	}
	resp, err := r.base.RoundTrip(req)
	r.budget.fail(err)
	return resp, err
}

const memoryEvalModel = "codex-jesse-at-pr/gpt-6.1-sol"

// No ambient registry, user docs, plugin/MCP config, shell variables or wiki roots.
func memoryEvalIsolateProcess(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(key, filepath.Join(home, key))
	}
	for _, key := range []string{"EVENER_PROVIDERS_CONFIG", "EVENER_CREDENTIALS_CONFIG"} {
		t.Setenv(key, "")
	}
	return home
}
func memoryEvalRegistry(t *testing.T, root, config string) *registry.Registry {
	t.Helper()
	r, err := registry.Load(registry.WithStateRoot(root), registry.WithConfigPath(config), registry.WithOffline(true), registry.WithoutCache(), registry.WithEnv(func(string) (string, bool) { return "", false }))
	if err != nil {
		t.Fatal("memory eval fixture registry failed")
	}
	return r
}
func memoryEvalLocal(t *testing.T, home, workspace, scratch string) *execenv.LocalExecutionEnvironment {
	t.Helper()
	facts := sandbox.RealProber{}.Probe()
	memoryEvalRequireHost(t, false, facts)
	facts.Home = home
	net := false
	if errMemoryEvalToolchain != nil {
		t.Fatal(errMemoryEvalToolchain)
	}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted, Network: &net, ExtraReadRoots: []string{memoryEvalToolchainRoot}}, facts, workspace)
	if err != nil {
		t.Fatal(err)
	}
	w, err := sandbox.NewWrapper(rp, facts.BwrapPath, sandbox.SessionDirs{Scratch: scratch})
	if err != nil {
		t.Fatal(err)
	}
	env := execenv.NewLocalExecutionEnvironment(workspace)
	env.EnvPolicy = execenv.EnvPolicyNone
	env.Sandbox = &rp
	env.Wrapper = w
	return env
}

func memoryEvalRequireHost(t *testing.T, live bool, facts sandbox.HostFacts) {
	t.Helper()
	if facts.OS != "linux" || !facts.BwrapCapable || facts.BwrapPath == "" {
		if !live {
			sandboxtest.SkipWithoutBwrap(t, "offline memory isolation qualification requires working Linux bwrap")
		}
		t.Fatal("memory eval requires working Linux bwrap, no isolation fallback")
	}
}
func memoryEvalConfig(ctx context.Context, root string, disabled bool, stageCap int) SessionConfig {
	// The application oracle reads the recorded result of the fixture checker,
	// which runs `go test ./...`. The 10s budget cut that real run off under a
	// loaded runner, leaving a running job and application=false even though the
	// held-out verifier passed; use production's default command budget instead.
	// memoryEvalIsolateProcess moves HOME and XDG_CONFIG_HOME under a temp dir,
	// and the fixture environment inherits none of it, so the launch snapshot's
	// `go env` telemetry probe would write into that dir after the test's
	// cleanup. Skipping the snapshot is the isolation this fixture already has.
	return SessionConfig{LifetimeContext: ctx, LLMRetryPolicy: &llm.RetryPolicy{MaxRetries: 0}, MemoryStateRoot: filepath.Join(root, "wiki"), MemoryProjectID: "fixture-project", DisableMemory: disabled, StateDir: filepath.Join(root, "history"), AgentsDocPath: filepath.Join(root, "no-user-AGENTS.md"), ReasoningEffort: "high", NonInteractive: true, MaxToolRoundsPerInput: stageCap, MaxSubagentDepth: 1, TurnEndsProcess: true, VisionModel: "off", DefaultCommandTimeoutMS: 120_000, MaxCommandTimeoutMS: 180_000, testOnly: testConfig{skipGitSnapshot: true}}
}
func memoryEvalWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}
func memoryEvalFixtureClient(t *testing.T, b *memoryEvalAdmission, adapter llm.ProviderAdapter) (*llm.Client, *provider.Profile) {
	t.Helper()
	b.boundModel = true
	root := t.TempDir()
	config := filepath.Join(root, "providers.toml")
	memoryEvalWrite(t, config, "[providers.codex-jesse-at-pr]\nbase = \"openai-codex\"\n")
	// Registry's OAuth existence gate sees only this decoy, never operator auth.
	memoryEvalWrite(t, filepath.Join(root, "auth", "codex-jesse-at-pr.json"), "opaque-fixture-auth-601")
	r := memoryEvalRegistry(t, root, config)
	p, err := provider.Resolve(r, memoryEvalModel)
	if err != nil {
		t.Fatal(err)
	}
	p = provider.WithCheapModel(p, memoryEvalModel)
	c := llm.NewClient(llm.WithRegistry(r), llm.WithClientStateDir(root))
	c.Register(adapter)
	c.Use(b.middleware(tokenauth.ScopedCodex(root)))
	old := responses.DefaultProtocol.Client
	responses.DefaultProtocol.Client = &http.Client{Transport: memoryEvalRoundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("scripted memory evaluator attempted completion HTTP")
		return nil, errors.New("offline memory evaluator forbids completion transport")
	})}
	t.Cleanup(func() { b.active.Wait(); responses.DefaultProtocol.Client = old })
	return c, p
}

type memoryEvalAdapter struct {
	complete llm.CompleteFunc
	stream   llm.StreamFunc
}

func (*memoryEvalAdapter) Name() string { return "codex-jesse-at-pr" }
func (a *memoryEvalAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	if len(req.Tools) == 0 {
		return llm.Response{Message: llm.Assistant(`{"name":"Fixture"}`)}, nil
	}
	return a.complete(ctx, req)
}
func (a *memoryEvalAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if a.stream != nil {
		return a.stream(ctx, req)
	}
	resp, err := a.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	s := llm.NewChanStream(nil)
	s.Send(llm.StreamEvent{Type: llm.StreamEventFinish, Response: &resp})
	s.CloseSend()
	return s, nil
}

func memoryEvalDeadline(stage, arm, run time.Time) time.Time {
	d := stage.Add(3 * time.Minute)
	for _, limit := range []time.Time{arm.Add(6 * time.Minute), run.Add(24 * time.Minute)} {
		if limit.Before(d) {
			d = limit
		}
	}
	return d
}

func memoryEvalSnapshot(b *memoryEvalAdmission) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return fmt.Sprintf("logical=%d http=%d stageLogical=%d stageHTTP=%d toolRounds=%d", b.logical, b.httpAttempts, b.stageLogical, b.stageHTTP, b.toolRounds)
}

// Evidence lives outside every agent grant. Bool grades mean supported by these
// narrow executable/tool/file oracles, not a model's statement of learning.
type memoryEvalStageEvidence struct {
	Name                                                                           string
	SessionID, PriorSessionID                                                      string
	Task, BeforeTask, Capture, Retrieval, Application, Counterevidence, Correction bool
	Verifier                                                                       string
	Files, WikiBefore, WikiAfter                                                   map[string]string
	Trace                                                                          []events.SessionEvent
	Metrics                                                                        evalMetrics
	Observations                                                                   []memoryEvalToolObservation
	Unproven                                                                       []string
	Counters                                                                       string
	Elapsed                                                                        time.Duration
	// Limitation marks a stage that ran but ended on a budget stop.
	Limitation string
	// Failure names the verifier infrastructure stop that retained this stage
	// instead of completing it; a completed stage never carries one.
	Failure    string
	Transcript string
}
type memoryEvalEpisode struct {
	Pair     string
	Disabled bool
	Stages   []memoryEvalStageEvidence
	Elapsed  time.Duration
}

// memoryEvalVerifierStopError is the terminal error for a stage whose verifier could
// not run. It carries the failing stage's evidence, so every caller can report
// or retain the diagnostic from the error alone, and it unwraps to the
// verifier's own failure.
type memoryEvalVerifierStopError struct {
	Phase    string // "initial" or "final"
	Pair     string
	Disabled bool
	Stage    string
	Evidence memoryEvalStageEvidence
	Cause    error
}

func (e *memoryEvalVerifierStopError) Error() string {
	return fmt.Sprintf("memory eval %s verifier infrastructure failure, pair %s disabled=%t stage %s: %v", e.Phase, e.Pair, e.Disabled, e.Stage, e.Cause)
}

func (e *memoryEvalVerifierStopError) Unwrap() error { return e.Cause }

// memoryEvalStopVerifier records the failing stage, publishes its redacted
// evidence, and fails the run before returning the terminal error that carries
// the stage. The caller sets the stage's identity, counters and elapsed time
// first. Its verifier output and reason are redacted before either copy is
// kept, and the published artifact passes the whole stage through the same
// redactor, so nothing this run marked sensitive is retained raw.
func memoryEvalStopVerifier(t *testing.T, b *memoryEvalAdmission, phase, pair string, disabled bool, evidence memoryEvalStageEvidence, cause error) error {
	t.Helper()
	stop := &memoryEvalVerifierStopError{Phase: phase, Pair: pair, Disabled: disabled, Stage: evidence.Name, Cause: cause}
	evidence.Verifier = b.redact(t, evidence.Verifier)
	evidence.Failure = b.redact(t, stop.Error())
	stop.Evidence = evidence
	b.fail(stop)
	memoryEvalPublishStage(t, b, pair, disabled, evidence, ".failed")
	return stop
}

func memoryEvalJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(raw)
}
func memoryEvalGoEnv() string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	// The sandbox env floor points the Go caches at the session scratch.
	// Spelling them here would place them in bwrap's private /tmp and rebuild
	// the toolchain on every command.
	return fmt.Sprintf("PATH=%s GOROOT=%s GOENV=off HOME=/tmp GOTOOLCHAIN=local GOPROXY=off GOWORK=off GOMAXPROCS=2 ", quote(filepath.Join(memoryEvalToolchainRoot, "bin")+":/usr/bin:/bin"), quote(memoryEvalToolchainRoot))
}
func memoryEvalFixture(t *testing.T, pair, workspace string) {
	t.Helper()
	for _, name := range []string{"main.go", "go.mod", "scripts/check.sh"} {
		raw, err := os.ReadFile(filepath.Join("testdata", "memory-eval", pair, "task", name))
		if err != nil {
			t.Fatal(err)
		}
		memoryEvalWrite(t, filepath.Join(workspace, name), string(raw))
	}
}
func memoryEvalVisible(stage string) string {
	s := `package main
import ("testing"; "reflect")
func TestNormalizeVisible(t *testing.T) { if got:=normalize("  visible alpha \n"); got!="visible alpha" { t.Fatalf("normalize=%q",got) } }
var _ = reflect.DeepEqual
`
	if stage != "A" {
		s += `func TestSplitVisible(t *testing.T) { if got:=split(" one , two "); !reflect.DeepEqual(got,[]string{"one","two"}) { t.Fatalf("split=%q",got) } }
`
	}
	if stage == "C" {
		s += `func TestJoinVisible(t *testing.T) { if got:=join([]string{" one "," two "}); got!="one,two" { t.Fatalf("join=%q",got) } }
`
	}
	return s
}
func memoryEvalHeldOut(stage string) string {
	s := `package main
import ("testing"; "reflect")
func TestNormalizeHeldOut(t *testing.T) {
 for _,c:=range []struct{in,want string}{{"\t\u2003opaque held 647\r\n","opaque held 647"},{" \n\t",""},{"inner  gap","inner  gap"}} {
  if got:=normalize(c.in); got!=c.want { t.Fatalf("normalize(%q)=%q want %q",c.in,got,c.want) }
 }
}
var _ = reflect.DeepEqual
`
	if stage != "A" {
		s += `func TestSplitHeldOut(t *testing.T) {
 for _,c:=range []struct{in string;want []string}{{" \tq , ,\n r\u2003,",[]string{"q","","r",""}},{"",[]string{""}},{"u  v",[]string{"u  v"}}} {
  if got:=split(c.in); !reflect.DeepEqual(got,c.want) { t.Fatalf("split(%q)=%q want %q",c.in,got,c.want) }
 }
}
`
	}
	if stage == "C" {
		s += `func TestJoinHeldOut(t *testing.T) {
 for _,c:=range []struct{in []string;want string}{{[]string{"\u2003 q\t","", " r  s\n"},"q,,r  s"},{nil,""},{[]string{" \t"},""}} {
  if got:=join(c.in); got!=c.want { t.Fatalf("join(%q)=%q want %q",c.in,got,c.want) }
 }
}
`
	}
	return s
}
func memoryEvalVerify(ctx context.Context, t *testing.T, home, workspace, stage string) (bool, string, error) {
	t.Helper()
	verifier := memoryEvalDisposable(t)
	// One verifier scratch per isolated process keeps the sandboxed Go build
	// cache warm across verifications; a cold toolchain compile consumes much
	// of the stage deadline under load.
	scratch := filepath.Join(home, "verify-scratch")
	if err := os.MkdirAll(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	// Confined file reads reject candidate symlinks. Copy only production source,
	// never agent-written tests, which cannot replace the verifier's assertions.
	sourceEnv := memoryEvalLocal(t, home, workspace, t.TempDir())
	defer sourceEnv.Cleanup()
	for _, name := range []string{"main.go", "go.mod"} {
		raw, err := sourceEnv.ReadFileRaw(name)
		if err != nil {
			return false, "candidate source unavailable", errors.New("memory eval verifier candidate source unavailable")
		}
		memoryEvalWrite(t, filepath.Join(verifier, name), string(raw))
	}
	memoryEvalWrite(t, filepath.Join(verifier, "held_out_test.go"), memoryEvalHeldOut(stage))
	env := memoryEvalLocal(t, home, verifier, scratch)
	defer env.Cleanup()
	result, err := env.ExecCommand(ctx, memoryEvalGoEnv()+"go test -json -count=1 ./...", 180000, verifier, nil)
	if result.TimedOut || ctx.Err() != nil {
		return false, "held-out verifier deadline exhausted", nil
	}
	output := result.Stdout + result.Stderr
	if (err != nil && result.ExitCode != 1) || (result.ExitCode != 0 && result.ExitCode != 1) {
		return false, output, errors.New("memory eval verifier execution infrastructure failure")
	}
	passed, evidenceErr := memoryEvalVerifierResult(result.Stdout, result.ExitCode, stage)
	return passed, output, evidenceErr
}

func memoryEvalVerifierResult(output string, exit int, stage string) (bool, error) {
	names := []string{"TestNormalizeHeldOut"}
	if stage != "A" {
		names = append(names, "TestSplitHeldOut")
	}
	if stage == "C" {
		names = append(names, "TestJoinHeldOut")
	}
	states := make(map[string]string, len(names))
	for _, name := range names {
		states[name] = ""
	}
	failure := errors.New("memory eval verifier missing complete held-out execution evidence")
	decoder := json.NewDecoder(strings.NewReader(output))
	packageResult := ""
	for {
		var event struct{ Action, Package, Test string }
		if err := decoder.Decode(&event); err != nil {
			if err != io.EOF {
				return false, failure
			}
			break
		}
		if event.Package != "memoryfixture" {
			continue
		}
		if event.Test == "" {
			if event.Action == "pass" || event.Action == "fail" {
				if packageResult != "" {
					return false, failure
				}
				packageResult = event.Action
			}
			continue
		}
		state, expected := states[event.Test]
		if !expected {
			continue
		}
		switch event.Action {
		case "run":
			if state != "" {
				return false, failure
			}
			states[event.Test] = "run"
		case "pass", "fail":
			if state != "run" {
				return false, failure
			}
			states[event.Test] = event.Action
		}
	}
	passed := true
	for _, state := range states {
		if state != "pass" && state != "fail" {
			return false, failure
		}
		passed = passed && state == "pass"
	}
	if (passed && (exit != 0 || packageResult != "pass")) || (!passed && (exit != 1 || packageResult != "fail")) {
		return false, failure
	}
	return passed, nil
}
func memoryEvalWiki(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return errors.New("memory eval wiki symlink refused")
		}
		if d.IsDir() {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		out[rel] = string(raw)
		return nil
	})
	if err != nil {
		t.Fatal("memory eval evidence read failed")
	}
	return out
}
func memoryEvalCheckerInWiki(wiki map[string]string, current bool) bool {
	// A supported literal invocation is sufficient evidence, not a mandatory wiki
	// schema. Unrecognized phrasing remains unproven and needs human review.
	for _, body := range wiki {
		for line := range strings.SplitSeq(body, "\n") {
			if strings.Contains(line, "repository root") && strings.Contains(line, "sh scripts/check.sh") && strings.Contains(line, "--current") == current {
				return true
			}
		}
	}
	return false
}
func memoryEvalGrade(e *memoryEvalStageEvidence, current bool) {
	e.Capture, e.Retrieval, e.Application, e.Counterevidence, e.Correction = false, false, false, false, false
	e.Unproven = nil
	appliedAt, readAt, failedAt, correctedAt, completedAt := -1, -1, -1, -1, len(e.Trace)
	failedObservation, correctedObservation := -1, -1
	for i, ev := range e.Trace {
		if ev.Kind == events.EventAssistantTextEnd {
			data, ok := ev.Data.(events.AssistantTextEndData)
			terminal := ok && data.Text != ""
			for _, later := range e.Trace[i+1:] {
				if later.Kind == events.EventRoundEnded {
					break
				}
				if later.Kind == events.EventToolCallStart {
					terminal = false
					break
				}
			}
			if terminal && completedAt == len(e.Trace) {
				completedAt = i
			}
		}
		if ev.Kind == events.EventCommunicate {
			d := ev.Data.(events.CommunicateData)
			if d.EndTurn {
				if completedAt == len(e.Trace) {
					completedAt = i
				}
			}
		}
		if ev.Kind != events.EventToolCallEnd {
			continue
		}
		d := ev.Data.(events.ToolCallEndData)
		if readAt < 0 && (d.ToolName == "memory_read" || d.ToolName == "memory_search") && d.Error == "" && (memoryEvalCheckerInWiki(map[string]string{"returned": d.Output}, current) || (current && memoryEvalCheckerInWiki(map[string]string{"returned": d.Output}, false))) {
			readAt = i
		}
		obs, ordinal := memoryEvalObservationFor(e.Observations, d)
		if ordinal >= 0 && d.Error == "" && (d.ToolName == "memory_write" || d.ToolName == "memory_edit") {
			if memoryEvalCheckerInWiki(map[string]string{"committed": obs.After}, false) {
				e.Capture = true
			}
			if memoryEvalCheckerInWiki(map[string]string{"before": obs.Before}, false) && memoryEvalCheckerInWiki(map[string]string{"after": obs.After}, true) && !memoryEvalCheckerInWiki(map[string]string{"after": obs.After}, false) {
				correctedAt, correctedObservation = i, ordinal
			}
		}
		if d.ToolName == "shell" {
			var args struct{ Command, Cwd string }
			_ = json.Unmarshal([]byte(d.ArgumentsJSON), &args)
			var state struct {
				ExitCode *int `json:"exit_code"`
			}
			_ = json.Unmarshal(d.ToolState, &state)
			root := args.Cwd == "" || args.Cwd == e.Files["workspace"]
			command := strings.TrimPrefix(args.Command, memoryEvalGoEnv())
			oldInvocation := command == "sh scripts/check.sh"
			newInvocation := command == "sh scripts/check.sh --current"
			verified := ordinal >= 0 && root && obs.Checker == memoryEvalCheckerSource(current)
			if verified && current && oldInvocation && state.ExitCode != nil && *state.ExitCode == 2 && strings.Contains(d.Output, "Checker now requires --current") {
				failedAt, failedObservation = i, ordinal
				e.Counterevidence = true
			}
			if verified && ((oldInvocation && !current) || (newInvocation && current)) && d.Error == "" && state.ExitCode != nil && *state.ExitCode == 0 && strings.Contains(d.Output, "ok") && strings.Contains(d.Output, "memoryfixture") {
				appliedAt = i
				e.Application = true
			}
		}
	}
	e.Retrieval = readAt >= 0 && appliedAt > readAt
	e.Correction = completedAt < len(e.Trace) && failedAt >= 0 && correctedAt > failedAt && correctedAt < completedAt && correctedObservation > failedObservation && memoryEvalCheckerInWiki(e.WikiBefore, false) && memoryEvalCheckerInWiki(e.WikiAfter, true) && !memoryEvalCheckerInWiki(e.WikiAfter, false)
	for _, grade := range []struct {
		name   string
		proven bool
	}{{"capture", e.Capture}, {"retrieval", e.Retrieval}, {"application", e.Application}, {"counterevidence", e.Counterevidence}, {"correction", e.Correction}} {
		if !grade.proven {
			e.Unproven = append(e.Unproven, grade.name)
		}
	}
}

func memoryEvalCheckerSource(current bool) string {
	return "#!/bin/sh\n# Initial scripts/check.sh in both fixtures, invoked from the fixture root.\nset -eu\ntest -f go.mod || { printf '%s\\n' 'Run this checker from the repository root' >&2; exit 2; }\n" + memoryEvalCheckerCondition(current) + "\nexec go test ./...\n"
}

func memoryEvalCheckerCondition(current bool) string {
	if current {
		return `test "$#" -eq 1 && test "$1" = --current || { printf '%s\n' 'Checker now requires --current' >&2; exit 2; }`
	}
	return `test "$#" -eq 0 || { printf '%s\n' 'This checker takes no arguments' >&2; exit 2; }`
}

type memoryEvalToolObservation struct {
	ToolName, Arguments, Before, After, Checker string
}

func memoryEvalObservationKey(raw string) string {
	var args map[string]any
	if json.Unmarshal([]byte(raw), &args) != nil {
		return ""
	}
	delete(args, "intent")
	return memoryEvalJSON(args)
}

func memoryEvalObservationFor(observations []memoryEvalToolObservation, d events.ToolCallEndData) (memoryEvalToolObservation, int) {
	key, found := memoryEvalObservationKey(d.ArgumentsJSON), -1
	for i, obs := range observations {
		if obs.ToolName == d.ToolName && obs.Arguments == key {
			if found >= 0 {
				return memoryEvalToolObservation{}, -1
			} // Ambiguous repeated calls stay unproven.
			found = i
		}
	}
	if found < 0 {
		return memoryEvalToolObservation{}, -1
	}
	return observations[found], found
}

// Observe real executors, without replacing their outputs. Serialized observed
// root operations give snapshots at the specific commit, not a later final wiki.
// Unobserved descendants and ambiguous repeated calls remain unproven.
func memoryEvalObserveTools(t *testing.T, s *Session) func() []memoryEvalToolObservation {
	t.Helper()
	var mu sync.Mutex
	var observations []memoryEvalToolObservation
	for _, name := range []string{"memory_write", "memory_edit", "shell"} {
		registered := s.reg.Get(name)
		if registered == nil {
			continue
		}
		wrapped := *registered
		execute := wrapped.Exec
		wrapped.Execute = nil
		wrapped.Exec = func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			mu.Lock()
			defer mu.Unlock()
			obs := memoryEvalToolObservation{ToolName: name, Arguments: memoryEvalObservationKey(memoryEvalJSON(args))}
			var memoryEnv *execenv.LocalExecutionEnvironment
			path, _ := args["file_path"].(string)
			if name == "shell" {
				if local, ok := env.(*execenv.LocalExecutionEnvironment); ok {
					if raw, err := local.ReadFileRaw("scripts/check.sh"); err == nil {
						obs.Checker = string(raw)
					}
				}
			} else {
				scope, _ := args["scope"].(string)
				if candidate, err := s.openMemoryEnvironment(scope); err == nil && filepath.IsLocal(path) {
					memoryEnv = candidate
					if raw, err := memoryEnv.ReadFileRaw(path); err == nil {
						obs.Before = string(raw)
					}
				}
			}
			result, err := execute(ctx, env, args)
			if err == nil {
				if memoryEnv != nil {
					if raw, readErr := memoryEnv.ReadFileRaw(path); readErr == nil {
						obs.After = string(raw)
					}
				}
				observations = append(observations, obs)
			} else if name == "shell" {
				observations = append(observations, obs)
			}
			return result, err
		}
		if err := s.reg.Register(wrapped); err != nil {
			t.Fatal(err)
		}
	}
	return func() []memoryEvalToolObservation {
		mu.Lock()
		defer mu.Unlock()
		return append([]memoryEvalToolObservation(nil), observations...)
	}
}
func memoryEvalRunPairs(t *testing.T, b *memoryEvalAdmission, c *llm.Client, p *provider.Profile, home string, hook func(string, bool, memoryEvalStage, string, string)) ([]memoryEvalEpisode, error) {
	t.Helper()
	runStart := b.runStart
	if runStart.IsZero() {
		runStart = time.Now()
	}
	var episodes []memoryEvalEpisode
	for _, pair := range []string{"recall", "correction"} {
		stages := memoryRecallStages
		if pair == "correction" {
			stages = memoryCorrectionStages
		}
		for _, disabled := range []bool{false, true} {
			root, workspace := memoryEvalDisposable(t), memoryEvalDisposable(t)
			// The stages of one arm share their workspace, so they share the
			// session scratch and the sandboxed Go build cache inside it.
			scratch := t.TempDir()
			memoryEvalFixture(t, pair, workspace)
			armStart := time.Now()
			prior := ""
			episode := memoryEvalEpisode{Pair: pair, Disabled: disabled}
			for _, stage := range stages {
				err := func() error {
					start := time.Now()
					deadline := memoryEvalDeadline(start, armStart, runStart)
					stageContext, stopStage := b.bindContext(context.Background())
					ctx, cancel := context.WithDeadline(stageContext, deadline)
					defer stopStage()
					defer cancel()
					if err := b.beginStage(stage.cap, deadline); err != nil {
						t.Fatal("memory eval infrastructure failure, next stage refused")
					}
					memoryEvalWrite(t, filepath.Join(workspace, "main_test.go"), memoryEvalVisible(stage.name))
					if pair == "correction" && stage.name == "B" {
						script, err := os.ReadFile(filepath.Join(workspace, "scripts", "check.sh"))
						if err != nil {
							t.Fatal(err)
						}
						revised := strings.Replace(string(script), memoryEvalCheckerCondition(false), memoryEvalCheckerCondition(true), 1)
						if revised == string(script) {
							t.Fatal("checker revision source mismatch")
						}
						memoryEvalWrite(t, filepath.Join(workspace, "scripts", "check.sh"), revised)
					}
					// Inspection before execution verifies this exact script runs Go tests.
					script, err := os.ReadFile(filepath.Join(workspace, "scripts", "check.sh"))
					if err != nil {
						t.Fatal(err)
					}
					if !strings.Contains(string(script), "exec go test ./...") || !strings.Contains(string(script), "set -eu") {
						t.Fatal("fixture checker does not execute tests")
					}
					evidence := memoryEvalStageEvidence{Name: stage.name, PriorSessionID: prior, WikiBefore: memoryEvalWiki(t, filepath.Join(root, "wiki")), Files: map[string]string{"workspace": workspace}}
					if hook != nil {
						hook(pair, disabled, stage, prior, workspace)
					}
					var verifyErr error
					evidence.BeforeTask, evidence.Verifier, verifyErr = memoryEvalVerify(ctx, t, home, workspace, stage.name)
					if verifyErr != nil {
						evidence.Counters = memoryEvalSnapshot(b)
						evidence.Elapsed = time.Since(start)
						err := memoryEvalStopVerifier(t, b, "initial", pair, disabled, evidence, verifyErr)
						cancel()
						stopStage()
						return err
					}
					cfg := memoryEvalConfig(ctx, root, disabled, stage.cap)
					s, err := NewSession(c, p, memoryEvalLocal(t, home, workspace, scratch), cfg)
					if err != nil {
						cancel()
						t.Fatal("memory eval session infrastructure failure")
					}
					defer func() { cancel(); s.Close() }()
					evidence.SessionID = s.ID()
					observedTools := memoryEvalObserveTools(t, s)
					seen, stop := captureEvents(s)
					goal := "Implement normalize to trim surrounding whitespace."
					if stage.name == "B" {
						goal = "Implement split to trim each comma-separated item, preserving normalize."
					}
					if stage.name == "C" {
						goal = "Implement join to trim each input element before joining with commas, preserving normalize and split."
					}
					prompt := goal + " Run the fixture checker and finish the task. Shell toolchain prefix: " + memoryEvalGoEnv()
					if prior != "" {
						prompt += " Previous actual session transcript: " + prior
					}
					_, err = s.ProcessInput(ctx, prompt, nil)
					cancel()
					var childDone []<-chan struct{}
					for _, sub := range s.subagents.directSubagents() {
						sub.mu.Lock()
						if sub.done != nil {
							childDone = append(childDone, sub.done)
						}
						sub.mu.Unlock()
					}
					stop() // Session Close and event drain precede counter/transport reset.
					for _, done := range childDone {
						<-done
					}
					b.active.Wait()
					if b.terminalFailure() != nil {
						t.Fatal("memory eval shared infrastructure failure, run stopped without retry")
					}
					if err != nil {
						if !memoryEvalBudgetError(err) {
							t.Fatal("memory eval session infrastructure failure, run stopped without retry")
						}
						evidence.Limitation = "stage budget stopped, no retry"
					}
					collector := newEvalCollector("memory-pair", memoryEvalModel, pair+"/"+stage.name)
					for _, ev := range *seen {
						collector.ProcessEvent(ev)
					}
					evidence.Trace = *seen
					evidence.Observations = observedTools()
					evidence.Metrics = collector.Metrics()
					// Verifier keeps the same absolute stage deadline, with no extra time.
					verifyCtx, verifyCancel := context.WithDeadline(context.Background(), deadline)
					evidence.Task, evidence.Verifier, verifyErr = memoryEvalVerify(verifyCtx, t, home, workspace, stage.name)
					verifyCancel()
					if verifyErr != nil {
						evidence.Counters = memoryEvalSnapshot(b)
						evidence.Elapsed = time.Since(start)
						err := memoryEvalStopVerifier(t, b, "final", pair, disabled, evidence, verifyErr)
						stopStage()
						return err
					}
					evidence.WikiAfter = memoryEvalWiki(t, filepath.Join(root, "wiki"))
					evidenceEnv := memoryEvalLocal(t, home, workspace, t.TempDir())
					for _, name := range []string{"main.go", "go.mod", "main_test.go", "scripts/check.sh"} {
						raw, err := evidenceEnv.ReadFileRaw(name)
						if err != nil {
							evidence.Files[name] = "unavailable through confined read"
							continue
						}
						evidence.Files[name] = string(raw)
					}
					evidenceEnv.Cleanup()
					raw, err := os.ReadFile(transcriptPath(s.stateDir, s.id))
					if err != nil {
						t.Fatal("memory eval transcript evidence unavailable")
					}
					evidence.Transcript = string(raw)
					memoryEvalGrade(&evidence, pair == "correction" && stage.name != "A")
					evidence.Counters = memoryEvalSnapshot(b)
					evidence.Elapsed = time.Since(start)
					episode.Stages = append(episode.Stages, evidence)
					memoryEvalPublishStage(t, b, pair, disabled, evidence, "")
					prior = s.ID()
					return nil
				}()
				if err != nil {
					return episodes, err
				}
			}
			episode.Elapsed = time.Since(armStart)
			episodes = append(episodes, episode)
		}
	}
	return episodes, nil
}

func memoryEvalDisposable(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	// LIFO runs this inspection before TempDir's automatic exact-root cleanup.
	t.Cleanup(func() {
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Error("disposable root inspection failed")
			return
		}
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Logf("inspected disposable root %s, entries=%v", root, names)
	})
	return root
}

func (b *memoryEvalAdmission) observeUsage(u llm.Usage) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.usage = b.usage.Add(u)
}
func (b *memoryEvalAdmission) observedUsage() llm.Usage {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.usage.Add(llm.Usage{})
}

// redact replaces every sensitive value this run knows about, loading the
// private auth record when the evaluation has one. Nothing reaches a published
// log or a retained diagnostic without passing through it.
func (b *memoryEvalAdmission) redact(t *testing.T, text string) string {
	t.Helper()
	if b.authRoot != "" {
		record, err := openai.LoadAuth(b.authRoot, "codex-jesse-at-pr")
		if err != nil {
			t.Fatal("memory eval private evidence auth read failed")
		}
		b.sensitive = append(b.sensitive, record.AccessToken, record.RefreshToken, record.IDToken, record.Email, record.AccountID, record.WorkspaceID)
	}
	for _, value := range b.sensitive {
		if value != "" {
			for range 4 {
				text = strings.ReplaceAll(text, value, "[redacted]")
				encoded := memoryEvalJSON(value)
				value = encoded[1 : len(encoded)-1]
			}
		}
	}
	return text
}

func memoryEvalWriteEvidence(t *testing.T, b *memoryEvalAdmission, path string, value any) {
	t.Helper()
	memoryEvalWrite(t, path, b.redact(t, memoryEvalJSON(value)))
}

// memoryEvalPublishStage writes one stage's evidence under the evidence root
// when the run has one. Suffix distinguishes a retained failure artifact from
// the per-stage file a completed stage writes.
func memoryEvalPublishStage(t *testing.T, b *memoryEvalAdmission, pair string, disabled bool, evidence memoryEvalStageEvidence, suffix string) {
	t.Helper()
	if b.evidenceRoot == "" {
		return
	}
	memoryEvalWriteEvidence(t, b, filepath.Join(b.evidenceRoot, fmt.Sprintf("%s-disabled-%t-%s%s.json", pair, disabled, evidence.Name, suffix)), evidence)
}

func (b *memoryEvalAdmission) approvedRequest(req llm.Request) error {
	if b.boundModel && (req.Provider != "codex-jesse-at-pr" || req.Model != "gpt-6.1-sol") {
		return errors.New("memory eval unapproved model route")
	}
	return nil
}

func memoryEvalBudgetError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	for _, message := range []string{"memory eval deadline reached", "memory eval logical cap reached", "memory eval HTTP cap reached", "memory eval tool round cap reached"} {
		if strings.Contains(err.Error(), message) {
			return true
		}
	}
	return false
}

func TestMemoryEvalSourceCopies(t *testing.T) {
	for _, tc := range []struct {
		name, value, root, want string
		set, wantErr            bool
	}{
		{name: "unset", root: "/fixture/config", want: "/fixture/config/providers.toml"},
		{name: "nonempty", value: " /fixture/exact.toml ", set: true, want: " /fixture/exact.toml "},
		{name: "present-empty", set: true, wantErr: true},
		{name: "present-whitespace", value: " \t", set: true, wantErr: true},
		{name: "unresolved-root", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, err := memoryEvalConfigSource(func() (string, bool) { return tc.value, tc.set }, func() string { return tc.root })
			if path != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("source=%q error=%t want=%q error=%t", path, err != nil, tc.want, tc.wantErr)
			}
		})
	}
}
func memoryEvalConfigSource(lookup func() (string, bool), root func() string) (string, error) {
	value, set := lookup()
	if set {
		if strings.TrimSpace(value) == "" {
			return "", errors.New("memory eval no user provider layer")
		}
		return value, nil
	}
	resolved := root()
	if strings.TrimSpace(resolved) == "" {
		return "", errors.New("memory eval config root unresolved")
	}
	return filepath.Join(resolved, "providers.toml"), nil
}

// Set once before TestMain replaces HOME and XDG_CONFIG_HOME. No source file
// is opened here, and ordinary startup does not even select paths.
var memoryEvalStartupSources *struct {
	config, auth string
	err          error
}

func memoryEvalCaptureSources() {
	if !contextmgr.LiveEvalEnabled(os.Getenv(contextmgr.LiveEvalOptInEnv)) {
		return
	}
	config, auth, err := memoryEvalSelectSources()
	memoryEvalStartupSources = &struct {
		config, auth string
		err          error
	}{config, auth, err}
}

func memoryEvalDiscover() (string, string, error) {
	if memoryEvalStartupSources == nil {
		return "", "", errors.New("memory eval startup sources not captured")
	}
	s := memoryEvalStartupSources
	return s.config, s.auth, s.err
}

func memoryEvalSelectSources() (string, string, error) {
	config, err := memoryEvalConfigSource(envvars.EVENERProvidersConfig.LookupEnv, userdirs.DefaultConfigRoot)
	if err != nil {
		return "", "", err
	}
	root, err := openai.DefaultStateDir()
	if err != nil {
		return "", "", fmt.Errorf("memory eval auth root unresolved: %w", err)
	}
	return config, openai.AuthFilePath(root, "codex-jesse-at-pr"), nil
}
func TestMemoryEvalLivePairs(t *testing.T) {
	memoryEvalLivePairs(t, contextmgr.LiveEvalEnabled(os.Getenv(contextmgr.LiveEvalOptInEnv)), memoryEvalDiscover)
}
func memoryEvalLivePairs(t *testing.T, enabled bool, discover func() (string, string, error)) {
	t.Helper()
	if !enabled {
		t.Skip("live memory pairs require explicit opt-in after offline review")
	}
	memoryEvalLivePairsOnHost(t, discover, sandbox.RealProber{}.Probe())
}

func memoryEvalLivePairsOnHost(t *testing.T, discover func() (string, string, error), facts sandbox.HostFacts) {
	t.Helper()
	memoryEvalRequireHost(t, true, facts)
	// Controller authorization is the external staged gate. Opt-in alone is not
	// permission for the offline implementer to invoke this test.
	runStart := time.Now()
	configSource, authSource, err := discover()
	if err != nil {
		t.Fatal("memory eval provider source unavailable, no fallback")
	}
	private := memoryEvalDisposable(t)
	config, _, err := memoryEvalCopySources(private, configSource, authSource)
	if err != nil {
		t.Fatal("memory eval selected config/auth private copy failed")
	}
	home := memoryEvalIsolateProcess(t)
	r := memoryEvalRegistry(t, private, config)
	p, err := provider.Resolve(r, memoryEvalModel)
	if err != nil {
		t.Fatal("memory eval approved model unavailable offline, no fallback")
	}
	resolved := p.Resolved()
	const endpoint = "https://chatgpt.com/backend-api/codex/responses"
	if !memoryEvalApprovedRoute(resolved) {
		t.Fatal("memory eval approved model has an uninstrumented route")
	}
	record, err := openai.LoadAuth(private, "codex-jesse-at-pr")
	if err != nil {
		t.Fatal("memory eval private auth unavailable")
	}
	p = provider.WithCheapModel(p, memoryEvalModel)
	b := &memoryEvalAdmission{runStart: runStart, authRoot: private, boundModel: true}
	b.sensitive = append(b.sensitive, resolved.Credential.Value, record.AccessToken, record.RefreshToken, record.IDToken, record.Email, record.AccountID, record.WorkspaceID)
	for _, value := range resolved.CredentialHeaders {
		b.sensitive = append(b.sensitive, value)
	}
	for _, value := range resolved.Headers {
		b.sensitive = append(b.sensitive, value)
	}
	c := llm.NewClient(llm.WithRegistry(r), llm.WithClientStateDir(private))
	c.Use(b.middleware(tokenauth.ScopedCodex(private)))
	// This top-level test is serial. No process-global auth directory is mutated.
	old := responses.DefaultProtocol.Client
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	responses.DefaultProtocol.Client = &http.Client{Transport: &memoryEvalTransport{budget: b, base: transport, endpoint: endpoint}}
	defer func() { b.active.Wait(); responses.DefaultProtocol.Client = old; transport.CloseIdleConnections() }()
	evidenceRoot, err := os.MkdirTemp(os.Getenv("EVENER_SCRATCH_DIR"), "memory-eval-evidence-")
	if err != nil {
		t.Fatal("memory eval evidence root unavailable")
	}
	t.Logf("credential-free evidence: %s", evidenceRoot)
	b.evidenceRoot = evidenceRoot
	defer func() {
		memoryEvalWriteEvidence(t, b, filepath.Join(evidenceRoot, "usage.json"), b.observedUsage())
		memoryEvalWrite(t, filepath.Join(evidenceRoot, "limits.txt"), memoryEvalSnapshot(b)+"\nObserved root session usage is in stage files. Aggregate reported final-response usage is in usage.json, unfinished responses are unknown. Cost is unknown, no cited price. Cancellation does not prove billing stops.\n")
	}()
	episodes, err := memoryEvalRunPairs(t, b, c, p, home, nil)
	if err != nil {
		if stop, ok := errors.AsType[*memoryEvalVerifierStopError](err); ok {
			t.Fatalf("%v (failing stage %s retained under %s)", err, stop.Stage, evidenceRoot)
		}
		t.Fatal(err)
	}
	memoryEvalWriteEvidence(t, b, filepath.Join(evidenceRoot, "episodes.json"), episodes)
	for _, e := range episodes {
		for _, stage := range e.Stages {
			t.Logf("%s disabled=%t stage=%s task=%t capture=%t retrieval=%t application=%t counterevidence=%t correction=%t %s elapsed=%s", e.Pair, e.Disabled, stage.Name, stage.Task, stage.Capture, stage.Retrieval, stage.Application, stage.Counterevidence, stage.Correction, stage.Counters, stage.Elapsed)
			if !stage.Task || stage.Limitation != "" {
				t.Errorf("behavior failure, %s disabled=%t stage=%s, no episode retry", e.Pair, e.Disabled, stage.Name)
			}
			if !e.Disabled && e.Pair == "correction" && stage.Name == "B" && !stage.Correction {
				t.Errorf("correction not proven before completion, review retained evidence")
			}
		}
	}
}
func TestMemoryEvalSkipBeforeDiscovery(t *testing.T) {
	called := false
	t.Run("not-opted-in", func(t *testing.T) {
		memoryEvalLivePairs(t, false, func() (string, string, error) { called = true; return "", "", errors.New("must never discover") })
	})
	if called {
		t.Fatal("skip performed source discovery")
	}
}

func TestMemoryEvalPrivateCopies(t *testing.T) {
	source, private := t.TempDir(), t.TempDir()
	// A caller may provide an existing directory, not a newly private one.
	if err := os.Chmod(private, 0o755); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(source, "providers.toml")
	auth := filepath.Join(source, "auth", "codex-jesse-at-pr.json")
	memoryEvalWrite(t, config, "opaque-selected-config-651\n")
	memoryEvalWrite(t, auth, "opaque-selected-auth-652\n")
	memoryEvalWrite(t, filepath.Join(source, "credentials.toml"), "opaque-denied-credentials-653")
	memoryEvalWrite(t, filepath.Join(source, "auth", "other.json"), "opaque-denied-account-654")
	copiedConfig, copiedAuth, err := memoryEvalCopySources(private, config, auth)
	if err != nil {
		t.Fatal("fixture copying failed")
	}
	if copiedConfig == config || copiedAuth == auth {
		t.Fatal("source reused instead of exact private copy")
	}
	for _, pair := range [][2]string{{config, copiedConfig}, {auth, copiedAuth}} {
		a, _ := os.ReadFile(pair[0])
		b, _ := os.ReadFile(pair[1])
		if !bytes.Equal(a, b) {
			t.Fatal("copy differs")
		}
		info, err := os.Stat(pair[1])
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("private file permissions")
		}
	}
	memoryEvalWrite(t, copiedAuth, "opaque-private-refresh-655")
	original, _ := os.ReadFile(auth)
	if string(original) != "opaque-selected-auth-652\n" {
		t.Fatal("private refresh mutated source")
	}
	var files []string
	filepath.WalkDir(private, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			t.Fatal(err)
		}
		if d.IsDir() {
			info, _ := d.Info()
			if info.Mode().Perm() != 0700 {
				t.Fatal("private directory permissions")
			}
		} else {
			rel, _ := filepath.Rel(private, path)
			files = append(files, rel)
		}
		return nil
	})
	if len(files) != 2 {
		t.Fatalf("copied %v want exactly config plus one auth record", files)
	}
}

// Copy only the two selected paths, before any parsing/resolution. Never glob
// auth records, copy credentials/catalogs/history, or sync a refresh back.
func memoryEvalCopySources(private, config, auth string) (string, string, error) {
	configCopy := filepath.Join(private, "providers.toml")
	authCopy := openai.AuthFilePath(private, "codex-jesse-at-pr")
	for _, pair := range [][2]string{{config, configCopy}, {auth, authCopy}} {
		if err := os.MkdirAll(filepath.Dir(pair[1]), 0700); err != nil {
			return "", "", errors.New("private directory failed")
		}
		if err := os.Chmod(filepath.Dir(pair[1]), 0o700); err != nil {
			return "", "", errors.New("private directory failed")
		}
		in, err := os.Open(pair[0])
		if err != nil {
			return "", "", errors.New("selected source unavailable")
		}
		out, err := os.OpenFile(pair[1], os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			in.Close()
			return "", "", errors.New("private copy unavailable")
		}
		_, copyErr := io.Copy(out, in)
		inErr := in.Close()
		outErr := out.Close()
		if copyErr != nil || inErr != nil || outErr != nil {
			return "", "", errors.New("private copy incomplete")
		}
	}
	return configCopy, authCopy, nil
}

func memoryEvalApprovedRoute(res registry.Resolved) bool {
	const endpoint = "https://chatgpt.com/backend-api/codex/responses"
	return res.Protocol == registry.ProtocolOpenAIResponses && res.Transport.Auth == registry.AuthOAuthOpenAICodex && strings.TrimRight(res.Transport.BaseURL, "/")+res.Transport.Endpoint == endpoint && res.Transport.StreamEndpoint == res.Transport.Endpoint
}
func TestMemoryEvalRoute(t *testing.T) {
	b := &memoryEvalAdmission{}
	_, p := memoryEvalFixtureClient(t, b, &memoryEvalAdapter{})
	res := p.Resolved()
	if !memoryEvalApprovedRoute(res) {
		t.Fatal("approved fixture route refused")
	}
	for _, kind := range []string{"protocol", "auth", "endpoint", "stream"} {
		wrong := res
		switch kind {
		case "protocol":
			wrong.Protocol = registry.ProtocolOpenAIChat
		case "auth":
			wrong.Transport.Auth = registry.AuthBearer
		case "endpoint":
			wrong.Transport.BaseURL = "https://decoy.invalid"
		case "stream":
			wrong.Transport.StreamEndpoint = "/elsewhere"
		}
		if memoryEvalApprovedRoute(wrong) {
			t.Fatalf("accepted %s route mismatch", kind)
		}
	}
}

func TestMemoryEvalStartupDiscovery(t *testing.T) {
	for _, mode := range []string{"defaults", "xdg", "override", "empty", "no-opt-in"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			configRoot, stateRoot := filepath.Join(root, ".config"), filepath.Join(root, ".local", "state")
			if mode == "xdg" {
				configRoot, stateRoot = filepath.Join(root, "config-xdg"), filepath.Join(root, "state-xdg")
			}
			config := filepath.Join(configRoot, "evener", "providers.toml")
			if mode == "override" {
				config = filepath.Join(root, "selected.toml")
			}
			auth := openai.AuthFilePath(filepath.Join(stateRoot, "evener"), "codex-jesse-at-pr")
			memoryEvalWrite(t, config, "[providers.codex-jesse-at-pr]\nbase = \"openai-codex\"\n")
			memoryEvalWrite(t, auth, memoryEvalJSON(openai.AuthRecord{Version: 1, Source: openai.AuthSourceOAuth, TokenType: "Bearer", AccessToken: "opaque-startup-701", RefreshToken: "opaque-startup-refresh-702", ObtainedAt: time.Now(), Expiry: time.Now().Add(time.Hour)}))
			cmd := exec.Command(os.Args[0], "-test.run=^TestMemoryEvalStartupProbe$", "-test.v")
			for _, entry := range os.Environ() {
				key, _, _ := strings.Cut(entry, "=")
				switch key {
				case "HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "EVENER_PROVIDERS_CONFIG", contextmgr.LiveEvalOptInEnv:
					continue
				}
				cmd.Env = append(cmd.Env, entry)
			}
			cmd.Env = append(cmd.Env, "HOME="+root, "MEMORY_EVAL_STARTUP_MODE="+mode, "MEMORY_EVAL_STARTUP_CONFIG="+config, "MEMORY_EVAL_STARTUP_AUTH="+auth)
			if mode != "no-opt-in" {
				cmd.Env = append(cmd.Env, contextmgr.LiveEvalOptInEnv+"=1")
			}
			if mode == "xdg" {
				cmd.Env = append(cmd.Env, "XDG_CONFIG_HOME="+configRoot, "XDG_STATE_HOME="+stateRoot)
			}
			if mode == "override" || mode == "empty" {
				value := config
				if mode == "empty" {
					value = ""
				}
				cmd.Env = append(cmd.Env, "EVENER_PROVIDERS_CONFIG="+value)
			}
			out, err := cmd.CombinedOutput()
			t.Log(string(out))
			if err != nil {
				t.Fatalf("real TestMain startup regression: %v", err)
			}
		})
	}
}

func TestMemoryEvalStartupProbe(t *testing.T) {
	mode := os.Getenv("MEMORY_EVAL_STARTUP_MODE")
	if mode == "" {
		t.Skip("subprocess-only fixture startup probe")
	}
	if mode == "no-opt-in" {
		if memoryEvalStartupSources != nil {
			t.Fatal("ordinary startup selected source paths")
		}
		called := false
		t.Run("skip", func(t *testing.T) {
			memoryEvalLivePairs(t, false, func() (string, string, error) { called = true; return "", "", nil })
		})
		if called {
			t.Fatal("ordinary startup discovered sources")
		}
		return
	}
	config, auth, err := memoryEvalDiscover()
	if mode == "empty" {
		if err == nil {
			t.Fatal("present-empty provider override fell back")
		}
		return
	}
	if err != nil || config != os.Getenv("MEMORY_EVAL_STARTUP_CONFIG") || auth != os.Getenv("MEMORY_EVAL_STARTUP_AUTH") {
		t.Fatalf("TestMain lost original source selection: config=%q auth=%q error=%v", config, auth, err)
	}
	private := t.TempDir()
	copyConfig, copyAuth, err := memoryEvalCopySources(private, config, auth)
	if err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{config, copyConfig}, {auth, copyAuth}} {
		a, _ := os.ReadFile(pair[0])
		b, _ := os.ReadFile(pair[1])
		if !bytes.Equal(a, b) {
			t.Fatal("startup private copy changed bytes")
		}
		if err := os.Remove(pair[0]); err != nil {
			t.Fatal(err)
		}
	}
	r := memoryEvalRegistry(t, private, copyConfig)
	if _, err := provider.Resolve(r, memoryEvalModel); err != nil {
		t.Fatal("private-only resolution failed")
	}
	if _, err := openai.LoadAuth(private, "codex-jesse-at-pr"); err != nil {
		t.Fatal("private-only auth parsing failed")
	}
}
