// Command dstglobals writes a go build overlay in which every simulated process
// has its own copy of the program's package-level variables.
//
//	dstglobals -tags evenerfuzz,faketime -out /tmp/g/out -cache /tmp/g/cache \
//	    -o /tmp/g/overlay.json -report /tmp/g/report.txt ./cmd/evener
//	CGO_ENABLED=0 go build -tags evenerfuzz,faketime -overlay /tmp/g/overlay.json ./cmd/evener
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/dst/globals"
)

type list []string

func (l *list) String() string { return strings.Join(*l, ",") }
func (l *list) Set(s string) error {
	*l = append(*l, strings.Split(s, ",")...)
	return nil
}

func main() {
	if err := run(os.Args[1:], os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "dstglobals:", err)
		os.Exit(1)
	}
}

func run(args []string, stderr io.Writer) error {
	var cfg globals.Config
	fs := flag.NewFlagSet("dstglobals", flag.ExitOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "usage: dstglobals -out dir -cache dir -o overlay.json [flags] ./cmd/program")
		fs.PrintDefaults()
	}
	var tags, include, exclude, vars, buildFlags list
	fs.StringVar(&cfg.Dir, "C", ".", "workspace directory")
	fs.StringVar(&cfg.OutDir, "out", "", "directory for rewritten files")
	fs.StringVar(&cfg.CacheDir, "cache", "", "directory for reusable analysis results; share it between trees")
	fs.StringVar(&cfg.Simrt, "simrt", "simrt", "import path of the runtime support package")
	fs.BoolVar(&cfg.StubSimrt, "stub", false, "add a stand-in runtime support package to the overlay")
	fs.BoolVar(&cfg.Survey, "survey", false, "only report")
	fs.IntVar(&cfg.Jobs, "j", 0, "parallel analysis jobs (default: number of CPUs)")
	fs.Var(&tags, "tags", "build tags, comma separated")
	fs.Var(&buildFlags, "buildflag", "extra go list flag, repeatable")
	fs.Var(&include, "include", "further import path patterns to rewrite, comma separated, such as net/http")
	fs.Var(&vars, "vars", "further single variables, comma separated, such as net/http.DefaultTransport; \"none\" for no library variables (default: a built-in list of process-wide state)")
	fs.Var(&exclude, "exclude", "import path patterns to leave alone (default: the simulator itself)")
	base := fs.String("overlay", "", "overlay JSON to build on")
	overrides := fs.String("overrides", "", `JSON file {"import/path.Var": {"shared": bool, "reason": "..."}}`)
	out := fs.String("o", "", "overlay JSON to write")
	reportText := fs.String("report", "", "text report to write")
	reportJSON := fs.String("report-json", "", "JSON report to write")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || *out == "" || cfg.OutDir == "" || cfg.CacheDir == "" {
		fs.Usage()
		return errors.New("need one package, -out, -cache and -o")
	}
	cfg.Root = fs.Arg(0)
	cfg.Tags, cfg.Include, cfg.Exclude, cfg.BuildFlags = tags, include, exclude, buildFlags
	if len(vars) > 0 {
		cfg.Vars = map[string]string{}
	}
	for _, v := range vars {
		if v != "none" {
			cfg.Vars[v] = "named on the command line"
		}
	}
	if *base != "" {
		var in struct{ Replace map[string]string }
		if err := readJSON(*base, &in); err != nil {
			return err
		}
		cfg.Overlay = in.Replace
	}
	if *overrides != "" {
		if err := readJSON(*overrides, &cfg.Overrides); err != nil {
			return err
		}
	}
	overlay, report, err := globals.Rewrite(cfg)
	if err != nil {
		return err
	}
	if !cfg.Survey {
		if err := writeJSON(*out, struct{ Replace map[string]string }{overlay}); err != nil {
			return err
		}
	}
	if *reportJSON != "" {
		if err := writeJSON(*reportJSON, report); err != nil {
			return err
		}
	}
	if *reportText != "" {
		f, err := os.Create(*reportText)
		if err != nil {
			return err
		}
		if err := report.WriteText(f); err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	per, shared := report.Count()
	s := report.Stats
	_, _ = fmt.Fprintf(stderr, "%d per-node, %d shared variables; %d warnings; %d of %d packages checked, %d imported, %d files written\n",
		per, shared, len(report.Warnings), s.Checked, s.Packages, s.Imported, s.Written)
	_, _ = fmt.Fprintf(stderr, "metadata %v, analyse %v, classify %v, rewrite %v, total %v\n",
		s.Metadata.Round(1e6), s.Analyse.Round(1e6), s.Classify.Round(1e6), s.Rewrite.Round(1e6), s.Total.Round(1e6))
	return nil
}

func readJSON(name string, v any) error {
	data, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func writeJSON(name string, v any) error {
	data, err := json.MarshalIndent(v, "", "\t")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	return os.WriteFile(name, append(data, '\n'), 0o644)
}
