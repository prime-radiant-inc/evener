package repoaudit

import (
	"os"
	"path/filepath"
	"strings"
)

// The disposable iPhone hub runs with the shared isolated environment.
func runnerIsolationUsesSharedUnsetHelper(a *audit) {
	read := func(rel string) string {
		data, err := os.ReadFile(rel)
		if err != nil {
			a.Fatalf("reading %s: %v", rel, err)
		}
		return string(data)
	}
	lib := read(filepath.Join("scripts", "lib", "e2e-lib.sh"))
	runner := read(filepath.Join("ios", "scripts", "test-live.sh"))

	// e2e_isolate_home uses the helper and carries no unset list of its own.
	isolate := func(name string) string {
		at := strings.Index(lib, name+"() {")
		if at < 0 {
			a.Fatalf("e2e-lib.sh defines no %s", name)
		}
		until := strings.Index(lib[at:], "\n}")
		if until < 0 {
			a.Fatalf("cannot find the end of %s in e2e-lib.sh", name)
		}
		return lib[at : at+until]
	}("e2e_isolate_home")
	if !strings.Contains(isolate, "e2e_unset_evener_env") {
		a.Errorf("e2e_isolate_home does not use the shared helper, so its list can drift")
	}
	if strings.Contains(isolate, "unset EVENER_") {
		a.Errorf("e2e_isolate_home keeps its own unset list alongside the shared helper")
	}

	if !strings.Contains(runner, "e2e_isolate_home") {
		a.Errorf("test-live.sh must isolate its disposable hub")
	}
}
