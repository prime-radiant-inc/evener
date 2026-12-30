package codeworker_test

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestWorker_MemberDivisionAfterReturnAndIteratorReturnMethodCompile checks
// that division after a `.return` member and a call to an iterator's return()
// method compile and run without being mistaken for cell returns.
func TestWorker_MemberDivisionAfterReturnAndIteratorReturnMethodCompile(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-ret-ctx", 1)
	h.initOK(nil, nil)

	done1, _ := h.evalSimple(1, `
		const portfolio = { return: 250 };
		const iter = {
			closed: false,
			next() { return { value: 1, done: false }; },
			return() { this.closed = true; return { value: undefined, done: true }; },
		};
		const closedRes = iter.return();
		return { pct: portfolio.return / 100, closed: iter.closed, done: closedRes.done };
	`)
	if !done1.OK {
		t.Fatalf("cell failed: %+v", done1)
	}
	var got struct {
		Pct    float64 `json:"pct"`
		Closed bool    `json:"closed"`
		Done   bool    `json:"done"`
	}
	if err := json.Unmarshal(done1.Result, &got); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, string(done1.Result))
	}
	if got.Pct != 2.5 || !got.Closed || !got.Done {
		t.Fatalf("got = %+v, want pct=2.5 closed=true done=true", got)
	}
}

// TestWorker_SemicolonFreeKeywordMemberAccessCompilesAndPersistsBinding checks
// that semicolon-free keyword property access before a return compiles and
// its binding persists to the next cell.
func TestWorker_SemicolonFreeKeywordMemberAccessCompilesAndPersistsBinding(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-kw-member", 1)
	h.initOK(nil, nil)
	done1, _ := h.evalSimple(1, strings.Join([]string{
		`const row = { class: "primary" }`,
		`const label = row.class`,
		`return label`,
	}, "\n"))
	if !done1.OK || string(done1.Result) != `"primary"` {
		t.Fatalf("cell 1 = ok:%v result:%s err:%q", done1.OK, string(done1.Result), done1.Error)
	}
	done2, _ := h.evalSimple(2, `return label;`)
	if !done2.OK || string(done2.Result) != `"primary"` {
		t.Fatalf("cell 2 = ok:%v result:%s err:%q", done2.OK, string(done2.Result), done2.Error)
	}
}

// TestWorker_HoistedFunctionBetweenSemicolonFreeCallAndArrayPreservesStatementBoundary
// checks that a hoisted function declaration between a semicolon-free call and
// an array expression keeps the statement boundary intact.
func TestWorker_HoistedFunctionBetweenSemicolonFreeCallAndArrayPreservesStatementBoundary(t *testing.T) {
	t.Parallel()
	h := startWorker(t, "build-hoist-semi", 1)
	h.initOK(nil, nil)
	done, _ := h.evalSimple(1, strings.Join([]string{
		`const out = []`,
		`console.log("start")`,
		`function helper(x) { return x * 2; }`,
		`[1, 2].map(helper).forEach(v => out.push(v))`,
		`return out`,
	}, "\n"))
	if !done.OK || string(done.Result) != `[2,4]` {
		t.Fatalf("hoisted semi cell = ok:%v result:%s err:%q", done.OK, string(done.Result), done.Error)
	}
}
