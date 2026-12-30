package skillstate

import (
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
)

func TestExtractSkillDocContent_Shapes(t *testing.T) {
	t.Parallel()
	const (
		header  = "[hdr_2273]"
		footer  = "[ftr_9c3a]"
		tail    = "{\"id\":1}\n{\"id\":2}"
		cut     = "[middle truncated:4000]"
		trailer = "[end marker truncated.]\n[Lines 3-47]"
	)
	for _, tc := range []struct {
		name            string
		read            tool.ExecResult
		content, notice string
	}{
		{
			name: "numbered window without explicit numbering metadata",
			read: tool.ExecResult{
				Output:        "7:\tcode\n8:9:row\n" + footer + "\n",
				ReadStartLine: 7, ReadEndLine: 8,
			},
			content: "\tcode\n9:row", notice: footer,
		},
		{
			name: "unnumbered tail",
			read: tool.ExecResult{
				Output:             header + "\n" + tail + "\n" + footer + "\n",
				ReadUnnumberedTail: true,
				StructuredValue:    map[string]any{"numbered": false, "header_lines": 1, "shown_lines": 2},
			},
			content: tail, notice: header + "\n" + footer,
		},
		{
			name: "past EOF notice only",
			read: tool.ExecResult{
				Output: footer, ReadPastEOF: true,
				StructuredValue: map[string]any{"numbered": false},
			},
			notice: footer,
		},
		{
			name:    "plain unnumbered output passes through",
			read:    tool.ExecResult{Output: "hello\n", StructuredValue: map[string]any{"numbered": false}},
			content: "hello\n",
		},
		{
			name: "registry-truncated output",
			read: tool.ExecResult{
				Output:          "1\t# Title\n2\t\n\n" + cut + "\n\n48\tlast\n" + trailer + "\n",
				Truncated:       true,
				StructuredValue: map[string]any{"numbered": true},
			},
			content: "# Title\n\n\n\nlast\n", notice: cut + "\n" + trailer,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content, notice := DocContent(tc.read)
			if content != tc.content || notice != tc.notice {
				t.Fatalf("content=%q notice=%q, want %q and %q", content, notice, tc.content, tc.notice)
			}
		})
	}
}
