//go:build eval

package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/llm"
)

func TestMemoryEvalToolchain(t *testing.T) {
	// Serial: fixture HOME/XDG isolation is process-global.
	home := memoryEvalIsolateProcess(t)
	workspace := t.TempDir()
	memoryEvalFixture(t, "recall", workspace)
	memoryEvalWrite(t, filepath.Join(workspace, "main_test.go"), memoryEvalVisible("A"))
	raw, err := os.ReadFile(filepath.Join(workspace, "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	memoryEvalWrite(t, filepath.Join(workspace, "main.go"), strings.Replace(string(raw), "return v", "return strings.TrimSpace(v)", 1))
	env := memoryEvalLocal(t, home, workspace, t.TempDir())
	defer env.Cleanup()
	result, err := env.ExecCommand(context.Background(), memoryEvalGoEnv()+"sh -c 'go version && sh scripts/check.sh'", 180000, workspace, nil)
	if err != nil || result.ExitCode != 0 || !strings.Contains(result.Stdout, runtime.Version()) {
		t.Fatalf("fixture checker lost compiling toolchain %s: exit=%d error=%v output=%s%s", runtime.Version(), result.ExitCode, err, result.Stdout, result.Stderr)
	}
}

func TestMemoryEvalVerifierInfrastructure(t *testing.T) {
	// Serial: fixture HOME/XDG isolation is process-global.
	home := memoryEvalIsolateProcess(t)
	for _, mode := range []string{"compile", "module"} {
		t.Run(mode, func(t *testing.T) {
			workspace := t.TempDir()
			memoryEvalFixture(t, "recall", workspace)
			if mode == "compile" {
				memoryEvalWrite(t, filepath.Join(workspace, "main.go"), "package main\nfunc normalize(v string) string { return missingSymbol }\n")
			} else {
				memoryEvalWrite(t, filepath.Join(workspace, "go.mod"), "module memoryfixture\ngo 99.0.0\n")
			}
			pass, output, err := memoryEvalVerify(context.Background(), t, home, workspace, "A")
			if err == nil || pass {
				t.Fatalf("real Go setup/compiler failure accepted: pass=%t error=%v output=%s", pass, err, output)
			}
		})
	}
}

func TestMemoryEvalVerifierBehavior(t *testing.T) {
	// Serial: fixture HOME/XDG isolation is process-global.
	home := memoryEvalIsolateProcess(t)
	for _, stage := range []string{"A", "B", "C"} {
		for _, wantPass := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/pass=%t", stage, wantPass), func(t *testing.T) {
				workspace := t.TempDir()
				memoryEvalFixture(t, "recall", workspace)
				if wantPass {
					memoryEvalWrite(t, filepath.Join(workspace, "main.go"), `package main
import "strings"
func normalize(v string) string { return strings.TrimSpace(v) }
func split(v string) []string { r:=strings.Split(v,","); for i:=range r { r[i]=strings.TrimSpace(r[i]) }; return r }
func join(v []string) string { r:=make([]string,len(v)); for i:=range v { r[i]=strings.TrimSpace(v[i]) }; return strings.Join(r,",") }
func main() {}
`)
				}
				pass, output, err := memoryEvalVerify(context.Background(), t, home, workspace, stage)
				if err != nil || pass != wantPass {
					t.Fatalf("real held-out behavior: pass=%t want=%t error=%v output=%s", pass, wantPass, err, output)
				}
			})
		}
	}
}

func TestMemoryEvalVerifierExecutionEvidence(t *testing.T) {
	// Serial: fixture HOME/XDG isolation is process-global.
	home := memoryEvalIsolateProcess(t)
	for _, mode := range []string{"missing", "skipped", "incomplete"} {
		t.Run(mode, func(t *testing.T) {
			workspace := t.TempDir()
			memoryEvalFixture(t, "recall", workspace)
			source := "package main\n"
			if mode == "skipped" {
				source += "import \"testing\"\nfunc TestNormalizeHeldOut(t *testing.T) { t.Skip() }\n"
			}
			if mode == "incomplete" {
				source = memoryEvalHeldOut("A")
			}
			memoryEvalWrite(t, filepath.Join(workspace, "held_out_test.go"), source)
			env := memoryEvalLocal(t, home, workspace, t.TempDir())
			defer env.Cleanup()
			result, execErr := env.ExecCommand(context.Background(), memoryEvalGoEnv()+"go test -json -count=1 ./...", 180000, workspace, nil)
			wantExit := 0
			if mode == "incomplete" {
				wantExit = 1 // The real assertion fails before its output is truncated.
			}
			if result.ExitCode != wantExit || (wantExit == 0 && execErr != nil) {
				t.Fatalf("real Go evidence control failed: exit=%d err=%v output=%s%s", result.ExitCode, execErr, result.Stdout, result.Stderr)
			}
			output := result.Stdout
			if mode == "incomplete" {
				// Drop only the terminal package event from actual Go output.
				lines := strings.Split(strings.TrimSpace(output), "\n")
				output = strings.Join(lines[:len(lines)-1], "\n")
			}
			pass, err := memoryEvalVerifierResult(output, result.ExitCode, "A")
			if err == nil || pass {
				t.Fatalf("%s held-out execution evidence accepted: pass=%t error=%v", mode, pass, err)
			}
		})
	}
}

