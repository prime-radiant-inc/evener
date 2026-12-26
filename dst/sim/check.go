//go:build dst

package sim

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"primeradiant.com/evener/dst/kernel"
)

// What must hold, whatever was killed, cut or slowed down.
//
//	lost        something a client took, or a model said, is nowhere
//	hidden      a daemon took a message over, but no client shows it
//	repeated    something is there twice, or ran twice
//	order       two things are in the wrong order
//	misplaced   a message is in another conversation
//	disagree    two clients, or a client and the record, show different things
//	stuck       the installation is idle but something claims to be working
//	unanswered  a saved message never reached the model
//	unheeded    something went on although the person had stopped it
//	broken      a process or client failed that nobody disturbed
//	rewritten   a saved record changed after it was written

var (
	answerMark = regexp.MustCompile(`<([md][0-9]+)\.([0-9]+)#([0-9]+)>`)
	callID     = regexp.MustCompile(`^call_([md][0-9]+)_([0-9]+)_([0-9]+)_([0-9]+)`)
)

// marks lists the model answers that an assistant entry came from: the marks
// in its text and in the ids of its tool calls.
func (e Entry) marks() []string {
	out := answerMark.FindAllString(e.Text, -1)
	for _, c := range e.Calls {
		if m := callID.FindStringSubmatch(c.ID); m != nil && !c.Result {
			if mark := fmt.Sprintf("<%s.%s#%s>", m[1], m[2], m[3]); !slices.Contains(out, mark) {
				out = append(out, mark)
			}
		}
	}
	return out
}

// markersIn lists the user messages that a text consists of.
func markersIn(text string) []string {
	var out []string
	for _, m := range message.FindAllStringSubmatch(report.ReplaceAllString(text, ""), -1) {
		out = append(out, m[1])
	}
	return out
}

// Check compares everything at the end of a settled run.
func (r *Runner) Check() {
	w := r.W
	r.identify()
	for i, e := range r.Ends {
		r.Ends[i].Session = cmp.Or(e.Session, e.chat.ID)
	}
	owner := map[string]int{} // which conversation a marker was sent to
	for _, s := range r.Sent {
		owner[s.Marker] = s.Chat
	}
	r.checkFiles()
	r.files.check(r)
	r.checkState()
	r.checkWire()
	r.checkPatience()
	r.checkTurndowns()
	r.checkLogs()
	r.gazes = nil // from here on the checks open and close things themselves
	// A timer may wake a conversation while the clients are looked at, or a
	// client may send what it kept: a phone tries again after half a minute.
	found, asked := len(w.Problems), len(w.Provider.Calls)
	r.complained = map[string]bool{}
	shown, views := r.look()
	for range 3 {
		if len(w.Provider.Calls) == asked && w.Provider.active == 0 || w.stopped() {
			break
		}
		// What only looking showed may have been too early. What happened has happened.
		early := slices.Clone(w.Problems[found:])
		w.Problems = append(w.Problems[:found], slices.DeleteFunc(early, func(p Problem) bool { return !p.heard })...)
		r.settled()
		found, asked = len(w.Problems), len(w.Provider.Calls)
		clear(r.complained)
		shown, views = r.look()
	}
	records := map[int]*Record{}
	for _, c := range r.chats() {
		if c.File == "" || c.Gone == "deleted" {
			continue
		}
		rec, err := r.record(c)
		if err != nil {
			w.fault("rewritten", fmt.Sprintf("chat %d: %v", c.Slot, err))
			continue
		}
		records[c.Slot] = rec
	}
	e := &Evidence{Records: records, Shown: shown, Views: views}
	r.checkRecords(records, owner)
	r.checkMessages(records, shown)
	r.checkAnswers(records)
	r.checkCommands(records)
	r.checkMemory()
	r.checkRequests(records)
	r.checkCutTurns(records)
	r.checkDeliveries(records)
	r.checkWork(true)
	r.checkInsistence()
	r.checkStops(records)
	r.checkLate()
	r.each(func(f *Feature) {
		if f.Check != nil {
			f.Check(r, e)
		}
	})
}

// record reads what is saved of a conversation now.
func (r *Runner) record(c *Chat) (*Record, error) {
	rec, err := ReadRecord(c.File)
	if err == nil && c.From != nil && c.From.File != "" {
		source, _ := ReadRecord(c.From.File)
		inherit(rec, source)
	}
	return rec, err
}

func (r *Runner) chats() []*Chat {
	var out []*Chat
	for _, c := range r.Chats {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b *Chat) int { return cmp.Compare(a.Slot, b.Slot) })
	return out
}

// justAsked reports whether the model was asked something a moment ago.
func (r *Runner) justAsked() bool {
	calls := r.W.Provider.Calls
	return len(calls) > 0 && time.Duration(calls[len(calls)-1].At)*time.Microsecond > r.W.Now()-5*time.Second
}

