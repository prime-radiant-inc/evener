//go:build dst

package sim

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// choices: people pick the model of a conversation, how hard it thinks and
// what it should achieve, while it works or long after its program has gone.
// What was picked last holds from then on, everywhere.
var _ = Register(&Feature{
	Name:  "choices",
	Setup: (*Runner).offerModels,
	Settings: func(g *generator) string {
		if !g.r.one(50) {
			return ""
		}
		account := g.r.pick("sim", spareAccount)
		if g.spare() { // which takes the second one away
			account = "sim"
		}
		return fmt.Sprintf("model_fallbacks = [\"%[1]s/sim-2\", \"%[1]s/sim-3\"]\n", account)
	},
	ScriptWeight: 25,
	Script:       func(g *generator) string { return fmt.Sprintf("balk %d", g.r.in(10, 2000)) },
	User: []Move{
		{14, func(g *generator, c int) (Step, bool) {
			return Step{Do: "model", On: g.p.Clients[c].ID, Chat: g.open[c], Text: g.model()}, true
		}},
		{20, func(g *generator, c int) (Step, bool) { // while a step waits for an answer that never comes
			n := g.r.in(300, 4000)
			chat := g.work(c, fmt.Sprintf("balk %d", n))
			g.at += int64(g.r.in(100, n))
			return Step{Do: "model", On: g.p.Clients[c].ID, Chat: chat, Text: g.model()}, true
		}},
		{10, func(g *generator, c int) (Step, bool) {
			return Step{Do: "effort", On: g.p.Clients[c].ID, Chat: g.open[c], Text: g.r.pick("low", "medium", "high", "none")}, true
		}},
		{8, func(g *generator, c int) (Step, bool) {
			return Step{Do: "goal", On: g.p.Clients[c].ID, Chat: g.open[c], Text: g.goal()}, true
		}},
	},
	// The model works at a goal for n turns and then says that it is reached.
	Model: map[string]func(t *Round, d directive){
		"achieve": func(t *Round, d directive) {
			if d.n == 0 || t.Try < d.n {
				t.Tool("communicate", map[string]any{"content": t.Mark + " not yet", "next": "send_and_end_turn"})
				return
			}
			t.Tool("update_goal", map[string]any{"status": "complete"})
		},
	},
	Side: func(p *Provider, prompt string) (string, bool) {
		_, state, judged := strings.Cut(prompt, "[runtime_state]\ngoal_iterations: ")
		if !judged {
			return "", false
		}
		status := []string{"progressing", "progressing", "waiting", "stalled", "uncertain"}[mix(p.w.Seed^sum([]byte(prompt)))%5]
		line, _, _ := strings.Cut(state, "\n")
		if rounds, _ := strconv.Atoi(line); rounds >= 50 { // nothing has come of it for so long
			status = "stalled"
		}
		b, _ := json.Marshal(map[string]any{"status": status, "evidence": "as before", "next_step": "go on", "impediment_key": "none"})
		return string(b), true
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"model": func(r *Runner, c *Client, s Step) {
			r.wish(c, s, map[string]any{"model": "sim/" + s.Text}, "thread/model/set", map[string]any{"ref": nil, "modelProvider": "sim", "model": s.Text})
		},
		"effort": func(r *Runner, c *Client, s Step) {
			r.wish(c, s, map[string]any{"level": s.Text}, "thread/reasoning-effort/set", map[string]any{"ref": nil, "reasoningEffort": s.Text})
		},
		"goal": func(r *Runner, c *Client, s Step) {
			r.wish(c, s, map[string]any{"objective": s.Text}, "goal/set", map[string]any{"ref": nil, "objective": s.Text})
		},
	},
	Settle: func(r *Runner) {
		if r.Plan.Seed%2 == 0 {
			return
		}
		r.W.Run(time.Minute, nil)
		for _, chat := range r.chats() { // what was picked is saved by now
			if chat.Daemon != nil && !chat.Daemon.Exited {
				r.disturb("kill")
				r.W.K.Kill(chat.Daemon, "killed while it was idle")
			}
		}
		r.W.Run(5*time.Second, nil)
	},
	Check: func(r *Runner, e *Evidence) { r.checkChoices(e) },
})

// otherMaker is a model that wants its prompt and tools in another form. The
// models of the other form on another account cannot stand in for it.
const otherMaker = "sim-4"

func (g *generator) model() string {
	return g.r.pick("sim-1", "sim-2", "sim-3", otherMaker, otherMaker)
}

