//go:build dst

package sim

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
	answerMark = regexp.MustCompile(`<([mdg][0-9]+)\.([0-9]+)#([0-9]+)>`)
	callID     = regexp.MustCompile(`^call_([mdg][0-9]+)_([0-9]+)_([0-9]+)_([0-9]+)`)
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
		if m[1][0] != 'g' { // a goal, of which the program reminds itself
			out = append(out, m[1])
		}
	}
	return out
}

// Check compares everything at the end of a settled run.
func (r *Runner) Check() {
	w := r.W
	owner := map[string]int{} // which conversation a marker was sent to
	for _, s := range r.Sent {
		owner[s.Marker] = s.Chat
	}
	records := map[int]*Record{}
	for _, c := range r.chats() {
		if c.File == "" {
			continue
		}
		rec, err := ReadRecord(c.File)
		if err != nil {
			w.fault("rewritten", fmt.Sprintf("chat %d: %v", c.Slot, err))
			continue
		}
		records[c.Slot] = rec
	}
	r.checkFiles()
	r.files.check()
	r.checkState()
	r.checkWire()
	r.checkLogs()
	e := &Evidence{Records: records}
	e.Shown, e.Views = r.look(records)
	shown := e.Shown
	r.checkRecords(records, owner)
	r.checkMessages(records, shown)
	r.checkAnswers(records)
	r.checkCommands(records)
	r.checkRequests(records)
	r.checkDeliveries(records)
	r.checkWork(true)
	r.checkStops()
	r.each(func(f *Feature) {
		if f.Check != nil {
			f.Check(r, e)
		}
	})
}

func (r *Runner) chats() []*Chat {
	var out []*Chat
	for _, c := range r.Chats {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b *Chat) int { return cmp.Compare(a.Slot, b.Slot) })
	return out
}