// look opens every conversation in every client and in one of each kind that
// has never been used, and compares what they show.
func (r *Runner) look() (map[int]map[string]*PaneState, map[int]map[string]*ViewState) {
	w := r.W
	if len(w.Clients) == 0 {
		return nil, nil
	}
	for _, c := range slices.Clone(w.Clients) {
		id := freshOf(c)
		if r.links[id] != nil {
			continue
		}
		r.links[id] = w.K.Net.NewLink(id, 20*time.Microsecond, 400*time.Microsecond)
		_ = w.NewClient(c.Host, id, id).Start()
	}
	w.Run(2*time.Second, nil)
	r.checkPages()
	accepted, all := r.accepted(), map[int]map[string]*ViewState{}
	out := map[int]map[string]*PaneState{}
	for _, c := range r.chats() {
		if c.ID == "" || c.Gone != "" {
			continue
		}
		out[c.Slot] = map[string]*PaneState{}
		fresh := map[string]*PaneState{}
		views := r.OpenEverywhere(c)
		if r.justAsked() { // a timer ran out, say
			r.quiet(5*time.Second, time.Minute)
			views = r.OpenEverywhere(c)
		}
		for _, x := range w.Clients {
			if v := views[x.ID]; v != nil && v.Open != nil {
				r.idleStops(x, v.Open.Pending)
			}
		}
		var rec *Record
		if c.File != "" {
			rec, _ = r.record(c)
		}
		all[c.Slot] = views
		order := slices.Clone(w.Clients)
		slices.Reverse(order) // the unused ones come first
		for _, x := range order {
			id, unused, outbox := x.ID, x.ID == freshOf(x), x.Host.Kind != "ios"
			v := views[id]
			if v == nil || v.Open == nil || v.Open.Ref != r.refOf(c) {
				w.fault("disagree", fmt.Sprintf("%s does not show chat %d after opening it", id, c.Slot))
				continue
			}
			p := v.Open
			out[c.Slot][id] = p
			if !v.Connected {
				w.fault("stuck", fmt.Sprintf("%s is not connected (%s)", id, v.Phase))
			}
			if p.Loading {
				w.fault("stuck", fmt.Sprintf("%s is still loading chat %d", id, c.Slot))
			}
			if p.Error != "" {
				w.fault("stuck", fmt.Sprintf("%s shows an error for chat %d: %s", id, c.Slot, p.Error))
			}
			if p.CanStop || p.Status == "active" || p.Status == "running" || p.Status == "working" {
				w.fault("stuck", fmt.Sprintf("%s shows chat %d as %s, but nothing is running", id, c.Slot, p.Status))
			}
			parked := r.parked(c)
			unsure := false
			for _, x := range p.Pending {
				unsure = unsure || x.State == "uncertain" && len(x.Controls) > 0
			}
			for _, x := range p.Pending {
				if x.State == "uncertain" && x.Text == "" && r.stopStays(id, c) {
					continue
				}
				if r.keptByForce(c, markersIn(x.Text)) {
					continue // it waits for a person to have the session go on
				}
				if x.State == "uncertain" && outbox && slices.Contains(x.Controls, "Retry") && (r.endedAfter(c, markerOf(x.Text), "stopped") || r.answerEnded(c, id, x.Text, "stopped")) {
					continue // docs/product/message-recovery.md: it had left when Stop was pressed, and only the person may send it again
				}
				if x.State == "uncertain" && r.versions.tellsServed(c) && !r.unknowable(id, markersIn(x.Text)) {
					what := fmt.Sprintf("%s: nobody finds out what became of message %q in chat %d", id, x.Text, c.Slot)
					w.fault("stuck", what)
				}
				if (x.State == "sending" || x.State == "waiting") && unsure {
					continue // it waits for the person to decide about the one before
				}
				if (c.Daemon == nil || c.Daemon.Exited) && slices.ContainsFunc(append(markersIn(x.Text), x.Text), func(m string) bool { return accepted[m] }) {
					continue // it runs when the session is resumed
				}
				if len(x.Controls) > 0 && r.cannotStart(c, markerOf(x.Text)) {
					continue // the client offers it until the session starts, and the person can take it back
				}
				if (x.State == "queued" || x.State == "held") && parked {
					continue // Stop holds it until the person writes again
				}
				if x.State == "held" && (r.stoppedAfter(c, markerOf(x.Text)) || r.answerEnded(c, id, x.Text, stopping...)) {
					continue // it had not left the device when Stop was pressed, and waits for the person to send it
				}
				if x.State == "sending" || x.State == "queued" || x.State == "waiting" || x.State == "held" {
					w.fault("stuck", fmt.Sprintf("%s: message %q in chat %d is %s for ever", id, x.Text, c.Slot, x.State))
				}
			}
			for _, x := range p.Rows {
				if x.Status == "running" || x.Status == "inProgress" || x.Status == "in_progress" {
					what := fmt.Sprintf("%s: row %q (%s) in chat %d is %s for ever", id, x.Text, x.Kind, c.Slot, x.Status)
					switch {
					case c.undone && !unused:
					default:
						w.fault("stuck", what)
					}
				}
			}
			if unused {
				fresh[id] = p
				r.compareRecord(c, rec, p)
				continue
			}
			f := fresh[freshOf(x)]
			if f == nil {
				continue
			}
			if c.undone && diffRows(f.Rows, p.Rows) != "" {
				continue
			}
			if p.Title != f.Title {
				w.fault("disagree", fmt.Sprintf("chat %d is called %q in a fresh client and %q in %s", c.Slot, f.Title, p.Title, id))
			}
			if d := diffRows(f.Rows, p.Rows); d != "" {
				w.fault("disagree", fmt.Sprintf("chat %d in a fresh client and in %s (%d and %d rows): %s", c.Slot, id, len(f.Rows), len(p.Rows), d))
			}
			var there []string
			for _, y := range slices.Concat(p.Rows, p.Pending) {
				there = append(there, markersIn(y.Text)...)
			}
			there = append(there, markersIn(p.Draft.Text)...)
			for _, y := range f.Pending {
				for _, m := range markersIn(y.Text) {
					if !slices.Contains(there, m) {
						w.fault("hidden", fmt.Sprintf("message %s of chat %d waits (%s) in a fresh client, but %s does not show it", m, c.Slot, y.State, id))
					}
				}
			}
		}
		r.survey(c, len(all) == 1)
	}
	r.compareLists(all)
	return out, all
}

