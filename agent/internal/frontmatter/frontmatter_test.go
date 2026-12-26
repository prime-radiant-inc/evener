package frontmatter

import (
	"reflect"
	"strings"
	"testing"
)

func TestSplit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, raw, block, body string
		ok                     bool
	}{
		{"complete", "---\na: 1\n---\nbody\n", "a: 1\n", "body\n", true},
		{"no opening", "body\n", "", "body\n", false},
		{"no closing", "---\na: 1\n", "", "---\na: 1\n", false},
		{"empty block", "---\n---\nbody\n", "", "body\n", true},
		{"--- ending a value is not the closing delimiter", "---\ndescription: a---\nb: 1\n---\nbody\n", "description: a---\nb: 1\n", "body\n", true},
		{"--- ending a value with no closing line", "---\ndescription: a---\nbody\n", "", "---\ndescription: a---\nbody\n", false},
		{"--- with no newline at the end is not a closing delimiter", "---\na: 1\n---", "", "---\na: 1\n---", false},
		{"CRLF line endings read as newlines", "---\r\na: 1\r\n---\r\nbody\r\n", "a: 1\n", "body\n", true},
		{"lone carriage returns read as newlines", "---\ra: 1\r---\rbody\r", "a: 1\n", "body\n", true},
		{"an unframed document comes back with newline endings", "body\r\nmore\r", "", "body\nmore\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			block, body, ok := Split(tc.raw)
			if block != tc.block || body != tc.body || ok != tc.ok {
				t.Fatalf("Split=%q,%q,%v want %q,%q,%v", block, body, ok, tc.block, tc.body, tc.ok)
			}
		})
	}
}

