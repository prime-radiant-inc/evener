package acpclient

// TestHarnessSessionProbe is a live-only exploratory probe. It answers two
// questions about an installed ACP harness without wiring anything into the
// product:
//
//  1. Does the harness advertise sessionCapabilities.list, and what sessions
//     does it report (including sessions Evener never created)?
//  2. If given one of those session IDs, does session/load replay transcript
//     text that acpbridge can store as an Evener ACP archive?
//
// It never prints prompt text or the child environment. Console output is
// counts only; the JSON report carries session metadata.
//
// Requirements: an absolute harness executable path in
// EVENER_ACP_PROBE_COMMAND and EVENER_LIVE_TESTS=1. The test skips otherwise.
//
// Environment:
//
//	EVENER_ACP_PROBE_COMMAND     absolute harness executable path (required)
//	EVENER_ACP_PROBE_ARGS        space-separated arguments (optional)
//	EVENER_ACP_PROBE_CWD         existing absolute directory (default os.TempDir())
//	EVENER_ACP_PROBE_SESSION_ID  vendor session id to load/import (optional)
//	EVENER_ACP_PROBE_OUT         output directory (created if missing)
//
// The child inherits os.Environ() with every EVENER_* variable removed. PATH
// and HOME are always present.
//
// Discovery run (first report):
//
//	EVENER_LIVE_TESTS=1 \
//	EVENER_ACP_PROBE_COMMAND="$(command -v opencode)" \
//	EVENER_ACP_PROBE_ARGS=acp \
//	EVENER_ACP_PROBE_CWD="$PWD" \
//	EVENER_ACP_PROBE_OUT=/tmp/acp-probe-opencode \
//	go test ./internal/acpclient -run '^TestHarnessSessionProbe$' -count=1 -v
//
// The same shape works for the other installed harnesses:
//
//	Claude:      EVENER_ACP_PROBE_COMMAND="$(command -v claude-agent-acp)"
//	Codex:       EVENER_ACP_PROBE_COMMAND="$(command -v codex-acp)"
//	Antigravity: EVENER_ACP_PROBE_COMMAND="$(command -v agy)" EVENER_ACP_PROBE_ARGS=acp
//
// OpenCode needs "acp" as its first argument. Claude and Codex adapters run
// with no arguments. Antigravity needs "acp". Each harness must already be
// signed in on this host; otherwise initialize returns an authentication
// requirement and the probe records that fact and stops.
//
// The discovery report is <out>/report.json. It contains a "sessions" array
// with sessionId, cwd, title, and updatedAt. Pick an ID and run the import:
//
//	EVENER_LIVE_TESTS=1 \
//	EVENER_ACP_PROBE_COMMAND="$(command -v claude-agent-acp)" \
//	EVENER_ACP_PROBE_CWD="$PWD" \
//	EVENER_ACP_PROBE_SESSION_ID="<id from report.json>" \
//	EVENER_ACP_PROBE_OUT=/tmp/acp-probe-claude-import \
//	go test ./internal/acpclient -run '^TestHarnessSessionProbe$' -count=1 -v
//
// Add EVENER_ACP_PROBE_ARGS for harnesses that need it, exactly as in the
// discovery run. The import run writes <out>/import-report.json and an Evener
// ACP state tree for that import at <out>/imported/<evener id>/. Session files
// live in the normal Evener layout under its sessions/ subdirectory, and the
// report records those exact paths.
//
// EVENER_ACP_PROBE_CWD also filters session/list when set. Omit it on the
// discovery run to see every session the harness knows about, then set it on
// the import run only if the harness insists on a matching workspace.
//
// A run that replays no user or agent text still writes an archive, using a
// fallback title that says text was not replayed. That is a real result: the
// harness listed or loaded the session but did not stream its history.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/llm"
)

const probeTimeout = 90 * time.Second

type probeConfig struct {
	command   string
	args      []string
	cwd       string
	cwdFilter bool
	vendorID  string
	outDir    string
}

