//go:build dst

package sim

import (
	"fmt"
	"strings"
)

// compact: the older part of a conversation is folded into a summary, because
// the model asks for it or because the conversation has grown too long. The
// record keeps everything.
var _ = Register(&Feature{
	Name:         "compact",
	ScriptWeight: 60,
	Script: func(g *generator) string {
		return fmt.Sprintf("load compact_context] [fold %d", g.r.n(3))
	},
	Model: map[string]func(t *Round, d directive){
		"fold": func(t *Round, d directive) {
			args := map[string]any{"intent": "Making room"}
			if d.n > 0 {
				args["note_to_self"] = "remember " + t.ID(0)
			}
			t.Tool("compact_context", args)
		},
	},
	Side: func(p *Provider, prompt string) (string, bool) {
		switch {
		case strings.HasPrefix(prompt, "You are performing a CONTEXT CHECKPOINT"):
			form, _, _ := strings.Cut(prompt, "\n\nBe thorough")
			var b strings.Builder
			for line := range strings.Lines(form) {
				if strings.HasPrefix(line, "## ") {
					b.WriteString(line + "- as before\n\n")
				}
			}
			return b.String(), true
		case strings.HasPrefix(prompt, "Your conversation context is about to be COMPACTED"):
			return "- nothing in particular", true
		}
		return "", false
	},
})
