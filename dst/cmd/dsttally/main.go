// Command dsttally adds up the files that the crash simulator's -sum wrote, on
// one machine or on many, and says which seeds have not run.
package main

import (
	"flag"
	"fmt"
	"os"

	"primeradiant.com/evener/dst/tally"
)

func main() {
	var want tally.Ranges
	flag.TextVar(&want, "seeds", tally.Ranges{}, "the seeds that were to run, such as 1-10000000: say which of them are missing")
	out := flag.String("o", "", "write the total to this file, which can be added up again")
	flag.Parse()

	all, wrong := &tally.Tally{}, false
	for _, file := range flag.Args() {
		if err := add(all, file); err != nil {
			fmt.Fprintf(os.Stderr, "left out %v\n", err)
			wrong = true
		}
	}
	if len(all.Parts) > 1 {
		fmt.Println("These are runs of several commits, clients or flags. Each is counted by itself.")
	}
	all.Print(os.Stdout)
	if len(all.Parts) == 0 {
		fmt.Println("No runs.")
	}
	if want.Len() > 0 {
		for _, p := range all.Parts {
			missing, more := want.Without(p.Done), p.Done.Without(want)
			fmt.Printf("%s, clients %s: %d of %d seeds have run, %d are missing\n", p.Commit, p.Clients, want.Len()-missing.Len(), want.Len(), missing.Len())
			if missing.Len() > 0 {
				fmt.Printf("missing: %s\n", missing)
			}
			if more.Len() > 0 {
				fmt.Printf("not asked for: %s\n", more)
			}
		}
	}
	if *out != "" {
		if err := all.Write(*out); err != nil {
			fmt.Fprintln(os.Stderr, err)
			wrong = true
		}
	}
	if wrong {
		os.Exit(1)
	}
}

// add merges a file into all, or nothing of it: what counts a seed for the
// second time cannot be taken apart.
func add(all *tally.Tally, file string) error {
	if _, err := os.Stat(file); err != nil {
		return err
	}
	t, err := tally.Read(file)
	if err != nil {
		return err
	}
	if err := all.Merge(t); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	return nil
}
