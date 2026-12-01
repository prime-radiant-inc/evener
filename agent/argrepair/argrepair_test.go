package argrepair_test

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/argrepair"
)

func TestRepairJSON_HealsMissingOuterBrace(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"key": "value"`)
	repaired := argrepair.RepairJSON(raw)
	if string(repaired) != `{"key": "value"}` {
		t.Fatalf("RepairJSON(%s) = %s, want healed json", raw, repaired)
	}
}

func TestNormalizeWriteArguments(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{"contents and filename", `{"filename":"notes.txt","contents":"hello"}`, `{"content":"hello","file_path":"notes.txt"}`},
		{"contents and filepath", `{"filepath":"notes.txt","contents":"hello"}`, `{"content":"hello","file_path":"notes.txt"}`},
		{"contents and path", `{"path":"notes.txt","contents":"hello"}`, `{"content":"hello","file_path":"notes.txt"}`},
		{"empty content", `{"filename":"notes.txt","contents":""}`, `{"content":"","file_path":"notes.txt"}`},
		{"canonical wins over alias", `{"file_path":"notes.txt","content":"canonical","contents":"alias"}`, `{"file_path":"notes.txt","content":"canonical","contents":"alias"}`},
		{"no aliases", `{"file_path":"notes.txt","content":"hello"}`, `{"file_path":"notes.txt","content":"hello"}`},
		{"malformed heals and renames", `{"filename":"notes.txt"`, `{"file_path":"notes.txt"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(argrepair.NormalizeWriteArguments([]byte(tc.raw))); got != tc.want {
				t.Fatalf("NormalizeWriteArguments(%s) = %s, want %s", tc.raw, got, tc.want)
			}
		})
	}
}

func TestNormalizeWriteArguments_KeepsUnrelatedFields(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"filename":"notes.txt","contents":"a<b>&c","intent":"why","extra":9007199254740993}`)
	var got struct {
		Path    string      `json:"file_path"`
		Content string      `json:"content"`
		Intent  string      `json:"intent"`
		Extra   json.Number `json:"extra"`
	}
	if err := json.Unmarshal(argrepair.NormalizeWriteArguments(raw), &got); err != nil {
		t.Fatal(err)
	}
	if got.Path != "notes.txt" || got.Content != "a<b>&c" || got.Intent != "why" || got.Extra.String() != "9007199254740993" {
		t.Fatalf("normalized write = %+v", got)
	}
}
