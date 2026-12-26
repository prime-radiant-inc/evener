package globpattern

import (
	"strings"
	"testing"
)

func TestExpand(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		want    []string
	}{
		{name: "ordinary glob", pattern: "src/**/*.go", want: []string{"src/**/*.go"}},
		{name: "alternatives", pattern: "*.{ts,tsx,css}", want: []string{"*.ts", "*.tsx", "*.css"}},
		{name: "nested alternatives", pattern: "src/{a,{b,c}}/*.go", want: []string{"src/a/*.go", "src/b/*.go", "src/c/*.go"}},
		{name: "empty alternative", pattern: "report{,.md}", want: []string{"report", "report.md"}},
		{name: "single-term braces unwrap", pattern: "{**}", want: []string{"**"}},
		{name: "single-term braces unwrap in path", pattern: "{foo/**}/f.txt", want: []string{"foo/**/f.txt"}},
		{name: "single-term braces unwrap literal", pattern: "{a}", want: []string{"a"}},
		{name: "nested single-term braces unwrap", pattern: "{a,{b}}", want: []string{"a", "b"}},
		{name: "escaped braces", pattern: `literal\{name\}.go`, want: []string{`literal\{name\}.go`}},
		{name: "braces in character class", pattern: "*.[{a,b}]", want: []string{"*.[{a,b}]"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Expand(tt.pattern)
			if err != nil {
				t.Fatalf("Expand(%q): %v", tt.pattern, err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("Expand(%q) = %#v, want %#v", tt.pattern, got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("Expand(%q)[%d] = %q, want %q", tt.pattern, i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestExpandRejectsMalformedBraces(t *testing.T) {
	for _, pattern := range []string{"a/{b,c", "a/b}", "a/{b,{c,d}"} {
		t.Run(pattern, func(t *testing.T) {
			if _, err := Expand(pattern); err == nil {
				t.Fatalf("Expand(%q) succeeded, want malformed-brace error", pattern)
			}
		})
	}
}

func TestExpandCapsAlternatives(t *testing.T) {
	pattern := strings.Repeat("{a,b}", 9)
	if _, err := Expand(pattern); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("Expand(%q) error = %v, want expansion-limit error", pattern, err)
	}
}

func TestExpandPatterns(t *testing.T) {
	tests := []struct {
		name      string
		pattern   string
		want      []string
		wantErr   bool
		wantLimit bool
	}{
		{name: "ordinary glob", pattern: "src/**/*.go", want: []string{"src/**/*.go"}},
		{name: "alternatives", pattern: "*.{ts,tsx,css}", want: []string{"*.ts", "*.tsx", "*.css"}},
		{name: "nested alternatives", pattern: "src/{a,{b,c}}/*.go", want: []string{"src/a/*.go", "src/b/*.go", "src/c/*.go"}},
		{name: "empty alternative", pattern: "report{,.md}", want: []string{"report", "report.md"}},
		{name: "single-term braces unwrap", pattern: "{**}", want: []string{"**"}},
		{name: "single-term braces unwrap in path", pattern: "{foo/**}/f.txt", want: []string{"foo/**/f.txt"}},
		{name: "single-term braces unwrap literal", pattern: "{a}", want: []string{"a"}},
		{name: "nested single-term braces unwrap", pattern: "{a,{b}}", want: []string{"a", "b"}},
		{name: "escaped braces", pattern: `literal\{name\}.go`, want: []string{`literal\{name\}.go`}},
		{name: "braces in character class", pattern: "*.[{a,b}]", want: []string{"*.[{a,b}]"}},
		{name: "escaped close bracket in character class", pattern: `[a\]b]{x,y}`, want: []string{`[a\]b]x`, `[a\]b]y`}},
		{name: "escaped backslash in character class", pattern: `[\\]{a,b}c`, want: []string{`[\\]ac`, `[\\]bc`}},
		{name: "trailing escape in character class", pattern: `foo[\{ts,tsx}`, want: []string{`foo[\{ts,tsx}`}},
		{name: "comma in character class", pattern: `file[{,}].{x,y}`, want: []string{`file[{,}].x`, `file[{,}].y`}},
		{name: "unmatched close brace in character class", pattern: `x[}]{a,b}`, want: []string{`x[}]a`, `x[}]b`}},
		{name: "nested character classes with braces", pattern: `{[a,b],[c,d]}`, want: []string{`[a,b]`, `[c,d]`}},
		{name: "escaped close bracket in group character class", pattern: `{[a\]b,],x}`, want: []string{`[a\]b,]`, `x`}},
		{name: "brace inside character class", pattern: `[{]a{b,c}`, want: []string{`[{]ab`, `[{]ac`}},
		{name: "dedup", pattern: `{a,a}.go`, want: []string{"a.go"}},
		{name: "malformed unmatched opening brace", pattern: "a/{b,c", wantErr: true},
		{name: "malformed unmatched closing brace", pattern: "a/b}", wantErr: true},
		{name: "malformed nested unmatched brace", pattern: "a/{b,{c,d}", wantErr: true},
		{name: "caps alternatives", pattern: strings.Repeat("{a,b}", 9), wantErr: true, wantLimit: true},
		{name: "depth limit", pattern: strings.Repeat("{a,", MaxExpansions+1) + strings.Repeat("}", MaxExpansions+1), wantErr: true, wantLimit: true},
		{name: "result count limit", pattern: strings.Repeat("{a,b,c}", 6), wantErr: true, wantLimit: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Expand(tt.pattern)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Expand(%q) succeeded, want error", tt.pattern)
				}
				if tt.wantLimit && !strings.Contains(err.Error(), "limit") {
					t.Fatalf("Expand(%q) error = %v, want expansion-limit error", tt.pattern, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Expand(%q): %v", tt.pattern, err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("Expand(%q) = %#v, want %#v", tt.pattern, got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("Expand(%q)[%d] = %q, want %q", tt.pattern, i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestHasTopLevelComma(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    bool
	}{
		{name: "comma inside nested braces", content: "{a,b}", want: false},
		{name: "comma before nested braces", content: "a,{b,c}", want: true},
		{name: "comma after nested braces", content: "a,{b,c},d", want: true},
		{name: "truncated escape in character class", content: "[a\\", want: false},
		{name: "comma inside character class", content: "[a,b]", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasTopLevelComma(tt.content); got != tt.want {
				t.Fatalf("hasTopLevelComma(%q) = %v, want %v", tt.content, got, tt.want)
			}
		})
	}
}

func TestFindExpandableGroup(t *testing.T) {
	tests := []struct {
		name      string
		pattern   string
		wantStart int
		wantEnd   int
		wantAlt   bool
		wantErr   bool
	}{
		{name: "truncated escape in character class", pattern: "[a\\{b}"},
		{name: "unmatched closing brace", pattern: "}", wantErr: true},
		{name: "unmatched opening brace", pattern: "{", wantErr: true},
		{name: "no braces", pattern: "no braces here"},
		{name: "brace without top-level comma", pattern: "{abc}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start, end, alternatives, err := findExpandableGroup(tt.pattern)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("findExpandableGroup(%q) = err nil, want error", tt.pattern)
				}
				return
			}
			if err != nil {
				t.Fatalf("findExpandableGroup(%q) err = %v, want nil", tt.pattern, err)
			}
			if start != tt.wantStart || end != tt.wantEnd || alternatives != tt.wantAlt {
				t.Fatalf("findExpandableGroup(%q) = start %d end %d alternatives %v, want start %d end %d alternatives %v",
					tt.pattern, start, end, alternatives, tt.wantStart, tt.wantEnd, tt.wantAlt)
			}
		})
	}
}

func TestSplitAlternatives(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    []string
	}{
		{name: "top-level comma", content: "a,b", want: []string{"a", "b"}},
		{name: "comma inside character class", content: "[a,b],c", want: []string{"[a,b]", "c"}},
		{name: "truncated escape in character class", content: "[a\\", want: []string{"[a\\"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := splitAlternatives(tt.content)
			if len(got) != len(tt.want) {
				t.Fatalf("splitAlternatives(%q) = %v, want %v", tt.content, got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Fatalf("splitAlternatives(%q)[%d] = %q, want %q", tt.content, i, got[i], tt.want[i])
				}
			}
		})
	}
}
