package fuzzharvest

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

func TestIdleTranscriptHarvest(t *testing.T) {
	t.Parallel()
	root, out := t.TempDir(), t.TempDir()
	call := &llm.ToolCallData{ID: "call", Name: "read_file", Arguments: json.RawMessage(`{"path":"file"}`)}
	msg := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: call}}}
	transcripttest.SeedIdle(t, filepath.Join(root, "evener", "projects", "abcdef0123456789"), "01SID", schema.NewTurn(schema.TurnAssistant, msg))
	var stderr bytes.Buffer
	if code := run([]string{"--state-dir", root, "--out-root", out, "--no-gitleaks"}, &bytes.Buffer{}, &stderr); code != 0 {
		t.Fatalf("harvest: %d, %s", code, stderr.String())
	}
	assertNonEmptyCorpusDir(t, filepath.Join(out, dirToolArgsValidate))
}

func TestIdleTranscriptHarvestDamage(t *testing.T) {
	t.Parallel()
	path, _ := transcripttest.SeedIdle(t, t.TempDir(), "harvest")
	if err := os.Truncate(path, 16); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	r := newRunner(t.TempDir(), NewEmitter(false, defaultMaxSeedBytes), &log)
	harvestToolArgs(r, &Sanitizer{}, []string{path}, []string{"known"})
	if st := r.stat("toolargs"); st.skipped != 1 || st.seeds != 0 || log.Len() == 0 {
		t.Fatalf("damage: %d skipped, %d seeds, %d diagnostic bytes", st.skipped, st.seeds, log.Len())
	}
}
