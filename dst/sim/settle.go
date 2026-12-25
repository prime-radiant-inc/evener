//go:build dst

package sim

import (
	"fmt"
	"slices"
	"time"
)

// activity counts what cannot go on forever once users stop acting.
func (r *Runner) activity() (n int, busy bool) {
	w := r.W
	n = w.saved + len(w.Provider.Calls) + len(w.Ran)
	if w.Provider.active > 0 {
		busy = true
	}
	for _, p := range w.K.Procs() {
		if name := base(p.Exe); name == "sh" || name == "bash" {
			busy = true
		}
	}
	return n, busy
}

// quiet runs until the installation has done nothing for calm, or limit has
// passed. Questions to the user are answered on the way.
func (r *Runner) quiet(calm, limit time.Duration) bool {
	w := r.W
	end := time.Now().Add(limit)
	last, since := -1, time.Now()
	for time.Now().Before(end) && !w.stopped() {
		n, busy := r.activity()
		if n != last || busy {
			last, since = n, time.Now()
		}
		if time.Since(since) >= calm {
			if !r.answerAll() {
				return true
			}
			since = time.Now()
		}
		w.Run(time.Second, nil)
	}
	return false
}

// answerAll answers every question some client shows. It reports whether
// there was one.
func (r *Runner) answerAll() bool {
	found := false
	for _, c := range r.W.Clients {
		if r.answer(c, 0) {
			found = true
			r.W.Run(500*time.Millisecond, nil)
		}
	}
	return found
}

// Settle ends the disturbances, brings everything back and lets the
// installation finish its work, as it must without further help.
func (r *Runner) Settle() {
	w := r.W
	w.K.Trace.Note("plan", "settle", "")
	r.heal()
	for _, p := range w.K.Procs() {
		p.CrashNever()
	}
	for w.Hub.Ending {
		w.Run(100*time.Millisecond, nil)
	}
	if w.Hub.Exited {
		r.Restarts++
		_ = w.StartHub()
	}
	for _, c := range w.Clients {
		if !c.Running() {
			_ = c.Start()
		}
	}
	w.Run(5*time.Second, nil)
	if r.vanished > 0 { // clients find out by their heartbeats
		w.Run(r.vanished+2*time.Minute-w.Now(), nil)
	}
	r.each(func(f *Feature) {
		if f.Settle != nil {
			f.Settle(r)
		}
	})
	r.retryFirst()
	r.settled()
	for _, c := range w.Clients {
		if c.Running() {
			r.returnToForm(c)
			r.pressAgain(c, true, "")
			r.pressAgain(c, false, "")
		}
	}
	r.settled()
	r.lookAtForms()
	r.returnToUnsent()
	if r.Plan.Wake {
		r.wake()
	}
	if slices.Contains(r.Plan.Uses, "manage") { // a session that was away when the note was written takes it now
		r.saveNotes()
		r.settled()
	}
	if len(r.spoils) > 0 {
		// Healthy work goes on beside what is damaged. What cannot be done
		// without the damaged file is given up after some minutes.
		r.checkWork(false)
		w.Run(7*time.Minute, nil)
	}
	r.listen(2 * time.Minute)
}

// retryFirst presses Retry in clients whose first connection failed, or ended
// before the hub had answered on it; that they do not retry by themselves is
// case C01.
func (r *Runner) retryFirst() {
	for _, c := range r.W.Clients {
		if v := c.Look(); v != nil && v.Phase == "closed" {
			r.W.known("C01", c.ID+" was started while the hub was away and waits for Retry")
			for range 10 { // the button comes up a moment after the connection is given up
				if taken, _ := r.act(c, map[string]any{"do": "press", "label": "Retry"}); taken {
					break
				}
				r.W.Run(time.Second, nil)
			}
			r.W.Run(2*time.Second, nil)
		}
	}
}

// returnToForm opens the new-session form of a client again when a session it
// started never appeared: the app keeps the draft of an unconfirmed start, and
// the form shows it. Pressing Start for it is what a person does there.
func (r *Runner) returnToForm(c *Client) {
	if v := c.Look(); v == nil || v.Starting != nil {
		return
	}
	for _, s := range r.Sent {
		if !s.starting || !s.Taken || s.Client != c.ID || s.Withdrawn != "" || c.Host.Kind == "web" && s.boot != c.Boot {
			continue
		}
		if !slices.ContainsFunc(r.chats(), func(x *Chat) bool { return x.Slot == s.Chat && x.ID != "" }) {
			r.act(c, map[string]any{"do": "start"})
			return
		}
	}
}

