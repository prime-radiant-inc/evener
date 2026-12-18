package acpprofile

import (
	"fmt"
	"os/exec"
	"slices"
	"strings"
)

// DeclaredEnv returns the environment variable names the profile passes to its
// vendor process.
func (p Profile) DeclaredEnv() []string { return slices.Clone(p.env) }

// Secrets maps each value cmd carries that may be a credential to the
// placeholder that replaces it in diagnostics: the values of the profile's
// declared environment variables and every argument after the program name.
func (p Profile) Secrets(cmd *exec.Cmd) map[string]string {
	secrets := map[string]string{}
	for _, entry := range cmd.Env {
		name, value, ok := strings.Cut(entry, "=")
		if ok && value != "" && slices.Contains(p.env, name) {
			secrets[value] = "$" + name
		}
	}
	for i, arg := range cmd.Args[1:] {
		if arg != "" {
			secrets[arg] = fmt.Sprintf("<arg %d>", i+1)
		}
	}
	return secrets
}
