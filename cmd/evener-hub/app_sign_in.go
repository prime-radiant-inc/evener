package hub

import (
	"context"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubedge"
	"primeradiant.com/evener/internal/appserver"
)

func registerSignInHandlers(server *appserver.Server, sessions *hubedge.BrowserSessions) {
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerSignInList, func(ctx context.Context, _ appwire.EmptyParams) (appwire.SignInListResponse, error) {
		signIns, err := sessions.List(ctx)
		return appwire.SignInListResponse{SignIns: signIns}, err
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerSignInRevoke, func(_ context.Context, params appwire.SignInRevokeParams) (appwire.EmptyResponse, error) {
		return appwire.EmptyResponse{}, sessions.Revoke(params.ID)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerSignInCreateLink, func(ctx context.Context, _ appwire.EmptyParams) (appwire.SignInCreateLinkResponse, error) {
		path, expires := sessions.CreateSignInCode(ctx)
		return appwire.SignInCreateLinkResponse{Path: path, ExpiresAt: expires.UnixMilli()}, nil
	})
}
