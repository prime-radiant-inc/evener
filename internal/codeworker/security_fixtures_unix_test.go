//go:build linux || darwin

package codeworker_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/internal/e2ecap"
)

type containmentProbeReport struct {
	PID              int      `json:"pid"`
	Env              []string `json:"env"`
	AnthropicAPIKey  string   `json:"anthropic_api_key"`
	RootEntries      []string `json:"root_entries"`
	SecretFileReadOK bool     `json:"secret_file_read_ok"`
	TCPDialOK        bool     `json:"tcp_dial_ok"`
}

func buildContainmentProbeBinary(t *testing.T) string {
	t.Helper()
	outPath := filepath.Join(t.TempDir(), "containment-probe")
	cmd := exec.Command("go", "build", "-o", outPath, filepath.Join("testdata", "containmentprobe", "main.go"))
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build containment probe: %v\n%s", err, string(out))
	}
	return outPath
}

// runContainmentProbe executes the static probe binary under sandbox.NewCodeWorkerWrapper
// with a planted parent credential, host secret file, and loopback TCP listener,
// asserting that none of the three are accessible inside the worker sandbox.
func runContainmentProbe(t *testing.T, facts sandbox.HostFacts) containmentProbeReport {
	t.Helper()
	e2ecap.RequireLoopbackBind(t)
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
	defer func() {
		_ = handle.Stdout.Close()
		_ = handle.Stderr.Close()
	}()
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
