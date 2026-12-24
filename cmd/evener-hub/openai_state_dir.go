package hub

import (
	"primeradiant.com/evener/cmdutil"
)

// openAIStateDirFromEnvMap resolves evener's state root for the hub auth
// controller out of a caller-supplied environment, so a launch env can redirect
// it with XDG_STATE_HOME or by overriding the home directory. The whole chain —
// the state home, the home directory and its Windows spelling, and the error
// when no home can be found — lives in cmdutil and userdirs and is resolved
// against the supplied env rather than the process env, so the hub lands on the
// same root the rest of evener would (#1012).
func openAIStateDirFromEnvMap(env map[string]string) (string, error) {
	return cmdutil.LocalStateRootFromLookup(func(key string) (string, bool) {
		value, ok := env[key]
		return value, ok
	})
}
