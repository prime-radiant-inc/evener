package llm

import (
	"net/http"
	"testing"
	"time"
)

func TestParseRateLimitHeaders_AllPresent(t *testing.T) {
	t.Parallel()
	h := http.Header{}
	h.Set("x-ratelimit-remaining-requests", "99")
	h.Set("x-ratelimit-limit-requests", "100")
	h.Set("x-ratelimit-remaining-tokens", "9999")
	h.Set("x-ratelimit-limit-tokens", "10000")
	h.Set("x-ratelimit-reset-requests", "2026-02-10T12:00:00Z")

	info := ParseRateLimitHeaders(h)
	if info == nil {
		t.Fatal("expected non-nil RateLimitInfo")
	}
	if info.RequestsRemaining == nil || *info.RequestsRemaining != 99 {
		t.Fatalf("RequestsRemaining = %v, want 99", info.RequestsRemaining)
	}
	if info.RequestsLimit == nil || *info.RequestsLimit != 100 {
		t.Fatalf("RequestsLimit = %v, want 100", info.RequestsLimit)
	}
	if info.TokensRemaining == nil || *info.TokensRemaining != 9999 {
		t.Fatalf("TokensRemaining = %v, want 9999", info.TokensRemaining)
	}
	if info.TokensLimit == nil || *info.TokensLimit != 10000 {
		t.Fatalf("TokensLimit = %v, want 10000", info.TokensLimit)
	}
	wantReset := time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC)
	if info.ResetAt == nil {
		t.Fatal("ResetAt is nil")
	}
	if !info.ResetAt.Equal(wantReset) {
		t.Fatalf("ResetAt = %v, want %v", info.ResetAt, wantReset)
	}
}

func TestParseRateLimitHeaders_NoHeaders_ReturnsNil(t *testing.T) {
	t.Parallel()
	h := http.Header{}
	info := ParseRateLimitHeaders(h)
	if info != nil {
		t.Fatalf("expected nil, got %+v", info)
	}
}

func TestParseRateLimitHeaders_PartialHeaders(t *testing.T) {
	t.Parallel()
	h := http.Header{}
	h.Set("x-ratelimit-remaining-requests", "50")

	info := ParseRateLimitHeaders(h)
	if info == nil {
		t.Fatal("expected non-nil RateLimitInfo")
	}
	if info.RequestsRemaining == nil || *info.RequestsRemaining != 50 {
		t.Fatalf("RequestsRemaining = %v, want 50", info.RequestsRemaining)
	}
	if info.RequestsLimit != nil {
		t.Fatalf("RequestsLimit should be nil, got %v", info.RequestsLimit)
	}
}

func TestParseRateLimitHeaders_InvalidNumber_Ignored(t *testing.T) {
	t.Parallel()
	h := http.Header{}
	h.Set("x-ratelimit-remaining-requests", "not-a-number")
	h.Set("x-ratelimit-limit-tokens", "1000")

	info := ParseRateLimitHeaders(h)
	if info == nil {
		t.Fatal("expected non-nil (limit-tokens is valid)")
	}
	if info.RequestsRemaining != nil {
		t.Fatalf("RequestsRemaining should be nil for invalid number, got %v", info.RequestsRemaining)
	}
	if info.TokensLimit == nil || *info.TokensLimit != 1000 {
		t.Fatalf("TokensLimit = %v, want 1000", info.TokensLimit)
	}
}

// TestParseRateLimitHeaders_ResetRequestsPriority verifies that when both
// x-ratelimit-reset-requests and x-ratelimit-reset-tokens are present,
// reset-requests takes priority.
func TestParseRateLimitHeaders_ResetRequestsPriority(t *testing.T) {
	t.Parallel()
	h := http.Header{}
	h.Set("x-ratelimit-reset-requests", "2026-02-10T12:00:00Z")
	h.Set("x-ratelimit-reset-tokens", "2026-02-10T13:00:00Z")

	info := ParseRateLimitHeaders(h)
	if info == nil {
		t.Fatal("expected non-nil RateLimitInfo")
	}
	wantReset := time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC)
	if info.ResetAt == nil {
		t.Fatal("ResetAt is nil")
	}
	if !info.ResetAt.Equal(wantReset) {
		t.Fatalf("ResetAt = %v, want %v (reset-requests should take priority over reset-tokens)", info.ResetAt, wantReset)
	}
}

func TestParseRateLimitHeaders_ResetTokensFallback(t *testing.T) {
	t.Parallel()
	h := http.Header{}
	h.Set("x-ratelimit-reset-tokens", "2026-02-10T13:00:00Z")

	info := ParseRateLimitHeaders(h)
	if info == nil {
		t.Fatal("expected non-nil RateLimitInfo")
	}
	wantReset := time.Date(2026, 2, 10, 13, 0, 0, 0, time.UTC)
	if info.ResetAt == nil {
		t.Fatal("ResetAt is nil")
	}
	if !info.ResetAt.Equal(wantReset) {
		t.Fatalf("ResetAt = %v, want %v", info.ResetAt, wantReset)
	}
}

