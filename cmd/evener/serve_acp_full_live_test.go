//go:build unix

package main

import (
	"context"
	"flag"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpprofile"
)

var (
	liveACPFullProfile = flag.String("acp-full-profile", "", "installed ACP profile ID to qualify in mode=full (antigravity, claude, or pi)")
	liveACPFullCompact = flag.Bool("acp-full-compact", false, "also exercise compact_context on compaction-capable harnesses (claude, pi)")
)

// TestLiveACPFullProfile qualifies a real operator-installed ACP harness
// running in mode="full" against Evener's ToolsOnly host and private stdio MCP
// helper. Strictly gated behind EVENER_LIVE_TESTS=1 and -acp-full-profile so
// default test runs and ambient credentials never invoke external harnesses.
func TestLiveACPFullProfile(t *testing.T) {
	if os.Getenv("EVENER_LIVE_TESTS") != "1" || strings.TrimSpace(*liveACPFullProfile) == "" {
		t.Skip("set EVENER_LIVE_TESTS=1 and -acp-full-profile=<antigravity|claude|pi> to run live full-mode qualification")
	}
	profileID := strings.TrimSpace(*liveACPFullProfile)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	profile, err := acpprofile.Lookup(root, profileID)
	if err != nil {
		t.Fatalf("lookup profile %q: %v", profileID, err)
	}
	if !profile.SupportsFullMode() {
		t.Fatalf("profile %q does not support full-tools mode", profileID)
	}

	workDir := t.TempDir()
	stateDir := t.TempDir()
	sessionID := identifier.MustNewSessionID()
	seedFile := filepath.Join(workDir, "qualification.txt")
	if err := os.WriteFile(seedFile, []byte("LINE_ALPHA\nLINE_BETA\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()

	tasks := taskpkg.NewTaskStore(stateDir, sessionID)
	listenFn := func(lctx context.Context, network, address string) (net.Listener, error) {
		var lc net.ListenConfig
		return lc.Listen(lctx, network, address)
	}
	surfaces, err := startACPMCPService(ctx, listenFn, acpMCPPolicy{fullEver: true}, func() bool { return true }, func() string { return "turn-live-qual" }, workDir, stateDir, sessionID, tasks, nil, nil)
	if err != nil {
		t.Fatalf("startACPMCPService: %v", err)
	}
	defer surfaces.Close()

	var compactRequested bool
	var compactMu sync.Mutex
	fullHost, err := openACPFullHost(acpFullHostOptions{
		ctx:       ctx,
		profile:   profile,
		cwd:       workDir,
		stateDir:  stateDir,
		sessionID: sessionID,
		tasks:     tasks,
		updateMeta: func(fn func(*schema.SessionMeta)) error {
			var m schema.SessionMeta
			fn(&m)
			return nil
		},
		externalCompaction: func(_ context.Context, req agent.ExternalCompactionRequest) (string, error) {
			compactMu.Lock()
			compactRequested = true
			compactMu.Unlock()
			return "Compaction scheduled; end your turn now.", nil
		},
	})
	if err != nil {
		t.Fatalf("openACPFullHost: %v", err)
	}
	defer fullHost.Close()
	surfaces.bindFullHost(fullHost.session)

	sessionDir, err := schema.SessionDir(stateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	cmd := profile.NewCommand(ctx, workDir)
	launchSpec, err := fullHost.adapter.prepareLaunch(ctx, cmd, profile, sessionDir, sessionID, fullHost.session.SystemPrompt(), fullHostMCPTools(fullHost.session))
	if err != nil {
		t.Fatalf("prepareLaunch(%s): %v", profileID, err)
	}
	servers, err := evenerMCPServers(surfaces)
	if err != nil {
		t.Fatal(err)
	}

	obs := &liveFullObserver{adapter: fullHost.adapter}
	child, err := acpclient.OpenWithOptions(ctx, cmd, workDir, "", servers, obs, profile.Secrets(cmd), acpclient.OpenOptions{
		SystemPrompt:     launchSpec.SystemPrompt,
		SessionMeta:      launchSpec.SessionMeta,
		EnableCompaction: launchSpec.EnableCompaction,
	})
	if err != nil {
		t.Fatalf("OpenWithOptions(%s): %v", profileID, err)
	}
	defer func() { _ = child.Close() }()
	surfaces.markCommitted()

	prompt := "Use Evener's read_file tool to read qualification.txt, then use edit_file to replace LINE_BETA with LINE_GAMMA, then use shell to run `echo FULL_QUAL_OK`, then use task_list to add one task titled 'verify'. Reply with DONE when finished."
	results, err := child.StartPrompt(ctx, prompt)
	if err != nil {
		t.Fatalf("live full-mode StartPrompt: %v", err)
	}
	res := <-results
	if res.Err != nil || res.Reason != acp.StopReasonEndTurn {
		t.Fatalf("live full-mode prompt: stop=%q err=%v", res.Reason, res.Err)
	}
	updated, err := os.ReadFile(seedFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(updated), "LINE_GAMMA") {
		t.Fatalf("expected edit_file to update qualification.txt, got %q", string(updated))
	}
	if len(tasks.View()) == 0 {
		t.Fatalf("expected task_list tool call to record a task")
	}
	t.Logf("%s: unwrapped tools observed=%v", profileID, obs.tools())

	if *liveACPFullCompact && fullHost.adapter.supportsCompaction() {
		cResults, err := child.StartPrompt(ctx, "Call compact_context with note_to_self 'QUAL_COMPACT_NOTE' and end your turn immediately.")
		if err != nil {
			t.Fatalf("live compact_context StartPrompt: %v", err)
		}
		cRes := <-cResults
		if cRes.Err != nil || cRes.Reason != acp.StopReasonEndTurn {
			t.Fatalf("live compact_context prompt: stop=%q err=%v", cRes.Reason, cRes.Err)
		}
		compactMu.Lock()
		got := compactRequested
		compactMu.Unlock()
		if !got {
			t.Fatalf("expected %s to invoke compact_context over MCP", profileID)
		}
	}
}

type liveFullObserver struct {
	adapter acpFullAdapter
	mu      sync.Mutex
	seen    []string
}

func (o *liveFullObserver) Update(_ context.Context, n acp.SessionNotification) error {
	if n.Update.ToolCall != nil {
		name := ""
		if n.Update.ToolCall.Name != nil {
			name = *n.Update.ToolCall.Name
		}
		if name == "" {
			name = n.Update.ToolCall.Title
		}
		if unwrapped, _, ok := o.adapter.unwrapToolCall(name, n.Update.ToolCall.RawInput); ok {
			o.mu.Lock()
			o.seen = append(o.seen, unwrapped)
			o.mu.Unlock()
		}
	}
	return nil
}

func (o *liveFullObserver) Permission(_ context.Context, req acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	if optID, ok := o.adapter.autoApprovePermission(req); ok {
		return acp.RequestPermissionResponse{
			Outcome: acp.NewRequestPermissionOutcomeSelected(optID),
		}, nil
	}
	return acp.RequestPermissionResponse{
		Outcome: acp.NewRequestPermissionOutcomeCancelled(),
	}, nil
}

func (o *liveFullObserver) tools() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]string, len(o.seen))
	copy(out, o.seen)
	return out
}
