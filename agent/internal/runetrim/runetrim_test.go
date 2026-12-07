package runetrim

import (
	"bytes"
	"testing"
)

func TestTrimTrailingPartial(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   []byte
		want []byte
	}{
		{name: "complete rune kept", in: []byte("ok"), want: []byte("ok")},
		{name: "incomplete rune dropped", in: []byte{'a', 0xe2, 0x82}, want: []byte{'a'}},
		{name: "whole multi-byte rune kept", in: []byte("a😀"), want: []byte("a😀")},
		{name: "all continuation bytes kept", in: []byte{0x80, 0x81}, want: []byte{0x80, 0x81}},
		// Unlike the leading trim, which keeps a byte that cannot open a rune
		// because no cut of ours orphaned it, the trailing trim drops one: it can
		// never become whole however many bytes were cut away after it.
		{name: "invalid lead byte dropped", in: []byte{'a', 0xff}, want: []byte{'a'}},
		{name: "empty", in: []byte{}, want: []byte{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := TrimTrailingPartial(tc.in); !bytes.Equal(got, tc.want) {
				t.Fatalf("TrimTrailingPartial(%x) = %x, want %x", tc.in, got, tc.want)
			}
		})
	}
}

func TestTrimLeadingPartial(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   []byte
		want []byte
	}{
		{name: "rune start kept", in: []byte("ok"), want: []byte("ok")},
		{name: "continuation bytes dropped", in: []byte{0x80, 0x81, 'x'}, want: []byte{'x'}},
		{name: "tail of a 4-byte rune dropped", in: []byte{0x9f, 0x98, 0x80, 'x'}, want: []byte{'x'}},
		// A continuation run longer than any rune could leave behind a cut is not a
		// partial rune, so only the three bytes a 4-byte rune could account for go.
		{name: "over-long continuation run bounded", in: []byte{0x80, 0x80, 0x80, 0x80, 0x80}, want: []byte{0x80, 0x80}},
		{name: "invalid lead byte kept", in: []byte{0xff, 'x'}, want: []byte{0xff, 'x'}},
		{name: "empty", in: []byte{}, want: []byte{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := TrimLeadingPartial(tc.in); !bytes.Equal(got, tc.want) {
				t.Fatalf("TrimLeadingPartial(%x) = %x, want %x", tc.in, got, tc.want)
			}
		})
	}
}

// Cut bounds a string to at most maxBytes without splitting a rune: a limit
// that lands mid-rune walks back to that rune's start.
func TestCut(t *testing.T) {
	for _, tc := range []struct {
		in   string
		max  int
		want string
	}{
		{"hello", 10, "hello"},
		{"hello", 5, "hello"},
		{"hello", 3, "hel"},
		{"a€b", 2, "a"},
		{"a€b", 4, "a€"},
		{"😀😀", 5, "😀"},
		{"xy\x96z", 2, "xy"},
		{"a\u00e9\x80", 3, "a\u00e9"},
		{"a\U0001F600\x80", 5, "a\U0001F600"},
		{"€", 0, ""},
		{"", 4, ""},
	} {
		if got := Cut(tc.in, tc.max); got != tc.want {
			t.Errorf("Cut(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
		}
	}
}

func TestCutBytes(t *testing.T) {
	for _, tc := range []struct {
		in   []byte
		max  int
		want []byte
	}{
		{[]byte("a\U0001F600"), 2, []byte("a")},
		// A run of stray continuation bytes at the cut edge is dropped whole:
		// the walk cannot tell which of them a cut orphaned. A complete rune
		// that fits before the run is kept, ASCII or multi-byte alike — 0x96
		// here is a CP1252 en dash, not UTF-8 — exactly like Cut on the string
		// side.
		{[]byte{'a', 0x80, 0x81}, 2, []byte("a")},
		{[]byte{'x', 'y', 0x96, 'z'}, 2, []byte("xy")},
		{[]byte("a\u00e9\x80"), 3, []byte("a\u00e9")},
		{[]byte("a\U0001F600\x80"), 5, []byte("a\U0001F600")},
		// Nothing fits before the run, so the whole budget's worth goes.
		{[]byte{0x80, 0x81, 0x82}, 2, []byte{}},
		{[]byte("\u20ac"), 0, nil},
		{[]byte("ok"), -1, nil},
		{[]byte{}, 4, []byte{}},
	} {
		if got := CutBytes(tc.in, tc.max); !bytes.Equal(got, tc.want) {
			t.Errorf("CutBytes(%x, %d) = %x, want %x", tc.in, tc.max, got, tc.want)
		}
	}
}

func TestOneLine(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"newline becomes a space", "a\nb", "a b"},
		{"carriage return is dropped", "a\r\nb", "a b"},
		{"lone carriage return vanishes", "a\rb", "ab"},
		{"other whitespace and runes pass through", "a\tb é", "a\tb é"},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := OneLine(tc.in); got != tc.want {
				t.Fatalf("OneLine(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
