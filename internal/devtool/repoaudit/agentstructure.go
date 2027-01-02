package repoaudit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/knobtable"
)

const (
	evenerModulePrefix       = "primeradiant.com/evener/"
	agentInternalImportPfx   = evenerModulePrefix + "agent/internal/"
	tinyInternalPkgLineLimit = 200
	maxAgentHostMethods      = 10
)

var coverageLabeledTestRe = regexp.MustCompile(`(^|_)(cov|covtest\d*|covfuzz)(_|\.)`)

// agentStructureCounts holds the structural metrics tracked across agent/ so
// multi-wave cleanup can shrink them without letting regressions creep back in.
type agentStructureCounts struct {
	totalAgentGoFiles            int
	rootAgentGoFiles             int
	sessionStructFields          int
	sessionMethodCount           int
	testConfigHooks              int
	coverageLabeledAgentTests    int
	tinySingleCallerInternalPkgs int
}

// countAgentStructure measures every agent structure metric under root
// (excluding testdata) using Go AST parsing for declarations, methods, and
// imports.
//
// File counts, non-test package line counts, struct field counts, and method
// counts use knobtable.RepoFiles(root, "*.go") (tracked plus untracked
// non-ignored files), matching the other repo-audit ratchets so new worktree
// files are caught before staging.
//
// For tinySingleCallerInternalPkgs, importers are collected only from tracked
// non-testdata .go files (git ls-files, including tracked test files and
// excluding self-imports from the package itself), so an untracked sibling
// test cannot emit a false note suggesting a lower ceiling. Only packages under
// agent/internal/* with at least one non-test .go file and fewer than 200
// non-test Go lines are eligible.
func countAgentStructure(root string) (agentStructureCounts, error) {
	rels, err := knobtable.RepoFiles(root, "*.go")
	if err != nil {
		return agentStructureCounts{}, err
	}

	var (
		counts            agentStructureCounts
		rootAgentNonTest  []string
		tracked           = make(map[string]bool, len(rels))
		internalPkgLines  = map[string]int{}
		internalImporters = map[string]map[string]bool{}
	)

	for _, rel := range rels {
		if knobtable.UnderTestdata(rel) {
			continue
		}
		tracked[rel] = true
		abs := filepath.Join(root, filepath.FromSlash(rel))
		dir := path.Dir(rel)
		base := path.Base(rel)
		isTest := strings.HasSuffix(base, "_test.go")

		if strings.HasPrefix(rel, "agent/") {
			counts.totalAgentGoFiles++
			if dir == "agent" {
				counts.rootAgentGoFiles++
				if !isTest {
					rootAgentNonTest = append(rootAgentNonTest, abs)
				}
			}
			if isTest && coverageLabeledTestRe.MatchString(base) {
				counts.coverageLabeledAgentTests++
			}
			if strings.HasPrefix(dir, "agent/internal/") && !isTest {
				data, err := os.ReadFile(abs)
				if err != nil {
					return agentStructureCounts{}, fmt.Errorf("read %s: %w", rel, err)
				}
				internalPkgLines[dir] += countLines(data)
			}
		}
	}

	trackedRels, err := trackedGoFiles(root)
	if err != nil {
		return agentStructureCounts{}, err
	}
	fset := token.NewFileSet()
	for _, rel := range trackedRels {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		dir := path.Dir(rel)
		file, err := parser.ParseFile(fset, abs, nil, parser.ImportsOnly)
		if err != nil {
			return agentStructureCounts{}, fmt.Errorf("parse imports in %s: %w", rel, err)
		}
		for _, imp := range file.Imports {
			impPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return agentStructureCounts{}, fmt.Errorf("unquote import %s in %s: %w", imp.Path.Value, rel, err)
			}
			if !strings.HasPrefix(impPath, agentInternalImportPfx) {
				continue
			}
			targetDir := strings.TrimPrefix(impPath, evenerModulePrefix)
			if dir == targetDir {
				continue
			}
			if internalImporters[targetDir] == nil {
				internalImporters[targetDir] = map[string]bool{}
			}
			internalImporters[targetDir][dir] = true
		}
	}

	for dir, lines := range internalPkgLines {
		if lines < tinyInternalPkgLineLimit {
			importers := internalImporters[dir]
			if len(importers) == 1 && importers["agent"] {
				counts.tinySingleCallerInternalPkgs++
			}
		}
	}

	if !tracked["agent/session.go"] {
		return agentStructureCounts{}, errors.New("agent/session.go not found in repository inventory")
	}
	sessionFields, err := countStructFields(filepath.Join(root, "agent", "session.go"), "Session")
	if err != nil {
		return agentStructureCounts{}, err
	}
	counts.sessionStructFields = sessionFields

	if !tracked["agent/session_testhooks.go"] {
		return agentStructureCounts{}, errors.New("agent/session_testhooks.go not found in repository inventory")
	}
	testHooks, err := countStructFields(filepath.Join(root, "agent", "session_testhooks.go"), "testConfig")
	if err != nil {
		return agentStructureCounts{}, err
	}
	counts.testConfigHooks = testHooks

	methodCount, err := countMethodsOnType(rootAgentNonTest, "Session")
	if err != nil {
		return agentStructureCounts{}, err
	}
	counts.sessionMethodCount = methodCount

	return counts, nil
}

