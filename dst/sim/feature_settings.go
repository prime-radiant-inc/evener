//go:build dst

package sim

import (
	"encoding/json"
	"fmt"
	"strings"
)

// settings: an installation whose owner has changed how sessions run. The
// other ways to keep a long conversation within the model's limits save a log
// of every action, which the model writes.
var _ = Register(&Feature{
	Name: "settings",
	Settings: func(g *generator) string {
		var b strings.Builder
		fmt.Fprintf(&b, "context_strategy = %q\n", g.r.pick("session-log", "session-log", "ooda", "compact"))
		if g.r.one(30) {
			fmt.Fprintf(&b, "max_concurrent_delegate_turns = %d\n", g.r.in(1, 3))
		}
		if g.r.one(20) {
			fmt.Fprintf(&b, "max_retained_terminal = %d\n", g.r.in(1, 5))
		}
		return b.String()
	},
	Side: func(p *Provider, prompt string) (string, bool) {
		if !strings.HasPrefix(prompt, "Summarize the most recent action") {
			return "", false
		}
		size := 40
		if mix(p.w.Seed^sum([]byte(prompt)))%4 == 0 {
			size = bigSizes[mix(sum([]byte(prompt)))%uint64(len(bigSizes))]
		}
		b, _ := json.Marshal(map[string]any{"action": "shell", "summary": filler(size), "outcome": "success", "files_touched": []string{}, "failures": []string{}})
		return string(b), true
	},
})
