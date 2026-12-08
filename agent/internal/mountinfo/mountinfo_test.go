package mountinfo

import "testing"

func TestUnescape(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		value string
		want  string
	}{
		{name: "plain path unchanged", value: "/sys/fs/cgroup", want: "/sys/fs/cgroup"},
		{name: "space escape", value: `/media/with\040space`, want: "/media/with space"},
		{name: "tab escape", value: `/media/with\011tab`, want: "/media/with\ttab"},
		{name: "newline escape", value: `/media/with\012line`, want: "/media/with\nline"},
		{name: "backslash escape", value: `/media/with\134backslash`, want: `/media/with\backslash`},
		{name: "decoded backslash keeps its tail literal", value: `/srv/rep\134040rt`, want: `/srv/rep\040rt`},
		{name: "non-canonical octal stays literal", value: `/tmp/\101bc`, want: `/tmp/\101bc`},
		{name: "lone backslash stays literal", value: `a\b`, want: `a\b`},
		{name: "empty", value: "", want: ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := Unescape(tt.value); got != tt.want {
				t.Errorf("Unescape(%q) = %q, want %q", tt.value, got, tt.want)
			}
		})
	}
}
