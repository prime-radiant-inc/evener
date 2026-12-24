//go:build dst

package sim

import (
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
// file. Only files that exist count.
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
		one("helper ", helpers[id].session)
	}
	return out
}

// pickSaved picks one of the files. Half of the time it is one that a helper
// cannot work without. Otherwise each kind has the same chance.
func pickSaved(files map[string][]string, n int) (kind, path string) {
	kinds := slices.Sorted(maps.Keys(files))
	if vital := slices.DeleteFunc(slices.Clone(kinds), func(k string) bool { return !losable[k] }); n%2 == 0 && len(vital) > 0 {
		kinds = vital
	}
	if len(kinds) == 0 {
		return "", ""
	}
	n /= 2
	kind = kinds[n%len(kinds)]
	return kind, files[kind][n/len(kinds)%len(files[kind])]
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

// spoil damages a file the way a failing disk or a careless hand does.
func (r *Runner) spoil(c *Chat, how string, n int) {
	files := savedBy(c)
	for kind := range files {
		if _, ok := losable[kind]; !ok {
			delete(files, kind)
		}
	}
	kind, path := pickSaved(files, n)
	if path == "" {
		return
	}
	text, _ := os.ReadFile(path)
	switch how {
	case "gone":
		_ = os.Remove(path)
		text = nil
	case "empty":
		text = []byte{}
	case "torn":
		text = text[:len(text)-min(len(text), 1+n%200)]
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
	r.files.forget(path)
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

// spoil: a daemon starts and finds that it cannot read one of the files of its
// conversation or of a helper. Either the file comes back after a while, and
// then nothing may be missing, or it is damaged for good, and then everything
// else goes on without it.
var _ = Register(&Feature{
	Name: "spoil",
	Fault: []Move{
		{70, func(g *generator, c int) (Step, bool) {
			chat := 1 + g.r.n(g.chats)
			mode := "read"
			if g.r.one(50) {
				mode = g.r.pick("gone", "empty", "torn", "garbage")
			}
			s := Step{Do: "spoil", On: "daemon", Chat: chat, Mode: mode, N: g.r.n(10000), For: g.hold()}
			if g.r.one(70) { // while helpers and commands report
				s.When = &When{On: "daemon", Op: g.r.in(1, 5), File: g.r.pick("delegates.jsonl", "delegates.jsonl", "jobs.jsonl"), After: g.r.one(70), For: 1, Limit: 6000}
			}
			g.add(s)
			g.at += int64(g.r.in(1, 1500))
			return Step{Do: "send", On: g.p.Clients[c].ID, Chat: chat, Text: g.text()}, g.open[c] == chat
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"spoil": func(r *Runner, _ *Client, s Step) {
			chat := r.Chats[s.Chat]
			if chat == nil || chat.Daemon == nil {
				return
			}
			if !chat.Daemon.Exited {
				r.W.K.Kill(chat.Daemon, "killed by the plan")
			}
			if s.Mode != "read" {
				r.spoil(chat, s.Mode, s.N)
				return
			}
			kind, path := pickSaved(savedBy(chat), s.N)
			if path == "" {
				return
			}
			d := &r.W.K.Disk
			b := kernel.BadFiles{Match: strings.TrimPrefix(path, r.W.path("home")), Op: "read", Errno: syscall.EIO}
			r.W.K.Trace.Note("plan", "spoil", kind+" "+r.W.K.Short(path))
			d.Bad = append(d.Bad, b)
			r.later("bad file", s.For, func() {
				if i := slices.Index(d.Bad, b); i >= 0 {
					d.Bad = slices.Delete(d.Bad, i, i+1)
				}
			})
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
