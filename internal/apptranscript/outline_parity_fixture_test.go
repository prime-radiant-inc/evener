package apptranscript

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
)

// outlineParityFixturePath is the cross-language contract shared with
// appwire-client/typescript/outlineParity.test.ts: the TypeScript client
// decodes the same Go-produced outline rows and must shape them the same way.
const outlineParityFixturePath = "../../testdata/outlineparity/parity.json"

var updateOutlineParity = flag.Bool("update-outline-parity", false, "rewrite the outline parity fixture")

type outlineParityCase struct {
	Name     string             `json:"name"`
	Full     appwire.ThreadItem `json:"full"`
	Outlined appwire.ThreadItem `json:"outlined"`
}

type outlineParityFixture struct {
	Cases []outlineParityCase `json:"cases"`
}

func outlineParityItem(item appwire.ThreadItem) appwire.ThreadItem {
	return StripToOutline(item)
}

func outlineParityCases() []outlineParityCase {
	longText := "Opening paragraph.\n" + strings.Repeat("Message body line. ", 1200)
	longContent := strings.Repeat("content-", 450)
	longRaw := `{"memoryContext":{"scope":"project","state":"current","truncated":false,"content":"` +
		strings.Repeat("remember-", 400) + `"}}`
	longWatchRaw := `{"watches":[{"watch_id":"watch_1","watching":true,"source":"self","condition":"output_match: done","deliveries":2,"note":"wait"}],` +
		`"recent_watches":[{"watch_id":"watch_2","watching":false,"end_reason":"fired","condition":"after_seconds: 60","deliveries":1}],` +
		`"blob":"` + strings.Repeat("x", 3000) + `"}`
	// More than outlineCommandRawLimit: the strip clears raw, leaving only the
	// outline summary for the row's counts and latest phase.
	longCodeRaw := `{"code_call":{` +
		`"status":"completed",` +
		`"phases":[{"phase":"load","timestamp_ms":1},{"phase":"verify","timestamp_ms":2}],` +
		`"tool_calls":[{"tool":"read_file","ok":true},{"tool":"shell","ok":false},{"tool":"grep","ok":true}],` +
		`"llm_calls":[{"actual_route":"openai/gpt-mini","status":"ok"},{"intent":"Checking","status":"error"}],` +
		`"agent_calls":[{"delegate_id":"dlg_1","status":"completed"}],` +
		`"omitted_calls":2},` +
		`"padding":"` + strings.Repeat("p", 3000) + `"}`
	var readOutput strings.Builder
	for line := 1; line <= 40; line++ {
		readOutput.WriteString("     line ")
		readOutput.WriteString(strings.Repeat("x", 20))
		readOutput.WriteString("\n")
	}
	editPatch := "*** Begin Patch\n*** Update File: agent/tree.go\n@@\n-old line\n+new line\n" +
		strings.Repeat("+added line\n", 300) + "*** End Patch"
	editArguments, err := json.Marshal(map[string]string{"patch": editPatch})
	if err != nil {
		panic(err)
	}

	items := []struct {
		name string
		item appwire.ThreadItem
	}{
		{
			name: "write_file stripped arguments keep the summary target",
			item: appwire.ThreadItem{
				ID:            "item_write",
				TurnID:        "turn_1",
				Type:          "commandExecution",
				ToolName:      "write_file",
				ArgumentsJSON: `{"file_path":"docs/guide.md","content":"` + longContent + `"}`,
				Output:        "Wrote docs/guide.md",
				Status:        "completed",
				Position:      &appwire.ThreadItemPosition{Entry: 1, Item: 0},
				Version:       2,
			},
		},
		{
			name: "read_file stripped arguments keep the summary target",
			item: appwire.ThreadItem{
				ID:            "item_read",
				TurnID:        "turn_1",
				Type:          "commandExecution",
				ToolName:      "read_file",
				ArgumentsJSON: `{"file_path":"agent/tree.go","padding":"` + strings.Repeat("p", 3000) + `"}`,
				Output:        readOutput.String(),
				Status:        "completed",
				Position:      &appwire.ThreadItemPosition{Entry: 2, Item: 0},
				Version:       3,
			},
		},
		{
			name: "edit_file patch form keeps the patched file",
			item: appwire.ThreadItem{
				ID:            "item_edit",
				TurnID:        "turn_1",
				Type:          "commandExecution",
				ToolName:      "edit_file",
				ArgumentsJSON: string(editArguments),
				Output:        "Edited agent/tree.go",
				Status:        "completed",
				Position:      &appwire.ThreadItemPosition{Entry: 3, Item: 0},
				Version:       4,
			},
		},
		{
			name: "small write_file keeps its arguments and gains the summary target",
			item: appwire.ThreadItem{
				ID:            "item_small_write",
				TurnID:        "turn_1",
				Type:          "commandExecution",
				ToolName:      "write_file",
				ArgumentsJSON: `{"file_path":"docs/notes.md","content":"hello"}`,
				Output:        "Wrote docs/notes.md",
				Status:        "completed",
				Position:      &appwire.ThreadItemPosition{Entry: 4, Item: 0},
				Version:       2,
			},
		},
		{
			name: "write_file truncated arguments name no file",
			item: appwire.ThreadItem{
				ID:            "item_truncated_write",
				TurnID:        "turn_1",
				Type:          "commandExecution",
				ToolName:      "write_file",
				ArgumentsJSON: `{"file_path":"agent/tr`,
				Output:        "unexpected end of JSON input",
				Status:        appwire.TurnStatusFailed,
				Position:      &appwire.ThreadItemPosition{Entry: 9, Item: 0},
				Version:       2,
			},
		},
		{
			name: "write_file stripped truncated arguments name no file",
			item: appwire.ThreadItem{
				ID:            "item_stripped_truncated_write",
				TurnID:        "turn_1",
				Type:          "commandExecution",
				ToolName:      "write_file",
				ArgumentsJSON: `{"contents":"` + strings.Repeat("c", 3<<10),
				Output:        "unexpected end of JSON input",
				Status:        appwire.TurnStatusFailed,
				Position:      &appwire.ThreadItemPosition{Entry: 10, Item: 0},
				Version:       2,
			},
		},
		{
			name: "write_file named write_file keeps its path",
			item: appwire.ThreadItem{
				ID:            "item_named_write",
				TurnID:        "turn_1",
				Type:          "commandExecution",
				ToolName:      "write_file",
				ArgumentsJSON: `{"file_path":"write_file","content":"hello"}`,
				Output:        "Wrote write_file",
				Status:        "completed",
				Position:      &appwire.ThreadItemPosition{Entry: 11, Item: 0},
				Version:       2,
			},
		},
		{
			name: "write_file stripped named write_file keeps its path",
			item: appwire.ThreadItem{
				ID:            "item_stripped_named_write",
				TurnID:        "turn_1",
				Type:          "commandExecution",
				ToolName:      "write_file",
				ArgumentsJSON: `{"file_path":"write_file","content":"` + longContent + `"}`,
				Output:        "Wrote write_file",
				Status:        "completed",
				Position:      &appwire.ThreadItemPosition{Entry: 12, Item: 0},
				Version:       2,
			},
		},
		{
			name: "systemMessage memory-context keeps its classifier raw",
			item: appwire.ThreadItem{
				ID:        "item_memory",
				TurnID:    "turn_1",
				Type:      "systemMessage",
				EventKind: appwire.ThreadItemEventKindMemoryContext,
				Raw:       json.RawMessage(longRaw),
				Status:    "completed",
				Position:  &appwire.ThreadItemPosition{Entry: 5, Item: 0},
				Version:   2,
			},
		},
		{
			name: "job_watch keeps its watch records after the raw clears",
			item: appwire.ThreadItem{
				ID:            "item_watch",
				TurnID:        "turn_1",
				Type:          "commandExecution",
				ToolName:      "job_watch",
				ArgumentsJSON: `{"action":"list"}`,
				Raw:           json.RawMessage(longWatchRaw),
				Status:        "completed",
				Position:      &appwire.ThreadItemPosition{Entry: 6, Item: 0},
				Version:       2,
			},
		},
		{
			name: "run_code phase and counts survive the strip",
			item: appwire.ThreadItem{
				ID:            "item_run_code",
				TurnID:        "turn_1",
				Type:          "commandExecution",
				ToolName:      "run_code",
				ArgumentsJSON: `{"code":"return 1"}`,
				Output:        "42",
				Raw:           json.RawMessage(longCodeRaw),
				Status:        "completed",
				Position:      &appwire.ThreadItemPosition{Entry: 13, Item: 0},
				Version:       2,
			},
		},
		{
			name: "shell oversized output keeps its background receipt",
			item: appwire.ThreadItem{
				ID:            "item_shell_background",
				TurnID:        "turn_1",
				Type:          "commandExecution",
				ToolName:      "shell",
				ArgumentsJSON: `{"command":"sleep 100"}`,
				Output: strings.Repeat("working\n", 100) +
					"[running in background as job_03596RDbbLd3edN0mLdwAG_MVM479l0rYd5]\n13132 bytes",
				Status:   "completed",
				Position: &appwire.ThreadItemPosition{Entry: 14, Item: 0},
				Version:  2,
			},
		},
		{
			name: "agentMessage keeps its first substantive line",
			item: appwire.ThreadItem{
				ID:       "item_message",
				TurnID:   "turn_1",
				Type:     "agentMessage",
				Text:     longText,
				Status:   "completed",
				Position: &appwire.ThreadItemPosition{Entry: 7, Item: 0},
				Version:  2,
			},
		},
		{
			name: "ephemeral flush row stays a row",
			item: appwire.ThreadItem{
				ID:             "item_flush",
				TurnID:         "turn_1",
				Type:           "commandExecution",
				ToolName:       "communicate",
				ArgumentsJSON:  `{"message":"status"}`,
				Status:         "inProgress",
				EphemeralFlush: true,
				Position:       &appwire.ThreadItemPosition{Entry: 8, Item: 0},
				Version:        2,
			},
		},
	}
	cases := make([]outlineParityCase, 0, len(items))
	for _, item := range items {
		cases = append(cases, outlineParityCase{
			Name:     item.name,
			Full:     item.item,
			Outlined: outlineParityItem(item.item),
		})
	}
	return cases
}

