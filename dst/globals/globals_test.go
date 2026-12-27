package globals_test

import (
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/mod/module"
	"golang.org/x/mod/zip"

	"primeradiant.com/evener/dst/globals"
)

const fixtureTags = "fixturetag"

// fixtureVars is process state of the standard library that the fixture uses.
// It leaves net/http out, which would dominate the build time.
var fixtureVars = map[string]string{
	"os.Args": "process", "log.std": "process", "log/slog.defaultLogger": "process", "flag.CommandLine": "process",
}

func fixtureConfig(dir, cache, out string) globals.Config {
	return globals.Config{
		Dir: dir, Root: "./cmd/prog", Tags: []string{fixtureTags}, Env: []string{"GOWORK=off"},
		CacheDir: cache, OutDir: out, Vars: fixtureVars, StubSimrt: true,
	}
}

// driver gives the fixture nodes. It is added after the rewrite, like the
// simulator's own entry point.
const driver = `package main

import "simrt"

func init() {
	inNode = func(node int, fresh bool, f func()) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			simrt.Run(int32(node), func() {
				if fresh {
					simInitAllGlobals()
				}
				f()
			})
		}()
		<-done
	}
}
`

func goTool(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off", "GOFLAGS=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

type snapshots map[string]map[string]string

func runFixture(t *testing.T, bin, mode string) snapshots {
	t.Helper()
	cmd := exec.Command(bin, "one", "two")
	cmd.Env = append(os.Environ(), "FIXTURE_MODE="+mode)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v", filepath.Base(bin), err)
	}
	var s snapshots
	if err := json.Unmarshal(out, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func requireSame(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	if len(want) == 0 {
		t.Fatalf("%s: nothing to compare with", what)
	}
	for _, k := range slices.Sorted(maps.Keys(want)) {
		if got[k] != want[k] {
			t.Errorf("%s: %s = %s, want %s", what, k, got[k], want[k])
		}
	}
}

func TestNodesHaveTheirOwnVariables(t *testing.T) {
	dir, err := filepath.Abs("testdata/fixture")
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	overlay, report, err := globals.Rewrite(fixtureConfig(dir, filepath.Join(tmp, "cache"), filepath.Join(tmp, "out")))
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Warnings) > 0 {
		t.Errorf("warnings: %q", report.Warnings)
	}
	driverFile := filepath.Join(tmp, "driver.go")
	if err := os.WriteFile(driverFile, []byte(driver), 0o644); err != nil {
		t.Fatal(err)
	}
	overlay[filepath.Join(dir, "cmd", "prog", "driver.go")] = driverFile
	data, err := json.Marshal(map[string]any{"Replace": overlay})
	if err != nil {
		t.Fatal(err)
	}
	overlayFile := filepath.Join(tmp, "overlay.json")
	if err := os.WriteFile(overlayFile, data, 0o644); err != nil {
		t.Fatal(err)
	}
	plainBin, nodeBin := filepath.Join(tmp, "plain"), filepath.Join(tmp, "nodes")
	goTool(t, dir, "build", "-tags", fixtureTags, "-o", plainBin, "./cmd/prog")
	goTool(t, dir, "build", "-tags", fixtureTags, "-overlay", overlayFile, "-o", nodeBin, "./cmd/prog")

	plain := runFixture(t, plainBin, "plain")
	for k, v := range plain["mutated"] {
		constant := []string{"aliased", "callSite", "digits", "errOne", "files", "hello", "other.Names", "panicLine", "vowels", "args"}
		if (plain["start"][k] == v) != slices.Contains(constant, k) {
			t.Fatalf("fixture: %s changed: %t", k, plain["start"][k] != v)
		}
	}

	single := runFixture(t, nodeBin, "plain")
	requireSame(t, "rewritten program as one process, start", single["start"], plain["start"])
	requireSame(t, "rewritten program as one process, mutated", single["mutated"], plain["mutated"])

	nodes := runFixture(t, nodeBin, "nodes")
	for name, want := range map[string]string{
		"start":            "start",
		"node 1 start":     "start",
		"node 1 mutated":   "mutated",
		"node 2 start":     "start",
		"node 1 later":     "mutated",
		"node 1 restarted": "start",
		"node 0 later":     "start",
	} {
		requireSame(t, name, nodes[name], plain[want])
	}
}

func TestDecisions(t *testing.T) {
	dir, err := filepath.Abs("testdata/fixture")
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	_, report, err := globals.Rewrite(fixtureConfig(dir, filepath.Join(tmp, "cache"), filepath.Join(tmp, "out")))
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, v := range report.Vars {
		if v.Package != "fixture.test/decide" {
			continue
		}
		seen++
		if want := strings.HasPrefix(v.Name, "node"); v.PerNode != want {
			t.Errorf("%s: per-node %t, want %t (%s)", v.Name, v.PerNode, want, v.Reason)
		}
	}
	if seen < 50 {
		t.Errorf("only %d variables decided", seen)
	}
}

// proxyModule puts a module into a module proxy on disk.
func proxyModule(t *testing.T, proxy, path, version string, files map[string]string) {
	t.Helper()
	src := t.TempDir()
	writeTree(t, src, files)
	dir := filepath.Join(proxy, path, "@v")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTree(t, dir, map[string]string{
		version + ".info": `{"Version":"` + version + `"}`, version + ".mod": files["go.mod"], "list": version + "\n",
	})
	f, err := os.Create(filepath.Join(dir, version+".zip"))
	if err != nil {
		t.Fatal(err)
	}
	if err := zip.CreateFromDir(f, module.Version{Path: path, Version: version}, src); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		name = filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDependenciesInTheModuleCache(t *testing.T) {
	tmp := t.TempDir()
	proxy, dir := filepath.Join(tmp, "proxy"), filepath.Join(tmp, "main")
	proxyModule(t, proxy, "dep.test/count", "v1.0.0", map[string]string{
		"go.mod":        "module dep.test/count\n\ngo 1.27\n",
		"LICENSE":       "none\n",
		"greeting.txt":  "hello",
		"count.go":      "package count\n\nimport (\n\t_ \"embed\"\n\t\"os\"\n)\n\n//go:embed greeting.txt\nvar greeting string\n\nvar selected, beside int\n\nvar other int\n\nvar first = os.Args[0]\n\nfunc init() { selected = 10 }\n\nfunc Next() (int, int, string) { selected++; other++; beside++; return selected, other, greeting + first }\n",
		"count_test.go": "package count\n",
	})
	writeTree(t, dir, map[string]string{
		"go.mod":  "module main.test\n\ngo 1.27\n\nrequire dep.test/count v1.0.0\n",
		"main.go": "package main\n\nimport (\n\t\"fmt\"\n\n\t\"dep.test/count\"\n)\n\nvar inNode = func(node int, fresh bool, f func()) { f() }\n\nfunc main() {\n\tfor _, n := range []struct {\n\t\tnode  int\n\t\tfresh bool\n\t}{{1, true}, {1, false}, {2, true}, {1, false}, {1, true}} {\n\t\tinNode(n.node, n.fresh, func() {\n\t\t\ts, o, g := count.Next()\n\t\t\tfmt.Println(s, o, len(g) > len(\"hello\"))\n\t\t})\n\t}\n}\n",
	})
	env := []string{"GOWORK=off", "GOFLAGS=-modcacherw", "GOPROXY=file://" + proxy, "GONOSUMDB=*", "GONOSUMCHECK=1", "GOMODCACHE=" + filepath.Join(tmp, "cache")}
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = dir
		cmd.Env = append(append(os.Environ(), "CGO_ENABLED=0"), env...)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%q: %v\n%s", args, err, &stderr)
		}
		return string(out)
	}
	run("go", "mod", "tidy")
	removed := filepath.Join(dir, "removed.go")
	writeTree(t, dir, map[string]string{"removed.go": "package main\n\nvar _ = undefined\n"})
	overlay, report, err := globals.Rewrite(globals.Config{
		Dir: dir, Root: ".", Overlay: map[string]string{removed: ""}, Env: env, OutDir: filepath.Join(tmp, "out"), CacheDir: filepath.Join(tmp, "facts"), ModDir: filepath.Join(tmp, "mod"),
		Vars: map[string]string{"dep.test/count.selected": "counts", "os.Args": "process"}, StubSimrt: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	perNode := map[string]bool{}
	for _, v := range report.Vars {
		if v.PerNode {
			perNode[v.Name] = true
		}
	}
	if !perNode["selected"] || !perNode["beside"] || !perNode["first"] || perNode["other"] || perNode["greeting"] {
		t.Errorf("per-node variables: %v", perNode)
	}
	writeTree(t, tmp, map[string]string{"driver.go": driver})
	overlay[filepath.Join(dir, "driver.go")] = filepath.Join(tmp, "driver.go")
	data, err := json.Marshal(map[string]any{"Replace": overlay})
	if err != nil {
		t.Fatal(err)
	}
	writeTree(t, tmp, map[string]string{"overlay.json": string(data)})
	run("go", "build", "-overlay", filepath.Join(tmp, "overlay.json"), "-o", filepath.Join(tmp, "nodes"), ".")
	want := "11 1 true\n12 2 true\n11 3 true\n13 4 true\n11 5 true\n"
	if got := run(filepath.Join(tmp, "nodes")); got != want {
		t.Errorf("got:\n%swant:\n%s", got, want)
	}
}

// TestIncrementalRun changes one function body and then one exported
// declaration, and compares each run's output with a run from nothing.
func TestIncrementalRun(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "src")
	fixture, err := filepath.Abs("testdata/fixture")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(dir, os.DirFS(fixture)); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(tmp, "cache")
	rewrite := func(cache, out string) (map[string]string, globals.Stats) {
		t.Helper()
		overlay, report, err := globals.Rewrite(fixtureConfig(dir, cache, out))
		if err != nil {
			t.Fatal(err)
		}
		files := map[string]string{}
		for from, to := range overlay {
			data, err := os.ReadFile(to)
			if err != nil {
				t.Fatal(err)
			}
			files[from] = string(data)
		}
		return files, report.Stats
	}
	before, _ := rewrite(cache, filepath.Join(tmp, "out"))
	if _, stats := rewrite(cache, filepath.Join(tmp, "out")); stats.Checked != 0 || stats.Written != 0 {
		t.Errorf("nothing changed: %d packages checked, %d files written", stats.Checked, stats.Written)
	}
	lib := filepath.Join(dir, "decide", "lib", "lib.go")
	for i, step := range []struct {
		text    string
		checked int
	}{
		{"package lib\n\nfunc Write(m map[string]int) { m[\"b\"] = 1 }\n", 1},
		{"package lib\n\nfunc Write(m map[string]int) { _ = m }\n\nvar Added int\n", 2},
	} {
		if err := os.WriteFile(lib, []byte(step.text), 0o644); err != nil {
			t.Fatal(err)
		}
		got, stats := rewrite(cache, filepath.Join(tmp, "out"))
		if stats.Checked != step.checked {
			t.Errorf("step %d: %d packages checked, want %d", i, stats.Checked, step.checked)
		}
		want, _ := rewrite(t.TempDir(), filepath.Join(tmp, "out-fresh"))
		if !maps.Equal(got, want) {
			t.Errorf("step %d: an incremental run gives another result than one from nothing", i)
		}
		if i == 1 && maps.Equal(got, before) {
			t.Error("the change did not reach the output")
		}
	}
}
