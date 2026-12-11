package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/internal/plugins"
	"primeradiant.com/evener/llm"
)

func TestCLI_CodeModeFlagsReachSessionConfig(t *testing.T) {
	t.Run("run_flags_and_default_worker_command", func(t *testing.T) {
		installRunScriptedProvider(t, &scriptedProvider{name: "openai"})
		oldEnsure := runEnsureUserConfigDirs
		oldResolve := runResolvePlugins
		oldNew := runNewSession
		oldRestore := runRestoreSession
		oldExe := codeWorkerExecutable
		t.Cleanup(func() {
			runEnsureUserConfigDirs = oldEnsure
			runResolvePlugins = oldResolve
			runNewSession = oldNew
			runRestoreSession = oldRestore
			codeWorkerExecutable = oldExe
		})
		runEnsureUserConfigDirs = func() error { return nil }
		runResolvePlugins = func(context.Context, []string, *[]string) (plugins.LaunchPluginResolution, error) {
			return plugins.LaunchPluginResolution{}, nil
		}
		codeWorkerExecutable = func() (string, error) { return "/opt/evener/bin/evener", nil }

		stopCreate := errors.New("stop-after-capture")
		var got agent.SessionConfig
		runNewSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
			got = cfg
			return nil, stopCreate
		}

		fs, flags := newRunFlagSet(&bytes.Buffer{})
		if err := fs.Parse([]string{
			"--model", "openai/gpt-test",
			"--tool-mode", "code_mode_only",
			"--code-llm-model", "openai/gpt-mini",
			"hello",
		}); err != nil {
			t.Fatalf("parse run flags: %v", err)
		}
		err := run(context.Background(), runConfig{
			prompt:                "hello",
			model:                 *flags.model,
			workDir:               t.TempDir(),
			stateDir:              t.TempDir(),
			codeMode:              *flags.codeMode,
			codeModeExplicit:      explicitBoolFlag(fs, "code-mode", *flags.codeMode),
			toolMode:              *flags.toolMode,
			codeLLMModel:          *flags.codeLLMModel,
			noDefaultMarketplaces: true,
			stdout:                &bytes.Buffer{},
			stderr:                &bytes.Buffer{},
		})
		if !errors.Is(err, stopCreate) {
			t.Fatalf("run error = %v, want %v", err, stopCreate)
		}
		if !got.CodeMode || got.ToolMode != agent.ToolModeCodeModeOnly || got.CodeLLMModel != "openai/gpt-mini" {
			t.Fatalf("run SessionConfig = (CodeMode=%v, ToolMode=%q, CodeLLMModel=%q), want (true, code_mode_only, openai/gpt-mini)", got.CodeMode, got.ToolMode, got.CodeLLMModel)
		}
		if len(got.CodeWorkerCommand) != 2 || got.CodeWorkerCommand[0] != "/opt/evener/bin/evener" || got.CodeWorkerCommand[1] != "_code-worker" {
			t.Fatalf("run CodeWorkerCommand = %v, want [/opt/evener/bin/evener _code-worker]", got.CodeWorkerCommand)
		}

		// Invalid --tool-mode is rejected before session construction.
		if badErr := run(context.Background(), runConfig{
			prompt:                "hello",
			model:                 "openai/gpt-test",
			workDir:               t.TempDir(),
			stateDir:              t.TempDir(),
			toolMode:              "bogus_mode",
			noDefaultMarketplaces: true,
			stdout:                &bytes.Buffer{},
			stderr:                &bytes.Buffer{},
		}); badErr == nil || errors.Is(badErr, stopCreate) {
			t.Fatalf("expected invalid --tool-mode error, got %v", badErr)
		}

		// Resume with explicit --code-mode propagates RestoreSessionConfig.CodeMode=&true
		// and --tool-mode propagates RestoreSessionConfig.ToolMode.
		fsResume, flagsResume := newRunFlagSet(&bytes.Buffer{})
		if err := fsResume.Parse([]string{
			"--code-mode",
			"--tool-mode", "hybrid",
			"--code-llm-model", "anthropic/claude-haiku",
			"hello",
		}); err != nil {
			t.Fatalf("parse resume flags: %v", err)
		}
		stateDir := t.TempDir()
		const sessionID = "02wMz5Txv1C3Hut0M8GCeD"
		if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
			ID:        sessionID,
			ProfileID: "openai",
			Model:     "gpt-test",
			Config:    schema.ConfigSnapshot{CodeMode: false},
			CreatedAt: time.Unix(1, 0).UTC(),
			UpdatedAt: time.Unix(2, 0).UTC(),
		}); err != nil {
			t.Fatalf("SaveSessionMeta: %v", err)
		}
		var gotRestore agent.RestoreSessionConfig
		runRestoreSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, _ schema.SessionMeta, restoreCfg agent.RestoreSessionConfig) (*agent.Session, error) {
			gotRestore = restoreCfg
			return nil, stopCreate
		}
		err = run(context.Background(), runConfig{
			prompt:                "hello",
			resume:                sessionID,
			workDir:               t.TempDir(),
			stateDir:              stateDir,
			codeMode:              *flagsResume.codeMode,
			codeModeExplicit:      explicitBoolFlag(fsResume, "code-mode", *flagsResume.codeMode),
			toolMode:              *flagsResume.toolMode,
			codeLLMModel:          *flagsResume.codeLLMModel,
			noDefaultMarketplaces: true,
			stdout:                &bytes.Buffer{},
			stderr:                &bytes.Buffer{},
		})
		if !errors.Is(err, stopCreate) {
			t.Fatalf("run resume error = %v, want %v", err, stopCreate)
		}
		if gotRestore.CodeMode == nil || !*gotRestore.CodeMode || gotRestore.ToolMode != agent.ToolModeHybrid || gotRestore.CodeLLMModel != "anthropic/claude-haiku" {
			t.Fatalf("run resume RestoreSessionConfig = (CodeMode=%v, ToolMode=%q, CodeLLMModel=%q), want (&true, hybrid, anthropic/claude-haiku)", gotRestore.CodeMode, gotRestore.ToolMode, gotRestore.CodeLLMModel)
		}
	})

	t.Run("serve_flags_and_resume_worker_command", func(t *testing.T) {
		installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
		oldExe := codeWorkerExecutable
		t.Cleanup(func() { codeWorkerExecutable = oldExe })
		codeWorkerExecutable = func() (string, error) { return "/opt/evener/bin/evener", nil }

		errStop := errors.New("stop-serve")
		deps := defaultServeDeps()
		deps.ensureConfigDirs = func() error { return nil }
		deps.seedMarketplaces = func(context.Context) error { return nil }
		var got agent.SessionConfig
		deps.newSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
			got = cfg
			return nil, errStop
		}

		args := []string{
			"--model", "openai/gpt-test",
			"--dir", t.TempDir(),
			"--state-dir", t.TempDir(),
			"--run-dir", t.TempDir(),
			"--tool-mode", "code_mode_only",
			"--code-llm-model", "anthropic/claude-haiku",
		}
		if err := runServeWithDeps(args, deps); !errors.Is(err, errStop) {
			t.Fatalf("serve error = %v, want %v", err, errStop)
		}
		if !got.CodeMode || got.ToolMode != agent.ToolModeCodeModeOnly || got.CodeLLMModel != "anthropic/claude-haiku" {
			t.Fatalf("serve SessionConfig = (CodeMode=%v, ToolMode=%q, CodeLLMModel=%q), want (true, code_mode_only, anthropic/claude-haiku)", got.CodeMode, got.ToolMode, got.CodeLLMModel)
		}
		if len(got.CodeWorkerCommand) != 2 || got.CodeWorkerCommand[0] != "/opt/evener/bin/evener" || got.CodeWorkerCommand[1] != "_code-worker" {
			t.Fatalf("serve CodeWorkerCommand = %v, want [/opt/evener/bin/evener _code-worker]", got.CodeWorkerCommand)
		}

		// Resume without --code-mode leaves RestoreSessionConfig.CodeMode nil
		// (preserving saved metadata) and still passes CodeWorkerCommand.
		stateDir := t.TempDir()
		const sessionID = "02wMz5Txv1C3Hut0M8GCeC"
		if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
			ID:        sessionID,
			ProfileID: "openai",
			Model:     "gpt-test",
			Config:    schema.ConfigSnapshot{CodeMode: true},
			CreatedAt: time.Unix(1, 0).UTC(),
			UpdatedAt: time.Unix(2, 0).UTC(),
		}); err != nil {
			t.Fatalf("SaveSessionMeta: %v", err)
		}
		var gotRestore agent.RestoreSessionConfig
		deps.restoreSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, _ schema.SessionMeta, restoreCfg agent.RestoreSessionConfig) (*agent.Session, error) {
			gotRestore = restoreCfg
			return nil, errStop
		}
		if err := runServeWithDeps([]string{
			"--resume", sessionID,
			"--dir", filepath.Clean(stateDir),
			"--state-dir", stateDir,
			"--run-dir", t.TempDir(),
		}, deps); !errors.Is(err, errStop) {
			t.Fatalf("serve resume error = %v, want %v", err, errStop)
		}
		if gotRestore.CodeMode != nil {
			t.Fatalf("serve resume without --code-mode set CodeMode=%v, want nil", *gotRestore.CodeMode)
		}
		if len(gotRestore.CodeWorkerCommand) != 2 || gotRestore.CodeWorkerCommand[0] != "/opt/evener/bin/evener" || gotRestore.CodeWorkerCommand[1] != "_code-worker" {
			t.Fatalf("serve RestoreSessionConfig.CodeWorkerCommand = %v, want [/opt/evener/bin/evener _code-worker]", gotRestore.CodeWorkerCommand)
		}

		// Resume WITH explicit --code-mode passes CodeMode=&true.
		gotRestore = agent.RestoreSessionConfig{}
		if err := runServeWithDeps([]string{
			"--resume", sessionID,
			"--code-mode",
			"--dir", filepath.Clean(stateDir),
			"--state-dir", stateDir,
			"--run-dir", t.TempDir(),
		}, deps); !errors.Is(err, errStop) {
			t.Fatalf("serve resume --code-mode error = %v, want %v", err, errStop)
		}
		if gotRestore.CodeMode == nil || !*gotRestore.CodeMode {
			t.Fatalf("serve resume --code-mode CodeMode = %v, want &true", gotRestore.CodeMode)
		}
	})
}