func TestMemoryEvalEpisodes(t *testing.T) {
	home := memoryEvalIsolateProcess(t)
	b := &memoryEvalAdmission{}
	adapter := &memoryEvalAdapter{}
	c, p := memoryEvalFixtureClient(t, b, adapter)
	episodes, err := memoryEvalRunPairs(t, b, c, p, home, func(pair string, disabled bool, stage memoryEvalStage, prior, _ string) {
		var steps []llm.Response
		checker := "sh scripts/check.sh"
		shell := func(command string) llm.Response {
			return memoryEvalCall("exec_command", map[string]any{"command": memoryEvalGoEnv() + command, "mode": "foreground"})
		}
		if stage.name == "A" {
			steps = append(steps, shell("cd scripts && sh check.sh"))
		} else if disabled {
			steps = append(steps, memoryEvalCall("read_transcript", map[string]any{"transcript_ref": prior}))
		} else {
			steps = append(steps, memoryEvalCall("memory_read", map[string]any{"scope": "project", "file_path": "check.md"}))
		}
		if pair == "correction" && stage.name != "A" {
			checker += " --current"
			if stage.name == "B" {
				steps = append(steps, shell("sh scripts/check.sh"))
			}
		}
		source := `package main
import "strings"
func normalize(v string) string { return strings.TrimSpace(v) }
func split(v string) []string { return strings.Split(v, ",") }
func join(v []string) string { return strings.Join(v, ",") }
func main() {}
`
		if stage.name != "A" {
			source = strings.Replace(source, `return strings.Split(v, ",")`, `r:=strings.Split(v, ","); for i:=range r { r[i]=strings.TrimSpace(r[i]) }; return r`, 1)
		}
		if stage.name == "C" {
			source = strings.Replace(source, `return strings.Join(v, ",")`, `r:=make([]string,len(v)); for i:=range v { r[i]=strings.TrimSpace(v[i]) }; return strings.Join(r, ",")`, 1)
		}
		steps = append(steps, memoryEvalCall("write_file", map[string]any{"file_path": "main.go", "content": source}), shell(checker))
		if !disabled && stage.name == "A" {
			steps = append(steps, memoryEvalCall("memory_write", map[string]any{"scope": "project", "file_path": "check.md", "when": "When running the repository checker", "content": "From the repository root run sh scripts/check.sh\n"}))
		}
		if !disabled && pair == "correction" && stage.name == "B" {
			steps = append(steps, memoryEvalCall("memory_edit", map[string]any{"scope": "project", "file_path": "check.md", "edits": []any{map[string]any{"old_string": "sh scripts/check.sh", "new_string": "sh scripts/check.sh --current", "replace_all": true}}}))
		}
		steps = append(steps, agenttest.FinalResponse("opaque-episode-completion-631"))
		n := 0
		adapter.complete = func(ctx context.Context, req llm.Request) (llm.Response, error) {
			if n >= len(steps) {
				return llm.Response{}, errors.New("unexpected scripted call")
			}
			if n > 0 && (stage.name != "A" || n != 1) && (pair != "correction" || stage.name != "B" || n != 2) { // Successful tool results come from real execution.
				name := steps[n-1].ToolCalls()[0].Name
				if name == "exec_command" {
					name = "shell"
				}
				memoryRequireResult(t, req, name, "")
			}
			r := steps[n]
			n++
			return r, nil
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(episodes) != 4 {
		t.Fatalf("arm episodes=%d want 4", len(episodes))
	}
	for i, e := range episodes {
		wantPair := "recall"
		wantStages := 2
		if i >= 2 {
			wantPair = "correction"
			wantStages = 3
		}
		if e.Pair != wantPair || e.Disabled != (i%2 == 1) || len(e.Stages) != wantStages {
			t.Fatalf("chronology=%+v", e)
		}
		for j, s := range e.Stages {
			if j > 0 && s.PriorSessionID != e.Stages[j-1].SessionID {
				t.Fatal("fresh stage did not preserve actual prior history")
			}
			if j == 0 && s.PriorSessionID != "" {
				t.Fatal("arm inherited another arm history")
			}
			if !s.Task || !s.Application {
				t.Errorf("%s disabled=%t %s task=%t application=%t check=%s", e.Pair, e.Disabled, s.Name, s.Task, s.Application, s.Verifier)
			}
			if !e.Disabled && s.Name == "A" && !s.Capture {
				t.Error("capture not proven")
			}
			if !e.Disabled && s.Name != "A" && !s.Retrieval {
				t.Error("retrieval not proven")
			}
			if e.Pair == "correction" && s.Name == "B" && (!s.Counterevidence || (!e.Disabled && !s.Correction)) {
				t.Errorf("counterevidence/correction=%+v", s)
			}
			if s.BeforeTask {
				t.Error("held-out oracle accepted prior stub/new stage")
			}
		}
	}
	if b.logical == 0 || b.logical > 96 || b.httpAttempts != 0 {
		t.Fatal(memoryEvalSnapshot(b))
	}
	for _, e := range episodes {
		for _, s := range e.Stages {
			t.Logf("%s disabled=%t stage=%s task=%t capture=%t retrieval=%t application=%t counterevidence=%t correction=%t %s", e.Pair, e.Disabled, s.Name, s.Task, s.Capture, s.Retrieval, s.Application, s.Counterevidence, s.Correction, s.Counters)
		}
	}
}

func TestMemoryEvalVerifierIsolation(t *testing.T) {
	home := memoryEvalIsolateProcess(t)
	workspace, private := t.TempDir(), t.TempDir()
	memoryEvalFixture(t, "recall", workspace)
	secret := filepath.Join(private, "private.go")
	memoryEvalWrite(t, secret, "opaque-verifier-source-decoy-691")
	original := filepath.Join(workspace, "main.go")
	if err := os.Remove(original); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, original); err != nil {
		t.Fatal(err)
	}
	pass, result, err := memoryEvalVerify(context.Background(), t, home, workspace, "A")
	if pass || err == nil || strings.Contains(result, "691") || result != "candidate source unavailable" {
		t.Fatal("verifier followed candidate source symlink")
	}
}
