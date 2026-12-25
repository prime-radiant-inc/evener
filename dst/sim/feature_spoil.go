//go:build dst

package sim

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"primeradiant.com/evener/dst/kernel"
)

// savedBy lists what is saved about a conversation and its helpers, by kind of
// file. Only files that exist count. The files of a helper that is still to be
// told something are listed as "waiting ..." too, and those of the helper that
// called it as "boss ...".
func savedBy(c *Chat) map[string][]string {
	out := map[string][]string{}
	if c == nil || c.File == "" {
		return out
	}
	add := func(kind, path string) {
		if _, err := os.Stat(path); err == nil {
			out[kind] = append(out[kind], path)
		}
	}
	dir := filepath.Dir(c.File)
	project := filepath.Dir(dir)
	one := func(prefix, session string) {
		base := filepath.Join(dir, session)
		add(prefix+"meta", base+".meta.json")
		add(prefix+"record", base+".transcript.jsonl")
		add(prefix+"attention", base+".transcript.jsonl.attention")
		add(prefix+"log", base+".log.jsonl")
		add(prefix+"jobs", filepath.Join(base, "jobs.jsonl"))
		add(prefix+"helpers", filepath.Join(base, "delegates.jsonl"))
		add(prefix+"tasks", filepath.Join(project, "tasks", session+".json"))
		add(prefix+"requests", filepath.Join(project, "mutations", session+".json"))
		add(prefix+"queue", filepath.Join(project, "queues", session+".json"))
		index, _ := filepath.Glob(base + ".transcript.jsonl.index-*/*/*")
		for _, f := range index {
			add(prefix+"index", f)
		}
	}
	one("", c.ID)
	helpers := readHelpers(filepath.Join(dir, c.ID, "delegates.jsonl"))
	for _, id := range slices.Sorted(maps.Keys(helpers)) {
		h := helpers[id]
		one("helper ", h.session)
		if len(h.notices) > 0 && !h.stopped {
			one("waiting ", h.session)
			if boss := helpers[h.parent]; boss != nil {
				one("boss ", boss.session)
			}
		}
	}
	return out
}

// plainKind is the kind of a file, whatever its helper waits for.
func plainKind(kind string) string {
	who, what, _ := strings.Cut(kind, " ")
	if who == "waiting" || who == "boss" {
		return "helper " + what
	}
	return kind
}

// pickSaved picks one of the files of a kind, or of any kind if there is none.
// A name after a slash asks for that very file of the kind.
func pickSaved(files map[string][]string, kind string, n int) (string, string) {
	if of, name, named := strings.Cut(kind, "/"); named {
		for _, path := range files[of] {
			if filepath.Base(path) == name {
				return plainKind(of), path
			}
		}
		return "", ""
	}
	if len(files[kind]) == 0 {
		kind = plainKind(kind)
	}
	if len(files[kind]) == 0 {
		kinds := slices.Sorted(maps.Keys(files))
		if len(kinds) == 0 {
			return "", ""
		}
		kind, n = kinds[n%len(kinds)], n/len(kinds)
	}
	return plainKind(kind), files[kind][n%len(files[kind])]
}

// parts says which part of a conversation needs a kind of file: what makes it,
// and what looks at it again. The weight says how often it is damaged: most
// often what the session writes anew with every change and has nowhere else.
var parts = []struct {
	weight int
	kinds  []string
	verbs  []string
	make   func(g *generator) string
	again  func(g *generator) string
}{
	{4, []string{"tasks"}, []string{"[tasks "}, func(g *generator) string { return fmt.Sprintf("tasks %d", g.r.in(1, 4)) },
		func(g *generator) string { return g.r.pick("tasks 2", "done 1") }},
	{2, []string{"helper meta", "helper record", "helper jobs", "helper tasks", "helper attention", "helper log", "helper index", "helpers"}, []string{"[crew ", "[heirs ", "[helpers "},
		func(g *generator) string { return treeWork(g) },
		func(g *generator) string {
			return fmt.Sprintf("follow %d %d %d", g.r.n(4), g.r.n(len(works)), g.r.in(20, 3000))
		}},
	{2, []string{"jobs"}, []string{"[job", "[ticks "}, func(g *generator) string { return fmt.Sprintf("jobs %d %d", g.r.in(1, 4), g.r.in(50, 9000)) },
		func(g *generator) string { return "look" }},
	{3, []string{"meta"}, []string{"[note "}, func(g *generator) string { return "load notes_agent_set] [note 1" }, func(g *generator) string { return "load notes_agent_set] [note 2" }},
	{weight: 1, kinds: []string{"record", "attention", "log", "index", "requests", "queue"}},
}

