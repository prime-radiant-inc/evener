package codeworker_test

import (
	"strings"
	"testing"
)

// TestWorker_MultilineDestructuringDefaultThrowReportsFailingLine checks that
// a throw from a multiline destructuring default reports the line of the
// throwing expression.
func TestWorker_MultilineDestructuringDefaultThrowReportsFailingLine(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-ml-destr", 1)
	h.initOK(nil, nil)

	// Line 1: function boom() { throw new Error("kaboom"); }
	// Line 2: const {
	// Line 3:   a,
	// Line 4:   b = boom(),
	// Line 5: } = {};
	done, _ := h.evalSimple(1, strings.Join([]string{
		`function boom() { throw new Error("kaboom"); }`,
		`const {`,
		`  a,`,
		`  b = boom(),`,
		`} = {};`,
	}, "\n"))
	if done.OK {
		t.Fatal("expected boom() to throw")
	}
	if !strings.Contains(done.Error, "(cell:4") {
		t.Fatalf("multiline destructuring stack should point to cell:4, got:\n%s", done.Error)
	}
}
