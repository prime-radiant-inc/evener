//go:build linux

package codeworker_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/codemodewire"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/buildinfo"
)

func requireLinuxBwrapFacts(t *testing.T) sandbox.HostFacts {
	t.Helper()
	facts := sandbox.RealProber{}.Probe()
	if facts.OS != "linux" || !facts.BwrapCapable || facts.BwrapPath == "" {
		t.Skipf("real bwrap unavailable on host: os=%q capable=%v path=%q", facts.OS, facts.BwrapCapable, facts.BwrapPath)
	}
	return facts
}

type realBwrapWorker struct {
	t       *testing.T
	handle  *execenv.PipeHandle
	reader  *codemodewire.FrameReader
	epoch   uint64
	buildID string
	stderr  bytes.Buffer
	errDone chan struct{}
	closed  bool
}

func spawnRealBwrapWorker(t *testing.T, facts sandbox.HostFacts, binPath string, epoch uint64) *realBwrapWorker {
	t.Helper()
	wrapper, err := sandbox.NewCodeWorkerWrapper(facts, binPath)
	if err != nil {
		t.Fatalf("NewCodeWorkerWrapper: %v", err)
	}
	if wrapper == nil {
		t.Fatal("expected non-nil Linux bwrap CodeWorkerWrapper")
	}
	name, args, err := wrapper.Wrap([]string{binPath, "_code-worker"})
	if err != nil {
		t.Fatalf("wrapper.Wrap: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	scrubbedEnv := []string{"GOMEMLIMIT=128MiB", "TZ=UTC"}
	handle, err := env.SpawnPipeArgv(context.Background(), name, args, scrubbedEnv)
	if err != nil {
		t.Fatalf("SpawnPipeArgv(%s): %v", name, err)
	}
	w := &realBwrapWorker{
		t:       t,
		handle:  handle,
		reader:  codemodewire.NewFrameReader(handle.Stdout, codemodewire.MaxFrameBytes),
		epoch:   epoch,
		buildID: codemodewire.BuildIdentity(buildinfo.VersionLong(), binPath),
		errDone: make(chan struct{}),
	}
	go func() {
		defer close(w.errDone)
		_, _ = io.Copy(&w.stderr, handle.Stderr)
	}()
	t.Cleanup(w.killAndWait)
	return w
}

func (w *realBwrapWorker) killAndWait() {
	if w.closed {
		return
	}
	w.closed = true
	if w.handle.Kill != nil {
		w.handle.Kill()
	}
	_ = w.handle.Stdin.Close()
	_ = w.handle.Stdout.Close()
	_, _ = w.handle.Wait()
	<-w.errDone
}

func (w *realBwrapWorker) send(typ codemodewire.FrameType, cellGen uint64, reqID string, payload any) {
	w.t.Helper()
	f, err := codemodewire.NewFrame(typ, w.epoch, cellGen, reqID, payload)
	if err != nil {
		w.t.Fatalf("NewFrame(%s): %v", typ, err)
	}
	if err := codemodewire.WriteFrame(w.handle.Stdin, f); err != nil {
		w.t.Fatalf("WriteFrame(%s): %v (stderr=%q)", typ, err, w.stderr.String())
	}
}

func (w *realBwrapWorker) readFrame() codemodewire.Frame {
	w.t.Helper()
	f, err := w.reader.ReadFrame()
	if err != nil {
		w.t.Fatalf("ReadFrame: %v (stderr=%q)", err, w.stderr.String())
	}
	return f
}

func (w *realBwrapWorker) initWithBootstrap(bootstrapJS string, snapshot json.RawMessage, blobs map[string]struct {
	kind string
	data []byte
}) codemodewire.ReadyPayload {
	w.t.Helper()
	blobIDs := make([]string, 0, len(blobs))
	for id := range blobs {
		blobIDs = append(blobIDs, id)
	}
	slices.Sort(blobIDs)
	w.send(codemodewire.FrameInit, 0, "init-1", codemodewire.InitPayload{
		ProtocolVersion:   codemodewire.ProtocolVersion,
		BuildID:           w.buildID,
		BootstrapJS:       bootstrapJS,
		WorkspaceSnapshot: snapshot,
		BlobIDs:           blobIDs,
	})
	for _, id := range blobIDs {
		b := blobs[id]
		const chunkSize = 64 << 10
		data := b.data
		seq := 0
		for len(data) > 0 || seq == 0 {
			n := min(len(data), chunkSize)
			chunk := data[:n]
			data = data[n:]
			w.send(codemodewire.FrameBlobChunk, 0, "init-1", codemodewire.BlobChunkPayload{
				BlobID:     id,
				Kind:       b.kind,
				Seq:        seq,
				DataBase64: base64.StdEncoding.EncodeToString(chunk),
				TotalBytes: len(b.data),
				EOF:        len(data) == 0,
			})
			seq++
		}
	}
	f := w.readFrame()
	if f.Type != codemodewire.FrameReady {
		w.t.Fatalf("expected ready frame, got %q (stderr=%q)", f.Type, w.stderr.String())
	}
	var ready codemodewire.ReadyPayload
	if err := codemodewire.DecodePayload(f, &ready); err != nil {
		w.t.Fatalf("decode ready: %v", err)
	}
	if !ready.OK {
		w.t.Fatalf("ready failed: code=%q err=%q stderr=%q", ready.ErrorCode, ready.Error, w.stderr.String())
	}
	return ready
}

// TestBwrapCodeWorker_OSContainmentEnforcesZeroFSZeroNetZeroEnv verifies that
// sandbox.NewCodeWorkerWrapper's real Linux bwrap --tmpfs / --unshare-net
// confinement and scrubbed env block host filesystem reads, loopback TCP
// connections, and parent credential env vars even for native code inside the
// worker namespace.
//
// Not parallel: uses t.Setenv to plant a canary credential in parent env.
func TestBwrapCodeWorker_OSContainmentEnforcesZeroFSZeroNetZeroEnv(t *testing.T) {
	facts := requireLinuxBwrapFacts(t)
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
		t.Fatal("expected non-nil Linux bwrap wrapper")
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

	var rep struct {
		Env              []string `json:"env"`
		AnthropicAPIKey  string   `json:"anthropic_api_key"`
		RootEntries      []string `json:"root_entries"`
		SecretFileReadOK bool     `json:"secret_file_read_ok"`
		TCPDialOK        bool     `json:"tcp_dial_ok"`
	}
	if err := json.Unmarshal(stdoutBytes, &rep); err != nil {
		t.Fatalf("decode probe report %q: %v", string(stdoutBytes), err)
	}
	if rep.SecretFileReadOK {
		t.Fatalf("bwrap worker read host file %q despite --tmpfs /", hostSecretPath)
	}
	if rep.TCPDialOK {
		t.Fatalf("bwrap worker dialed host TCP %q despite --unshare-net", ln.Addr().String())
	}
	if rep.AnthropicAPIKey != "" {
		t.Fatalf("bwrap worker observed parent ANTHROPIC_API_KEY=%q", rep.AnthropicAPIKey)
	}
	// Bubblewrap may set PWD=/ for the minimal --tmpfs / root; every other
	// variable must be strictly from the scrubbed env allowlist.
	allowedEnv := []string{"GOMEMLIMIT=128MiB", "TZ=UTC"}
	if !slices.Equal(rep.Env, allowedEnv) && !slices.Equal(rep.Env, []string{"GOMEMLIMIT=128MiB", "PWD=/", "TZ=UTC"}) {
		t.Fatalf("bwrap worker env = %v, want only scrubbed allowlist (plus optional PWD=/)", rep.Env)
	}
	if !slices.Equal(rep.RootEntries, []string{"dev", "evener", "proc"}) {
		t.Fatalf("static bwrap worker root entries = %v, want strictly [dev evener proc]", rep.RootEntries)
	}
}

// TestBwrapCodeWorker_RealEvenerBootstrapContainmentAndRespawn launches the
// real compiled `evener _code-worker` binary inside Linux bwrap with the real
// embedded bootstrap.js, verifying JS runtime isolation, all bootstrap helpers
// and error classes, 1-based line remapping, warm-worker phase reset,
// cancel_cell interruption, and SIGKILL respawn with spilled-blob rehydration.
//
// Not parallel: uses t.Setenv to plant a canary credential in parent env.
func TestBwrapCodeWorker_RealEvenerBootstrapContainmentAndRespawn(t *testing.T) {
	facts := requireLinuxBwrapFacts(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-canary-secret")

	binPath := buildRealEvenerBinary(t)
	bootstrapJS := loadRealBootstrapJS(t)

	t.Run("js_isolation_and_zero_ambient_modules", func(t *testing.T) {
		w := spawnRealBwrapWorker(t, facts, binPath, 1)
		w.initWithBootstrap(bootstrapJS, nil, nil)

		code := `
const forbiddenGlobals = ["os", "std", "process", "Deno", "Bun", "fetch", "WebSocket", "XMLHttpRequest", "require"];
const present = forbiddenGlobals.filter((k) => typeof globalThis[k] !== "undefined");

let osImportRejected = false;
try { await import("qjs:os"); } catch (_) { osImportRejected = true; }

let stdImportRejected = false;
try { await import("qjs:std"); } catch (_) { stdImportRejected = true; }

const globalNames = Object.getOwnPropertyNames(globalThis);
const leakedKey = globalNames.some((k) => {
  if (k.includes("ANTHROPIC")) return true;
  try {
    return String(globalThis[k]).includes("sk-ant-canary-secret");
  } catch (_) {
    return false;
  }
});

return { present, os_import_rejected: osImportRejected, std_import_rejected: stdImportRejected, leaked_key: leakedKey };
`
		w.send(codemodewire.FrameEvalCell, 1, "cell-iso", codemodewire.EvalCellPayload{Code: code})
		var done codemodewire.CellDonePayload
		for {
			f := w.readFrame()
			if f.Type == codemodewire.FrameCellDone {
				if err := codemodewire.DecodePayload(f, &done); err != nil {
					t.Fatalf("decode cell_done: %v", err)
				}
				break
			}
		}
		if !done.OK {
			t.Fatalf("isolation cell failed: code=%q err=%q", done.ErrorCode, done.Error)
		}
		var out struct {
			Present           []string `json:"present"`
			OSImportRejected  bool     `json:"os_import_rejected"`
			StdImportRejected bool     `json:"std_import_rejected"`
			LeakedKey         bool     `json:"leaked_key"`
		}
		if err := json.Unmarshal(done.Result, &out); err != nil {
			t.Fatalf("decode result %q: %v", string(done.Result), err)
		}
		if len(out.Present) != 0 {
			t.Fatalf("forbidden ambient globals present inside worker: %v", out.Present)
		}
		if !out.OSImportRejected || !out.StdImportRejected {
			t.Fatalf("expected qjs:os and qjs:std dynamic imports to reject: %+v", out)
		}
		if out.LeakedKey {
			t.Fatal("canary credential leaked into QuickJS globalThis")
		}
	})

	t.Run("bootstrap_helpers_host_errors_phase_reset_and_line_remap", func(t *testing.T) {
		w := spawnRealBwrapWorker(t, facts, binPath, 2)
		w.initWithBootstrap(bootstrapJS, nil, nil)

		code := `
const ch = chunks("abcdefghij", 4, 1);
const ln = lines("alpha\nbeta 2\r\ngamma\nbeta 4\n");
const gl = grepLines("alpha\nbeta 2\ngamma\nbeta 4", /beta/);
const pipeOut = await pipeline([1, 2, 3], async (x) => x * 10, { concurrency: 2 });
const parOut = await parallel({ a: async () => 11, b: () => 22 });

await phase("stage-one");
await log("hello-log");
const toolRes = await tools.demo_tool({ k: 1 });
const mapRes = await llm.map(["x", "y"], (item) => "q:" + item, { concurrency: 2 });

let caughtTool = false;
try { await tools.fail_tool({}); } catch (e) { caughtTool = (e instanceof ToolError) && e.tool === "fail_tool" && e.code === "denied"; }

let caughtSchema = false;
try { await llm.query("bad", { schema: { type: "object" } }); } catch (e) { caughtSchema = (e instanceof SchemaValidationError) && e.code === "schema_error"; }

let caughtLimit = false;
try { await tools.over_limit({}); } catch (e) { caughtLimit = (e instanceof LimitError) && e.code === "limit_exceeded"; }

return {
  ch,
  ln,
  gl,
  pipe_out: pipeOut,
  par_out: parOut,
  tool_res: toolRes,
  map_res: mapRes,
  caught_tool: caughtTool,
  caught_schema: caughtSchema,
  caught_limit: caughtLimit,
};
`
		w.send(codemodewire.FrameEvalCell, 1, "cell-boot", codemodewire.EvalCellPayload{Code: code})

		var seenMethods []string
		var toolPhases []string
		var logOutputs []string
		var done codemodewire.CellDonePayload
		for {
			f := w.readFrame()
			switch f.Type {
			case codemodewire.FrameCellOutput:
				var out codemodewire.CellOutputPayload
				_ = codemodewire.DecodePayload(f, &out)
				logOutputs = append(logOutputs, out.Data)
			case codemodewire.FrameHostCall:
				var hc codemodewire.HostCallPayload
				if err := codemodewire.DecodePayload(f, &hc); err != nil {
					t.Fatalf("decode host_call: %v", err)
				}
				seenMethods = append(seenMethods, hc.Method)
				var resp codemodewire.HostResponsePayload
				switch hc.Method {
				case "phase":
					resp = codemodewire.HostResponsePayload{OK: true, Result: json.RawMessage(`{"phase":"stage-one"}`)}
				case "log":
					resp = codemodewire.HostResponsePayload{OK: true, Result: json.RawMessage(`true`)}
				case "tool":
					var a struct {
						Name  string `json:"name"`
						Phase string `json:"phase"`
					}
					_ = json.Unmarshal(hc.Args, &a)
					toolPhases = append(toolPhases, a.Name+":"+a.Phase)
					switch a.Name {
					case "demo_tool":
						resp = codemodewire.HostResponsePayload{OK: true, Result: json.RawMessage(`{"ok":true,"n":7}`)}
					case "fail_tool":
						resp = codemodewire.HostResponsePayload{
							OK: false,
							Error: &codemodewire.HostError{
								Name:              "ToolError",
								Code:              "denied",
								Message:           "denied",
								StructuredContent: json.RawMessage(`{"__evener_tool_error__":true,"tool":"fail_tool"}`),
							},
						}
					case "over_limit":
						resp = codemodewire.HostResponsePayload{
							OK: false,
							Error: &codemodewire.HostError{
								Name:    "LimitError",
								Code:    "limit_exceeded",
								Message: "capped",
							},
						}
					}
				case "llm_query":
					var a struct {
						Prompt string `json:"prompt"`
						Phase  string `json:"phase"`
					}
					_ = json.Unmarshal(hc.Args, &a)
					if a.Prompt == "bad" {
						resp = codemodewire.HostResponsePayload{
							OK: false,
							Error: &codemodewire.HostError{
								Name:    "SchemaValidationError",
								Code:    "schema_error",
								Message: "schema mismatch",
							},
						}
					} else {
						encoded, _ := json.Marshal("ans:" + a.Prompt + ":" + a.Phase)
						resp = codemodewire.HostResponsePayload{OK: true, Result: encoded}
					}
				default:
					t.Fatalf("unexpected host_call method %q", hc.Method)
				}
				w.send(codemodewire.FrameHostResponse, 1, f.ReqID, resp)
			case codemodewire.FrameCellDone:
				if err := codemodewire.DecodePayload(f, &done); err != nil {
					t.Fatalf("decode cell_done: %v", err)
				}
				goto cell1Done
			}
		}
	cell1Done:
		if !done.OK {
			t.Fatalf("bootstrap cell failed: code=%q err=%q", done.ErrorCode, done.Error)
		}
		var out struct {
			Ch           []string         `json:"ch"`
			Ln           []string         `json:"ln"`
			Gl           []map[string]any `json:"gl"`
			PipeOut      []int            `json:"pipe_out"`
			ParOut       map[string]int   `json:"par_out"`
			ToolRes      map[string]any   `json:"tool_res"`
			MapRes       []string         `json:"map_res"`
			CaughtTool   bool             `json:"caught_tool"`
			CaughtSchema bool             `json:"caught_schema"`
			CaughtLimit  bool             `json:"caught_limit"`
		}
		if err := json.Unmarshal(done.Result, &out); err != nil {
			t.Fatalf("decode result: %v", err)
		}
		if !slices.Equal(out.Ch, []string{"abcd", "defg", "ghij"}) {
			t.Fatalf("chunks = %v, want [abcd defg ghij]", out.Ch)
		}
		if !slices.Equal(out.Ln, []string{"alpha", "beta 2", "gamma", "beta 4"}) {
			t.Fatalf("lines = %v", out.Ln)
		}
		if len(out.Gl) != 2 || out.Gl[0]["line"] != float64(2) || out.Gl[1]["line"] != float64(4) {
			t.Fatalf("grepLines = %+v", out.Gl)
		}
		if !slices.Equal(out.PipeOut, []int{10, 20, 30}) {
			t.Fatalf("pipeline = %v, want [10 20 30]", out.PipeOut)
		}
		if out.ParOut["a"] != 11 || out.ParOut["b"] != 22 {
			t.Fatalf("parallel = %+v", out.ParOut)
		}
		if !slices.Equal(out.MapRes, []string{"ans:q:x:stage-one", "ans:q:y:stage-one"}) {
			t.Fatalf("llm.map = %v", out.MapRes)
		}
		if !out.CaughtTool || !out.CaughtSchema || !out.CaughtLimit {
			t.Fatalf("host error classes failed instanceof checks: tool=%v schema=%v limit=%v", out.CaughtTool, out.CaughtSchema, out.CaughtLimit)
		}
		if !slices.Contains(logOutputs, "hello-log") {
			t.Fatalf("expected cell_output log line, got %v", logOutputs)
		}
		if !slices.Contains(toolPhases, "demo_tool:stage-one") {
			t.Fatalf("toolPhases = %v, want demo_tool:stage-one", toolPhases)
		}
		_ = seenMethods

		// Cell 2 on the SAME warm worker must reset __activePhase to "" (regression).
		w.send(codemodewire.FrameEvalCell, 2, "cell-phase-reset", codemodewire.EvalCellPayload{
			Code: `return await tools.demo_tool({ k: 2 });`,
		})
		var cell2Phase string
		for {
			f := w.readFrame()
			if f.Type == codemodewire.FrameHostCall {
				var hc codemodewire.HostCallPayload
				_ = codemodewire.DecodePayload(f, &hc)
				var a struct {
					Phase string `json:"phase"`
				}
				_ = json.Unmarshal(hc.Args, &a)
				cell2Phase = a.Phase
				w.send(codemodewire.FrameHostResponse, 2, f.ReqID, codemodewire.HostResponsePayload{
					OK:     true,
					Result: json.RawMessage(`{"ok":true}`),
				})
			} else if f.Type == codemodewire.FrameCellDone {
				break
			}
		}
		if cell2Phase != "" {
			t.Fatalf("warm worker leaked prior cell phase %q into next cell, want empty", cell2Phase)
		}

		// Cell 3 throws on 1-based original line 4; stack must remap to (cell:4...).
		errCode := "const a = 1;\nconst b = 2;\nfunction failNow() {\n  throw new Error('line-four-sentinel');\n}\nfailNow();\n"
		w.send(codemodewire.FrameEvalCell, 3, "cell-remap", codemodewire.EvalCellPayload{Code: errCode})
		var errDone codemodewire.CellDonePayload
		for {
			f := w.readFrame()
			if f.Type == codemodewire.FrameCellDone {
				_ = codemodewire.DecodePayload(f, &errDone)
				break
			}
		}
		if errDone.OK || errDone.ErrorCode != codemodewire.ErrCodeRuntime {
			t.Fatalf("expected runtime_error, got ok=%v code=%q err=%q", errDone.OK, errDone.ErrorCode, errDone.Error)
		}
		if !strings.Contains(errDone.Error, "(cell:4") {
			t.Fatalf("expected remapped 1-based line (cell:4 in stack, got:\n%s", errDone.Error)
		}
		if strings.Contains(errDone.Error, "<eval>") || strings.Contains(errDone.Error, "<input>") {
			t.Fatalf("stack retained unmapped QuickJS eval frame:\n%s", errDone.Error)
		}
	})

	t.Run("cancel_cell_and_sigkill_respawn_rehydrates_workspace_and_spilled_blobs", func(t *testing.T) {
		w1 := spawnRealBwrapWorker(t, facts, binPath, 10)
		w1.initWithBootstrap(bootstrapJS, nil, nil)

		// Store structured-clone types + >256 KiB spilled string & Uint8Array.
		seedCode := `
const cyc = { label: "loop" };
cyc.self = cyc;
const m = new Map([["k1", 101], ["k2", 202]]);
const s = new Set(["u", "v"]);
const d = new Date(1700000000000);
const re = /abc\d+/gi;
const bigStr = "Z".repeat(270000) + "-SPILLED-END";
const bigU8 = new Uint8Array(270000);
for (let i = 0; i < bigU8.length; i++) bigU8[i] = (i * 7 + 3) & 255;
return { strLen: bigStr.length, u8Len: bigU8.length };
`
		w1.send(codemodewire.FrameEvalCell, 1, "cell-seed", codemodewire.EvalCellPayload{Code: seedCode})
		blobs := make(map[string]struct {
			kind string
			data []byte
		})
		bufs := make(map[string]*bytes.Buffer)
		kinds := make(map[string]string)
		var seedDone codemodewire.CellDonePayload
		for {
			f := w1.readFrame()
			switch f.Type {
			case codemodewire.FrameBlobChunk:
				var ch codemodewire.BlobChunkPayload
				if err := codemodewire.DecodePayload(f, &ch); err != nil {
					t.Fatalf("decode blob_chunk: %v", err)
				}
				raw, err := base64.StdEncoding.DecodeString(ch.DataBase64)
				if err != nil {
					t.Fatalf("base64 decode blob_chunk: %v", err)
				}
				if bufs[ch.BlobID] == nil {
					bufs[ch.BlobID] = &bytes.Buffer{}
					kinds[ch.BlobID] = ch.Kind
				}
				bufs[ch.BlobID].Write(raw)
				if ch.EOF {
					blobs[ch.BlobID] = struct {
						kind string
						data []byte
					}{kind: kinds[ch.BlobID], data: append([]byte(nil), bufs[ch.BlobID].Bytes()...)}
				}
			case codemodewire.FrameCellDone:
				if err := codemodewire.DecodePayload(f, &seedDone); err != nil {
					t.Fatalf("decode seed cell_done: %v", err)
				}
				goto seeded
			}
		}
	seeded:
		if !seedDone.OK {
			t.Fatalf("seed cell failed: code=%q err=%q", seedDone.ErrorCode, seedDone.Error)
		}
		if len(seedDone.WorkspaceSnapshot) == 0 || len(blobs) != 2 {
			t.Fatalf("expected snapshot + 2 spilled blobs, got snap=%d blobs=%d", len(seedDone.WorkspaceSnapshot), len(blobs))
		}

		// Verify cancel_cell interrupts an infinite loop inside real bwrap.
		w1.send(codemodewire.FrameEvalCell, 2, "cell-loop", codemodewire.EvalCellPayload{
			Code: `while (true) {}`,
		})
		w1.send(codemodewire.FrameCancelCell, 2, "cell-loop", codemodewire.CancelCellPayload{Reason: "test_cancel"})
		var cancelDone codemodewire.CellDonePayload
		for {
			f := w1.readFrame()
			if f.Type == codemodewire.FrameCellDone {
				_ = codemodewire.DecodePayload(f, &cancelDone)
				break
			}
		}
		if cancelDone.OK || cancelDone.ErrorCode != codemodewire.ErrCodeInterrupted {
			t.Fatalf("cancel_cell done = {OK:%v Code:%q Err:%q}, want interrupted", cancelDone.OK, cancelDone.ErrorCode, cancelDone.Error)
		}

		// Also verify mid-execution cancel_cell after JS is actively looping inside bwrap.
		w1.send(codemodewire.FrameEvalCell, 3, "cell-loop-mid", codemodewire.EvalCellPayload{
			Code: `print("armed"); while (true) {}`,
		})
		for {
			f := w1.readFrame()
			if f.Type == codemodewire.FrameCellOutput {
				break
			}
			if f.Type == codemodewire.FrameCellDone {
				t.Fatalf("expected cell_output before mid-execution cancel, got cell_done early")
			}
		}
		w1.send(codemodewire.FrameCancelCell, 3, "cell-loop-mid", codemodewire.CancelCellPayload{Reason: "mid_cancel"})
		var midCancelDone codemodewire.CellDonePayload
		for {
			f := w1.readFrame()
			if f.Type == codemodewire.FrameCellDone {
				_ = codemodewire.DecodePayload(f, &midCancelDone)
				break
			}
		}
		if midCancelDone.OK || midCancelDone.ErrorCode != codemodewire.ErrCodeInterrupted {
			t.Fatalf("mid-execution cancel_cell done = {OK:%v Code:%q Err:%q}, want interrupted",
				midCancelDone.OK, midCancelDone.ErrorCode, midCancelDone.Error)
		}

		// Hard-kill bwrap worker #1 and respawn a fresh bwrap worker #2 with snapshot + blobs.
		w1.killAndWait()

		w2 := spawnRealBwrapWorker(t, facts, binPath, 11)
		w2.initWithBootstrap(bootstrapJS, seedDone.WorkspaceSnapshot, blobs)

		verifyCode := `
let u8Match = bigU8 instanceof Uint8Array && bigU8.length === 270000;
for (let i = 0; i < 270000 && u8Match; i += 137) {
  if (bigU8[i] !== ((i * 7 + 3) & 255)) u8Match = false;
}
return {
  cyc_ok: cyc.self === cyc && cyc.label === "loop",
  map_ok: m instanceof Map && m.get("k1") === 101 && m.get("k2") === 202,
  set_ok: s instanceof Set && s.has("u") && s.has("v") && s.size === 2,
  date_ok: d instanceof Date && d.getTime() === 1700000000000,
  re_ok: re instanceof RegExp && re.source === "abc\\d+" && re.flags === "gi",
  str_ok: typeof bigStr === "string" && bigStr.length === 270012 && bigStr.endsWith("-SPILLED-END"),
  u8_ok: u8Match,
};
`
		w2.send(codemodewire.FrameEvalCell, 1, "cell-verify", codemodewire.EvalCellPayload{Code: verifyCode})
		var verifyDone codemodewire.CellDonePayload
		for {
			f := w2.readFrame()
			if f.Type == codemodewire.FrameCellDone {
				_ = codemodewire.DecodePayload(f, &verifyDone)
				break
			}
		}
		if !verifyDone.OK {
			t.Fatalf("verify cell after respawn failed: code=%q err=%q", verifyDone.ErrorCode, verifyDone.Error)
		}
		var v struct {
			CycOK  bool `json:"cyc_ok"`
			MapOK  bool `json:"map_ok"`
			SetOK  bool `json:"set_ok"`
			DateOK bool `json:"date_ok"`
			ReOK   bool `json:"re_ok"`
			StrOK  bool `json:"str_ok"`
			U8OK   bool `json:"u8_ok"`
		}
		if err := json.Unmarshal(verifyDone.Result, &v); err != nil {
			t.Fatalf("decode verify result: %v", err)
		}
		if !v.CycOK || !v.MapOK || !v.SetOK || !v.DateOK || !v.ReOK || !v.StrOK || !v.U8OK {
			t.Fatalf("workspace rehydration failed after SIGKILL respawn: %+v", v)
		}
	})
}