// compareLists checks that the session list of every client says the same as
// that of a client that was never used. A phone shows no list beside an open
// conversation.
func (r *Runner) compareLists(all map[int]map[string]*ViewState) {
	said, waited := map[string]bool{}, false
	// The hub asks another machine for its titles only now and then, and the
	// clients were looked at one after the other.
	again := func(x *Client, same bool) string {
		if !waited {
			waited = true
			r.W.Run(30*time.Second, nil)
		}
		f := slices.IndexFunc(r.W.Clients, func(c *Client) bool { return c.ID == freshOf(x) })
		if f < 0 {
			return ""
		}
		v, w := x.Look(), r.W.Clients[f].Look()
		if v == nil || w == nil || len(v.Sessions) == 0 || len(w.Sessions) == 0 {
			return ""
		}
		return diff(r.listLines(w.Sessions, same), r.listLines(v.Sessions, same))
	}
	for _, c := range r.chats() {
		views := all[c.Slot]
		for _, x := range r.W.Clients {
			v, f := views[x.ID], views[freshOf(x)]
			if x.ID == freshOf(x) || v == nil || f == nil || len(f.Sessions) == 0 || len(v.Sessions) == 0 {
				continue
			}
			same := r.versions.alike(r.W.Clients, x.ID, freshOf(x)) // an older program may know nothing of unread
			d := diff(r.listLines(f.Sessions, same), r.listLines(v.Sessions, same))
			if d != "" && slices.ContainsFunc(r.chats(), func(c *Chat) bool { return c.Host != "" }) {
				d = again(x, same)
			}
			if d != "" && !said[x.ID+d] {
				said[x.ID+d] = true
				r.W.fault("disagree", fmt.Sprintf("session list of a fresh client and of %s: %s", x.ID, d))
			}
		}
	}
}

// keepsSeen reports whether the hub knows of all these sessions what somebody
// has read.
func (r *Runner) keepsSeen(list []Listed) bool {
	return !slices.ContainsFunc(list, func(x Listed) bool { return !r.knowsSeen(x.Ref) })
}

// knowsSeen reports whether the hub knows what somebody has read of a session.
// It does not in an older version, nor of a session without a daemon or of
// which no turn has ended: then every device goes by what it showed itself.
func (r *Runner) knowsSeen(ref string) bool {
	c := r.chatOf(ref)
	if hubs := r.versions.between(c); slices.Contains(hubs, "seen") || slices.Contains(hubs, "facts") {
		return false
	}
	if c == nil || c.File == "" || c.Daemon == nil || c.Daemon.Exited {
		return false
	}
	b, _ := os.ReadFile(c.File)
	return bytes.Contains(b, []byte(`"TURN_COMPLETION"`))
}

// freshOf names the client of the same kind that is used for the first time
// when everything has settled.
func freshOf(c *Client) string { return "fresh-" + c.Host.Kind }

func (r *Runner) listLines(list []Listed, unread bool) []string {
	var out []string
	for _, x := range list {
		out = append(out, fmt.Sprintf("%s|%s|%s|needsYou=%v|unread=%v", x.Ref, x.Title, x.Status, x.NeedsYou, unread && x.Unread && r.knowsSeen(x.Ref)))
	}
	return out
}

// diffRows compares two lists of rows. A body that only one side has loaded is
// no difference.
func diffRows(a, b []Row) string {
	partial, texts := map[string]bool{}, map[string]string{}
	for _, x := range append(slices.Clone(a), b...) {
		// Of a message over 16 KiB, a list of rows holds only the beginning,
		// and of a notification that long only its headings.
		y, both := texts[x.Key]
		if x.Partial || both && x.Kind == "steering" && max(len(x.Text), len(y)) > 16<<10 || both && max(len(x.Text), len(y)) > 16<<10 && (strings.HasPrefix(x.Text, y) || strings.HasPrefix(y, x.Text)) {
			partial[x.Key] = true
		}
		texts[x.Key] = x.Text
	}
	return diff(rowLines(a, partial), rowLines(b, partial))
}

func rowLines(rows []Row, partial map[string]bool) []string {
	var out []string
	for _, x := range rows {
		if partial[x.Key] {
			x.Output, x.Text = "", x.Text[:min(len(x.Text), 200)]
			if x.Kind == "steering" {
				x.Text = ""
			}
		}
		if x.Kind == "seenDivider" { // where this reader stopped reading
			continue
		}
		out = append(out, fmt.Sprintf("%s|%s|%s|%s|%s|%s|%v", x.Kind, x.Tool, x.Text, x.Status, x.Output, x.Error, x.Images))
	}
	return out
}

func diff(a, b []string) string {
	if slices.Equal(a, b) {
		return ""
	}
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	at := func(s []string) string {
		if i < len(s) {
			return fmt.Sprintf("%.200q", s[i])
		}
		return "nothing"
	}
	return fmt.Sprintf("row %d is %s and %s", i+1, at(a), at(b))
}

// previewed is how much of a long text a client has before its row is looked at.
const previewed = 512

// shownOf returns the part of a long text that a client shows, when that is
// only its beginning. Messages that were sent on together are one such text.
func shownOf(text string, rows []string) string {
	for _, row := range rows {
		if len(row) == previewed && len(text) > previewed && strings.HasPrefix(text, row) {
			return row
		}
	}
	return text
}

// compareRecord checks that a client shows the messages and answers of the
// saved record, in the record's order.
func (r *Runner) compareRecord(c *Chat, rec *Record, p *PaneState) {
	if rec == nil || p.HasOlder {
		return
	}
	delivered := map[string]bool{}
	for _, e := range rec.Entries {
		delivered[e.Said] = true
		for _, x := range e.Calls {
			if x.Result && !x.Failed { // a call that a crash cut off fails when the session goes on
				delivered[x.ID] = true
			}
		}
	}
	var saved, seen, begun []string
	for _, x := range p.Rows {
		switch x.Kind {
		case "user", "steering":
			seen = append(seen, markersIn(x.Text)...)
			begun = append(begun, x.Text)
		case "assistant":
			seen = append(seen, answerMark.FindAllString(x.Text, -1)...)
		}
	}
	for _, e := range rec.Entries {
		switch e.Kind {
		case "USER_INPUT", "STEERING":
			saved = append(saved, markersIn(shownOf(e.Text, begun))...)
		case "ASSISTANT":
			// What the model says counts as said once it is marked as given
			// to the person or the call that says it has its result. An older
			// version left no such mark, and a copy may have been taken right
			// between the words and the mark: then it may be shown, in its place.
			open := slices.ContainsFunc(e.Calls, func(x SavedCall) bool { return x.Name == "communicate" && !delivered[x.ID] })
			for _, m := range answerMark.FindAllString(e.Text, -1) {
				if !open || (e.Turn == "" || e.Old) && slices.Contains(seen, m) {
					saved = append(saved, m)
				}
			}
		}
	}
	if d := diff(saved, seen); d != "" {
		r.W.fault("disagree", fmt.Sprintf("chat %d on disk and in a fresh client: %s\n disk %v\n shown %v", c.Slot, d, saved, seen))
	}
}

