//go:build dst

package sim

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// tidy: people put conversations in order: they pin them, end them and delete
// them. What they decided holds everywhere and for good.
var _ = Register(&Feature{
	Name: "tidy",
	User: []Move{
		{12, func(g *generator, c int) (Step, bool) {
			return Step{Do: "pin", On: g.p.Clients[c].ID, Chat: g.open[c], Text: g.r.pick("later", "soon", "")}, true
		}},
		{8, func(g *generator, c int) (Step, bool) {
			return Step{Do: "archive", On: g.p.Clients[c].ID, Chat: g.open[c]}, true
		}},
		{14, func(g *generator, c int) (Step, bool) {
			chat, id := g.open[c], g.p.Clients[c].ID
			if d := g.r.n(len(g.p.Clients)); d != c && g.open[d] == chat && g.r.one(60) { // somebody else has words for it
				g.p.Steps = append(g.p.Steps, Step{At: g.at, Do: "draft", On: g.p.Clients[d].ID, Chat: chat, Text: g.text()})
				g.at += int64(g.r.in(100, 1500))
			}
			g.add(Step{Do: "end", On: id, Chat: chat})
			g.at += int64(g.r.pickInt(5, 100, 700, 3000))
			return Step{Do: "delete", On: id, Chat: chat}, g.r.one(60)
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"pin": func(r *Runner, c *Client, s Step) {
			if chat := r.Chats[r.onScreen(c, s.Chat)]; chat == nil {
				return
			} else if s.Text == "" {
				r.wish(c, s, map[string]any{"do": "unpin"}, "evener/session-pin/unpin", map[string]any{"sessionRef": r.refOf(chat)})
			} else {
				r.wish(c, s, map[string]any{"section": s.Text}, "evener/session-pin/assign", map[string]any{"sessionRef": r.refOf(chat), "sectionName": s.Text})
			}
		},
		"end": func(r *Runner, c *Client, s Step) {
			r.wish(c, s, map[string]any{}, "thread/shutdown", map[string]any{"ref": nil})
		},
		"delete": func(r *Runner, c *Client, s Step) {
			r.wish(c, s, map[string]any{}, "evener/session/delete", map[string]any{"ref": nil})
		},
	},
	Setup: func(r *Runner) error {
		r.W.OnAsk["thread/shutdown"] = func(_ *Client, message []byte) { // it may be carried out without an answer
			var m struct {
				Params struct {
					Ref string `json:"ref"`
				} `json:"params"`
			}
			if json.Unmarshal(message, &m) != nil {
				return
			}
			if chat := r.chatOf(m.Params.Ref); chat != nil {
				r.Ends = append(r.Ends, End{chat.ID, r.W.Now().Microseconds(), "closed", chat, ""})
			}
		}
		return nil
	},
	Settle: func(r *Runner) {
		r.learn()
		r.Ends = slices.DeleteFunc(r.Ends, func(e End) bool {
			return e.Why == "closed" && slices.ContainsFunc(r.W.Refusals, func(x Refusal) bool {
				return x.Method == "thread/shutdown" && x.Asked == e.At && x.Outcome != "unknown" && x.Info != "mutationOutcomeUnknown" && x.Info != "sessionUnavailable"
			})
		})
	},
	Check: func(r *Runner, e *Evidence) {
		for _, c := range r.chats() {
			switch {
			case c.Gone == "deleted":
				r.checkDeleted(c)
			case c.ID != "" && c.Gone == "":
				r.checkPlace(c)
			}
		}
	},
})

// checkPlace compares where a conversation stands with what was decided.
func (r *Runner) checkPlace(c *Chat) {
	archived, section := r.W.decided("archived", c.ID), r.W.decided("section", c.ID)
	if archived == nil && section == nil {
		return
	}
	var at struct {
		Data struct {
			Place struct {
				Tier    string `json:"tier"`
				Section string `json:"pin_section_id"`
			} `json:"metadata"`
		} `json:"data"`
	}
	if !r.ask("evener/navigation/read", map[string]any{"resource": "location", "representationVersion": 3, "ref": r.refOf(c)}, &at) {
		r.W.fault("refused", fmt.Sprintf("the hub does not say where chat %d stands", c.Slot))
		return
	}
	forgotten := func(d *Decision, what string) {
		if slices.ContainsFunc(r.cuts, func(x cut) bool {
			since := time.Duration(x.at)*time.Microsecond - d.At
			return x.host == "" && since >= 0 && since < time.Minute
		}) {
			r.W.known("between syncs", what) // the hub does not sync these marks
			return
		}
		r.W.fault("forgotten", what)
	}
	if archived != nil && (archived.Value == "true") != (at.Data.Place.Tier == "archived") {
		forgotten(archived, fmt.Sprintf("chat %d was archived=%s by %s at %v, but it stands under %q", c.Slot, archived.Value, archived.Client, archived.At, at.Data.Place.Tier))
	}
	if section != nil && (section.Value != "") != (at.Data.Place.Section != "") {
		forgotten(section, fmt.Sprintf("chat %d was pinned to %q by %s at %v, but it stands in section %q", c.Slot, section.Value, section.Client, section.At, at.Data.Place.Section))
	}
}

// checkDeleted finds what is left of a conversation that was deleted.
func (r *Runner) checkDeleted(c *Chat) {
	if file := r.recordOf(c.ID); file != "" {
		r.W.fault("forgotten", fmt.Sprintf("chat %d was deleted, but its record is there again", c.Slot))
	}
	for _, p := range r.W.K.Procs() {
		if !p.Exited && slices.Contains(p.Argv, c.ID) {
			r.W.fault("forgotten", fmt.Sprintf("chat %d was deleted, but %s works on it", c.Slot, p.Label))
		}
	}
	for _, x := range r.W.Clients {
		if v := x.Look(); v != nil && slices.ContainsFunc(v.Sessions, func(s Listed) bool { return strings.HasSuffix(s.Ref, ":"+c.ID) }) {
			r.W.fault("forgotten", fmt.Sprintf("chat %d was deleted, but %s lists it", c.Slot, x.ID))
		}
	}
	for _, x := range r.W.Provider.Calls {
		if at := time.Duration(x.At) * time.Microsecond; x.Session == c.ID && at > c.Born {
			r.W.fault("forgotten", fmt.Sprintf("chat %d was deleted, but the model was asked for it at %v", c.Slot, at))
			return
		}
	}
}