func TestParseRateLimitHeaders_ResetAt_HTTPDate(t *testing.T) {
	t.Parallel()
	h := http.Header{}
	h.Set("x-ratelimit-reset-requests", "Tue, 10 Feb 2026 14:00:00 GMT")

	info := ParseRateLimitHeaders(h)
	if info == nil {
		t.Fatal("expected non-nil RateLimitInfo")
	}
	wantReset := time.Date(2026, 2, 10, 14, 0, 0, 0, time.UTC)
	if info.ResetAt == nil {
		t.Fatal("ResetAt is nil for HTTP-date format")
	}
	if !info.ResetAt.Equal(wantReset) {
		t.Fatalf("ResetAt = %v, want %v", info.ResetAt, wantReset)
	}
}

func TestParseRateLimitHeaders_ResetAt_InvalidTimeIgnored(t *testing.T) {
	t.Parallel()
	h := http.Header{}
	h.Set("x-ratelimit-reset-requests", "not-a-time")
	h.Set("x-ratelimit-remaining-requests", "5")

	info := ParseRateLimitHeaders(h)
	if info == nil {
		t.Fatal("expected non-nil (remaining-requests is valid)")
	}
	if info.ResetAt != nil {
		t.Fatalf("ResetAt should be nil for invalid time, got %v", info.ResetAt)
	}
}

func TestParseRateLimitHeaders(t *testing.T) {
	t.Parallel()
	intPtr := func(v int) *int { return &v }
	timePtr := func(v time.Time) *time.Time { return &v }
	at := func(day, hour int) time.Time { return time.Date(2026, 2, day, hour, 0, 0, 0, time.UTC) }
	cases := []struct {
		name    string
		headers map[string]string
		want    *RateLimitInfo
	}{
		{
			name: "all present",
			headers: map[string]string{
				"x-ratelimit-remaining-requests": "99",
				"x-ratelimit-limit-requests":     "100",
				"x-ratelimit-remaining-tokens":   "9999",
				"x-ratelimit-limit-tokens":       "10000",
				"x-ratelimit-reset-requests":     "2026-02-10T12:00:00Z",
			},
			want: &RateLimitInfo{
				RequestsRemaining: intPtr(99),
				RequestsLimit:     intPtr(100),
				TokensRemaining:   intPtr(9999),
				TokensLimit:       intPtr(10000),
				ResetAt:           timePtr(at(10, 12)),
			},
		},
		{name: "no headers returns nil"},
		{
			name:    "partial headers",
			headers: map[string]string{"x-ratelimit-remaining-requests": "50"},
			want:    &RateLimitInfo{RequestsRemaining: intPtr(50)},
		},
		{
			name: "invalid number is ignored",
			headers: map[string]string{
				"x-ratelimit-remaining-requests": "not-a-number",
				"x-ratelimit-limit-tokens":       "1000",
			},
			want: &RateLimitInfo{TokensLimit: intPtr(1000)},
		},
		{
			name: "reset-requests takes priority over reset-tokens",
			headers: map[string]string{
				"x-ratelimit-reset-requests": "2026-02-10T12:00:00Z",
				"x-ratelimit-reset-tokens":   "2026-02-10T13:00:00Z",
			},
			want: &RateLimitInfo{ResetAt: timePtr(at(10, 12))},
		},
		{
			name:    "reset-tokens fallback",
			headers: map[string]string{"x-ratelimit-reset-tokens": "2026-02-10T13:00:00Z"},
			want:    &RateLimitInfo{ResetAt: timePtr(at(10, 13))},
		},
		{
			name:    "reset-requests HTTP-date",
			headers: map[string]string{"x-ratelimit-reset-requests": "Tue, 10 Feb 2026 14:00:00 GMT"},
			want:    &RateLimitInfo{ResetAt: timePtr(at(10, 14))},
		},
		{
			name: "invalid reset time is ignored",
			headers: map[string]string{
				"x-ratelimit-reset-requests":     "not-a-time",
				"x-ratelimit-remaining-requests": "5",
			},
			want: &RateLimitInfo{RequestsRemaining: intPtr(5)},
		},
	}
	checkInt := func(t *testing.T, field string, got, want *int) {
		t.Helper()
		if want == nil {
			if got != nil {
				t.Fatalf("%s should be nil, got %d", field, *got)
			}
			return
		}
		if got == nil || *got != *want {
			t.Fatalf("%s = %v, want %d", field, got, *want)
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			for key, value := range tc.headers {
				h.Set(key, value)
			}
			got := ParseRateLimitHeaders(h)
			if tc.want == nil {
				if got != nil {
					t.Fatalf("expected nil, got %+v", got)
				}
				return
			}
			if got == nil {
				t.Fatal("expected non-nil RateLimitInfo")
			}
			checkInt(t, "RequestsRemaining", got.RequestsRemaining, tc.want.RequestsRemaining)
			checkInt(t, "RequestsLimit", got.RequestsLimit, tc.want.RequestsLimit)
			checkInt(t, "TokensRemaining", got.TokensRemaining, tc.want.TokensRemaining)
			checkInt(t, "TokensLimit", got.TokensLimit, tc.want.TokensLimit)
			if tc.want.ResetAt == nil {
				if got.ResetAt != nil {
					t.Fatalf("ResetAt should be nil, got %v", *got.ResetAt)
				}
				return
			}
			if got.ResetAt == nil || !got.ResetAt.Equal(*tc.want.ResetAt) {
				t.Fatalf("ResetAt = %v, want %v", got.ResetAt, *tc.want.ResetAt)
			}
		})
	}
}
