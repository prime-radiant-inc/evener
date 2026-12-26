//go:build dst

package sim

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// scripted is the name under which a program takes part in a run.
const scripted = "program"

// program gives whole runs to what every plan does now and then, see foreign.
var _ = Register(&Feature{
	Name: "program",
	User: []Move{{45, func(g *generator, c int) (Step, bool) {
		if g.open[c] == 0 {
			return Step{}, false
		}
		return g.foreign(c), true
	}}},
})

// foreign has somebody use the installation through a program of their own that
// speaks the documented protocol. It looks at the record and not at whether a
// turn still runs, so it answers a question as soon as the question is there,
// and sends, steers and stops at moments when no app would offer that, also
// while a daemon that died is started again. A request without an answer it
// sends again under the same id, and sometimes one that had an answer.
func (g *generator) foreign(c int) Step {
	r, chat := g.r, g.open[c]
	first := r.pick("[ask] [say]", "[ask] [say]", "[run %d] [say]", "[say 4 %d]", "[run %d] [ask] [say]", "[wait %d]")
	if strings.Contains(first, "%d") {
		first = fmt.Sprintf(first, r.in(5, 700))
	}
	say := func(on, mode, text string, w *When) {
		g.marker++
		g.last, g.lastBy = chat, c
		g.p.Steps = append(g.p.Steps, Step{At: g.at, Do: "send", On: on, Chat: chat, Mode: mode, Text: fmt.Sprintf("m%d %s", g.marker, text), When: w})
	}
	dies := r.one(25)
	if dies { // work that goes on for a while after the restart
		first = fmt.Sprintf("[wait %d] [say]", r.in(500, 6000))
	}
	say(g.p.Clients[c].ID, "", first, nil)
	if dies { // the program goes on as if nothing had happened, and meets the turn that was taken up again
		g.at += int64(r.in(300, 3000))
		g.p.Steps = append(g.p.Steps, Step{At: g.at, Do: "kill", On: "daemon", Chat: chat})
		g.at += int64(r.in(0, 3000))
		say(scripted, r.pick("", "", "queue", "steer"), r.pick("[say]", "[run 50] [say]"), nil)
		last := g.p.Steps[len(g.p.Steps)-1]
		g.p.Steps = g.p.Steps[:len(g.p.Steps)-1]
		return last
	}
	if r.one(40) { // the next turn begins where this one ends
		g.at += int64(r.in(1, 150))
		say(g.p.Clients[c].ID, "queue", r.pick("[say]", "[ask] [say]"), nil)
	}
	from := "said"
	if strings.HasPrefix(first, "[run") && r.one(40) {
		from = "called"
	}
	w := g.brink(from)
	for range r.weighted([]int{0, 60, 30, 10}) {
		switch do := r.pick("answer", "answer", "send", "queue", "steer", "stop"); {
		case do == "answer" || do == "stop":
			g.p.Steps = append(g.p.Steps, Step{At: g.at, Do: do, On: scripted, Chat: chat, When: w})
		default:
			say(scripted, strings.TrimSuffix(do, "send"), r.pick("[say]", "[run 50] [say]"), w)
		}
		if s := &g.p.Steps[len(g.p.Steps)-1]; r.one(20) {
			s.N, s.For = 1, int64(r.in(0, 500))
		}
		w = nil
		g.at += int64(r.in(0, 40))
	}
	last := g.p.Steps[len(g.p.Steps)-1]
	g.p.Steps = g.p.Steps[:len(g.p.Steps)-1]
	return last
}