// checkNumbers looks for entries that were numbered or written by two hands
// that did not know of each other.
func (r *Runner) checkNumbers(rec *Record, name string) {
	seq := -1
	for _, e := range rec.entries() {
		if e.Seq <= seq {
			r.W.fault("order", fmt.Sprintf("%s: entry %d follows entry %d on disk", name, e.Seq, seq))
		}
		seq = e.Seq
	}
}

func (r *Runner) checkRecords(records map[int]*Record, owner map[string]int) {
	w := r.W
	where := map[string]int{}
	for _, c := range r.chats() {
		rec := records[c.Slot]
		if rec == nil {
			continue
		}
		r.checkNumbers(rec, fmt.Sprintf("chat %d", c.Slot))
		for _, e := range rec.Entries {
			if e.Kind != "USER_INPUT" && e.Kind != "STEERING" || e.Old {
				continue
			}
			for _, m := range markersIn(e.Text) {
				if prev, ok := where[m]; ok {
					r.repeated(m, fmt.Sprintf("message %s is saved twice (chats %d and %d)", m, prev, c.Slot))
				}
				where[m] = c.Slot
				if o, ok := owner[m]; ok && o != c.Slot && o != c.Of {
					w.fault("misplaced", fmt.Sprintf("message %s for chat %d is saved in chat %d", m, o, c.Slot))
				}
			}
		}
	}
}

func (r *Runner) checkMessages(records map[int]*Record, shown map[int]map[string]*PaneState) {
	w := r.W
	saved := map[string]int{}
	book := map[string]int{}            // whose record it is in
	ended := map[string]time.Duration{} // when somebody cleared the conversation that holds the message; the one that goes on comes last
	for _, c := range r.chats() {
		if rec := records[c.Slot]; rec != nil {
			for i, e := range rec.Entries {
				if (e.Kind == "USER_INPUT" || e.Kind == "STEERING") && !e.Old {
					for _, m := range markersIn(e.Text) {
						saved[m], book[m], ended[m] = i+1, c.Slot, 1<<62
						if c.Gone == "cleared" {
							ended[m] = c.Born
						}
					}
				}
			}
		}
	}
	kept, offered := map[string]string{}, map[string][]string{}
	for m, id := range r.inForm {
		kept[m] = "in the new-session form of " + id
	}
	for _, chat := range r.chats() {
		for id, p := range shown[chat.Slot] {
			for _, x := range p.Pending {
				for _, m := range markersIn(x.Text) {
					kept[m] = x.State + " in " + id
					offered[id] = append(offered[id], m)
				}
			}
			for _, m := range markersIn(p.Draft.Text) {
				if !r.offered(chat, m) {
					kept[m] = "in the draft of " + id
					offered[id] = append(offered[id], m)
				}
			}
		}
	}
	// The message of an unconfirmed start stays in the new-session form, which has to be opened to show it.
	for _, s := range r.Sent {
		if c := r.client(s.Client); s.starting && s.Taken && saved[s.Marker] == 0 && kept[s.Marker] == "" && c.Host.Kind != "ios" && c.Running() {
			if taken, why := r.act(c, map[string]any{"do": "form"}); taken || why == "pending" {
				w.Run(time.Second, nil)
				if v := c.Look(); v != nil && v.Starting != nil {
					for _, m := range markersIn(v.Starting.Draft.Text) {
						kept[m] = "in the new-session form of " + c.ID
					}
				}
			}
		}
	}
	r.checkRefusals(kept)
	for _, s := range r.Sent { // sent anew, or taken back by the person
		if saved[s.Marker] != 0 || s.Withdrawn != "" {
			offered[s.Client] = append(offered[s.Client], s.Marker)
		}
	}
	r.checkStale(offered)
	if r.Plan.Name != "" && !r.Plan.Drawn && !slices.ContainsFunc(r.Sent, func(s *Submission) bool { return s.Taken }) {
		w.fault("harness", "no message of this plan was taken, so it shows nothing")
	}
	type lane struct {
		client string
		chat   int
	}
	last := map[lane]*Submission{}
	later := func(a, b string) bool {
		if ended[a] != ended[b] {
			return ended[a] > ended[b]
		}
		return book[a] == book[b] && saved[a] > saved[b]
	}
	accepted := r.accepted()
	for _, s := range r.Sent {
		if c := r.Chats[s.Chat]; c != nil && (c.Gone == "deleted" || c.undone) {
			continue
		}
		if s.Taken && s.Withdrawn == "" && saved[s.Marker] == 0 && kept[s.Marker] == "" && accepted[s.Marker] {
			w.fault("hidden", fmt.Sprintf("message %s of %s waits in the journal of chat %d, but no client shows it", s.Marker, s.Client, s.Chat))
		} else if b := r.askedBack(s.Marker); s.Taken && s.Withdrawn == "" && (b == nil || b.stays) && saved[s.Marker] == 0 && kept[s.Marker] == "" {
			w.fault("lost", fmt.Sprintf("message %s, taken by %s for chat %d, is neither saved nor shown", s.Marker, s.Client, s.Chat))
		}
		if c := r.Chats[s.Chat]; s.Taken && s.Withdrawn == "" && saved[s.Marker] == 0 && accepted[s.Marker] && c != nil && c.Daemon != nil && !c.Daemon.Exited && s.At-5e6 > r.leftAt(c) && !r.clearedSince(c, s.At) {
			w.fault("stuck", fmt.Sprintf("message %s of %s waits in chat %d for ever, though nothing runs there and nobody pressed Stop", s.Marker, s.Client, s.Chat))
		}
		if s.Mode == "" && s.Taken && saved[s.Marker] != 0 && !s.again {
			k := lane{s.Client, s.Chat}
			if p := last[k]; p != nil && p.done <= s.At && later(p.Marker, s.Marker) && !r.stoppedBetween(s.Chat, p.At, s.At) {
				w.fault("order", fmt.Sprintf("%s sent %s before %s in chat %d, but they are saved the other way round", s.Client, p.Marker, s.Marker, s.Chat))
			}
			last[k] = s
		}
	}
}

