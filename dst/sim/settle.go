//go:build dst

package sim

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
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
	found := len(r.W.Requests) > 0 && r.permitAll()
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
	r.settling = true
	r.heal()
	r.checkDues()
	for _, p := range w.K.Procs() {
		p.CrashNever()
		p.FailAt(nil)
	}
	for w.Hub.Ending || w.Hub == r.leaving && !w.Hub.Exited {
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
	r.reopenPhones()
	r.retryFirst()
	r.settled()
	for _, c := range w.Clients {
		if c.Running() {
			r.startAgain(c)
			r.pressAgain(c, true, "")
			r.pressAgain(c, false, "")
			for range 3 {
				if !r.retryPending(c, "uncertain") {
					break
				}
				r.W.Run(3*time.Second, nil)
			}
		}
	}
	r.settled()
	r.lookAtForms()
	r.returnToUnsent()
	if r.Plan.Wake {
		r.wake()
	}
	r.leaveNotes() // a session that was away when a note was written takes it now
	r.settled()
	if len(r.spoils) > 0 || r.without != "" {
		// Healthy work goes on beside what is damaged. What cannot be done
		// without the damaged file or the account is given up after some
		// minutes, for one helper after the other.
		if r.checkWork(false) {
			w.Run(time.Duration(min(max(r.stranded(), 1), 4))*6*time.Minute+time.Minute, nil)
		}
	}
	r.ring()
	if r.Plan.Seed%4 == 0 {
		r.listen(2 * time.Minute)
	}
	r.undone()
}

// reopenPhones closes and opens the Android apps that keep a message to
// themselves after their storage works again, or that go on complaining. Those that recovered by themselves stay as they are.
func (r *Runner) reopenPhones() {
	again := false
	for _, c := range r.W.Clients {
		if c.Host.Kind != "expo" || !slices.ContainsFunc(r.W.troubles, func(t *trouble) bool { return t.what == "storage" && t.client == c }) {
			continue
		}
		// What a daemon has taken only waits for its turn, whoever sent it.
		stuck := func(v *ViewState) bool {
			accepted := r.accepted()
			return v.Open != nil && slices.ContainsFunc(v.Open.Pending, func(x Row) bool {
				return (x.State == "sending" || x.State == "waiting") && !slices.ContainsFunc(markersIn(x.Text), func(m string) bool { return accepted[m] })
			})
		}
		v := c.Look()
		for range 7 { // the app tries to save and to connect again at least every 30 s
			if v == nil || len(v.Alerts) == 0 && !stuck(v) {
				break
			}
			r.W.Run(5*time.Second, nil)
			v = c.Look()
		}
		if v == nil {
			continue
		}
		kept := stuck(v)
		if kept {
			r.W.fault("stuck", c.ID+" keeps a message to itself since its storage failed")
		}
		if len(v.Alerts) > 0 {
			r.W.fault("stuck", c.ID+" goes on warning about its storage after that works again: "+strings.Join(v.Alerts, "; "))
		} else if !kept {
			continue
		}
		c.Stop(false)
		_ = c.Start()
		again = true
	}
	if again {
		r.W.Run(5*time.Second, nil)
	}
}

// startAgain goes back to the form of a conversation that never began: whoever
// left it while the client could not say whether the hub had heard finds the
// text there and presses Start again, also after the page or the app died.
func (r *Runner) startAgain(c *Client) {
	for _, s := range slices.Backward(r.Sent) {
		if s.Client != c.ID || !s.starting {
			continue
		}
		if chat := r.Chats[s.Chat]; s.Taken && s.Withdrawn == "" && c.Host.Kind != "ios" && chat != nil && chat.First == s.Marker && chat.ID == "" {
			if v := c.Look(); v != nil && v.Starting != nil {
				return // pressAgain does it
			}
			if taken, _ := r.act(c, map[string]any{"do": "start"}); taken {
				s.again = true
				r.W.Run(5*time.Second, nil)
			}
		}
		return
	}
}

