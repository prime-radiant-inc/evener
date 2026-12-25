package appsource

import (
	"testing"

	"primeradiant.com/evener/appwire"
)

func TestLocalDaemonThreadStatus(t *testing.T) {
	known := []string{
		appwire.ThreadStatusActive,
		appwire.ThreadStatusAwaiting,
		appwire.ThreadStatusWarning,
		appwire.ThreadStatusSystemError,
		appwire.ThreadStatusClosed,
		appwire.ThreadStatusNotLoaded,
		appwire.ThreadStatusIdle,
	}
	for _, s := range known {
		if got := localDaemonThreadStatus("  " + s + " "); got != s {
			t.Errorf("localDaemonThreadStatus(%q) = %q, want %q", s, got, s)
		}
	}
	if got := localDaemonThreadStatus("bogus"); got != appwire.ThreadStatusIdle {
		t.Errorf("unknown status = %q, want idle", got)
	}
	if got := localDaemonThreadStatus(""); got != appwire.ThreadStatusIdle {
		t.Errorf("empty status = %q, want idle", got)
	}
}

func TestFirstLocalNonEmpty(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []string
		want   string
	}{
		{"no values", nil, ""},
		{"all empty", []string{"", ""}, ""},
		{"first wins", []string{"first", "second"}, "first"},
		{"skips leading empties", []string{"", "", "third"}, "third"},
		{"stops at first non-empty", []string{"", "a", "b"}, "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := firstLocalNonEmpty(tc.values...); got != tc.want {
				t.Fatalf("firstLocalNonEmpty(%q) = %q, want %q", tc.values, got, tc.want)
			}
		})
	}
}

// A thread's sort time is its update time, else its creation time, else zero;
// its creation time is the mirror image.
func TestLocalThreadTimestamps(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		thread                appwire.Thread
		wantUpdated, wantMade int64
	}{
		{"neither set", appwire.Thread{}, 0, 0},
		{"both set", appwire.Thread{UpdatedAt: 10, CreatedAt: 5}, 10, 5},
		{"only created", appwire.Thread{CreatedAt: 5}, 5, 5},
		{"only updated", appwire.Thread{UpdatedAt: 3}, 3, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := localThreadUpdatedAt(tc.thread); got != tc.wantUpdated {
				t.Errorf("updatedAt = %d, want %d", got, tc.wantUpdated)
			}
			if got := localThreadCreatedAt(tc.thread); got != tc.wantMade {
				t.Errorf("createdAt = %d, want %d", got, tc.wantMade)
			}
		})
	}
}

// A thread's title is its name, else its preview, else its session id, else its
// thread id.
func TestLocalThreadTitle(t *testing.T) {
	for _, tc := range []struct {
		name   string
		thread appwire.Thread
		want   string
	}{
		{"nothing set", appwire.Thread{}, ""},
		{"id only", appwire.Thread{ID: "id"}, "id"},
		{"session id over id", appwire.Thread{SessionID: "sid", ID: "id"}, "sid"},
		{"preview over session id", appwire.Thread{Preview: "prev", SessionID: "sid", ID: "id"}, "prev"},
		{"name over preview", appwire.Thread{Name: "Named", Preview: "prev", SessionID: "sid", ID: "id"}, "Named"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := localThreadTitle(tc.thread); got != tc.want {
				t.Fatalf("title of %+v = %q, want %q", tc.thread, got, tc.want)
			}
		})
	}
}

// Names order trimmed and ignoring case, with the exact text breaking a tie.
func TestCompareLocalOrderText(t *testing.T) {
	for _, tc := range []struct {
		name string
		a, b string
		want int
	}{
		{"both empty", "", "", 0},
		{"empty first", "", "b", -1},
		{"identical", "abc", "abc", 0},
		{"surrounding space ignored", " same ", "same", 0},
		{"case ignored", "apple", "Banana", -1},
		{"exact text breaks a case tie", "Apple", "apple", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := compareLocalOrderText(tc.a, tc.b); got != tc.want {
				t.Errorf("compare(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
			}
			if got := compareLocalOrderText(tc.b, tc.a); got != -tc.want {
				t.Errorf("compare(%q, %q) = %d, want %d", tc.b, tc.a, got, -tc.want)
			}
		})
	}
}

// localThreadLess orders by update time descending, then creation time
// descending, then title, then thread id (or session id when there is none).
func TestLocalThreadLess(t *testing.T) {
	for _, tc := range []struct {
		name        string
		first, last appwire.Thread
	}{
		{"newer update first",
			appwire.Thread{UpdatedAt: 200}, appwire.Thread{UpdatedAt: 100}},
		{"later creation first when updates tie",
			appwire.Thread{UpdatedAt: 100, CreatedAt: 50}, appwire.Thread{UpdatedAt: 100, CreatedAt: 40}},
		{"update falls back to creation time",
			appwire.Thread{CreatedAt: 200}, appwire.Thread{UpdatedAt: 100}},
		{"title order when times tie",
			appwire.Thread{UpdatedAt: 100, CreatedAt: 50, Name: "Alpha"}, appwire.Thread{UpdatedAt: 100, CreatedAt: 50, Name: "Beta"}},
		{"title order uses the preview when there is no name",
			appwire.Thread{UpdatedAt: 100, Preview: "aaa"}, appwire.Thread{UpdatedAt: 100, Preview: "bbb"}},
		{"title order ignores case",
			appwire.Thread{UpdatedAt: 100, Name: "apple"}, appwire.Thread{UpdatedAt: 100, Name: "Banana"}},
		{"exact title text breaks a case tie",
			appwire.Thread{UpdatedAt: 100, Name: "Apple"}, appwire.Thread{UpdatedAt: 100, Name: "apple"}},
		{"thread id order when titles tie",
			appwire.Thread{UpdatedAt: 100, Name: "x", ID: "id-1"}, appwire.Thread{UpdatedAt: 100, Name: "x", ID: "id-2"}},
		{"session id order when there is no thread id",
			appwire.Thread{UpdatedAt: 100, Name: "x", SessionID: "aaa"}, appwire.Thread{UpdatedAt: 100, Name: "x", SessionID: "zzz"}},
		{"thread id wins over session id",
			appwire.Thread{UpdatedAt: 100, Name: "x", ID: "a", SessionID: "z"}, appwire.Thread{UpdatedAt: 100, Name: "x", ID: "b", SessionID: "a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !localThreadLess(tc.first, tc.last) {
				t.Errorf("%+v should sort before %+v", tc.first, tc.last)
			}
			if localThreadLess(tc.last, tc.first) {
				t.Errorf("%+v should not sort before %+v", tc.last, tc.first)
			}
		})
	}
	same := appwire.Thread{UpdatedAt: 100, CreatedAt: 50, Name: "x", ID: "id"}
	if localThreadLess(same, same) {
		t.Error("a thread must not sort before itself")
	}
}
