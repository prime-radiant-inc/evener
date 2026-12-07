// Command appwireswift generates the Evener iOS app's AppWire wire types
// (ios/Packages/EvenerKit/Sources/AppWireTypes/Generated) from the
// declarative catalog in package appwire, the same catalog internal/appwirets
// reflects over for TypeScript. It also writes the conformance corpus that
// proves the Swift agrees with Go: Go-encoded values of every generated type
// (Tests/AppWireTypesTests/Fixtures/conformance.json) and the Swift that maps
// each type name to its decoder (Tests/AppWireTypesTests/Generated).
//
// It is run via `go generate` on the appwire package; TestGeneratedFilesCurrent
// fails when the committed output differs from a fresh run.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

var exitProcess = os.Exit

func main() {
	exitProcess(run(os.Args[1:], os.Stderr))
}

func run(args []string, stderr *os.File) int {
	flags := flag.NewFlagSet("appwireswift", flag.ContinueOnError)
	flags.SetOutput(stderr)
	sources := flags.String("sources", "", "directory for the generated AppWireTypes sources (Sources/AppWireTypes/Generated)")
	tests := flags.String("tests", "", "the AppWireTypesTests directory; receives Generated/ and Fixtures/conformance.json")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *sources == "" || *tests == "" {
		_, _ = fmt.Fprintln(stderr, "appwireswift: -sources and -tests are required")
		return 2
	}
	out := generate()
	if err := writeGeneratedDir(*sources, out.sources); err != nil {
		_, _ = fmt.Fprintln(stderr, "appwireswift:", err)
		return 1
	}
	if err := writeGeneratedDir(filepath.Join(*tests, "Generated"), out.testSources); err != nil {
		_, _ = fmt.Fprintln(stderr, "appwireswift:", err)
		return 1
	}
	if err := os.WriteFile(filepath.Join(*tests, "Fixtures", corpusFileName), out.corpus, 0o644); err != nil {
		_, _ = fmt.Fprintln(stderr, "appwireswift: write corpus:", err)
		return 1
	}
	return 0
}

// generated is one complete generator run.
type generated struct {
	sources     map[string]string
	testSources map[string]string
	corpus      []byte
}

func generate() generated {
	model := buildCatalog()
	return generated{
		sources:     sourceFiles(model),
		testSources: testFiles(model),
		corpus:      buildCorpus(model),
	}
}

// writeGeneratedDir makes dir hold exactly files: each is written, and any
// other .swift file left from an earlier run is removed, so a type that moves
// between files never survives twice.
func writeGeneratedDir(dir string, files map[string]string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if _, keep := files[entry.Name()]; !keep && strings.HasSuffix(entry.Name(), ".swift") {
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(files[name]), 0o644); err != nil {
			return err
		}
	}
	return nil
}
