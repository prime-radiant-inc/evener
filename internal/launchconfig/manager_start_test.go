package launchconfig

import (
	"slices"
	"strings"
	"testing"
)

// TestToArgsManagerIsStartOnly pins the launch contract for the Manager flag.
//
// Manager is a start-time property: the Hub renders it for a fresh spawn and
// never for a resume, because a resumed session restores it from its own
// persisted meta. If ToArgs rendered it unconditionally like the idle deadline,
// a resume that left the field zero would silently demote a Manager session.
func TestToArgsManagerIsStartOnly(t *testing.T) {
	for _, tc := range []struct {
		launch Resolved
		flag   string
	}{
		{Resolved{}, ""},
		{Resolved{Manager: true}, "--manager"},
		{Resolved{Manager: true, ProjectManager: true}, "--project-manager"},
	} {
		args := ToArgs(tc.launch)
		for _, flag := range []string{"--manager", "--project-manager"} {
			i := slices.Index(args, flag)
			if (i >= 0) != (flag == tc.flag) {
				t.Errorf("Manager flag: want %q, got %v", tc.flag, args)
			}
			if i >= 0 && i+1 < len(args) && !strings.HasPrefix(args[i+1], "--") {
				t.Errorf("%s took %q as a value instead of standing alone", flag, args[i+1])
			}
		}
	}
}
