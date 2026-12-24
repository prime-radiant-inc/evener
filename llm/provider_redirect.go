package llm

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"primeradiant.com/evener/llm/registry"
)

// ProviderRedirectPolicy returns the http.Client CheckRedirect that every
// request carrying res's credentials must use. It refuses a redirect from
// https to http and drops credentials that must not follow the request to
// another host. next is the client's own policy; nil applies net/http's
// limit of 10 redirects.
func ProviderRedirectPolicy(res registry.Resolved, next func(*http.Request, []*http.Request) error) func(*http.Request, []*http.Request) error {
	credentialHeaders := make([]string, 0, len(res.CredentialHeaders)+1)
	if res.Transport.AuthHeader != "" {
		credentialHeaders = append(credentialHeaders, res.Transport.AuthHeader)
	}
	for name := range res.CredentialHeaders {
		credentialHeaders = append(credentialHeaders, name)
	}
	return func(req *http.Request, via []*http.Request) error {
		if next != nil {
			if err := next(req, via); err != nil {
				return err
			}
		} else if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if len(via) == 0 || via[0].URL == nil || req.URL == nil {
			return nil
		}
		// Once a request is on https it never continues in plaintext. Sending
		// it again gets the same redirect, so the error is not retryable.
		if last := via[len(via)-1].URL; last != nil && last.Scheme == "https" && req.URL.Scheme != "https" {
			return &ConfigurationError{Message: "refusing a redirect from https to " + req.URL.Scheme}
		}
		if !sameRedirectHost(via[0].URL, req.URL) {
			for _, name := range credentialHeaders {
				req.Header.Del(name)
			}
			// net/http keeps a bearer Authorization across ports and into
			// subdomains. Plain-http gateways rely on that, for example to
			// upgrade to https on another port; an https request keeps its
			// credential only on the host it was sent to.
			if via[0].URL.Scheme == "https" {
				req.Header.Del("Authorization")
			}
		}
		return nil
	}
}

// sameRedirectHost reports whether two URLs name the same host and port,
// regardless of case. Each scheme's default port counts as no port, so an
// upgrade from http to https between default ports stays on the same host; so
// does an upgrade that keeps an explicit port, whichever port that is.
func sameRedirectHost(a, b *url.URL) bool {
	return strings.EqualFold(a.Host, b.Host) ||
		strings.EqualFold(hostWithoutDefaultPort(a), hostWithoutDefaultPort(b))
}

func hostWithoutDefaultPort(u *url.URL) string {
	if u.Scheme == "https" {
		return strings.TrimSuffix(u.Host, ":443")
	}
	return strings.TrimSuffix(u.Host, ":80")
}
