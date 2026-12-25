package dev

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/execsupport/proclive"
	"primeradiant.com/evener/llm/registry"
	"primeradiant.com/evener/test/e2e/fakellm"
)

const (
	e2eDefaultPort        = 4183
	e2eFakeProviderName   = "fake"
	e2eFakeSecondaryName  = "fake-secondary"
	e2eFakeModel          = e2eFakeProviderName + "/" + fakellm.ModelID
	e2eNotesSentinel      = "E2E_NOTES_SENTINEL_7F3A"
	e2eToolTrigger        = "E2E_TOOL_TRIGGER"
	e2eAttachmentFilename = "e2e-artifact.txt"
	e2eShutdownGrace      = 5 * time.Second
	e2eDaemonReapTimeout  = 10 * time.Second
)

// webE2EServerInfo is written to --info-file before the hub starts so
// Playwright tests read the auth URL and isolated workspace path cleanly.
type webE2EServerInfo struct {
	BaseURL   string `json:"base_url"`
	AuthURL   string `json:"auth_url"`
	WorkDir   string `json:"work_dir"`
	NotesFile string `json:"notes_file"`
	Model     string `json:"model"`
	// FinishURL takes the POST that finishes the replies the scripted
	// provider holds open for a test to read live.
	FinishURL string `json:"finish_url"`
}

type webE2EOptions struct {
	port      int
	evenerBin string
	infoFile  string
}

