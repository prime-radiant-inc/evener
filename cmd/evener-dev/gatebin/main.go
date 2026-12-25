// Command gatebin is evener-dev with only its `dev` subcommands. The gate
// scripts build it in every CI lane, so it imports no agent package: a change
// under agent/ leaves its build cached.
package main

import (
	"os"

	devcmd "primeradiant.com/evener/cmd/evener-dev"
)

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "dev" {
		args = args[1:]
	}
	os.Exit(devcmd.Run(args, os.Stdin, os.Stdout, os.Stderr))
}
