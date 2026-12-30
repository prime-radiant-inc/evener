package acpclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/execsupport/procgroup"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testwait"
)

func (s *Session) Prompt(ctx context.Context, text string) (acp.StopReason, error) {
	completed, err := s.StartPrompt(ctx, text)
	if err != nil {
		return "", err
	}
	r := <-completed
	return r.Reason, r.Err
}

// The peer is a separate executable speaking newline-delimited JSON on its
// real pipes. Its request IDs are independent of the client's.
func TestMain(m *testing.M) {
	if mode := os.Getenv("EVENER_ACP_TEST_PEER"); mode != "" {
		os.Exit(peer(mode))
	}
	os.Exit(m.Run())
}

type frame struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

func peer(mode string) int {
	if mode == "descendant" {
		time.Sleep(30 * time.Second)
		return 0
	}
	switch mode {
	case "stderr-then-exit":
		fmt.Fprint(os.Stderr, "stderr-canary\n")
		return 7
	case "stderr-env":
		fmt.Fprint(os.Stderr, os.Getenv("EVENER_ACP_TEST_STDERR"))
		return 1
	case "chatty-stderr":
		if _, err := os.Stderr.Write(make([]byte, 1<<20)); err != nil {
			return 18
		}
	case "grandchild-stderr":
		if code := holdStderrOpen(); code != 0 {
			return code
		}
		return 1
	case "stderr-holder", "exit-after-bind-stderr-holder":
		if code := holdStderrOpen(); code != 0 {
			return code
		}
	}
	cwd, _ := os.Getwd()
	sid := "vendor-7"
	in := bufio.NewScanner(os.Stdin)
	var promptID json.RawMessage
	response := func(id json.RawMessage, result string) {
		fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"result":%s}`+"\n", id, result)
	}
	update := func(id, body string) {
		fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":%s}}`+"\n", id, body)
	}
	for in.Scan() {
		var f frame
		if json.Unmarshal(in.Bytes(), &f) != nil {
			return 1
		}
		if mode == "options-gate" {
			peerTrace(f.Method)
		}
		if mode == "reject:"+f.Method || mode == "noise-then-reject:"+f.Method {
			if mode[0] == 'n' {
				fmt.Fprintln(os.Stdout, "starting harness")
			}
			peerMessage := "peer-message-canary"
			if echoed := os.Getenv("EVENER_ACP_TEST_MESSAGE"); echoed != "" {
				peerMessage = echoed
			}
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"error":{"code":%s,"message":%q,"data":{"token":"peer-data-canary"}}}`+"\n", f.ID, os.Getenv("EVENER_ACP_TEST_CODE"), peerMessage)
			continue
		}
		switch f.Method {
		case "initialize":
			var init acp.InitializeRequest
			if json.Unmarshal(f.Params, &init) != nil || init.ProtocolVersion != 1 || init.ClientCapabilities.Terminal || init.ClientCapabilities.Elicitation != nil || init.ClientCapabilities.Fs.ReadTextFile || init.ClientCapabilities.Fs.WriteTextFile {
				return 2
			}
			if mode == "stall" {
				peerReached("initialize-received")
				time.Sleep(30 * time.Second)
				return 3
			}
			version := 1
			if mode == "bad-version" {
				version++
			}
			caps := `{"loadSession":true}`
			if mode == "resume" || mode == "resume-new" || mode == "reject:session/resume" {
				caps = `{"sessionCapabilities":{"resume":{}}}`
			}
			if mode == "options-gate" {
				caps = `{"loadSession":true,"sessionCapabilities":{"options":{}}}`
			}
			if mode == "full-options-new" || mode == "full-options-resume" {
				if init.ClientCapabilities.Session == nil || init.ClientCapabilities.Session.Compaction == nil {
					return 22
				}
				caps = `{"sessionCapabilities":{"resume":{},"systemPrompt":{"mode":{"override":{}}}}}`
			}
			if mode == "full-options-no-override" {
				caps = `{"sessionCapabilities":{"systemPrompt":{}}}`
			}
			agentName := "peer-agent"
			if named := os.Getenv("EVENER_ACP_TEST_AGENT_NAME"); named != "" {
				agentName = named
			}
			name, _ := json.Marshal(agentName)
			if mode == "close-stdin" {
				// Closed before the answer, so no reader is left when the client
				// writes its next request.
				if os.Stdin.Close() != nil {
					return 21
				}
			}
			response(f.ID, fmt.Sprintf(`{"protocolVersion":%d,"agentCapabilities":%s,"agentInfo":{"name":%s,"version":"1.2"},"authMethods":[]}`, version, caps, name))
			if mode == "last-line" {
				fmt.Fprint(os.Stderr, "final-canary\n")
				return 3
			}
			if mode == "close-stdin" {
				return 0
			}
		case "session/options":
			if mode != "options-gate" {
				return 16
			}
			response(f.ID, `{"configOptions":[`+
				`{"type":"select","id":"model","name":"Model","category":"model","currentValue":"default","options":[{"value":"default","name":"Default"},{"value":"opus","name":"Opus"}]},`+
				`{"type":"select","id":"effort","name":"Effort","category":"thought_level","currentValue":"low","options":[{"value":"low","name":"Low"},{"value":"high","name":"High"}]}`+
				`]}`)
		case "session/new", "session/resume", "session/load":
			if mode == "stall-new" {
				peerReached("session-new-received")
				continue
			}
			if mode == "foreign-error-then-exit" {
				fmt.Fprintln(os.Stdout, `{"jsonrpc":"2.0","id":99,"error":{"code":-32000,"message":"peer-message-canary"}}`)
				return 3
			}
			if err := os.WriteFile("binding", []byte(f.Method), 0600); err != nil {
				return 4
			}
			var req struct {
				Cwd           string
				SessionId     string
				McpServers    []json.RawMessage
				ConfigOptions []acp.InitialSessionConfigOption
				SystemPrompt  *acp.SystemPrompt `json:"systemPrompt"` //nolint:tagliatelle // ACP v1 wire schema uses camelCase keys
				Meta          acp.Meta          `json:"_meta"`        //nolint:tagliatelle // ACP v1 wire schema uses _meta key
			}
			if json.Unmarshal(f.Params, &req) != nil || req.Cwd != cwd {
				return 5
			}
			if mode == "full-options-new" || mode == "full-options-resume" {
				if req.SystemPrompt == nil || req.SystemPrompt.Mode != acp.SystemPromptModeOverride || len(req.SystemPrompt.Content) != 1 || req.SystemPrompt.Content[0].Text == nil || req.SystemPrompt.Content[0].Text.Text != "SENTINEL_PROMPT_OVERRIDE" {
					return 23
				}
				if string(req.Meta["sentinelKey"]) != `"SENTINEL_META_VAL"` {
					return 24
				}
				if mode == "full-options-resume" {
					if f.Method != "session/resume" || req.SessionId != "saved-full-9" {
						return 25
					}
					sid = req.SessionId
					response(f.ID, `{}`)
					continue
				}
				if f.Method != "session/new" {
					return 26
				}
				response(f.ID, `{"sessionId":"vendor-full-7"}`)
				continue
			}
			if mode == "echo-secrets" {
				fmt.Fprintln(os.Stderr, os.Getenv("EVENER_TEST_SECRET"), strings.Join(os.Args[1:], " "))
				for _, raw := range req.McpServers {
					var server struct{ Env []struct{ Value string } }
					if json.Unmarshal(raw, &server) != nil {
						return 20
					}
					for _, env := range server.Env {
						fmt.Fprintln(os.Stderr, env.Value)
					}
				}
				return 1
			}
			if mode == "resume" {
				if f.Method != "session/resume" || req.SessionId != "saved-8" {
					return 6
				}
				sid = req.SessionId
				response(f.ID, `{}`)
			} else {
				if f.Method != "session/new" || req.McpServers == nil {
					return 7
				}
				if mode == "initial-options" {
					if len(req.ConfigOptions) != 2 ||
						req.ConfigOptions[0].ValueId == nil || string(req.ConfigOptions[0].ValueId.ConfigId) != "model" || string(req.ConfigOptions[0].ValueId.Value) != "opus" ||
						req.ConfigOptions[1].ValueId == nil || string(req.ConfigOptions[1].ValueId.ConfigId) != "effort" || string(req.ConfigOptions[1].ValueId.Value) != "high" {
						return 17
					}
				}
				switch mode {
				case "noise-then-no-session-id":
					fmt.Fprintln(os.Stdout, "starting harness")
					response(f.ID, `{}`)
				case "no-session-id":
					response(f.ID, `{}`)
				case "undecodable-session-id":
					response(f.ID, `{"sessionId":5}`)
				case "undecodable-session-id-null-error":
					fmt.Fprintf(os.Stdout, `{"id":%s,"result":{"sessionId":5},"error":null}`+"\n", f.ID)
				case "advertise":
					response(f.ID, `{"sessionId":"vendor-7","configOptions":[`+
						`{"type":"select","id":"model","name":"Model","category":"model","currentValue":"default","options":[{"value":"default","name":"Default"},{"value":"opus","name":"Opus"}]},`+
						`{"type":"select","id":"effort","name":"Effort","category":"thought_level","currentValue":"low","options":[{"value":"low","name":"Low"},{"value":"high","name":"High"}]}`+
						`]}`)
				case "exit-after-bind", "exit-after-bind-stderr-holder":
					response(f.ID, `{"sessionId":"vendor-7"}`)
					fmt.Fprintln(os.Stderr, strings.Join(os.Args[1:], " "), "ended-canary")
					return 5
				default:
					response(f.ID, `{"sessionId":"vendor-7"}`)
				}
			}
		case "session/prompt":
			var req acp.PromptRequest
			if json.Unmarshal(f.Params, &req) != nil || string(req.SessionId) != sid || len(req.Prompt) != 1 || req.Prompt[0].Text == nil || req.Prompt[0].Text.Text != "question" {
				return 8
			}
			promptID = f.ID
			if mode == "final-exit" {
				response(promptID, `{"stopReason":"max_tokens"}`)
				// Ensure the SDK hands off the reply before the peer exits.
				_, _ = io.Copy(io.Discard, os.NewFile(3, "release-exit"))
				return 0
			}
			if mode == "unsupported" {
				fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":"unsupported","method":"fs/read_text_file","params":{"sessionId":%q,"path":%q}}`+"\n", sid, filepath.Join(cwd, "binding"))
				continue
			}
			if mode == "lost-update" {
				update(sid, `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"answer"}}`)
				response(promptID, `{"stopReason":"end_turn"}`)
				continue
			}
			if mode == "dispatch" {
				continue
			}
			if mode == "rpc-error" {
				fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"sensitive-peer-diagnostic"}}`+"\n", f.ID)
				continue
			}
			if mode == "invalid-stop" {
				response(promptID, `{"stopReason":"sensitive-peer-diagnostic"}`)
				continue
			}
			if mode == "crash" || mode == "orphan" {
				if mode == "orphan" {
					child := exec.Command(os.Args[0])
					child.Env = []string{"EVENER_ACP_TEST_PEER=descendant"}
					child.Stdout = os.Stdout
					child.ExtraFiles = []*os.File{os.NewFile(3, "descendant-probe")}
					if child.Start() != nil {
						return 9
					}
				}
				return 17
			}
			chunk := `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"answer"}}`
			update("different-session", chunk)
			update(sid, chunk)
			update(sid, `{"sessionUpdate":"tool_call","toolCallId":"tool-1","title":"inspect"}`)
			fmt.Fprintf(os.Stdout, `{"jsonrpc":"2.0","id":"permission","method":"session/request_permission","params":{"sessionId":%q,"options":[{"optionId":"only","name":"Once","kind":"allow_once"}],"toolCall":{"toolCallId":"tool-1"}}}`+"\n", sid)
		case "session/cancel":
			var req acp.CancelNotification
			if promptID == nil || json.Unmarshal(f.Params, &req) != nil || string(req.SessionId) != sid {
				return 10
			}
			response(promptID, `{"stopReason":"cancelled"}`)
		case "":
			if mode == "unsupported" {
				var e struct{ Code int }
				if string(f.ID) != `"unsupported"` || json.Unmarshal(f.Error, &e) != nil || e.Code != -32601 {
					return 15
				}
				response(promptID, `{"stopReason":"end_turn"}`)
				continue
			}
			if string(f.ID) != `"permission"` {
				return 11
			}
			var r acp.RequestPermissionResponse
			_ = json.Unmarshal(f.Result, &r)
			if mode == "stream" || mode == "resume" {
				if r.Outcome.Selected == nil || r.Outcome.Selected.OptionId != "only" {
					return 12
				}
			} else if r.Outcome.Cancelled == nil && len(f.Error) == 0 {
				return 13
			}
			if mode != "cancel" {
				update(sid, `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"last"}}`)
				response(promptID, `{"stopReason":"end_turn"}`)
			}
		case "$/cancel_request":
		default:
			return 14
		}
	}
	return 0
}

// holdStderrOpen starts a descendant that keeps the peer's stderr open. Its own
// process group survives the harness group's kill. It returns a nonzero exit
// code for the peer when it cannot.
func holdStderrOpen() int {
	child := exec.Command(os.Args[0])
	child.Env = []string{"EVENER_ACP_TEST_PEER=descendant"}
	child.Stderr = os.Stderr
	child.SysProcAttr = procgroup.SysProcAttr()
	if child.Start() != nil {
		return 9
	}
	if os.WriteFile("grandchild.pid", []byte(strconv.Itoa(child.Process.Pid)), 0600) != nil {
		return 19
	}
	return 0
}

// peerReached tells the test that the peer is in the state it stalls in.
func peerReached(marker string) {
	_ = os.WriteFile(marker, nil, 0600)
}

func peerTrace(method string) {
	path := os.Getenv("ACP_PEER_TRACE")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	fmt.Fprintln(f, method)
	_ = f.Close()
}

type capture struct {
	updates  []acp.SessionNotification
	ask      chan acp.RequestPermissionRequest
	answer   chan acp.RequestPermissionResponse
	canceled chan struct{}
}

func captureObserver() *capture {
	return &capture{ask: make(chan acp.RequestPermissionRequest, 1), answer: make(chan acp.RequestPermissionResponse, 1), canceled: make(chan struct{})}
}
func (o *capture) Update(_ context.Context, v acp.SessionNotification) error {
	o.updates = append(o.updates, v)
	return nil
}
func (o *capture) Permission(ctx context.Context, r acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	o.ask <- r
	select {
	case ans := <-o.answer:
		return ans, nil
	case <-ctx.Done():
		close(o.canceled)
		return acp.RequestPermissionResponse{}, ctx.Err()
	}
}
func command(t *testing.T, mode string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command(exe)
	c.Dir = testfs.CanonicalTempDir(t)
	c.Env = []string{"EVENER_ACP_TEST_PEER=" + mode}
	if trace := os.Getenv("ACP_PEER_TRACE"); trace != "" {
		c.Env = append(c.Env, "ACP_PEER_TRACE="+trace)
	}
	return c
}
func deadline(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestOpenForwardsInitialConfigOptions(t *testing.T) {
	ctx := deadline(t)
	cmd := command(t, "initial-options")
	initial := []acp.InitialSessionConfigOption{
		{ValueId: &acp.InitialSessionConfigOptionValueId{ConfigId: "model", Value: "opus"}},
		{ValueId: &acp.InitialSessionConfigOptionValueId{ConfigId: "effort", Value: "high"}},
	}
	s, err := Open(ctx, cmd, cmd.Dir, "", nil, nil, nil, initial...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if s.ID() != "vendor-7" {
		t.Fatal(s.ID())
	}
}

// A harness that closed its stdin before session/new was written cannot have
// read the request, so the start is refused rather than left uncertain.
func TestSessionNewWriteFailureIsRefused(t *testing.T) {
	le, _ := openFailure(deadline(t), t, command(t, "close-stdin"), "")
	if le.Step != StepSessionNew || le.SessionNew != SessionNewNotSent || !le.Refused() {
		t.Fatalf("step %q, session/new %v, refused %v", le.Step, le.SessionNew, le.Refused())
	}
}

// shortWriter accepts its first limit bytes and fails the write that would
// pass them, as a pipe whose reader went away does.
type shortWriter struct{ limit int }

func (w *shortWriter) Write(p []byte) (int, error) {
	n := min(len(p), w.limit)
	w.limit -= n
	if n < len(p) {
		return n, syscall.EPIPE
	}
	return n, nil
}

// Only a session/new write that failed before the request's whole JSON text
// reached the pipe proves the harness never got it. A request missing only its
// newline may still be decoded by a streaming reader, or by a line reader at
// end of input.
func TestPromptPipeRecordsOnlyAnUndeliveredSessionNew(t *testing.T) {
	newSession := `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/w","mcpServers":[]}}` + "\n"
	prompt := `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"s","prompt":[]}}` + "\n"
	for _, tc := range []struct {
		name  string
		frame string
		limit int
		want  bool
	}{
		{"new session with nothing written", newSession, 0, true},
		{"new session cut inside its JSON", newSession, len(newSession) / 2, true},
		{"new session cut before its closing brace", newSession, len(newSession) - 2, true},
		{"new session missing only its newline", newSession, len(newSession) - 1, false},
		{"new session written whole", newSession, len(newSession), false},
		{"prompt with nothing written", prompt, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pipe := promptPipe{Writer: &shortWriter{limit: tc.limit}}
			n, err := pipe.Write([]byte(tc.frame))
			if wrote := min(tc.limit, len(tc.frame)); n != wrote || (err == nil) != (wrote == len(tc.frame)) {
				t.Fatalf("Write = (%d, %v), want the writer's own result", n, err)
			}
			if got := pipe.sessionNewUndelivered.Load(); got != tc.want {
				t.Fatalf("session/new undelivered = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSessionReportsAdvertisedConfigOptions(t *testing.T) {
	ctx := deadline(t)
	cmd := command(t, "advertise")
	s, err := Open(ctx, cmd, cmd.Dir, "", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	options := s.ConfigOptions()
	if len(options) != 2 || options[0].Select == nil || string(options[0].Select.Id) != "model" ||
		options[0].Select.Category == nil || string(*options[0].Select.Category) != "model" ||
		string(options[0].Select.CurrentValue) != "default" ||
		options[0].Select.Options.Ungrouped == nil || len(*options[0].Select.Options.Ungrouped) != 2 ||
		string((*options[0].Select.Options.Ungrouped)[1].Value) != "opus" ||
		options[1].Select == nil || string(*options[1].Select.Category) != "thought_level" {
		t.Fatalf("unexpected advertised options: %+v", options)
	}
}

func TestProbeConfigOptions(t *testing.T) {
	ctx := deadline(t)
	trace := filepath.Join(t.TempDir(), "trace")
	t.Setenv("ACP_PEER_TRACE", trace)
	cmd := command(t, "options-gate")
	options, err := ProbeConfigOptions(ctx, cmd, cmd.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(options) != 2 || options[0].Select == nil || string(options[0].Select.Id) != "model" ||
		options[1].Select == nil || string(*options[1].Select.Category) != "thought_level" {
		t.Fatalf("unexpected probed options: %+v", options)
	}
	// The probe must stop at session/options: creating a session would trip
	// sign-in walls on harnesses that need authentication.
	methods, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	if fields := strings.Fields(string(methods)); !slices.Equal(fields, []string{"initialize", "session/options"}) {
		t.Fatalf("probe methods: %q", fields)
	}
}

func TestPromptStreamsAndAsksBeforeCompletion(t *testing.T) {
	for _, mode := range []string{"stream", "resume", "cancel", "unoffered"} {
		t.Run(mode, func(t *testing.T) {
			ctx := deadline(t)
			cmd := command(t, mode)
			o := captureObserver()
			resume, want := "", "vendor-7"
			if mode == "resume" {
				resume, want = "saved-8", "saved-8"
			}
			s, err := Open(ctx, cmd, cmd.Dir, resume, nil, o, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			if s.ID() != want {
				t.Fatal(s.ID())
			}
			resultC, err := s.StartPrompt(ctx, "question")
			if err != nil {
				t.Fatal(err)
			}
			req := testwait.Receive(t, "the permission request", o.ask)
			if string(req.SessionId) != want || req.ToolCall.ToolCallId != "tool-1" || len(req.Options) != 1 {
				t.Fatal(req)
			}
			if len(o.updates) != 2 || o.updates[0].Update.AgentMessageChunk.Content.Text.Text != "answer" || o.updates[1].Update.ToolCall.ToolCallId != "tool-1" {
				t.Fatalf("unexpected updates: %+v", o.updates)
			}
			if _, err := s.Prompt(ctx, "overlap"); err == nil {
				t.Fatal("admitted overlapping turn")
			}
			wantReason := acp.StopReasonEndTurn
			if mode == "cancel" {
				wantReason = acp.StopReasonCancelled
				if err := s.Cancel(ctx); err != nil {
					t.Fatal(err)
				}
				testwait.Receive(t, "the permission request to be reported canceled", o.canceled)
			} else {
				id := acp.PermissionOptionId("only")
				if mode == "unoffered" {
					id = "elsewhere"
				}
				o.answer <- acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeSelected(id)}
			}
			r := testwait.Receive(t, "the prompt result", resultC)
			if r.Reason != wantReason || r.Err != nil {
				t.Fatalf("result %+v", r)
			}
			if mode != "cancel" && (len(o.updates) != 3 || o.updates[2].Update.AgentMessageChunk.Content.Text.Text != "last") {
				t.Fatal("final update missing at prompt completion")
			}
		})
	}
}
func TestBadInitializeAndUnsupportedResumeDoNotBind(t *testing.T) {
	for _, tc := range []struct{ mode, resume string }{{"bad-version", ""}, {"load-only", "saved-8"}} {
		t.Run(tc.mode, func(t *testing.T) {
			cmd := command(t, tc.mode)
			s, err := Open(deadline(t), cmd, cmd.Dir, tc.resume, nil, nil, nil)
			if err == nil {
				_ = s.Close()
				t.Fatal("opened incompatible peer")
			}
			if _, err := os.Stat(filepath.Join(cmd.Dir, "binding")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("attempted binding: %v", err)
			}
			if cmd.ProcessState == nil {
				t.Fatal("child not reaped")
			}
		})
	}
}

func TestBindReportsAuthenticationWithoutVendorDiagnostics(t *testing.T) {
	for _, method := range []string{"initialize", "session/new", "session/resume"} {
		for _, code := range []string{"-32000", "-32055"} {
			t.Run(method+"/"+code, func(t *testing.T) {
				cmd := command(t, "reject:"+method)
				cmd.Env = append(cmd.Env, "EVENER_ACP_TEST_CODE="+code)
				resume := ""
				if method == "session/resume" {
					resume = "saved-8"
				}
				s, err := Open(deadline(t), cmd, cmd.Dir, resume, nil, nil, nil)
				if err == nil {
					_ = s.Close()
					t.Fatal("bound rejected session")
				}
				if errors.Is(err, ErrAuthenticationRequired) != (code == "-32000") {
					t.Fatalf("wrong authentication classification: %v", err)
				}
				if errors.Is(err, ErrStartAuthRequired) != (resume == "" && code == "-32000") {
					t.Fatalf("wrong fresh admission classification: %v", err)
				}
				var le *LaunchError
				wantCode, _ := strconv.Atoi(code)
				if !errors.As(err, &le) || le.Peer == nil || le.Peer.Code != wantCode {
					t.Fatalf("peer error not attributed to the %s reply: %+v", method, le)
				}
				var raw *acp.RequestError
				if errors.As(err, &raw) || strings.Contains(err.Error(), "peer-message-canary") || strings.Contains(err.Error(), "peer-data-canary") {
					t.Fatal("returned private vendor diagnostics")
				}
			})
		}
	}
}
func TestOpenClassifiesAHarnessThatNeverStarted(t *testing.T) {
	dir := testfs.CanonicalTempDir(t)
	launcher := filepath.Join(dir, "acp-launcher")
	if err := os.WriteFile(launcher, []byte("#!/nonexistent/acp-peer-interpreter\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(launcher)
	cmd.Dir = dir
	cmd.Env = []string{}
	s, err := Open(deadline(t), cmd, dir, "", nil, nil, nil)
	if err == nil {
		_ = s.Close()
		t.Fatal("opened a session for a harness that never started")
	}
	if !errors.Is(err, ErrStartFailed) {
		t.Fatalf("never-started harness not classified: %v", err)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the launcher's own start failure is missing from the error: %v", err)
	}
}

func TestCrashAndOrphanReleaseWaiters(t *testing.T) {
	for _, mode := range []string{"crash", "orphan"} {
		t.Run(mode, func(t *testing.T) {
			cmd := command(t, mode)
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			defer w.Close()
			cmd.ExtraFiles = []*os.File{w}
			ctx := deadline(t)
			s, err := Open(ctx, cmd, cmd.Dir, "", nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			_ = w.Close()
			if _, err := s.Prompt(ctx, "question"); err == nil {
				t.Fatal("crash succeeded")
			}
			testwait.Receive(t, "the session to report Done", s.Done())
			if err := r.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Fatalf("descendant kept probe open: %v", err)
			}
		})
	}
}
func TestHandshakeHonorsDeadlineAndReaps(t *testing.T) {
	cmd := command(t, "stall")
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := Open(ctx, cmd, cmd.Dir, "", nil, nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if cmd.ProcessState == nil {
		t.Fatal("child not reaped")
	}
}

// TestOpenReturnsTheHandleWhenCleanupCannotConfirmExit pins the teardown
// contract: a failed binding whose close cannot confirm the harness exited
// still hands back the session, so the caller can finish closing a process
// that may still be running.
func TestOpenReturnsTheHandleWhenCleanupCannotConfirmExit(t *testing.T) {
	cmd := command(t, "stall")
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	restore := closeSessionForOpen
	t.Cleanup(func() { closeSessionForOpen = restore })
	closeErrProbe := errors.New("probe harness has not exited")
	closeSessionForOpen = func(*Session) error { return closeErrProbe }

	s, err := Open(ctx, cmd, cmd.Dir, "", nil, nil, nil)
	if s == nil {
		t.Fatalf("Open dropped the handle after a cleanup close that could not confirm exit: %v", err)
	}
	if !errors.Is(err, closeErrProbe) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Open error = %v, want the bind, context and close errors", err)
	}
	closeSessionForOpen = restore
	if err := s.Close(); err != nil {
		t.Fatalf("closing the returned session after the failed cleanup: %v", err)
	}
}
func TestRejectInheritedEnvironment(t *testing.T) {
	cmd := command(t, "stream")
	cmd.Env = nil
	if _, err := Open(deadline(t), cmd, cmd.Dir, "", nil, nil, nil); err == nil || cmd.Process != nil {
		t.Fatalf("spawned with implicit environment: %v", err)
	}
}
func TestPeerErrorsArePrivate(t *testing.T) {
	for _, mode := range []string{"rpc-error", "invalid-stop"} {
		t.Run(mode, func(t *testing.T) {
			cmd := command(t, mode)
			ctx := deadline(t)
			s, err := Open(ctx, cmd, cmd.Dir, "", nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if reason, err := s.Prompt(ctx, "question"); reason != "" || err == nil || strings.Contains(err.Error(), "sensitive-peer-diagnostic") {
				t.Fatalf("unsanitized or missing error: %v", err)
			} else if errors.Is(err, ErrAuthenticationRequired) != (mode == "rpc-error") {
				t.Fatalf("wrong prompt error classification: %v", err)
			}
		})
	}
}
func TestMissingObserverNeverGrants(t *testing.T) {
	cmd := command(t, "deny")
	ctx := deadline(t)
	s, err := Open(ctx, cmd, cmd.Dir, "", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if r, err := s.Prompt(ctx, "question"); err != nil || r != acp.StopReasonEndTurn {
		t.Fatalf("%s %v", r, err)
	}
}

// Pause registration of the transport abort handler, after admission but before
// the SDK writes the prompt, so a concurrent cancel can race that write.
type pausedContext struct {
	context.Context
	entered, release chan struct{}
	registrations    int
}

func (p *pausedContext) Value(any) any { return nil }
func (p *pausedContext) AfterFunc(f func()) func() bool {
	p.registrations++
	if p.registrations == 2 {
		close(p.entered)
		<-p.release
	}
	return context.AfterFunc(p.Context, f)
}
func TestCancelCannotOvertakePromptDispatch(t *testing.T) {
	ctx := deadline(t)
	c := command(t, "dispatch")
	s, err := Open(ctx, c, c.Dir, "", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p := &pausedContext{Context: ctx, entered: make(chan struct{}), release: make(chan struct{})}
	result := make(chan acp.StopReason, 1)
	go func() { r, _ := s.Prompt(p, "question"); result <- r }()
	testwait.Receive(t, "the prompt to reach the peer", p.entered)
	// A cancel bounded by a short context must not go on the wire while this
	// prompt is held. Retry once it can be dispatched.
	limit, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	err = s.Cancel(limit)
	cancel()
	close(p.release)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("undispatched cancellation: %v", err)
	}
	if err = s.Cancel(ctx); err != nil {
		t.Fatal(err)
	}
	if r := testwait.Receive(t, "the canceled prompt result", result); r != acp.StopReasonCancelled {
		t.Fatal(r)
	}
}

func TestStartPromptAdmitsBeforeReturning(t *testing.T) {
	c := command(t, "dispatch")
	ctx := deadline(t)
	s, err := Open(ctx, c, c.Dir, "", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for range 2 {
		completed, err := s.StartPrompt(ctx, "question")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.StartPrompt(ctx, "overlap"); err == nil {
			t.Fatal("admitted overlapping prompt")
		}
		if err = s.Cancel(ctx); err != nil {
			t.Fatal(err)
		}
		r := testwait.Receive(t, "the prompt to complete", completed)
		if r.Reason != acp.StopReasonCancelled || r.Err != nil {
			t.Fatalf("%+v", r)
		}
	}
}

// Delay the caller's post-RPC cancellation check until the peer has been reaped.
// A prompt goroutine can be descheduled here while the supervisor finishes.
type afterExitContext struct {
	context.Context
	done    <-chan struct{}
	release *os.File
	checked atomic.Bool
}

func (c *afterExitContext) Err() error {
	if c.checked.Swap(true) {
		_ = c.release.Close()
		select {
		case <-c.done:
		case <-c.Done():
		}
	}
	return c.Context.Err()
}

func TestPromptPreservesFinalReplyAfterExit(t *testing.T) {
	c := command(t, "final-exit")
	rd, wr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	defer wr.Close()
	c.ExtraFiles = []*os.File{rd}
	ctx := deadline(t)
	s, err := Open(ctx, c, c.Dir, "", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r, err := s.Prompt(&afterExitContext{Context: ctx, done: s.Done(), release: wr}, "question")
	if err != nil || r != acp.StopReasonMaxTokens {
		t.Fatalf("final reply: reason %q, err %v", r, err)
	}
	if _, err = s.StartPrompt(ctx, "question"); err == nil {
		t.Fatal("admitted another prompt after exit")
	}
}

type failedAdmission struct{ *capture }

func (failedAdmission) Update(context.Context, acp.SessionNotification) error {
	return io.ErrShortWrite
}

func TestUpdateFailureCannotCompletePrompt(t *testing.T) {
	c := command(t, "lost-update")
	ctx := deadline(t)
	s, err := Open(ctx, c, c.Dir, "", nil, failedAdmission{captureObserver()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.Prompt(ctx, "question"); err == nil {
		t.Fatal("completed a turn whose update was not admitted")
	}
	testwait.Receive(t, "the session to report Done", s.Done())
}

func TestDirectUnadvertisedReadFails(t *testing.T) {
	c := command(t, "unsupported")
	ctx := deadline(t)
	s, err := Open(ctx, c, c.Dir, "", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if r, err := s.Prompt(ctx, "question"); r != acp.StopReasonEndTurn || err != nil {
		t.Fatalf("peer did not receive a refusal: %s %v", r, err)
	}
}

func TestAbortedPromptReleasesWaiters(t *testing.T) {
	for _, mode := range []string{"context", "close"} {
		t.Run(mode, func(t *testing.T) {
			c := command(t, "cancel")
			ctx := deadline(t)
			o := captureObserver()
			s, err := Open(ctx, c, c.Dir, "", nil, o, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			pending, cancel := context.WithCancel(ctx)
			defer cancel()
			finished := make(chan error, 1)
			go func() { _, err := s.Prompt(pending, "question"); finished <- err }()
			testwait.Receive(t, "the permission request", o.ask)
			if mode == "context" {
				cancel()
			} else {
				closed := make(chan error, 2)
				for range 2 {
					go func() { closed <- s.Close() }()
				}
				for range 2 {
					if err := testwait.Receive(t, "the peer connection to close", closed); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := testwait.Receive(t, "the aborted prompt to return", finished); err == nil || (mode == "context" && !errors.Is(err, context.Canceled)) {
				t.Fatal(err)
			}
			testwait.Receive(t, "the session to report Done", s.Done())
			testwait.Receive(t, "the permission request to be reported canceled", o.canceled)
		})
	}
}

func TestOpenWithOptionsSystemPromptMetaAndCompaction(t *testing.T) {
	opts := OpenOptions{
		SystemPrompt: &acp.SystemPrompt{
			Mode:    acp.SystemPromptModeOverride,
			Content: []acp.ContentBlock{acp.TextBlock("SENTINEL_PROMPT_OVERRIDE")},
		},
		SessionMeta:      acp.Meta{"sentinelKey": json.RawMessage(`"SENTINEL_META_VAL"`)},
		EnableCompaction: true,
	}

	t.Run("session_new", func(t *testing.T) {
		c := command(t, "full-options-new")
		ctx := deadline(t)
		s, err := OpenWithOptions(ctx, c, c.Dir, "", nil, nil, nil, opts)
		if err != nil {
			t.Fatalf("OpenWithOptions(new): %v", err)
		}
		defer s.Close()
		if got := s.ID(); got != "vendor-full-7" {
			t.Fatalf("session ID = %q, want vendor-full-7", got)
		}
	})

	t.Run("session_resume", func(t *testing.T) {
		c := command(t, "full-options-resume")
		ctx := deadline(t)
		s, err := OpenWithOptions(ctx, c, c.Dir, "saved-full-9", nil, nil, nil, opts)
		if err != nil {
			t.Fatalf("OpenWithOptions(resume): %v", err)
		}
		defer s.Close()
		if got := s.ID(); got != "saved-full-9" {
			t.Fatalf("session ID = %q, want saved-full-9", got)
		}
	})

	t.Run("refuses_unadvertised_override", func(t *testing.T) {
		c := command(t, "full-options-no-override")
		ctx := deadline(t)
		s, err := OpenWithOptions(ctx, c, c.Dir, "", nil, nil, nil, opts)
		if s != nil {
			_ = s.Close()
		}
		if err == nil {
			t.Fatal("expected OpenWithOptions to fail when agent does not advertise systemPrompt.mode.override")
		}
	})
}
