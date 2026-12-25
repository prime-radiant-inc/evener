//go:build dst

package sim

import (
	"bytes"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// forks: a person goes back to an earlier message and says something else
// instead. The new conversation has everything that was said before that
// message; the old one stays as it is.
var _ = Register(&Feature{
	Name: "forks",
	User: []Move{
		{10, func(g *generator, c int) (Step, bool) {
			if g.open[c] == 0 || g.chats >= 5 {
				return Step{}, false
			}
			g.chats++
			g.open[c] = g.chats
			g.last, g.lastBy = g.chats, c
			return Step{Do: "fork", On: g.p.Clients[c].ID, Chat: g.chats, Text: g.text(), N: g.r.pickInt(0, 0, 0, 1, 2, 5)}, true
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){"fork": (*Runner).fork},
	Settle: func(r *Runner) { // a hub or client that stopped right after the copy showed nobody the fork
		for _, id := range slices.Sorted(maps.Keys(r.copied)) {
			if !slices.ContainsFunc(r.chats(), func(x *Chat) bool { return x.ID == id }) {
				for _, c := range r.W.Clients {
					if r.adopt(c, id) != nil {
						break
					}
				}
			}
		}
	},
	Check: func(r *Runner, _ *Evidence) {
		for _, c := range r.chats() {
			if c.From != 0 {
				r.checkFork(c)
			}
		}
	},
})

var pictured = regexp.MustCompile(` \[image \d+\]`)

// fork goes back to the message that is s.N before the last one on the screen
// of c, and sends s.Text there.
func (r *Runner) fork(c *Client, s Step) {
	s.Text = pictured.ReplaceAllString(s.Text, "") // the clients fork with text only
	if c != nil && r.onScreen(c, 0) == 0 {
		for _, x := range slices.Backward(r.chats()) {
			if x.ID != "" {
				r.act(c, map[string]any{"do": "open", "session": r.refOf(x)})
				break
			}
		}
	}
	var from *Chat
	var rows []Row
	look := -1
	r.W.Run(5*time.Second, func() bool { // a person waits for the conversation to appear
		if c == nil || !c.Running() || c.did == look {
			return c == nil || !c.Running()
		}
		look, rows = c.did, nil
		if from = r.Chats[r.onScreen(c, 0)]; from == nil {
			return false
		}
		for _, x := range c.Look().Open.Rows {
			if (x.Kind == "user" || x.Kind == "steering") && len(markersIn(x.Text)) > 0 {
				rows = append(rows, x)
			}
		}
		return len(rows) > 0
	})
	if len(rows) == 0 {
		r.W.K.Trace.Note(s.On, "act", fmt.Sprintf("fork taken=false nothing to fork in %+v", from))
		return
	}
	at := rows[max(0, len(rows)-1-s.N)]
	r.Chats[s.Chat] = &Chat{Slot: s.Chat, First: markerOf(s.Text), Host: from.Host, From: from.Slot, Until: markersIn(at.Text)[0], Cut: from.Cut, By: c.ID}
	r.submit(c, s, map[string]any{"do": "fork", "key": at.Key})
}

// copy notes what the hub writes to a record. It does so only for a fork.
func (r *Runner) copy(session string, data []byte) {
	if r.copied == nil {
		r.copied = map[string]int{}
	}
	r.copied[session] = max(r.copied[session], -1)
	for line := range bytes.Lines(data) {
		if e, ok := parseEntry(line); ok && e.Kind != "" {
			r.copied[session] = max(r.copied[session], e.Seq)
		}
	}
}

// adopt finds the conversation that c has just forked, by the session on its
// screen. Its first message may not have been taken.
func (r *Runner) adopt(c *Client, ref string) *Chat {
	id := ref[strings.LastIndex(ref, ":")+1:]
	if _, ok := r.copied[id]; !ok {
		return nil
	}
	for _, m := range []string{"", farHost} {
		files, _ := filepath.Glob(filepath.Join(r.W.path(m), "home/.local/state/evener/projects/*/sessions", id+".transcript.jsonl"))
		if len(files) == 1 {
			if x := r.forkOf(c.ID, files[0]); x != nil {
				x.ID, x.File = id, files[0]
				return x
			}
		}
	}
	return nil
}

// forkOf is the fork that a record belongs to, of those of that client whose
// session is not known. One that the person did not wait for may appear after a
// later one was asked for; the copy tells which message it ends before.
func (r *Runner) forkOf(client, file string) *Chat {
	rec, err := ReadRecord(file)
	if err != nil {
		return nil
	}
	var best *Chat
	least := 0
	for _, x := range slices.Backward(r.chats()) {
		if x.From == 0 || x.ID != "" || x.By != client || rec.before(x.Until) != len(rec.Entries) {
			continue
		}
		missing := 0 // messages between the end of the copy and the one that the fork replaces
		if from := r.Chats[x.From]; from.File != "" {
			if older, err := ReadRecord(from.File); err == nil {
				for _, e := range older.Entries[:older.before(x.Until)] {
					if e.Kind == "USER_INPUT" && len(markersIn(e.Text)) > 0 && rec.before(markersIn(e.Text)[0]) == len(rec.Entries) {
						missing++
					}
				}
			}
		}
		if best == nil || missing < least {
			best, least = x, missing
		}
	}
	return best
}

// own is what a conversation has added to the record. A fork begins with a
// copy of the older conversation.
func (r *Runner) own(c *Chat, rec *Record) *Record {
	last, ok := r.copied[c.ID]
	if !ok {
		return rec
	}
	i := slices.IndexFunc(rec.Entries, func(e Entry) bool { return e.Seq > last })
	if i < 0 {
		i = len(rec.Entries)
	}
	return &Record{Entries: rec.Entries[i:], Torn: rec.Torn}
}

// before is the number of entries that stand before a message.
func (rec *Record) before(marker string) int {
	i := slices.IndexFunc(rec.Entries, func(e Entry) bool {
		return (e.Kind == "USER_INPUT" || e.Kind == "STEERING") && slices.Contains(markersIn(e.Text), marker)
	})
	if i < 0 {
		return len(rec.Entries)
	}
	return i
}

// checkFork compares what a fork began with and what the older conversation
// says up to that message.
func (r *Runner) checkFork(c *Chat) {
	from := r.Chats[c.From]
	if c.File == "" || from.File == "" {
		return
	}
	a, err1 := ReadRecord(from.File)
	b, err2 := ReadRecord(c.File)
	if err1 != nil || err2 != nil {
		return // reported already
	}
	said := func(entries []Entry) []string {
		var out []string
		for _, e := range entries {
			if e.Kind == "USER_INPUT" || e.Kind == "STEERING" {
				out = append(out, markersIn(e.Text)...)
			} else {
				out = append(out, e.marks()...)
			}
		}
		return out
	}
	if want, have := said(a.Entries[:a.before(c.Until)]), said(b.Entries[:len(b.Entries)-len(r.own(c, b).Entries)]); !slices.Equal(want, have) {
		r.W.fault("lost", fmt.Sprintf("chat %d was forked from chat %d at %s, which says %s before it, but the fork begins with %s", c.Slot, c.From, c.Until, strings.Join(want, " "), strings.Join(have, " ")))
	}
}
