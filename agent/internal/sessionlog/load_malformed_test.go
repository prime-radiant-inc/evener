package sessionlog

import (
	"testing"

	"github.com/spf13/afero"
)

func TestSessionLog_LoadSkipsMalformedLines(t *testing.T) {
	cases := []struct {
		name     string
		content  string
		validLen int
	}{
		{
			name: "malformed line between valid entries",
			content: `{"turn":1,"action":"shell","summary":"a","outcome":"success"}
this is not json
{"turn":2,"action":"edit_file","summary":"b","outcome":"success"}
`,
			validLen: 2,
		},
		{
			name: "malformed line before valid entry",
			content: `not json at all
{"turn":1,"action":"shell","summary":"kept","outcome":"success"}
`,
			validLen: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mem := afero.NewMemMapFs()
			path := "/state/sessions/s.log.jsonl"
			if err := afero.WriteFile(mem, path, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			log, err := newSessionLogFS(path, mem)
			if err != nil {
				t.Fatalf("newSessionLogFS: %v", err)
			}
			if log.Len() != tc.validLen {
				t.Errorf("expected %d valid entries (malformed lines skipped), got %d", tc.validLen, log.Len())
			}
		})
	}
}
