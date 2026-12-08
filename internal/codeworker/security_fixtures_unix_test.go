//go:build linux || darwin

package codeworker_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox"
)

var probeBinFixture struct {
	once sync.Once
	root string
	path string
	err  error
}

type containmentProbeReport struct {
	Env              []string `json:"env"`
	AnthropicAPIKey  string   `json:"anthropic_api_key"`
	RootEntries      []string `json:"root_entries"`
	SecretFileReadOK bool     `json:"secret_file_read_ok"`
	TCPDialOK        bool     `json:"tcp_dial_ok"`
}

func TestMain(m *testing.M) {
	code := m.Run()
	if probeBinFixture.root != "" {
		_ = os.RemoveAll(probeBinFixture.root)
	}
	os.Exit(code)
}

func buildContainmentProbeBinary(t *testing.T) string {
	t.Helper()
	probeBinFixture.once.Do(func() {
		root, err := os.MkdirTemp("", "evener-codeworker-e2e-*")
		if err != nil {
			probeBinFixture.err = fmt.Errorf("create fixture root: %w", err)
			return
		}
		probeBinFixture.root = root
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
	"slices"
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
	slices.Sort(rep.Env)
	rep.AnthropicAPIKey = os.Getenv("ANTHROPIC_API_KEY")
	if entries, err := os.ReadDir("/"); err == nil {
		for _, e := range entries {
			rep.RootEntries = append(rep.RootEntries, e.Name())
		}
		slices.Sort(rep.RootEntries)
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

// runContainmentProbe executes the static probe binary under sandbox.NewCodeWorkerWrapper
// with a planted parent credential, host secret file, and loopback TCP listener,
// asserting that none of the three are accessible inside the worker sandbox.
func runContainmentProbe(t *testing.T, facts sandbox.HostFacts) containmentProbeReport {
	t.Helper()
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-canary-secret")

	hostSecretPath := filepath.Join(t.TempDir(), "host-secret.txt")
	if err := os.WriteFile(hostSecretPath, []byte("top-secret-host-bytes"), 0o600); err != nil {
		t.Fatalf("write host secret: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback tcp: %v", err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	probeBin := buildContainmentProbeBinary(t)
	wrapper, err := sandbox.NewCodeWorkerWrapper(facts, probeBin)
	if err != nil {
		t.Fatalf("NewCodeWorkerWrapper: %v", err)
	}
	if wrapper == nil {
		t.Fatalf("expected non-nil %s code worker wrapper", facts.OS)
	}

	name, args, err := wrapper.Wrap([]string{probeBin, hostSecretPath, ln.Addr().String()})
	if err != nil {
		t.Fatalf("wrapper.Wrap: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	scrubbedEnv := []string{"GOMEMLIMIT=128MiB", "TZ=UTC"}
	handle, err := env.SpawnPipeArgv(context.Background(), name, args, scrubbedEnv)
	if err != nil {
		t.Fatalf("SpawnPipeArgv: %v", err)
	}
	_ = handle.Stdin.Close()
	stdoutBytes, readErr := io.ReadAll(handle.Stdout)
	stderrBytes, _ := io.ReadAll(handle.Stderr)
	exitCode, waitErr := handle.Wait()
	if readErr != nil || waitErr != nil || exitCode != 0 {
		t.Fatalf("probe failed: exit=%d readErr=%v waitErr=%v stderr=%q", exitCode, readErr, waitErr, string(stderrBytes))
	}

	var rep containmentProbeReport
	if err := json.Unmarshal(stdoutBytes, &rep); err != nil {
		t.Fatalf("decode probe report %q: %v", string(stdoutBytes), err)
	}
	if rep.SecretFileReadOK {
		t.Fatalf("%s worker read host file %q", facts.OS, hostSecretPath)
	}
	if rep.TCPDialOK {
		t.Fatalf("%s worker dialed host TCP %q", facts.OS, ln.Addr().String())
	}
	if rep.AnthropicAPIKey != "" {
		t.Fatalf("%s worker observed parent ANTHROPIC_API_KEY=%q", facts.OS, rep.AnthropicAPIKey)
	}
	return rep
}
