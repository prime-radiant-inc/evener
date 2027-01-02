// Command appwireschema publishes the Evener AppWire protocol as JSON
// (docs/appwire-protocol.json): every method, notification and wire type, read
// from the declarative catalog in package appwire that internal/appwirets and
// internal/appwireswift also reflect over. Clients in other languages generate
// their types from it.
//
// It is run via `go generate` on the appwire package; TestGeneratedFileCurrent
// fails when the committed output differs from a fresh run.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	"primeradiant.com/evener/internal/appwiregen"
)

var exitProcess = os.Exit

func main() {
	exitProcess(run(os.Args[1:], os.Stderr))
}

func run(args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("appwireschema", flag.ContinueOnError)
	flags.SetOutput(stderr)
	out := flags.String("out", "", "file to write the protocol description to (docs/appwire-protocol.json)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *out == "" {
		_, _ = fmt.Fprintln(stderr, "appwireschema: -out is required")
		return 2
	}
	if err := write(*out); err != nil {
		_, _ = fmt.Fprintln(stderr, "appwireschema:", err)
		return 1
	}
	return 0
}

func write(path string) error {
	schema, err := build(appwiregen.UncataloguedRoots()...)
	if err != nil {
		return err
	}
	data, err := encode(schema)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}
