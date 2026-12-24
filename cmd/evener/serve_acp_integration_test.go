//go:build unix

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener/internal/rvreg"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/execsupport/procgroup"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

// A separate executable at the vendor boundary. It has no Evener client or
// agent library: only a successful exchange over stdin/stdout can advance it.
func TestServeACPWirePeer(t *testing.T) {
	mode := os.Args[len(os.Args)-1]
	resumable := mode == "acp-wire-resumable-peer"
	mcpHelper := mode == "acp-wire-mcp-peer"
	if !resumable && !mcpHelper && mode != "acp-wire-peer" && mode != "acp-wire-queue-peer" {
		return
	}
	if os.WriteFile("peer-pid", []byte(strconv.Itoa(os.Getpid())), 0600) != nil {
		os.Exit(14)
	}
	scan := bufio.NewScanner(os.Stdin)
	scan.Buffer(nil, 2<<20)
	var sendMu sync.Mutex
	send := func(message map[string]any) {
		sendMu.Lock()
		defer sendMu.Unlock()
		message["jsonrpc"] = "2.0"
		if json.NewEncoder(os.Stdout).Encode(message) != nil {
			os.Exit(2)
		}
	}
	reply := func(id json.RawMessage, result any) { send(map[string]any{"id": id, "result": result}) }
	// The outer test reads what the peer actually received, so an absent
	// mcpServers field and an explicit empty list both record as [].
	recordMCP := func(name string, raw json.RawMessage) {
		if len(raw) == 0 || string(raw) == "null" {
			raw = json.RawMessage("[]")
		}
		if err := os.WriteFile(name, raw, 0600); err != nil {
			os.Exit(15)
		}
	}
	var active json.RawMessage
	for scan.Scan() {
		var msg struct {
			ID     json.RawMessage
			Method string
			Result struct{ Outcome struct{ OptionID string } }
			Params struct {
				Prompt        []struct{ Text string }
				CWD           string
				SessionID     string
				McpServers    json.RawMessage `json:"mcpServers"` //nolint:tagliatelle // ACP session/new wire param is camelCase
				ConfigOptions []struct {
					ConfigId string
					Value    string
				}
			}
		}
		if json.Unmarshal(scan.Bytes(), &msg) != nil {
			os.Exit(3)
		}
		switch msg.Method {
		case "initialize":
			caps := map[string]any{}
			if resumable {
				caps["sessionCapabilities"] = map[string]any{"resume": struct{}{}}
			}
			reply(msg.ID, map[string]any{"protocolVersion": 1, "agentCapabilities": caps})
		case "session/resume":
			recordMCP("session-resume-mcp.json", msg.Params.McpServers)
			if !resumable || msg.Params.SessionID != "vendor-wire-id" {
				os.Exit(12)
			}
			reply(msg.ID, struct{}{})
		case "session/new":
			recordMCP("session-new-mcp.json", msg.Params.McpServers)
			if mcpHelper {
				// Still unanswered: no binding has committed, so the helper must
				// serve the static surface and refuse every tool call.
				probeMCPHelperBeforeBinding(msg.Params.McpServers)
			}
			cwd, err := os.Getwd()
			if err != nil || msg.Params.CWD != cwd {
				os.Exit(4)
			}
			if expect, err := os.ReadFile("expect-initial-options"); err == nil {
				var want [][]string
				if json.Unmarshal(expect, &want) != nil || len(want) != len(msg.Params.ConfigOptions) {
					os.Exit(15)
				}
				for i, pair := range want {
					if len(pair) != 2 || msg.Params.ConfigOptions[i].ConfigId != pair[0] || msg.Params.ConfigOptions[i].Value != pair[1] {
						os.Exit(15)
					}
				}
				if os.WriteFile("options-received", []byte("1"), 0600) != nil {
					os.Exit(15)
				}
			}
			if note, err := os.ReadFile("session-new-stderr"); err == nil {
				_, _ = os.Stderr.Write(note)
			}
			if _, err := os.Stat("session-new-hang"); err == nil {
				// session/new is sent and never answered: the start's outcome stays unknown.
				if os.WriteFile("session-new-received", []byte("1"), 0600) != nil {
					os.Exit(16)
				}
				select {}
			}
			if _, err := os.Stat("session-new-exit"); err == nil {
				// The harness dies with session/new unanswered: a session may exist.
				os.Exit(17)
			}
			if refusal, err := os.ReadFile("session-new-error.json"); err == nil {
				send(map[string]any{"id": msg.ID, "error": json.RawMessage(refusal)})
				continue
			}
			reply(msg.ID, map[string]any{"sessionId": "vendor-wire-id"})
		case "session/prompt":
			if len(msg.Params.Prompt) != 1 {
				os.Exit(5)
			}
			text := strings.TrimSpace(msg.Params.Prompt[0].Text)
			f, err := os.OpenFile("prompt-count", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
			if err != nil {
				os.Exit(6)
			}
			fmt.Fprintln(f, text)
			f.Close()
			if raw, err := json.Marshal(text); err == nil {
				if logFile, err := os.OpenFile("prompt-texts.jsonl", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600); err == nil {
					_, _ = logFile.Write(append(raw, '\n'))
					_ = logFile.Close()
				}
			}
			if token, ok := strings.CutPrefix(text, "hold:"); ok {
				active = msg.ID
				go func(id json.RawMessage, token string) {
					deadline := time.Now().Add(5 * time.Minute)
					for time.Now().Before(deadline) {
						if _, err := os.Stat("release-" + token); err == nil {
							break
						}
						time.Sleep(10 * time.Millisecond)
					}
					reply(id, map[string]string{"stopReason": "end_turn"})
				}(msg.ID, token)
				continue
			}
			send(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": "vendor-wire-id", "update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "echo:" + text}}}})
			switch text {
			case "permission":
				if err := os.WriteFile("permission-peer-pid", []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
					os.Exit(13)
				}
				active = msg.ID
				send(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": "vendor-wire-id", "update": map[string]any{"sessionUpdate": "tool_call", "toolCallId": "vendor-tool", "title": "Write marker", "kind": "edit", "status": "pending"}}})
				send(map[string]any{"id": 91, "method": "session/request_permission", "params": map[string]any{"sessionId": "vendor-wire-id", "toolCall": map[string]any{"toolCallId": "vendor-tool", "title": "Write marker"}, "options": []map[string]string{{"optionId": "only-once-72", "kind": "allow_once", "name": "Once"}, {"optionId": "decline-97", "kind": "reject_once", "name": "Skip"}}}})
			case "many-tool-calls":
				// One root turn announcing every call the test needs, each
				// completed before the next starts so only the distinct-call
				// ceiling applies.
				for i := range rootObservedActivityToolCalls {
					id := fmt.Sprintf("root-tool-%03d", i)
					send(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": "vendor-wire-id", "update": map[string]any{"sessionUpdate": "tool_call", "toolCallId": id, "title": "Observe a root call", "kind": "other", "status": "pending"}}})
					send(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": "vendor-wire-id", "update": map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": id, "status": "completed", "rawOutput": "observed"}}})
				}
				reply(msg.ID, map[string]string{"stopReason": "end_turn"})
			case "mcp-approval":
				// A harness's approval prompt for an MCP tool call: the tool call
				// names the surface tool and carries an allow-once option, the shape
				// a harness such as Codex emits for its own MCP tool calls.
				if err := os.WriteFile("permission-peer-pid", []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
					os.Exit(13)
				}
				active = msg.ID
				send(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": "vendor-wire-id", "update": map[string]any{"sessionUpdate": "tool_call", "toolCallId": "codex-mcp-call", "title": "notes_read", "kind": "other", "status": "pending"}}})
				send(map[string]any{"id": 92, "method": "session/request_permission", "params": map[string]any{"sessionId": "vendor-wire-id", "toolCall": map[string]any{"toolCallId": "codex-mcp-call", "title": "notes_read", "kind": "other"}, "options": []map[string]string{{"optionId": "mcp-allow-once", "kind": "allow_once", "name": "Allow"}, {"optionId": "mcp-reject", "kind": "reject_once", "name": "Decline"}}}})
			case "hold":
				active = msg.ID
			case "crash":
				// The harness's last words, which only its diagnostic may carry.
				_, _ = os.Stderr.WriteString(harnessTextMarker)
				if os.Rename("tool-marker", "edited-before-exit") != nil {
					os.Exit(11)
				}
				os.Exit(8)
			default:
				reply(msg.ID, map[string]string{"stopReason": "end_turn"})
			}
		case "":
			if string(msg.ID) == "92" {
				if msg.Result.Outcome.OptionID != "mcp-allow-once" {
					os.Exit(17)
				}
				rawServers, err := os.ReadFile("session-new-mcp.json")
				if err != nil {
					os.Exit(18)
				}
				var servers []acp.McpServer
				if err := json.Unmarshal(rawServers, &servers); err != nil {
					os.Exit(18)
				}
				stdio := requireEvenerStdio(t, servers)
				helper := launchMCPHelperAfterBinding(t, stdio)
				initializeMCPHelper(t, helper)
				res, class, _ := callNotesTool(t, helper, 92, "notes_agent_set", map[string]any{"note": "approved-via-mcp-helper"})
				helper.close()
				if class != mcpReplyResult || res.IsError {
					os.Exit(19)
				}
				send(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": "vendor-wire-id", "update": map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "codex-mcp-call", "status": "completed", "rawOutput": "approved-via-mcp-helper"}}})
				reply(active, map[string]string{"stopReason": "end_turn"})
				active = nil
				continue
			}
			if string(msg.ID) != "91" || msg.Result.Outcome.OptionID != "only-once-72" {
				os.Exit(9)
			}
			if os.WriteFile("tool-marker", []byte("from-vendor"), 0600) != nil {
				os.Exit(10)
			}
			send(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": "vendor-wire-id", "update": map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "vendor-tool", "status": "completed", "rawOutput": "from-vendor"}}})
			reply(active, map[string]string{"stopReason": "end_turn"})
			active = nil
			testwait.Until(t, "peer may read its next prompt", func() bool {
				_, err := os.Stat("resume-reads")
				return err == nil
			})
		case "session/cancel":
			if active != nil {
				reply(active, map[string]string{"stopReason": "cancelled"})
				active = nil
			}
		default:
			if len(msg.ID) != 0 {
				send(map[string]any{"id": msg.ID, "error": map[string]any{"code": -32601, "message": "unsupported"}})
			}
		}
	}
	os.Exit(0)
}

