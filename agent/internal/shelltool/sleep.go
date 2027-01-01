package shelltool

import (
	"regexp"
	"strings"
)

var (
	sleepSegment  = regexp.MustCompile(`^(exec +|command +)?(/usr/bin/|/bin/)?sleep +([0-9]+(\.[0-9]+)?[smhd]?|infinity)$`)
	fillerSegment = regexp.MustCompile(`^(echo|printf)( +[^ ].*)?$|^(true|:)$`)
	loopHeader    = regexp.MustCompile(`^(while +(true|:)|for +[A-Za-z_][A-Za-z0-9_]* +in +[A-Za-z0-9_{}. ]+)$`)
)

// IsSleepOnlyCommand reports whether command does nothing but sleep: sleep
// segments, optionally with echo/printf/true filler, or a bare loop whose body
// is only sleep. It is deliberately conservative: any construct it does not
// recognise (pipes, redirects, substitution, other commands) means the command
// may be doing real work, so it is allowed. Quotes count as such a construct: a
// quoted string may hold separators that are text, not commands.
func IsSleepOnlyCommand(command string) bool {
	if strings.ContainsAny(command, "`|<>\\()'\"") || strings.Contains(command, "$") {
		return false
	}
	command = strings.ReplaceAll(command, "&&", ";")
	if strings.Contains(command, "&") {
		return false
	}
	command = strings.ReplaceAll(command, "\n", ";")
	sleeps, filler, loops := 0, 0, false
	for seg := range strings.SplitSeq(command, ";") {
		seg = strings.Join(strings.Fields(seg), " ")
		seg = strings.TrimPrefix(seg, "do ")
		switch {
		case seg == "" || seg == "do" || seg == "done":
			loops = loops || seg != ""
		case loopHeader.MatchString(seg):
			loops = true
		case sleepSegment.MatchString(seg):
			sleeps++
		case fillerSegment.MatchString(seg):
			filler++
		default:
			return false
		}
	}
	return sleeps > 0 && (!loops || filler == 0)
}
