package protocolhttp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func TestDoDropsCredentialHeadersOnCrossHostRedirect(t *testing.T) {
	var targetHeaders http.Header
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHeaders = r.Header.Clone()
		_, _ = w.Write([]byte(`{"id":"r1"}`))
	}))
	defer target.Close()

	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/target", http.StatusFound)
	}))
	defer source.Close()

	res := testRes(source.URL, registry.AuthHeader)
	res.Transport.AuthHeader = "x-api-key"
	res.CredentialHeaders = map[string]string{"X-Gateway-Key": "gateway-secret"}
	call := &Call{
		Operation: "responses.create",
		Method:    http.MethodGet,
		URL:       source.URL + "/redirect",
		Req:       llm.Request{Model: "m"},
		Res:       res,
		Client:    source.Client(),
	}
	if err := Do(context.Background(), call, nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"X-Api-Key", "X-Gateway-Key"} {
		if got := targetHeaders.Get(name); got != "" {
			t.Errorf("cross-host redirect sent %s = %q, want no credential", name, got)
		}
	}

	// A redirect within the same host must retain both configured credentials.
	var sameHostHeaders http.Header
	sameHost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/target", http.StatusFound)
			return
		}
		sameHostHeaders = r.Header.Clone()
		_, _ = w.Write([]byte(`{"id":"r1"}`))
	}))
	defer sameHost.Close()
	res.Transport.BaseURL = sameHost.URL
	call.URL = sameHost.URL + "/redirect"
	call.Client = sameHost.Client()
	if err := Do(context.Background(), call, nil); err != nil {
		t.Fatal(err)
	}
	if got := sameHostHeaders.Get("X-Api-Key"); got != res.Credential.Value {
		t.Errorf("same-host redirect x-api-key = %q, want %q", got, res.Credential.Value)
	}
	if got := sameHostHeaders.Get("X-Gateway-Key"); got != "gateway-secret" {
		t.Errorf("same-host redirect X-Gateway-Key = %q, want gateway-secret", got)
	}
}

// originRoutes answers each request from the handler registered for its
// scheme and host, standing in for the servers behind a redirect.
type originRoutes map[string]http.HandlerFunc

func (o originRoutes) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	o[req.URL.Scheme+"://"+req.URL.Host](rec, req)
	return rec.Result(), nil
}

// followRedirect sends a credentialed POST to from, which redirects to the
// other origin, and returns the headers that origin received (nil when it was
// never asked).
func followRedirect(t *testing.T, auth, from, to string) (http.Header, error) {
	t.Helper()
	var received http.Header
	routes := originRoutes{
		from: func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, to+"/target", http.StatusTemporaryRedirect)
		},
		to: func(w http.ResponseWriter, r *http.Request) {
			received = r.Header.Clone()
			_, _ = w.Write([]byte(`{"id":"r1"}`))
		},
	}
	// testRes also sends the X-Gateway-Key credential header.
	res := testRes(from, auth)
	if auth == registry.AuthHeader {
		res.Transport.AuthHeader = "x-api-key"
	}
	err := Do(context.Background(), &Call{
		Operation: "responses.create",
		Method:    http.MethodPost,
		URL:       from + "/redirect",
		Body:      map[string]any{"input": "hi"},
		Req:       llm.Request{Model: "m"},
		Res:       res,
		Client:    &http.Client{Transport: routes},
	}, nil)
	return received, err
}

func TestDoRefusesHTTPSToHTTPRedirect(t *testing.T) {
	for _, to := range []string{"http://api.example.test", "http://other.example.test"} {
		received, err := followRedirect(t, registry.AuthHeader, "https://api.example.test", to)
		if err == nil {
			t.Errorf("redirect to %s succeeded, want it refused", to)
		}
		if class := llm.Classify(err); class != llm.ErrorClassPermanent {
			t.Errorf("redirect to %s failed with class %v, want permanent: a retry gets the same redirect", to, class)
		}
		if received != nil {
			t.Errorf("the plain-http hop to %s was requested", to)
		}
	}
}

func TestDoRefusesHTTPAfterAnUpgradeToHTTPS(t *testing.T) {
	const start, upgraded, downgraded = "http://gateway.test", "https://gateway.test", "http://plain.gateway.test"
	redirectTo := func(target string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target, http.StatusTemporaryRedirect)
		}
	}
	reached := false
	err := Do(context.Background(), &Call{
		Operation: "responses.create",
		Method:    http.MethodPost,
		URL:       start,
		Body:      map[string]any{"input": "hi"},
		Req:       llm.Request{Model: "m"},
		Res:       testRes(start, registry.AuthBearer),
		Client: &http.Client{Transport: originRoutes{
			start:      redirectTo(upgraded),
			upgraded:   redirectTo(downgraded),
			downgraded: func(w http.ResponseWriter, _ *http.Request) { reached = true; _, _ = w.Write([]byte(`{}`)) },
		}},
	}, nil)
	if err == nil || reached {
		t.Errorf("err = %v, plain-http hop reached = %t, want it refused", err, reached)
	}
}