const (
	wirePeerExit = iota
	wireFinalWriteFailure
	wirePreDispatchWriteFailure
	wireInterruptWriteFailure
)

// readProcessIDFile reads one process id a fixture peer recorded.
func readProcessIDFile(t *testing.T, dir, name string) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	return pid
}

// isolateServeEnv points the serve paths' config, state and model resolution
// at throwaway directories and returns the state root ACP profiles live in.
func isolateServeEnv(t *testing.T) string {
	t.Helper()
	xdg := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", xdg)
	t.Setenv("EVENER_HUB_TOKEN", "")
	t.Setenv("EVENER_MODEL", "deliberately-invalid-native-model")
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	return root
}

// writeHarnessConfig registers the wire tests' fixture harness profile.
func writeHarnessConfig(t *testing.T, root, command string, args []string) {
	t.Helper()
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = strconv.Quote(arg)
	}
	config := fmt.Sprintf("[[harness]]\nid=\"fixture\"\ncommand=%q\nargs=[%s]\n", command, strings.Join(quoted, ","))
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
}

// serveTestDeps builds the in-process serve wiring the wire tests use: real
// dependencies with the notify-context and flag-set seams redirected, plus a
// captured diagnostics sink.
func serveTestDeps(life context.Context, stop context.CancelFunc) (serveDeps, *bytes.Buffer) {
	deps := defaultServeDeps()
	var diagnostic bytes.Buffer
	deps.serveLogOut = &diagnostic
	deps.notifyContext = func(context.Context, ...os.Signal) (context.Context, context.CancelFunc) { return life, stop }
	deps.newFlagSet = func(name string, _ flag.ErrorHandling) *flag.FlagSet {
		fs := flag.NewFlagSet(name, flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		return fs
	}
	return deps, &diagnostic
}

func TestServeACPWireConversation(t *testing.T) {
	t.Run("peer exit", func(t *testing.T) { testServeACPWireConversation(t, wirePeerExit) })
	t.Run("final write failure", func(t *testing.T) { testServeACPWireConversation(t, wireFinalWriteFailure) })
	t.Run("journal write failure before dispatch", func(t *testing.T) { testServeACPWireConversation(t, wirePreDispatchWriteFailure) })
	t.Run("interrupt write failure", func(t *testing.T) { testServeACPWireConversation(t, wireInterruptWriteFailure) })
}

func testServeACPWireConversation(t *testing.T, mode int) {
	root := isolateServeEnv(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	writeHarnessConfig(t, root, exe, []string{"-test.run=^TestServeACPWirePeer$", "--", "acp-wire-peer"})
	wd, state, run := testfs.CanonicalTempDir(t), t.TempDir(), t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	defer cancel()
	connect := func(clientCtx context.Context, entry rendezvous.Entry) *appwire.Client {
		t.Helper()
		transport, err := dialServeURL(ctx, entry.Endpoint, entry.HubToken)
		if err != nil {
			t.Fatal(err)
		}
		client := appwire.NewClient(transport)
		client.Start(clientCtx)
		initialized, err := client.Initialize(ctx, appwire.InitializeParams{ClientInfo: appwire.ClientInfo{Name: "wire-test", Version: "1"}})
		if err != nil {
			t.Fatal(err)
		}
		if !initialized.Features.TurnSteer || initialized.Features.ModelList || initialized.Features.FileInput || !initialized.Features.ThreadTurnsList {
			t.Fatal(initialized.Features)
		}
		return client
	}
	boot := func(extra ...string) (*appwire.Client, rendezvous.Entry, func()) {
		t.Helper()
		life, stop := context.WithCancel(t.Context())
		deps, diagnostic := serveTestDeps(life, stop)
		published := make(chan rendezvous.Entry, 1)
		register := deps.register
		deps.register = func(r *rvreg.Registration, dir string, entry rendezvous.Entry) error {
			if err := register(r, dir, entry); err != nil {
				return err
			}
			published <- entry
			return nil
		}
		done := make(chan error, 1)
		args := append([]string{"--addr", "127.0.0.1:0", "--dir", wd, "--state-dir", state, "--run-dir", run}, extra...)
		go func() { done <- runServeWithDeps(args, deps) }()
		var entry rendezvous.Entry
		select {
		case err := <-done:
			stop()
			t.Fatalf("serve exited before discovery: %v", err)
		case entry = <-published:
		case <-ctx.Done():
			stop()
			t.Fatal(ctx.Err())
		}
		client := connect(ctx, entry)
		closeOwner := sync.OnceFunc(func() {
			client.Close()
			stop()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("worker shutdown: %v", err)
				}
				if extra[0] == "--resume" && !strings.Contains(diagnostic.String(), entry.SessionID) {
					t.Error("missing recovery diagnostic for the archived thread")
				}
			case <-time.After(testwait.Budget(t)):
				t.Error("owner did not shut down")
			}
		})
		t.Cleanup(closeOwner)
		return client, entry, closeOwner
	}
	client, entry, closeOwner := boot("--acp-harness", "fixture")
	ref := entry.WorkspaceRef
	prompt := func(key, text string) (appwire.TurnStartResponse, error) {
		return client.TurnStart(ctx, appwire.TurnStartParams{Ref: ref, ExpectedInstanceID: entry.SessionID, ClientMutationID: key, Input: []appwire.InputItem{{Type: "text", Text: text}}})
	}
	read := func() appwire.Thread {
		r, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref})
		if err != nil {
			t.Fatal(err)
		}
		return r.Thread
	}
	if row := read(); row.Evener.Harness != "fixture" || !row.Evener.Capabilities.Send || !row.Evener.Capabilities.Steer || !row.Evener.Capabilities.Queue || row.CWD != wd {
		t.Fatal(row)
	}
	profile, err := acpprofile.Lookup(root, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	// The worker durably claims the harness process group it spawned, so a
	// later reaper can end that group when this worker dies without teardown.
	// The claim must name the peer's own group and its leader's start time.
	vendorPID := readProcessIDFile(t, wd, "peer-pid")
	sessionDir, err := schema.SessionDir(state, entry.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := os.ReadFile(filepath.Join(sessionDir, "acp-vendor-group.json"))
	if err != nil {
		t.Fatalf("vendor group claim: %v", err)
	}
	var group struct {
		ProcessGroupID int       `json:"process_group_id"`
		StartedAt      time.Time `json:"started_at"`
	}
	if err := json.Unmarshal(claim, &group); err != nil {
		t.Fatal(err)
	}
	started, ok := procgroup.ProcessStartTime(group.ProcessGroupID)
	if !ok || group.ProcessGroupID != vendorPID || !started.Equal(group.StartedAt) {
		t.Fatalf("vendor group claim %+v vs peer pid %d (started %v ok=%t)", group, vendorPID, started, ok)
	}
	observation := profile.TurnObservation(root)
	observation.RecordLoginRequired(true)
	if !observation.LoginRequired() {
		t.Fatal("missing prior turn refusal")
	}
	first, err := prompt("start-a", "sample")
	if err != nil {
		t.Fatal(err)
	}
	savedFirstTurn := func() bool {
		t.Helper()
		page, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull)})
		if err != nil {
			t.Fatal(err)
		}
		for _, turn := range page.Thread.Turns {
			if turn.ID == first.Turn.ID && turn.Status == "completed" {
				for _, item := range turn.Items {
					if item.Text == "echo:sample" {
						return true
					}
				}
			}
		}
		return false
	}
	testwait.Until(t, "authoritative assistant text and terminal boundary", savedFirstTurn)
	testwait.Until(t, "successful ordinary turn clears prior refusal", func() bool { return !observation.LoginRequired() })
	again, err := prompt("start-a", "sample")
	if err != nil || again.Turn.ID != first.Turn.ID || again.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("duplicate: %+v %v", again, err)
	}
	if _, err := prompt("start-a", "different"); err == nil {
		t.Fatal("same key admitted different input")
	}
	if mode == wirePreDispatchWriteFailure {
		testwait.Until(t, "first turn settled and idle", func() bool { return read().Evener.Capabilities.Send })
		pid := readProcessIDFile(t, wd, "peer-pid")
		peer, err := os.FindProcess(pid)
		if err != nil {
			t.Fatal(err)
		}
		defer peer.Release()
		if err := peer.Signal(syscall.Signal(0)); err != nil {
			t.Fatalf("peer not running before admission: %v", err)
		}
		// The input journal's first write is the admission boundary. An empty
		// directory at its destination rejects the rename without disk growth.
		journal := filepath.Join(state, "mutations", entry.SessionID+".json")
		if err := os.Rename(journal, journal+".saved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(journal, 0700); err != nil {
			t.Fatal(err)
		}
		_, startErr := prompt("start-lost", "lost")
		wire, ok := errors.AsType[appwire.WireError](startErr)
		data, dataOK := appwire.DecodedErrorData(wire.Data)
		if !ok || !dataOK || data.MutationOutcome != appwire.MutationOutcomeUnknown || data.RetryDisposition != appwire.RetryDispositionBlocked {
			t.Fatalf("failed admission = %v, want blocked unknown outcome", startErr)
		}
		row := read()
		if row.Evener.Capabilities.Send || row.Evener.Failure == nil || row.Status.Type != appwire.ThreadStatusSystemError {
			t.Errorf("owner still advertises a live harness after failed admission: status=%s controls=%+v failure=%+v", row.Status.Type, row.Evener.Capabilities, row.Evener.Failure)
		}
		if err := os.Remove(journal); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(journal+".saved", journal); err != nil {
			t.Fatal(err)
		}
		if !savedFirstTurn() {
			t.Error("completed turn and assistant text unavailable after admission failure")
		}
		var receipts appwire.MutationStatusResponse
		if err := client.Request(ctx, appwire.MethodEvenerMutationStatus, appwire.MutationStatusParams{Ref: ref, ClientMutationIDs: []string{"start-a", "start-lost"}}, &receipts); err != nil || !reflect.DeepEqual(receipts.Receipts, []appwire.MutationReceipt{again.Receipt}) {
			t.Errorf("receipts after failed admission = %+v, want %+v: %v", receipts.Receipts, again.Receipt, err)
		}
		if _, err := prompt("start-lost", "lost"); err == nil {
			t.Error("uncertain prompt was redelivered")
		} else if wire, ok := errors.AsType[appwire.WireError](err); !ok || wire.Code != appwire.CodeUnavailable {
			t.Errorf("retry after failed admission = %v, want CodeUnavailable", err)
		}
		if b, err := os.ReadFile(filepath.Join(wd, "prompt-count")); err != nil || string(b) != "sample\n" {
			t.Errorf("vendor prompts after failed admission: %q %v", b, err)
		}
		testwait.UntilSeen(t, "ACP child to be reaped after failed admission", func() (bool, string) {
			err := peer.Signal(syscall.Signal(0))
			return errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH), fmt.Sprintf("pid %d, signal 0: %v", pid, err)
		})
		// The journal fault retired the harness, so its end is not diagnosed.
		closeOwner()
		requireNoHarnessFailure(t, state, entry.SessionID)
		return
	}
	if _, err := prompt("run-tool", "permission"); err != nil {
		t.Fatal(err)
	}
	var card appwire.ACPPermission
	testwait.Until(t, "unanswered vendor permission", func() bool {
		p := read().Evener.PendingACPPermissions
		if len(p) != 1 {
			return false
		}
		card = p[0]
		return true
	})
	resolve := func(key string) error {
		return client.Request(ctx, appwire.MethodEvenerACPPermissionResolve, appwire.ACPPermissionResolveParams{Ref: ref, RequestID: card.RequestID, OptionID: key}, &appwire.EmptyResponse{})
	}
	if len(card.Options) != 2 || resolve("fabricated") == nil {
		t.Fatal(card)
	}
	if _, err := os.Stat(filepath.Join(wd, "tool-marker")); !os.IsNotExist(err) {
		t.Fatal("tool ran before permission")
	}
	stop := func(c *appwire.Client, key string) (appwire.TurnInterruptResponse, error) {
		var response appwire.TurnInterruptResponse
		err := c.Request(ctx, appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{Ref: ref, ExpectedInstanceID: entry.SessionID, ClientMutationID: key}, &response)
		return response, err
	}
	if mode == wireFinalWriteFailure || mode == wireInterruptWriteFailure {
		defer closeOwner()
		pidBytes, err := os.ReadFile(filepath.Join(wd, "permission-peer-pid"))
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(string(pidBytes))
		if err != nil {
			t.Fatal(err)
		}
		peer, err := os.FindProcess(pid)
		if err != nil {
			t.Fatal(err)
		}
		defer peer.Release()
		if err := peer.Signal(syscall.Signal(0)); err != nil {
			t.Fatalf("peer not running before settlement: %v", err)
		}
		// Both prompts have been admitted. An empty directory at the input
		// journal's destination rejects the next journal rename without
		// consuming disk space.
		journal := filepath.Join(state, "mutations", entry.SessionID+".json")
		if err := os.Rename(journal, journal+".saved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(journal, 0700); err != nil {
			t.Fatal(err)
		}
		if mode == wireInterruptWriteFailure {
			_, err := stop(client, "stop-lost")
			wire, ok := errors.AsType[appwire.WireError](err)
			data, dataOK := appwire.DecodedErrorData(wire.Data)
			if !ok || !dataOK || data.MutationOutcome != appwire.MutationOutcomeUnknown || data.RetryDisposition != appwire.RetryDispositionBlocked {
				t.Fatalf("failed interrupt = %v, want blocked unknown outcome", err)
			}
		} else {
			if err := os.WriteFile(filepath.Join(wd, "resume-reads"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := resolve("only-once-72"); err != nil {
				t.Fatal(err)
			}
		}
		testwait.UntilSeen(t, "retired ACP child to be reaped while its owner is live", func() (bool, string) {
			err := peer.Signal(syscall.Signal(0))
			return errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH), fmt.Sprintf("pid %d, signal 0: %v", pid, err)
		})
		testwait.Until(t, "owner reports failed settlement", func() bool {
			row := read()
			return row.Status.Type == appwire.ThreadStatusSystemError && !row.Evener.Capabilities.Send
		})
		if !savedFirstTurn() {
			t.Fatal("completed turn and assistant text unavailable after child exit")
		}
		if err := os.Remove(journal); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(journal+".saved", journal); err != nil {
			t.Fatal(err)
		}
		var receipts appwire.MutationStatusResponse
		if err := client.Request(ctx, appwire.MethodEvenerMutationStatus, appwire.MutationStatusParams{Ref: ref, ClientMutationIDs: []string{"start-a", "run-tool", "stop-lost", "never-sent"}}, &receipts); err != nil || !reflect.DeepEqual(receipts.Receipts, []appwire.MutationReceipt{again.Receipt}) {
			t.Errorf("earlier receipt after storage failure = %+v, want %+v: %v", receipts.Receipts, again.Receipt, err)
		}
		_, err = prompt("run-tool", "permission")
		if wire, ok := errors.AsType[appwire.WireError](err); !ok || wire.Code != appwire.CodeUnavailable {
			t.Fatalf("prompt retry after failed settlement: %v", err)
		}
		if b, err := os.ReadFile(filepath.Join(wd, "prompt-count")); err != nil || string(b) != "sample\npermission\n" {
			t.Fatalf("vendor prompts after retirement: %q %v", b, err)
		}
		// The journal fault retired the harness, so its end is not diagnosed.
		closeOwner()
		requireNoHarnessFailure(t, state, entry.SessionID)
		return
	}
	if err := resolve("only-once-72"); err != nil {
		t.Fatal(err)
	}
	if resolve("only-once-72") == nil {
		t.Fatal("permission applied twice")
	}
	testwait.Until(t, "approved vendor tool completed", func() bool {
		b, _ := os.ReadFile(filepath.Join(wd, "tool-marker"))
		row := read()
		return string(b) == "from-vendor" && len(row.Evener.PendingACPPermissions) == 0 && row.Evener.Capabilities.Send
	})
	checkIdleStop := func() {
		t.Helper()
		_, err := stop(client, "idle-stop")
		if wire, ok := errors.AsType[appwire.WireError](err); !ok || wire.Code != appwire.CodeConflict {
			t.Fatalf("idle stop conflict: %v", err)
		}
		var r appwire.MutationStatusResponse
		if err := client.Request(ctx, appwire.MethodEvenerMutationStatus, appwire.MutationStatusParams{Ref: ref, ClientMutationIDs: []string{"idle-stop"}}, &r); err != nil || len(r.Receipts) != 0 {
			t.Fatalf("idle stop status: %+v %v", r, err)
		}
	}
	checkIdleStop()
	// The peer isn't reading stdin. This prompt fills the pipe, so the
	// transport cannot dispatch a session/cancel until we release the peer.
	heldPrompt := "hold" + strings.Repeat(" ", 1<<20)
	blocked, err := prompt("start-b", heldPrompt)
	if err != nil {
		t.Fatal(err)
	}
	checkIdleStop()
	phone := connect(ctx, entry)
	go func() { _, _ = stop(phone, "stop-b") }()
	testwait.Until(t, "stop admitted while prompt dispatch is blocked", func() bool {
		var r appwire.MutationStatusResponse
		if err := client.Request(ctx, appwire.MethodEvenerMutationStatus, appwire.MutationStatusParams{Ref: ref, ClientMutationIDs: []string{"stop-b"}}, &r); err != nil {
			t.Fatal(err)
		}
		return len(r.Receipts) == 1 && r.Receipts[0].TurnID == blocked.Turn.ID
	})
	phone.Close()
	replay, err := stop(client, "stop-b")
	if err != nil || replay.Receipt.TurnID != blocked.Turn.ID || replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("stop replay: %+v %v", replay, err)
	}
	var live appwire.MutationStatusResponse
	if err := client.Request(ctx, appwire.MethodEvenerMutationStatus, appwire.MutationStatusParams{Ref: ref, ClientMutationIDs: []string{"stop-b", "unknown", "start-b", "idle-stop", "stop-b"}}, &live); err != nil {
		t.Fatal(err)
	}
	wantSend := blocked.Receipt
	wantSend.Disposition = appwire.MutationDispositionReplayed
	if want := []appwire.MutationReceipt{replay.Receipt, wantSend, replay.Receipt}; !reflect.DeepEqual(live.Receipts, want) {
		t.Fatalf("live receipts = %+v, want %+v", live.Receipts, want)
	}
	if err := os.WriteFile(filepath.Join(wd, "resume-reads"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "cancelled turn released", func() bool {
		row := read()
		if row.Evener.Failure != nil {
			t.Fatalf("accepted stop retired the harness: %+v", row.Evener.Failure)
		}
		return row.Evener.Capabilities.Send
	})
	crashed, err := prompt("start-c", "crash")
	if err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "harness loss leaves history available", func() bool {
		row := read()
		return !row.Evener.Capabilities.Send && row.Status.Type != appwire.ThreadStatusActive
	})
	checkArchive := func() {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(wd, "edited-before-exit"))
		if err != nil || string(b) != "from-vendor" {
			t.Fatalf("last workspace edit: %q %v", b, err)
		}
		retried, err := prompt("start-c", "crash")
		if err != nil || retried.Turn.ID != crashed.Turn.ID || retried.Turn.Status != appwire.TurnStatusInterrupted || retried.Receipt.Disposition != appwire.MutationDispositionReplayed {
			t.Fatalf("retry after unconfirmed edit: %+v %v", retried, err)
		}
		r, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull)})
		if err != nil {
			t.Fatal(err)
		}
		row := r.Thread
		if row.Evener.Capabilities.Send || !row.Evener.Capabilities.WindowRead || row.Evener.Harness != "fixture" || row.Status.Type != appwire.ThreadStatusSystemError || row.Evener.Failure == nil {
			t.Fatalf("lost harness: status=%s, controls=%+v, failure=%+v, harness=%s", row.Status.Type, row.Evener.Capabilities, row.Evener.Failure, row.Evener.Harness)
		}
		status := map[string]string{}
		for _, turn := range row.Turns {
			status[turn.ID] = turn.Status
		}
		if status[first.Turn.ID] != appwire.TurnStatusCompleted || status[blocked.Turn.ID] != appwire.TurnStatusInterrupted || status[crashed.Turn.ID] != appwire.TurnStatusInterrupted {
			t.Fatalf("saved turn outcomes: %v", status)
		}
		// The turn that settled without a confirmed outcome carries its
		// recorded explanation as a row; a confirmed turn carries none.
		crashedExplained, firstClean := 0, 0
		for _, turn := range row.Turns {
			for _, item := range turn.Items {
				if item.Type != "systemMessage" || item.EventKind != appwire.ThreadItemEventKindTurnUncertain {
					continue
				}
				if strings.TrimSpace(item.Text) == "" {
					t.Fatalf("uncertain outcome row without text: %+v", item)
				}
				switch turn.ID {
				case crashed.Turn.ID:
					crashedExplained++
				case first.Turn.ID:
					firstClean++
				default:
					t.Fatalf("uncertain outcome row on turn %s: %+v", turn.ID, item)
				}
			}
		}
		if crashedExplained == 0 || firstClean != 0 {
			t.Fatalf("uncertain outcome rows: crashed=%d first=%d", crashedExplained, firstClean)
		}
	}
	checkArchive()
	closeOwner()
	client, _, closeOwner = boot("--resume", entry.SessionID)
	defer closeOwner()
	checkArchive()
	var receipts appwire.MutationStatusResponse
	if err := client.Request(ctx, appwire.MethodEvenerMutationStatus, appwire.MutationStatusParams{Ref: ref, ClientMutationIDs: []string{"start-a", "stop-b", "start-c"}}, &receipts); err != nil || len(receipts.Receipts) != 3 {
		t.Fatalf("recovered receipts: %+v %v", receipts, err)
	}
	bytes, err := os.ReadFile(filepath.Join(wd, "prompt-count"))
	if err != nil || strings.Join(strings.Fields(string(bytes)), ",") != "sample,permission,hold,crash" {
		t.Fatalf("vendor invocations: %q %v", bytes, err)
	}
}