func countLines(data []byte) int {
	n := bytes.Count(data, []byte{'\n'})
	if len(data) > 0 && data[len(data)-1] != '\n' {
		n++
	}
	return n
}

func countStructFields(filePath, typeName string) (int, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filePath, nil, 0)
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", filePath, err)
	}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok || ts.Name.Name != typeName {
				continue
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				return 0, fmt.Errorf("%s: type %s is not a struct", filePath, typeName)
			}
			count := 0
			if st.Fields != nil {
				for _, field := range st.Fields.List {
					if len(field.Names) == 0 {
						count++
					} else {
						count += len(field.Names)
					}
				}
			}
			return count, nil
		}
	}
	return 0, fmt.Errorf("%s: type %s not found", filePath, typeName)
}

func trackedGoFiles(root string) ([]string, error) {
	cmd := exec.CommandContext(context.Background(), "git", "-C", root, "ls-files", "-z", "--", "*.go")
	cmd.Env = identifier.FilteredGitEnvironment(os.Environ())
	raw, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files in %s: %w", root, err)
	}
	var out []string
	for rel := range strings.SplitSeq(string(raw), "\x00") {
		if rel == "" || knobtable.UnderTestdata(rel) {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		out = append(out, rel)
	}
	return out, nil
}

func countMethodsOnType(paths []string, typeName string) (int, error) {
	fset := token.NewFileSet()
	count := 0
	for _, filePath := range paths {
		file, err := parser.ParseFile(fset, filePath, nil, 0)
		if err != nil {
			return 0, fmt.Errorf("parse %s: %w", filePath, err)
		}
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && scenarioReceiverName(fn.Recv) == typeName {
				count++
			}
		}
	}
	return count, nil
}

// agentStructureRule is a ceiling-only ratchet: exceeding the ceiling fails
// the run so structural growth requires deliberate review, while shrinking below
// it emits a non-failing NOTE so concurrent cleanup PRs do not conflict.
type agentStructureRule struct {
	name    string
	what    string
	ceiling int
	advice  string
	count   func(agentStructureCounts) int
}

func (r agentStructureRule) report(a *audit, found int) {
	switch {
	case found > r.ceiling:
		a.Errorf("%s: %d %s, ceiling %d. %s", r.name, found, r.what, r.ceiling, r.advice)
	case found < r.ceiling:
		a.Notef("%s: %d %s, ceiling %d. Tighten the ceiling in internal/devtool/repoaudit/agentstructure.go at the next wave boundary.",
			r.name, found, r.what, r.ceiling)
	}
}

func agentStructureRatchets(a *audit) {
	counts, err := countAgentStructure(".")
	if err != nil {
		a.Fatalf("count agent structure: %v", err)
	}
	for _, rule := range agentStructureRules {
		rule.report(a, rule.count(counts))
	}
	checkAgentHostInterfaces(a, ".")
}

type hostInterfaceInfo struct {
	file             string
	name             string
	methodCount      int
	forbiddenMethods []string
}

func isForbiddenHostMethod(name string) bool {
	switch name {
	case "Lock", "Unlock", "LockMetaSave", "UnlockMetaSave":
		return true
	}
	return strings.HasSuffix(name, "Locked")
}