func encodeOutlineParityFixture(t *testing.T, fixture outlineParityFixture) []byte {
	t.Helper()
	encoded, err := json.MarshalIndent(fixture, "", "  ")
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	return append(encoded, '\n')
}

func TestOutlineParityFixture(t *testing.T) {
	fixture := outlineParityFixture{Cases: outlineParityCases()}
	encoded := encodeOutlineParityFixture(t, fixture)
	if *updateOutlineParity {
		if err := os.MkdirAll(filepath.Dir(outlineParityFixturePath), 0o755); err != nil {
			t.Fatalf("create fixture dir: %v", err)
		}
		if err := os.WriteFile(outlineParityFixturePath, encoded, 0o644); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		return
	}
	recorded, err := os.ReadFile(outlineParityFixturePath)
	if err != nil {
		t.Fatalf("read fixture (run go test ./internal/apptranscript -run TestOutlineParityFixture -update-outline-parity): %v", err)
	}
	// Compare as decoded JSON, not bytes: MarshalIndent re-indents the raw
	// payloads inside json.RawMessage, so a byte-level comparison of a
	// re-encoded fixture would never converge.
	var want, got any
	if err := json.Unmarshal(recorded, &want); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatalf("decode generated fixture: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("outline fixture is stale: regenerate with go test ./internal/apptranscript -run TestOutlineParityFixture -update-outline-parity")
	}
}
