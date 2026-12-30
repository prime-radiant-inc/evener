package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const nestedScratchHelperEnv = "EVENER_TEST_NESTED_SCRATCH"

// Inside a sandbox, /tmp lasts only as long as one command, so a session started
// there keeps its named scratch in the outer session's temp directory.
func TestBwrapNestedSessionScratchOutlivesTheCommand(t *testing.T) {
	if os.Getenv(nestedScratchHelperEnv) != "" {
		var unsandboxed *ResolvedPolicy
		base, err := unsandboxed.ScratchBase("", "", "ROOT", "NEW")
		fmt.Printf("base=%s err=%v\n", base, err)
		return
	}
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	work := varTmpDir(t)
	w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeWorkspaceWrite, InfraReadRoots: []string{os.Args[0]}}, work)
	outer := filepath.Join(UserTempDir(clean(t.TempDir())), tmpTreeName, "OUTER")
	if err := os.MkdirAll(outer, 0o700); err != nil {
		t.Fatal(err)
	}
	w, err := NewWrapper(w.Policy(), facts.BwrapPath, SessionDirs{Scratch: t.TempDir(), Tmp: outer})
	if err != nil {
		t.Fatal(err)
	}
	out, err := confineAndRun(t, w, work, "unset EVENER_HOST_TEMP_BASES; "+nestedScratchHelperEnv+"=1 "+os.Args[0]+" -test.run='^"+t.Name()+"$'")
	if want := "base=" + outer + " err=<nil>\n"; err != nil || !strings.Contains(out, want) {
		t.Errorf("%v\n%s\nwant %s", err, out, want)
	}
}