type probeSession struct {
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	Title     string `json:"title,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

type probeReport struct {
	Command                string         `json:"command"`
	Cwd                    string         `json:"cwd"`
	CwdFilter              bool           `json:"cwdFilter"`
	AuthenticationRequired bool           `json:"authenticationRequired,omitempty"`
	InitializeError        string         `json:"initializeError,omitempty"`
	SessionListAdvertised  bool           `json:"sessionListAdvertised"`
	LoadSessionAdvertised  bool           `json:"loadSessionAdvertised"`
	ListError              string         `json:"listError,omitempty"`
	SessionCount           int            `json:"sessionCount"`
	Pages                  int            `json:"pages"`
	PageCapReached         bool           `json:"pageCapReached,omitempty"`
	CursorRepeated         bool           `json:"cursorRepeated,omitempty"`
	Sessions               []probeSession `json:"sessions"`
	TargetSessionID        string         `json:"targetSessionId,omitempty"`
	TargetListed           bool           `json:"targetListed,omitempty"`
	TargetCwd              string         `json:"targetCwd,omitempty"`
	LoadError              string         `json:"loadError,omitempty"`
	UpdateCounts           map[string]int `json:"updateCounts,omitempty"`
	UserChars              int            `json:"userChars"`
	AgentChars             int            `json:"agentChars"`
	ReplayedText           bool           `json:"replayedText"`
	EvenerSessionID        string         `json:"evenerSessionId,omitempty"`
	ArchiveTranscript      string         `json:"archiveTranscript,omitempty"`
	ArchiveMeta            string         `json:"archiveMeta,omitempty"`
	ArchiveError           string         `json:"archiveError,omitempty"`
	ReportPath             string         `json:"reportPath,omitempty"`
}

func TestHarnessSessionProbe(t *testing.T) {
	if os.Getenv("EVENER_LIVE_TESTS") != "1" {
		t.Skip("set EVENER_LIVE_TESTS=1 and EVENER_ACP_PROBE_COMMAND to probe an installed ACP harness")
	}
	cfg := loadProbeConfig(t)

	ctx, cancel := context.WithTimeout(t.Context(), probeTimeout)
	defer cancel()

	cmd := exec.Command(cfg.command, cfg.args...)
	cmd.Dir = cfg.cwd
	cmd.Env = probeEnvironment()

	observer := newProbeObserver()
	report := &probeReport{
		Command:   filepath.Base(cfg.command),
		Cwd:       cfg.cwd,
		CwdFilter: cfg.cwdFilter,
		Sessions:  []probeSession{},
	}
	if cfg.outDir != "" {
		t.Cleanup(func() { writeProbeReport(t, cfg, report) })
	}

	s, err := startHarness(ctx, cmd, cfg.cwd, "", observer, false)
	if err != nil {
		t.Fatalf("start harness: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close harness: %v", err)
		}
	})

	init, err := s.initialize(ctx)
	if err != nil {
		mapped := rpcError(err, "ACP initialization failed")
		report.InitializeError = mapped.Error()
		if errors.Is(mapped, ErrAuthenticationRequired) {
			report.AuthenticationRequired = true
			t.Log("initialize: harness requires authentication; no session list attempted")
			return
		}
		t.Fatalf("initialize: %v", mapped)
	}
	report.SessionListAdvertised = init.AgentCapabilities.SessionCapabilities.List != nil
	report.LoadSessionAdvertised = init.AgentCapabilities.LoadSession
	t.Logf("capabilities: list=%t loadSession=%t", report.SessionListAdvertised, report.LoadSessionAdvertised)

	if report.SessionListAdvertised {
		sessions, pages, repeated, capped, err := probeListSessions(ctx, s, cfg)
		report.Pages = pages
		report.CursorRepeated = repeated
		report.PageCapReached = capped
		if err != nil {
			mapped := rpcError(err, "ACP session list failed")
			report.ListError = mapped.Error()
			if errors.Is(mapped, ErrAuthenticationRequired) {
				report.AuthenticationRequired = true
				t.Log("session/list: harness requires authentication")
				return
			}
			t.Fatalf("session/list: %v", mapped)
		}
		report.Sessions = sessions
		report.SessionCount = len(sessions)
		t.Logf("session/list: %d sessions across %d pages", len(sessions), pages)
		if repeated {
			t.Log("session/list: stopped after a repeated cursor")
		}
		if capped {
			t.Log("session/list: stopped at the 50-page cap")
		}
	} else {
		t.Log("session/list: not advertised")
	}

	if cfg.vendorID == "" {
		return
	}
	if !report.LoadSessionAdvertised {
		t.Fatalf("session/load is not advertised; cannot load the requested session")
	}

	targetCwd := cfg.cwd
	if report.SessionListAdvertised {
		for _, item := range report.Sessions {
			if item.SessionID == cfg.vendorID {
				targetCwd = item.Cwd
				report.TargetListed = true
				break
			}
		}
		if !report.TargetListed {
			t.Log("session/list did not report the requested session; using the probe working directory")
		}
	}
	if !filepath.IsAbs(targetCwd) {
		t.Fatalf("session cwd reported by the harness is not absolute")
	}
	report.TargetSessionID = cfg.vendorID
	report.TargetCwd = targetCwd

	// ACP session updates are rejected until the session is bound. LoadSession
	// replays through the same callback that a normal session uses, so seed
	// the vendor identity first.
	s.mu.Lock()
	s.id = acp.SessionId(cfg.vendorID)
	s.mu.Unlock()

	_, err = s.conn.LoadSession(ctx, acp.LoadSessionRequest{
		SessionId:  acp.SessionId(cfg.vendorID),
		Cwd:        targetCwd,
		McpServers: []acp.McpServer{},
	})
	if err != nil {
		mapped := rpcError(err, "ACP session load failed")
		report.LoadError = mapped.Error()
		if errors.Is(mapped, ErrAuthenticationRequired) {
			report.AuthenticationRequired = true
			t.Log("session/load: harness requires authentication")
			return
		}
		t.Fatalf("session/load: %v", mapped)
	}

	userText, agentText, otherCounts := observer.texts()
	report.UpdateCounts = otherCounts
	report.UserChars = utf8.RuneCountInString(userText)
	report.AgentChars = utf8.RuneCountInString(agentText)
	report.ReplayedText = userText != "" || agentText != ""
	t.Logf("session/load: replayed user=%d chars agent=%d chars otherUpdates=%d",
		report.UserChars, report.AgentChars, countUpdates(otherCounts))
	if !report.ReplayedText {
		t.Log("session/load: no user or agent text was replayed")
	}

	if cfg.outDir != "" {
		if err := writeImportedArchive(t, cfg, report, targetCwd, userText, agentText); err != nil {
			report.ArchiveError = err.Error()
			t.Fatalf("import archive: %v", err)
		}
		t.Logf("import: wrote Evener archive for %s", report.EvenerSessionID)
	}
}

func loadProbeConfig(t *testing.T) probeConfig {
	t.Helper()
	var cfg probeConfig

	cfg.command = os.Getenv("EVENER_ACP_PROBE_COMMAND")
	if cfg.command == "" {
		t.Fatal("EVENER_ACP_PROBE_COMMAND must name an absolute ACP harness executable")
	}
	if !filepath.IsAbs(cfg.command) {
		t.Fatalf("EVENER_ACP_PROBE_COMMAND must be absolute")
	}
	info, err := os.Stat(cfg.command)
	if err != nil {
		t.Fatalf("EVENER_ACP_PROBE_COMMAND: %v", err)
	}
	if info.IsDir() {
		t.Fatal("EVENER_ACP_PROBE_COMMAND must name an executable, not a directory")
	}
	cfg.args = strings.Fields(os.Getenv("EVENER_ACP_PROBE_ARGS"))

	cfg.cwd = os.TempDir()
	if value := os.Getenv("EVENER_ACP_PROBE_CWD"); value != "" {
		cfg.cwd = value
		cfg.cwdFilter = true
	}
	if !filepath.IsAbs(cfg.cwd) {
		t.Fatalf("EVENER_ACP_PROBE_CWD must be absolute")
	}
	info, err = os.Stat(cfg.cwd)
	if err != nil {
		t.Fatalf("EVENER_ACP_PROBE_CWD: %v", err)
	}
	if !info.IsDir() {
		t.Fatal("EVENER_ACP_PROBE_CWD must name a directory")
	}

	cfg.vendorID = os.Getenv("EVENER_ACP_PROBE_SESSION_ID")

	if value := os.Getenv("EVENER_ACP_PROBE_OUT"); value != "" {
		out, err := filepath.Abs(value)
		if err != nil {
			t.Fatalf("EVENER_ACP_PROBE_OUT: %v", err)
		}
		if err := os.MkdirAll(out, 0o700); err != nil {
			t.Fatalf("create EVENER_ACP_PROBE_OUT: %v", err)
		}
		cfg.outDir = out
	}
	return cfg
}

// probeEnvironment is the host environment without any Evener state or tokens.
func probeEnvironment() []string {
	env := make([]string, 0, len(os.Environ()))
	havePath, haveHome := false, false
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "EVENER_") {
			continue
		}
		switch name {
		case "PATH":
			havePath = true
		case "HOME":
			haveHome = true
		}
		env = append(env, entry)
	}
	if !havePath {
		env = append(env, "PATH="+os.Getenv("PATH"))
	}
	if !haveHome {
		home := os.Getenv("HOME")
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		env = append(env, "HOME="+home)
	}
	return env
}

// probeListSessions pages through session/list. A repeated cursor or the page
// cap stops paging instead of failing: both are facts about the harness worth
// reporting.
func probeListSessions(ctx context.Context, s *Session, cfg probeConfig) (sessions []probeSession, pages int, repeated, capped bool, err error) {
	sessions = []probeSession{}
	var cursor *string
	seen := map[string]bool{}
	for pages = 1; pages <= 50; pages++ {
		request := acp.ListSessionsRequest{Cursor: cursor}
		if cfg.cwdFilter {
			cwd := cfg.cwd
			request.Cwd = &cwd
		}
		response, listErr := s.conn.ListSessions(ctx, request)
		if listErr != nil {
			return sessions, pages, false, false, listErr
		}
		for _, info := range response.Sessions {
			item := probeSession{SessionID: string(info.SessionId), Cwd: info.Cwd}
			if info.Title != nil {
				item.Title = *info.Title
			}
			if info.UpdatedAt != nil {
				item.UpdatedAt = *info.UpdatedAt
			}
			sessions = append(sessions, item)
		}
		if response.NextCursor == nil || *response.NextCursor == "" {
			return sessions, pages, false, false, nil
		}
		if seen[*response.NextCursor] {
			return sessions, pages, true, false, nil
		}
		seen[*response.NextCursor] = true
		cursor = response.NextCursor
	}
	return sessions, 50, false, true, nil
}

type probeObserver struct {
	mu    sync.Mutex
	user  strings.Builder
	agent strings.Builder
	other map[string]int
}

func newProbeObserver() *probeObserver {
	return &probeObserver{other: map[string]int{}}
}

func (o *probeObserver) Update(_ context.Context, n acp.SessionNotification) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	switch {
	case n.Update.UserMessageChunk != nil:
		o.user.WriteString(contentText(n.Update.UserMessageChunk.Content))
	case n.Update.AgentMessageChunk != nil:
		o.agent.WriteString(contentText(n.Update.AgentMessageChunk.Content))
	default:
		o.other[updateKind(n.Update)]++
	}
	return nil
}

func (*probeObserver) Permission(context.Context, acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
}

func (o *probeObserver) texts() (user, agent string, other map[string]int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	other = make(map[string]int, len(o.other))
	for kind, count := range o.other {
		other[kind] = count
	}
	return o.user.String(), o.agent.String(), other
}

func contentText(block acp.ContentBlock) string {
	if block.Text == nil {
		return ""
	}
	return block.Text.Text
}

// updateKind names the one non-nil variant of a session update union.
func updateKind(update acp.SessionUpdate) string {
	value := reflect.ValueOf(update)
	for i := 0; i < value.NumField(); i++ {
		field := value.Field(i)
		if field.Kind() == reflect.Pointer && !field.IsNil() {
			return value.Type().Field(i).Name
		}
	}
	return "Unknown"
}

func countUpdates(counts map[string]int) int {
	total := 0
	for _, count := range counts {
		total += count
	}
	return total
}

// writeImportedArchive stores the replayed text as an ordinary Evener ACP
// session. The fallback prompt keeps the archive and its title legible when a
// harness lists or loads a session without streaming its history.
func writeImportedArchive(t *testing.T, cfg probeConfig, report *probeReport, cwd, userText, agentText string) error {
	t.Helper()
	evenerID, err := identifier.NewSessionID()
	if err != nil {
		return err
	}
	stateDir := filepath.Join(cfg.outDir, "imported", evenerID)
	if _, err := os.Lstat(stateDir); err == nil {
		return fmt.Errorf("import archive already exists: %s", stateDir)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	transcriptPath := schema.SessionTranscriptPath(stateDir, evenerID)
	metaPath := schema.SessionMetaPath(stateDir, evenerID)
	for _, path := range []string{transcriptPath, metaPath} {
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("import archive already exists: %s", path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}

	store, err := acpbridge.Open(stateDir, evenerID, filepath.Base(cfg.command), cwd)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = store.Close()
		}
	}()

	if err := store.SetVendorID(cfg.vendorID); err != nil {
		return err
	}
	beginText := userText
	if strings.TrimSpace(beginText) == "" {
		beginText = "Imported ACP session " + cfg.vendorID + " (no prompt text replayed)"
	}
	receipt, _, err := store.Begin("import-"+cfg.vendorID, beginText, nil)
	if err != nil {
		return err
	}
	if strings.TrimSpace(agentText) != "" {
		if err := store.Append(receipt.TurnID, schema.NewTurn(schema.TurnAssistant, llm.Assistant(agentText))); err != nil {
			return err
		}
	}
	if err := store.Finish(receipt.TurnID, acpbridge.StatusCompleted, ""); err != nil {
		return err
	}
	if err := store.Close(); err != nil {
		return err
	}
	closed = true

	for _, path := range []string{transcriptPath, metaPath} {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if info.Size() == 0 {
			return fmt.Errorf("import archive file is empty: %s", path)
		}
	}

	report.EvenerSessionID = evenerID
	report.ArchiveTranscript = transcriptPath
	report.ArchiveMeta = metaPath
	return nil
}

func writeProbeReport(t *testing.T, cfg probeConfig, report *probeReport) {
	t.Helper()
	name := "report.json"
	if cfg.vendorID != "" {
		name = "import-report.json"
	}
	report.ReportPath = filepath.Join(cfg.outDir, name)
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Errorf("encode probe report: %v", err)
		return
	}
	if err := os.WriteFile(report.ReportPath, append(data, '\n'), 0o600); err != nil {
		t.Errorf("write probe report: %v", err)
		return
	}
	t.Logf("wrote probe report to %s", report.ReportPath)
}
