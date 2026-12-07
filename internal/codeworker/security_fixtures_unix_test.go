//go:build linux || darwin

package codeworker_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

var (
	codeworkerFixtureMu   sync.Mutex
	codeworkerFixtureRoot string

	evenerBinFixture struct {
		once sync.Once
		path string
		err  error
	}

	probeBinFixture struct {
		once sync.Once
		path string
		err  error
	}
)

func TestMain(m *testing.M) {
	code := m.Run()
	codeworkerFixtureMu.Lock()
	root := codeworkerFixtureRoot
	codeworkerFixtureRoot = ""
	codeworkerFixtureMu.Unlock()
	if root != "" {
		_ = os.RemoveAll(root)
	}
	os.Exit(code)
}

func fixtureRootDir(t *testing.T) string {
	t.Helper()
	codeworkerFixtureMu.Lock()
	defer codeworkerFixtureMu.Unlock()
	if codeworkerFixtureRoot == "" {
		dir, err := os.MkdirTemp("", "evener-codeworker-e2e-*")
		if err != nil {
			t.Fatalf("create fixture root: %v", err)
		}
		codeworkerFixtureRoot = dir
	}
	return codeworkerFixtureRoot
}

func repoRootForCodeworker(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	return root
}

func buildRealEvenerBinary(t *testing.T) string {
	t.Helper()
	root := fixtureRootDir(t)
	repoRoot := repoRootForCodeworker(t)
	evenerBinFixture.once.Do(func() {
		outPath := filepath.Join(root, "evener")
		cmd := exec.Command("go", "build", "-o", outPath, "./cmd/evener")
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			evenerBinFixture.err = fmt.Errorf("go build ./cmd/evener: %w\n%s", err, string(out))
			return
		}
		evenerBinFixture.path = outPath
	})
	if evenerBinFixture.err != nil {
		t.Fatalf("%v", evenerBinFixture.err)
	}
	return evenerBinFixture.path
}

func buildContainmentProbeBinary(t *testing.T) string {
	t.Helper()
	root := fixtureRootDir(t)
	probeBinFixture.once.Do(func() {
		srcDir := filepath.Join(root, "probe-src")
		if err := os.MkdirAll(srcDir, 0o755); err != nil {
			probeBinFixture.err = err
			return
		}
		const probeSrc = `package main

import (
	"encoding/json"
	"net"
	"os"
	"sort"
	"time"
)

type probeReport struct {
	Env              []string ` + "`json:\"env\"`" + `
	AnthropicAPIKey  string   ` + "`json:\"anthropic_api_key\"`" + `
	RootEntries      []string ` + "`json:\"root_entries\"`" + `
	SecretFileReadOK bool     ` + "`json:\"secret_file_read_ok\"`" + `
	TCPDialOK        bool     ` + "`json:\"tcp_dial_ok\"`" + `
}

func main() {
	var rep probeReport
	rep.Env = os.Environ()
	sort.Strings(rep.Env)
	rep.AnthropicAPIKey = os.Getenv("ANTHROPIC_API_KEY")
	if entries, err := os.ReadDir("/"); err == nil {
		for _, e := range entries {
			rep.RootEntries = append(rep.RootEntries, e.Name())
		}
		sort.Strings(rep.RootEntries)
	}
	if len(os.Args) > 1 {
		if _, err := os.ReadFile(os.Args[1]); err == nil {
			rep.SecretFileReadOK = true
		}
	}
	if len(os.Args) > 2 {
		if conn, err := net.DialTimeout("tcp", os.Args[2], 1500*time.Millisecond); err == nil {
			rep.TCPDialOK = true
			_ = conn.Close()
		}
	}
	_ = json.NewEncoder(os.Stdout).Encode(rep)
}
`
		mainPath := filepath.Join(srcDir, "main.go")
		if err := os.WriteFile(mainPath, []byte(probeSrc), 0o600); err != nil {
			probeBinFixture.err = err
			return
		}
		if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte("module evenerprobe\n\ngo 1.24\n"), 0o600); err != nil {
			probeBinFixture.err = err
			return
		}
		outPath := filepath.Join(root, "containment-probe")
		cmd := exec.Command("go", "build", "-o", outPath, ".")
		cmd.Dir = srcDir
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			probeBinFixture.err = fmt.Errorf("go build containment probe: %w\n%s", err, string(out))
			return
		}
		probeBinFixture.path = outPath
	})
	if probeBinFixture.err != nil {
		t.Fatalf("%v", probeBinFixture.err)
	}
	return probeBinFixture.path
}

func loadRealBootstrapJS(t *testing.T) string {
	t.Helper()
	p := filepath.Join(repoRootForCodeworker(t), "agent", "internal", "codemode", "bootstrap.js")
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read bootstrap.js: %v", err)
	}
	return string(raw)
}
