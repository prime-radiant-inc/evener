package activityquery

import (
	"encoding/base64"
	"errors"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/appwire"
)

func FuzzActivityCursorResume(f *testing.F) {
	f.Add("", "", uint64(0))
	f.Add("job-1", "child", uint64(7))
	f.Add("\"\\\n\x00", "子", ^uint64(0))
	f.Fuzz(func(t *testing.T, id, source string, progress uint64) {
		if len(id)+len(source) > 2048 || !utf8.ValidString(id) || !utf8.ValidString(source) {
			return
		}
		var index Index
		index.Reset()
		const jobs = appwire.SessionActivityResourceJobs
		params := appwire.SessionActivityListParams{Scope: appwire.SessionActivityScopeSubtree}
		token, walk, err := index.Token(params, jobs, "root", 16<<10)
		if err != nil {
			t.Fatal(err)
		}
		token.After = Key{ID: id, SourceSessionID: source}
		index.Progress = progress
		params.Cursor = index.Encode(token)
		size := base64.RawURLEncoding.DecodedLen(len(params.Cursor))
		if _, _, err := index.Token(params, jobs, "root", size-1); err == nil {
			t.Fatal("resumed a cursor larger than the page's token limit")
		}
		got, resumed, err := index.Token(params, jobs, "root", size)
		token.Progress = progress
		if err != nil || got != token || resumed != walk {
			t.Fatalf("resume: same position=%t, same walk=%t, error=%v", got == token, resumed == walk, err)
		}
		other := params
		other.Scope = appwire.SessionActivityScopeSession
		if _, _, err := index.Token(other, jobs, "root", size); err == nil {
			t.Fatal("resumed a subtree walk in a single session")
		}
		index.Reset()
		_, _, err = index.Token(params, jobs, "root", size)
		wire, ok := errors.AsType[appwire.WireError](err)
		data, _ := wire.Data.(appwire.ErrorData)
		if !ok || data.EvenerErrorInfo != appwire.ErrorSessionActivityCursorStale {
			t.Fatalf("expected stale cursor after reset, got %v", err)
		}
	})
}
