package hub

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/nacl/box"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/testwait"
)

const deviceTestToken = "synthetic-hub-token"

// startDeviceHub serves a hub that phones can reach at a configured address.
// Starting it again on the same state root is a restart.
func startDeviceHub(t *testing.T, state string) (*WebServer, *httptest.Server) {
	t.Helper()
	web := NewWebServer(testWebConfig(t, hubcore.WebConfig{
		AuthToken: deviceTestToken, HubStateRoot: state, PublicURL: "http://hub.example.test:9180",
	}))
	server := httptest.NewServer(web.Handler())
	t.Cleanup(server.Close)
	return web, server
}

// pairPhone returns the secret in a new direct pairing link.
func pairPhone(t *testing.T, web *WebServer) string {
	t.Helper()
	response, err := dispatchMobilePairing(t, web, appwire.MobilePairingParams{})
	if err != nil {
		t.Fatal(err)
	}
	secret := linkSecret(response.AuthURL, "http://hub.example.test:9180")
	if secret == "" {
		t.Fatal("the pairing link is not one that installed apps can read")
	}
	return secret
}

// dialDevice connects an AppWire client the way a native app does. It returns
// nil when the hub refuses the credential.
func dialDevice(t *testing.T, hubURL, credential, userAgent string) *appwire.Client {
	t.Helper()
	ws, err := appwire.DialWebSocketWithHeaders(t.Context(), strings.Replace(hubURL, "http://", "ws://", 1)+"/rpc", nil,
		http.Header{"Authorization": {"Bearer " + credential}, "User-Agent": {userAgent}})
	if err != nil {
		return nil
	}
	client := appwire.NewClient(ws)
	t.Cleanup(func() { _ = client.Close() })
	client.Start(t.Context())
	if _, err := client.Initialize(t.Context(), appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatal(err)
	}
	return client
}

