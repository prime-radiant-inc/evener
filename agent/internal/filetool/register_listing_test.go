package filetool

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// listingHarness registers the listing tools over a local directory with the
// given name lookup, the way a session does, and executes one call.
func listingHarness(t *testing.T, dir string, name func() string) func(name string, args map[string]any) tool.ExecResult {
	t.Helper()
	reg := tool.NewRegistry()
	err := RegisterListing(reg, (*tool.Registry).Register, Listing{
		Tracker:                 Tracker{TrackRead: func(string) {}},
		ProviderVisibleToolName: name,
	})
	if err != nil {
		t.Fatalf("RegisterListing: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)
	return func(toolName string, args map[string]any) tool.ExecResult {
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatalf("marshal %s args: %v", toolName, err)
		}
		return reg.ExecuteCall(context.Background(), env, llm.ToolCallData{ID: "c1", Name: toolName, Arguments: raw})
	}
}

// The pagination footer names list_dir by whatever the provider calls it at
// the moment of the call, so a model that switched profiles mid-session is
// told to call the tool under its current wire name. The lookup is read per
// call, not fixed at registration.
func TestListDirFooterUsesProviderNameAtExecutionTime(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	current := "list_directory"
	call := listingHarness(t, dir, func() string { return current })

	// A nil lookup leaves the canonical name in the footer.
	canonical := listingHarness(t, dir, nil)("list_dir", map[string]any{"path": dir, "limit": 1.0})
	if !strings.Contains(canonical.Output, "list_dir(offset=1)") {
		t.Fatalf("nil lookup footer = %q, want the canonical name", canonical.Output)
	}

	renamed := call("list_dir", map[string]any{"path": dir, "limit": 1.0})
	if !strings.Contains(renamed.Output, "list_directory(offset=1)") || strings.Contains(renamed.Output, "list_dir(") {
		t.Fatalf("footer = %q, want the provider-visible name only", renamed.Output)
	}

	// The same registered tool reports the new name after a switch.
	current = "ls_workspace"
	switched := call("list_dir", map[string]any{"path": dir, "limit": 1.0})
	if !strings.Contains(switched.Output, "ls_workspace(offset=1)") || strings.Contains(switched.Output, "list_directory(") {
		t.Fatalf("footer after a name switch = %q, want the new provider-visible name", switched.Output)
	}
}

// The file tools run over any environment a caller binds: here a scope
// directory with its own tracker, with no session involved. Reads and
// changes record through the tracker, and the caller's warning (which it
// derives for an existing unread file) prefixes the result it applies to.
func TestFileToolsRunOverACallerBoundScopeWithoutASession(t *testing.T) {
	t.Parallel()
	scope := t.TempDir()
	page := filepath.Join(scope, "MEMORY.md")
	if err := os.WriteFile(page, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tracked := map[string]bool{}
	env := execenv.NewLocalExecutionEnvironment(scope)
	t.Cleanup(env.Cleanup)
	reg := tool.NewRegistry()
	err := RegisterCore(reg, (*tool.Registry).Register, Core{Tracker: Tracker{
		TrackRead: func(path string) { tracked[path] = true },
		TrackChange: func(path string, deleted bool) {
			if !deleted {
				tracked[path] = true
			}
		},
		// The owner warns only for a file that exists and was never read;
		// a new file is exempt.
		ReadBeforeWriteWarning: func(path string) string {
			if tracked[path] || !env.FileExists(path) {
				return ""
			}
			return "[WARNING: not read]\n"
		},
	}})
	if err != nil {
		t.Fatalf("RegisterCore: %v", err)
	}
	call := func(name string, args map[string]any) tool.ExecResult {
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		return reg.ExecuteCall(context.Background(), env, llm.ToolCallData{ID: "c-" + name, Name: name, Arguments: raw})
	}

	read := call("read_file", map[string]any{"file_path": "MEMORY.md"})
	if read.IsError || !tracked[filepath.Join(scope, "MEMORY.md")] && !tracked["MEMORY.md"] {
		t.Fatalf("read = (isError=%t, output=%q), tracked %v", read.IsError, read.Output, tracked)
	}
	edit := call("edit_file", map[string]any{"file_path": "MEMORY.md", "edits": []any{map[string]any{"old_string": "old", "new_string": "new"}}})
	if edit.IsError {
		t.Fatalf("edit after read = %q", edit.Output)
	}
	if strings.Contains(edit.Output, "WARNING") {
		t.Fatalf("edit of a file read in this scope warned: %q", edit.Output)
	}
	write := call("write_file", map[string]any{"file_path": "other.md", "content": "x"})
	if write.IsError || strings.Contains(write.Output, "WARNING") {
		t.Fatalf("write of a new file = %q, want no warning", write.Output)
	}
}
