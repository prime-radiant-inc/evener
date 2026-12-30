package hub

import (
	"context"
	"net/http/httptest"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// nearHubOf starts a hub that reaches far over the attach bridge, as the host
// named "far".
func nearHubOf(t *testing.T, far *httptest.Server) *httptest.Server {
	t.Helper()
	bridge := dialProvisionBridge(t, far)
	near, web := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: hubcore.NewPastIndex("")})
	t.Cleanup(near.Close)
	web.sources.Add(appsource.NewRemoteHubSource("far", nil, func(context.Context, string) (*appwire.Client, error) {
		return bridge, nil
	}))
	return near
}
