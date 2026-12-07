//go:build darwin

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

func requireDarwinSeatbeltFacts(t *testing.T) sandbox.HostFacts {
	t.Helper()
	facts := sandbox.RealProber{}.Probe()
	if !facts.SeatbeltAvailable() {
		t.Skipf("macOS Seatbelt unavailable on host: os=%q path=%q", facts.OS, facts.SandboxExecPath)
	}
	return facts
}

// TestSeatbeltCodeWorker_OSContainmentEnforcesZeroFSZeroNetZeroEnv verifies
// macOS Seatbelt confinement for _code-worker on darwin hosts/CI.
//
// Not parallel: uses t.Setenv to plant a canary credential in parent env.
func TestSeatbeltCodeWorker_OSContainmentEnforcesZeroFSZeroNetZeroEnv(t *testing.T) {
	facts := requireDarwinSeatbeltFacts(t)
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
		t.Fatal("expected non-nil darwin Seatbelt wrapper")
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
		SecretFileReadOK bool     `json:"secret_file_read_ok"`
		TCPDialOK        bool     `json:"tcp_dial_ok"`
	}
	if err := json.Unmarshal(stdoutBytes, &rep); err != nil {
		t.Fatalf("decode probe report %q: %v", string(stdoutBytes), err)
	}
	if rep.SecretFileReadOK {
		t.Fatalf("Seatbelt worker read host file %q", hostSecretPath)
	}
	if rep.TCPDialOK {
		t.Fatalf("Seatbelt worker dialed host TCP %q", ln.Addr().String())
	}
	if rep.AnthropicAPIKey != "" {
		t.Fatalf("Seatbelt worker observed parent ANTHROPIC_API_KEY=%q", rep.AnthropicAPIKey)
	}
	for _, kv := range rep.Env {
		if kv == "GOMEMLIMIT=128MiB" || kv == "TZ=UTC" || strings.HasPrefix(kv, "PWD=") {
			continue
		}
		t.Fatalf("Seatbelt worker env leaked unexpected entry %q (full env=%v)", kv, rep.Env)
	}
	if !slices.Contains(rep.Env, "GOMEMLIMIT=128MiB") || !slices.Contains(rep.Env, "TZ=UTC") {
		t.Fatalf("Seatbelt worker env missing required scrubbed entries: %v", rep.Env)
	}
}