// offerModels has the provider offer several models that think as hard as they
// are told to.
func (r *Runner) offerModels() error {
	if len(r.W.Provider.Models) > 1 {
		return nil
	}
	r.W.Provider.Models = []string{"sim-1", "sim-2", "sim-3", otherMaker}
	var b []byte
	for _, account := range []string{"sim", spareAccount} {
		for _, m := range r.W.Provider.Models {
			b = fmt.Appendf(b, "\n[providers.%s.models.%q]\nreasoning = true\neffort_values = [\"low\", \"medium\", \"high\"]\n", account, m)
			if m == otherMaker {
				b = append(b, "surface = \"anthropic\"\n"...)
			}
		}
	}
	return r.addSpare(string(b))
}

// goal writes an objective, or none to give up the goal of before.
func (g *generator) goal() string {
	if g.r.one(25) {
		return ""
	}
	g.marker++
	turns := g.r.in(1, 3)
	if g.r.one(10) && g.p.Think < 3000 { // until the daemon gives it up, which takes long
		turns = 0
	}
	return fmt.Sprintf("g%d %s[achieve %d]", g.marker, g.r.pick("[run 20] ", "[job 500] ", "[run 900] ", ""), turns)
}

// try performs an action. If the client turns it down, no hears why.
func (r *Runner) try(c *Client, action map[string]any, no func(why string)) {
	step := r.step
	ended := func(taken bool, why string) {
		step.did(taken)
		if !taken {
			no(why)
		}
	}
	r.spare = true
	taken, why := r.actThen(c, action, ended)
	r.spare = false
	if why != "pending" {
		ended(taken, why)
	}
}

// lacks reports whether a client turned an action down for want of any control
// for it.
func lacks(action map[string]any, why string) bool {
	return strings.HasSuffix(why, "action "+fmt.Sprint(action["do"])) || strings.HasSuffix(why, "no control for it")
}

// wish has a client do something to the conversation on its screen. If it has
// no control for that, the peer sends the request, with the ref of the
// conversation if params has a place for it.
func (r *Runner) wish(c *Client, s Step, action map[string]any, method string, params map[string]any) {
	chat := r.Chats[r.onScreen(c, s.Chat)]
	if c == nil || !c.Running() || chat == nil || chat.ID == "" {
		return
	}
	if action["do"] == nil {
		action["do"] = s.Do
	}
	if _, ok := params["ref"]; ok {
		params["ref"] = r.refOf(chat)
	}
	asked, step := r.W.Now(), r.step
	r.try(c, action, func(why string) {
		switch {
		case lacks(action, why):
			r.call(method, params, step.heard())
		case why == goalWent:
			r.goalLost(c, chat, asked)
		}
	})
}

// goalWent is what the web host says when the field of a goal is gone from the
// page before its text was sent.
const goalWent = "the goal went away while somebody wrote it"

// goalLost looks for what took the field away since shortly before the time
// asked: the conversation was cleared or is over, its program ended or started
// anew, somebody else changed the goal, the client lost the hub, or its person
// went to another conversation.
func (r *Runner) goalLost(c *Client, chat *Chat, asked time.Duration) {
	const recent = 10 * time.Second
	now, since := r.W.Now(), asked-recent
	if chat.Gone != "" || chat.Daemon == nil || chat.Daemon.Exited || chat.Daemon.Start >= r.W.Start.Add(since).UnixNano() ||
		slices.ContainsFunc(r.W.Decided, func(d *Decision) bool {
			return d.What == "goal" && d.Of == chat.ID && d.Client != c.ID && max(d.Asked, d.At) >= since
		}) ||
		r.vanished > 0 && now-r.vanished < 2*time.Minute || !r.calmFor(c, now, now-since, 0) ||
		r.Chats[r.onScreen(c, chat.Slot)] != chat {
		return
	}
	r.W.fault("flicker", fmt.Sprintf("%s, chat %d: the goal went away while somebody wrote it, though nothing had happened to the conversation", c.ID, chat.Slot))
}

// final is what the hub says that holds of a conversation in the end.
type final struct {
	Thread struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Model  string `json:"modelProvider"`
		Evener struct {
			Effort string `json:"reasoningEffort"`
			Asks   bool   `json:"askPending"`
			Goal   *struct {
				Objective string `json:"objective"`
				Status    string `json:"status"`
			} `json:"goal"`
		} `json:"evener"`
	} `json:"thread"`
}