func parseWebE2EOptions(args []string, stderr io.Writer) (webE2EOptions, error) {
	opts := webE2EOptions{port: e2eDefaultPort, evenerBin: "./evener"}
	fs := flag.NewFlagSet("evener-dev dev web-e2e-server", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.IntVar(&opts.port, "port", opts.port, "loopback TCP port for evener hub")
	fs.StringVar(&opts.evenerBin, "evener", opts.evenerBin, "path to the prebuilt evener binary")
	fs.StringVar(&opts.infoFile, "info-file", "", "optional JSON path where base_url, auth_url, and work_dir are written")
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if fs.NArg() != 0 {
		return opts, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if opts.port <= 0 || opts.port > 65535 {
		return opts, fmt.Errorf("invalid --port %d: must be 1..65535", opts.port)
	}
	return opts, nil
}

// runWebE2EServer is `evener-dev dev web-e2e-server`, the lightweight backend
// for Playwright E2E smoke tests: scripted fakellm provider + isolated
// HOME/XDG/workspace + real `evener hub` serving embedded dist/ + real daemon.
func runWebE2EServer(args []string) int {
	opts, err := parseWebE2EOptions(args, os.Stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		_, _ = fmt.Fprintf(os.Stderr, "web-e2e-server: %v\n", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := serveWebE2E(ctx, opts, os.Stdout, os.Stderr); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "web-e2e-server: %v\n", err)
		return 1
	}
	return 0
}

func serveWebE2E(ctx context.Context, opts webE2EOptions, stdout, stderr io.Writer) error {
	evenerAbs, err := filepath.Abs(opts.evenerBin)
	if err != nil {
		return fmt.Errorf("resolve --evener %q: %w", opts.evenerBin, err)
	}
	if info, statErr := os.Stat(evenerAbs); statErr != nil || info.IsDir() {
		return fmt.Errorf("evener binary %q not usable (run make build-runtime first)", evenerAbs)
	}

	root, err := os.MkdirTemp("", "evener-web-e2e-*")
	if err != nil {
		return fmt.Errorf("create temp root: %w", err)
	}
	defer func() { _ = os.RemoveAll(root) }()

	home := filepath.Join(root, "home")
	configDir := filepath.Join(root, "config")
	stateDir := filepath.Join(root, "state")
	cacheDir := filepath.Join(root, "cache")
	tmpDir := filepath.Join(root, "tmp")
	workDir := filepath.Join(root, "workspace")
	evenerCfg := filepath.Join(configDir, "evener")
	evenerState := filepath.Join(stateDir, "evener")
	for _, dir := range []string{home, evenerCfg, evenerState, cacheDir, tmpDir, workDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
	}

	childEnv := isolatedE2EEnv(os.Environ(), home, configDir, stateDir, cacheDir, tmpDir)
	notesFile, err := initE2EWorkspace(ctx, workDir, childEnv)
	if err != nil {
		return err
	}

	provider, err := fakellm.New()
	if err != nil {
		return fmt.Errorf("start fakellm: %w", err)
	}
	defer provider.Close()

	providersTOML, err := renderE2EProvidersConfig(provider.BaseURL())
	if err != nil {
		return err
	}
	var tokBuf [32]byte
	if _, err := rand.Read(tokBuf[:]); err != nil {
		return fmt.Errorf("generate auth token: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(tokBuf[:])
	for path, data := range map[string][]byte{
		filepath.Join(evenerCfg, "providers.toml"): providersTOML,
		filepath.Join(evenerCfg, "hub.toml"):       []byte("plugin_auto_upgrade = false\n"),
		filepath.Join(evenerCfg, "launch.toml"):    fmt.Appendf(nil, "model = %q\nsandbox = \"off\"\n", e2eFakeModel),
		filepath.Join(evenerState, "auth-token"):   []byte(token + "\n"),
	} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return fmt.Errorf("write %s: %w", filepath.Base(path), err)
		}
	}

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(opts.port))
	baseURL := "http://" + addr
	if opts.infoFile != "" {
		if err := writeServerInfo(opts.infoFile, webE2EServerInfo{
			BaseURL:   baseURL,
			AuthURL:   baseURL + "/auth/" + token,
			WorkDir:   workDir,
			NotesFile: notesFile,
			Model:     e2eFakeModel,
			FinishURL: provider.FinishHeldURL(),
		}); err != nil {
			return err
		}
		defer func() { _ = os.Remove(opts.infoFile) }()
	}

	responderDone := make(chan struct{})
	go func() {
		defer close(responderDone)
		for {
			call, nextErr := provider.Next(ctx.Done())
			if nextErr != nil {
				return
			}
			answerE2EModelCall(call, notesFile)
		}
	}()

	hubLogPath := filepath.Join(root, "hub.log")
	hubLog, err := os.Create(hubLogPath)
	if err != nil {
		return fmt.Errorf("create hub log: %w", err)
	}
	defer func() { _ = hubLog.Close() }()

	hubCmd := exec.CommandContext(context.Background(), evenerAbs, "hub", "--addr", addr, "--evener", evenerAbs, "--no-deploy")
	hubCmd.Dir = workDir
	hubCmd.Env = childEnv
	hubCmd.Stdout, hubCmd.Stderr = hubLog, hubLog
	if err := hubCmd.Start(); err != nil {
		return fmt.Errorf("start evener hub: %w", err)
	}
	var hubWaitErr error
	hubDone := make(chan struct{})
	go func() {
		hubWaitErr = hubCmd.Wait()
		close(hubDone)
	}()

	_, _ = fmt.Fprintf(stdout, "web-e2e-server listening on %s (workspace=%s)\n", baseURL, workDir)

	var hubUnexpected bool
	select {
	case <-ctx.Done():
		stopProcess(hubCmd.Process, hubDone, e2eShutdownGrace)
	case <-hubDone:
		hubUnexpected = ctx.Err() == nil
	}

	provider.Close()
	<-responderDone
	logBytes, readErr := os.ReadFile(hubLogPath)
	if readErr == nil {
		reapHubDaemons(string(logBytes))
	}
	if hubUnexpected {
		_, _ = fmt.Fprintf(stderr, "web-e2e-server: evener hub exited: %v\n", hubWaitErr)
		return fmt.Errorf("evener hub exited unexpectedly: %w\n%s", hubWaitErr, string(logBytes))
	}
	return nil
}

func initE2EWorkspace(ctx context.Context, workDir string, baseEnv []string) (string, error) {
	notesFile := filepath.Join(workDir, "NOTES.md")
	if err := os.WriteFile(notesFile, []byte(e2eNotesSentinel+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("write fixture notes: %w", err)
	}
	gitInit := exec.CommandContext(ctx, "git", "init", "-q")
	gitInit.Dir = workDir
	gitEnv := make([]string, 0, len(baseEnv)+3)
	for _, entry := range baseEnv {
		if key, _, _ := strings.Cut(entry, "="); strings.HasPrefix(key, "GIT_") {
			continue
		}
		gitEnv = append(gitEnv, entry)
	}
	gitEnv = append(gitEnv,
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_SYSTEM="+os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
	)
	gitInit.Env = gitEnv
	if out, err := gitInit.CombinedOutput(); err != nil {
		return "", fmt.Errorf("git init workspace: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	return notesFile, nil
}

func renderE2EProvidersConfig(baseURL string) ([]byte, error) {
	// Shadow curated implicit ollama with an unset template variable so
	// registry.Load marks it hidden and hub startup discovery only sees fake.
	fakeProvider := registry.Provider{
		Base:      "openai-compatible",
		Transport: registry.Transport{BaseURL: baseURL},
		APIKey:    "fakellm-not-a-secret",
	}
	layer := &registry.Layer{
		Default: e2eFakeProviderName,
		Providers: map[string]registry.Provider{
			e2eFakeProviderName:  fakeProvider,
			e2eFakeSecondaryName: fakeProvider,
			"ollama": {
				Transport: registry.Transport{BaseURL: "{E2E_DISABLED_OLLAMA}"},
			},
		},
	}
	data, err := registry.MarshalConfig(layer)
	if err != nil {
		return nil, fmt.Errorf("render providers.toml: %w", err)
	}
	return data, nil
}

func writeServerInfo(path string, info webE2EServerInfo) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create info-file dir: %w", err)
	}
	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal info-file: %w", err)
	}
	if err := fsatomic.WriteWithoutSync(path, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("write info-file: %w", err)
	}
	return nil
}

// isolatedE2EEnv keeps only minimal system variables plus isolated temp/XDG
// roots so ambient provider keys and endpoint overrides never reach the hub.
func isolatedE2EEnv(base []string, home, configDir, stateDir, cacheDir, tmpDir string) []string {
	env := make([]string, 0, 16)
	for _, entry := range base {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "PATH", "LANG", "LC_ALL", "LC_CTYPE", "USER", "LOGNAME", "SHELL", "TERM", "TZ":
			env = append(env, entry)
		}
	}
	return append(env,
		"HOME="+home,
		"XDG_CONFIG_HOME="+configDir,
		"XDG_STATE_HOME="+stateDir,
		"XDG_CACHE_HOME="+cacheDir,
		"TMPDIR="+tmpDir,
		"EVENER_HOST_TEMP_BASES="+tmpDir,
		"EVENER_OFFLINE=1",
	)
}

