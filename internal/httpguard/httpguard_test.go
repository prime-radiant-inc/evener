package httpguard

import (
	"net/http"
	"testing"
)

func FuzzPolicy(f *testing.F) {
	for _, seed := range []struct{ allowed, host, origin string }{
		{"", "evil", "http://evil"},
		{"127.0.0.1:8080", "127.0.0.1:8080", ""},
		{"127.0.0.1:8080", "localhost:8080", "http://localhost:8080"},
		{"localhost:8080", "127.0.0.1:8080", "http://127.0.0.1:8080"},
		{"[::1]:8080", "localhost:8080", "http://localhost:8080"},
		{"example.com", "other.example", ""},
		{"example.com", "example.com", "http://other.example"},
		{":8080", ":8080", "http://:8080"},
	} {
		f.Add(seed.allowed, seed.host, seed.origin)
	}
	f.Fuzz(func(t *testing.T, allowed, host, origin string) {
		p := NewSameOriginPolicy(allowed)
		r := &http.Request{Host: host, Header: make(http.Header)}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		reason := p.Rejection(r)
		if len(p.hosts) == 0 && reason != "" {
			t.Fatalf("zero policy rejected request: %q", reason)
		}
		if reason != "" && reason != "forbidden host" && reason != "forbidden origin" {
			t.Fatalf("unexpected rejection %q", reason)
		}
	})
}

func TestWildcardAllowedHostIncludesAdvertisedLoopback(t *testing.T) {
	for _, tc := range []struct {
		name    string
		allowed string
		host    string
		origin  string
		want    bool
	}{
		{name: "IPv4 bind", allowed: "0.0.0.0:8080", host: "0.0.0.0:8080", want: true},
		{name: "IPv4 loopback", allowed: "0.0.0.0:8080", host: "127.0.0.1:8080", origin: "http://127.0.0.1:8080", want: true},
		{name: "IPv4 explicit loopback alias", allowed: "127.0.0.1:8080", host: "localhost:8080", origin: "http://localhost:8080", want: true},
		{name: "IPv6 loopback", allowed: "[::]:8080", host: "[::1]:8080", origin: "http://[::1]:8080", want: true},
		{name: "IPv6 explicit loopback alias", allowed: "[::1]:8080", host: "localhost:8080", origin: "http://localhost:8080", want: true},
		{name: "unrelated host", allowed: "0.0.0.0:8080", host: "192.0.2.1:8080", want: false},
		{name: "unrelated origin", allowed: "0.0.0.0:8080", host: "127.0.0.1:8080", origin: "http://192.0.2.1:8080", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &http.Request{Host: tc.host, Header: make(http.Header)}
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			if got := NewSameOriginPolicy(tc.allowed).Rejection(r) == ""; got != tc.want {
				t.Fatalf("allowed = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWildcardAllowedHostOmitsLocalhostAlias(t *testing.T) {
	for _, wildcard := range []string{"0.0.0.0:8080", "[::]:8080"} {
		for _, origin := range []string{"", "http://localhost:8080"} {
			r := &http.Request{Host: "localhost:8080", Header: make(http.Header)}
			if origin != "" {
				r.Header.Set("Origin", origin)
			}
			if reason := NewSameOriginPolicy(wildcard).Rejection(r); reason == "" {
				t.Fatalf("wildcard %q admitted localhost alias with origin %q", wildcard, origin)
			}
		}
	}
}

func TestHubTokenAuthorizedRejectsEmptyExpected(t *testing.T) {
	for _, header := range []string{"", "Bearer ", "Bearer anything", "Basic anything"} {
		if HubTokenAuthorized("", header) {
			t.Fatalf("empty expected token authorized header %q", header)
		}
		if HubTokenAuthorized("   ", header) {
			t.Fatalf("blank expected token authorized header %q", header)
		}
	}
}

func FuzzHubTokenAuthorized(f *testing.F) {
	for _, seed := range []struct{ expected, header string }{
		{"", ""}, {"   ", "Bearer    "}, {"secret", ""}, {"secret", "Basic secret"},
		{"secret", "Bearer secret"}, {"secret", "Bearer  secret  "}, {"secret", "Bearer wrong"},
	} {
		f.Add(seed.expected, seed.header)
	}
	f.Fuzz(func(t *testing.T, expected, header string) {
		got := HubTokenAuthorized(expected, header)
		if expected == "" && got {
			t.Fatal("empty expected token must not authorize")
		}
	})
}
