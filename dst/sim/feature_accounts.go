//go:build dst

package sim

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"primeradiant.com/evener/execsupport/fsatomic"
)

// spareAccount is a second account with the model provider.
const spareAccount = "spare"

const spareTOML = `
[providers.` + spareAccount + `]
base = "openai-compatible"
base_url = "http://127.0.0.1:%d/v1"
api_key = "spare-key"
session_affinity_headers = true
`

// spareTables matches the settings of the second account and of its models.
var spareTables = regexp.MustCompile(`(?m)^\[providers\.` + spareAccount + `[.\]].*\n(?:[^\[\n].*\n|\n)*`)

// addSpare gives the installation the second account, if it has none yet, and
// adds more settings behind it.
func (r *Runner) addSpare(more string) error {
	return r.editProviders(func(text string) string {
		if !spareTables.MatchString(text) {
			text += fmt.Sprintf(spareTOML, providerPort)
		}
		return text + more
	})
}

// noSpare matches what only a session that needs the second account can say,
// once that is gone.
var noSpare = regexp.MustCompile(`unknown instance \\?"` + spareAccount + `\\?"`)

// editProviders changes the settings about providers on every machine. A
// program finds them as they were or as they are then.
func (r *Runner) editProviders(edit func(string) string) error {
	for _, root := range r.W.roots() {
		name := filepath.Join(root, "home/.config/evener/providers.toml")
		b, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		if err := fsatomic.WriteWithoutSync(name, []byte(edit(string(b))), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// spare reports whether this plan has the second account and may lose it.
func (g *generator) spare() bool { return g.p.uses("accounts") || g.p.uses("tree") }

// loseAccount has helpers work on the second account, and takes that away
// while they are owed news and their daemon dies.
func loseAccount(g *generator, c int) (Step, bool) {
	r := g.r
	chat := g.work(c, fmt.Sprintf("%s %d", unfinished(g), onSpare))
	away := Step{Do: "account", On: "hub"}
	if r.one(30) {
		away.For = int64(r.in(1000, 60000))
	}
	kill := Step{Do: "kill", On: "daemon", Chat: chat}
	if r.one(40) {
		away.Chat, away.When = chat, owing(g)
		g.add(away)
		g.at += g.pause() / 4
		g.add(kill)
	} else {
		kill.When = owing(g)
		g.add(kill)
		g.add(away)
	}
	g.at += g.pause()
	return Step{Do: "send", On: g.p.Clients[c].ID, Chat: chat, Text: g.text()}, true
}

// accounts: some helpers work on a second account. The owner takes it out of
// the settings, for a while or for good. A daemon that starts without it cannot
// go on with these helpers. What they were to hear must reach somebody all the
// same, and nobody else may wait for them.
var _ = Register(&Feature{
	Name:  "accounts",
	Setup: func(r *Runner) error { return r.addSpare("") },
	Fault: []Move{
		{150, loseAccount},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"account": func(r *Runner, _ *Client, s Step) {
			tables, change := "", func(edit func(string) string) {
				if err := r.editProviders(edit); err != nil {
					r.W.fault("harness", err.Error())
				}
			}
			change(func(text string) string {
				tables = strings.Join(spareTables.FindAllString(text, -1), "")
				return spareTables.ReplaceAllString(text, "")
			})
			if tables == "" { // it is gone already
				return
			}
			r.step.did(true)
			r.excuses = append(r.excuses, noSpare)
			r.without = spareAccount // also after its return, for a daemon that has started without it
			if s.For > 0 {
				r.later("account", s.For, func() {
					change(func(text string) string {
						if spareTables.MatchString(text) {
							return text
						}
						return text + tables
					})
				})
			}
		},
	},
})
