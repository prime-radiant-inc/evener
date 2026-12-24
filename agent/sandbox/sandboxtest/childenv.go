package sandboxtest

import (
	"io"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// ConfinedChildEnv returns the environment a confined command's child observes:
// the launcher's own environment (cmd.Env) with the private child-env channel
// that sandbox.Wrapper.Confine attached applied over it. It reads the bwrap
// --args records or the Seatbelt reader's "-NAME"/"+NAME=VALUE" records,
// whichever the command's argv calls for, decoding them itself so a test proves
// the wire format rather than reusing the encoder. A command with no channel
// observes its launcher environment unchanged.
func ConfinedChildEnv(t testing.TB, cmd *exec.Cmd) map[string]string {
	t.Helper()
	env := map[string]string{}
	for _, kv := range cmd.Env {
		if name, value, ok := strings.Cut(kv, "="); ok {
			env[name] = value
		}
	}
	if len(cmd.ExtraFiles) == 0 {
		return env
	}
	f := cmd.ExtraFiles[len(cmd.ExtraFiles)-1]
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("seek private child-env fd: %v", err)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read private child-env fd: %v", err)
	}
	records := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
	// The Seatbelt backend applies the channel through /usr/bin/perl after its
	// separator; bwrap reads it itself.
	if !slices.Contains(cmd.Args, "/usr/bin/perl") {
		for i := 0; i < len(records); {
			switch {
			case records[i] == "--setenv" && i+2 < len(records):
				env[records[i+1]] = records[i+2]
				i += 3
			case records[i] == "--unsetenv" && i+1 < len(records):
				delete(env, records[i+1])
				i += 2
			default:
				t.Fatalf("malformed bwrap child-env records: %q", records)
			}
		}
		return env
	}
	for _, rec := range records {
		switch {
		case strings.HasPrefix(rec, "-"):
			delete(env, rec[1:])
		case strings.HasPrefix(rec, "+"):
			name, value, ok := strings.Cut(rec[1:], "=")
			if !ok {
				t.Fatalf("malformed seatbelt child-env record %q", rec)
			}
			env[name] = value
		default:
			t.Fatalf("unexpected seatbelt child-env record %q", rec)
		}
	}
	return env
}
