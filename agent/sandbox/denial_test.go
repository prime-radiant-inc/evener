package sandbox

import (
	"errors"
	"strings"
	"testing"
)

func TestAsDenied(t *testing.T) {
	t.Parallel()
	for _, err := range []error{nil, errors.New("other")} {
		d, ok := AsDenied(err)
		if ok || d != nil {
			t.Fatalf("AsDenied(%v) = (%v, %v), want (nil, false)", err, d, ok)
		}
	}

	original := &DeniedError{Tool: "read_file", Reason: "outside read roots"}
	d, ok := AsDenied(original)
	if !ok || d != original {
		t.Fatalf("AsDenied(original) = (%v, %v), want original pointer and true", d, ok)
	}

	wrapped := errors.Join(errors.New("outer"), original)
	d, ok = AsDenied(wrapped)
	if !ok || d != original {
		t.Fatalf("AsDenied(wrapped) = (%v, %v), want original pointer and true", d, ok)
	}
}

func TestDenialReasonCurable(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		reason DenialReason
		want   bool
	}{
		{name: "outside read roots", reason: DenialOutsideReadRoots, want: true},
		{name: "outside write roots", reason: DenialOutsideWriteRoots, want: true},
		{name: "writes disabled", reason: DenialWritesDisabled, want: true},
		{name: "root target", reason: DenialRootTarget, want: false},
		{name: "masked", reason: DenialMasked, want: false},
		{name: "git protected", reason: DenialGitProtected, want: false},
		{name: "symlink", reason: DenialSymlink, want: false},
		{name: "escape", reason: DenialEscape, want: false},
		{name: "unspecified", reason: DenialUnspecified, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.reason.Curable(); got != tc.want {
				t.Errorf("%v.Curable() = %v, want %v", tc.reason, got, tc.want)
			}
		})
	}
}

func TestDeniedErrorMessageOmitsFullPath(t *testing.T) {
	e := &DeniedError{
		Mode:   ModeWorkspaceWrite,
		Tool:   "write_file",
		Path:   "/fixture-home/alice/.ssh/id_rsa",
		Reason: "credential path masked",
	}
	msg := e.Error()
	if got, want := e.Redacted(), "id_rsa"; got != want {
		t.Fatalf("Redacted() = %q, want basename %q", got, want)
	}
	if strings.Contains(msg, "/fixture-home/alice/.ssh") {
		t.Fatalf("message %q must not echo the full secret path", msg)
	}
}

func TestDeniedErrorRedactsAbsolutePath(t *testing.T) {
	abs := &DeniedError{Path: "/fixture-home/alice/.aws/credentials"}
	if got := abs.Redacted(); got != "credentials" {
		t.Fatalf("Redacted() = %q, want basename %q", got, "credentials")
	}
	rel := &DeniedError{Path: "pkg/secret.go"}
	if got := rel.Redacted(); got != "pkg/secret.go" {
		t.Fatalf("Redacted() of an in-tree relative path = %q, want it unchanged", got)
	}
	if got := (&DeniedError{}).Redacted(); got != "" {
		t.Fatalf("Redacted() with no path = %q, want empty", got)
	}
}

func TestDeniedErrorSensitiveNeverEchoesBasename(t *testing.T) {
	// A denylist/credential/pseudo-fs denial sets Sensitive: neither Error() nor
	// Redacted() may leak even the basename (id_rsa/credentials would otherwise
	// reveal which secret was hit, in the message and in the audit log).
	e := &DeniedError{
		Mode:      ModeReadOnly,
		Tool:      "read_file",
		Path:      "/fixture-home/alice/.ssh/id_rsa",
		Reason:    "credential path masked",
		Sensitive: true,
	}
	msg := e.Error()
	if strings.Contains(msg, "id_rsa") || strings.Contains(msg, ".ssh") {
		t.Fatalf("sensitive denial message %q must not echo the credential path or basename", msg)
	}
	if got := e.Redacted(); got != "<denied>" {
		t.Fatalf("sensitive Redacted() = %q, want %q", got, "<denied>")
	}
}

func TestDeniedErrorNonSensitiveKeepsBasename(t *testing.T) {
	// The zero value (Sensitive false) is the existing behavior — basename shown —
	// so the additive field does not break existing callers.
	e := &DeniedError{Tool: "write_file", Path: "/fixture-home/alice/notes/todo.txt"}
	if got := e.Redacted(); got != "todo.txt" {
		t.Fatalf("non-sensitive Redacted() = %q, want basename %q", got, "todo.txt")
	}
}

func TestDeniedErrorMessage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  DeniedError
		want string
	}{
		{
			name: "restricted non-sensitive path is named in the denial message",
			err: DeniedError{
				Mode:   ModeRestricted,
				Tool:   "write_file",
				Path:   "/fixture-home/alice/notes/todo.txt",
				Reason: "outside the sandbox's writable roots; this sandbox policy is fixed for the session",
			},
			want: "sandbox: write_file denied (todo.txt): outside the sandbox's writable roots; this sandbox policy is fixed for the session [sandbox mode: restricted]",
		},
		{
			name: "restricted sensitive path is redacted from the denial message",
			err: DeniedError{
				Mode:      ModeRestricted,
				Tool:      "write_file",
				Path:      "/fixture-home/alice/.ssh/id_rsa",
				Reason:    "credential or pseudo-filesystem path is masked",
				Sensitive: true,
			},
			want: "sandbox: write_file denied (<denied>): credential or pseudo-filesystem path is masked [sandbox mode: restricted]",
		},
		{
			name: "off mode omits the mode tag",
			err: DeniedError{
				Mode:   ModeOff,
				Tool:   "write_file",
				Path:   "/fixture-home/alice/notes/todo.txt",
				Reason: "outside the sandbox's writable roots; this sandbox policy is fixed for the session",
			},
			want: "sandbox: write_file denied (todo.txt): outside the sandbox's writable roots; this sandbox policy is fixed for the session",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.err.Error(); got != tc.want {
				t.Errorf("Error() = %q, want %q", got, tc.want)
			}
		})
	}
}
