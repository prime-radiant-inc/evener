package appwire

import (
	"testing"
)

func expectedRefPartByte(b byte) bool {
	return (b >= 'A' && b <= 'Z') ||
		(b >= 'a' && b <= 'z') ||
		(b >= '0' && b <= '9') ||
		b == '.' || b == '_' || b == '~' || b == '-'
}

func TestRefRoundTrip(t *testing.T) {
	ref := Ref{SourceID: "local", ThreadID: "th_01HX"}
	if ref.String() != "local:th_01HX" {
		t.Fatalf("String=%q", ref.String())
	}
	parsed, err := ParseRef("local:th_01HX")
	if err != nil {
		t.Fatalf("ParseRef: %v", err)
	}
	if parsed.SourceID != "local" || parsed.ThreadID != "th_01HX" {
		t.Fatalf("parsed=%+v", parsed)
	}
}

func TestParseRefRejectsUnsafeValues(t *testing.T) {
	for _, raw := range []string{"", "local", "local:", ":th_1", "local:../x", "local:a..b", "local:with space"} {
		if _, err := ParseRef(raw); err == nil {
			t.Fatalf("ParseRef(%q) succeeded", raw)
		}
	}
}

// A thread id never contains ':', so extra colons are rejected rather than
// folded into the thread part.
func TestParseRefRejectsColonInThreadID(t *testing.T) {
	for _, raw := range []string{"local:a:b", "host:a:b:c"} {
		if _, err := ParseRef(raw); err == nil {
			t.Fatalf("ParseRef(%q) succeeded", raw)
		}
	}
}

func TestValidRefPartAllBytes(t *testing.T) {
	t.Parallel()
	for i := range 256 {
		b := byte(i)
		want := expectedRefPartByte(b)
		single := string([]byte{b})
		for _, tc := range []struct {
			name string
			in   string
		}{
			{"single", single},
			{"leading", single + "a"},
			{"interior", "a" + single + "z"},
			{"trailing", "a" + single},
		} {
			if got := ValidRefPart(tc.in); got != want {
				t.Errorf("byte 0x%02x (%s): ValidRefPart(%q) = %v, want %v", b, tc.name, tc.in, got, want)
			}
		}
	}
}

func TestValidRefPartEdgeCases(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"empty", "", false},
		{"all allowed classes", "AZaz09._~-", true},
		{"dotdot permitted by raw grammar", "..", true},
		{"embedded dotdot permitted by raw grammar", "a..b", true},
		{"colon rejected", "a:b", false},
		{"newline interior rejected", "a\nb", false},
		{"newline trailing rejected", "a\n", false},
		{"newline leading rejected", "\na", false},
		{"carriage return rejected", "a\rb", false},
		{"nul byte rejected", string([]byte{'a', 0, 'b'}), false},
		{"multibyte utf8 latin", "héllo", false},
		{"multibyte utf8 emoji", "th_🚀", false},
		{"invalid utf8 lead", string([]byte{0x80}), false},
		{"invalid utf8 trailing", string([]byte{'a', 0xff}), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := ValidRefPart(tc.in); got != tc.want {
				t.Errorf("ValidRefPart(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestParseRefAllBytesAndEdgeCases(t *testing.T) {
	t.Parallel()
	for i := range 256 {
		b := byte(i)
		want := expectedRefPartByte(b)
		s := string([]byte{b})

		srcRaw := s + ":th"
		gotSrc, errSrc := ParseRef(srcRaw)
		if (errSrc == nil) != want {
			t.Errorf("source byte 0x%02x: ParseRef(%q) err=%v, wantOK=%v", b, srcRaw, errSrc, want)
		} else if want && (gotSrc.SourceID != s || gotSrc.ThreadID != "th") {
			t.Errorf("source byte 0x%02x: ParseRef(%q) = %+v", b, srcRaw, gotSrc)
		}

		thrRaw := "local:" + s
		gotThr, errThr := ParseRef(thrRaw)
		if (errThr == nil) != want {
			t.Errorf("thread byte 0x%02x: ParseRef(%q) err=%v, wantOK=%v", b, thrRaw, errThr, want)
		} else if want && (gotThr.SourceID != "local" || gotThr.ThreadID != s) {
			t.Errorf("thread byte 0x%02x: ParseRef(%q) = %+v", b, thrRaw, gotThr)
		}
	}

	cases := []struct {
		name string
		raw  string
		want Ref
		ok   bool
	}{
		{"all allowed punctuation", "a._~-Z0:9-_~.zA", Ref{SourceID: "a._~-Z0", ThreadID: "9-_~.zA"}, true},
		{"single dots in thread allowed", "local:a.b.c", Ref{SourceID: "local", ThreadID: "a.b.c"}, true},
		{"dotdot in source allowed", "..:th_1", Ref{SourceID: "..", ThreadID: "th_1"}, true},
		{"embedded dotdot in source allowed", "a..b:th_1", Ref{SourceID: "a..b", ThreadID: "th_1"}, true},
		{"dotdot in thread rejected", "local:..", Ref{}, false},
		{"embedded dotdot in thread rejected", "local:a..b", Ref{}, false},
		{"empty", "", Ref{}, false},
		{"only colon", ":", Ref{}, false},
		{"missing colon", "localth_1", Ref{}, false},
		{"empty source", ":th_1", Ref{}, false},
		{"empty thread", "local:", Ref{}, false},
		{"extra colon", "local:a:b", Ref{}, false},
		{"trailing newline", "local:th_1\n", Ref{}, false},
		{"leading newline", "\nlocal:th_1", Ref{}, false},
		{"multibyte utf8 in source", "hôst:th_1", Ref{}, false},
		{"multibyte utf8 in thread", "local:héllo", Ref{}, false},
		{"emoji in thread", "local:🚀", Ref{}, false},
		{"invalid utf8 in source", "\x80:th_1", Ref{}, false},
		{"invalid utf8 in thread", "local:\xff", Ref{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseRef(tc.raw)
			if (err == nil) != tc.ok {
				t.Fatalf("ParseRef(%q) err=%v, wantOK=%v", tc.raw, err, tc.ok)
			}
			if tc.ok && got != tc.want {
				t.Fatalf("ParseRef(%q) = %+v, want %+v", tc.raw, got, tc.want)
			}
		})
	}
}

func BenchmarkParseRef(b *testing.B) {
	cases := []struct {
		name string
		raw  string
	}{
		{"valid_short", "local:th_01HX8Y9Z2A3B4C5D6E7F"},
		{"valid_long", "remote-host.example.com:thread_01HX8Y9Z2A3B4C5D6E7F8G9H0J1K2L3M"},
		{"invalid_char", "local:th_01HX 8Y9Z"},
		{"invalid_dotdot", "local:a..b"},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, _ = ParseRef(tc.raw)
			}
		})
	}
}
