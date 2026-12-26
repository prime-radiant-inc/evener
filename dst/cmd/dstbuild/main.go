// Command dstbuild builds a Go package as a simulator binary: the ordinary
// sources plus an overlay: the patched runtime from rtpatch, and package-level
// variables that belong to one simulated process each, from globals.
package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/dst/globals"
	"primeradiant.com/evener/dst/rtpatch"
)

func main() {
	out := flag.String("o", "", "output binary")
	work := flag.String("work", ".build/dst", "directory for generated files")
	tags := flag.String("tags", "", "extra build tags")
	patch := flag.String("undo", "", "apply this patch to the product first, without touching the checkout")
	mark := flag.Bool("marks", false, "with -undo: count how often what the patch changes runs, and list those places in marks.json under -work")
	flag.Parse()
	if err := run(*out, *work, *tags, *patch, *mark, flag.Args()); err != nil {
		fmt.Fprintln(os.Stderr, "dstbuild:", err)
		os.Exit(1)
	}
}

func run(out, work, tags, patch string, mark bool, pkgs []string) error {
	if mark && patch == "" {
		return errors.New("-marks counts what the patch of -undo changes, and there is none")
	}
	work, err := filepath.Abs(work)
	if err != nil {
		return err
	}
	goroot, err := exec.CommandContext(context.Background(), "go", "env", "GOROOT").Output()
	if err != nil {
		return err
	}
	overlay, err := rtpatch.Generate(strings.TrimSpace(string(goroot)), filepath.Join(work, "goroot"))
	if err != nil {
		return err
	}
	// For dst/sim: what else than the checkout this program was made of, and where the client sources without the change are.
	variant, undone := "", ""
	if patch != "" {
		var m *marks
		if mark {
			m = &marks{}
		}
		id, clients, err := undo(overlay, work, patch, m)
		if err != nil {
			return err
		}
		variant = id
		if clients {
			undone = " -X 'primeradiant.com/evener/dst/sim.undone=" + work + "|" + id + "'"
		}
		if mark {
			variant += "+marks"
			if err := m.write(work); err != nil {
				return err
			}
		}
	}
	if tags != "" {
		variant += "+" + tags
	}
	if variant != "" {
		undone += " -X 'primeradiant.com/evener/dst/sim.variant=" + variant + "'"
	}
	if err := addMain(overlay, work); err != nil {
		return err
	}
	if err := trimCatalog(overlay, work); err != nil {
		return err
	}
	if err := leaveOutWebBuild(overlay); err != nil {
		return err
	}
	all := strings.Trim("dst,faketime,evenerfuzz,"+tags, ",")
	overlay, report, err := globals.Rewrite(globals.Config{Dir: ".", Root: "./cmd/evener", Tags: strings.Split(all, ","),
		Overlay: overlay, OutDir: filepath.Join(work, "globals"), CacheDir: filepath.Join(work, "analysis")})
	if err != nil {
		return err
	}
	f, err := os.Create(filepath.Join(work, "globals.txt"))
	if err != nil {
		return err
	}
	if err := errors.Join(report.WriteText(f), f.Close()); err != nil {
		return err
	}
	b, err := json.MarshalIndent(map[string]any{"Replace": overlay}, "", "\t")
	if err != nil {
		return err
	}
	file := filepath.Join(work, "overlay.json")
	if err := os.WriteFile(file, b, 0o644); err != nil {
		return err
	}
	if len(pkgs) == 0 {
		if out == "" {
			return nil
		}
		pkgs = []string{"./cmd/evener"}
	}
	// Without the paths of this checkout in it, a package that is the same in
	// another one comes from the build cache.
	args := []string{"build", "-trimpath", "-overlay", file, "-ldflags=-checklinkname=0" + undone, "-tags", all}
	if patch != "" {
		// Hundreds of changed programs are built for a few minutes of use each,
		// and optimizing the two largest packages takes most of the time.
		args = append(args, "-gcflags=primeradiant.com/evener/agent=-N -l", "-gcflags=primeradiant.com/evener/cmd/evener-hub=-N -l")
	}
	if out != "" {
		args = append(args, "-o", out)
	}
	cmd := exec.CommandContext(context.Background(), "go", append(args, pkgs...)...)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

// addMain turns cmd/evener into the simulator: its main becomes an ordinary
// function that the simulator runs once per simulated process.
func addMain(overlay map[string]string, work string) error {
	src, err := filepath.Abs("cmd/evener/main.go")
	if err != nil {
		return err
	}
	from := src
	if o := overlay[src]; o != "" {
		from = o
	}
	text, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	if strings.Count(string(text), "\nfunc main() {\n") != 1 {
		return fmt.Errorf("%s: no single func main", src)
	}
	dir := filepath.Join(work, "evener")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for name, body := range map[string]string{
		"main.go":    strings.Replace(string(text), "\nfunc main() {\n", "\nfunc evenerMain() {\n", 1),
		"dst_sim.go": "package main\n\nimport \"primeradiant.com/evener/dst/sim\"\n\nfunc main() { sim.Main(evenerMain) }\n",
	} {
		out := filepath.Join(dir, name)
		if err := os.WriteFile(out, []byte(body), 0o644); err != nil {
			return err
		}
		overlay[filepath.Join(filepath.Dir(src), name)] = out
	}
	return nil
}

// leaveOutWebBuild has the hub embed no built web app, as in a checkout that
// has none. The clients bring their own, and whether somebody has built it
// here must not change the course of a run.
func leaveOutWebBuild(overlay map[string]string) error {
	dist, err := filepath.Abs("cmd/evener-hub/frontend/dist")
	if err != nil {
		return err
	}
	return filepath.WalkDir(dist, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() != "PLACEHOLDER" {
			overlay[path] = "" // for the go command the file is not there
		}
		return err
	})
}

// catalogKeep are the vendors whose models stay in the built-in catalog.
// Parsing all 7,500 models at every simulated start would cost more than
// everything else in a run put together.
var catalogKeep = []string{"openai", "anthropic", "google"}

func trimCatalog(overlay map[string]string, work string) error {
	src, err := filepath.Abs("llm/registry/data/models.dev.json.gz")
	if err != nil {
		return err
	}
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	var raw map[string]map[string]json.RawMessage
	if err := json.NewDecoder(zr).Decode(&raw); err != nil {
		return err
	}
	kept := map[string]map[string]json.RawMessage{}
	for _, id := range catalogKeep {
		if kept[id] = raw[id]; kept[id] == nil {
			return fmt.Errorf("%s has no models of %s", src, id)
		}
	}
	out := filepath.Join(work, "models.dev.json.gz")
	w, err := os.Create(out)
	if err != nil {
		return err
	}
	defer func() { _ = w.Close() }()
	zw := gzip.NewWriter(w)
	if err := json.NewEncoder(zw).Encode(kept); err != nil {
		return err
	}
	overlay[src] = out
	return zw.Close()
}