// stoppedBetween reports whether a Stop took hold in between. Stop holds what
// waits, and the next message goes first.
func (r *Runner) stoppedBetween(chat int, from, to int64) bool {
	c := r.Chats[chat]
	return c != nil && slices.ContainsFunc(r.Ends, func(e End) bool {
		return e.Session == c.ID && e.Why == "stopped" && e.At <= to && r.heededAt(e) >= from
	})
}

// stoppedAfter reports whether somebody pressed Stop, or ended the session, after a
// message was written.
func (r *Runner) stoppedAfter(c *Chat, marker string) bool {
	return r.endedAfter(c, marker, stopping...)
}

func (r *Runner) endedAfter(c *Chat, marker string, whys ...string) bool {
	return slices.ContainsFunc(r.Sent, func(s *Submission) bool { return s.Marker == marker && r.endedBy(c, s.At, whys...) })
}

// answerEnded reports the same of an answer that a client holds. The question
// may be much older than its answer.
func (r *Runner) answerEnded(c *Chat, client, text string, whys ...string) bool {
	return slices.ContainsFunc(r.picked, func(a pickedAnswer) bool {
		return a.client == client && a.ref == r.refOf(c) && strings.HasPrefix(text, "[answers]\n1. ["+a.header+"]") && r.endedBy(c, a.at, whys...)
	})
}

// stopping is how a person ends what a session does.
var stopping = []string{"stopped", "closed", "ended"}

func (r *Runner) endedBy(c *Chat, from int64, whys ...string) bool {
	return slices.ContainsFunc(r.Ends, func(e End) bool {
		return e.Session == c.ID && slices.Contains(whys, e.Why) && e.At >= from
	})
}

// parked reports whether the daemon of a session holds what waits because
// somebody pressed Stop.
func (r *Runner) parked(c *Chat) bool {
	for _, root := range r.W.roots() {
		files, _ := filepath.Glob(filepath.Join(root, "home/.local/state/evener/projects/*/mutations", c.ID+".json"))
		for _, f := range files {
			var j struct {
				Queue    bool `json:"queue_held"`
				Steering bool `json:"steering_held"`
			}
			if b, err := os.ReadFile(f); err == nil && json.Unmarshal(b, &j) == nil && (j.Queue || j.Steering) {
				return true
			}
		}
	}
	return false
}

// leftAt returns when a person last stopped the conversation or shut it down,
// or tried to: a Stop that finds no program holds what waits as well.
func (r *Runner) leftAt(c *Chat) int64 {
	last := int64(math.MinInt64)
	for _, e := range r.Ends {
		if e.Session == c.ID && (e.Why == "stopped" || e.Why == "ended") {
			last = max(last, e.At)
		}
	}
	for _, x := range r.W.errands {
		if x.stop && strings.HasSuffix(x.thread, c.ID) {
			last = max(last, x.asked)
		}
	}
	for _, h := range r.W.heeded { // it can reach the daemon late
		if strings.HasSuffix(h.thread, c.ID) {
			last = max(last, h.at)
		}
	}
	return last
}

// endedBetween reports whether anybody stopped the conversation, or its daemon
// ended, between two moments.
func (r *Runner) endedBetween(c *Chat, from, to int64) bool {
	return slices.ContainsFunc(r.Ends, func(e End) bool {
		if e.Session != c.ID {
			return false
		}
		done := r.heededAt(e) // a Stop can reach the daemon late
		return e.At >= from && e.At <= to || e.Why == "stopped" && done >= from && done < to
	})
}

// clearedSince reports whether a conversation was cleared after some moment.
// What waited in it then went with it.
func (r *Runner) clearedSince(c *Chat, from int64) bool {
	return slices.ContainsFunc(r.chats(), func(old *Chat) bool {
		return old.Gone == "cleared" && old.Of == c.Slot && old.Born.Microseconds() >= from
	})
}

// accepted returns the messages that daemons have taken over but not finished,
// by marker and by text: an answer to a question has no marker.
func (r *Runner) accepted() map[string]bool {
	out := map[string]bool{}
	r.journals(func(_, state, text string) {
		for _, m := range append(markersIn(text), text) {
			out[m] = out[m] || state != "terminal"
		}
	})
	return out
}

// journals goes through the messages that daemons took over.
func (r *Runner) journals(each func(session, state, text string)) {
	var files []string
	for _, root := range r.W.roots() {
		some, _ := filepath.Glob(filepath.Join(root, "home/.local/state/evener/projects/*/mutations/*.json"))
		files = append(files, some...)
	}
	for _, f := range files {
		var j struct {
			Journal map[string]struct {
				State   string `json:"operation_state"`
				Payload struct {
					Input []struct {
						Text string `json:"text"`
					} `json:"input"`
				} `json:"payload"`
			} `json:"journal"`
			Pending map[string]struct { // holds the text also of a queued message that was turned into a steer
				Input []struct {
					Text string `json:"text"`
				} `json:"input"`
			} `json:"pending_executions"`
		}
		b, err := os.ReadFile(f)
		if err != nil || json.Unmarshal(b, &j) != nil {
			continue
		}
		session := strings.TrimSuffix(filepath.Base(f), ".json")
		for _, e := range j.Journal {
			for _, x := range e.Payload.Input {
				each(session, e.State, x.Text)
			}
		}
		for _, e := range j.Pending {
			for _, x := range e.Input {
				each(session, "pending", x.Text)
			}
		}
	}
}

// identify finds the conversations of which nothing could be saved but that a
// daemon had their first message.
func (r *Runner) identify() {
	r.journals(func(session, _, text string) {
		for _, c := range r.Chats {
			if c.ID == "" && strings.HasPrefix(text, c.First+" [") {
				c.ID = session
			}
		}
	})
}

