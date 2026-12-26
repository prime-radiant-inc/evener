//go:build dst

package sim

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// copies: a conversation goes on twice from some point, starts afresh in the
// same place, or folds its past into a summary because a person wants it.
var _ = Register(&Feature{
	Name: "copies",
	User: []Move{
		{14, func(g *generator, c int) (Step, bool) {
			if g.chats >= 5 {
				return Step{}, false
			}
			g.chats++
			s := Step{Do: "fork", On: g.p.Clients[c].ID, Chat: g.open[c], N: g.chats}
			g.open[c] = g.chats
			switch g.r.n(3) {
			case 0:
				s.Mode = "aside"
			case 1:
				s.Mode = fmt.Sprintf("defer %d", g.r.n(3))
			case 2:
				s.Mode, s.Text = fmt.Sprintf("edit %d", g.r.n(3)), g.text()
			}
			if g.r.one(50) {
				s.For = int64(g.r.in(500, 8000))
			}
			return s, true
		}},
		{10, func(g *generator, c int) (Step, bool) {
			return Step{Do: "clear", On: g.p.Clients[c].ID, Chat: g.open[c]}, true
		}},
		{10, func(g *generator, c int) (Step, bool) {
			return Step{Do: "compact", On: g.p.Clients[c].ID, Chat: g.open[c]}, true
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"fork": (*Runner).fork,
		"compact": func(r *Runner, c *Client, s Step) {
			if c == nil || !c.Running() || r.pressAgain(c, false, "") != "" { // the command takes the place of what the box holds
				return
			}
			r.wish(c, s, map[string]any{}, "thread/compact/start", map[string]any{"ref": nil})
		},
		"clear": func(r *Runner, c *Client, s Step) {
			chat := r.Chats[r.onScreen(c, s.Chat)]
			if chat != nil && chat.ID != "" {
				r.wish(c, s, map[string]any{}, "thread/clear", map[string]any{"ref": nil, "clientMutationId": fmt.Sprintf("clear-%d", s.At), "expectedInstanceId": chat.ID})
			}
		},
	},
	Settle: (*Runner).learn,
	Check: func(r *Runner, e *Evidence) {
		for _, c := range r.chats() {
			if c.From != nil {
				r.checkCopy(c, e.Records[c.Slot], e.Records[c.From.Slot])
			}
			if c.Gone == "cleared" {
				r.checkCleared(c, e.Records[c.Slot])
			}
		}
	},
})

// copying is a copy that was asked for.
type copying struct {
	Step
	from   int         // the conversation that it is made of
	before string      // the message that it is made up to; "" for a copy of the whole
	typed  *Submission // the text that the client itself sends there
	by     *Client     // who presses for it
	at     int64
	made   time.Duration // when the hub was asked for it
	params string        // what the peer asks the hub for; "" for a client's own request
	got    string        // the session that the hub answered with
	failed bool          // the client has no control for it
}

// copyFor finds the copy that somebody asked the hub for. A person who turned
// to something else meanwhile gets it all the same.
func (r *Runner) copyFor(from ask) *copying {
	var s *copying
	for _, x := range r.copies[from.thread] {
		if x.params == from.params || x.params == "" && x.by.ID == from.client && x.at <= from.at {
			s = x
		}
	}
	r.copies[from.thread] = slices.DeleteFunc(r.copies[from.thread], func(x *copying) bool { return x == s })
	return s
}

// fork makes a second conversation of the one on the screen: all of it, or
// what comes before one of the last messages of the person. That one is then
// written anew there, or not. If nothing has come of it after the time that For
// says, the person asks once more.
func (r *Runner) fork(c *Client, s Step) {
	if c == nil || !c.Running() {
		return
	}
	v, from := c.Look(), r.Chats[r.onScreen(c, s.Chat)]
	if v == nil || v.Open == nil || from == nil || from.ID == "" {
		return
	}
	mode, back, _ := strings.Cut(s.Mode, " ")
	n, _ := strconv.Atoi(back)
	if slices.ContainsFunc(r.copies[r.refOf(from)], func(x *copying) bool {
		return x.by == c && x.got == "" && !x.failed && (x.typed != nil || s.Text != "") && r.W.Now().Microseconds()-x.at < 10e6
	}) {
		return // whoever wants to write in the copy waits until it is there
	}
	asked := &copying{Step: s, from: from.Slot, by: c, at: r.W.Now().Microseconds()}
	r.copies[r.refOf(from)] = append(r.copies[r.refOf(from)], asked)
	params, step := map[string]any{"ref": r.refOf(from)}, r.step
	send := func() {
		b, _ := json.Marshal(params)
		asked.params = string(b)
		r.call("thread/fork", params, func(outcome string, _ json.RawMessage) {
			step.did(outcome != refused)
			if chat := r.Chats[s.N]; outcome == agreed && chat != nil {
				r.act(c, map[string]any{"do": "open", "session": r.refOf(chat)})
				if s.Text != "" {
					r.submit(nil, c, Step{Do: "send", On: s.On, Chat: s.N, Text: s.Text}, map[string]any{"do": "send", "text": s.Text, "mode": "auto"})
				}
			}
		})
	}
	if mode == "aside" {
		params["aside"] = true
		send()
		return
	}
	rows := slices.DeleteFunc(slices.Clone(v.Open.Rows), func(x Row) bool { return x.Kind != "user" || len(markersIn(x.Text)) == 0 })
	if len(rows) == 0 {
		return
	}
	row := rows[max(len(rows)-1-n, 0)]
	asked.before = markersIn(row.Text)[0]
	action := map[string]any{"do": "fork", "key": row.Key}
	if mode == "edit" {
		action["text"], _ = attachments(s.Text)
		asked.typed = &Submission{Marker: markerOf(s.Text), Client: s.On, Chat: s.N, Mode: "edit", At: r.W.Now().Microseconds(), text: s.Text}
	}
	ended := func(taken bool, why string) {
		step.did(taken)
		switch {
		case taken && asked.typed != nil:
			asked.typed.Taken, r.tookBy[asked.typed.Marker] = true, c
		case taken:
		case lacks(action, why):
			asked.typed, asked.failed = nil, true
			r.forkPoint(from, asked.before, func(key string) {
				params["sourceItemKey"], params["deferInput"] = key, true
				send()
			})
		}
	}
	press := func() {
		if taken, why := r.actThen(c, action, ended); why != "pending" {
			ended(taken, why)
		}
	}
	press()
	if p := c.Proc; s.For > 0 && !r.versions.lacked("forks") {
		// The copy opens by itself. Whoever still sees the old conversation asks for it again.
		r.W.After(ms2(int(s.For)), func() {
			if v := c.Look(); c.Proc != p || p.Exited || v == nil || v.Open == nil || v.Open.Ref != r.refOf(from) || asked.failed || r.left[c] > asked.at ||
				asked.got != "" && c.Host.Kind == "web" { // a wide page shows the new conversation beside the old one
				return
			}
			if !slices.Contains(r.copies[r.refOf(from)], asked) { // the hub had answered, and the answer was lost
				r.copies[r.refOf(from)] = append(r.copies[r.refOf(from)], asked)
			}
			press()
		})
	}
}

// forkPoint asks the hub for the name of a message in the record.
func (r *Runner) forkPoint(chat *Chat, marker string, found func(key string)) {
	r.call("thread/read", map[string]any{"ref": r.refOf(chat), "includeTurns": true}, func(outcome string, raw json.RawMessage) {
		var m struct {
			Thread struct {
				Turns []struct {
					Items []struct {
						Type    string          `json:"type"`
						Key     string          `json:"transcriptKey"`
						Content json.RawMessage `json:"content"`
					} `json:"items"`
				} `json:"turns"`
			} `json:"thread"`
		}
		if outcome != agreed || json.Unmarshal(raw, &m) != nil {
			return
		}
		for _, t := range m.Thread.Turns {
			for _, x := range t.Items {
				if x.Type == "userMessage" && x.Key != "" && slices.Contains(markersIn(string(x.Content)), marker) {
					found(x.Key)
					return
				}
			}
		}
	})
}

// offered reports whether a client offers in the box of a copy what was said
// in the conversation that it is a copy of.
func (r *Runner) offered(chat *Chat, marker string) bool {
	if chat != nil && chat.copying != nil && chat.copying.before == marker {
		return true
	}
	copied := chat != nil && chat.From != nil
	for _, old := range r.Chats { // the box outlasts a Clear
		copied = copied || chat != nil && old.Of == chat.Slot && old.From != nil
	}
	return copied && slices.ContainsFunc(r.Sent, func(x *Submission) bool { return x.Marker == marker && x.Chat != chat.Slot })
}

// replied learns from an answer of the hub which conversations there are now.
func (r *Runner) replied(from ask, result json.RawMessage) {
	var m struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
		Deleted []string `json:"deleted"`
	}
	if json.Unmarshal(result, &m) != nil {
		return
	}
	r.W.unsure = slices.DeleteFunc(r.W.unsure, func(x ask) bool {
		return x == from || x.method == "thread/clear" && from.method == x.method && from.thread == x.thread && x.at <= from.at // asked again
	})
	asked, source := time.Duration(from.at)*time.Microsecond, r.chatOf(from.thread)
	for _, c := range r.chats() {
		if slices.Contains(m.Deleted, c.ID) {
			c.Gone, c.Born = "deleted", r.W.Now()
		}
	}
	switch from.method {
	case "evener/session/delete":
		var left []string
		for _, c := range r.chats() {
			if c.ID != "" && c.Gone != "deleted" {
				left = append(left, c.ID)
			}
		}
		r.files.dropped(left)
	case "thread/shutdown":
		if source != nil {
			r.Ends = append(r.Ends, End{source.ID, from.at, "ended", source, ""})
		}
	case "evener/thread/forceStop":
		if source != nil {
			r.endedByForce(source, from)
		}
	case "thread/fork":
		s := r.copyFor(from)
		if source == nil || s == nil {
			return
		}
		if s.got != "" { // the same request again
			if s.got != m.Thread.ID && !r.versions.lacked("forks") {
				r.W.fault("repeated", fmt.Sprintf("the fork of chat %d that %s asked for again is another session", source.Slot, from.client))
			}
			return
		}
		s.got, s.made = m.Thread.ID, asked
		first := ""
		if s.typed != nil || s.params != "" {
			first = markerOf(s.Text)
		}
		r.Chats[s.N] = &Chat{Slot: s.N, First: first, ID: m.Thread.ID, File: r.recordOf(m.Thread.ID), From: source, copying: s, Born: asked, Host: source.Host, Cut: source.Cut, past: source.past}
		if s.typed != nil {
			r.Sent = append(r.Sent, s.typed)
		}
	case "thread/clear":
		if source == nil || source.ID == m.Thread.ID {
			return
		}
		old := *source
		old.Slot, old.Of, old.Gone, old.Born = 1000+len(r.Chats), source.Slot, "cleared", asked
		for _, x := range r.recitals {
			if x.chat == source {
				x.chat = &old
			}
		}
		if old.Ref != "" { // it had taken the address over; its own name is all that is left to it
			old.Ref = cmp.Or(old.Host, "local") + ":" + old.ID
		}
		r.Chats[old.Slot] = &old
		for _, c := range r.chats() { // copies were made of what it was, but for one made while the answer was on its way
			if c.From == source && (c.File == "" || parentOf(c, c.ID) != m.Thread.ID) {
				c.From = &old
			}
		}
		source.Ref = r.refOf(source)
		source.ID, source.File, source.From, source.Cut = m.Thread.ID, r.recordOf(m.Thread.ID), nil, false
	}
}

// told hears a later answer about a conversation that was asked to be cleared.
func (r *Runner) told(lost ask, result json.RawMessage) {
	var now final
	if chat := r.chatOf(lost.thread); chat != nil && json.Unmarshal(result, &now) == nil && now.Thread.ID != "" && now.Thread.ID != chat.ID && slices.Contains(r.W.unsure, lost) {
		r.replied(lost, []byte(`{"thread":{"id":"`+now.Thread.ID+`"}}`))
	}
}

// learn finds out what became of requests whose answers never came.
func (r *Runner) learn() {
	for _, x := range slices.Clone(r.W.unsure) {
		chat := r.chatOf(x.thread)
		if chat == nil {
			continue
		}
		var now final
		switch {
		case x.method == "evener/session/delete" && r.recordOf(chat.ID) == "":
			r.replied(x, []byte(`{"deleted":["`+chat.ID+`"]}`))
		case (x.method == "thread/shutdown" || x.method == "evener/thread/forceStop") && chat.Daemon != nil && chat.Daemon.Exited:
			r.replied(x, []byte(`{}`))
		case x.method == "thread/clear" && r.ask("thread/read", map[string]any{"ref": x.thread, "includeTurns": false}, &now) && now.Thread.ID != "" && now.Thread.ID != chat.ID:
			r.replied(x, []byte(`{"thread":{"id":"`+now.Thread.ID+`"}}`))
		case x.method == "thread/fork":
			for _, id := range r.copiesOf(chat.ID) {
				r.replied(x, []byte(`{"thread":{"id":"`+id+`"}}`))
			}
		}
	}
}

// copiesOf finds the saved copies of a session that nobody was told of.
func (r *Runner) copiesOf(id string) []string {
	var out []string
	for _, root := range r.W.roots() {
		found, _ := filepath.Glob(filepath.Join(root, "home/.local/state/evener/projects/*/sessions/*.meta.json"))
		for _, f := range found {
			var m struct {
				ID     string `json:"id"`
				Parent string `json:"parent_session_id"`
				Helper bool   `json:"is_subagent"`
			}
			b, _ := os.ReadFile(f)
			if json.Unmarshal(b, &m) == nil && m.Parent == id && !m.Helper && !slices.ContainsFunc(r.chats(), func(c *Chat) bool { return c.ID == m.ID }) {
				out = append(out, m.ID)
			}
		}
	}
	return out
}

// chatOf finds a conversation by its address.
func (r *Runner) chatOf(ref string) *Chat {
	for _, c := range r.chats() {
		if c.ID != "" && c.Gone == "" && r.refOf(c) == ref {
			return c
		}
	}
	return nil
}

// recordOf finds the record of a session, or "" if there is none yet.
func (r *Runner) recordOf(id string) string {
	for _, root := range r.W.roots() {
		if found, _ := filepath.Glob(filepath.Join(root, "home/.local/state/evener/projects/*/sessions", id+".transcript.jsonl")); len(found) > 0 {
			return found[0]
		}
	}
	return ""
}

// same identifies an entry in the record of a conversation and in that of its
// copy.
func (e Entry) same() string { return fmt.Sprint(e.At.UnixNano(), e.Kind, e.Text) }

// inherit marks the entries of a copy that come from its source. Once the
// source is deleted, they are those from before the copy was made.
func inherit(rec, source *Record) {
	if rec == nil {
		return
	}
	if source == nil {
		for i, e := range rec.Entries {
			rec.Entries[i].Old = e.At.Before(rec.Made)
		}
		return
	}
	has := map[string]bool{}
	for _, e := range source.Entries {
		has[e.same()] = true
	}
	for i, e := range rec.Entries {
		rec.Entries[i].Old = has[e.same()]
	}
}

// checkCopy compares a copy with what it was made of: it begins with the same
// entries, and has the messages that came before the point.
func (r *Runner) checkCopy(c *Chat, rec, source *Record) {
	if rec == nil || source == nil {
		return
	}
	whole := c.copying.before == ""
	for i, e := range rec.Entries {
		if !e.Old {
			break
		}
		if i >= len(source.Entries) || source.Entries[i].same() != e.same() {
			r.W.fault("order", fmt.Sprintf("chat %d is a copy of chat %d, but entry %d differs", c.Slot, c.From.Slot, e.Seq))
			return
		}
	}
	var want, got []string
	for _, e := range source.Entries {
		if e.Kind == "USER_INPUT" {
			if whole {
				if e.At.After(Epoch.Add(c.copying.made - 2*time.Second)) {
					break
				}
			} else if slices.Contains(markersIn(e.Text), c.copying.before) {
				break
			}
			want = append(want, markersIn(e.Text)...)
		}
	}
	for _, e := range rec.Entries {
		if e.Old && e.Kind == "USER_INPUT" && (len(got) < len(want) || !whole) {
			got = append(got, markersIn(e.Text)...)
		}
	}
	if d := diff(want, got); d != "" {
		r.W.fault("disagree", fmt.Sprintf("chat %d is a copy of chat %d: %s\n before the point %v\n in the copy %v", c.Slot, c.From.Slot, d, want, got))
	}
}

// undone finds conversations that are what they were before a Clear again. What
// follows from that in one of them is no other fault.
func (r *Runner) undone() {
	for _, old := range r.chats() {
		c := r.Chats[old.Of]
		if old.Gone != "cleared" || c == nil || c.Gone != "" {
			continue
		}
		var now final
		if !r.ask("thread/read", map[string]any{"ref": r.refOf(c), "includeTurns": false}, &now) || now.Thread.ID != old.ID {
			continue
		}
		r.W.fault("disagree", fmt.Sprintf("chat %d is again what it was before the Clear at %v", c.Slot, old.Born))
		old.ID, c.ID = c.ID, old.ID
		old.File, c.File = c.File, old.File
		old.From, c.From = c.From, old.From
		old.Cut, c.Cut = c.Cut, old.Cut
		c.undone = true
		for _, x := range r.chats() {
			if x.From == old {
				x.From = c
			}
		}
	}
}

// checkCleared looks at what the model was told in a conversation that began
// afresh: nothing of what was said before.
func (r *Runner) checkCleared(old *Chat, rec *Record) {
	now := r.Chats[old.Of]
	said := map[string]bool{}
	for _, e := range rec.entries() {
		if e.Kind == "USER_INPUT" || e.Kind == "STEERING" {
			for _, m := range markersIn(e.Text) {
				said[m] = true
			}
		}
	}
	for _, x := range r.W.Provider.Calls {
		if x.Session != now.ID || x.Side {
			continue
		}
		for _, m := range x.Users {
			if said[m] {
				r.W.fault("misplaced", fmt.Sprintf("the model was shown message %s in chat %d, which had been cleared since", m, now.Slot))
				return
			}
		}
	}
}
