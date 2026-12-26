//go:build dst

package sim

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"primeradiant.com/evener/dst/kernel"
)

// Far is the second machine of a run: a host whose hub the first machine's hub
// attaches to through ssh. Its evener is installed and set up, and a service
// manager keeps its hub running.
type Far struct {
	*kernel.Machine
	w     *World
	state string // of the channel to this machine, as the first machine's hub last noted it
	read  int64  // how much of that hub's log was read for it
}

// farHost is the name of the second machine, for ssh, in hub.toml and in refs.
const farHost = "far"

const farToken = "simulated-far-token-simulated-far-token-0002"

const hostTOML = `
[[hosts]]
name = %q
ssh = %q
evener_path = %q
`

// AddFar lays out the second machine and tells the first machine's hub about
// it, as a hub that was attached to it when it last ran.
func (w *World) AddFar() error {
	w.K.First().Host = "near"
	f := &Far{Machine: w.K.AddMachine(farHost, w.path(farHost)), w: w}
	w.Far = f
	for name, p := range map[string]kernel.Program{"ssh": w.ssh, "sshd": w.sshd, "login": w.loginShell} {
		w.K.Programs[name] = p
	}
	for _, d := range []string{".proc", "bin", "home/.config/evener", "home/.local/state/evener", "tmp", "home/work", "log"} {
		if err := os.MkdirAll(filepath.Join(f.Root, d), 0o700); err != nil {
			return err
		}
	}
	for _, name := range []string{"bin/ssh", "far/bin/evener", "far/bin/provider", "far/bin/sh", "far/bin/bash", "far/bin/sshd", "far/bin/login", "far/bin/bwrap"} {
		if err := w.file(name, "#!simulated\n", 0o755); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(w.path("home/.local/state/evener/attached-hosts"), 0o700); err != nil {
		return err
	}
	for name, text := range map[string]string{
		"far/home/.config/evener/hub.toml":                   hubTOML,
		"far/home/.local/state/evener/auth-token":            farToken + "\n",
		"home/.config/evener/hub.toml":                       hubTOML + fmt.Sprintf(hostTOML, farHost, farHost, f.path("bin/evener")),
		"home/.local/state/evener/attached-hosts/state.json": fmt.Sprintf(`{"version":1,"hosts":{%q:{"generation":0,"incarnation_id":""}}}`, farHost),
	} {
		if err := w.file(name, text, 0o600); err != nil {
			return err
		}
	}
	for _, name := range []string{"providers.toml", "launch.toml"} { // the owner has set up both machines alike
		b, err := os.ReadFile(w.path("home/.config/evener/" + name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err == nil {
			err = w.file("far/home/.config/evener/"+name, string(b), 0o600)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (f *Far) path(name string) string { return filepath.Join(f.Root, name) }

func (f *Far) start(name string, args ...string) error {
	_, err := f.w.K.Start(kernel.Spec{On: f.Machine, Label: farHost + ":" + name, Exe: f.path("bin/" + args[0]),
		Argv: append([]string{f.path("bin/" + args[0])}, args[1:]...), Env: envAt(f.Root), Cwd: f.path("home"), Stdout: f.path("log/" + name + ".log")})
	return err
}

// Boot starts the services of the machine. The hub comes last, as services
// that wait for the network do.
func (f *Far) Boot() error {
	if err := f.start("sshd", "sshd"); err != nil {
		return err
	}
	if err := f.start("provider", "provider"); err != nil {
		return err
	}
	return f.StartHub()
}

// StartHub starts the hub unless there is one. Somebody who logged in may have
// started it.
func (f *Far) StartHub() error {
	if f.Off || f.Hub() != nil {
		return nil
	}
	return f.start("hub", "evener", "hub")
}

// Hub is the process that serves the machine's sessions, or nil.
func (f *Far) Hub() *kernel.Proc {
	for _, p := range f.Procs() {
		if !p.Ending && isHub(p) {
			return p
		}
	}
	return nil
}

// isHub reports whether a process is a hub and not one of its subcommands.
func isHub(p *kernel.Proc) bool {
	return len(p.Argv) > 1 && base(p.Exe) == "evener" && p.Argv[1] == "hub" && (len(p.Argv) == 2 || strings.HasPrefix(p.Argv[2], "-"))
}

// attached reports whether the first machine's hub counts this one as attached
// and the ssh that carries the channel is connected.
func (f *Far) attached() bool {
	f.follow()
	return f.state == "attached" && slices.ContainsFunc(f.w.K.First().Procs(), func(p *kernel.Proc) bool {
		return base(p.Exe) == "ssh" && strings.Contains(strings.Join(p.Argv, " "), " hub attach ") && p.Connected()
	})
}

// follow reads on in the log of the first machine's hub, which notes every
// change of the channel.
func (f *Far) follow() {
	log, err := os.Open(f.w.path("log/hub.log"))
	if err != nil {
		return
	}
	defer log.Close()
	b, _ := io.ReadAll(io.NewSectionReader(log, f.read, 1<<30))
	b = b[:bytes.LastIndexByte(b, '\n')+1]
	f.read += int64(len(b))
	for line := range strings.SplitSeq(string(b), "\n") {
		if _, state, ok := strings.Cut(line, "sshconn: host "+farHost+" state="); ok {
			f.state, _, _ = strings.Cut(state, " ")
		}
	}
}

// startOver forgets what an earlier hub of the first machine noted.
func (f *Far) startOver() {
	f.follow()
	f.state = ""
}

// roots lists the directories the machines keep their files in.
func (w *World) roots() []string {
	if w.Far == nil {
		return []string{w.Root}
	}
	return []string{w.Root, w.Far.Root}
}

// remote reports whether a process runs on the second machine.
func (w *World) remote(p *kernel.Proc) bool { return w.Far != nil && p.On == w.Far.Machine }