// checkAnswers compares what the model said with what was saved.
func (r *Runner) checkAnswers(records map[int]*Record) {
	w := r.W
	count := map[string]int{}
	failed := map[string]bool{} // messages whose turn is saved as failed
	for _, c := range r.chats() {
		rec := records[c.Slot]
		if rec == nil {
			continue
		}
		final := ""       // the turn that has given its last answer
		var from []string // messages a copy has from its source
		for _, e := range rec.Entries {
			if e.Old && e.Kind == "USER_INPUT" {
				from = append(from, markersIn(e.Text)...)
			}
			switch {
			case e.Kind == "USER_INPUT" || e.Kind == "STEERING":
				final = ""
			case e.Kind == "COMMUNICATE" && e.Final:
				final = e.Turn
			case e.Kind == "ASSISTANT" && final != "" && e.Turn == final:
				w.fault("repeated", fmt.Sprintf("chat %d answered in %s, and then again: %v", c.Slot, e.Turn, e.marks()))
				final = ""
			}
		}
		results := map[string]int{}
		calls := map[string]bool{}
		broken := map[string]bool{} // turns that ended before all tools had
		for _, e := range rec.Entries {
			if e.Broken != "failed" || e.Old {
				continue
			}
			for _, x := range rec.Entries {
				if x.Turn == e.Turn && (x.Kind == "USER_INPUT" || x.Kind == "STEERING") {
					for _, m := range markersIn(x.Text) {
						failed[m] = true
					}
				}
			}
		}
		for _, e := range rec.Entries {
			if e.Kind == "ASSISTANT" && !e.Old {
				for _, m := range e.marks() {
					if count[m] > 0 && slices.ContainsFunc(from, func(x string) bool { return strings.HasPrefix(m, "<"+x+".") }) {
						continue // the copy answers for itself what its source had left open
					}
					count[m]++
				}
			}
			broken[e.Turn] = broken[e.Turn] || e.Broken != ""
			for _, x := range e.Calls {
				if x.Result {
					results[x.ID]++
				} else {
					if calls[x.ID] {
						w.fault("repeated", fmt.Sprintf("tool call %s is saved twice in chat %d", x.ID, c.Slot))
					}
					calls[x.ID] = true
				}
			}
		}
		for i, e := range rec.Entries {
			end := w.Now() // the results are saved before the next answer
			if j := slices.IndexFunc(rec.Entries[i+1:], func(x Entry) bool { return x.Kind == "ASSISTANT" }); j >= 0 {
				end = rec.Entries[i+1+j].At.Sub(Epoch)
			}
			for _, x := range e.Calls {
				if x.Result {
					continue
				}
				if n := results[x.ID]; n == 0 && r.diedUnsaved(c.ID, e.At.Sub(Epoch), end) {
					w.known("a daemon died while its disk took nothing", fmt.Sprintf("the result of tool call %s (%s) in chat %d is lost", x.ID, x.Name, c.Slot))
				} else if n != 1 && !(n == 0 && (c.Daemon == nil || c.Daemon.Exited || broken[e.Turn] || c.Cut)) { // resuming the session settles it
					kind := "lost"
					if n > 1 {
						kind = "repeated"
					}
					w.fault(kind, fmt.Sprintf("tool call %s (%s) in chat %d has %d results", x.ID, x.Name, c.Slot, n))
				}
			}
		}
	}
	for m, n := range count {
		if n > 1 {
			w.fault("repeated", fmt.Sprintf("answer %s is saved %d times", m, n))
		}
	}
	for _, c := range w.Provider.Calls {
		if c.Side || !c.Done || c.Marker == "" || c.Marker[0] != 'm' || count[AnswerMark(c)] > 0 || r.disturbed(c) || r.deleted(c.Session) {
			continue
		}
		what := fmt.Sprintf("answer %s, given at %.3fs, is not saved", AnswerMark(c), float64(c.At)/1e6)
		if r.diedUnsaved(c.Session, time.Duration(c.At)*time.Microsecond, time.Duration(c.Ended)*time.Microsecond+time.Second) {
			w.known("a daemon died while its disk took nothing", what)
			continue
		}
		ended := time.Duration(c.Ended) * time.Microsecond
		if w.hadBadDisk(ended, ended+time.Second) {
			if slices.ContainsFunc(w.Provider.Calls, func(x *Call) bool {
				return x.Session == c.Session && x.Marker == c.Marker && x.Round == c.Round && x.Try > c.Try
			}) {
				w.known("asked again as the disk took nothing", what)
				continue
			}
			if failed[c.Marker] {
				w.known("a turn failed as the disk took nothing", what)
				continue
			}
		}
		if r.cutInTurn(c) {
			w.known("between syncs", what)
			continue
		}
		if at := slices.IndexFunc(r.chats(), func(x *Chat) bool { return x.ID == c.Session }); at >= 0 && r.endedByDisk(records[r.chats()[at].Slot], c) {
			w.known("a full disk ended a turn that no message had begun", what)
			continue
		}
		w.fault("lost", what)
	}
}

// cut is a moment when the power of a machine went; "" is the hub's own.
type cut struct {
	host string
	at   int64
}

// cutInTurn reports whether the power went while the turn of this answer was
// still going on, and before the daemon had to sync the answer. The end of a
// turn is synced at once.
func (r *Runner) cutInTurn(c *Call) bool {
	return c != nil && slices.ContainsFunc(r.cuts, func(e cut) bool {
		if !slices.ContainsFunc(r.chats(), func(chat *Chat) bool { return chat.ID == c.Session && chat.Host == e.host }) {
			return false
		}
		if e.at < c.At {
			return e.at >= c.At-underWay // the answer found nobody
		}
		if c.Done && e.at > c.Ended+(unsynced+tenth).Microseconds()+r.heldUp() {
			return false
		}
		return c.Did != "say" || slices.ContainsFunc(r.W.Provider.Calls, func(x *Call) bool {
			return x.Session == c.Session && x.Marker == c.Marker && x.Round > c.Round && x.At <= e.at
		})
	})
}

