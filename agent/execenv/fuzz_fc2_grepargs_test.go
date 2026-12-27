package execenv

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// FuzzFc2BuildRipgrepArgs drives buildRipgrepArgsWithFilters — the pure
// ripgrep argument-vector core lifted out of Grep — over adversarial output
// modes, glob filters, patterns, and directories. Oracles (beyond never-panic):
//   - determinism;
//   - the fixed no-heading / no-color / line-buffered prefix is always the first four args;
//   - exactly one output-mode flag is present, at index 4, matching outputMode;
//   - "--null" follows it at index 5, so paths end in a NUL;
//   - "--max-filesize" follows at index 6 with grepMaxFileBytes as its value,
//     mirroring the native reader's per-file cap so an oversized file is
//     treated the same with and without ripgrep;
//   - "-i" appears in the option region iff caseInsensitive (at most once);
//   - "-g" appears iff the glob filter is non-blank, followed immediately by it;
//   - "-C" appears iff contextLines>0 AND outputMode is content/"", followed by
//     the count;
//   - a literal "--" always immediately precedes the pattern, so a pattern that
//     itself looks like a flag is never parsed as one;
//   - the pattern and directory are always the final two args, in that order.
func FuzzFc2BuildRipgrepArgs(f *testing.F) {
	f.Add("content", false, "", "foo", "/root", 0)
	f.Add("files_with_matches", true, "*.go", "bar", "/root/sub", 2)
	f.Add("count", true, "  ", "baz", "rel", 3)
	f.Add("", false, "*.md", "--line-number", "/root", 0) // pattern that looks like a flag
	f.Add("content", false, "", "--font-size-body", "/root", 1)

	f.Fuzz(func(t *testing.T, outputMode string, caseInsensitive bool, globFilter, pattern, dir string, contextLines int) {
		filters := []string(nil)
		if strings.TrimSpace(globFilter) != "" {
			filters = []string{globFilter}
		}
		args := buildRipgrepArgsWithFilters(outputMode, caseInsensitive, filters, pattern, dir, contextLines)

		args2 := buildRipgrepArgsWithFilters(outputMode, caseInsensitive, filters, pattern, dir, contextLines)
		if len(args) != len(args2) {
			t.Fatalf("non-deterministic length: %d vs %d", len(args), len(args2))
		}
		for i := range args {
			if args[i] != args2[i] {
				t.Fatalf("non-deterministic arg[%d]: %q vs %q", i, args[i], args2[i])
			}
		}

		// Minimum shape: 4-arg prefix + 1 mode flag + "--null" +
		// "--max-filesize" + its value + "--" + pattern + dir.
		if len(args) < 11 {
			t.Fatalf("too few args: %v", args)
		}
		wantPrefix := []string{"--no-heading", "--color", "never", "--line-buffered"}
		for i, w := range wantPrefix {
			if args[i] != w {
				t.Fatalf("prefix[%d]=%q, want %q", i, args[i], w)
			}
		}

		// Exactly one output-mode flag, at index 4, matching outputMode.
		var wantMode string
		switch outputMode {
		case "files_with_matches":
			wantMode = "--files-with-matches"
		case "count":
			wantMode = "--count"
		default:
			wantMode = "--line-number"
		}
		if args[4] != wantMode {
			t.Fatalf("mode flag=%q, want %q for outputMode=%q", args[4], wantMode, outputMode)
		}
		if args[5] != "--null" {
			t.Fatalf("arg[5]=%q, want --null: %v", args[5], args)
		}
		if args[6] != "--max-filesize" {
			t.Fatalf("arg[6]=%q, want --max-filesize: %v", args[6], args)
		}
		if args[7] != strconv.Itoa(grepMaxFileBytes) {
			t.Fatalf("arg[7]=%q, want the read cap %d: %v", args[7], grepMaxFileBytes, args)
		}

		// The final three args are always "--", pattern, dir, in that order — the
		// "--" guarantees a dash-prefixed pattern is never mistaken for a flag.
		if args[len(args)-3] != "--" {
			t.Fatalf("third-to-last arg=%q, want a literal \"--\" separator: %v", args[len(args)-3], args)
		}
		if args[len(args)-2] != pattern {
			t.Fatalf("penultimate arg=%q, want pattern %q", args[len(args)-2], pattern)
		}
		if args[len(args)-1] != dir {
			t.Fatalf("final arg=%q, want dir %q", args[len(args)-1], dir)
		}

		// The option region past the fixed --null, --max-filesize, and its
		// value holds only the optional -i, -g<glob>, and -C<n>.
		mid := args[8 : len(args)-3]
		wantI := caseInsensitive
		wantG := strings.TrimSpace(globFilter) != ""
		wantC := contextLines > 0 && (outputMode == "" || outputMode == "content")
		iCount, gCount, cCount := 0, 0, 0
		for j := 0; j < len(mid); j++ {
			switch mid[j] {
			case "-i":
				iCount++
			case "-g":
				gCount++
				if j+1 >= len(mid) {
					t.Fatalf("-g without a following glob value: %v", mid)
				}
				if mid[j+1] != globFilter {
					t.Fatalf("-g value=%q, want %q", mid[j+1], globFilter)
				}
				j++ // skip the glob value
			case "-C":
				cCount++
				if j+1 >= len(mid) {
					t.Fatalf("-C without a following count value: %v", mid)
				}
				if mid[j+1] != strconv.Itoa(contextLines) {
					t.Fatalf("-C value=%q, want %q", mid[j+1], strconv.Itoa(contextLines))
				}
				j++ // skip the count value
			}
		}
		if wantI && iCount != 1 {
			t.Fatalf("caseInsensitive but -i count=%d: %v", iCount, mid)
		}
		if !wantI && iCount != 0 {
			t.Fatalf("not caseInsensitive but -i present: %v", mid)
		}
		if wantG && gCount != 1 {
			t.Fatalf("non-blank glob but -g count=%d: %v", gCount, mid)
		}
		if !wantG && gCount != 0 {
			t.Fatalf("blank glob but -g present: %v", mid)
		}
		if wantC && cCount != 1 {
			t.Fatalf("contextLines=%d, outputMode=%q but -C count=%d: %v", contextLines, outputMode, cCount, mid)
		}
		if !wantC && cCount != 0 {
			t.Fatalf("contextLines=%d, outputMode=%q but -C present: %v", contextLines, outputMode, mid)
		}
	})
}