// TestSeatbeltCodeWorker_RealEvenerBootstrapAndRespawn exercises the compiled
// evener _code-worker binary with real bootstrap.js inside macOS Seatbelt.
//
// Not parallel: uses t.Setenv to plant a canary credential in parent env.
func TestSeatbeltCodeWorker_RealEvenerBootstrapAndRespawn(t *testing.T) {
	facts := requireDarwinSeatbeltFacts(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-canary-secret")

	binPath := buildRealEvenerBinary(t)
	bootstrapJS := loadRealBootstrapJS(t)

	spawn := func(epoch uint64) (*execenv.PipeHandle, *codemodewire.FrameReader, *bytes.Buffer, func()) {
		wrapper, err := sandbox.NewCodeWorkerWrapper(facts, binPath)
		if err != nil {
			t.Fatalf("NewCodeWorkerWrapper: %v", err)
		}
		name, args, err := wrapper.Wrap([]string{binPath, "_code-worker"})
		if err != nil {
			t.Fatalf("wrapper.Wrap: %v", err)
		}
		env := execenv.NewLocalExecutionEnvironment(t.TempDir())
		handle, err := env.SpawnPipeArgv(context.Background(), name, args, []string{"GOMEMLIMIT=128MiB", "TZ=UTC"})
		if err != nil {
			t.Fatalf("SpawnPipeArgv: %v", err)
		}
		var stderr bytes.Buffer
		errDone := make(chan struct{})
		go func() {
			defer close(errDone)
			_, _ = io.Copy(&stderr, handle.Stderr)
		}()
		closed := false
		cleanup := func() {
			if closed {
				return
			}
			closed = true
			if handle.Kill != nil {
				handle.Kill()
			}
			_ = handle.Stdin.Close()
			_ = handle.Stdout.Close()
			_, _ = handle.Wait()
			<-errDone
		}
		t.Cleanup(cleanup)
		return handle, codemodewire.NewFrameReader(handle.Stdout, codemodewire.MaxFrameBytes), &stderr, cleanup
	}

	buildID := codemodewire.BuildIdentity(buildinfo.VersionLong(), binPath)
	h1, r1, stderr1, kill1 := spawn(1)
	initF, _ := codemodewire.NewFrame(codemodewire.FrameInit, 1, 0, "init-1", codemodewire.InitPayload{
		ProtocolVersion: codemodewire.ProtocolVersion,
		BuildID:         buildID,
		BootstrapJS:     bootstrapJS,
	})
	if err := codemodewire.WriteFrame(h1.Stdin, initF); err != nil {
		t.Fatalf("write init: %v", err)
	}
	readyF, err := r1.ReadFrame()
	if err != nil {
		t.Fatalf("read ready: %v (stderr=%q)", err, stderr1.String())
	}
	var ready codemodewire.ReadyPayload
	_ = codemodewire.DecodePayload(readyF, &ready)
	if !ready.OK {
		t.Fatalf("ready failed: %+v", ready)
	}

	// Verify bootstrap helpers, line remapping, and spilled blob checkpoint.
	evalF, _ := codemodewire.NewFrame(codemodewire.FrameEvalCell, 1, 1, "c1", codemodewire.EvalCellPayload{
		Code: `const big = "M".repeat(270000) + "-END"; return { chunks: chunks("abcdef", 3, 0), len: big.length };`,
	})
	_ = codemodewire.WriteFrame(h1.Stdin, evalF)
	blobs := make(map[string]struct {
		kind string
		data []byte
	})
	bufs := make(map[string]*bytes.Buffer)
	kinds := make(map[string]string)
	var done1 codemodewire.CellDonePayload
	for {
		f, err := r1.ReadFrame()
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		if f.Type == codemodewire.FrameBlobChunk {
			var ch codemodewire.BlobChunkPayload
			_ = codemodewire.DecodePayload(f, &ch)
			raw, _ := base64.StdEncoding.DecodeString(ch.DataBase64)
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
		} else if f.Type == codemodewire.FrameCellDone {
			_ = codemodewire.DecodePayload(f, &done1)
			break
		}
	}
	if !done1.OK || len(blobs) != 1 {
		t.Fatalf("cell 1 failed or missing spilled blob: ok=%v blobs=%d err=%q", done1.OK, len(blobs), done1.Error)
	}

	// Verify 1-based line remap.
	errEval, _ := codemodewire.NewFrame(codemodewire.FrameEvalCell, 1, 2, "c2", codemodewire.EvalCellPayload{
		Code: "const x = 1;\nthrow new Error('seatbelt-line-2');\n",
	})
	_ = codemodewire.WriteFrame(h1.Stdin, errEval)
	var doneErr codemodewire.CellDonePayload
	for {
		f, err := r1.ReadFrame()
		if err != nil {
			t.Fatalf("read err frame: %v", err)
		}
		if f.Type == codemodewire.FrameCellDone {
			_ = codemodewire.DecodePayload(f, &doneErr)
			break
		}
	}
	if doneErr.OK || !strings.Contains(doneErr.Error, "(cell:2") {
		t.Fatalf("expected remapped (cell:2 error, got ok=%v err=%q", doneErr.OK, doneErr.Error)
	}

	kill1()

	// Respawn under Seatbelt and rehydrate spilled blob.
	h2, r2, stderr2, _ := spawn(2)
	var blobIDs []string
	for id := range blobs {
		blobIDs = append(blobIDs, id)
	}
	init2, _ := codemodewire.NewFrame(codemodewire.FrameInit, 2, 0, "init-2", codemodewire.InitPayload{
		ProtocolVersion:   codemodewire.ProtocolVersion,
		BuildID:           buildID,
		BootstrapJS:       bootstrapJS,
		WorkspaceSnapshot: done1.WorkspaceSnapshot,
		BlobIDs:           blobIDs,
	})
	_ = codemodewire.WriteFrame(h2.Stdin, init2)
	for _, id := range blobIDs {
		b := blobs[id]
		data := b.data
		seq := 0
		for len(data) > 0 || seq == 0 {
			n := min(len(data), 64<<10)
			chunk := data[:n]
			data = data[n:]
			bf, _ := codemodewire.NewFrame(codemodewire.FrameBlobChunk, 2, 0, "init-2", codemodewire.BlobChunkPayload{
				BlobID:     id,
				Kind:       b.kind,
				Seq:        seq,
				DataBase64: base64.StdEncoding.EncodeToString(chunk),
				TotalBytes: len(b.data),
				EOF:        len(data) == 0,
			})
			_ = codemodewire.WriteFrame(h2.Stdin, bf)
			seq++
		}
	}
	rf2, err := r2.ReadFrame()
	if err != nil {
		t.Fatalf("read ready2: %v (stderr=%q)", err, stderr2.String())
	}
	var ready2 codemodewire.ReadyPayload
	_ = codemodewire.DecodePayload(rf2, &ready2)
	if !ready2.OK {
		t.Fatalf("ready2 failed: %+v", ready2)
	}
	eval3, _ := codemodewire.NewFrame(codemodewire.FrameEvalCell, 2, 1, "c3", codemodewire.EvalCellPayload{
		Code: `return typeof big === "string" && big.length === 270004 && big.endsWith("-END");`,
	})
	_ = codemodewire.WriteFrame(h2.Stdin, eval3)
	var done3 codemodewire.CellDonePayload
	for {
		f, err := r2.ReadFrame()
		if err != nil {
			t.Fatalf("read done3: %v", err)
		}
		if f.Type == codemodewire.FrameCellDone {
			_ = codemodewire.DecodePayload(f, &done3)
			break
		}
	}
	if !done3.OK || string(done3.Result) != "true" {
		t.Fatalf("rehydrated blob check failed: ok=%v res=%s err=%q", done3.OK, string(done3.Result), done3.Error)
	}
}
