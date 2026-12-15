package hubedge

import "testing"

// FuzzHubEdgeBehaviorProgram replays one deterministic behavioral contract selected by the
// fuzz input. The seed corpus covers every production branch; mutation varies
// ordering and repetition without relying on network, wall clock, or host state.
func FuzzHubEdgeBehaviorProgram(f *testing.F) {
	checks := []func(*testing.T){
		checkLoadOrCreateAuthToken_RandomError,
		checkLoadOrCreateAuthToken_PersistsAndReloads,
		checkAuthGuard_AllowsExemptRoutes,
		checkAuthGuard_PathFormAuthenticatesEndToEnd,
		checkHandleAuth_BrowserBootstrapUsesOriginScopedCredential,
		checkAuthCookie_LegacyRawCookieReplacedOnSPASignIn,
		checkAuthGuard_QueryTokenDocumentOnDataRouteServesDirect,
		checkAuthGuard_QueryTokenDirectResponseIsNoStore,
		checkAuthGuard_PublicShellNeedsNoCredential,
		checkAuthGuard_RejectsLegacyRawTokenCookie,
		checkAuthGuard_RejectsQueryFormOnAuthEndpoint,
		checkAuthGuard_RejectsMissingToken,
		checkAuthGuard_RejectsCookieAlone,
		checkAuthGuard_AcceptsBearer,
		checkAuthGuard_RejectsWrongToken,
		checkAuthGuard_EmptyTokenBypassesAuth,
		checkHandleAuth_ValidatesAndSetsCookie,
		checkHandleAuth_RejectsWrongToken,
		checkHandleAuth_IgnoresQueryToken,
		checkHandleAuth_HonorsNextParam,
		checkHandleAuth_RejectsExternalNext,
		checkHandleAuth_NextStaysOnOrigin,
		checkAuthURLFor,
		checkLoadOrCreateAuthToken_EmptyRoot,
		checkLoadOrCreateAuthToken_MkdirAllError,
		checkLoadOrCreateAuthToken_ReadFileError,
		checkLoadOrCreateAuthToken_DoesNotFollowSymlinkAtTempName,
		checkAuthGuard_ReturnsHTMLForBrowser,
		checkAuthGuard_QueryTokenBootstrapsDocumentWithoutCookie,
		checkAuthGuard_QueryTokenDirectForSubresource,
		checkAuthGuard_RejectsWrongQueryToken,
		checkAuthGuard_IgnoresQueryTokenOnPOST,
		checkAuthGuard_401IsNoStore,
		checkAuthGuard_RefreshesDerivedCookieOnAuthenticatedRequest,
		checkAuthGuard_NoCookieRefreshForBearer,
		checkAuthGuard_ReturnsPlainForAPI,
		checkAuthGuard_SameHostHubsKeepDistinctDerivedCookies,
		checkCookieName_DistinctPerToken,
	}
	for i := range checks {
		f.Add(uint8(i))
	}
	f.Fuzz(func(t *testing.T, selector uint8) {
		checks[int(selector)%len(checks)](t)
	})
}
