package worktree

// gitWorktreeMutations are the `git worktree` subcommands that change state;
// their stdout is progress diagnostic, not records.
var gitWorktreeMutations = map[string]bool{
	"add": true, "remove": true, "prune": true, "lock": true,
	"unlock": true, "move": true, "repair": true,
}

// OutputIsParsed reports whether an invocation's stdout is decoded as
// records, so a truncated capture must be refused rather than read as if whole.
// Only the state-changing subcommands are treated as unparsed; an unknown
// command defaults to parsed, so a new record read added later is refused by
// default rather than silently accepted.
func OutputIsParsed(args []string) bool {
	if len(args) == 0 {
		return true
	}
	if args[0] == "worktree" {
		if len(args) < 2 {
			return true
		}
		return !gitWorktreeMutations[args[1]]
	}
	if args[0] == "branch" {
		for _, a := range args[1:] {
			switch a {
			case "-d", "-D", "--delete", "-m", "-M", "--move", "-c", "-C", "--copy":
				return false
			}
		}
	}
	return true
}
