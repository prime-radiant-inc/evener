//go:build evenerfuzz

package branch

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

func FuzzInheritHTMLDisplays(f *testing.F) {
	f.Add(1, "index.html", "", false)
	f.Add(1, "app/main.html", "\n\t ", false)
	f.Add(1, "index.html", "{}", false)
	f.Add(2, "index.html", "", false)
	f.Add(1, "index.html", "", true)
	root := f.TempDir()
	parent, child := identifier.MustNewSessionID(), identifier.MustNewSessionID()
	f.Fuzz(func(t *testing.T, version int, path, suffix string, failed bool) {
		// The absent display ID makes a pin attempt observable before any Git I/O.
		state, err := json.Marshal(htmlapps.Display{Version: version, Path: path})
		if err != nil {
			t.Fatal(err)
		}
		msg := llm.ToolResultNamed("publish", "display_html", nil, failed)
		msg.Content[0].ToolResult.ToolState = append(state, suffix...)
		entries := []transcript.Entry{{Turn: schema.NewTurn(schema.TurnToolResults, msg)}}
		err = InheritHTMLDisplays(root, parent, child, entries, false)
		if version == 1 && !failed && strings.Trim(suffix, " \t\r\n") == "" {
			if !errors.Is(err, htmlapps.ErrInvalid) {
				t.Fatalf("expected pin validation to reject the missing display ID, got %v", err)
			}
		} else if err != nil {
			t.Fatalf("ineligible display reached pin validation: %v", err)
		}
	})
}