// retryFirst presses Retry in clients that say they gave up their first
// connection; that they do not go on by themselves is case C01. A client that
// says it is connecting leaves its user waiting.
func (r *Runner) retryFirst() {
	for _, c := range r.W.Clients {
		if v := c.Look(); v != nil && !v.Connected && !c.joined && v.Phase == "closed" {
			r.W.known("C01", c.ID+" was started while the hub was away and waits for Retry")
			for range 12 { // the button shows up after a while
				taken, _ := r.act(c, map[string]any{"do": "press", "label": "Retry", "strip": true})
				r.W.Run(2*time.Second, nil)
				if taken {
					break
				}
			}
		} else if v != nil && !v.Connected && v.Path == "Hubs" { // it could not read which hubs it knows, and asks to be opened again
			c.Stop(false)
			_ = c.Start()
			r.W.Run(5*time.Second, nil)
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
// starts it again and must finish what it had accepted. The address of a cleared
// one belongs to its successor.
func (r *Runner) wake() {
	for _, chat := range r.chats() {
		if chat.ID == "" || chat.Gone != "" || chat.Daemon == nil || !chat.Daemon.Exited {
			continue
		}
		taken := r.oneMore(chat, 900+chat.Slot)
		for again := 0; !taken && again < 2 && !r.W.stopped(); again++ { // what the box still held went first
			r.W.Run(10*time.Second, nil)
			taken = r.oneMore(chat, 900+chat.Slot)
		}
		if !taken {
			x := r.Sent[len(r.Sent)-1]
			r.W.fault("refused", fmt.Sprintf("%s takes no message for chat %d though all is quiet: %s", x.Client, chat.Slot, x.Why))
		}
	}
}

// oneMore sends message n to a conversation when all is quiet, and waits for
// the end of what follows. It reports whether the client took the message.
func (r *Runner) oneMore(chat *Chat, n int) bool {
	c := r.W.Clients[int(r.Plan.Seed)%len(r.W.Clients)]
	r.act(c, map[string]any{"do": "open", "session": r.refOf(chat)})
	r.W.Run(2*time.Second, nil)
	s := Step{Do: "send", On: c.ID, Chat: chat.Slot, Text: fmt.Sprintf("m%d [say]", n)}
	r.W.K.Trace.Note("plan", "step", s.String())
	r.submit(c, s, map[string]any{"do": "send", "text": s.Text, "mode": "auto"})
	r.settled()
	return r.Sent[len(r.Sent)-1].Taken
}

// endless tells whether a goal was set that no work achieves. The daemon gives
// it up when its judge says so, which with a slow model takes long.
func (r *Runner) endless() bool {
	return slices.ContainsFunc(r.Plan.Steps, func(s Step) bool { return s.Do == "goal" && strings.Contains(s.Text, "[achieve 0]") })
}

func (r *Runner) settled() {
	limit := 5 * time.Minute
	if r.endless() {
		limit = time.Hour
	}
	if !r.quiet(20*time.Second, limit) && !r.W.stopped() {
		r.W.fault("busy", "still working 5 minutes after the last disturbance")
	}
	r.files.look()
}

// scrollUp loads the older part of a long conversation, page by page. A page
// may hold only rows that are not drawn, one asked for with an outdated cursor
// brings no rows but a fresh cursor, and an empty one ends the history. So it
// is stuck when several in turn show nothing new.
func (r *Runner) scrollUp(c *Client, chat *Chat) *ViewState {
	v := c.Look()
	barren := 0
	for range 30 {
		if v == nil || v.Open == nil || !v.Open.HasOlder {
			return v
		}
		had := v.Open.Rows
		taken, why := r.act(c, map[string]any{"do": "load-older"})
		for range 6 { // a cursor that has become stale costs the app another round
			r.W.Run(time.Second, nil)
			if v = c.Look(); v == nil || v.Open == nil || !v.Open.HasOlder || !reflect.DeepEqual(v.Open.Rows, had) {
				break
			}
		}
		if v == nil || v.Open == nil || !reflect.DeepEqual(v.Open.Rows, had) { // a page may only complete a row
			barren = 0
		} else {
			barren++
		}
		if barren == 3 && v.Open.HasOlder {
			r.W.fault("stuck", fmt.Sprintf("%s cannot load the older part of chat %d above %d rows (%v %s)", c.ID, chat.Slot, len(had), taken, why))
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
		end := r.atEnd(c, chat)
		v := r.scrollUp(c, chat)
		if end != nil && end.Open != nil && v != nil && v.Open != nil {
			v.Open.Pending, v.Open.Questions = end.Open.Pending, end.Open.Questions
		}
		out[c.ID] = v
	}
	return out
}

// atEnd returns what a client shows at the end of the conversation. What waits
// is there, and a web page draws only what is on its screen. Android draws the
// first messages that wait and counts the others, which open from there.
func (r *Runner) atEnd(c *Client, chat *Chat) *ViewState {
	if c.Host.Kind == "web" {
		if taken, why := r.act(c, map[string]any{"do": "latest"}); !taken {
			r.W.fault("stuck", fmt.Sprintf("%s cannot go to the end of chat %d: %s", c.ID, chat.Slot, why))
		}
	}
	v := c.Look()
	if v == nil || v.Open == nil || c.Host.Kind == "ios" { // the iPhone says how many more wait, and sends them with the ones it shows
		return v
	}
	if c.Host.Kind == "expo" && slices.ContainsFunc(v.Open.Pending, func(x Row) bool { return x.Unseen }) {
		if shown, _ := r.act(c, map[string]any{"do": "latest"}); shown {
			return v
		}
	}
	v.Open.Pending = slices.DeleteFunc(slices.Clone(v.Open.Pending), func(x Row) bool {
		if x.Unseen {
			r.W.fault("hidden", fmt.Sprintf("%s keeps the message %q in chat %d as %s, but does not show it at the end", c.ID, x.Text, chat.Slot, x.State))
		}
		return x.Unseen
	})
	return v
}