func scanAgentHostInterfaces(root string) ([]hostInterfaceInfo, error) {
	rels, err := knobtable.RepoFiles(root, "*.go")
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	var found []hostInterfaceInfo
	for _, rel := range rels {
		if knobtable.UnderTestdata(rel) || !strings.HasPrefix(rel, "agent/internal/") || strings.HasSuffix(path.Base(rel), "_test.go") {
			continue
		}
		abs := filepath.Join(root, filepath.FromSlash(rel))
		file, err := parser.ParseFile(fset, abs, nil, 0)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", rel, err)
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, spec := range gen.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || !strings.HasSuffix(ts.Name.Name, "Host") {
					continue
				}
				iface, ok := ts.Type.(*ast.InterfaceType)
				if !ok {
					continue
				}
				info := hostInterfaceInfo{
					file: rel,
					name: ts.Name.Name,
				}
				if iface.Methods != nil {
					for _, field := range iface.Methods.List {
						for _, ident := range field.Names {
							info.methodCount++
							if isForbiddenHostMethod(ident.Name) {
								info.forbiddenMethods = append(info.forbiddenMethods, ident.Name)
							}
						}
					}
				}
				found = append(found, info)
			}
		}
	}
	return found, nil
}

func checkAgentHostInterfaces(a *audit, root string) {
	interfaces, err := scanAgentHostInterfaces(root)
	if err != nil {
		a.Fatalf("scan agent/internal Host interfaces: %v", err)
	}
	for _, info := range interfaces {
		if len(info.forbiddenMethods) > 0 {
			a.Errorf("%s: interface %s exposes forbidden lock method(s) %s. Host interfaces must be lock-free; implementations own their own locking.",
				info.file, info.name, strings.Join(info.forbiddenMethods, ", "))
		}
		if (info.name == "Host" || info.name == "SessionHost") && info.methodCount > maxAgentHostMethods {
			a.Errorf("%s: interface %s has %d methods, max %d. Pass immutable config/seams via a Deps struct and keep Host focused on narrow dynamic callbacks.",
				info.file, info.name, info.methodCount, maxAgentHostMethods)
		}
	}
}

var agentStructureRules = []agentStructureRule{
	{
		name:    "totalAgentGoFiles",
		what:    "Go files under agent/ (excluding testdata)",
		ceiling: 1536,
		advice:  "Avoid adding new Go files under agent/ without consolidating existing ones, or raise the ceiling in internal/devtool/repoaudit/agentstructure.go with the reason in the commit.",
		count:   func(c agentStructureCounts) int { return c.totalAgentGoFiles },
	},
	{
		name:    "rootAgentGoFiles",
		what:    "Go files directly in agent/",
		ceiling: 208,
		advice:  "Avoid adding new Go files directly in agent/; consolidate into an existing file or subpackage, or raise the ceiling in internal/devtool/repoaudit/agentstructure.go with the reason in the commit.",
		count:   func(c agentStructureCounts) int { return c.rootAgentGoFiles },
	},
	{
		name:    "sessionStructFields",
		what:    "fields on Session struct in agent/session.go",
		ceiling: 270,
		advice:  "Avoid growing the Session god struct; group cohesive state or extract a collaborator, or raise the ceiling in internal/devtool/repoaudit/agentstructure.go with the reason in the commit.",
		count:   func(c agentStructureCounts) int { return c.sessionStructFields },
	},
	{
		name:    "sessionMethodCount",
		what:    "methods on Session or *Session across non-test agent/*.go",
		ceiling: 1478,
		advice:  "Avoid growing Session's method surface; move cohesive behavior to a helper or collaborator, or raise the ceiling in internal/devtool/repoaudit/agentstructure.go with the reason in the commit.",
		count:   func(c agentStructureCounts) int { return c.sessionMethodCount },
	},
	{
		name:    "testConfigHooks",
		what:    "fields on testConfig struct in agent/session_testhooks.go",
		ceiling: 101,
		advice:  "Avoid adding new testConfig injection hooks; test through real boundaries instead, or raise the ceiling in internal/devtool/repoaudit/agentstructure.go with the reason in the commit.",
		count:   func(c agentStructureCounts) int { return c.testConfigHooks },
	},
	{
		name:    "coverageLabeledAgentTests",
		what:    "coverage-labeled *_test.go files under agent/ (excluding testdata)",
		ceiling: 0,
		advice:  "Fold tests into the suite that owns the behavior rather than adding cov/covtest/covfuzz-named test files.",
		count:   func(c agentStructureCounts) int { return c.coverageLabeledAgentTests },
	},
	{
		name:    "tinySingleCallerInternalPkgs",
		what:    "agent/internal/* packages with <200 non-test Go lines imported only by agent",
		ceiling: 0,
		advice:  "Avoid adding tiny single-caller agent/internal/* packages; keep the code in agent or consolidate with an existing package, or raise the ceiling in internal/devtool/repoaudit/agentstructure.go with the reason in the commit.",
		count:   func(c agentStructureCounts) int { return c.tinySingleCallerInternalPkgs },
	},
}