// returnToUnsent opens a conversation again in a client that wrote there and
// whose message no hub has. A phone cannot say by itself what became of a
// message whose answer was lost: it finds out when the conversation is opened.
func (r *Runner) returnToUnsent() {
	known, opened := r.accepted(), map[string]bool{}
	for _, s := range r.Sent {
		c := r.client(s.Client)
		at := fmt.Sprint(s.Client, " ", s.Chat)
		if _, there := known[s.Marker]; there || !s.Taken || s.Withdrawn != "" || s.starting || opened[at] || c == nil || !c.Running() {
			continue
		}
		opened[at] = true
		if i := slices.IndexFunc(r.chats(), func(x *Chat) bool { return x.Slot == s.Chat && x.ID != "" }); i >= 0 {
			r.act(c, map[string]any{"do": "open", "session": r.refOf(r.chats()[i])})
			r.W.Run(5*time.Second, nil)
		}
	}
	if len(opened) > 0 {
		r.settled()
	}
}

// lookAtForms remembers what still waits in the new-session forms: a start
// whose outcome the hub cannot tell stays there for a person to press again.
func (r *Runner) lookAtForms() {
	r.inForm = map[string]string{}
	for _, c := range r.W.Clients {
		if v := c.Look(); v != nil && v.Starting != nil {
			for _, m := range markersIn(v.Starting.Draft.Text) {
				r.inForm[m] = c.ID
			}
		}
	}
}

// wake sends one more message to every conversation whose daemon died, which
// starts it again and must finish what it had accepted.
func (r *Runner) wake() {
	for _, chat := range r.chats() {
		if chat.ID == "" || chat.Daemon == nil || !chat.Daemon.Exited {
			continue
		}
		c := r.W.Clients[int(r.Plan.Seed)%len(r.W.Clients)]
		r.act(c, map[string]any{"do": "open", "session": r.refOf(chat)})
		r.W.Run(2*time.Second, nil)
		s := Step{Do: "send", On: c.ID, Chat: chat.Slot, Text: fmt.Sprintf("m%d [say]", 900+chat.Slot)}
		r.W.K.Trace.Note("plan", "step", s.String())
		r.submit(c, s, map[string]any{"do": "send", "text": s.Text, "mode": "auto"})
		r.settled()
	}
}

func (r *Runner) settled() {
	if !r.quiet(20*time.Second, 5*time.Minute) && !r.W.stopped() {
		r.W.fault("busy", "still working 5 minutes after the last disturbance")
	}
	r.files.look()
}

// scrollUp loads the older part of a long conversation, page by page. A page
// may hold only rows that are not drawn, and an empty one ends the history, so
// it is stuck when several in turn show nothing new.
func (r *Runner) scrollUp(c *Client, chat *Chat) *ViewState {
	v := c.Look()
	barren := 0
	for range 30 {
		if v == nil || v.Open == nil || !v.Open.HasOlder {
			return v
		}
		had := len(v.Open.Rows)
		taken, why := r.act(c, map[string]any{"do": "load-older"})
		r.W.Run(time.Second, nil)
		if v = c.Look(); v == nil || v.Open == nil || len(v.Open.Rows) > had {
			barren = 0
		} else {
			barren++
		}
		if barren == 3 && v.Open.HasOlder {
			r.W.fault("stuck", fmt.Sprintf("%s cannot load the older part of chat %d above %d rows (%v %s)", c.ID, chat.Slot, had, taken, why))
			return v
		}
	}
	return v
}

// OpenEverywhere makes every client show the conversation and returns what
// each shows once it has settled.
func (r *Runner) OpenEverywhere(chat *Chat) map[string]*ViewState {
	out := map[string]*ViewState{}
	for _, c := range r.W.Clients {
		if taken, why := r.act(c, map[string]any{"do": "open", "session": r.refOf(chat)}); !taken {
			r.W.fault("open", fmt.Sprintf("%s cannot open chat %d: %s", c.ID, chat.Slot, why))
		}
	}
	r.W.Run(3*time.Second, nil)
	for _, c := range r.W.Clients {
		first := c.Look()
		v := r.scrollUp(c, chat)
		if first != nil && first.Open != nil && v != nil && v.Open != nil { // what waits is at the end, and a page draws only what is on its screen
			v.Open.Pending, v.Open.Questions = first.Open.Pending, first.Open.Questions
		}
		out[c.ID] = v
	}
	return out
}
