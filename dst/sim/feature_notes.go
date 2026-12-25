//go:build dst

package sim

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// note is a text that somebody wrote as the shared note of a conversation, or
// that a client sent to be saved.
type note struct {
	client *Client
	chat   int
	text   string
	at     time.Duration
	boot   int
	kind   int
}

const (
	typed = iota // by a person
	sent         // by a client
	held         // the client was told that the hub has it now
)

// notes: people write the shared note of a conversation. It has one text that
// everybody may replace, and a client saves what was typed a while after the
// person leaves the field.
var _ = Register(&Feature{
	Name: "notes",
	User: []Move{
		{25, func(g *generator, c int) (Step, bool) { return g.note(c, g.open[c]), g.open[c] != 0 }},
		{60, func(g *generator, c int) (Step, bool) { // two people at about the same time, who may mean the same
			d := g.r.n(len(g.p.Clients))
			if g.open[c] == 0 || d == c {
				return Step{}, false
			}
			chat := g.open[c]
			if g.open[d] != chat {
				g.open[d] = chat
				g.add(Step{Do: "open", On: g.p.Clients[d].ID, Chat: chat})
				g.at += int64(g.r.in(300, 2000))
			}
			write := func(s Step) {
				g.add(s)
				if g.r.one(70) { // leaving the page saves it at once
					g.at += int64(g.r.in(0, 1000))
					g.add(Step{Do: "leave", On: s.On})
					g.at += int64(g.r.in(0, 1000))
					g.add(Step{Do: "open", On: s.On, Chat: chat})
				}
			}
			one, other := g.note(c, chat), g.note(d, chat)
			if g.r.one(60) {
				other.Text = one.Text
			}
			g.add(one)
			g.at += int64(g.r.in(0, 5000))
			write(other)
			if g.r.one(30) {
				g.at += int64(g.r.in(0, 5000))
				g.add(Step{Do: "reload", On: one.On, Mode: g.r.pick("close", "crash"), For: int64(g.r.in(100, 4000))})
			}
			g.at += int64(g.r.in(0, 4000))
			write(g.note(d, chat))
			s := g.p.Steps[len(g.p.Steps)-1]
			g.p.Steps = g.p.Steps[:len(g.p.Steps)-1]
			return s, true
		}},
	},
	Setup: func(r *Runner) error {
		r.W.OnAsk["notes/human/set"] = func(c *Client, message []byte) {
			var m struct {
				Params struct{ Ref, Note string }
			}
			if json.Unmarshal(message, &m) == nil {
				r.note(c, m.Params.Ref, m.Params.Note, sent)
			}
		}
		r.W.OnTell["evener/notes/updated"] = func(c *Client, message []byte) {
			var m struct {
				Params struct {
					Ref   string
					Human *string `json:"humanNote"`
				}
			}
			if json.Unmarshal(message, &m) == nil && m.Params.Human != nil {
				r.note(c, m.Params.Ref, *m.Params.Human, held)
			}
		}
		return nil
	},
	Settle: (*Runner).leaveNotes,
	Do: map[string]func(r *Runner, c *Client, s Step){
		"note": func(r *Runner, c *Client, s Step) {
			chat := r.Chats[r.onScreen(c, s.Chat)]
			if chat == nil {
				return
			}
			if ok, _ := r.act(c, map[string]any{"do": "notes", "text": s.Text}); ok {
				r.note(c, r.refOf(chat), s.Text, typed)
			}
		},
	},
	Check: func(r *Runner, _ *Evidence) { r.checkNotes() },
})

// leaveNotes has people leave the field again in pages that could not save the
// note, as these ask them to.
func (r *Runner) leaveNotes() {
	defer func(was bool) { r.retries = was }(r.retries)
	r.retries = true // most pages have nothing to save again
	for _, c := range r.W.Clients {
		if c.Host.Kind == "web" && c.Running() {
			r.act(c, map[string]any{"do": "notes", "again": true})
		}
	}
}

// note makes the step that writes one of a few notes, so that people often
// mean the same.
func (g *generator) note(c, chat int) Step {
	return Step{Do: "note", On: g.p.Clients[c].ID, Chat: chat, Text: fmt.Sprintf("note %d", g.r.n(4))}
}

