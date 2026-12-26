//go:build dst

package sim

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var (
	anyJob   = regexp.MustCompile(`\bjob_[0-9A-Za-z]+_[0-9A-Za-z]+`)
	anyWatch = regexp.MustCompile(`\bwatch_[0-9][0-9A-Za-z]+`)
	timerSet = regexp.MustCompile(`watch_id (watch_[0-9A-Za-z]+) \S+ after ([0-9]+)s`)
	timerOff = regexp.MustCompile(`cleared \S+ watch_id (watch_[0-9A-Za-z]+)`)
	timerDue = regexp.MustCompile(`reason="after"[^>]* watch_id="(watch_[0-9A-Za-z]+)"`)
)

// timerLate is how long a timer may be overdue at the end of a run.
const timerLate = time.Minute

// watch: the model has itself told when a background command prints something,
// is still at work, or a time has passed.
var _ = Register(&Feature{
	Name:         "watch",
	ScriptWeight: 60,
	Script: func(g *generator) string {
		ticks := fmt.Sprintf("load job_watch] [ticks %d %d] [", g.r.in(1, 12), g.r.in(20, 3000))
		switch g.r.n(5) {
		case 0:
			return ticks + "spy 0"
		case 1:
			return ticks + "spy 1"
		case 2:
			return ticks + "spy 0] [spy 1] [unwatch"
		case 3:
			return fmt.Sprintf("load job_watch] [timer %d] [unwatch", g.r.in(60, 90))
		}
		return fmt.Sprintf("load job_watch] [timer %d] [timer %d", g.r.in(60, 70), g.r.in(60, 70))
	},
	Model: map[string]func(t *Round, d directive){
		"ticks": func(t *Round, d directive) { // a command that prints n lines, m ms apart
			var b strings.Builder
			fmt.Fprintf(&b, "mark %s", t.ID(0))
			for i := range max(d.n, 1) {
				fmt.Fprintf(&b, "; sleep %.3f; echo tick %d of %s", float64(d.m)/1000, i+1, t.ID(0))
			}
			t.Tool("shell", map[string]any{"mode": "background", "command": b.String()})
		},
		"spy": func(t *Round, d directive) { // on the last command, by its output or by the clock
			jobs := t.ids(anyJob)
			if len(jobs) == 0 {
				t.Text("nothing to watch")
				return
			}
			args := map[string]any{"operation": "create", "source": jobs[len(jobs)-1], "note": "V-" + t.ID(0)}
			if d.n == 0 {
				args["output_match"] = `tick \d+ of`
			} else {
				args["progress_interval_ms"] = 1000
			}
			t.Tool("job_watch", args)
		},
		"unwatch": func(t *Round, _ directive) {
			w := t.ids(anyWatch)
			if len(w) == 0 {
				t.Text("no watch")
				return
			}
			t.Tool("job_watch", map[string]any{"operation": "clear", "watch_id": w[len(w)-1]})
		},
	},
	Check: func(r *Runner, e *Evidence) {
		for _, c := range r.chats() {
			rec := e.Records[c.Slot]
			if rec == nil || c.Daemon == nil {
				continue
			}
			set, fired := c.timers(rec)
			held := r.stopPressed(c) || rec.asking() || c.Gone == "cleared" || c.Daemon.Exited
			asking := false // a question holds back what would begin a turn
			for _, x := range rec.Entries {
				asking = asking && x.Kind != "USER_INPUT"
				for _, call := range x.Calls {
					asking = asking || call.Name == "ask_user"
				}
			}
			for _, id := range slices.Sorted(maps.Keys(fired)) {
				if n := fired[id]; n > 1 {
					r.W.fault("repeated", fmt.Sprintf("timer %s of chat %d went off %d times", id, c.Slot, n))
				}
			}
			for _, id := range slices.Sorted(maps.Keys(set)) {
				if fired[id] == 0 && !asking && !held && time.Since(set[id]) > timerLate {
					r.W.fault("lost", fmt.Sprintf("timer %s of chat %d never went off", id, c.Slot))
				}
			}
		}
	},
})

// timers returns the timers that the present daemon was asked for, with the
// moment when each is due, and how often each timer of the record went off.
func (c *Chat) timers(rec *Record) (set map[string]time.Time, fired map[string]int) {
	set, fired = map[string]time.Time{}, map[string]int{}
	for _, x := range rec.Entries {
		if x.Kind == "STEERING" {
			for _, m := range timerDue.FindAllStringSubmatch(x.Text, -1) {
				fired[m[1]]++
			}
		}
		for _, call := range x.Calls {
			if m := timerSet.FindStringSubmatch(call.Text); call.Result && m != nil && x.At.UnixNano() > c.Daemon.Start {
				s, _ := strconv.Atoi(m[2])
				set[m[1]] = x.At.Add(time.Duration(s) * time.Second)
			}
			if m := timerOff.FindStringSubmatch(call.Text); call.Result && m != nil {
				delete(set, m[1])
			}
		}
	}
	return set, fired
}

// ring lets every timer go off that a session has set, and waits for the late
// ones until they count as lost. The records are read once, before the screens
// are compared with them, so nothing may begin a turn in between.
func (r *Runner) ring() {
	r.ringUntil(0)
	r.ringUntil(timerLate)
}

// ringUntil runs until the last timer that has not gone off is overdue by late.
func (r *Runner) ringUntil(late time.Duration) {
	var last time.Time
	for _, c := range r.chats() {
		if c.File == "" || c.Daemon == nil || c.Daemon.Exited {
			continue
		}
		rec, err := ReadRecord(c.File)
		if err != nil { // Check says so
			continue
		}
		set, fired := c.timers(rec)
		for id, due := range set {
			if fired[id] == 0 && due.After(last) {
				last = due
			}
		}
	}
	if wait := time.Until(last.Add(late)); wait > 0 {
		r.W.Run(wait+time.Second, nil)
		r.settled()
	}
}
