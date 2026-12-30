package hub

import (
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

func idleSummarySession(title string) hubcore.TreeNode {
	return hubcore.TreeNode{ID: "session-" + title, Title: title, Kind: "session", State: "idle"}
}

// The hub cuts the last agent message to one line at the wire's bound and
// omits the field when the session has no message.
func TestNavigationRowsCarryTheLastMessage(t *testing.T) {
	finished := idleSummarySession("finished")
	finished.LastMessage = "Three layouts are ready for review. I recommend B."
	multiline := idleSummarySession("wide")
	multiline.LastMessage = "## Summary\n\n" + strings.Repeat("It keeps the project first. ", 20)
	silent := idleSummarySession("silent")
	rows := liveNavigationRows(t, []hubcore.TreeNode{finished, multiline, silent})
	if got, want := string(navigationSummaryJSONFields(t, rows[finished.ID])["last_message"]), `"Three layouts are ready for review. I recommend B."`; got != want {
		t.Fatalf("finished row last_message on the wire = %s, want %s", got, want)
	}
	wide := rows[multiline.ID].LastMessage
	if !strings.HasPrefix(wide, "## Summary It keeps the project first.") || strings.ContainsAny(wide, "\r\n") ||
		utf8.RuneCountInString(wide) > appwire.MaxMessageExcerptRunes {
		t.Fatalf("wide row last message = %q, want one line cut to %d runes", wide, appwire.MaxMessageExcerptRunes)
	}
	if message, carried := navigationSummaryJSONFields(t, rows[silent.ID])["last_message"]; carried {
		t.Fatalf("a row with no message carries %s", message)
	}
}

// The hub schema holds a row's last message to the excerpt the projector's cut
// yields: one trimmed line of valid UTF-8 within the bound.
func TestNavigationSchemaBoundsTheLastMessage(t *testing.T) {
	session := navigationSchemaSession("local:schema-session", "schema-session")
	session.LastMessage = strings.Repeat("é", appwire.MaxMessageExcerptRunes)
	if !navigationSessionValueValid(session) {
		t.Fatal("a last message at its bound was refused")
	}
	for name, message := range map[string]string{
		"past its bound":  strings.Repeat("é", appwire.MaxMessageExcerptRunes+1),
		"a line break":    "Three layouts\nare ready.",
		"a leading space": " Three layouts are ready.",
		"invalid UTF-8":   "ready\xff",
	} {
		session.LastMessage = message
		if navigationSessionValueValid(session) {
			t.Errorf("a last message with %s was accepted", name)
		}
	}
}

// Rows use model/list's family name for dated snapshots, bound long names,
// and omit the field for sessions without a model.
func TestNavigationRowsCarryTheModelName(t *testing.T) {
	gpt := idleSummarySession("gpt")
	gpt.Model = "gpt-5.6"
	dated := idleSummarySession("dated")
	dated.Model = "claude-opus-4-7-20260101"
	long := idleSummarySession("long")
	long.Model = strings.Repeat("m", maxNavigationLabelRunes+40)
	unknown := idleSummarySession("unknown")
	rows := liveNavigationRows(t, []hubcore.TreeNode{gpt, dated, long, unknown})
	if got, want := string(navigationSummaryJSONFields(t, rows[gpt.ID])["model_name"]), `"Gpt 5.6"`; got != want {
		t.Fatalf("model_name on the wire = %s, want %s", got, want)
	}
	if got, want := rows[dated.ID].ModelName, prettifyModelDisplayName(dated.Model); got != want || got != "Claude Opus 4 7" {
		t.Fatalf("dated model name = %q, want the picker's %q", got, want)
	}
	if got := utf8.RuneCountInString(rows[long.ID].ModelName); got != maxNavigationLabelRunes {
		t.Fatalf("long model name has %d runes, want the %d-rune label bound", got, maxNavigationLabelRunes)
	}
	if name, carried := navigationSummaryJSONFields(t, rows[unknown.ID])["model_name"]; carried {
		t.Fatalf("a row with no model carries %s", name)
	}
}

// The hub schema holds a row's model name to the label bound the projector
// cuts it to.
func TestNavigationSchemaBoundsTheModelName(t *testing.T) {
	session := navigationSchemaSession("local:schema-session", "schema-session")
	session.ModelName = strings.Repeat("é", maxNavigationLabelRunes)
	if !navigationSessionValueValid(session) {
		t.Fatal("a model name at its bound was refused")
	}
	session.ModelName = strings.Repeat("é", maxNavigationLabelRunes+1)
	if navigationSessionValueValid(session) {
		t.Fatal("a model name past its bound was accepted")
	}
}