// program carries out a step of the program. With s.N it sends the request
// once more, s.For ms later.
func (r *Runner) program(s Step) {
	chat, w := r.Chats[s.Chat], r.W
	if chat == nil || chat.ID == "" || chat.Gone != "" {
		return
	}
	ref, method, text := r.refOf(chat), "turn/start", s.Text
	done, step := func(string) {}, r.step
	switch s.Do {
	case "send":
		if s.Mode != "" {
			method = "turn/" + s.Mode
		}
		x := &Submission{Marker: markerOf(s.Text), Client: "peer", Chat: s.Chat, Mode: s.Mode, At: w.Now().Microseconds(), text: s.Text, Why: "nobody answered"}
		r.Sent = append(r.Sent, x)
		done = func(outcome string) {
			x.Taken, x.Why, x.done = outcome == agreed, outcome, w.Now().Microseconds()
		}
	case "stop":
		method = "turn/interrupt"
		at := w.Now().Microseconds()
		r.asked = append(r.asked, End{chat.ID, at, "stopped", chat, ""})
		done = func(outcome string) {
			if outcome == agreed {
				r.Ends = append(r.Ends, End{chat.ID, at, "stopped", chat, ""})
			}
		}
	case "answer":
		w.Run(2*time.Second, func() bool { return w.put[ref] != nil })
		q := w.put[ref]
		if q == nil {
			return
		}
		delete(w.put, ref)
		text = "[answers]"
		for i, header := range q.headers {
			text += fmt.Sprintf("\n%d. [%s] → %q", i+1, header, "left")
		}
	default:
		return
	}
	r.scripts++
	params := map[string]any{"ref": ref, "expectedInstanceId": chat.ID, "clientMutationId": fmt.Sprintf("70726f67-7261-4d00-8000-%012d", r.scripts)}
	if method != "turn/interrupt" {
		params["input"] = []any{map[string]any{"type": "text", "text": text}}
		if s.Do != "answer" {
			params["input"] = inputOf(text)
		}
	}
	r.insist(method, params, func(outcome string) {
		step.did(outcome != refused || s.Do == "answer") // an answer that comes too late has met what it was sent to meet
		done(outcome)
	})
	if s.Do != "stop" && r.peer != nil {
		r.peer.wrote = append(r.peer.wrote, utterance{w.Now(), r.refOf(chat)})
	}
	if s.N > 0 {
		w.After(ms2(int(s.For)), func() { r.insist(method, params, func(string) {}) })
	}
}

// insist sends a request again until the hub has given a definite answer.
func (r *Runner) insist(method string, params map[string]any, done func(outcome string)) {
	r.call(method, params, func(outcome string, raw json.RawMessage) {
		var e struct {
			Data struct {
				Outcome string `json:"mutationOutcome"`
				Retry   string `json:"retryDisposition"`
			} `json:"data"`
		}
		if outcome == refused && raw != nil {
			_ = json.Unmarshal(raw, &e)
		}
		if open := outcome == unknown || outcome == refused && raw == nil || e.Data.Outcome == "unknown" || e.Data.Retry == "automatic"; open && !r.W.stopped() {
			r.W.After(time.Second, func() { r.insist(method, params, done) })
			return
		}
		done(outcome)
	})
}

// question is one that a record holds and nobody has answered yet.
type question struct {
	headers []string
}

// questioned notes the questions that a client was told are in a record.
func (w *World) questioned(data []byte) {
	var m struct {
		Params struct {
			Ref   string `json:"ref"`
			Items []struct {
				Type string `json:"type"`
				Tool string `json:"toolName"`
				Call string `json:"callId"`
				Args string `json:"argumentsJson"`
				Is   string `json:"status"`
			} `json:"items"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &m) != nil {
		return
	}
	for _, x := range m.Params.Items {
		switch {
		case x.Type == "userMessage":
			delete(w.put, m.Params.Ref)
		case x.Tool == "ask_user" && x.Is == "completed" && w.posed[x.Call] == nil: // before that the question is not put yet
			var args struct {
				Questions []struct {
					Header string `json:"header"`
				} `json:"questions"`
			}
			if json.Unmarshal([]byte(x.Args), &args) != nil || len(args.Questions) == 0 {
				continue
			}
			q := &question{}
			for _, one := range args.Questions {
				q.headers = append(q.headers, one.Header)
			}
			w.put[m.Params.Ref], w.posed[x.Call] = q, q
		}
	}
}