func (r *Runner) note(c *Client, ref, text string, kind int) {
	for _, chat := range r.Chats {
		if chat.ID != "" && r.refOf(chat) == ref {
			r.notes = append(r.notes, &note{c, chat.Slot, text, r.W.Now(), c.Boot, kind})
		}
	}
}

// saveAfter is how long a client waits before it saves a note.
const saveAfter = 10 * time.Second

// noteWaits reports whether a note may still stand unsaved in the client in
// which it was written: a session that nothing runs takes none
// (docs/web-ui/shared-notes.md).
func (r *Runner) noteWaits(n *note) bool {
	c := r.Chats[n.chat]
	return c != nil && c.Daemon != nil && c.Daemon.Exited && c.Daemon.Fell.Sub(Epoch) < n.at+saveAfter+time.Second
}

// showsWaiting reports whether a screen of a client shows a note that waits in
// it, which no other client can know. The session info says only that there is one.
func (r *Runner) showsWaiting(c *Client, chat int, region string, screen []string) bool {
	return slices.ContainsFunc(r.notes, func(n *note) bool {
		return n.client == c && n.chat == chat && n.kind == typed && n.boot == c.Boot && r.noteWaits(n) &&
			(region == "overview session info" || slices.ContainsFunc(screen, func(line string) bool { return strings.Contains(line, n.text) }))
	})
}

// checkNotes reports a note that was never saved although the client it was
// written in ran on, and one that comes back: it had been the note of its
// conversation since the person wrote it, somebody replaced it, and then the
// client, which knew of both, saved it over the newer one.
func (r *Runner) checkNotes() {
	for i, wrote := range r.notes {
		if chat := r.Chats[wrote.chat]; chat != nil && chat.Gone == "deleted" { // its notes went with it
			continue
		}
		if wrote.kind != typed || wrote.boot != wrote.client.Boot || slices.ContainsFunc(r.notes[i+1:], func(n *note) bool {
			return n.chat == wrote.chat && n.client == wrote.client && (n.kind == typed || n.text == wrote.text)
		}) {
			continue
		}
		// The same words again need no saving, and a page learns them from a read as well.
		said := func(is func(n *note) bool) bool {
			known := lastNote(r.notes[:i], func(n *note) bool { return n.chat == wrote.chat && n.kind == held && is(n) })
			return known >= 0 && r.notes[known].text == wrote.text
		}
		if r.noteWaits(wrote) {
			continue
		}
		if !said(func(n *note) bool { return n.client == wrote.client }) && !said(func(*note) bool { return true }) {
			r.W.fault("lost", fmt.Sprintf("%s never saved the note %q that was written in it for chat %d at %.3f s", wrote.client.ID, wrote.text, wrote.chat, wrote.at.Seconds()))
		}
	}
	for i, again := range r.notes {
		if again.kind != sent {
			continue
		}
		mine := slices.Clone(r.notes[:i])
		mine = slices.DeleteFunc(mine, func(n *note) bool { return n.chat != again.chat || n.client != again.client })
		wrote := lastNote(mine, func(n *note) bool { return n.kind == typed && n.text == again.text })
		if wrote < 0 {
			continue
		}
		had := slices.IndexFunc(mine[wrote:], func(n *note) bool {
			return n.kind == held && n.text == again.text && r.savedBy(again.client.Profile, mine[wrote], n)
		})
		now := lastNote(mine, func(n *note) bool { return n.kind == held })
		if had >= 0 && wrote+had < now && mine[now].text != again.text {
			r.W.faultAt(again.at, "repeated", fmt.Sprintf("%s saved the note %q of chat %d again, which it had known to be saved since %.3f s, over %q",
				again.client.ID, again.text, again.chat, mine[wrote+had].at.Seconds(), mine[now].text))
		}
	}
}

func lastNote(notes []*note, is func(n *note) bool) int {
	for i, n := range slices.Backward(notes) {
		if is(n) {
			return i
		}
	}
	return -1
}

// savedBy reports whether a client with that storage saved what was written
// before the note was held: somebody else may have written the same words.
func (r *Runner) savedBy(profile string, wrote, had *note) bool {
	return slices.ContainsFunc(r.notes, func(n *note) bool {
		return n.kind == sent && n.chat == wrote.chat && n.text == wrote.text && n.client.Profile == profile && n.at >= wrote.at && n.at <= had.at
	})
}