func TestDoDropsCredentialsWhenHTTPSRedirectChangesHost(t *testing.T) {
	for _, auth := range []string{registry.AuthHeader, registry.AuthBearer} {
		for _, to := range []string{"https://eu.example.test", "https://example.test:8443", "https://elsewhere.test"} {
			received, err := followRedirect(t, auth, "https://example.test", to)
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"X-Api-Key", "Authorization", "X-Gateway-Key"} {
				if got := received.Get(name); got != "" {
					t.Errorf("%s auth: redirect to %s sent %s = %q, want no credential", auth, to, name, got)
				}
			}
		}
	}
}

// A redirect that only spells the host in another case or names the default port
// stays on the same host. A plain-http gateway also keeps its bearer when it
// moves to another port or a subdomain.
func TestDoKeepsCredentialsAcrossGatewayRedirects(t *testing.T) {
	for _, tc := range []struct {
		name, auth, from, to string
		want                 map[string]string
	}{
		{"header on one http host spelled differently", registry.AuthHeader, "http://Gateway.test:80", "http://gateway.test",
			map[string]string{"X-Api-Key": "key-secret", "X-Gateway-Key": "gw-secret"}},
		{"header on one https host naming the default port", registry.AuthHeader, "https://gateway.test:443", "https://gateway.test",
			map[string]string{"X-Api-Key": "key-secret", "X-Gateway-Key": "gw-secret"}},
		{"header on one https host in another case", registry.AuthHeader, "https://Gateway.test", "https://gateway.test",
			map[string]string{"X-Api-Key": "key-secret", "X-Gateway-Key": "gw-secret"}},
		{"bearer on one https host naming the default port", registry.AuthBearer, "https://gateway.test:443", "https://gateway.test",
			map[string]string{"Authorization": "Bearer key-secret", "X-Gateway-Key": "gw-secret"}},
		{"bearer on one https host in another case", registry.AuthBearer, "https://Gateway.test", "https://gateway.test",
			map[string]string{"Authorization": "Bearer key-secret", "X-Gateway-Key": "gw-secret"}},
		{"header upgrade on one host", registry.AuthHeader, "http://gateway.test", "https://gateway.test",
			map[string]string{"X-Api-Key": "key-secret", "X-Gateway-Key": "gw-secret"}},
		{"header upgrade on one explicit https port", registry.AuthHeader, "http://gateway.test:443", "https://Gateway.test:443",
			map[string]string{"X-Api-Key": "key-secret", "X-Gateway-Key": "gw-secret"}},
		{"header upgrade on one explicit http port", registry.AuthHeader, "http://gateway.test:80", "https://gateway.test:80",
			map[string]string{"X-Api-Key": "key-secret", "X-Gateway-Key": "gw-secret"}},
		{"bearer upgrade on one host", registry.AuthBearer, "http://gateway.test", "https://gateway.test",
			map[string]string{"Authorization": "Bearer key-secret", "X-Gateway-Key": "gw-secret"}},
		{"bearer upgrade to another port", registry.AuthBearer, "http://gateway.test:4000", "https://gateway.test:4443",
			map[string]string{"Authorization": "Bearer key-secret"}},
		{"bearer to another http port", registry.AuthBearer, "http://localhost:11434", "http://localhost:11435",
			map[string]string{"Authorization": "Bearer key-secret"}},
		{"bearer upgrade to a subdomain", registry.AuthBearer, "http://gateway.test", "https://www.gateway.test",
			map[string]string{"Authorization": "Bearer key-secret"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			received, err := followRedirect(t, tc.auth, tc.from, tc.to)
			if err != nil {
				t.Fatal(err)
			}
			for name, want := range tc.want {
				if got := received.Get(name); got != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
		})
	}
}

func TestDoFollowsRedirectsThroughAnHTTPProxy(t *testing.T) {
	var received http.Header
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != "llm.internal.test" {
			t.Errorf("proxy was asked for host %q", r.URL.Host)
		}
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "http://llm.internal.test/target", http.StatusTemporaryRedirect)
			return
		}
		received = r.Header.Clone()
		_, _ = w.Write([]byte(`{"id":"r1"}`))
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	defer client.CloseIdleConnections()
	call := &Call{
		Operation: "responses.create",
		Method:    http.MethodPost,
		URL:       "http://llm.internal.test/redirect",
		Body:      map[string]any{"input": "hi"},
		Req:       llm.Request{Model: "m"},
		Res:       testRes("http://llm.internal.test", registry.AuthBearer),
		Client:    client,
	}
	if err := Do(context.Background(), call, nil); err != nil {
		t.Fatal(err)
	}
	if got := received.Get("Authorization"); got != "Bearer key-secret" {
		t.Errorf("proxied redirect Authorization = %q, want the bearer", got)
	}
}