// underWay is how long a request outlives the daemon that sent it, in
// microseconds. The next daemon needs longer than that to start.
const underWay = 1e4

// tenth of a second is what a daemon may need to write an answer down.
const tenth = 100 * time.Millisecond

// roundOf finds the round of the model that a mark in a record comes from.
func (r *Runner) roundOf(session, mark string) *Call {
	name := strings.FieldsFunc(strings.TrimPrefix(mark, "call_"), func(c rune) bool { return c == '.' || c == '_' || c == '#' })
	i := slices.IndexFunc(r.W.Provider.Calls, func(c *Call) bool {
		return c.Session == session && c.Marker == name[0] && strconv.Itoa(c.Round) == name[1] && !c.Side
	})
	if i < 0 {
		return nil
	}
	return r.W.Provider.Calls[i]
}

// askedAgain reports whether a command ran twice because the power went in
// the turn of a person's message that it belongs to, itself or through a
// helper: the round that wanted it was not on the disk yet, and the model was
// asked for it again.
func (r *Runner) askedAgain(first, second *Execution) bool {
	calls := r.W.Provider.Calls
	return slices.ContainsFunc(calls, func(c *Call) bool {
		return c.Marker != "" && c.Marker[0] == 'm' && c.At <= first.At && r.cutInTurn(c) && slices.ContainsFunc(calls, func(x *Call) bool {
			return x.Session == c.Session && x.Marker == c.Marker && x.Round == c.Round && x.Try > c.Try && x.At > first.At && x.At <= second.At
		})
	})
}

// nextSave is the longest that a daemon waits before it tries a save again
// that failed.
const nextSave = 5 * time.Second

// diedUnsaved reports whether a fault of the disk that struck between two times
// lasted until the daemon of a session died, or until shortly before, so that
// what it could not save went with it.
func (r *Runner) diedUnsaved(session string, from, to time.Duration) bool {
	return slices.ContainsFunc(r.W.troubles, func(t *trouble) bool {
		return (t.what == "bad file" || t.what == "full disk") && t.to >= from && t.from <= to && slices.ContainsFunc(r.Ends, func(e End) bool {
			at := time.Duration(e.At) * time.Microsecond
			return e.Why == "died" && e.Session == session && at >= t.from && at <= t.to+nextSave
		})
	})
}

// endedByDisk reports whether the disk took nothing when an answer was to be
// saved, and its turn, which a notice had begun, is saved as one that failed.
// The daemon runs only the turn of a message again (endTurnCutByDisk).
func (r *Runner) endedByDisk(rec *Record, c *Call) bool {
	from, to := time.Duration(c.At)*time.Microsecond, time.Duration(c.Ended)*time.Microsecond+time.Second
	if rec == nil || !slices.ContainsFunc(r.W.troubles, func(t *trouble) bool { return t.what == "full disk" && t.to >= from && t.from <= to }) {
		return false
	}
	return slices.ContainsFunc(rec.Entries, func(end Entry) bool {
		at := end.At.Sub(Epoch)
		return end.Broken != "" && at >= from && at <= to && !slices.ContainsFunc(rec.Entries, func(e Entry) bool { return e.Turn == end.Turn && e.Kind == "USER_INPUT" })
	})
}

// heldUp is how long this run may keep a daemon from writing down an answer
// that it has, in microseconds.
func (r *Runner) heldUp() int64 {
	held := int64(0)
	if r.Plan.Lag > 0 {
		held = 4e6 // a goroutine may get no processor for that long
	}
	for _, s := range r.Plan.Steps { // a step that waits for a moment of the daemon can hold it there
		if s.When != nil && s.When.On == "daemon" {
			held = max(held, s.When.For*1000)
		}
	}
	return held
}

// disturbed reports whether the daemon that asked for this answer was killed
// or told to stop before it can be expected to have saved the answer.
func (r *Runner) disturbed(c *Call) bool {
	saving := 3e5 + r.heldUp()
	// The request may have come to the model long after its daemon's end.
	if at := c.from.Fell; !at.IsZero() && at.Sub(r.W.Start).Microseconds() <= c.Ended+saving {
		return true
	}
	for _, d := range r.Ends {
		if d.Why == "died" { // that of another daemon takes nothing from this one
			continue
		}
		from, until := c.At-underWay, d.At
		if d.Why == "stopped" { // pressed a moment before the model was asked, or carried out only now
			from -= 1e6
			if done := r.heededAt(d); done != math.MaxInt64 {
				until = max(until, done)
			}
		}
		saved := c.Ended + saving
		if d.Why == "unsynced" {
			saved = max(saved, c.Ended+unsynced.Microseconds())
		}
		if d.Session == c.Session && until >= from && d.At <= saved {
			return true
		}
	}
	return false
}

// cannotStart reports whether the hub still tries to start the session of a
// message and refuses the message until that works.
func (r *Runner) cannotStart(c *Chat, marker string) bool {
	return (c.Daemon == nil || c.Daemon.Exited) && slices.ContainsFunc(r.W.Refusals, func(x Refusal) bool {
		return x.Marker == marker && x.Info == "sessionUnavailable" && x.Outcome == "notAccepted" && x.Retry == "automatic" &&
			r.W.Now()-time.Duration(x.At)*time.Microsecond < time.Minute
	})
}

// setUpBefore reports whether a conversation was there before the settings of
// the plan, which then do not hold for it.
func (r *Runner) setUpBefore(session string) bool {
	return slices.ContainsFunc(r.chats(), func(c *Chat) bool { return c.ID == session && c.past })
}

// deleted reports whether a conversation was deleted.
func (r *Runner) deleted(session string) bool {
	return slices.ContainsFunc(r.chats(), func(c *Chat) bool { return c.ID == session && c.Gone == "deleted" })
}

// End is a moment when a conversation's daemon died or was told to stop.
type End struct {
	Session string
	At      int64
	Why     string
	chat    *Chat  // of a session whose id is not known yet
	by      string // the client whose person pressed Stop
}

