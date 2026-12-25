// Command dstbuild builds a Go package as a simulator binary: the ordinary
// sources plus an overlay: the patched runtime from rtpatch, and package-level
// variables that belong to one simulated process each, from globals.
package main

import (
	"compress/gzip"
	"context"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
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
	flag.Parse()
	if err := run(*out, *work, *tags, *patch, flag.Args()); err != nil {
		fmt.Fprintln(os.Stderr, "dstbuild:", err)
		os.Exit(1)
	}
}

func run(out, work, tags, patch string, pkgs []string) error {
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
	if patch != "" {
		if err := undo(overlay, work, patch); err != nil {
			return err
		}
	}
	if err := addMain(overlay, work); err != nil {
		return err
	}
	if err := addReplay(overlay, work); err != nil {
		return err
	}
	if err := trimCatalog(overlay, work); err != nil {
		return err
	}
	all := strings.Trim("dst,faketime,evenerfuzz,"+tags, ",")
	overlay, report, err := globals.Rewrite(globals.Config{Dir: ".", Root: "./cmd/evener", Tags: strings.Split(all, ","),
		Overlay: overlay, OutDir: filepath.Join(work, "globals"), CacheDir: filepath.Join(work, "analysis")})
	if err != nil {
		return err
	}
	if f, err := os.Create(filepath.Join(work, "globals.txt")); err == nil {
		_ = report.WriteText(f)
		_ = f.Close()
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
	args := []string{"build", "-trimpath", "-overlay", file, "-ldflags=-checklinkname=0", "-tags", all}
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
	text, err := current(overlay, src)
	if err != nil {
		return err
	}
	if strings.Count(text, "\nfunc main() {\n") != 1 {
		return fmt.Errorf("%s: no single func main", src)
	}
	for name, body := range map[string]string{
		"main.go":    strings.Replace(text, "\nfunc main() {\n", "\nfunc evenerMain() {\n", 1),
		"dst_sim.go": "package main\n\nimport \"primeradiant.com/evener/dst/sim\"\n\nfunc main() { sim.Main(evenerMain) }\n",
	} {
		if err := put(overlay, filepath.Join(filepath.Dir(src), name), filepath.Join(work, "evener", name), body); err != nil {
			return err
		}
	}
	return nil
}

//go:embed files
var files embed.FS

// addReplay puts dst/replay in front of functions of the product that are
// called again and again with the same input. Each file in files defines the
// function anew and calls the product's own one by its new name.
func addReplay(overlay map[string]string, work string) error {
	for _, x := range []struct{ file, dir, src, old, renamed string }{
		{"credentials", "internal/credentials", "", "", ""},
		{"cmdutil", "cmdutil", "", "", ""},
		{"registry", "llm/registry", "resolve.go", "func (r *Registry) ResolveInstancePresence(", "func (r *Registry) simResolveInstancePresence("},
		{"registry", "llm/registry", "instances.go", "func (r *Registry) resolveDefaultRow(", "func (r *Registry) simResolveDefaultRow("},
	} {
		dir, err := filepath.Abs(x.dir)
		if err != nil {
			return err
		}
		text, err := files.ReadFile("files/" + x.file + ".go.txt")
		if err != nil {
			return err
		}
		if err := put(overlay, filepath.Join(dir, "dst_replay.go"), filepath.Join(work, "replay", x.dir, "dst_replay.go"), string(text)); err != nil {
			return err
		}
		if x.src == "" {
			continue
		}
		src := filepath.Join(dir, x.src)
		product, err := current(overlay, src)
		if err != nil {
			return err
		}
		if strings.Count(product, "\n"+x.old) != 1 {
			return fmt.Errorf("%s: no single %s", src, x.old)
		}
		if err := put(overlay, src, filepath.Join(work, "replay", x.dir, x.src), strings.Replace(product, "\n"+x.old, "\n"+x.renamed, 1)); err != nil {
			return err
		}
	}
	return nil
}

// current is the text that a source file has in the build so far.
func current(overlay map[string]string, src string) (string, error) {
	from := src
	if o := overlay[src]; o != "" {
		from = o
	}
	text, err := os.ReadFile(from)
	return string(text), err
}

// put gives a source file another text in the build, kept in the file at.
func put(overlay map[string]string, src, at, text string) error {
	if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
		return err
	}
	overlay[src] = at
	return os.WriteFile(at, []byte(text), 0o644)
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
		kept[id] = raw[id]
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
