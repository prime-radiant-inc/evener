package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
)

// The schedule adapter child runs the same real-session daemon the in-process
// fixture serves, but in an actual process so its roster entry can name a
// truthful PID/StartedAt and its session livelock is owned by that process.
const (
	scheduleChildHelperEnv         = "EVENER_SCHEDULE_ADAPTER_CHILD"
	scheduleChildStateDirEnv       = "EVENER_SCHEDULE_ADAPTER_CHILD_STATE_DIR"
	scheduleChildWorkDirEnv        = "EVENER_SCHEDULE_ADAPTER_CHILD_WORK_DIR"
	scheduleChildProviderURLEnv    = "EVENER_SCHEDULE_ADAPTER_CHILD_PROVIDER_URL"
	scheduleChildProviderNameEnv   = "EVENER_SCHEDULE_ADAPTER_CHILD_PROVIDER_NAME"
	scheduleChildNonInteractiveEnv = "EVENER_SCHEDULE_ADAPTER_CHILD_NON_INTERACTIVE"
)

const scheduleChildExitGrace = 5 * time.Second

type scheduleChildProcess struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	done  chan struct{}

	stopOnce sync.Once
}

func (p *scheduleChildProcess) stop() {
	p.stopOnce.Do(func() {
		_ = p.stdin.Close()
		select {
		case <-p.done:
		case <-time.After(scheduleChildExitGrace):
			_ = p.cmd.Process.Kill()
			<-p.done
		}
	})
}

func startScheduleChildProcess(t *testing.T, stateDir, workDir string, nonInteractive bool, providerURL, providerName string) (rendezvous.Entry, *scheduleChildProcess) {
	t.Helper()
	readyR, readyW, err := os.Pipe()
	if err != nil {
		t.Fatalf("child readiness pipe: %v", err)
	}
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatalf("child stdin pipe: %v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("test binary path: %v", err)
	}
	// The command is scoped to the test, but its cancel signal closes the
	// child's stdin instead of killing it: stop's EOF-first shutdown stays
	// graceful, and its bounded fallback still reaps the process.
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestScheduleAdapterChildProcess$", "-test.count=1")
	cmd.Cancel = func() error { return stdinW.Close() }
	cmd.Env = append(os.Environ(),
		scheduleChildHelperEnv+"=1",
		scheduleChildStateDirEnv+"="+stateDir,
		scheduleChildWorkDirEnv+"="+workDir,
		scheduleChildProviderURLEnv+"="+providerURL,
		scheduleChildProviderNameEnv+"="+providerName,
		fmt.Sprintf("%s=%t", scheduleChildNonInteractiveEnv, nonInteractive),
	)
	cmd.ExtraFiles = []*os.File{readyW}
	cmd.Stdin = stdinR
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		_ = readyR.Close()
		_ = readyW.Close()
		_ = stdinR.Close()
		_ = stdinW.Close()
		t.Fatalf("start schedule child: %v", err)
	}
	_ = readyW.Close()
	_ = stdinR.Close()
	child := &scheduleChildProcess{cmd: cmd, stdin: stdinW, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(child.done)
	}()
	t.Cleanup(child.stop)
	if err := readyR.SetReadDeadline(time.Now().Add(testwait.Budget(t))); err != nil {
		t.Fatalf("bound child readiness: %v", err)
	}
	var entry rendezvous.Entry
	if err := json.NewDecoder(readyR).Decode(&entry); err != nil {
		t.Fatalf("schedule child did not publish its entry: %v", err)
	}
	_ = readyR.Close()
	return entry, child
}

// TestScheduleAdapterChildProcess is the test-binary child entry point. The
// parent re-executes this test alone; a normal suite run skips it.
func TestScheduleAdapterChildProcess(t *testing.T) {
	if os.Getenv(scheduleChildHelperEnv) != "1" {
		t.Skip("schedule adapter child helper")
	}
	stateDir := os.Getenv(scheduleChildStateDirEnv)
	workDir := os.Getenv(scheduleChildWorkDirEnv)
	providerURL := os.Getenv(scheduleChildProviderURLEnv)
	providerName := os.Getenv(scheduleChildProviderNameEnv)
	if stateDir == "" || workDir == "" || providerURL == "" || providerName == "" {
		t.Fatal("schedule child environment is incomplete")
	}
	prov := &scheduleScriptedProvider{name: providerName, forwardURL: providerURL}
	daemon := newScheduleTestDaemon(t, stateDir, workDir, os.Getenv(scheduleChildNonInteractiveEnv) == "true", prov)
	entry := daemon.entry
	entry.PID = os.Getpid()
	entry.StartedAt = hubtest.PeerStartTimestamp()
	ready := os.NewFile(3, "schedule-child-ready")
	if ready == nil {
		t.Fatal("schedule child readiness fd is unavailable")
	}
	if err := json.NewEncoder(ready).Encode(entry); err != nil {
		t.Fatalf("publish schedule child entry: %v", err)
	}
	_ = ready.Close()
	_, _ = io.Copy(io.Discard, os.Stdin)
}

// forwardScheduleProvider carries the child's LLM boundary to the parent's
// scripted provider, so call counts and activity relay stay observable in the
// test process exactly as they are for an in-process daemon.
func forwardScheduleProvider(ctx context.Context, url string, req llm.Request) (llm.Response, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return llm.Response{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return llm.Response{}, err
	}
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return llm.Response{}, err
	}
	defer resp.Body.Close()
	var result struct {
		Response llm.Response `json:"response"`
		Error    string       `json:"error,omitempty"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return llm.Response{}, err
	}
	if result.Error != "" {
		return llm.Response{}, errors.New(result.Error)
	}
	return result.Response, nil
}

func scheduleChildProviderServer(t *testing.T, prov *scheduleScriptedProvider) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req llm.Request
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		resp, err := prov.Complete(r.Context(), req)
		result := struct {
			Response llm.Response `json:"response"`
			Error    string       `json:"error,omitempty"`
		}{Response: resp}
		if err != nil {
			result.Error = err.Error()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	}))
	t.Cleanup(srv.Close)
	return srv
}
