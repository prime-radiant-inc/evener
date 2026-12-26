//go:build dst

package sim

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"primeradiant.com/evener/dst/kernel"
)

// consent: sessions may only write below their directory. When the model wants
// more, a person is asked, and what they say is done: once, and nothing else.
var _ = Register(&Feature{
	Name: "consent",
	Settings: func(*generator) string {
		return "sandbox = \"workspace-write\"\n"
	},
	Setup: func(r *Runner) error {
		w := r.W
		w.K.Programs["bwrap"] = bwrap
		if err := w.file("bin/bwrap", "#!simulated\n", 0o755); err != nil {
			return err
		}
		if r.Plan.uses("machine") {
			if err := os.MkdirAll(w.path(filepath.Join(farHost, "home/outside")), 0o755); err != nil {
				return err
			}
		}
		return os.Mkdir(w.path("home/outside"), 0o755)
	},
	ScriptWeight: 90,
	Script: func(g *generator) string {
		return fmt.Sprintf("outside %d", g.r.in(1, 2))
	},
	Model: map[string]func(t *Round, d directive){
		"outside": func(t *Round, d directive) {
			for i := range max(d.n, 1) {
				t.Tool("write_file", map[string]any{"file_path": filepath.Join(kernel.Self().On.Root, "home/outside", t.ID(i)), "content": t.ID(i)})
			}
		},
	},
	User: []Move{
		{60, func(g *generator, c int) (Step, bool) {
			return Step{Do: g.r.pick("approve", "approve", "deny"), On: g.p.Clients[c].ID, Chat: g.open[c]}, true
		}},
	},
	Do: map[string]func(r *Runner, c *Client, s Step){
		"approve": (*Runner).permit,
		"deny":    (*Runner).permit,
	},
	Check: func(r *Runner, e *Evidence) { r.checkConsent(e) },
})

// bwrap confines commands on Linux. There are no namespaces on the simulated
// machine, and no command of the model touches a file, so this only runs what
// it is told to.
func bwrap(p *kernel.Proc) int {
	args := slices.Clone(p.Argv[1:])
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--help":
			fmt.Println("usage: bwrap [OPTIONS...] [--] COMMAND [ARGS...]")
			return 0
		case "--version":
			fmt.Println("bubblewrap 0.9.0")
			return 0
		case "--args":
			fd, _ := strconv.Atoi(args[i+1])
			from := p.Passed(fd)
			more, _ := io.ReadAll(from)
			_ = from.Close()
			args = slices.Insert(args, i+2, strings.Split(strings.TrimSuffix(string(more), "\x00"), "\x00")...)
			i++
		case "--clearenv":
			os.Clearenv()
		case "--setenv":
			os.Setenv(args[i+1], args[i+2])
			i += 2
		case "--unsetenv":
			os.Unsetenv(args[i+1])
			i++
		case "--chdir":
			_ = os.Chdir(args[i+1])
			i++
		case "--":
			rest := args[i+1:]
			if rest[0] == "true" {
				return 0
			}
			name, err := exec.LookPath(rest[0])
			if err == nil {
				err = syscall.Exec(name, rest, os.Environ())
			}
			fmt.Fprintf(os.Stderr, "bwrap: execvp %s: %v\n", rest[0], err)
			return 1
		}
	}
	return 1
}

// request is what a session asks a person to allow.
type request struct {
	ID   string `json:"escalationId"`
	Ref  string `json:"ref"`
	Path string `json:"deniedPath"`
}

// requests asks the hub what waits for permission in a conversation.
func requests(raw json.RawMessage) []request {
	var m struct {
		Thread struct {
			Evener struct {
				Pending []request `json:"pendingEscalations"`
			} `json:"evener"`
		} `json:"thread"`
	}
	_ = json.Unmarshal(raw, &m)
	return m.Thread.Evener.Pending
}