// spoiled is a file that a plan has damaged for good.
type spoiled struct {
	chat *Chat
	kind string
	path string
	left []byte // what remained of it, or nil if nothing did
}

// losable are the kinds of files that may get lost, and whether a helper may
// stop working when one of its files does. The others can be made again, or
// only what is in them is gone. Nothing else may be hurt.
var losable = map[string]bool{
	"helper meta": true, "helper record": true, "helper jobs": true,
	"helper tasks": false, "helper log": false, "helper index": false, "helper attention": false,
	"tasks": false, "log": false, "index": false, "attention": false,
}

// reopened are the losable files that a daemon does not hold open.
var reopened = map[string]bool{"helper meta": true, "helper attention": false, "attention": false}

// hide makes a file unreadable for a while.
func (r *Runner) hide(files map[string][]string, s Step) {
	kind, path := pickSaved(files, s.Text, s.N)
	if path == "" {
		r.due(s, "there was no such file to damage")
		return
	}
	r.W.K.Trace.Note("plan", "spoil", kind+" "+r.W.K.Short(path))
	r.badFiles("bad file", s, &kernel.BadFiles{Match: strings.TrimPrefix(path, r.W.path("home")), Op: "read", Errno: syscall.EIO})
}

// spoil damages a file the way a failing disk or a careless hand does.
func (r *Runner) spoil(c *Chat, s Step, may map[string]bool) {
	files, how := savedBy(c), s.Mode
	if how == "read" {
		r.hide(files, s)
		return
	}
	named := strings.Contains(s.Text, "/") // a plan may damage any file that it names
	for kind := range files {
		if _, ok := may[plainKind(kind)]; !ok && !named {
			delete(files, kind)
		}
	}
	kind, path := pickSaved(files, s.Text, s.N)
	if path == "" {
		r.due(s, "there was no such file to damage")
		return
	}
	if kind == "helper record" {
		how = "torn" // anything worse closes the whole conversation (docs/product/friction.md, R04)
	}
	text, _ := os.ReadFile(path)
	before := text
	switch how {
	case "gone":
		_ = os.Remove(path)
		text = nil
	case "empty":
		text = []byte{}
	case "torn":
		text = text[:len(text)-min(len(text), 1+s.N%200)]
	case "garbage":
		text = slices.Clone(text)
		for i := len(text) / 2; i < min(len(text), len(text)/2+40); i++ {
			text[i] = 0
		}
	}
	if how != "gone" {
		_ = os.WriteFile(path, text, 0o600)
	}
	r.W.K.Trace.Note("plan", "spoil", kind+" "+how+" "+r.W.K.Short(path))
	r.files.damaged(path, before, text)
	r.spoils = slices.DeleteFunc(r.spoils, func(old spoiled) bool { return old.path == path }) // only the last damage says what is left
	r.spoils = append(r.spoils, spoiled{c, kind, path, text})
	r.disturb("bad file")
}

// isSpoiled reports whether a file was damaged for good.
func (r *Runner) isSpoiled(path string) bool {
	return slices.ContainsFunc(r.spoils, func(s spoiled) bool { return s.path == path })
}

// isLost reports whether a helper has lost a file that it cannot work without.
func (r *Runner) isLost(session string) bool {
	return slices.ContainsFunc(r.spoils, func(s spoiled) bool { return losable[s.kind] && strings.Contains(s.path, session) })
}

// isUnreadable reports whether a file that a helper needs is there and cannot be
// read. What it is to be told waits until it can (docs/product/lifecycles.md).
func (r *Runner) isUnreadable(session string) bool {
	return slices.ContainsFunc(r.spoils, func(s spoiled) bool {
		return losable[s.kind] && strings.Contains(s.path, session) && bytes.IndexByte(s.left, 0) >= 0
	})
}

// pause is a short time, now and then none.
func (g *generator) pause() int64 { return int64(g.r.n(g.r.pickInt(20, 400, 4000))) }

