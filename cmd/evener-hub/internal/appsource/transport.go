package appsource

import (
	"context"
	"net/http"
	"net/url"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/componentlog"
	"primeradiant.com/evener/internal/httpguard"
)

type appwireDialFunc func(context.Context, string, *http.Client, http.Header) (appwire.Transport, error)

func defaultAppwireDial(ctx context.Context, endpoint string, client *http.Client, header http.Header) (appwire.Transport, error) {
	if u, err := url.Parse(endpoint); err == nil {
		host := u.Host
		u.Host = httpguard.LoopbackAuthority(host)
		if u.Host != host {
			// A legacy daemon published its wildcard listener address and its
			// HTTP guard requires that authority, so only the dial address changes.
			return appwire.DialWebSocketWithHost(ctx, u.String(), client, header, host)
		}
	}
	return appwire.DialWebSocketWithHeaders(ctx, endpoint, client, header)
}

// hubLog captures stderr once because runClientKeepalive outlives the test
// that started it (connect uses context.WithoutCancel), so reading the
// mutable os.Stderr global from that goroutine races any test that swaps
// and restores os.Stderr (issue #837).
var hubLog = componentlog.New("hub")