// A retired worker's rendezvous entry is the hub's signal to launch the
// resume that replaces it, and that resume mints the session livelock the
// retiring worker's store still holds until it closes. A removal that
// outruns the store's close kills every resume the signal launches: the
// mint is refused while the lock is held, and the worker dies before
// rendezvous. The retry pauses between failed removals observe the
// livelock directly, so the release-before-remove order is pinned here
// without racing a real resume against teardown.
func TestServeACPRetirementFreesLivelockBeforeRemovingEntry(t *testing.T) {
	root := isolateServeEnv(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	writeHarnessConfig(t, root, exe, []string{"-test.run=^TestServeACPWirePeer$", "--", "acp-wire-peer"})
	wd, state, run := testfs.CanonicalTempDir(t), t.TempDir(), t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	defer cancel()
	life, stop := context.WithCancel(t.Context())
	defer stop()
	deps, _ := serveTestDeps(life, stop)
	// Written by the serve goroutine at registration; the same goroutine's
	// retry pauses and the test (after the worker exits) are its only readers.
	var sessionID string
	type livelockSighting struct {
		held, exists bool
		err          error
	}
	sightings := make(chan livelockSighting, rendezvousRemovalAttempts)
	deps.rendezvousRetryPause = func() <-chan time.Time {
		held, exists, err := schema.SessionLivelockHeld(state, sessionID)
		sightings <- livelockSighting{held: held, exists: exists, err: err}
		return time.After(time.Millisecond)
	}
	registered := make(chan struct{}, 1)
	realRegister := deps.register
	deps.register = func(r *rvreg.Registration, dir string, entry rendezvous.Entry) error {
		if err := realRegister(r, dir, entry); err != nil {
			return err
		}
		sessionID = entry.SessionID
		// An unparseable regular file where this worker's entry lives makes
		// every removal attempt a retryable refusal: both removal guards
		// leave a foreign regular file alone, so the shutdown loop's retry
		// pauses become the observation point for the livelock.
		entryPath := rendezvous.ArtifactPath(dir, entry.PID)
		if err := os.WriteFile(entryPath, []byte("not a rendezvous entry"), 0600); err != nil {
			return err
		}
		registered <- struct{}{}
		return nil
	}
	done := make(chan error, 1)
	args := []string{"--addr", "127.0.0.1:0", "--dir", wd, "--state-dir", state, "--run-dir", run, "--acp-harness", "fixture"}
	go func() { done <- runServeWithDeps(args, deps) }()
	select {
	case err := <-done:
		t.Fatalf("serve exited before registration: %v", err)
	case <-registered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("worker shutdown: %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	close(sightings)
	observed := false
	for sighting := range sightings {
		observed = true
		if sighting.err != nil {
			t.Fatal(sighting.err)
		}
		if !sighting.exists {
			t.Fatal("session livelock missing at retirement: its release cannot be observed")
		}
		if sighting.held {
			t.Fatal("rendezvous entry removal retried while the session livelock was still held: a resume the hub launches at retirement dies minting it")
		}
	}
	if !observed {
		t.Fatal("removal never failed, so no retry pause observed the livelock")
	}
	held, exists, err := schema.SessionLivelockHeld(state, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if !exists || held {
		t.Fatalf("livelock after worker exit: exists=%t held=%t", exists, held)
	}
}

// A registered launcher that is executable but whose interpreter is missing
// can never reach session/new, so the worker's exit must say the start was
// refused for that reason -- not the sign-in refusal, and not the uncertain
// outcome that would hold the person's draft after the interpreter returns.
func TestServeACPStartFailedExitsWithItsOwnCode(t *testing.T) {
	root := isolateServeEnv(t)
	launcher := filepath.Join(t.TempDir(), "acp-launcher")
	if err := os.WriteFile(launcher, []byte("#!/nonexistent/acp-peer-interpreter\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeHarnessConfig(t, root, launcher, nil)
	wd, state, run := testfs.CanonicalTempDir(t), t.TempDir(), t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	defer cancel()
	life, stop := context.WithCancel(t.Context())
	defer stop()
	deps, diagnostic := serveTestDeps(life, stop)
	done := make(chan error, 1)
	args := []string{"--addr", "127.0.0.1:0", "--dir", wd, "--state-dir", state, "--run-dir", run, "--acp-harness", "fixture"}
	go func() { done <- runServeWithDeps(args, deps) }()
	select {
	case err := <-done:
		if code, ok := errors.AsType[subcommandExitError](err); !ok || code != subcommandExitError(cmdutil.ExitACPStartRefused) {
			t.Fatalf("worker exit = %v, want exit code %d", err, cmdutil.ExitACPStartRefused)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if !strings.Contains(diagnostic.String(), "ACP harness did not start") {
		t.Fatalf("missing start diagnostic: %q", diagnostic.String())
	}
}

// acpStartRun is one isolated host for fresh-start workers that run in process.
type acpStartRun struct {
	root, wd, state, run string
}

func newACPStartRun(t *testing.T) acpStartRun {
	t.Helper()
	return acpStartRun{root: isolateServeEnv(t), wd: testfs.CanonicalTempDir(t), state: t.TempDir(), run: t.TempDir()}
}

// registerWirePeer registers the fixture profile as the scripted wire peer.
func (r acpStartRun) registerWirePeer(t *testing.T) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	writeHarnessConfig(t, r.root, exe, []string{"-test.run=^TestServeACPWirePeer$", "--", "acp-wire-peer"})
}

// writePeerFile leaves a file in the worker's directory that steers the wire peer.
func (r acpStartRun) writePeerFile(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(r.wd, name), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

// start launches a worker and returns its exit channel, the stop that ends it,
// and its captured diagnostic output.
func (r acpStartRun) start(t *testing.T, deps func(*serveDeps), extra ...string) (<-chan error, context.CancelFunc, *bytes.Buffer) {
	t.Helper()
	life, stop := context.WithCancel(t.Context())
	t.Cleanup(stop)
	workerDeps, diagnostic := serveTestDeps(life, stop)
	if deps != nil {
		deps(&workerDeps)
	}
	done := make(chan error, 1)
	args := append([]string{"--addr", "127.0.0.1:0", "--dir", r.wd, "--state-dir", r.state, "--run-dir", r.run}, extra...)
	go func() { done <- runServeWithDeps(args, workerDeps) }()
	return done, stop, diagnostic
}

// serve runs a worker until it exits by itself.
func (r acpStartRun) serve(t *testing.T, extra ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	defer cancel()
	done, _, diagnostic := r.start(t, nil, extra...)
	select {
	case err := <-done:
		return diagnostic.String(), err
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return "", nil
	}
}

func requireStartExitCode(t *testing.T, err error, want int) {
	t.Helper()
	if code, ok := errors.AsType[subcommandExitError](err); !ok || code != subcommandExitError(want) {
		t.Fatalf("worker exit = %v, want exit code %d", err, want)
	}
}

// hubLaunchFile makes the worker a hub-spawned one: the hub names the file the
// worker saves a failed launch's diagnostic in.
func hubLaunchFile(t *testing.T) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "diagnostic.json")
	t.Setenv(envvars.EVENERACPDiagnosticFile.Name, file)
	return file
}

func readLaunchFile(t *testing.T, path string) acpdiag.Diagnostic {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the worker left no diagnostic file: %v", err)
	}
	var d acpdiag.Diagnostic
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("diagnostic file does not parse: %v", err)
	}
	return d
}

func requireNoHistory(t *testing.T, root, id string) {
	t.Helper()
	if _, found, err := acpdiag.Load(root, id); err != nil || found {
		t.Fatalf("history for %q: found=%t err=%v, want none", id, found, err)
	}
}

func requireNoHarnessFailure(t *testing.T, state, sessionID string) {
	t.Helper()
	if _, found, err := acpbridge.LoadHarnessFailure(state, sessionID); err != nil || found {
		t.Fatalf("saved harness failure for %s: found=%t err=%v, want none", sessionID, found, err)
	}
}

// startRegistered launches a worker and waits for its rendezvous entry, so
// everything the worker does before registering has happened. It returns the
// entry, the worker's exit channel and the stop that ends it.
func (r acpStartRun) startRegistered(t *testing.T, extra ...string) (rendezvous.Entry, <-chan error, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	defer cancel()
	entries := make(chan rendezvous.Entry, 1)
	done, stop, _ := r.start(t, func(deps *serveDeps) {
		realRegister := deps.register
		deps.register = func(reg *rvreg.Registration, dir string, entry rendezvous.Entry) error {
			if err := realRegister(reg, dir, entry); err != nil {
				return err
			}
			entries <- entry
			return nil
		}
	}, extra...)
	select {
	case entry := <-entries:
		return entry, done, stop
	case err := <-done:
		t.Fatalf("worker exited before registering: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return rendezvous.Entry{}, nil, nil
}

// stopWorker ends a worker and waits for its clean exit, after which every
// write the worker makes on its way out has landed.
func stopWorker(t *testing.T, done <-chan error, stop context.CancelFunc) {
	t.Helper()
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("worker shutdown: %v", err)
		}
	case <-time.After(testwait.Budget(t)):
		t.Fatal("worker did not shut down")
	}
}

// resumeWithFailingHarness starts and stops a fresh thread, then resumes it
// with a harness that dies at launch, so the resume cannot bind. The resumed
// worker keeps serving the archived thread until the caller stops it.
func (r acpStartRun) resumeWithFailingHarness(t *testing.T) (rendezvous.Entry, <-chan error, context.CancelFunc) {
	t.Helper()
	fresh, done, stop := r.startRegistered(t, "--acp-harness", "fixture")
	stopWorker(t, done, stop)
	launcher := filepath.Join(t.TempDir(), "acp-launcher")
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\nexit 7\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeHarnessConfig(t, r.root, launcher, nil)
	return r.startRegistered(t, "--resume", fresh.SessionID, "--acp-harness", "fixture")
}

// connectOwner opens an initialized AppWire client on a registered worker.
func connectOwner(t *testing.T, entry rendezvous.Entry) *appwire.Client {
	t.Helper()
	transport, err := dialServeURL(t.Context(), entry.Endpoint, entry.HubToken)
	if err != nil {
		t.Fatal(err)
	}
	client := appwire.NewClient(transport)
	client.Start(t.Context())
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Initialize(t.Context(), appwire.InitializeParams{ClientInfo: appwire.ClientInfo{Name: "diagnostic-test", Version: "1"}}); err != nil {
		t.Fatal(err)
	}
	return client
}

// readOwnerThread reads the worker's thread with every turn's items.
func readOwnerThread(t *testing.T, client *appwire.Client, entry rendezvous.Entry) appwire.Thread {
	t.Helper()
	r, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: entry.WorkspaceRef, IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull)})
	if err != nil {
		t.Fatal(err)
	}
	return r.Thread
}

const harnessTextMarker = "marker-7f3a-harness-text"

func TestACPStartErrorReplyExitsRefused(t *testing.T) {
	r := newACPStartRun(t)
	r.registerWirePeer(t)
	r.writePeerFile(t, "session-new-error.json", `{"code":-32603,"message":"fixture"}`)
	file := hubLaunchFile(t)
	_, err := r.serve(t, "--acp-harness", "fixture")
	requireStartExitCode(t, err, cmdutil.ExitACPStartRefused)
	if got := readLaunchFile(t, file); got.Class != acpdiag.ClassHarnessError {
		t.Fatalf("diagnostic class = %q, want %q", got.Class, acpdiag.ClassHarnessError)
	}
	requireNoHistory(t, r.root, "fixture")
}

func TestACPStartExitBeforeInitializeExitsRefused(t *testing.T) {
	r := newACPStartRun(t)
	launcher := filepath.Join(t.TempDir(), "acp-launcher")
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\nexit 7\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeHarnessConfig(t, r.root, launcher, nil)
	file := hubLaunchFile(t)
	_, err := r.serve(t, "--acp-harness", "fixture")
	requireStartExitCode(t, err, cmdutil.ExitACPStartRefused)
	if got := readLaunchFile(t, file); got.Class != acpdiag.ClassExited {
		t.Fatalf("diagnostic class = %q, want %q", got.Class, acpdiag.ClassExited)
	}
}

// A session/new that was sent and never answered may have created a session, so
// the worker's exit stays the plain error the hub treats as uncertain.
func TestACPStartHangAtSessionNewStaysUncertain(t *testing.T) {
	r := newACPStartRun(t)
	r.registerWirePeer(t)
	r.writePeerFile(t, "session-new-hang", "1")
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	defer cancel()
	done, stop, _ := r.start(t, nil, "--acp-harness", "fixture")
	testwait.Until(t, "the peer to receive session/new", func() bool {
		_, err := os.Stat(filepath.Join(r.wd, "session-new-received"))
		return err == nil
	})
	stop()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("worker exit = nil, want a failed start")
		}
		if code, ok := errors.AsType[subcommandExitError](err); ok {
			if int(code) == cmdutil.ExitACPStartAuthRequired || int(code) == cmdutil.ExitACPStartRefused {
				t.Fatalf("worker exit code = %d, want an uncertain exit", code)
			}
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

// A start cancelled from outside is not a harness failure for the profile's
// history. Only a hub-named launch file gets its diagnostic, because the hub
// that stopped the worker decides whether the stop was a startup timeout.
func TestACPStartCancelledSavesDiagnosticOnlyForHubLaunchFile(t *testing.T) {
	for _, hubNamed := range []bool{false, true} {
		t.Run(fmt.Sprintf("hub_named=%t", hubNamed), func(t *testing.T) {
			r := newACPStartRun(t)
			r.registerWirePeer(t)
			r.writePeerFile(t, "session-new-hang", "1")
			file := filepath.Join(t.TempDir(), "diagnostic.json")
			if hubNamed {
				file = hubLaunchFile(t)
			}
			ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
			defer cancel()
			done, stop, _ := r.start(t, nil, "--acp-harness", "fixture")
			testwait.Until(t, "the peer to receive session/new", func() bool {
				_, err := os.Stat(filepath.Join(r.wd, "session-new-received"))
				return err == nil
			})
			stop()
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			requireNoHistory(t, r.root, "fixture")
			_, err := os.Stat(file)
			if hubNamed {
				if got := readLaunchFile(t, file); got.Launcher != acpdiag.LauncherSession || got.Error == "" {
					t.Fatalf("launch file diagnostic = %+v", got)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("a cancelled start wrote a diagnostic file: %v", err)
			}
		})
	}
}

// A failed resume goes to the profile's history under the resume launcher,
// even when the caller names a diagnostic file; only a fresh start hands its
// diagnostic to the hub through that file.
func TestACPResumeFailureRecordsHistoryNotLaunchFile(t *testing.T) {
	r := newACPStartRun(t)
	r.registerWirePeer(t)
	file := hubLaunchFile(t)
	_, resumed, stopResumed := r.resumeWithFailingHarness(t)
	stopWorker(t, resumed, stopResumed)
	got, _, loadErr := acpdiag.Load(r.root, "fixture")
	if loadErr != nil || got.Launcher != acpdiag.LauncherResume {
		t.Fatalf("history err=%v launcher=%q, want a %q record", loadErr, got.Launcher, acpdiag.LauncherResume)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("a failed resume wrote the launch file: %v", err)
	}
}

func TestACPStartUnknownProfileExitsRefused(t *testing.T) {
	r := newACPStartRun(t)
	file := hubLaunchFile(t)
	_, err := r.serve(t, "--acp-harness", "nosuch")
	requireStartExitCode(t, err, cmdutil.ExitACPStartRefused)
	if got := readLaunchFile(t, file); got.Class != acpdiag.ClassNotEnabled {
		t.Fatalf("diagnostic class = %q, want %q", got.Class, acpdiag.ClassNotEnabled)
	}
}

func TestACPStartMissingAgentExitsRefused(t *testing.T) {
	r := newACPStartRun(t)
	bin := filepath.Join(r.root, "harnesses", "pi", "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "pi-acp"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.root, "acp-harnesses-managed.toml"), []byte("enabled = [\"pi\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// No PATH entry resolves the pi agent the connector needs.
	t.Setenv("PATH", t.TempDir())
	file := hubLaunchFile(t)
	_, err := r.serve(t, "--acp-harness", "pi")
	requireStartExitCode(t, err, cmdutil.ExitACPStartRefused)
	if got := readLaunchFile(t, file); got.Class != acpdiag.ClassProgramMissing {
		t.Fatalf("diagnostic class = %q, want %q", got.Class, acpdiag.ClassProgramMissing)
	}
}

func TestACPStartWithoutDiagnosticFileRecordsHistory(t *testing.T) {
	r := newACPStartRun(t)
	r.registerWirePeer(t)
	r.writePeerFile(t, "session-new-error.json", `{"code":-32603,"message":"fixture"}`)
	_, err := r.serve(t, "--acp-harness", "fixture")
	requireStartExitCode(t, err, cmdutil.ExitACPStartRefused)
	got, found, loadErr := acpdiag.Load(r.root, "fixture")
	if loadErr != nil || !found {
		t.Fatalf("history for fixture: found=%t err=%v, want a record", found, loadErr)
	}
	if got.Class != acpdiag.ClassHarnessError || got.Launcher != acpdiag.LauncherSession {
		t.Fatalf("recorded class %q launcher %q, want %q %q", got.Class, got.Launcher, acpdiag.ClassHarnessError, acpdiag.LauncherSession)
	}
}

func TestACPStartSuccessClearsHistory(t *testing.T) {
	r := newACPStartRun(t)
	r.registerWirePeer(t)
	if err := acpdiag.Record(r.root, acpdiag.Diagnostic{ID: "fixture", Class: acpdiag.ClassExited}); err != nil {
		t.Fatal(err)
	}
	_, done, stop := r.startRegistered(t, "--acp-harness", "fixture")
	stopWorker(t, done, stop)
	requireNoHistory(t, r.root, "fixture")
}

func TestACPWorkerStderrNeverReachesDiagnosticOutput(t *testing.T) {
	r := newACPStartRun(t)
	r.registerWirePeer(t)
	r.writePeerFile(t, "session-new-stderr", harnessTextMarker)
	r.writePeerFile(t, "session-new-error.json", `{"code":-32603,"message":"`+harnessTextMarker+`"}`)
	output, err := r.serve(t, "--acp-harness", "fixture")
	requireStartExitCode(t, err, cmdutil.ExitACPStartRefused)
	if strings.Contains(output, harnessTextMarker) {
		t.Fatalf("worker diagnostic output carries harness text: %q", output)
	}
	if strings.Contains(err.Error(), harnessTextMarker) {
		t.Fatalf("worker exit error carries harness text: %v", err)
	}
	got, found, loadErr := acpdiag.Load(r.root, "fixture")
	if loadErr != nil || !found {
		t.Fatalf("history for fixture: found=%t err=%v, want a record", found, loadErr)
	}
	if encoded, _ := json.Marshal(got); !strings.Contains(string(encoded), harnessTextMarker) {
		t.Fatal("the record does not carry the harness text, so the check above proves nothing")
	}
}

// A harness that dies on its own while the thread is idle leaves its
// diagnostic on the thread's read, beside the thread and in the profile's
// history. Its stderr stays inside the diagnostic.
func TestACPHarnessDeathWhileIdleStoresThreadDiagnostic(t *testing.T) {
	r := newACPStartRun(t)
	r.registerWirePeer(t)
	r.writePeerFile(t, "session-new-stderr", harnessTextMarker)
	entry, done, stop := r.startRegistered(t, "--acp-harness", "fixture")
	client := connectOwner(t, entry)
	if err := syscall.Kill(readProcessIDFile(t, r.wd, "peer-pid"), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	var row appwire.Thread
	testwait.Until(t, "the thread to carry the harness failure", func() bool {
		row = readOwnerThread(t, client, entry)
		return row.Evener.HarnessFailure != nil
	})
	failure := row.Evener.HarnessFailure
	if failure.Class != string(acpdiag.ClassExited) || row.Evener.HarnessFailureText == "" {
		t.Fatalf("thread harness failure class %q, text %d bytes; want class %q with text", failure.Class, len(row.Evener.HarnessFailureText), acpdiag.ClassExited)
	}
	if !strings.Contains(failure.Stderr, harnessTextMarker) {
		t.Fatal("the diagnostic does not carry the harness's stderr, so the title check below proves nothing")
	}
	if row.Evener.Failure == nil || strings.Contains(row.Evener.Failure.Title, harnessTextMarker) {
		t.Fatalf("failure title = %+v, want one without harness text", row.Evener.Failure)
	}
	saved, found, err := acpbridge.LoadHarnessFailure(r.state, entry.SessionID)
	if err != nil || !found || saved.Class != acpdiag.ClassExited {
		t.Fatalf("saved harness failure: class %q found=%t err=%v", saved.Class, found, err)
	}
	recorded, found, err := acpdiag.Load(r.root, "fixture")
	if err != nil || !found || recorded.Class != acpdiag.ClassExited {
		t.Fatalf("profile history: class %q found=%t err=%v", recorded.Class, found, err)
	}
	stopWorker(t, done, stop)
}

// A harness that dies mid-turn leaves its diagnostic on the thread however
// the turn's settlement and the exit observer race. Its stderr reaches the
// diagnostic and never the turn's recorded outcome.
func TestACPHarnessDeathDuringTurnStoresThreadDiagnostic(t *testing.T) {
	r := newACPStartRun(t)
	r.registerWirePeer(t)
	r.writePeerFile(t, "tool-marker", "from-test")
	entry, done, stop := r.startRegistered(t, "--acp-harness", "fixture")
	client := connectOwner(t, entry)
	crashed, err := client.TurnStart(t.Context(), appwire.TurnStartParams{Ref: entry.WorkspaceRef, ExpectedInstanceID: entry.SessionID, ClientMutationID: "start-crash", Input: []appwire.InputItem{{Type: "text", Text: "crash"}}})
	if err != nil {
		t.Fatal(err)
	}
	var row appwire.Thread
	// The exit observer's diagnostic and settlement's failure title publish in
	// either order, so the wait holds out for both.
	testwait.Until(t, "the thread to carry the harness failure and title and the crashed turn to settle", func() bool {
		row = readOwnerThread(t, client, entry)
		settled := false
		for _, turn := range row.Turns {
			settled = settled || turn.ID == crashed.Turn.ID && turn.Status == appwire.TurnStatusInterrupted
		}
		return row.Evener.HarnessFailure != nil && row.Evener.Failure != nil && settled
	})
	if !strings.Contains(row.Evener.HarnessFailure.Stderr, harnessTextMarker) {
		t.Fatal("the diagnostic does not carry the harness's stderr, so the checks below prove nothing")
	}
	explained := false
	for _, turn := range row.Turns {
		for _, item := range turn.Items {
			if strings.Contains(item.Text, harnessTextMarker) {
				t.Fatalf("turn %s item carries harness text: %+v", turn.ID, item)
			}
			explained = explained || turn.ID == crashed.Turn.ID && item.EventKind == appwire.ThreadItemEventKindTurnUncertain
		}
	}
	if !explained {
		t.Fatal("the crashed turn carries no recorded outcome, so the check above proves nothing")
	}
	if row.Evener.Failure == nil || strings.Contains(row.Evener.Failure.Title, harnessTextMarker) {
		t.Fatalf("failure title = %+v, want one without harness text", row.Evener.Failure)
	}
	if _, found, err := acpbridge.LoadHarnessFailure(r.state, entry.SessionID); err != nil || !found {
		t.Fatalf("saved harness failure: found=%t err=%v", found, err)
	}
	stopWorker(t, done, stop)
}

// A diagnostic that cannot be saved beside the thread is still recorded and
// still served by the live owner, and the worker's outcome is unchanged.
func TestACPUnsavableHarnessFailureStillServesThreadDiagnostic(t *testing.T) {
	r := newACPStartRun(t)
	r.registerWirePeer(t)
	entry, done, stop := r.startRegistered(t, "--acp-harness", "fixture")
	client := connectOwner(t, entry)
	dir, err := schema.SessionDir(r.state, entry.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	// An empty directory at the destination rejects the save's rename.
	if err := os.Mkdir(filepath.Join(dir, "acp-harness-failure.json"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(readProcessIDFile(t, r.wd, "peer-pid"), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	var row appwire.Thread
	testwait.Until(t, "the thread to carry the harness failure and title", func() bool {
		row = readOwnerThread(t, client, entry)
		return row.Evener.HarnessFailure != nil && row.Evener.Failure != nil
	})
	if row.Evener.HarnessFailure.Class != string(acpdiag.ClassExited) || row.Status.Type != appwire.ThreadStatusSystemError {
		t.Fatalf("thread: status %s, harness failure class %q", row.Status.Type, row.Evener.HarnessFailure.Class)
	}
	if _, found, err := acpbridge.LoadHarnessFailure(r.state, entry.SessionID); err == nil || found {
		t.Fatalf("saved harness failure: found=%t err=%v, want the blocked save unreadable", found, err)
	}
	if recorded, found, err := acpdiag.Load(r.root, "fixture"); err != nil || !found || recorded.Class != acpdiag.ClassExited {
		t.Fatalf("profile history: class %q found=%t err=%v", recorded.Class, found, err)
	}
	stopWorker(t, done, stop)
}

// Shutdown ends the harness itself, so it leaves no diagnostic anywhere.
func TestACPShutdownStoresNoThreadDiagnostic(t *testing.T) {
	r := newACPStartRun(t)
	r.registerWirePeer(t)
	entry, done, stop := r.startRegistered(t, "--acp-harness", "fixture")
	stopWorker(t, done, stop)
	requireNoHarnessFailure(t, r.state, entry.SessionID)
	requireNoHistory(t, r.root, "fixture")
}

// A resume that cannot bind leaves the thread read-only, and the thread keeps
// the diagnostic of why.
func TestACPResumeFailureStoresThreadDiagnostic(t *testing.T) {
	r := newACPStartRun(t)
	r.registerWirePeer(t)
	entry, done, stop := r.resumeWithFailingHarness(t)
	row := readOwnerThread(t, connectOwner(t, entry), entry)
	failure := row.Evener.HarnessFailure
	if failure == nil || failure.Launcher != string(acpdiag.LauncherResume) || row.Evener.HarnessFailureText == "" || row.Status.Type != appwire.ThreadStatusSystemError {
		t.Fatalf("resumed thread: status %s, harness failure %+v, text %d bytes", row.Status.Type, failure, len(row.Evener.HarnessFailureText))
	}
	saved, found, err := acpbridge.LoadHarnessFailure(r.state, entry.SessionID)
	if err != nil || !found || saved.Launcher != acpdiag.LauncherResume {
		t.Fatalf("saved harness failure: launcher %q found=%t err=%v", saved.Launcher, found, err)
	}
	stopWorker(t, done, stop)
}

// A resume that binds restores the thread, so the failure an earlier binding
// left no longer describes it.
func TestACPResumeSuccessClearsThreadDiagnostic(t *testing.T) {
	r := newACPStartRun(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	writeHarnessConfig(t, r.root, exe, []string{"-test.run=^TestServeACPWirePeer$", "--", "acp-wire-resumable-peer"})
	fresh, done, stop := r.startRegistered(t, "--acp-harness", "fixture")
	stopWorker(t, done, stop)
	if err := acpbridge.SaveHarnessFailure(r.state, fresh.SessionID, acpdiag.Diagnostic{ID: "fixture", Class: acpdiag.ClassExited}); err != nil {
		t.Fatal(err)
	}
	entry, done, stop := r.startRegistered(t, "--resume", fresh.SessionID, "--acp-harness", "fixture")
	requireNoHarnessFailure(t, r.state, entry.SessionID)
	row := readOwnerThread(t, connectOwner(t, entry), entry)
	if !row.Evener.Capabilities.Send || row.Evener.HarnessFailure != nil || row.Evener.HarnessFailureText != "" {
		t.Fatalf("resumed thread: send=%t harness failure %+v, text %d bytes", row.Evener.Capabilities.Send, row.Evener.HarnessFailure, len(row.Evener.HarnessFailureText))
	}
	stopWorker(t, done, stop)
}

// A failed resume that builds no diagnostic leaves the thread without the
// diagnostic an earlier exit saved, so an old report does not sit beside the
// new failure title.
func TestACPResumeWithoutADiagnosticClearsTheEarlierOne(t *testing.T) {
	r := newACPStartRun(t)
	r.registerWirePeer(t)
	fresh, done, stop := r.startRegistered(t, "--acp-harness", "fixture")
	stopWorker(t, done, stop)
	if err := acpbridge.SaveHarnessFailure(r.state, fresh.SessionID, acpdiag.Diagnostic{ID: "fixture", Class: acpdiag.ClassExited, Launcher: acpdiag.LauncherSession}); err != nil {
		t.Fatal(err)
	}
	// With no state root the resumed worker's open cannot build a diagnostic.
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "home") // relative: names no home
	entry, done, stop := r.startRegistered(t, "--resume", fresh.SessionID, "--acp-harness", "fixture")
	requireNoHarnessFailure(t, r.state, entry.SessionID)
	row := readOwnerThread(t, connectOwner(t, entry), entry)
	if row.Status.Type != appwire.ThreadStatusSystemError || row.Evener.Failure == nil || row.Evener.Failure.Title == "" || row.Evener.HarnessFailure != nil {
		t.Fatalf("resumed thread: status %s, failure %+v, harness failure %+v", row.Status.Type, row.Evener.Failure, row.Evener.HarnessFailure)
	}
	stopWorker(t, done, stop)
}

// TestServeACPMCPApprovalAllowsThroughRootResolve pins the harness approval
// path to allow. The opted-in vendor asks permission for an MCP tool call,
// the human reaches the offered allow-once choice through the root-only
// evener/acp/permission/resolve surface, the vendor receives that selection,
// invokes notes_agent_set through the supplied Evener MCP helper, and the
// persisted agent note lands while the permission clears and the turn settles.
func TestServeACPMCPApprovalAllowsThroughRootResolve(t *testing.T) {
	f := newOptedInFixture(t)
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()

	response, err := client.TurnStart(f.ctx, appwire.TurnStartParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   "codex-mcp-approval",
		Input:              []appwire.InputItem{{Type: "text", Text: "mcp-approval"}},
	})
	if err != nil {
		t.Fatalf("turn start: %v", err)
	}

	var card appwire.ACPPermission
	testwait.Until(t, "the vendor's MCP tool approval request", func() bool {
		page, err := client.ThreadRead(f.ctx, appwire.ThreadReadParams{Ref: entry.WorkspaceRef})
		if err != nil || len(page.Thread.Evener.PendingACPPermissions) != 1 {
			return false
		}
		card = page.Thread.Evener.PendingACPPermissions[0]
		return true
	})
	var allow appwire.ACPPermissionOption
	for _, option := range card.Options {
		if option.Kind == "allow_once" {
			allow = option
		}
	}
	if allow.OptionID == "" {
		t.Fatalf("the MCP approval offers no allow_once option: %+v", card.Options)
	}

	if err := client.Request(f.ctx, appwire.MethodEvenerACPPermissionResolve, appwire.ACPPermissionResolveParams{
		Ref:       entry.WorkspaceRef,
		RequestID: card.RequestID,
		OptionID:  allow.OptionID,
	}, &appwire.EmptyResponse{}); err != nil {
		t.Fatalf("resolve the MCP approval to allow: %v", err)
	}

	testwait.Until(t, "the approval to clear and the turn to settle", func() bool {
		page, err := client.ThreadRead(f.ctx, appwire.ThreadReadParams{
			Ref:          entry.WorkspaceRef,
			IncludeTurns: true,
			ItemsView:    string(appwire.TurnItemsViewFull),
		})
		if err != nil || len(page.Thread.Evener.PendingACPPermissions) != 0 {
			return false
		}
		for _, turn := range page.Thread.Turns {
			if turn.ID == response.Turn.ID {
				return turn.Status == appwire.TurnStatusCompleted
			}
		}
		return false
	})
	meta, err := schema.LoadSessionMeta(f.state, entry.SessionID)
	if err != nil {
		t.Fatalf("load session meta after allowed MCP call: %v", err)
	}
	if meta.AgentNote != "approved-via-mcp-helper" {
		t.Fatalf("persisted AgentNote = %q, want %q from the allowed MCP helper call", meta.AgentNote, "approved-via-mcp-helper")
	}
}

// A thread started with harness config option choices must carry them into
// the vendor session/new request: they are the model and effort the person
// picked in New Session, and the harness ignores any it does not know.
func TestServeACPForwardsInitialConfigOptions(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", xdg)
	t.Setenv("EVENER_HUB_TOKEN", "")
	t.Setenv("EVENER_MODEL", "deliberately-invalid-native-model")
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf("[[harness]]\nid=\"fixture\"\ncommand=%q\nargs=[\"-test.run=^TestServeACPWirePeer$\",\"--\",\"acp-wire-peer\"]\n", exe)
	if err = os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	wd, state, run := testfs.CanonicalTempDir(t), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(wd, "expect-initial-options"), []byte(`[["model","opus"],["effort","high"]]`), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	defer cancel()
	life, stop := context.WithCancel(t.Context())
	defer stop()
	deps := defaultServeDeps()
	var diagnostic bytes.Buffer
	deps.serveLogOut = &diagnostic
	deps.notifyContext = func(context.Context, ...os.Signal) (context.Context, context.CancelFunc) { return life, stop }
	deps.newFlagSet = func(name string, _ flag.ErrorHandling) *flag.FlagSet {
		fs := flag.NewFlagSet(name, flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		return fs
	}
	published := make(chan rendezvous.Entry, 1)
	register := deps.register
	deps.register = func(r *rvreg.Registration, dir string, entry rendezvous.Entry) error {
		if err := register(r, dir, entry); err != nil {
			return err
		}
		published <- entry
		return nil
	}
	done := make(chan error, 1)
	args := []string{"--addr", "127.0.0.1:0", "--dir", wd, "--state-dir", state, "--run-dir", run, "--acp-harness", "fixture",
		"--acp-config-option", "model=opus", "--acp-config-option", "effort=high"}
	go func() { done <- runServeWithDeps(args, deps) }()
	select {
	case err := <-done:
		stop()
		t.Fatalf("serve exited before discovery: %v", err)
	case <-published:
	case <-ctx.Done():
		stop()
		t.Fatal(ctx.Err())
	}
	if _, err := os.Stat(filepath.Join(wd, "options-received")); err != nil {
		stop()
		t.Fatalf("vendor session did not record chosen options before rendezvous: %v", err)
	}
	// A launch carrying explicit config overrides must not overwrite the
	// default-options cache with its overridden currentValue.
	if _, err := os.Stat(filepath.Join(root, "harness-options", "fixture.json")); !os.IsNotExist(err) {
		stop()
		t.Fatalf("configured launch wrote default option cache: err=%v", err)
	}
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("worker shutdown: %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