// TestParse covers the document shapes Parse accepts and rejects: framed and
// unframed inputs, delimiter placement, empty metadata, YAML document ends,
// duplicate resolved keys, and YAML alias and merge forms.
func TestParse(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		raw      string
		wantMeta map[string]any
		wantBody string
		wantErr  bool
		errHas   string
	}{
		{
			name:     "valid frontmatter",
			raw:      "---\nname: my-skill\ndescription: \"A test skill\"\n---\n# Instructions\nDo things.\n",
			wantMeta: map[string]any{"name": "my-skill", "description": "A test skill"},
			wantBody: "# Instructions\nDo things.\n",
		},
		{
			name:     "no frontmatter",
			raw:      "# Just Markdown\nNo frontmatter here.\n",
			wantBody: "# Just Markdown\nNo frontmatter here.\n",
		},
		{
			name:     "empty frontmatter",
			raw:      "---\n---\nBody here.\n",
			wantMeta: map[string]any{},
			wantBody: "Body here.\n",
		},
		{
			name:     "comment only frontmatter",
			raw:      "---\n# only a comment\n---\nBody.\n",
			wantMeta: map[string]any{},
			wantBody: "Body.\n",
		},
		{
			name:     "blank frontmatter",
			raw:      "---\n\n---\nBody.\n",
			wantMeta: map[string]any{},
			wantBody: "Body.\n",
		},
		{
			name:     "whitespace frontmatter",
			raw:      "---\n \t\n---\nBody.\n",
			wantMeta: map[string]any{},
			wantBody: "Body.\n",
		},
		{
			name:     "comment and blank frontmatter",
			raw:      "---\n\n# comment\n\n---\nBody.\n",
			wantMeta: map[string]any{},
			wantBody: "Body.\n",
		},
		{
			name:    "invalid yaml",
			raw:     "---\n: bad: yaml: [unclosed\n---\nBody.\n",
			wantErr: true,
			errHas:  "frontmatter",
		},
		{
			name:    "trailing control field after document end",
			raw:     "---\nname: probe\ndescription: \"LEGACY: sample\"\n...\nuser-invocable: false\n---\nBody.\n",
			wantErr: true,
			errHas:  "frontmatter",
		},
		{
			name:    "trailing garbage after document end",
			raw:     "---\nname: probe\n...\n[\n---\nBody.\n",
			wantErr: true,
			errHas:  "frontmatter",
		},
		{
			name:    "second document after document end",
			raw:     "---\nname: probe\n...\n--- # another document\nname: other\n---\nBody.\n",
			wantErr: true,
			errHas:  "frontmatter",
		},
		{
			name:     "bare terminal document end",
			raw:      "---\nname: probe\n...\n---\nBody.\n",
			wantMeta: map[string]any{"name": "probe"},
			wantBody: "Body.\n",
		},
		{
			name:     "terminal document end with comment",
			raw:      "---\nname: probe\n... # end\n---\nBody.\n",
			wantMeta: map[string]any{"name": "probe"},
			wantBody: "Body.\n",
		},
		{
			name:     "terminal document end then comment line",
			raw:      "---\nname: probe\n...\n# final comment\n---\nBody.\n",
			wantMeta: map[string]any{"name": "probe"},
			wantBody: "Body.\n",
		},
		{
			name:    "alias duplicate user control",
			raw:     "---\nname: fixture\ndescription: 'LEGACY: fixture'\nmetadata: &key user-invocable\n*key: 'false'\nuser-invocable: true\n---\nBODY\n",
			wantErr: true,
		},
		{
			name:    "alias duplicate model control",
			raw:     "---\nname: fixture\ndescription: 'LEGACY: fixture'\nmetadata: &key disable-model-invocation\n*key: 'true'\ndisable-model-invocation: false\n---\nBODY\n",
			wantErr: true,
		},
		{
			name:    "alias duplicate allowed tools",
			raw:     "---\nname: fixture\ndescription: 'LEGACY: fixture'\nmetadata: &key allowed-tools\n*key: [true]\nallowed-tools: [read_file]\n---\nBODY\n",
			wantErr: true,
		},
		{
			name:    "anchored duplicate key",
			raw:     "---\nname: fixture\ndescription: 'LEGACY: fixture'\n&key user-invocable: 'false'\n*key: true\n---\nBODY\n",
			wantErr: true,
		},
		{
			name:    "encoded duplicate control",
			raw:     "---\nname: fixture\ndescription: 'LEGACY: fixture'\n!!binary dXNlci1pbnZvY2FibGU=: 'false'\nuser-invocable: true\n---\nBODY\n",
			wantErr: true,
		},
		{
			name:    "nested alias duplicate",
			raw:     "---\nname: fixture\ndescription: 'LEGACY: fixture'\nmetadata:\n  key: &key nested\n  *key: one\n  nested: two\n---\nBODY\n",
			wantErr: true,
		},
		{
			// The alias resolves to the integer 1, which decodes into the root
			// map[string]any as the string "1"; the quoted key is already that
			// string. Comparing decoded scalar values keeps them distinct.
			name:    "root alias key beside its string spelling",
			raw:     "---\nname: fixture\ndescription: 'LEGACY: fixture'\nmetadata: &key 1\n*key: a\n\"1\": b\n---\nBODY\n",
			wantErr: true,
		},
		{
			name:     "alias key resolves once",
			raw:      "---\nname: fixture\ndescription: 'LEGACY: fixture'\nmetadata: {user-key: &user user-invocable}\n*user: false\n---\nBODY\n",
			wantMeta: map[string]any{"name": "fixture", "description": "LEGACY: fixture", "metadata": map[string]any{"user-key": "user-invocable"}, "user-invocable": false},
			wantBody: "BODY\n",
		},
		{
			name:     "merge key folds base mapping",
			raw:      "---\nbase: &base\n  a: 1\nmerged:\n  <<: *base\n  a: 2\n---\nBODY\n",
			wantMeta: map[string]any{"base": map[string]any{"a": 1}, "merged": map[string]any{"a": 2}},
			wantBody: "BODY\n",
		},
		{
			name:     "no closing delimiter",
			raw:      "---\nname: test\nThis never closes.\n",
			wantBody: "---\nname: test\nThis never closes.\n",
		},
		{
			name:     "complex metadata",
			raw:      "---\nname: complex\ntags:\n  - go\n  - yaml\nnested:\n  key: value\n---\nBody.\n",
			wantMeta: map[string]any{"name": "complex", "tags": []any{"go", "yaml"}, "nested": map[string]any{"key": "value"}},
			wantBody: "Body.\n",
		},
		{
			name:     "body preserved",
			raw:      "---\nname: test\n---\n\n  indented\n\ntrailing\n\n",
			wantMeta: map[string]any{"name": "test"},
			wantBody: "\n  indented\n\ntrailing\n\n",
		},
		{
			name:     "value ending in dashes does not close block",
			raw:      "---\nname: t\nnote: see---\n---\nBody.\n",
			wantMeta: map[string]any{"name": "t", "note": "see---"},
			wantBody: "Body.\n",
		},
		{
			name:     "indented delimiter in block scalar does not close",
			raw:      "---\ndescription: |\n  line\n  ---\n  more\nname: t\n---\nBody.\n",
			wantMeta: map[string]any{"description": "line\n---\nmore\n", "name": "t"},
			wantBody: "Body.\n",
		},
		{
			name: "empty input",
		},
		{
			name:     "only delimiters",
			raw:      "---\n---\n",
			wantMeta: map[string]any{},
		},
		{
			name:     "delimiter in body",
			raw:      "---\nname: t\n---\nbody\n---\nnot-fm\n",
			wantMeta: map[string]any{"name": "t"},
			wantBody: "body\n---\nnot-fm\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			doc, err := Parse(tt.raw)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Parse accepted invalid input: %#v", doc.Meta)
				}
				if !reflect.DeepEqual(doc, Document{}) {
					t.Errorf("Parse error returned non-zero Document: %#v", doc)
				}
				if tt.errHas != "" && !strings.Contains(err.Error(), tt.errHas) {
					t.Errorf("error should mention %q, got %q", tt.errHas, err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(doc.Meta, tt.wantMeta) {
				t.Errorf("Meta = %#v, want %#v", doc.Meta, tt.wantMeta)
			}
			if doc.Body != tt.wantBody {
				t.Errorf("Body = %q, want %q", doc.Body, tt.wantBody)
			}
		})
	}
}