// inherits reports whether a session may run with the model that was picked for
// another: it is the same one, a copy of it, or a helper, whoever its caller is.
func (r *Runner) inherits(session, from string) bool {
	chats := r.chats()
	i := slices.IndexFunc(chats, func(c *Chat) bool { return c.ID == session })
	if i < 0 {
		return true
	}
	for c := chats[i]; c != nil; c = c.From {
		if c.ID == from {
			return true
		}
	}
	return false
}

// checkFallbacks finds rounds that a model could not do although the
// installation names others for that case, and that no other was asked for. The
// list that held when the step began counts.
func (r *Runner) checkFallbacks() {
	if !strings.Contains(r.Plan.Settings, "model_fallbacks") {
		return
	}
	past := map[string]bool{} // a session keeps the list that it was started with
	for _, c := range r.chats() {
		past[c.ID] = c.past || c.Host != "" // only the first machine has such a list
	}
	for i, x := range r.W.Provider.Calls {
		if slices.ContainsFunc(r.W.Decided, func(d *Decision) bool { // from then on the list may be shorter
			return d.What == "model" && d.Value == otherMaker && !d.No && d.Asked.Microseconds() <= x.At && r.inherits(x.Session, d.Of)
		}) {
			continue
		}
		if x.Did != "balk" || x.Done || x.Model == "sim-3" || r.disturbed(x) || r.deleted(x.Session) || r.setUpBefore(x.Session) { // the last of the list may have nobody behind it
			continue
		}
		if r.W.Far != nil && strings.HasPrefix(r.recordOf(x.Session), r.W.Far.Root+"/") { // that machine has its own settings, and they name no others
			continue
		}
		if !slices.ContainsFunc(r.W.Provider.Calls[i+1:], func(y *Call) bool {
			return y.Session == x.Session && y.Marker == x.Marker && y.Round == x.Round && y.Model != x.Model
		}) {
			r.W.fault("lost", fmt.Sprintf("%s could not do round %d of %s, and no other model was asked", x.Model, x.Round, x.Marker))
		}
	}
}

// checkChoices sends one more message to every conversation of which something
// was picked, and compares what it runs with.
func (r *Runner) checkChoices(e *Evidence) {
	w := r.W
	r.checkFallbacks()
	for _, chat := range r.chats() {
		if c := r.chatOf(r.refOf(chat)); c != nil && c != chat { // its address leads to what replaced it
			continue
		}
		if chat.ID == "" || chat.undone || chat.Gone == "deleted" || !slices.ContainsFunc(w.Decided, func(d *Decision) bool { return d.Of == chat.ID }) {
			continue
		}
		var now final
		if !r.ask("thread/read", map[string]any{"ref": r.refOf(chat), "includeTurns": false}, &now) {
			w.fault("refused", fmt.Sprintf("the hub does not say what holds of chat %d", chat.Slot))
			continue
		}
		differs := func(what, is string) {
			if d := w.decided(what, chat.ID); d != nil && d.Value != is && !w.hadBadDisk(d.At-time.Second, d.At+time.Second) {
				w.fault("forgotten", fmt.Sprintf("the %s of chat %d was set to %q by %s at %v, but it is %q", what, chat.Slot, d.Value, d.Client, d.At, is))
			}
		}
		differs("title", now.Thread.Name)
		differs("model", now.Thread.Model)
		differs("effort", now.Thread.Evener.Effort)
		goal := ""
		if g := now.Thread.Evener.Goal; g != nil {
			goal = g.Objective
			set := time.Duration(0)
			if d := w.decided("goal", chat.ID); d != nil {
				set = d.Asked
			}
			if g.Status == "active" && !now.Thread.Evener.Asks && chat.Daemon != nil && !chat.Daemon.Exited && !r.interrupted(chat, set) {
				w.fault("stuck", fmt.Sprintf("chat %d has the goal %q, but nobody works at it", chat.Slot, goal))
			}
		}
		if d := w.decided("goal", chat.ID); goal != "" || d == nil || !w.ended[markerOf(d.Value)] { // a goal that has ended goes with the program
			differs("goal", goal)
		}
		n := len(w.Provider.Calls)
		if !r.oneMore(chat, 800+chat.Slot) {
			continue
		}
		for _, x := range w.Provider.Calls[n:] {
			if !x.Side && x.Session == chat.ID {
				differs("model", x.Model)
				differs("effort", cmp.Or(x.Effort, "none"))
				break
			}
		}
	}
}