func TestCodeMode_RealQuickJSWorkerEndToEndPersistenceAndRestore(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("OS code-worker sandbox supported on linux/darwin only")
	}
	t.Parallel()

	exePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	workerCmd := []string{exePath, "_code-worker"}

	stateDir := t.TempDir()
	workDir := t.TempDir()

	prov := &codeModeEndToEndProvider{
		scriptedProvider: &scriptedProvider{
			name: "openai",
			steps: []func(llm.Request) llm.Response{
				func(req llm.Request) llm.Response {
					return llm.Response{
						Provider: "openai",
						Model:    req.Model,
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{{
								Kind: llm.ContentToolCall,
								ToolCall: &llm.ToolCallData{
									ID:        "rc-1",
									Name:      "run_code",
									Type:      "function",
									Arguments: json.RawMessage(`{"code":"await phase('seed'); const base = 40; store('label', 'alpha'); const big = '😀' + 'x'.repeat(300000); const hi = big.slice(0, 1); const lo = big.slice(1, 2); const keyed = { [hi]: lo }; const bytes = new Uint8Array([7, 8, 9]); return base + 2;"}`),
								},
							}},
						},
						Finish: llm.FinishReason{Reason: llm.FinishReasonToolCalls},
					}
				},
				func(req llm.Request) llm.Response {
					lastMsg := req.Messages[len(req.Messages)-1]
					var gotText strings.Builder
					for _, p := range lastMsg.Content {
						if p.ToolResult != nil {
							if s, ok := p.ToolResult.Content.(string); ok {
								gotText.WriteString(s)
							}
						}
					}
					return scriptedCommunicate("seeded:" + gotText.String())
				},
				func(req llm.Request) llm.Response {
					return llm.Response{
						Provider: "openai",
						Model:    req.Model,
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{{
								Kind: llm.ContentToolCall,
								ToolCall: &llm.ToolCallData{
									ID:        "rc-2",
									Name:      "run_code",
									Type:      "function",
									Arguments: json.RawMessage(`{"code":"const mapped = await llm.map(['alpha', 'beta', 'gamma'], (item) => 'upper:' + item, { concurrency: 3 }); return { base, label: load('label'), sum: base + 8, bigLen: big.length, rejoined: (hi + lo) === '😀', keyedOK: (hi + keyed[hi]) === '😀', bytesOK: bytes.length === 3 && bytes[0] === 7 && bytes[2] === 9, mapped };"}`),
								},
							}},
						},
						Finish: llm.FinishReason{Reason: llm.FinishReasonToolCalls},
					}
				},
				func(req llm.Request) llm.Response {
					lastMsg := req.Messages[len(req.Messages)-1]
					var gotText strings.Builder
					for _, p := range lastMsg.Content {
						if p.ToolResult != nil {
							if s, ok := p.ToolResult.Content.(string); ok {
								gotText.WriteString(s)
							}
						}
					}
					return scriptedCommunicate(gotText.String())
				},
			},
		},
	}

	client := llm.NewClient()
	client.Register(prov)
	profile := provider.NewOpenAIProfile("gpt-test")

	sess1, err := agent.NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workDir), agent.SessionConfig{
		StateDir:          stateDir,
		CodeMode:          true,
		CodeWorkerCommand: workerCmd,
		ForceRealIO:       true,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sessID := sess1.ID()
	seedMsg, err := sess1.ProcessInput(context.Background(), "seed workspace", nil)
	if err != nil {
		sess1.Close()
		t.Fatalf("sess1 ProcessInput: %v", err)
	}
	if !strings.Contains(seedMsg, "42") {
		sess1.Close()
		t.Fatalf("sess1 rc-1 output = %q, want 42", seedMsg)
	}
	sess1.Close()

	meta, err := schema.LoadSessionMeta(stateDir, sessID)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	sess2, err := agent.RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(workDir), meta, agent.RestoreSessionConfig{
		StateDir:          stateDir,
		CodeWorkerCommand: workerCmd,
		ForceRealIO:       true,
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer sess2.Close()

	finalMsg, err := sess2.ProcessInput(context.Background(), "read restored workspace", nil)
	if err != nil {
		t.Fatalf("sess2 ProcessInput: %v", err)
	}
	if !strings.Contains(finalMsg, `"base":40`) || !strings.Contains(finalMsg, `"label":"alpha"`) || !strings.Contains(finalMsg, `"sum":48`) || !strings.Contains(finalMsg, `"bigLen":300002`) || !strings.Contains(finalMsg, `"rejoined":true`) || !strings.Contains(finalMsg, `"keyedOK":true`) || !strings.Contains(finalMsg, `"bytesOK":true`) || !strings.Contains(finalMsg, `"mapped":["ALPHA","BETA","GAMMA"]`) {
		t.Fatalf("restored QuickJS workspace + llm.map output = %q, want base=40, label=alpha, sum=48, bigLen=300002, rejoined=true, keyedOK=true, bytesOK=true, mapped=[ALPHA,BETA,GAMMA]", finalMsg)
	}

	// Verify persisted TurnToolResults carries the 3 llm.map calls and their summed billed usage.
	tf, err := os.Open(filepath.Join(stateDir, "sessions", sessID+".transcript.jsonl"))
	if err != nil {
		t.Fatalf("open transcript: %v", err)
	}
	defer tf.Close()
	foundMappedTurn := false
	if _, err := transcript.Scan(context.Background(), tf, 0, func(_ []byte, entry transcript.Entry) error {
		if entry.Turn.Kind != schema.TurnToolResults {
			return nil
		}
		for _, cc := range entry.Turn.CodeCalls.Slice() {
			if cc.OuterCallID == "rc-2" {
				foundMappedTurn = true
				if len(cc.LLMCalls) != 3 {
					t.Errorf("rc-2 persisted LLMCalls = %d, want 3", len(cc.LLMCalls))
				}
				if entry.Turn.Usage.InputTokens != 90 || entry.Turn.Usage.OutputTokens != 30 || entry.Turn.Usage.TotalTokens != 120 {
					t.Errorf("rc-2 persisted TurnToolResults.Usage = %+v, want in=90 out=30 total=120", entry.Turn.Usage)
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("transcript.Scan: %v", err)
	}
	if !foundMappedTurn {
		t.Fatal("persisted transcript missing rc-2 TurnToolResults entry with llm.map CodeCalls")
	}
}

type codeModeEndToEndProvider struct {
	*scriptedProvider
}

func (p *codeModeEndToEndProvider) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	if req.RequireNoTools && len(req.Messages) > 0 {
		prompt := req.Messages[len(req.Messages)-1].Text()
		if suffix, ok := strings.CutPrefix(prompt, "upper:"); ok {
			return llm.Response{
				Provider: p.name,
				Model:    req.Model,
				Message:  llm.Assistant(strings.ToUpper(suffix)),
				Usage:    llm.Usage{InputTokens: 30, OutputTokens: 10, TotalTokens: 40},
			}, nil
		}
	}
	return p.scriptedProvider.Complete(ctx, req)
}

func TestCodeMode_RealQuickJSWorkerNodeBuiltinsAndConfinement(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("OS code-worker sandbox supported on linux/darwin only")
	}
	t.Parallel()

	exePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	workerCmd := []string{exePath, "_code-worker"}

	t.Run("builtins_and_cold_restore", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		workDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(workDir, "notes"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "notes", "alpha.txt"), []byte("alpha body\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "notes", "beta.txt"), []byte("beta body\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "trunc-utf8.bin"), []byte{0x61, 0xe1, 0x80}, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "bytes.bin"), []byte{0x80, 0x41, 0xe9}, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "b64u.bin"), []byte{0xfb, 0xff}, 0o644); err != nil {
			t.Fatal(err)
		}
		hasRawDir := false
		if runtime.GOOS == "linux" {
			rawDir := filepath.Join(workDir, "rawbytes")
			if err := os.MkdirAll(rawDir, 0o755); err != nil {
				t.Fatal(err)
			}
			rawName := string([]byte{0xff, 0xfe}) + ".bin"
			if err := os.WriteFile(filepath.Join(rawDir, rawName), []byte("raw"), 0o644); err != nil {
				t.Fatal(err)
			}
			hasRawDir = true
		}

		env := execenv.NewLocalExecutionEnvironment(workDir)
		rootLit, err := json.Marshal(env.WorkingDirectory())
		if err != nil {
			t.Fatal(err)
		}
		platLit, err := json.Marshal(runtime.GOOS)
		if err != nil {
			t.Fatal(err)
		}
		rawCheck := `true`
		if hasRawDir {
			rawCheck = `(() => { const b = fs.readdirSync('rawbytes', { encoding: 'buffer' }); return b.length === 1 && Buffer.isBuffer(b[0]) && b[0].length === 6 && b[0][0] === 0xff && b[0][1] === 0xfe; })()`
		}
		cell1Code := `
			const fsi = await import('node:fs');
			const reqFs = require('fs');
			const fsp = await import('fs/promises');
			const pathNs = await import('path');
			const reqPath = require('node:path');
			const bufMod = await import('node:buffer');
			const procNs = await import('process');
			const savedBuf = Buffer.from('hello world');
			const text = fs.readFileSync('notes/alpha.txt', 'utf8');
			const names = fs.readdirSync('notes').sort();
			const st = fs.statSync('notes/alpha.txt');
			const viaPromises = await fs.promises.readFile('notes/alpha.txt', 'utf8');
			fs.writeFileSync('notes/out.txt', 'line1\n');
			fs.appendFileSync('notes/out.txt', 'line2\n');
			fs.mkdirSync('notes/sub/deep', { recursive: true });
			fs.writeFileSync('notes/sub/deep/tmp.txt', 'tmp');
			fs.rmSync('notes/sub/deep/tmp.txt');
			fs.renameSync('notes/out.txt', 'notes/final.txt');
			const finalText = fs.readFileSync('notes/final.txt', 'utf8');
			let wxCode = '';
			try { fs.writeFileSync('notes/alpha.txt', 'clobber', { flag: 'wx' }); } catch (e) { wxCode = e.code; }
			await fs.promises.writeFile('notes/promised.txt', 'ok');
			fs.writeFileSync('notes/del.txt', 'gone');
			fs.unlinkSync('notes/del.txt');
			const [, ordRead1] = await Promise.all([fs.promises.writeFile('notes/w.txt', 'v1'), fs.promises.readFile('notes/w.txt', 'utf8')]);
			const [, ordRead2] = await Promise.all([fs.promises.writeFile('notes/w2.txt', 'v2'), tools.read_file({file_path: 'notes/w2.txt', intent: 'read'})]);
			return {
				fsiOK: fsi === fs && fsi.default === fs && typeof fsi.readFileSync === 'function',
				reqFsSame: reqFs === fs,
				fspOK: fsp === fs.promises && fsp.default === fs.promises && typeof fsp.readFile === 'function',
				textOK: text === 'alpha body\n',
				namesOK: JSON.stringify(names) === JSON.stringify(['alpha.txt', 'beta.txt']),
				statOK: st.isFile() === true && st.isDirectory() === false && st.mtime instanceof Date && st.ctimeMs === undefined && st.atimeMs === undefined,
				promisesOK: viaPromises === 'alpha body\n',
				pathNsOK: pathNs === path && pathNs.default === path && pathNs.join('notes', 'alpha.txt') === 'notes/alpha.txt',
				reqSame: reqPath === path,
				pathOK: path.join('notes', 'alpha.txt') === 'notes/alpha.txt',
				bufOK: bufMod.Buffer === Buffer && Buffer.from('hi').toString('base64') === 'aGk=' && Buffer.from('aGk=', 'base64').toString('utf8') === 'hi',
				utf8OK: Buffer.from([0x61, 0xe1, 0x80]).toString('utf8') === 'a\ufffd',
				cwdOK: process.cwd() === ` + string(rootLit) + ` && procNs.cwd() === ` + string(rootLit) + `,
				platOK: process.platform === ` + string(platLit) + `,
				procOK: Array.isArray(process.argv) && process.argv[0] === 'evener' && process.version === 'v22.0.0',
				rawOK: ` + rawCheck + `,
				utf8ParityOK: fs.readFileSync('trunc-utf8.bin', 'utf8') === 'a\ufffd' && fs.readFileSync('trunc-utf8.bin', 'utf8') === fs.readFileSync('trunc-utf8.bin').toString('utf8'),
				encSyncOK: fs.readFileSync('bytes.bin', 'latin1') === '\u0080A\u00e9' &&
					fs.readFileSync('bytes.bin', 'binary') === '\u0080A\u00e9' &&
					fs.readFileSync('bytes.bin', 'ascii') === '\x00Ai' &&
					fs.readFileSync('bytes.bin', 'hex') === '8041e9' &&
					fs.readFileSync('bytes.bin', 'base64') === 'gEHp' &&
					fs.readFileSync('b64u.bin', 'base64url') === '-_8' &&
					Buffer.isBuffer(fs.readFileSync('bytes.bin')) && fs.readFileSync('bytes.bin').toString('hex') === '8041e9',
				encPromisesOK: (await fs.promises.readFile('bytes.bin', 'latin1')) === '\u0080A\u00e9' &&
					(await fs.promises.readFile('bytes.bin', 'binary')) === '\u0080A\u00e9' &&
					(await fs.promises.readFile('bytes.bin', 'ascii')) === '\x00Ai' &&
					(await fs.promises.readFile('bytes.bin', 'hex')) === '8041e9' &&
					(await fs.promises.readFile('bytes.bin', 'base64')) === 'gEHp' &&
					(await fs.promises.readFile('b64u.bin', 'base64url')) === '-_8' &&
					(await fs.promises.readFile('trunc-utf8.bin', 'utf8')) === 'a\ufffd' &&
					Buffer.isBuffer(await fs.promises.readFile('bytes.bin')),
				writeRenameOK: finalText === 'line1\nline2\n' && !fs.existsSync('notes/out.txt') && !fs.existsSync('notes/del.txt') && wxCode === 'EEXIST',
				promiseOrderOK: ordRead1 === 'v1' && ordRead2.raw === 'v2',
			};
		`
		cell1Args, err := json.Marshal(map[string]string{"code": cell1Code})
		if err != nil {
			t.Fatal(err)
		}
		cell2Args, err := json.Marshal(map[string]string{
			"code": `const restoredFsText = await fsp.readFile('notes/alpha.txt', 'utf8'); return {
				restoredFs: fsi === fs && fsp === fs.promises && typeof fsp.readFile === 'function',
				restoredText: restoredFsText === 'alpha body\n',
				restoredPathNs: pathNs === path && typeof pathNs.join === 'function' && pathNs.default === path && pathNs.join('a', 'b') === 'a/b',
				restoredProcNs: typeof procNs.cwd === 'function' && procNs.cwd() === ` + string(rootLit) + `,
				restoredBufMod: bufMod.Buffer === Buffer,
				restoredBuf: Buffer.isBuffer(savedBuf) && savedBuf.toString('utf8') === 'hello world',
			};`,
		})
		if err != nil {
			t.Fatal(err)
		}

		collectToolResult := func(req llm.Request) llm.Response {
			lastMsg := req.Messages[len(req.Messages)-1]
			var gotText strings.Builder
			for _, p := range lastMsg.Content {
				if p.ToolResult != nil {
					if s, ok := p.ToolResult.Content.(string); ok {
						gotText.WriteString(s)
					}
				}
			}
			return scriptedCommunicate(gotText.String())
		}
		prov := &scriptedProvider{
			name: "openai",
			steps: []func(llm.Request) llm.Response{
				func(req llm.Request) llm.Response {
					return llm.Response{
						Provider: "openai",
						Model:    req.Model,
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{{
								Kind: llm.ContentToolCall,
								ToolCall: &llm.ToolCallData{
									ID: "rc-node-1", Name: "run_code", Type: "function", Arguments: cell1Args,
								},
							}},
						},
						Finish: llm.FinishReason{Reason: llm.FinishReasonToolCalls},
					}
				},
				collectToolResult,
				func(req llm.Request) llm.Response {
					return llm.Response{
						Provider: "openai",
						Model:    req.Model,
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{{
								Kind: llm.ContentToolCall,
								ToolCall: &llm.ToolCallData{
									ID: "rc-node-2", Name: "run_code", Type: "function", Arguments: cell2Args,
								},
							}},
						},
						Finish: llm.FinishReason{Reason: llm.FinishReasonToolCalls},
					}
				},
				collectToolResult,
			},
		}

		client := llm.NewClient()
		client.Register(prov)
		profile := provider.NewOpenAIProfile("gpt-test")

		sess1, err := agent.NewSession(client, profile, env, agent.SessionConfig{
			StateDir:          stateDir,
			CodeMode:          true,
			CodeWorkerCommand: workerCmd,
			ForceRealIO:       true,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		sessID := sess1.ID()
		out1, err := sess1.ProcessInput(context.Background(), "check node builtins", nil)
		if err != nil {
			sess1.Close()
			t.Fatalf("sess1 ProcessInput: %v", err)
		}
		sess1.Close()
		for _, want := range []string{
			`"fsiOK":true`, `"reqFsSame":true`, `"fspOK":true`, `"textOK":true`,
			`"namesOK":true`, `"statOK":true`, `"promisesOK":true`,
			`"pathNsOK":true`, `"reqSame":true`, `"pathOK":true`, `"bufOK":true`,
			`"utf8OK":true`, `"cwdOK":true`, `"platOK":true`, `"procOK":true`,
			`"rawOK":true`, `"utf8ParityOK":true`, `"encSyncOK":true`, `"encPromisesOK":true`,
			`"writeRenameOK":true`,
			`"promiseOrderOK":true`,
		} {
			if !strings.Contains(out1, want) {
				t.Fatalf("cell 1 output = %q, missing %s", out1, want)
			}
		}
		if got, err := os.ReadFile(filepath.Join(workDir, "notes", "final.txt")); err != nil || string(got) != "line1\nline2\n" {
			t.Fatalf("notes/final.txt = %q err=%v, want line1\\nline2\\n", string(got), err)
		}

		meta, err := schema.LoadSessionMeta(stateDir, sessID)
		if err != nil {
			t.Fatalf("LoadSessionMeta: %v", err)
		}
		sess2, err := agent.RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(workDir), meta, agent.RestoreSessionConfig{
			StateDir:          stateDir,
			CodeWorkerCommand: workerCmd,
			ForceRealIO:       true,
		})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		defer sess2.Close()

		out2, err := sess2.ProcessInput(context.Background(), "check restored builtins", nil)
		if err != nil {
			t.Fatalf("sess2 ProcessInput: %v", err)
		}
		for _, want := range []string{`"restoredFs":true`, `"restoredText":true`, `"restoredPathNs":true`, `"restoredProcNs":true`, `"restoredBufMod":true`, `"restoredBuf":true`} {
			if !strings.Contains(out2, want) {
				t.Fatalf("restored worker output = %q, missing %s", out2, want)
			}
		}
	})

	t.Run("confined_eacces", func(t *testing.T) {
		t.Parallel()
		stateRoot := t.TempDir()
		if err := os.WriteFile(filepath.Join(stateRoot, "secret.txt"), []byte("HOST_SIDE_SECRET"), 0o600); err != nil {
			t.Fatal(err)
		}
		confined, err := execenv.NewConfinedFileEnvironment(stateRoot, "ws")
		if err != nil {
			t.Fatalf("NewConfinedFileEnvironment: %v", err)
		}
		t.Cleanup(confined.Cleanup)
		wsRoot := filepath.Join(stateRoot, "ws")
		if err := os.WriteFile(filepath.Join(wsRoot, "inside.txt"), []byte("inside\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../secret.txt", filepath.Join(wsRoot, "link.txt")); err != nil {
			t.Fatal(err)
		}

		cellArgs, err := json.Marshal(map[string]string{
			"code": `
				let symlinkCode = '';
				try { fs.readFileSync('link.txt', 'utf8'); } catch (e) { symlinkCode = e.code; }
				let travCode = '';
				try { fs.statSync('../../secret.txt'); } catch (e) { travCode = e.code; }
				let escCode = '';
				try { fs.readFileSync('/etc/hostname', 'utf8'); } catch (e) { escCode = e.code; }
				let writeLinkCode = '';
				try { fs.writeFileSync('link.txt', 'escape'); } catch (e) { writeLinkCode = e.code; }
				let writeOutCode = '';
				try { fs.writeFileSync('../../secret.txt', 'escape'); } catch (e) { writeOutCode = e.code; }
				let wxCode = '';
				try { fs.writeFileSync('inside.txt', 'clobber', { flag: 'wx' }); } catch (e) { wxCode = e.code; }
				fs.writeFileSync('made.txt', 'made');
				const made = fs.readFileSync('made.txt', 'utf8');
				let inside = '';
				try { inside = fs.readFileSync('inside.txt', 'utf8'); } catch (e) { inside = 'err:' + e.code; }
				return { symlinkCode, travCode, escCode, writeLinkCode, writeOutCode, wxCode, made, inside };
			`,
		})
		if err != nil {
			t.Fatal(err)
		}
		prov := &scriptedProvider{
			name: "openai",
			steps: []func(llm.Request) llm.Response{
				func(req llm.Request) llm.Response {
					return llm.Response{
						Provider: "openai",
						Model:    req.Model,
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{{
								Kind: llm.ContentToolCall,
								ToolCall: &llm.ToolCallData{
									ID: "rc-conf-1", Name: "run_code", Type: "function", Arguments: cellArgs,
								},
							}},
						},
						Finish: llm.FinishReason{Reason: llm.FinishReasonToolCalls},
					}
				},
				func(req llm.Request) llm.Response {
					lastMsg := req.Messages[len(req.Messages)-1]
					var gotText strings.Builder
					for _, p := range lastMsg.Content {
						if p.ToolResult != nil {
							if s, ok := p.ToolResult.Content.(string); ok {
								gotText.WriteString(s)
							}
						}
					}
					return scriptedCommunicate(gotText.String())
				},
			},
		}
		client := llm.NewClient()
		client.Register(prov)
		profile := provider.NewOpenAIProfile("gpt-test")

		sess, err := agent.NewSession(client, profile, confined, agent.SessionConfig{
			StateDir:          t.TempDir(),
			CodeMode:          true,
			CodeWorkerCommand: workerCmd,
			ForceRealIO:       true,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		out, err := sess.ProcessInput(context.Background(), "check confinement", nil)
		if err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		for _, want := range []string{`"symlinkCode":"EACCES"`, `"travCode":"EACCES"`, `"escCode":"EACCES"`, `"writeLinkCode":"EACCES"`, `"writeOutCode":"EACCES"`, `"wxCode":"EEXIST"`, `"made":"made"`, `"inside":"inside\n"`} {
			if !strings.Contains(out, want) {
				t.Fatalf("confined output = %q, missing %s", out, want)
			}
		}
		if s, _ := os.ReadFile(filepath.Join(stateRoot, "secret.txt")); string(s) != "HOST_SIDE_SECRET" {
			t.Fatal("the confined write surface must never touch the host-side secret")
		}
	})

	t.Run("mid_cell_worktree_switch_refreshes_cwd", func(t *testing.T) {
		t.Parallel()
		repoDir := t.TempDir()
		runGit := func(args ...string) {
			t.Helper()
			gitArgs := append([]string{"-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)
			cmd := exec.Command("git", gitArgs...)
			cmd.Dir = repoDir
			cmd.Env = append(os.Environ(),
				"GIT_CONFIG_GLOBAL=/dev/null",
				"GIT_CONFIG_SYSTEM=/dev/null",
				"GIT_AUTHOR_NAME=test",
				"GIT_AUTHOR_EMAIL=test@example.com",
				"GIT_COMMITTER_NAME=test",
				"GIT_COMMITTER_EMAIL=test@example.com",
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		runGit("init", "-b", "main")
		if err := os.WriteFile(filepath.Join(repoDir, "f.txt"), []byte("from-main"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit("add", "f.txt")
		runGit("commit", "-m", "init")

		env := execenv.NewLocalExecutionEnvironment(repoDir)
		cellArgs, err := json.Marshal(map[string]string{
			"code": `
				const before = process.cwd();
				await tools.manage_worktree({ operation: 'create', name: 'wt-cwd', intent: 'Creating isolated worktree' });
				const after = process.cwd();
				await tools.write_file({ file_path: 'f.txt', content: 'from-worktree', intent: 'Writing file in new worktree' });
				const resolved = path.resolve('f.txt');
				const text = fs.readFileSync('f.txt', 'utf8');
				return {
					changed: after !== before,
					resolvedMatches: resolved === path.join(after, 'f.txt'),
					textMatches: text === 'from-worktree',
				};
			`,
		})
		if err != nil {
			t.Fatal(err)
		}
		var cellOut string
		prov := &scriptedProvider{
			name: "openai",
			steps: []func(llm.Request) llm.Response{
				func(req llm.Request) llm.Response {
					return llm.Response{
						Provider: "openai",
						Model:    req.Model,
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{{
								Kind: llm.ContentToolCall,
								ToolCall: &llm.ToolCallData{
									ID: "rc-wt-1", Name: "run_code", Type: "function", Arguments: cellArgs,
								},
							}},
						},
						Finish: llm.FinishReason{Reason: llm.FinishReasonToolCalls},
					}
				},
				func(req llm.Request) llm.Response {
					var gotText strings.Builder
					for i := len(req.Messages) - 1; i >= 0 && gotText.Len() == 0; i-- {
						for _, p := range req.Messages[i].Content {
							if p.ToolResult != nil {
								if s, ok := p.ToolResult.Content.(string); ok {
									gotText.WriteString(s)
								}
							}
						}
					}
					cellOut = gotText.String()
					return scriptedCommunicate(gotText.String())
				},
			},
		}
		client := llm.NewClient()
		client.Register(prov)
		profile := provider.NewOpenAIProfile("gpt-test")

		sess, err := agent.NewSession(client, profile, env, agent.SessionConfig{
			StateDir:          t.TempDir(),
			CodeMode:          true,
			CodeWorkerCommand: workerCmd,
			ForceRealIO:       true,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		_, err = sess.ProcessInput(context.Background(), "switch worktree mid-cell", nil)
		if err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		for _, want := range []string{`"changed":true`, `"resolvedMatches":true`, `"textMatches":true`} {
			if !strings.Contains(cellOut, want) {
				t.Fatalf("mid-cell worktree output = %q, missing %s", cellOut, want)
			}
		}
	})

	t.Run("fs_ordered_behind_write_file", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(workDir, "read-first.txt"), []byte("original-v0"), 0o644); err != nil {
			t.Fatal(err)
		}
		env := &slowWriteExecEnv{
			LocalExecutionEnvironment: execenv.NewLocalExecutionEnvironment(workDir),
			delay:                     50 * time.Millisecond,
		}
		cellArgs, err := json.Marshal(map[string]string{
			"code": `
				const r = fs.promises.readFile('read-first.txt', 'utf8');
				const w = tools.write_file({ file_path: 'read-first.txt', content: 'overwritten-v2', intent: 'Overwriting file' });
				const [readBeforeWrite] = await Promise.all([r, w]);
				const afterOverwrite = await fs.promises.readFile('read-first.txt', 'utf8');
				const [, asyncText] = await Promise.all([
					tools.write_file({ file_path: 'ordered-async.txt', content: 'async-v1', intent: 'Writing async file' }),
					fs.promises.readFile('ordered-async.txt', 'utf8'),
				]);
				const p = tools.write_file({ file_path: 'ordered-sync.txt', content: 'sync-v1', intent: 'Writing sync file' });
				const syncText = fs.readFileSync('ordered-sync.txt', 'utf8');
				await p;
				return { readBeforeWrite, afterOverwrite, asyncText, syncText };
			`,
		})
		if err != nil {
			t.Fatal(err)
		}
		var cellOut string
		prov := &scriptedProvider{
			name: "openai",
			steps: []func(llm.Request) llm.Response{
				func(req llm.Request) llm.Response {
					return llm.Response{
						Provider: "openai",
						Model:    req.Model,
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{{
								Kind: llm.ContentToolCall,
								ToolCall: &llm.ToolCallData{
									ID: "rc-ord-1", Name: "run_code", Type: "function", Arguments: cellArgs,
								},
							}},
						},
						Finish: llm.FinishReason{Reason: llm.FinishReasonToolCalls},
					}
				},
				func(req llm.Request) llm.Response {
					var gotText strings.Builder
					for i := len(req.Messages) - 1; i >= 0 && gotText.Len() == 0; i-- {
						for _, p := range req.Messages[i].Content {
							if p.ToolResult != nil {
								if s, ok := p.ToolResult.Content.(string); ok {
									gotText.WriteString(s)
								}
							}
						}
					}
					cellOut = gotText.String()
					return scriptedCommunicate(gotText.String())
				},
			},
		}
		client := llm.NewClient()
		client.Register(prov)
		profile := provider.NewOpenAIProfile("gpt-test")

		sess, err := agent.NewSession(client, profile, env, agent.SessionConfig{
			StateDir:          t.TempDir(),
			CodeMode:          true,
			CodeWorkerCommand: workerCmd,
			ForceRealIO:       true,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		if _, err := sess.ProcessInput(context.Background(), "order fs behind write_file", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		for _, want := range []string{`"readBeforeWrite":"original-v0"`, `"afterOverwrite":"overwritten-v2"`, `"asyncText":"async-v1"`, `"syncText":"sync-v1"`} {
			if !strings.Contains(cellOut, want) {
				t.Fatalf("ordered fs output = %q, missing %s", cellOut, want)
			}
		}
	})
}

type slowWriteExecEnv struct {
	*execenv.LocalExecutionEnvironment
	delay time.Duration
}

func (e *slowWriteExecEnv) WriteFile(path, content string) (string, error) {
	time.Sleep(e.delay)
	return e.LocalExecutionEnvironment.WriteFile(path, content)
}

func TestCodeMode_RealQuickJSWorkerShellReturnNotDoubleSerialized(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("OS code-worker sandbox supported on linux/darwin only")
	}
	t.Parallel()

	exePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	workerCmd := []string{exePath, "_code-worker"}

	stateDir := t.TempDir()
	workDir := t.TempDir()

	findToolResult := func(msgs []llm.Message, callID string) string {
		for _, msg := range slices.Backward(msgs) {
			for _, p := range msg.Content {
				if p.ToolResult != nil && p.ToolResult.ToolCallID == callID {
					if s, ok := p.ToolResult.Content.(string); ok {
						return s
					}
				}
			}
		}
		return ""
	}
	var cell1Result, cell2Result string
	prov := &scriptedProvider{
		name: "openai",
		steps: []func(llm.Request) llm.Response{
			func(req llm.Request) llm.Response {
				return llm.Response{
					Provider: "openai",
					Model:    req.Model,
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentPart{{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "rc-sh-check",
								Name:      "run_code",
								Type:      "function",
								Arguments: json.RawMessage(`{"code":"const r = await tools.shell({ command: \"awk 'BEGIN { for (i=0;i<100;i++) printf \\\"%0100d\\\\n\\\", i }'\", intent: \"Generating 10 KiB shell output\" }); return { same: r.stdout === r.output, len: r.output.length, enumStdout: Object.keys(r).includes('stdout'), serializedHasStdout: JSON.stringify(r).includes('\"stdout\"') };","intent":"Checking tools.shell stdout alias non-enumerability"}`),
							},
						}},
					},
					Finish: llm.FinishReason{Reason: llm.FinishReasonToolCalls},
				}
			},
			func(req llm.Request) llm.Response {
				cell1Result = findToolResult(req.Messages, "rc-sh-check")
				return llm.Response{
					Provider: "openai",
					Model:    req.Model,
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentPart{{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "rc-sh-ret",
								Name:      "run_code",
								Type:      "function",
								Arguments: json.RawMessage(`{"code":"return await tools.shell({ command: \"awk 'BEGIN { for (i=0;i<100;i++) printf \\\"%0100d\\\\n\\\", i }'\", intent: \"Returning 10 KiB shell result directly\" });","intent":"Returning 10 KiB tools.shell result from run_code"}`),
							},
						}},
					},
					Finish: llm.FinishReason{Reason: llm.FinishReasonToolCalls},
				}
			},
			func(req llm.Request) llm.Response {
				cell2Result = findToolResult(req.Messages, "rc-sh-ret")
				return scriptedCommunicate("done")
			},
		},
	}

	client := llm.NewClient()
	client.Register(prov)
	profile := provider.NewOpenAIProfile("gpt-test")

	sess, err := agent.NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workDir), agent.SessionConfig{
		StateDir:          stateDir,
		CodeMode:          true,
		CodeWorkerCommand: workerCmd,
		ForceRealIO:       true,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if _, err := sess.ProcessInput(context.Background(), "run shell via run_code", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	if !strings.Contains(cell1Result, `"same":true`) || !strings.Contains(cell1Result, `"len":10100`) ||
		!strings.Contains(cell1Result, `"enumStdout":false`) || !strings.Contains(cell1Result, `"serializedHasStdout":false`) {
		t.Fatalf("cell1Result = %q, want same=true len=10100 enumStdout=false serializedHasStdout=false", cell1Result)
	}

	// Cell 2 returns the raw ~10 KiB tools.shell object directly; without
	// double-serializing synthesized stdout, it fits under the 16,000-byte
	// projection budget without truncation.
	if strings.Contains(cell2Result, "artifact:") || len(cell2Result) >= 16000 {
		t.Fatalf("cell2Result exceeded 16 KiB budget or was truncated (len=%d): %s", len(cell2Result), cell2Result[:min(len(cell2Result), 400)])
	}
	if strings.Contains(cell2Result, `"stdout"`) {
		t.Fatalf("cell2Result serialized synthesized stdout key (len=%d)", len(cell2Result))
	}
	var decoded struct {
		Output    string `json:"output"`
		ExitCode  int    `json:"exit_code"`
		JobID     string `json:"job_id"`
		Truncated bool   `json:"truncated"`
	}
	jsonLine, _, _ := strings.Cut(cell2Result, "\n[")
	if err := json.Unmarshal([]byte(jsonLine), &decoded); err != nil {
		t.Fatalf("unmarshal cell2Result JSON: %v\nraw=%q", err, cell2Result[:min(len(cell2Result), 400)])
	}
	if len(decoded.Output) != 10100 || decoded.ExitCode != 0 || decoded.Truncated || decoded.JobID == "" {
		t.Fatalf("decoded cell2Result = len(output)=%d exit_code=%d truncated=%v job_id=%q, want len=10100 exit_code=0 truncated=false non-empty job_id", len(decoded.Output), decoded.ExitCode, decoded.Truncated, decoded.JobID)
	}
}

func TestCodeMode_RealQuickJSWorkerRawShellHeredocRuntimeHint(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("OS code-worker sandbox supported on linux/darwin only")
	}
	t.Parallel()

	exePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	workerCmd := []string{exePath, "_code-worker"}

	stateDir := t.TempDir()
	workDir := t.TempDir()

	var cellErrResult string
	prov := &scriptedProvider{
		name: "openai",
		steps: []func(llm.Request) llm.Response{
			func(req llm.Request) llm.Response {
				args, _ := json.Marshal(map[string]any{
					"code":   "cat <<EOF\nhello\nEOF",
					"intent": "Testing raw shell heredoc runtime error hint",
				})
				return llm.Response{
					Provider: "openai",
					Model:    req.Model,
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentPart{{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "rc-heredoc-rt",
								Name:      "run_code",
								Type:      "function",
								Arguments: args,
							},
						}},
					},
					Finish: llm.FinishReason{Reason: llm.FinishReasonToolCalls},
				}
			},
			func(req llm.Request) llm.Response {
				for _, msg := range slices.Backward(req.Messages) {
					for _, p := range msg.Content {
						if p.ToolResult != nil && p.ToolResult.ToolCallID == "rc-heredoc-rt" {
							cellErrResult, _ = p.ToolResult.Content.(string)
						}
					}
				}
				return scriptedCommunicate("done")
			},
		},
	}

	client := llm.NewClient()
	client.Register(prov)
	sess, err := agent.NewSession(client, provider.NewOpenAIProfile("gpt-test"), execenv.NewLocalExecutionEnvironment(workDir), agent.SessionConfig{
		StateDir:          stateDir,
		CodeMode:          true,
		CodeWorkerCommand: workerCmd,
		ForceRealIO:       true,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if _, err := sess.ProcessInput(context.Background(), "run heredoc", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !strings.Contains(cellErrResult, "ReferenceError") || !strings.Contains(cellErrResult, "tools.shell") {
		t.Fatalf("cellErrResult = %q, want ReferenceError and tools.shell hint", cellErrResult)
	}
}