// look opens every conversation in every client and in one of each kind that
// has never been used, and compares what they show.
func (r *Runner) look(records map[int]*Record) (map[int]map[string]*PaneState, map[int]map[string]*ViewState) {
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
	accepted, all := r.accepted(), map[int]map[string]*ViewState{}
	out := map[int]map[string]*PaneState{}
	for _, c := range r.chats() {
		if c.ID == "" {
			continue
		}
		out[c.Slot] = map[string]*PaneState{}
		fresh := map[string]*PaneState{}
		views := r.OpenEverywhere(c)
		all[c.Slot] = views
		order := slices.Clone(w.Clients)
		slices.Reverse(order) // the unused ones come first
		for _, x := range order {
			id := x.ID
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
				if (x.State == "sending" || x.State == "waiting") && unsure {
					continue // it waits for the person to decide about the one before
				}
				if m := markersIn(x.Text); c.Daemon != nil && c.Daemon.Exited && len(m) > 0 && accepted[m[0]] {
					continue // it runs when the session is resumed
				}
				if (x.State == "queued" || x.State == "held") && parked {
					continue // Stop holds it until the person writes again
				}
				if x.State == "held" && slices.Contains(x.Controls, "Send now") {
					continue // Stop held it before it left, and the person decides
				}
				if x.State == "sending" || x.State == "queued" || x.State == "waiting" || x.State == "held" {
					w.fault("stuck", fmt.Sprintf("%s: message %q in chat %d is %s for ever", id, x.Text, c.Slot, x.State))
				}
			}
			for _, x := range p.Rows {
				if x.Status == "running" || x.Status == "inProgress" || x.Status == "in_progress" {
					if c.Cut {
						w.known("tool of an older version", fmt.Sprintf("%s: row %q in chat %d is %s for ever", id, x.Text, c.Slot, x.Status))
						continue
					}
					w.fault("stuck", fmt.Sprintf("%s: row %q (%s) in chat %d is %s for ever", id, x.Text, x.Kind, c.Slot, x.Status))
				}
			}
			if id == freshOf(x) {
				fresh[id] = p
				r.compareRecord(c, records[c.Slot], p)
				continue
			}
			f := fresh[freshOf(x)]
			if f == nil {
				continue
			}
			if p.Title != f.Title {
				w.fault("disagree", fmt.Sprintf("chat %d is called %q in a fresh client and %q in %s", c.Slot, f.Title, p.Title, id))
			}
			if d := diffRows(f.Rows, p.Rows); d != "" {
				w.fault("disagree", fmt.Sprintf("chat %d in a fresh client and in %s (%d and %d rows): %s", c.Slot, id, len(f.Rows), len(p.Rows), d))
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
	said := map[string]bool{}
	for _, c := range r.chats() {
		views := all[c.Slot]
		for _, x := range r.W.Clients {
			v, f := views[x.ID], views[freshOf(x)]
			if x.ID == freshOf(x) || v == nil || f == nil || len(f.Sessions) == 0 || len(v.Sessions) == 0 {
				continue
			}
			seen := r.keepsSeen(f.Sessions)
			want := listLines(f.Sessions, seen)
			if d := diff(want, listLines(v.Sessions, seen)); d != "" && !said[x.ID+d] {
				said[x.ID+d] = true
				r.W.fault("disagree", fmt.Sprintf("session list of a fresh client and of %s: %s", x.ID, d))
			}
		}
	}
}

// freshOf names the client of the same kind that is used for the first time
// when everything has settled.
func freshOf(c *Client) string { return "fresh-" + c.Host.Kind }

// keepsSeen reports whether the hub knows of all these sessions what somebody
// has read. It does not in an older version, nor of a session without a daemon
// or of which no turn has ended: then every device goes by what it showed itself.
func (r *Runner) keepsSeen(list []Listed) bool {
	if slices.Contains(r.lacks["hub"], "seen") {
		return false
	}
	ended := map[string]bool{}
	for _, c := range r.chats() {
		if c.File != "" && c.Daemon != nil && !c.Daemon.Exited {
			b, _ := os.ReadFile(c.File)
			ended[r.refOf(c)] = bytes.Contains(b, []byte(`"TURN_COMPLETION"`))
		}
	}
	return !slices.ContainsFunc(list, func(x Listed) bool { return !ended[x.Ref] })
}

// listLines writes the list out, with the marks of unread sessions if the hub
// keeps what was seen.
func listLines(list []Listed, seen bool) []string {
	var out []string
	for _, x := range list {
		x.Unread = x.Unread && seen
		out = append(out, fmt.Sprintf("%s|%s|%s|needsYou=%v|unread=%v", x.Ref, x.Title, x.Status, x.NeedsYou, x.Unread))
	}
	return out
}

// diffRows compares two lists of rows. A body that only one side has loaded is
// no difference.
func diffRows(a, b []Row) string {
	partial, texts := map[string]bool{}, map[string]string{}
	for _, x := range append(slices.Clone(a), b...) {
		// Of a message over 16 KiB, a list of rows holds only the beginning.
		y, both := texts[x.Key]
		if x.Partial || both && max(len(x.Text), len(y)) > 16<<10 && (strings.HasPrefix(x.Text, y) || strings.HasPrefix(y, x.Text)) {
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

// compareRecord checks that a client shows the messages and answers of the
// saved record, in the record's order.
func (r *Runner) compareRecord(c *Chat, rec *Record, p *PaneState) {
	if rec == nil || p.HasOlder {
		return
	}
	delivered, loose := map[string]bool{}, map[string]bool{}
	for _, e := range rec.Entries {
		delivered[e.Said] = true
		for _, x := range e.Calls {
			if x.Result && !x.Failed { // a call that a crash cut off is answered with an error, and the model speaks again
				delivered[x.ID] = true
			}
		}
	}
	var saved, seen []string
	for _, e := range rec.Entries {
		switch e.Kind {
		case "USER_INPUT", "STEERING":
			saved = append(saved, markersIn(e.Text)...)
		case "ASSISTANT":
			// What the model says counts as said once it is marked as given
			// to the person or the call that says it has its result. An older
			// version left no such mark, so both are right then.
			marks := answerMark.FindAllString(e.Text, -1)
			if !slices.ContainsFunc(e.Calls, func(x SavedCall) bool { return x.Name == "communicate" && !delivered[x.ID] }) {
				saved = append(saved, marks...)
			} else if e.Turn == "" {
				for _, m := range marks {
					loose[m] = true
				}
			}
		}
	}
	for _, x := range p.Rows {
		switch x.Kind {
		case "user", "steering":
			seen = append(seen, markersIn(x.Text)...)
		case "assistant":
			for _, m := range answerMark.FindAllString(x.Text, -1) {
				if !loose[m] {
					seen = append(seen, m)
				}
			}
		}
	}
	if d := diff(saved, seen); d != "" {
		r.W.fault("disagree", fmt.Sprintf("chat %d on disk and in a fresh client: %s\n disk %v\n shown %v", c.Slot, d, saved, seen))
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
		seq := -1
		for _, e := range rec.Entries {
			if e.Seq <= seq {
				w.fault("order", fmt.Sprintf("chat %d: entry %d follows entry %d on disk", c.Slot, e.Seq, seq))
			}
			seq = e.Seq
			if e.Kind != "USER_INPUT" && e.Kind != "STEERING" {
				continue
			}
			for _, m := range markersIn(e.Text) {
				if prev, ok := where[m]; ok {
					r.repeated(m, fmt.Sprintf("message %s is saved twice (chats %d and %d)", m, prev, c.Slot))
				}
				where[m] = c.Slot
				if o, ok := owner[m]; ok && o != c.Slot {
					w.fault("misplaced", fmt.Sprintf("message %s for chat %d is saved in chat %d", m, o, c.Slot))
				}
			}
		}
	}
}

func (r *Runner) checkMessages(records map[int]*Record, shown map[int]map[string]*PaneState) {
	w := r.W
	saved := map[string]int{}
	entry := map[string]Entry{}
	for _, c := range r.chats() {
		if rec := records[c.Slot]; rec != nil {
			for i, e := range rec.Entries {
				if e.Kind == "USER_INPUT" || e.Kind == "STEERING" {
					for _, m := range markersIn(e.Text) {
						saved[m], entry[m] = i+1, e
					}
				}
			}
		}
	}
	kept := map[string]string{}
	for m, id := range r.inForm {
		kept[m] = "in the new-session form of " + id
	}
	for _, chat := range r.chats() {
		for id, p := range shown[chat.Slot] {
			for _, x := range p.Pending {
				for _, m := range markersIn(x.Text) {
					kept[m] = x.State + " in " + id
				}
			}
			for _, m := range markersIn(p.Draft.Text) {
				kept[m] = "in the draft of " + id
			}
		}
	}
	r.checkRefusals(kept)
	if r.Plan.Name != "" && !slices.ContainsFunc(r.Sent, func(s *Submission) bool { return s.Taken }) {
		w.fault("harness", "no message of this plan was taken, so it shows nothing")
	}
	type lane struct {
		client string
		chat   int
	}
	last := map[lane]*Submission{}
	accepted := r.accepted()
	for _, s := range r.Sent {
		if s.Taken && s.Withdrawn == "" && saved[s.Marker] == 0 && kept[s.Marker] == "" && accepted[s.Marker] {
			w.fault("hidden", fmt.Sprintf("message %s of %s waits in the journal of chat %d, but no client shows it", s.Marker, s.Client, s.Chat))
		} else if c := r.client(s.Client); s.starting && s.Taken && saved[s.Marker] == 0 && kept[s.Marker] == "" && c.Host.Kind == "web" && c.Boot != s.boot {
			w.known("C02", fmt.Sprintf("message %s was lost with the page of %s, which was starting a session with it", s.Marker, s.Client))
		} else if s.Taken && s.Withdrawn == "" && saved[s.Marker] == 0 && kept[s.Marker] == "" {
			w.fault("lost", fmt.Sprintf("message %s, taken by %s for chat %d, is neither saved nor shown", s.Marker, s.Client, s.Chat))
		}
		if s.Mode == "" && s.Taken && saved[s.Marker] != 0 && !s.again {
			k := lane{s.Client, s.Chat}
			if p := last[k]; p != nil && saved[p.Marker] > saved[s.Marker] && !r.stoppedBetween(s.Chat, p.At, s.At) {
				what := fmt.Sprintf("%s sent %s before %s in chat %d, but they are saved the other way round", s.Client, p.Marker, s.Marker, s.Chat)
				if a, b := entry[p.Marker], entry[s.Marker]; a.Kind == "STEERING" && b.Kind == "USER_INPUT" && a.Turn == b.Turn {
					// docs/product/session-input.md: pending steering rides in
					// the prompt of the next queued message, after its text.
					w.known("steering rides behind", what)
				} else {
					w.fault("order", what)
				}
			}
			last[k] = s
		}
	}
}

// stoppedBetween reports whether somebody pressed Stop in between. Stop holds
// what waits, and the next message goes first.
func (r *Runner) stoppedBetween(chat int, from, to int64) bool {
	c := r.Chats[chat]
	return c != nil && slices.ContainsFunc(r.Ends, func(e End) bool { return e.Session == c.ID && e.Why == "stopped" && e.At >= from && e.At <= to })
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

// accepted returns the messages that daemons have taken over but not finished.
func (r *Runner) accepted() map[string]bool {
	out := map[string]bool{}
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
		for _, e := range j.Journal {
			for _, x := range e.Payload.Input {
				for _, m := range markersIn(x.Text) {
					out[m] = out[m] || e.State != "terminal"
				}
			}
		}
		for _, e := range j.Pending {
			for _, x := range e.Input {
				for _, m := range markersIn(x.Text) {
					out[m] = true
				}
			}
		}
	}
	return out
}

// checkAnswers compares what the model said with what was saved.
func (r *Runner) checkAnswers(records map[int]*Record) {
	w := r.W
	count := map[string]int{}
	interrupted := map[string]bool{} // messages whose turn is saved as stopped
	for _, c := range r.chats() {
		rec := records[c.Slot]
		if rec == nil {
			continue
		}
		final := "" // the turn that has given its last answer
		for _, e := range rec.Entries {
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
		stops := map[string]bool{}  // turns that ended because a person stopped them
		for _, e := range rec.Entries {
			if e.Kind == "ASSISTANT" {
				for _, m := range e.marks() {
					count[m]++
				}
			}
			broken[e.Turn] = broken[e.Turn] || e.Broken != ""
			stops[e.Turn] = stops[e.Turn] || e.Broken == "interrupted"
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
		for _, e := range rec.Entries {
			if e.Kind == "USER_INPUT" || e.Kind == "STEERING" {
				for _, m := range markersIn(e.Text) {
					interrupted[m] = interrupted[m] || stops[e.Turn]
				}
			}
		}
		for i, e := range rec.Entries {
			end := w.Now() // until the next entry was saved
			if i+1 < len(rec.Entries) {
				end = rec.Entries[i+1].At.Sub(Epoch)
			}
			for _, x := range e.Calls {
				if x.Result {
					continue
				}
				if n := results[x.ID]; n == 0 && w.hadBadDisk(e.At.Sub(Epoch), end) {
					w.known("R01", fmt.Sprintf("the result of tool call %s (%s) in chat %d met a disk that took nothing", x.ID, x.Name, c.Slot))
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
		if c.Side || !c.Done || c.Marker == "" || c.Marker[0] != 'm' || count[AnswerMark(c)] > 0 || r.disturbed(c, interrupted[c.Marker]) {
			continue
		}
		what := fmt.Sprintf("answer %s, given at %.3fs, is not saved", AnswerMark(c), float64(c.At)/1e6)
		if w.hadBadDisk(time.Duration(c.At)*time.Microsecond, time.Duration(c.Ended)*time.Microsecond+time.Second) {
			w.known("R01", what)
			continue
		}
		w.fault("lost", what)
	}
}

// disturbed reports whether the daemon that asked for this answer was killed
// or told to stop before it can be expected to have saved the answer. A stop
// that the turn itself records may have been pressed long before the model was
// asked, because a slow disk held up both.
func (r *Runner) disturbed(c *Call, interrupted bool) bool {
	for _, d := range r.Ends {
		from := c.At
		if d.Why == "stopped" { // pressed a moment before the model was asked
			from -= 1e6
			if interrupted {
				from = 0
			}
		}
		if d.Session == c.Session && d.At >= from && d.At <= c.Ended+2e6 {
			return true
		}
	}
	return false
}

// End is a moment when a conversation's daemon died or was told to stop.
type End struct {
	Session string
	At      int64
	Why     string
	Client  string // who pressed Stop
}

func (r *Runner) checkCommands(records map[int]*Record) {
	seen := map[string]int{}
	for _, x := range r.W.Ran {
		seen[x.Mark]++
		if seen[x.Mark] == 2 {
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
		for _, e := range rec.Entries {
			if e.Kind != "USER_INPUT" && e.Kind != "STEERING" {
				continue
			}
			for _, m := range markersIn(e.Text) {
				if idle && r.past(m) { // the history goes to the model with the next message
					continue
				}
				if !asked[m] && !r.stoppedChat(c) {
					w.fault("unanswered", fmt.Sprintf("message %s in chat %d never reached the model", m, c.Slot))
				}
			}
		}
	}
}

func (r *Runner) stoppedChat(c *Chat) bool {
	for _, d := range r.Ends {
		if d.Session == c.ID {
			return true
		}
	}
	return false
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
		if p.WaitStatus != 0 && (p.Label == "hub" || strings.HasPrefix(p.Label, "daemon")) {
			r.disturb("death")
			if p == r.W.Hub && p != r.stopping {
				r.later("start hub", restartPause, r.startHub)
			}
		}
		for _, c := range r.Chats {
			if c.Daemon == p {
				r.Ends = append(r.Ends, End{c.ID, r.W.Now().Microseconds(), "died", ""})
			}
		}
	}
}
