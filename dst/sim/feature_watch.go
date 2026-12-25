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
			if rec == nil || c.Daemon == nil || r.stopPressed(c) || rec.asking() {
				continue
			}
			set, fired, asking := rec.timers(c.Daemon.Start)
			for _, id := range slices.Sorted(maps.Keys(fired)) {
				if n := fired[id]; n > 1 {
					r.W.fault("repeated", fmt.Sprintf("timer %s of chat %d went off %d times", id, c.Slot, n))
				}
			}
			for _, id := range slices.Sorted(maps.Keys(set)) {
				if fired[id] == 0 && !asking && !c.Daemon.Exited && time.Since(set[id]) > time.Minute {
					r.W.fault("lost", fmt.Sprintf("timer %s of chat %d never went off", id, c.Slot))
				}
			}
		}
	},
})

// timers lists the timers that the present daemon has set, with the time when
// each is due, and how often each went off. A question that waits for its
// answer holds back what would begin a turn.
func (rec *Record) timers(since int64) (set map[string]time.Time, fired map[string]int, asking bool) {
	set, fired = map[string]time.Time{}, map[string]int{}
	for _, x := range rec.Entries {
		asking = asking && x.Kind != "USER_INPUT"
		if x.Kind == "STEERING" {
			for _, m := range timerDue.FindAllStringSubmatch(x.Text, -1) {
				fired[m[1]]++
			}
		}
		for _, call := range x.Calls {
			asking = asking || call.Name == "ask_user"
			if m := timerSet.FindStringSubmatch(call.Text); call.Result && m != nil && x.At.UnixNano() > since {
				s, _ := strconv.Atoi(m[2])
				set[m[1]] = x.At.Add(time.Duration(s) * time.Second)
			}
			if m := timerOff.FindStringSubmatch(call.Text); call.Result && m != nil {
				delete(set, m[1])
			}
		}
	}
	return set, fired, asking
}

// awaitTimers waits for the timers that are still to go off, because a turn
// that one begins while the conversations are compared would make them differ.
func (r *Runner) awaitTimers() {
	last := time.Now()
	for _, c := range r.chats() {
		if c.File == "" || c.Daemon == nil || c.Daemon.Exited {
			continue
		}
		rec, err := ReadRecord(c.File)
		if err != nil {
			continue // reported with the records
		}
		set, fired, _ := rec.timers(c.Daemon.Start)
		for id, due := range set {
			if fired[id] == 0 && due.After(last) {
				last = due
			}
		}
	}
	if wait := time.Until(last); wait > 0 {
		r.W.Run(wait+time.Second, nil)
		r.settled()
	}
}
