package llm

import (
	"net/http"
	"testing"
	"time"
)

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