func deviceGet(t *testing.T, target, credential string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+credential)
	resp, err := (&http.Client{CheckRedirect: noRedirect}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

func currentSignIn(t *testing.T, client *appwire.Client) appwire.SignInEntry {
	t.Helper()
	entries := listSignIns(t, client)
	if len(entries) == 0 || !entries[0].Current {
		t.Fatalf("sign-ins = %+v, want the asking device first", entries)
	}
	return entries[0]
}

// requireRevocationCutsOff revokes id and waits for the device's socket to
// close.
func requireRevocationCutsOff(t *testing.T, operator, device *appwire.Client, hubURL, id, credential string) {
	t.Helper()
	if err := operator.Request(t.Context(), appwire.MethodEvenerSignInRevoke, appwire.SignInRevokeParams{ID: id}, &appwire.EmptyResponse{}); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(testwait.Budget(t))
	for open := true; open; {
		select {
		case _, open = <-device.Notifications():
		case <-deadline:
			t.Fatal("the revoked device's connection is still open")
		}
	}
	if status, _ := deviceGet(t, hubURL+"/api/debug/subscriptions", credential); status != http.StatusUnauthorized {
		t.Fatalf("revoked device: status %d, want 401", status)
	}
}

func TestPairedPhoneHoldsItsOwnRevocableSecret(t *testing.T) {
	state := t.TempDir()
	web, server := startDeviceHub(t, state)
	first, second := pairPhone(t, web), pairPhone(t, web)
	if first == deviceTestToken || first == second {
		t.Fatal("two phones were not given secrets of their own")
	}
	// A phone paired before devices had their own secrets holds the hub token.
	older := dialDevice(t, server.URL, deviceTestToken, "Older/1")
	if older == nil {
		t.Fatal("a phone holding the hub token was refused")
	}
	if entries := listSignIns(t, older); len(entries) != 0 {
		t.Fatalf("pairing links nobody used are listed: %+v", entries)
	}

	phone := dialDevice(t, server.URL, first, "Phone/1")
	kept := dialDevice(t, server.URL, second, "Phone/2")
	if phone == nil || kept == nil {
		t.Fatal("a paired phone was refused")
	}
	entry := currentSignIn(t, phone)
	if entry.UserAgent != "Phone/1" {
		t.Fatalf("listed as %q, want the name the phone gave", entry.UserAgent)
	}
	for _, path := range []string{"/api/debug/subscriptions", "/manifest.webmanifest"} {
		if status, _ := deviceGet(t, server.URL+path, first); status != http.StatusOK {
			t.Fatalf("%s: status %d, want 200", path, status)
		}
	}

	_, restarted := startDeviceHub(t, state)
	for name, secret := range map[string]string{"first": first, "second": second} {
		if status, _ := deviceGet(t, restarted.URL+"/api/debug/subscriptions", secret); status != http.StatusOK {
			t.Fatalf("%s phone after a hub restart: status %d, want 200", name, status)
		}
	}

	requireRevocationCutsOff(t, kept, phone, server.URL, entry.ID, first)
	if currentSignIn(t, kept).UserAgent != "Phone/2" {
		t.Fatal("the other phone lost its sign-in")
	}
}

// openEnvelope returns the credential an approved device decrypts.
func openEnvelope(t *testing.T, sealed string, secret *[32]byte) string {
	t.Helper()
	envelope, err := hex.DecodeString(sealed)
	if err != nil || len(envelope) < 68 {
		t.Fatalf("envelope of %d bytes: %v", len(envelope), err)
	}
	plain, ok := box.Open(nil, envelope[68:], (*[24]byte)(envelope[44:68]), (*[32]byte)(envelope[12:44]), secret)
	if !ok {
		t.Fatal("the approved device cannot open its envelope")
	}
	credential := plain[8+int(plain[4])+int(plain[5]):]
	if len(credential) != int(plain[6])<<8|int(plain[7]) {
		t.Fatal("the envelope's credential length is wrong")
	}
	return string(credential)
}

func TestInvitationPairingGivesOneRevocableSecret(t *testing.T) {
	state := t.TempDir()
	web, server := startDeviceHub(t, state)
	phoneSecret := pairPhone(t, web)
	issuer := dialDevice(t, server.URL, phoneSecret, "Phone/1")
	if issuer == nil {
		t.Fatal("the issuing phone was refused")
	}

	// The phone pairs another client with nothing but its own secret.
	var invite appwire.DevicePairingInvitation
	if err := issuer.Request(t.Context(), appwire.MethodEvenerDevicePairingCreate, appwire.DevicePairingCreateParams{Tailnet: true}, &invite); err != nil {
		t.Fatal(err)
	}
	public, private, err := box.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key := hex.EncodeToString(public[:])
	if _, status := pairingClaimHTTP(t, web, invite.Invitation, key); status != http.StatusOK {
		t.Fatalf("claim: status %d", status)
	}
	for range 2 { // a lost reply makes the operator's client ask again
		var approved appwire.DevicePairingStatus
		if err := issuer.Request(t.Context(), appwire.MethodEvenerDevicePairingApprove, appwire.DevicePairingApproveParams{Invitation: invite.Invitation, PublicKey: key}, &approved); err != nil {
			t.Fatal(err)
		}
	}
	reply, _ := pairingClaimHTTP(t, web, invite.Invitation, key)
	again, _ := pairingClaimHTTP(t, web, invite.Invitation, key)
	if reply.Envelope == "" || reply != again {
		t.Fatal("a repeated claim did not return the same envelope")
	}
	credential := openEnvelope(t, reply.Envelope, private)
	if credential == deviceTestToken || credential == phoneSecret {
		t.Fatal("the approved device was not given a secret of its own")
	}
	if entries := listSignIns(t, issuer); len(entries) != 2 {
		t.Fatalf("sign-ins = %+v, want the phone and the approved device", entries)
	}

	// A device may save the credential and first connect much later.
	_, restarted := startDeviceHub(t, state)
	if status, _ := deviceGet(t, restarted.URL+"/api/debug/subscriptions", credential); status != http.StatusOK {
		t.Fatalf("approved device after a hub restart: status %d, want 200", status)
	}
	device := dialDevice(t, server.URL, credential, "Handheld/1")
	if device == nil {
		t.Fatal("the approved device was refused")
	}
	entry := currentSignIn(t, device)
	if entry.UserAgent != "mobile" {
		t.Fatalf("listed as %q, want the name shown when it was approved", entry.UserAgent)
	}
	requireRevocationCutsOff(t, issuer, device, server.URL, entry.ID, credential)
}

// Revoking a sign-in means little if its holder could have read the hub token,
// so nothing a cookie or a device secret reaches may answer with it.
func TestNoRouteOrMethodReturnsTheHubToken(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	web, server := startDeviceHub(t, t.TempDir())
	device := pairPhone(t, web)
	cookie := func() *http.Cookie {
		resp, err := (&http.Client{CheckRedirect: noRedirect}).Get(server.URL + "/auth/" + deviceTestToken)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.Cookies()[0]
	}()

	// The sweep below calls every method, so nothing it reaches may use the
	// network or replace this process.
	installDenyTransport(t)
	stubSelfUpdate(t)

	for name, header := range map[string]http.Header{
		"browser": {"Cookie": {cookie.Name + "=" + cookie.Value}},
		"device":  {"Authorization": {"Bearer " + device}},
	} {
		for _, route := range []string{
			"/", "/new", "/schedules", "/settings", "/settings/clients", "/credentials", "/s/x", "/thread/x",
			"/manifest.webmanifest", "/popout.html", "/assets/", "/webassets/", "/doc/file", "/doc/image",
			"/api/health", "/api/debug/subscriptions", "/api/html-displays/x/y", "/api/device-pairing",
			"/api/voice/arm", "/api/voice/disarm", "/api/voice/status", "/api/voice/socket", "/api/speech/transcribe",
			"/auth/", "/auth/" + device, "/auth/code/x",
		} {
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				req := httptest.NewRequestWithContext(t.Context(), method, route, strings.NewReader("{}"))
				req.Header = header.Clone()
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				web.Handler().ServeHTTP(rec, req)
				var head bytes.Buffer
				_ = rec.Header().Write(&head)
				if strings.Contains(head.String()+rec.Body.String(), deviceTestToken) {
					t.Errorf("%s: %s %s returns the hub token", name, method, route)
				}
			}
		}
	}

	// Methods see only the sign-in's identity, never which credential it used.
	key := func() string {
		public, _, err := box.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return hex.EncodeToString(public[:])
	}()
	invite, err := pairingRPC[appwire.DevicePairingInvitation](t, web, appwire.MethodEvenerDevicePairingCreate, appwire.DevicePairingCreateParams{})
	if err != nil {
		t.Fatal(err)
	}
	pairingClaimHTTP(t, web, invite.Invitation, key)
	meaningful := map[string]any{
		appwire.MethodEvenerDevicePairingApprove: appwire.DevicePairingApproveParams{Invitation: invite.Invitation, PublicKey: key},
		appwire.MethodEvenerDevicePairingRead:    appwire.DevicePairingParams{Invitation: invite.Invitation},
	}
	for _, method := range appwire.Methods {
		if method.Scope != appwire.ScopeHub && method.Scope != appwire.ScopeBoth {
			continue
		}
		params := method.Params
		if p, ok := meaningful[method.Name]; ok {
			params = p
		}
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
		result, callErr := web.appRPC.Router().Dispatch(ctx, appwire.Request{ID: appwire.NewIntID(1), Method: method.Name, Params: raw})
		cancel()
		out, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		if callErr != nil {
			out = append(out, callErr.Error()...)
		}
		if bytes.Contains(out, []byte(deviceTestToken)) {
			t.Errorf("%s returns the hub token", method.Name)
		}
	}
}