// permit has a client answer the first request of the conversation on its
// screen.
func (r *Runner) permit(c *Client, s Step) {
	chat := r.Chats[r.onScreen(c, s.Chat)]
	if c == nil || !c.Running() || chat == nil || chat.ID == "" {
		return
	}
	action, step := map[string]any{"do": s.Do}, r.step
	r.try(c, action, func(why string) {
		if !lacks(action, why) {
			return
		}
		r.call("thread/read", map[string]any{"ref": r.refOf(chat), "includeTurns": false}, func(outcome string, raw json.RawMessage) {
			if all := requests(raw); outcome == agreed && len(all) > 0 {
				r.call("evener/sandbox/escalation/resolve", map[string]any{"ref": r.refOf(chat), "escalationId": all[0].ID, "approve": s.Do == "approve"}, step.heard())
			}
		})
	})
}

// permitAll answers every request that is still open. It reports whether there
// was one.
func (r *Runner) permitAll() bool {
	found := false
	for _, chat := range r.chats() {
		if chat.ID == "" || chat.Gone != "" || chat.Daemon == nil || chat.Daemon.Exited {
			continue
		}
		var raw json.RawMessage
		r.ask("thread/read", map[string]any{"ref": r.refOf(chat), "includeTurns": false}, &raw)
		for _, x := range requests(raw) {
			found = true
			r.ask("evener/sandbox/escalation/resolve", map[string]any{"ref": r.refOf(chat), "escalationId": x.ID, "approve": sum([]byte(x.Path))%2 == 0}, nil)
		}
	}
	return found
}

// checkConsent compares what was written with what was allowed.
func (r *Runner) checkConsent(e *Evidence) {
	w := r.W
	free := map[string]bool{} // by marker: messages of conversations that began without a limit
	for _, s := range r.Sent {
		free[s.Marker] = r.Chats[s.Chat] != nil && r.Chats[s.Chat].past
	}
	for _, c := range r.chats() { // a message typed as a draft is not among those sent
		if rec := e.Records[c.Slot]; rec != nil && c.past {
			for _, x := range rec.Entries {
				if x.Kind == "USER_INPUT" || x.Kind == "STEERING" {
					for _, m := range markersIn(x.Text) {
						free[m] = true
					}
				}
			}
		}
	}
	type answers struct{ yes, no, unsure bool }
	allowed := map[string]time.Duration{} // by request: when somebody last allowed it
	heard := map[string]answers{}         // by path
	for _, id := range slices.Sorted(maps.Keys(w.Requests)) {
		a := heard[w.Requests[id].Path]
		yes, no := false, false
		for _, d := range w.Decided {
			if d.What == "consent" && d.Of == id {
				if d.At > 0 && d.Value == "true" {
					yes, allowed[id] = true, max(allowed[id], d.Asked)
				}
				no = no || d.At > 0 && d.Value != "true"
				a.unsure = a.unsure || d.At == 0 && !d.No
			}
		}
		if yes && no {
			w.fault("disagree", fmt.Sprintf("both yes and no count as the answer to request %s for %s", id, base(w.Requests[id].Path)))
		}
		a.yes, a.no = a.yes || yes, a.no || no
		heard[w.Requests[id].Path] = a
		if c := r.chatOf(w.Requests[id].Ref); yes && !a.unsure && c != nil && !r.interrupted(c, allowed[id]) {
			if _, err := os.Stat(w.Requests[id].Path); err != nil && !w.hadBadDisk(allowed[id]-10*time.Second, allowed[id]+time.Minute) {
				w.fault("lost", fmt.Sprintf("a person allowed to write %s in chat %d, but it was not written", base(w.Requests[id].Path), c.Slot))
			}
		}
	}
	written, _ := filepath.Glob(w.path("home/outside/*"))
	farther, _ := filepath.Glob(w.path("far/home/outside/*"))
	for _, path := range append(written, farther...) {
		name := filepath.Base(path)
		marker, _, _ := strings.Cut(name, ".")
		if marker == "" { // the beginning of a file, from a daemon that died; it does not say of which
			continue
		}
		if free[marker] {
			continue
		}
		if a := heard[path]; !a.yes && !a.unsure {
			w.fault("unheeded", fmt.Sprintf("%s was written, though nobody had allowed it", name))
		}
	}
	w.Run(time.Second, nil)
	if r.permitAll() {
		w.fault("stuck", "a request for permission is open for ever")
	}
}
