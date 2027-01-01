package toolexec

import (
	"strings"
	"testing"
)

// TestMarshalBoundedJSON covers MarshalBoundedJSON including the error and bounds-exceeded paths.
func TestMarshalBoundedJSON(t *testing.T) {
	t.Parallel()
	// Happy path.
	got, err := MarshalBoundedJSON(map[string]any{"ok": true}, 0)
	if err != nil || got == "" {
		t.Fatalf("happy path: got=%q err=%v", got, err)
	}
	// Max chars exceeded.
	_, err = MarshalBoundedJSON(map[string]any{"big": "value"}, 5)
	if err == nil {
		t.Fatal("should exceed max chars")
	}
	// Max chars not exceeded.
	got, err = MarshalBoundedJSON("short", 100)
	if err != nil || got == "" {
		t.Fatalf("within bounds: got=%q err=%v", got, err)
	}
}

// TestCovMarshalBoundedJSON2 covers MarshalBoundedJSON.
func TestCovMarshalBoundedJSON2(t *testing.T) {
	t.Parallel()
	// Successful marshal within bounds.
	got, err := MarshalBoundedJSON(map[string]any{"key": "val"}, 1000)
	if err != nil {
		t.Fatalf("MarshalBoundedJSON: %v", err)
	}
	if got != `{"key":"val"}` {
		t.Fatalf("bounded JSON = %q, want compact object", got)
	}

	// Exceeds bounds — error.
	_, err = MarshalBoundedJSON(map[string]any{"key": "val"}, 5)
	if err == nil {
		t.Fatal("exceeding bounds should return error")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("error should mention exceeds: %v", err)
	}

	// maxChars=0 — no bounding.
	got, err = MarshalBoundedJSON(map[string]any{"key": "val"}, 0)
	if err != nil || got != `{"key":"val"}` {
		t.Fatalf("maxChars=0 should not bound: %q %v", got, err)
	}

	// Bounds count characters, not bytes: two 2-byte runes marshal to six
	// bytes but four characters, so a four-character limit fits.
	got, err = MarshalBoundedJSON("éé", 4)
	if err != nil || got != `"éé"` {
		t.Fatalf("multibyte within characters: got=%q err=%v", got, err)
	}

	// Marshal error — unmarshallable type.
	_, err = MarshalBoundedJSON(make(chan int), 1000)
	if err == nil {
		t.Fatal("channel should cause marshal error")
	}
}

// TestCovMarshalBoundedJSONWithFit2 covers MarshalBoundedJSONWithFit.
func TestCovMarshalBoundedJSONWithFit2(t *testing.T) {
	t.Parallel()
	// Fits within bounds.
	got, fits, err := MarshalBoundedJSONWithFit(map[string]any{"k": "v"}, 1000)
	if err != nil || !fits || got != `{"k":"v"}` {
		t.Fatalf("should fit: got=%q fits=%v err=%v", got, fits, err)
	}

	// Does not fit.
	got, fits, err = MarshalBoundedJSONWithFit(map[string]any{"k": "v"}, 5)
	if err != nil || fits || got != "" {
		t.Fatalf("should not fit: got=%q fits=%v err=%v", got, fits, err)
	}

	// maxChars<=0 — always fits.
	got, fits, err = MarshalBoundedJSONWithFit(map[string]any{"k": "v"}, -1)
	if err != nil || !fits || got != `{"k":"v"}` {
		t.Fatalf("negative maxChars = (%q, %v, %v), want exact JSON fit", got, fits, err)
	}

	// Bounds count characters, not bytes: six bytes but four characters fits a
	// four-character limit and misses a three-character one.
	got, fits, err = MarshalBoundedJSONWithFit("éé", 4)
	if err != nil || !fits || got != `"éé"` {
		t.Fatalf("multibyte within characters = (%q, %v, %v), want exact JSON fit", got, fits, err)
	}
	got, fits, err = MarshalBoundedJSONWithFit("éé", 3)
	if err != nil || fits || got != "" {
		t.Fatalf("multibyte beyond characters = (%q, %v, %v), want nonfit", got, fits, err)
	}

	// Marshal error.
	_, _, err = MarshalBoundedJSONWithFit(make(chan int), 1000)
	if err == nil {
		t.Fatal("channel should cause marshal error")
	}
}
