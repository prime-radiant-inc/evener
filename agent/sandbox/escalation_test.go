package sandbox

import "testing"

// TestNewEscalationRequest: the approval card for a denial names exactly what an
// approval reaches. A file-tool denial is precise and did not run; a denial that
// carries a command is a shell denial that may have partly run; a symlinked
// request shows the resolved target with the spelling asked for; a sensitive
// path is never shown.
func TestNewEscalationRequest(t *testing.T) {
	t.Parallel()
	t.Run("file tool", func(t *testing.T) {
		t.Parallel()
		got := NewEscalationRequest("esc_1", &DeniedError{Mode: ModeReadOnly, Tool: "write_file", Path: "/wt/f"})
		want := EscalationRequest{ID: "esc_1", Mode: ModeReadOnly, Tool: "write_file", Kind: EscalationFileTool, DeniedPath: "/wt/f"}
		if got != want {
			t.Errorf("request = %+v, want %+v", got, want)
		}
	})
	t.Run("shell", func(t *testing.T) {
		t.Parallel()
		d := &DeniedError{Mode: ModeRestricted, Tool: "shell", Path: "/etc/x", Command: "cat /etc/x", OutputSoFar: "partial"}
		got := NewEscalationRequest("esc_2", d)
		want := EscalationRequest{
			ID: "esc_2", Mode: ModeRestricted, Tool: "shell", Kind: EscalationShell, DeniedPath: "/etc/x",
			Command: "cat /etc/x", OutputSoFar: "partial", PartiallyRan: true,
		}
		if got != want {
			t.Errorf("request = %+v, want %+v", got, want)
		}
	})
	t.Run("symlinked path", func(t *testing.T) {
		t.Parallel()
		got := NewEscalationRequest("esc_3", &DeniedError{Tool: "write_file", Path: "/wt/link/out", GrantTarget: "/real/out"})
		if got.DeniedPath != "/real/out" || got.RequestedPath != "/wt/link/out" {
			t.Errorf("request = target %q requested %q, want /real/out and /wt/link/out", got.DeniedPath, got.RequestedPath)
		}
	})
	t.Run("sensitive path", func(t *testing.T) {
		t.Parallel()
		got := NewEscalationRequest("esc_4", &DeniedError{Tool: "read_file", Path: "/fixture-home/u/.ssh/id_rsa", GrantTarget: "/real/id_rsa", Sensitive: true})
		if got.DeniedPath == "/fixture-home/u/.ssh/id_rsa" || got.DeniedPath == "/real/id_rsa" || got.RequestedPath != "" {
			t.Errorf("request exposes a sensitive path: %+v", got)
		}
	})
}