// spoil: a daemon starts and finds that it cannot read one of the files of its
// conversation or of a helper. Either the file comes back after a while, and
// then nothing may be missing, or it is damaged for good, and then everything
// else goes on without it.
var _ = Register(&Feature{
	Name: "spoil",
	Fault: []Move{
		{90, func(g *generator, c int) (Step, bool) {
			chat := g.open[c]
			if chat == 0 {
				return Step{}, false
			}
			say := func(verbs string) Step {
				g.marker++
				return Step{Do: "send", On: g.p.Clients[c].ID, Chat: chat, Text: fmt.Sprintf("m%d [%s] [say]", g.marker, verbs)}
			}
			var weights []int
			for _, p := range parts {
				weights = append(weights, p.weight)
			}
			part := parts[g.r.weighted(weights)]
			made := slices.ContainsFunc(g.p.Steps, func(s Step) bool {
				return s.Chat == chat && slices.ContainsFunc(part.verbs, func(v string) bool { return strings.Contains(s.Text, v) })
			})
			if part.make != nil && !made {
				g.add(say(part.make(g)))
				g.at += g.pause()
			}
			s := Step{Do: "spoil", On: "daemon", Chat: chat, Text: g.r.pick(part.kinds...), Mode: "read", N: g.r.n(100), For: int64(g.r.in(2000, 40000))}
			if g.r.one(65) {
				s.Mode = g.r.pick("gone", "empty", "torn", "garbage")
			}
			next := Step{Do: "send", On: g.p.Clients[c].ID, Chat: chat, Text: g.text()}
			if part.again != nil && g.r.one(85) {
				next = say(part.again(g))
			}
			journal := g.r.pick("delegates.jsonl", "delegates.jsonl", "jobs.jsonl") // written while helpers and commands report
			switch g.r.n(8) {
			case 0:
				s.Do = "rot"
			case 1, 2: // while the next daemon comes up
				g.add(Step{Do: "kill", On: "daemon", Chat: chat})
				g.at += 20
				g.add(next)
				g.at += 20
				s.Do, s.When = "rot", &When{On: "daemon", Op: g.r.in(1, 40), File: g.r.pick(journal, ""), After: g.r.one(70), For: 1, Limit: 4000}
				return s, true
			case 3, 4, 5:
				s.When = &When{On: "daemon", Op: g.r.in(1, 5), File: journal, After: g.r.one(70), For: 1, Limit: 6000}
			}
			g.add(s)
			g.at += g.pause()
			return next, true
		}},
		{60, func(g *generator, c int) (Step, bool) { // helpers wait for news, and one of them or the one above cannot be brought back
			r := g.r
			chat := g.work(c, unfinished(g))
			s := Step{Do: "spoil", On: "daemon", Chat: chat, N: r.n(100), When: owing(g), For: int64(r.in(2000, 40000)),
				Text: r.pick("waiting ", "waiting ", "waiting ", "boss ") + r.pick("meta", "meta", "meta", "jobs", "record"),
				Mode: r.pick("gone", "gone", "empty", "torn", "garbage", "read")}
			g.add(s)
			g.at += g.pause()
			return Step{Do: "send", On: g.p.Clients[c].ID, Chat: chat, Text: g.text()}, true
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"spoil": func(r *Runner, _ *Client, s Step) { // and the daemon is gone
			if c := r.Chats[s.Chat]; c != nil && c.Daemon != nil {
				if !c.Daemon.Exited {
					r.disturb("death").daemon = true // it may have had no name yet
					r.W.K.Kill(c.Daemon, "killed by the plan")
				}
				r.spoil(c, s, losable)
			}
		},
		"rot": func(r *Runner, _ *Client, s Step) { // while the daemon runs
			if c := r.Chats[s.Chat]; c != nil && c.Daemon != nil {
				r.spoil(c, s, reopened)
			}
		},
	},
	Check: func(r *Runner, _ *Evidence) {
		for _, s := range r.spoils {
			if !strings.HasSuffix(s.kind, "tasks") || len(s.left) == 0 {
				continue
			}
			kept, _ := filepath.Glob(strings.TrimSuffix(s.path, ".json") + "*")
			if !slices.ContainsFunc(kept, func(f string) bool {
				text, _ := os.ReadFile(f)
				return strings.Contains(string(text), string(s.left))
			}) {
				r.W.fault("rewritten", fmt.Sprintf("%s was damaged, and what was left of it is gone", r.W.K.Short(s.path)))
			}
		}
	},
})