func (r *Runner) checkCommands(records map[int]*Record) {
	seen := map[string]int{}
	first := map[string]*Execution{}
	for _, x := range r.W.Ran {
		seen[x.Mark]++
		if first[x.Mark] == nil {
			first[x.Mark] = x
		}
		if seen[x.Mark] == 2 {
			if r.askedAgain(first[x.Mark], x) {
				r.W.known("between syncs", fmt.Sprintf("command %s ran twice", x.Mark))
				continue
			}
			message, _, _ := strings.Cut(x.Mark, ".")
			r.repeated(message, fmt.Sprintf("command %s ran twice", x.Mark))
		}
	}
}

// repeated reports work that a message did twice. When the answer of an older
// hub to the first message of a session is lost, nobody can tell whether it
// arrived, and the person who presses Start again asks for another session.
func (r *Runner) repeated(message, what string) {
	if slices.ContainsFunc(r.Sent, func(x *Submission) bool { return x.Marker == message && x.blind && x.again }) {
		r.W.known("start at an older hub", what)
		return
	}
	r.W.fault("repeated", what)
}

// checkMemory reports a conversation in which the model was no longer shown
// the last message a person had written, after it had seen it once.
func (r *Runner) checkMemory() {
	seen := map[string][]string{} // by conversation: what the request before held
	for _, c := range r.W.Provider.Calls {
		if c.Side || len(c.Users) == 0 {
			continue
		}
		before := seen[c.Session]
		seen[c.Session] = c.Users
		if len(before) == 0 {
			continue
		}
		last := before[len(before)-1]
		if !slices.Contains(c.Users, last) && slices.Contains(before, c.Users[len(c.Users)-1]) {
			r.W.fault("forgotten", fmt.Sprintf("the model was asked about %s with %s left out, which it had seen (%s at %v)",
				c.Users[len(c.Users)-1], last, c.Session, time.Duration(c.At)*time.Microsecond))
		}
	}
}

// checkRequests checks what the model was shown: every message once, in the
// record's order, and every saved message at least once.
func (r *Runner) checkRequests(records map[int]*Record) {
	w := r.W
	asked := map[string]bool{}
	for _, c := range w.Provider.Calls {
		seen := map[string]bool{}
		for _, m := range c.Users {
			if seen[m] {
				w.fault("repeated", fmt.Sprintf("the model was shown message %s twice in one request at %.3fs", m, float64(c.At)/1e6))
			}
			seen[m] = true
			asked[m] = true
		}
	}
	for _, c := range r.chats() {
		rec := records[c.Slot]
		if rec == nil {
			continue
		}
		idle := !slices.ContainsFunc(w.Provider.Calls, func(x *Call) bool { return x.Session == c.ID && !x.Side })
		for i, e := range rec.Entries {
			if e.Kind != "USER_INPUT" && e.Kind != "STEERING" || e.Old { // what a copy took over is the business of its source
				continue
			}
			folded := slices.ContainsFunc(rec.Entries[i:], func(x Entry) bool { return x.Kind == "CHECKPOINT" || x.Kind == "SUMMARY" })
			for _, m := range markersIn(e.Text) {
				if (idle || folded) && r.past(m) { // the history goes to the model with the next message
					continue
				}
				if !asked[m] && !r.interrupted(c, e.At.Sub(Epoch)) {
					what := fmt.Sprintf("message %s in chat %d never reached the model", m, c.Slot)
					if at := e.At.Sub(Epoch); r.diedUnsaved(c.ID, at, at+time.Second) {
						w.known("a daemon died while its disk took nothing", what)
						continue
					}
					w.fault("unanswered", what)
				}
			}
		}
	}
}

// interrupted reports whether a conversation was stopped or lost its daemon at
// a time or later.
func (r *Runner) interrupted(c *Chat, from time.Duration) bool {
	at := from.Microseconds()
	return r.endedBy(c, at, "died", "unsynced") || slices.ContainsFunc(r.stops(c), func(s heeded) bool { return s.at >= at })
}

// checkFiles looks for leftovers that later runs would trip over.
func (r *Runner) checkFiles() {
	for _, root := range r.W.roots() {
		home := filepath.Join(root, "home/.local/state/evener")
		_ = filepath.WalkDir(home, func(path string, d os.DirEntry, err error) error {
			if err == nil && strings.Contains(d.Name(), ".corrupt") {
				r.W.fault("rewritten", "the product found a damaged file: "+strings.TrimPrefix(path, home))
			}
			return nil
		})
	}
}

// watchProcesses records process deaths. A process that nobody disturbed must
// not end with an error.
func (r *Runner) watchProcesses() {
	prev := r.W.K.OnExit
	r.W.K.OnExit = func(p *kernel.Proc) {
		if prev != nil {
			prev(p)
		}
		r.checkEnd(p)
		if p.WaitStatus != 0 && p.Label == "hub" {
			r.disturb("death")
			if p == r.W.Hub && p != r.stopping {
				r.later("start hub", restartPause, r.startHub)
			}
		}
		for _, c := range r.Chats {
			if c.Daemon == p || slices.Contains(c.daemons, p) {
				r.Ends = append(r.Ends, End{c.ID, p.Fell.Sub(r.W.Start).Microseconds(), "died", c, ""})
			}
		}
	}
}

// checkEnd reports a hub or daemon that gave up by itself, or a hub that ended
// though nobody had told it to. What it could not read excuses it.
func (r *Runner) checkEnd(p *kernel.Proc) {
	hub := isHub(p)
	if !hub && !serves(p) || p.Crashed || p.Told || p.WaitStatus&0x7f != 0 || p.WaitStatus == 0 && !hub {
		return
	}
	if r.W.hadBadDisk(max(time.Unix(0, p.Start).Sub(r.W.Start), r.W.Now()-10*time.Second), r.W.Now()) || slices.ContainsFunc(r.spoils, func(s spoiled) bool { return slices.Contains(p.Argv, s.chat.ID) }) {
		return
	}
	r.W.fault("broken", fmt.Sprintf("%s ended by itself with status %d: %s", p.Label, p.WaitStatus>>8, p.LastWord))
}