func answerE2EModelCall(call *fakellm.Call, notesFile string) {
	role, text, hasAttachment := inspectLastMessage(call.Body)
	if role == "tool" {
		reply := "E2E_TOOL_DONE"
		if strings.Contains(text, e2eNotesSentinel) {
			reply += " " + e2eNotesSentinel
		}
		call.HoldFinish()
		respondCommunicate(call, reply)
		return
	}
	if strings.Contains(text, e2eToolTrigger) {
		call.RespondToolCall("read_file", map[string]any{
			"file_path": notesFile,
			"intent":    "Read fixture notes for E2E tool verification",
		})
		return
	}
	trimmed := strings.TrimSpace(text)
	if len(trimmed) > 160 {
		trimmed = trimmed[:160]
	}
	if hasAttachment {
		respondCommunicate(call, "E2E_ATTACH_ACK "+trimmed)
		return
	}
	respondCommunicate(call, "E2E_REPLY "+trimmed)
}

func respondCommunicate(call *fakellm.Call, message string) {
	call.RespondToolCall("communicate", map[string]any{
		"content": message,
		"next":    "send_and_end_turn",
		"output":  map[string]any{"message": "", "data": map[string]any{}, "artifacts": []any{}},
	})
}

func inspectLastMessage(body map[string]any) (role, text string, hasAttachment bool) {
	raw, _ := body["messages"].([]any)
	for _, item := range slices.Backward(raw) {
		msg, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if r, _ := msg["role"].(string); r == "tool" || r == "user" {
			t, attached := extractMessageContent(msg["content"])
			return r, t, attached
		}
	}
	return "", "", false
}

func mentionsAttachment(s string) bool {
	return strings.Contains(s, "The attachments to this message were saved to disk") &&
		strings.Contains(s, "/uploads/") &&
		strings.Contains(s, e2eAttachmentFilename)
}

func extractMessageContent(content any) (text string, hasAttachment bool) {
	switch v := content.(type) {
	case string:
		return v, mentionsAttachment(v)
	case []any:
		var b strings.Builder
		for _, part := range v {
			piece, ok := part.(map[string]any)
			if !ok {
				continue
			}
			if kind, _ := piece["type"].(string); kind != "" && kind != "text" {
				hasAttachment = true
			}
			if t, ok := piece["text"].(string); ok {
				if b.Len() > 0 {
					b.WriteByte(' ')
				}
				b.WriteString(t)
				if mentionsAttachment(t) {
					hasAttachment = true
				}
			}
		}
		return b.String(), hasAttachment
	default:
		return "", false
	}
}

func stopProcess(proc *os.Process, done <-chan struct{}, grace time.Duration) {
	if proc == nil {
		return
	}
	_ = proc.Signal(syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(grace):
		_ = proc.Kill()
		<-done
	}
}

var e2eDaemonPIDPattern = regexp.MustCompile(`\bdaemon (?:launch|session=\S+) pid=(\d+)\b`)

func extractDaemonPIDs(hubLog string) []int {
	seen := make(map[int]struct{})
	var pids []int
	for _, match := range e2eDaemonPIDPattern.FindAllStringSubmatch(hubLog, -1) {
		pid, err := strconv.Atoi(match[1])
		if err != nil {
			continue
		}
		if _, ok := seen[pid]; ok {
			continue
		}
		seen[pid] = struct{}{}
		pids = append(pids, pid)
	}
	return pids
}

func reapHubDaemons(hubLog string) {
	var live []*os.Process
	for _, pid := range extractDaemonPIDs(hubLog) {
		if proc, err := os.FindProcess(pid); err == nil {
			_ = proc.Signal(syscall.SIGTERM)
			live = append(live, proc)
		}
	}
	deadline := time.Now().Add(e2eDaemonReapTimeout)
	for len(live) > 0 && time.Now().Before(deadline) {
		// Liveness goes through proclive, the probe every other owner uses: a
		// daemon this process cannot signal (EPERM — owned by another uid) is
		// alive, so it stays in the wait instead of reading as exited and
		// being dropped from the reaping without a kill attempt.
		live = slices.DeleteFunc(live, func(proc *os.Process) bool {
			return !proclive.Alive(proc.Pid)
		})
		if len(live) == 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	for _, proc := range live {
		_ = proc.Signal(syscall.SIGKILL)
	}
}
