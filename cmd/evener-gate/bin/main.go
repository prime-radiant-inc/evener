// Command evener-gate says which checks a merge need not run; see package gate.
package main

import (
	"os"

	gate "primeradiant.com/evener/cmd/evener-gate"
)

func main() {
	os.Exit(gate.Run(os.Args[1:], os.Stdout, os.Stderr))
}