// FuzzFc2ResolveGrepDir drives resolveGrepDir — the pure directory-resolution core
// shared by Grep's ripgrep and native-fallback arms. Oracles (beyond never-panic):
//   - determinism;
//   - a blank/whitespace path under an absolute root resolves to the root;
//   - an absolute path is returned verbatim (trimmed);
//   - the result is absolute whenever the root is absolute.
func FuzzFc2ResolveGrepDir(f *testing.F) {
	f.Add("", "/root")
	f.Add("   ", "/root")
	f.Add("sub/dir", "/root")
	f.Add("/abs/path", "/root")
	f.Add("rel", "relroot")

	f.Fuzz(func(t *testing.T, path, rootDir string) {
		got := resolveGrepDir(path, rootDir)
		if got2 := resolveGrepDir(path, rootDir); got != got2 {
			t.Fatalf("non-deterministic: %q vs %q", got, got2)
		}

		trimmed := strings.TrimSpace(path)
		if trimmed == "" && filepath.IsAbs(rootDir) {
			if got != rootDir {
				t.Fatalf("blank path under abs root=%q resolved to %q", rootDir, got)
			}
		}
		if filepath.IsAbs(trimmed) && got != trimmed {
			t.Fatalf("abs path %q resolved to %q, want verbatim", trimmed, got)
		}
		if filepath.IsAbs(rootDir) && !filepath.IsAbs(got) {
			t.Fatalf("abs root=%q but result %q is not absolute", rootDir, got)
		}
	})
}
