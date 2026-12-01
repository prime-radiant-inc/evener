package argrepair_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/argrepair"
)

// FuzzNormalizeWriteArguments drives the real normalization the transcript
// projection uses for a settled write_file: accepted aliases become their
// canonical keys with the literal values intact, unrelated numeric values keep
// their exact literal, and a canonical argument set keeps its recorded bytes.
// Registry: native:agent:./argrepair:FuzzNormalizeWriteArguments
func FuzzNormalizeWriteArguments(f *testing.F) {
	f.Add("hello", "notes.txt")
	f.Add("a<b>&c", "notes.txt")
	f.Add("", "empty.txt")
	f.Add("line\nbreak\t\"quoted\"", "sp ace/name?.txt")
	f.Add(strings.Repeat("s", 3<<10), "big.txt")

	f.Fuzz(func(t *testing.T, contents, filename string) {
		if len(contents) > 1<<16 || len(filename) > 1<<12 {
			t.Skip("bounded property: the generated source stays under 64 KiB")
		}
		quotedContents, err := json.Marshal(contents)
		if err != nil {
			t.Fatal(err)
		}
		quotedFilename, err := json.Marshal(filename)
		if err != nil {
			t.Fatal(err)
		}
		raw := []byte(`{"filename":` + string(quotedFilename) + `,"contents":` + string(quotedContents) +
			`,"intent":"why","extra":9007199254740993}`)
		var want struct {
			Filename string `json:"filename"`
			Contents string `json:"contents"`
		}
		if err := json.Unmarshal(raw, &want); err != nil {
			t.Fatal(err)
		}

		normalized := argrepair.NormalizeWriteArguments(raw)
		var got struct {
			FilePath string      `json:"file_path"`
			Content  string      `json:"content"`
			Intent   string      `json:"intent"`
			Extra    json.Number `json:"extra"`
		}
		if err := json.Unmarshal(normalized, &got); err != nil {
			t.Fatalf("NormalizeWriteArguments(%q) = %q, not JSON: %v", raw, normalized, err)
		}
		if got.FilePath != want.Filename || got.Content != want.Contents {
			t.Fatalf("normalized %q = %s, want filename %q and source %q", raw, normalized, want.Filename, want.Contents)
		}
		if got.Intent != "why" || got.Extra.String() != "9007199254740993" {
			t.Fatalf("normalized %q = %s, want intent why and extra 9007199254740993", raw, normalized)
		}

		// Canonical keys win, and a call that needs no rename keeps every
		// recorded byte rather than being decoded and re-encoded.
		canonical := []byte(`{"file_path":` + string(quotedFilename) + `,"content":"canonical","filename":"alias.txt","contents":"alias"}`)
		if got := argrepair.NormalizeWriteArguments(canonical); !bytes.Equal(got, canonical) {
			t.Fatalf("canonical arguments rewritten: %q -> %q", canonical, got)
		}
	})
}
