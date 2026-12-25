package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/auth/githubcopilot"
	authopenai "primeradiant.com/evener/auth/openai"
	"primeradiant.com/evener/auth/openai/oaitest"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/tokenauth"
	"primeradiant.com/evener/llm/registry"
)

const copilotDeviceInstanceToml = "[providers.work]\nbase = \"github-copilot\"\n"

// gatewayCopilotDeviceToml is a Copilot instance whose default model generates
// through a separate API-key gateway. Its connection is still the account, so
// Settings must offer the Copilot sign-in and not the gateway key.
const gatewayCopilotDeviceToml = `
[providers.work]
base = "github-copilot"
api_key_env = ["GATEWAY_KEY"]
default_model = "claude-x"
[providers.work.models."claude-x"]
auth = "bearer"
base_url = "https://gateway.example.com/v1"
`

// writeCopilotOAuthRecord stores a launchable Copilot record for instance.
func writeCopilotOAuthRecord(t *testing.T, stateDir, instance, email string) githubcopilot.AuthRecord {
	t.Helper()
	record := githubcopilot.AuthRecord{
		Instance: instance, Scheme: githubcopilot.AuthScheme, Version: 1,
		AccessToken: "github-access-" + instance, CopilotToken: "copilot-session-" + instance,
		AccountID: "account-1", Email: email,
		ObtainedAt: time.Now().Add(-time.Hour), CopilotExpiry: time.Now().Add(24 * time.Hour),
	}
	if err := githubcopilot.SaveAuth(stateDir, instance, record); err != nil {
		t.Fatalf("SaveAuth(%s): %v", instance, err)
	}
	return record
}

// copilotDeviceTransport scripts the GitHub endpoints a Copilot device
// sign-in uses, so the hub runs its real device-flow code without a network.
// Requests are counted by path, which is how a test proves a poll stayed
// local.
type copilotDeviceTransport struct {
	mu            sync.Mutex
	calls         map[string]int
	device        string
	polls         []string
	user          string
	session       string
	userEntered   chan struct{}
	userRelease   chan struct{}
	userEnterOnce *sync.Once
}

func newCopilotDeviceTransport() *copilotDeviceTransport {
	return &copilotDeviceTransport{
		calls: map[string]int{},
		device: `{"device_code":"device-code-1","user_code":"USER-1",` +
			`"verification_uri":"https://github.com/login/device","expires_in":600,"interval":5}`,
		polls: []string{`{"error":"authorization_pending"}`},
		user:  `{"id":42,"login":"octocat","email":"octocat@example.test"}`,
		session: fmt.Sprintf(`{"token":"copilot-session-token","expires_at":%d}`,
			time.Now().Add(24*time.Hour).Unix()),
	}
}

func (t *copilotDeviceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.mu.Lock()
	t.calls[req.URL.Path]++
	call := t.calls[req.URL.Path]
	body := ""
	var entered, release chan struct{}
	var enterOnce *sync.Once
	switch req.URL.Path {
	case "/login/device/code":
		body = t.device
	case "/login/oauth/access_token":
		index := min(call-1, len(t.polls)-1)
		body = t.polls[index]
	case "/user":
		entered, release, enterOnce = t.userEntered, t.userRelease, t.userEnterOnce
		body = t.user
	case "/copilot_internal/v2/token":
		body = t.session
	default:
		t.mu.Unlock()
		return nil, fmt.Errorf("unexpected Copilot request path %q", req.URL.Path)
	}
	t.mu.Unlock()
	if entered != nil {
		enterOnce.Do(func() { close(entered) })
	}
	if release != nil {
		<-release
	}
	return &http.Response{
		StatusCode: http.StatusOK, Status: "200 OK",
		Header:  http.Header{"Content-Type": {"application/json"}},
		Body:    io.NopCloser(strings.NewReader(body)),
		Request: req,
	}, nil
}

func (t *copilotDeviceTransport) callCount(path string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.calls[path]
}

// blockAccountPreparation parks the account request until release runs and
// returns the channel that reports it arrived.
func (t *copilotDeviceTransport) blockAccountPreparation() (entered <-chan struct{}, release func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	enteredCh := make(chan struct{})
	releaseCh := make(chan struct{})
	t.userEntered, t.userRelease = enteredCh, releaseCh
	t.userEnterOnce = &sync.Once{}
	var once sync.Once
	return enteredCh, func() { once.Do(func() { close(releaseCh) }) }
}

// newCopilotDeviceTestController builds a hermetic controller over providers
// whose GitHub and Copilot endpoints are the transport's, with a movable clock.
func newCopilotDeviceTestController(t *testing.T, providers string) (*hubAuthController, *copilotDeviceTransport, *time.Time) {
	t.Helper()
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	ctrl := newTestAuthController(t, dir, t.TempDir(), writeProvidersToml(t, dir, providers))
	transport := newCopilotDeviceTransport()
	ctrl.client = &http.Client{Transport: transport}
	ctrl.copilotService = githubcopilot.NewService(ctrl.copilotCfg, ctrl.client)
	now := time.Now()
	ctrl.now = func() time.Time { return now }
	return ctrl, transport, &now
}

// TestAuth_CopilotStatusReportsTheStoredRecord is the signed-in half of the
// status read: a launchable Copilot record is an OAuth sign-in, with the
// record's account identity and no token on the wire.
func TestAuth_CopilotStatusReportsTheStoredRecord(t *testing.T) {
	dir := t.TempDir()
	stateDir := t.TempDir()
	record := writeCopilotOAuthRecord(t, stateDir, "work", "octocat@example.test")
	ctrl := newTestAuthController(t, dir, stateDir, writeProvidersToml(t, dir, copilotDeviceInstanceToml))

	got, err := ctrl.Status(appwire.AuthStatusParams{Provider: "work"})
	if err != nil {
		t.Fatalf("Status(work): %v", err)
	}
	if !got.Supported || !got.SignedIn || got.ActiveSource != "oauth" {
		t.Fatalf("Status(work) = %+v, want a supported OAuth sign-in", got)
	}
	if want := []string{"oauth"}; !slices.Equal(got.AuthModes, want) {
		t.Fatalf("AuthModes = %v, want %v", got.AuthModes, want)
	}
	if !got.HasStoredOAuth || got.Email != "octocat@example.test" || got.StoredEmail != "octocat@example.test" {
		t.Fatalf("Status(work) = %+v, want the record's stored identity", got)
	}
	if got.AccountID != "account-1" {
		t.Fatalf("AccountID = %q, want account-1", got.AccountID)
	}
	if got.NeedsLogin || got.NeedsRefresh || got.RefreshRejected {
		t.Fatalf("Status(work) = %+v, want a record that needs neither a refresh nor a login", got)
	}
	if got.ConfigRevision == "" {
		t.Fatal("ConfigRevision is empty: a Copilot row is fenced like every other credential")
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []struct {
		field string
		value string
	}{
		{field: "AccessToken", value: record.AccessToken},
		{field: "CopilotToken", value: record.CopilotToken},
	} {
		if strings.Contains(string(encoded), token.value) {
			t.Fatalf("status response leaked %s", token.field)
		}
	}
}

// TestAuth_CopilotSettingsIgnoreGatewayGenerationTransport pins that Settings
// reads the connection, not the generation row: a Copilot instance whose
// default model leaves through an API-key gateway still offers the Copilot
// device sign-in, reports the account's credential source, and keeps the
// OAuth credential fence that refuses a stored key.
func TestAuth_CopilotSettingsIgnoreGatewayGenerationTransport(t *testing.T) {
	dir := t.TempDir()
	stateDir := t.TempDir()
	writeCopilotOAuthRecord(t, stateDir, "work", "octocat@example.test")
	ctrl := newTestAuthController(t, dir, stateDir, writeProvidersToml(t, dir, gatewayCopilotDeviceToml),
		map[string]string{"GATEWAY_KEY": "gw-secret"})
	transport := newCopilotDeviceTransport()
	ctrl.client = &http.Client{Transport: transport}
	ctrl.copilotService = githubcopilot.NewService(ctrl.copilotCfg, ctrl.client)

	got, err := ctrl.Status(appwire.AuthStatusParams{Provider: "work"})
	if err != nil {
		t.Fatalf("Status(work): %v", err)
	}
	if !got.Supported || !got.SignedIn || got.ActiveSource != "oauth" {
		t.Fatalf("Status(work) = %+v, want the Copilot account's OAuth sign-in", got)
	}
	if want := []string{"oauth"}; !slices.Equal(got.AuthModes, want) {
		t.Fatalf("AuthModes = %v, want %v", got.AuthModes, want)
	}
	if got.EnvVar != "" {
		t.Fatalf("EnvVar = %q, want no gateway variable offered for a Copilot account", got.EnvVar)
	}
	if !got.HasStoredOAuth {
		t.Fatal("HasStoredOAuth = false, want the account's stored record")
	}

	start, err := ctrl.DeviceStart(context.Background(), appwire.AuthDeviceStartParams{Provider: "work"})
	if err != nil {
		t.Fatalf("DeviceStart(work): %v", err)
	}
	if start.Fallback || start.FlowID == "" || start.UserCode != "USER-1" {
		t.Fatalf("DeviceStart(work) = %+v, want the Copilot device flow", start)
	}

	if _, err := ctrl.ApiKeySet(appwire.AuthApiKeySetParams{Provider: "work", Value: "sk-test"}); !errors.Is(err, errAPIKeyForOAuthInstance) {
		t.Fatalf("ApiKeySet(work) err = %v, want the OAuth-record refusal", err)
	}
	if _, ok := ctrl.storedKey("work"); ok {
		t.Fatal("ApiKeySet stored a key under the Copilot account")
	}
}

// TestAuth_CopilotStatusWithoutAUsableRecord is the signed-out half: a
// missing or corrupt record is reported as the sign-in the pane must offer,
// not as an unreadable row.
func TestAuth_CopilotStatusWithoutAUsableRecord(t *testing.T) {
	for _, tt := range []struct {
		name   string
		record func(t *testing.T, stateDir string)
	}{
		{name: "missing"},
		{name: "corrupt", record: func(t *testing.T, stateDir string) {
			t.Helper()
			path := githubcopilot.AuthFilePath(stateDir, "work")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("not a record"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			stateDir := t.TempDir()
			if tt.record != nil {
				tt.record(t, stateDir)
			}
			ctrl := newTestAuthController(t, dir, stateDir, writeProvidersToml(t, dir, copilotDeviceInstanceToml))
			got, err := ctrl.Status(appwire.AuthStatusParams{Provider: "work"})
			if err != nil {
				t.Fatalf("Status(work): %v", err)
			}
			if !got.Supported || got.SignedIn || got.ActiveSource != "none" || got.Error != "" {
				t.Fatalf("Status(work) = %+v, want an unsigned-in OAuth row", got)
			}
			if want := []string{"oauth"}; !slices.Equal(got.AuthModes, want) {
				t.Fatalf("AuthModes = %v, want %v", got.AuthModes, want)
			}
			if got.HasStoredOAuth {
				t.Fatalf("HasStoredOAuth = true for a %s record", tt.name)
			}
		})
	}
}

// TestAuth_CopilotLogoutRemovesTheStoredRecord pins sign-out: the record is
// removed so the next launch needs a fresh login, a second logout reports
// nothing removed, and a corrupt record is removed too.
func TestAuth_CopilotLogoutRemovesTheStoredRecord(t *testing.T) {
	dir := t.TempDir()
	stateDir := t.TempDir()
	writeCopilotOAuthRecord(t, stateDir, "work", "octocat@example.test")
	ctrl := newTestAuthController(t, dir, stateDir, writeProvidersToml(t, dir, copilotDeviceInstanceToml))

	resp, err := ctrl.Logout(appwire.AuthLogoutParams{Provider: "work"})
	if err != nil {
		t.Fatalf("Logout(work): %v", err)
	}
	if !resp.Removed {
		t.Fatal("Logout(work).Removed = false, want the stored record reported removed")
	}
	if resp.Status.SignedIn || resp.Status.ActiveSource != "none" {
		t.Fatalf("post-logout status = %+v, want signed out", resp.Status)
	}
	if _, err := githubcopilot.LoadAuth(stateDir, "work"); !errors.Is(err, githubcopilot.ErrAuthNotFound) {
		t.Fatalf("LoadAuth(work) err = %v, want ErrAuthNotFound", err)
	}

	again, err := ctrl.Logout(appwire.AuthLogoutParams{Provider: "work"})
	if err != nil {
		t.Fatalf("second Logout(work): %v", err)
	}
	if again.Removed {
		t.Fatal("second Logout(work).Removed = true, want nothing removed")
	}

	path := githubcopilot.AuthFilePath(stateDir, "work")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not a record"), 0o600); err != nil {
		t.Fatal(err)
	}
	corrupt, err := ctrl.Logout(appwire.AuthLogoutParams{Provider: "work"})
	if err != nil {
		t.Fatalf("Logout of a corrupt record: %v", err)
	}
	if !corrupt.Removed {
		t.Fatal("Logout of a corrupt record reported nothing removed: sign-out must clear it")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt record still on disk: %v", err)
	}
}

// TestAuth_CopilotRefusesAStoredAPIKey pins the scheme classification: a
// Copilot instance reads its OAuth record and no stored key, so both the
// direct set and the conditional push must refuse to store one.
func TestAuth_CopilotRefusesAStoredAPIKey(t *testing.T) {
	dir := t.TempDir()
	ctrl := newTestAuthController(t, dir, t.TempDir(), writeProvidersToml(t, dir, copilotDeviceInstanceToml))

	if _, err := ctrl.ApiKeySet(appwire.AuthApiKeySetParams{Provider: "work", Value: "sk-test"}); !errors.Is(err, errAPIKeyForOAuthInstance) {
		t.Fatalf("ApiKeySet(work) err = %v, want the OAuth-record refusal", err)
	}
	if _, ok := ctrl.storedKey("work"); ok {
		t.Fatal("ApiKeySet stored a key under a Copilot instance")
	}

	resp, err := ctrl.ApiKeyConditionalSet(appwire.ApiKeyConditionalSetParams{Provider: "work", Value: "sk-test"})
	if err != nil {
		t.Fatalf("ApiKeyConditionalSet(work): %v", err)
	}
	if resp.Action != appwire.ApiKeyConditionalSetActionSkipped {
		t.Fatalf("ApiKeyConditionalSet(work).Action = %q, want skipped", resp.Action)
	}
	if _, ok := ctrl.storedKey("work"); ok {
		t.Fatal("ApiKeyConditionalSet stored a key under a Copilot instance")
	}
}

// TestAuth_CopilotDevicePollPendingThenAuthorized drives the real device flow
// against a scripted GitHub: the start carries the code and its real expiry,
// a poll before NextPollAt is answered locally, pending and authorized polls
// reach GitHub, and the authorized poll saves the record and commits once.
func TestAuth_CopilotDevicePollPendingThenAuthorized(t *testing.T) {
	ctrl, transport, now := newCopilotDeviceTestController(t, copilotDeviceInstanceToml)
	transport.polls = []string{
		`{"error":"authorization_pending"}`,
		`{"access_token":"github-access-token","token_type":"bearer","scope":"read:user"}`,
	}
	var commits []authCommitted
	ctrl.OnCommitted(func(change authCommitted) { commits = append(commits, change) })

	start, err := ctrl.DeviceStart(context.Background(), appwire.AuthDeviceStartParams{Provider: "work"})
	if err != nil {
		t.Fatalf("DeviceStart: %v", err)
	}
	if start.Fallback || start.UserCode != "USER-1" || start.VerificationURL != "https://github.com/login/device" {
		t.Fatalf("DeviceStart = %+v, want the device code", start)
	}
	if start.IntervalSeconds != 5 || start.ExpiresInSeconds != 600 {
		t.Fatalf("DeviceStart timing = interval %d expiry %d, want the code's 5 and 600",
			start.IntervalSeconds, start.ExpiresInSeconds)
	}

	poll := func(origin string) appwire.AuthDevicePollResponse {
		t.Helper()
		resp, err := ctrl.DevicePoll(context.Background(), appwire.AuthDevicePollParams{
			Provider: "work", FlowID: start.FlowID, OriginClientId: origin,
		})
		if err != nil {
			t.Fatalf("DevicePoll: %v", err)
		}
		return resp
	}

	if got := poll(""); got.State != "pending" {
		t.Fatalf("poll before NextPollAt = %+v, want pending", got)
	}
	if calls := transport.callCount("/login/oauth/access_token"); calls != 0 {
		t.Fatalf("poll before NextPollAt made %d GitHub calls, want 0", calls)
	}

	*now = now.Add(5 * time.Second)
	if got := poll(""); got.State != "pending" {
		t.Fatalf("first outbound poll = %+v, want pending", got)
	}
	if calls := transport.callCount("/login/oauth/access_token"); calls != 1 {
		t.Fatalf("first outbound poll made %d GitHub calls, want 1", calls)
	}

	*now = now.Add(5 * time.Second)
	got := poll("client-7")
	if got.State != "authorized" || got.Status == nil {
		t.Fatalf("authorized poll = %+v, want authorized with a status", got)
	}
	if !got.Status.SignedIn || got.Status.ActiveSource != "oauth" || got.Status.Email != "octocat@example.test" {
		t.Fatalf("authorized status = %+v, want the signed-in Copilot account", got.Status)
	}

	record, err := githubcopilot.LoadAuth(ctrl.stateDir, "work")
	if err != nil {
		t.Fatalf("LoadAuth(work): %v", err)
	}
	if record.Scheme != githubcopilot.AuthScheme {
		t.Fatalf("saved record scheme = %q, want %q", record.Scheme, githubcopilot.AuthScheme)
	}
	if record.AccessToken != "github-access-token" {
		t.Fatal("saved record did not carry the device flow's GitHub access token")
	}
	if record.CopilotToken != "copilot-session-token" {
		t.Fatal("saved record did not carry the exchanged Copilot session")
	}
	if record.AccountID != "42" || record.Email != "octocat@example.test" {
		t.Fatal("saved record did not carry the device flow's account")
	}
	if len(commits) != 1 {
		t.Fatalf("commit notifications = %d, want exactly one", len(commits))
	}
	if commits[0].OriginClientID != "client-7" || commits[0].Status.ActiveSource != "oauth" {
		t.Fatalf("commit notification = %+v, want the poll's origin and OAuth status", commits[0])
	}
}

// TestAuth_CopilotDevicePollPreparesOutsideTheCredentialLock pins where the
// Copilot login's account and session requests run: before the credential
// write's critical section, so a slow GitHub response cannot block every other
// credential writer. An unrelated write must complete while the account
// request is parked.
func TestAuth_CopilotDevicePollPreparesOutsideTheCredentialLock(t *testing.T) {
	ctrl, transport, now := newCopilotDeviceTestController(t, copilotDeviceInstanceToml)
	transport.polls = []string{`{"access_token":"github-access-token","token_type":"bearer","scope":"read:user"}`}
	entered, release := transport.blockAccountPreparation()
	defer release()
	flowID := startCopilotDeviceFlow(t, ctrl, "work")
	*now = now.Add(5 * time.Second)

	polled := make(chan appwire.AuthDevicePollResponse, 1)
	pollErr := make(chan error, 1)
	go func() {
		resp, err := ctrl.DevicePoll(context.Background(), appwire.AuthDevicePollParams{Provider: "work", FlowID: flowID})
		if err != nil {
			pollErr <- err
			return
		}
		polled <- resp
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the Copilot account request never started")
	}

	// The login is parked in its account request. An unrelated credential
	// write must not wait behind that network I/O.
	writeDone := make(chan error, 1)
	go func() {
		_, err := ctrl.credentialWrite("other", func() error { return nil })
		writeDone <- err
	}()
	blocked := false
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("unrelated credential write = %v, want it to complete while Copilot preparation is in flight", err)
		}
	case <-time.After(5 * time.Second):
		blocked = true
	}

	// Release the parked preparation, then let both it and any write that
	// waited behind it finish before the fixture is torn down.
	release()
	if blocked {
		select {
		case <-writeDone:
		case <-time.After(10 * time.Second):
			t.Fatal("the credential write never finished after preparation was released")
		}
	}
	var resp appwire.AuthDevicePollResponse
	select {
	case err := <-pollErr:
		t.Fatalf("DevicePoll: %v", err)
	case resp = <-polled:
	case <-time.After(10 * time.Second):
		t.Fatal("DevicePoll never finished after the account request was released")
	}
	if blocked {
		t.Fatal("an unrelated credential write was blocked by Copilot login preparation")
	}
	if resp.State != "authorized" {
		t.Fatalf("DevicePoll = %+v, want authorized after preparation released", resp)
	}
}

// TestAuth_CopilotDevicePollConcurrentCompletion pins single-flight completion:
// two callers that both pass NextPollAt share one provider poll and one visible
// commit. Only one caller runs the authorized account/session/save work; the
// other is answered locally as pending while that work is in flight. A failed
// attempt releases the claim, so the flow is not wedged as permanently busy.
func TestAuth_CopilotDevicePollConcurrentCompletion(t *testing.T) {
	t.Run("one provider completion and one commit", func(t *testing.T) {
		ctrl, transport, now := newCopilotDeviceTestController(t, copilotDeviceInstanceToml)
		transport.polls = []string{`{"access_token":"github-access-token","token_type":"bearer","scope":"read:user"}`}
		entered, release := transport.blockAccountPreparation()
		defer release()
		var mu sync.Mutex
		var commits []authCommitted
		ctrl.OnCommitted(func(change authCommitted) {
			mu.Lock()
			commits = append(commits, change)
			mu.Unlock()
		})
		flowID := startCopilotDeviceFlow(t, ctrl, "work")
		*now = now.Add(5 * time.Second)

		type pollResult struct {
			resp appwire.AuthDevicePollResponse
			err  error
		}
		poll := func() <-chan pollResult {
			result := make(chan pollResult, 1)
			go func() {
				resp, err := ctrl.DevicePoll(context.Background(), appwire.AuthDevicePollParams{Provider: "work", FlowID: flowID})
				result <- pollResult{resp: resp, err: err}
			}()
			return result
		}
		first := poll()
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the Copilot account request never started")
		}

		second := poll()
		secondAnswered := false
		select {
		case got := <-second:
			secondAnswered = true
			if got.err != nil {
				t.Fatalf("concurrent DevicePoll: %v", got.err)
			}
			if got.resp.State != "pending" {
				t.Fatalf("concurrent DevicePoll = %+v, want a local pending answer", got.resp)
			}
		case <-time.After(2 * time.Second):
		}

		release()
		got := <-first
		if got.err != nil {
			t.Fatalf("winning DevicePoll: %v", got.err)
		}
		if got.resp.State != "authorized" || got.resp.Status == nil {
			t.Fatalf("winning DevicePoll = %+v, want authorized with a status", got.resp)
		}
		if !secondAnswered {
			t.Fatal("a concurrent poll waited for the first completion: it must answer locally without a second provider poll")
		}
		if calls := transport.callCount("/login/oauth/access_token"); calls != 1 {
			t.Fatalf("provider polls = %d, want one shared completion", calls)
		}
		if calls := transport.callCount("/user"); calls != 1 {
			t.Fatalf("account preparations = %d, want exactly one", calls)
		}
		if calls := transport.callCount("/copilot_internal/v2/token"); calls != 1 {
			t.Fatalf("session exchanges = %d, want exactly one", calls)
		}
		mu.Lock()
		gotCommits := len(commits)
		mu.Unlock()
		if gotCommits != 1 {
			t.Fatalf("commit notifications = %d, want exactly one", gotCommits)
		}
		record, err := githubcopilot.LoadAuth(ctrl.stateDir, "work")
		if err != nil {
			t.Fatalf("LoadAuth(work): %v", err)
		}
		if record.AccessToken != "github-access-token" || record.CopilotToken != "copilot-session-token" {
			t.Fatal("saved record did not carry the single completion's tokens")
		}
	})

	t.Run("an error releases the poll claim", func(t *testing.T) {
		ctrl, transport, now := newCopilotDeviceTestController(t, copilotDeviceInstanceToml)
		transport.polls = []string{`{}`, `{"error":"authorization_pending"}`}
		flowID := startCopilotDeviceFlow(t, ctrl, "work")
		*now = now.Add(5 * time.Second)
		if _, err := ctrl.DevicePoll(context.Background(), appwire.AuthDevicePollParams{Provider: "work", FlowID: flowID}); err == nil {
			t.Fatal("first poll error = nil, want the malformed token response to fail")
		}
		resp, err := ctrl.DevicePoll(context.Background(), appwire.AuthDevicePollParams{Provider: "work", FlowID: flowID})
		if err != nil {
			t.Fatalf("retry after a failed completion: %v", err)
		}
		if resp.State != "pending" {
			t.Fatalf("retry after a failed completion = %+v, want pending", resp)
		}
		if calls := transport.callCount("/login/oauth/access_token"); calls != 2 {
			t.Fatalf("provider polls = %d, want 2: a failed attempt must release the flow", calls)
		}
	})
}

// TestAuthTestCredentialsBindsTheProbeRegistrysCopilotScope is the Copilot
// half of the probe binding: the check must authenticate with the probe
// client's own registry root, not a process-global Copilot record.
func TestAuthTestCredentialsBindsTheProbeRegistrysCopilotScope(t *testing.T) {
	clearProviderKeysFromEnvironment(t)
	stateDir := t.TempDir()
	writeCopilotOAuthRecord(t, stateDir, "copilot-work", "")
	instances := map[string]registry.Provider{"copilot-work": {Base: "github-copilot"}}
	probeReg, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(stateDir),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(instances),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	client := &credentialProbeFakeClient{reg: probeReg}
	c := newCredentialProbeControllerAt(t, client, stateDir, instances, nil)
	resp, err := c.TestCredentials(context.Background(), appwire.AuthTestParams{Provider: "copilot-work"})
	if err != nil {
		t.Fatalf("TestCredentials: %v", err)
	}
	// The fake serves a live but empty listing, which the Copilot setup gate
	// reports as no usable models; the binding under test is what the probe
	// carried, not this classification.
	if resp.Status == "" {
		t.Fatal("TestCredentials returned no status")
	}
	if got := client.callCount(); got != 1 {
		t.Fatalf("probe calls=%d, want 1", got)
	}
	auth := llm.AuthenticatorOverrideFor(client.requestContext(), registry.AuthOAuthGitHubCopilot)
	copilot, ok := auth.(*tokenauth.Copilot)
	if !ok {
		t.Fatalf("probe context carried %T, want a scoped *tokenauth.Copilot", auth)
	}
	if copilot.StateDir != stateDir {
		t.Fatalf("scoped Copilot state dir = %q, want the probe registry's %q", copilot.StateDir, stateDir)
	}
}

func TestHubRPCAuthStatusUsesUserScopedOpenAIAuth(t *testing.T) {
	stateRoot := oaitest.IsolateOpenAIAuth(t)
	if err := authopenai.SaveAuth(stateRoot, "openai-codex", authopenai.AuthRecord{
		Version:      1,
		Provider:     "openai",
		Source:       authopenai.AuthSourceOAuth,
		ObtainedAt:   time.Now().Add(-time.Hour),
		TokenType:    "Bearer",
		Scope:        "openid profile email",
		AccessToken:  "stored-access-token",
		RefreshToken: "stored-refresh-token",
		Expiry:       time.Now().Add(time.Hour),
		Email:        "j@example.com",
	}); err != nil {
		t.Fatal(err)
	}

	hub := newHubRPCTestServer(t, stateRootAuthConfig(t, stateRoot, nil))
	defer hub.Close()
	client := dialHubRPC(t, hub)
	defer client.Close()
	init, err := client.Initialize(context.Background(), appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion})
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if !init.Features.Auth {
		t.Fatalf("Initialize features=%+v, want auth advertised", init.Features)
	}

	status, err := appwiretest.AuthStatus(context.Background(), client, appwire.AuthStatusParams{Provider: "openai-codex"})
	if err != nil {
		t.Fatalf("AuthStatus: %v", err)
	}
	if !status.SignedIn || status.ActiveSource != authopenai.AuthSourceOAuth || status.Email != "j@example.com" {
		t.Fatalf("status=%+v, want signed-in oauth j@example.com", status)
	}
	if !status.HasStoredOAuth {
		t.Fatalf("status=%+v, want stored OAuth marker", status)
	}
}

// stateRootAuthConfig is a hub config whose registry and auth controller
// both keep OAuth records under stateRoot, and whose registry reads env. A
// test that seeds auth/<instance>.json itself passes the root it seeded; the
// default fixture would mint a fresh one. The default fixture registry is
// also hermetic - it reads no environment at all - so a test about
// env-vs-OAuth precedence passes the variables it is about.
func stateRootAuthConfig(t *testing.T, stateRoot string, env map[string]string) hubcore.WebConfig {
	t.Helper()
	store := newTestCredentialsStore(t)
	return hubcore.WebConfig{
		Past:         hubcore.NewPastIndex(""),
		HubStateRoot: stateRoot,
		Registry:     newTestRegistry(t, stateRoot, "", store, env),
		CredsStore:   store,
	}
}

func TestHubRPCAuthStatusPrefersStoredOAuthOverEnv(t *testing.T) {
	stateRoot := oaitest.IsolateOpenAIAuth(t)
	if err := authopenai.SaveAuth(stateRoot, "openai-codex", authopenai.AuthRecord{
		Version:      1,
		Provider:     "openai",
		Source:       authopenai.AuthSourceOAuth,
		ObtainedAt:   time.Now().Add(-time.Hour),
		TokenType:    "Bearer",
		Scope:        "openid profile email",
		AccessToken:  "stored-access-token",
		RefreshToken: "stored-refresh-token",
		Expiry:       time.Now().Add(time.Hour),
		Email:        "stored@example.com",
	}); err != nil {
		t.Fatal(err)
	}

	hub := newHubRPCTestServer(t, stateRootAuthConfig(t, stateRoot, map[string]string{"OPENAI_API_KEY": "env-token"}))
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	status, err := appwiretest.AuthStatus(context.Background(), client, appwire.AuthStatusParams{Provider: "openai-codex"})
	if err != nil {
		t.Fatalf("AuthStatus: %v", err)
	}
	if !status.SignedIn || status.ActiveSource != authopenai.AuthSourceOAuth || !status.HasStoredOAuth || status.StoredEmail != "stored@example.com" || status.Email != "stored@example.com" {
		t.Fatalf("status=%+v, want stored OAuth to win over env-token", status)
	}

	// Positive control: the plain API-key provider is the one that does read
	// the environment, so an env layer that never reaches the registry fails
	// here instead of making the Codex assertion above vacuously true.
	envStatus, err := appwiretest.AuthStatus(context.Background(), client, appwire.AuthStatusParams{Provider: "openai"})
	if err != nil {
		t.Fatalf("AuthStatus(openai): %v", err)
	}
	if !envStatus.SignedIn || envStatus.ActiveSource != "env:OPENAI_API_KEY" || envStatus.EnvVar != "OPENAI_API_KEY" {
		t.Fatalf("status(openai)=%+v, want OPENAI_API_KEY to resolve from the environment", envStatus)
	}
}

// TestHubRPCAuthStatusIgnoresAPIKeyForTheCodexInstance is spec §5.1: the
// Codex transport authenticates with its OAuth record and nothing else, so an
// OPENAI_API_KEY in the environment leaves it signed out rather than claiming
// a sign-in the child could never use.
func TestHubRPCAuthStatusIgnoresAPIKeyForTheCodexInstance(t *testing.T) {
	stateRoot := oaitest.IsolateOpenAIAuth(t)

	hub := newHubRPCTestServer(t, stateRootAuthConfig(t, stateRoot, map[string]string{"OPENAI_API_KEY": "env-token"}))
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	status, err := appwiretest.AuthStatus(context.Background(), client, appwire.AuthStatusParams{Provider: "openai-codex"})
	if err != nil {
		t.Fatalf("AuthStatus: %v", err)
	}
	if status.SignedIn || status.ActiveSource != "none" || status.HasStoredOAuth || status.EnvVar != "" {
		t.Fatalf("status=%+v, want signed out with source none: an API key is not a Codex credential", status)
	}

	// Positive control: the plain API-key provider is the one that does read
	// the environment, so an env layer that never reaches the registry fails
	// here instead of making the Codex assertion above vacuously true.
	envStatus, err := appwiretest.AuthStatus(context.Background(), client, appwire.AuthStatusParams{Provider: "openai"})
	if err != nil {
		t.Fatalf("AuthStatus(openai): %v", err)
	}
	if !envStatus.SignedIn || envStatus.ActiveSource != "env:OPENAI_API_KEY" || envStatus.EnvVar != "OPENAI_API_KEY" {
		t.Fatalf("status(openai)=%+v, want OPENAI_API_KEY to resolve from the environment", envStatus)
	}
}

func TestHubRPCAuthStatusReportsOAuthRefreshAndLoginStates(t *testing.T) {
	now := time.Date(2026, 5, 14, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name         string
		expiry       time.Time
		refreshToken string
		wantSignedIn bool
		wantRefresh  bool
		wantLogin    bool
		// refused notes the issuer's permanent refusal of the stored refresh
		// token, as a daemon's failed refresh does (#2479).
		refused bool
	}{
		{
			name:         "refreshable",
			expiry:       now.Add(2 * time.Minute),
			refreshToken: "stored-refresh-token",
			wantSignedIn: true,
			wantRefresh:  true,
		},
		{
			// Expired, but the stored record still carries its refresh token:
			// routine and expected, ResolveRuntimeCredentials refreshes it on
			// the next use, so this reports the same refreshable state as the
			// not-yet-expired case above rather than needsLogin (issue #2468).
			name:         "expired with refresh token still on file",
			expiry:       now.Add(-time.Minute),
			refreshToken: "stored-refresh-token",
			wantSignedIn: true,
			wantRefresh:  true,
		},
		{
			// A whitespace-only refresh token passes
			// authopenai.AuthRecord.Validate (which refuses only the exact
			// empty string), so - unlike a record with no refresh token at
			// all - this one does reach Status: it just has nothing
			// ResolveRuntimeCredentials can use, so an expired access token
			// genuinely needs a fresh login (issue #2483).
			name:         "expired with unusable (blank) refresh token",
			expiry:       now.Add(-time.Minute),
			refreshToken: "   ",
			wantLogin:    true,
		},
		{
			// The access token is still good, but the issuer refused the
			// refresh token for good the last time a daemon tried it: the
			// session fails at its next refresh, so signing in again is
			// needed now (#2479).
			name:         "refresh token refused by the issuer",
			expiry:       now.Add(time.Hour),
			refreshToken: "stored-refresh-token",
			refused:      true,
			wantLogin:    true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := newHubAuthController(map[string]string{"OPENAI_API_KEY": ""})
			ctrl.stateDir = t.TempDir()
			attachTestRegistry(t, ctrl)
			ctrl.now = func() time.Time { return now }
			record := authopenai.AuthRecord{
				Version:      1,
				Provider:     "openai",
				Source:       authopenai.AuthSourceOAuth,
				ObtainedAt:   now.Add(-time.Hour),
				TokenType:    "Bearer",
				Scope:        "openid profile email",
				AccessToken:  "stored-access-token",
				RefreshToken: tc.refreshToken,
				Expiry:       tc.expiry,
				Email:        "stored@example.com",
			}
			if err := authopenai.SaveAuth(ctrl.stateDir, "openai-codex", record); err != nil {
				t.Fatal(err)
			}
			if tc.refused {
				if err := authopenai.RecordRefreshRejection(ctrl.stateDir, "openai-codex", record, now); err != nil {
					t.Fatal(err)
				}
			}

			status, err := ctrl.Status(appwire.AuthStatusParams{Provider: "openai-codex"})
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			if status.SignedIn != tc.wantSignedIn || status.NeedsRefresh != tc.wantRefresh || status.NeedsLogin != tc.wantLogin {
				t.Fatalf("status=%+v, want signedIn=%t needsRefresh=%t needsLogin=%t", status, tc.wantSignedIn, tc.wantRefresh, tc.wantLogin)
			}
		})
	}
}

// TestOpenAIStateDirFromEnvUsesLaunchEnvStateHome pins the one thing the hub
// auth controller still resolves for itself: XDG_STATE_HOME out of the launch
// env it is handed, which is not the process env userdirs.DefaultStateRoot reads.
func TestOpenAIStateDirFromEnvUsesLaunchEnvStateHome(t *testing.T) {
	t.Setenv(envvars.XDGStateHome.Name, t.TempDir())
	launchStateHome := t.TempDir()

	got, err := openAIStateDirFromEnv(map[string]string{envvars.XDGStateHome.Name: launchStateHome})
	if want := filepath.Join(launchStateHome, "evener"); err != nil || got != want {
		t.Fatalf("stateDir=%q, %v, want %q", got, err, want)
	}
}

// TestOpenAIStateDirFromEnvMapUsesLaunchEnvHome pins the other half of the
// launch override: when the launch env redirects the home directory and
// XDG_STATE_HOME is unset, the home arm must read that supplied home, not the
// process environment. Delegating the whole arm to the process-based
// userdirs.DefaultStateRoot() silently ignored the launch env, so a hub handed a
// redirecting environment read and wrote OAuth state in the ambient home. A
// launch env with no home falls back to the account database's home, as the
// session started under it does, and a relative home names none.
func TestOpenAIStateDirFromEnvMapUsesLaunchEnvHome(t *testing.T) {
	launchHome := t.TempDir()
	got, err := openAIStateDirFromEnvMap(map[string]string{envvars.Home.Name: launchHome})
	if want := filepath.Join(launchHome, ".local", "state", "evener"); err != nil || got != want {
		t.Fatalf("stateDir=%q, %v, want launch home %q", got, err, want)
	}
	if _, err := openAIStateDirFromEnvMap(map[string]string{envvars.Home.Name: "home"}); !errors.Is(err, userdirs.ErrNoStateHome) {
		t.Fatalf("relative launch home: error = %v, want ErrNoStateHome", err)
	}
	account, err := user.Current()
	if err != nil || !filepath.IsAbs(account.HomeDir) {
		t.Skipf("no absolute account home for the current user: %v", err)
	}
	got, err = openAIStateDirFromEnvMap(map[string]string{})
	if want := filepath.Join(account.HomeDir, ".local", "state", "evener"); err != nil || got != want {
		t.Fatalf("stateDir=%q, %v, want the account home's %q", got, err, want)
	}
}

// TestOpenAIStateDirFromEnvMatchesDefaultStateRoot pins the anti-drift contract
// #1012 asked for: when the supplied env is the process env, the hub resolves
// exactly what userdirs.DefaultStateRoot resolves. The two used to disagree on
// Windows, where the hub read USERPROFILE/HOMEDRIVE+HOMEPATH out of the
// supplied env instead of letting os.UserHomeDir find the home directory.
func TestOpenAIStateDirFromEnvMatchesDefaultStateRoot(t *testing.T) {
	t.Setenv(envvars.XDGStateHome.Name, t.TempDir())
	t.Setenv(envvars.Home.Name, t.TempDir())

	got, err := openAIStateDirFromEnv(envToMap(os.Environ()))
	if want := mustStateRoot(t); err != nil || got != want {
		t.Fatalf("stateDir=%q, %v, want userdirs.DefaultStateRoot() %q", got, err, want)
	}
}

// TestOpenAIStateDirFromEnvReportsNoStateHomeWhenNoHome pins the last-resort
// arm: a supplied environment with no XDG_STATE_HOME and only a relative home
// resolves to an error, not back into the process environment's home.
func TestOpenAIStateDirFromEnvReportsNoStateHomeWhenNoHome(t *testing.T) {
	t.Setenv(envvars.XDGStateHome.Name, t.TempDir())
	t.Setenv(envvars.Home.Name, t.TempDir())
	t.Setenv(envvars.UserProfile.Name, t.TempDir())

	got, err := openAIStateDirFromEnv(map[string]string{envvars.Home.Name: "home"})
	if !errors.Is(err, userdirs.ErrNoStateHome) || got != "" {
		t.Fatalf("stateDir=%q, %v; the supplied env must win and report ErrNoStateHome", got, err)
	}
}

func TestHubRPCAuthLogoutRemovesUserScopedOpenAIAuth(t *testing.T) {
	stateRoot := oaitest.IsolateOpenAIAuth(t)
	if err := authopenai.SaveAuth(stateRoot, "openai-codex", authopenai.AuthRecord{
		Version:      1,
		Provider:     "openai",
		Source:       authopenai.AuthSourceOAuth,
		ObtainedAt:   time.Now().Add(-time.Hour),
		TokenType:    "Bearer",
		Scope:        "openid profile email",
		AccessToken:  "stored-access-token",
		RefreshToken: "stored-refresh-token",
		Expiry:       time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	hub := newHubRPCTestServer(t, stateRootAuthConfig(t, stateRoot, nil))
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	resp, err := appwiretest.AuthLogout(context.Background(), client, appwire.AuthLogoutParams{Provider: "openai-codex"})
	if err != nil {
		t.Fatalf("AuthLogout: %v", err)
	}
	if !resp.Removed || resp.Status.ActiveSource != "none" {
		t.Fatalf("logout=%+v, want removed and source none", resp)
	}
	if _, err := authopenai.LoadAuth(stateRoot, "openai-codex"); !errors.Is(err, authopenai.ErrAuthNotFound) {
		t.Fatalf("LoadAuth(%s) err=%v, want ErrAuthNotFound after logout", stateRoot, err)
	}
}

func TestHubAuthControllerManualPastebackSavesOpenAIAuth(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	ctrl := newHubAuthController()
	ctrl.stateDir = t.TempDir()
	attachTestRegistry(t, ctrl)
	ctrl.cfg = authopenai.Config{IssuerBaseURL: "https://auth.example.test"}
	ctrl.client = &http.Client{}
	var exchangeReq authopenai.TokenExchangeRequest
	ctrl.exchangeCode = func(_ context.Context, _ *http.Client, _ authopenai.Config, req authopenai.TokenExchangeRequest) (authopenai.TokenSet, error) {
		exchangeReq = req
		return authopenai.TokenSet{
			AccessToken:  "access-token",
			RefreshToken: "refresh-token",
			IDToken:      hubAuthTestJWT(t, map[string]any{"email": "oauth@example.com"}),
			TokenType:    "Bearer",
			Scope:        "openid profile email",
			Expiry:       time.Now().Add(time.Hour),
		}, nil
	}

	start, err := ctrl.LoginStart(appwire.AuthLoginStartParams{Provider: "openai-codex"})
	if err != nil {
		t.Fatalf("LoginStart: %v", err)
	}
	authorizeURL, err := url.Parse(start.URL)
	if err != nil {
		t.Fatalf("parse authorize URL: %v", err)
	}
	state := authorizeURL.Query().Get("state")
	if state == "" || start.FlowID != state {
		t.Fatalf("flow=%q state=%q, want matching non-empty values", start.FlowID, state)
	}

	resp, err := ctrl.LoginComplete(context.Background(), appwire.AuthLoginCompleteParams{
		Provider:    "openai-codex",
		FlowID:      start.FlowID,
		RedirectURL: "http://localhost:1455/auth/callback?code=auth-code&state=" + url.QueryEscape(state),
	})
	if err != nil {
		t.Fatalf("LoginComplete: %v", err)
	}
	if exchangeReq.Code != "auth-code" || exchangeReq.RedirectURI == "" || exchangeReq.CodeVerifier == "" {
		t.Fatalf("exchange request=%+v, want code, redirect URI, and verifier", exchangeReq)
	}
	if !resp.Status.SignedIn || resp.Status.ActiveSource != authopenai.AuthSourceOAuth || resp.Status.Email != "oauth@example.com" {
		t.Fatalf("status=%+v, want oauth status with email", resp.Status)
	}
	record, err := authopenai.LoadAuth(ctrl.stateDir, "openai-codex")
	if err != nil {
		t.Fatalf("LoadAuth: %v", err)
	}
	if record.AccessToken != "access-token" || record.Email != "oauth@example.com" {
		t.Fatalf("record=%+v, want saved token and email", record)
	}
}

// TestAuth_LoginComplete_WritesUnderTheConfiguredStateRoot pins the state
// root the controller is handed as the root its OAuth records land in. A
// fixture with a private root must not read or write the shared auth/*.json
// under the ambient XDG_STATE_HOME, or parallel fixtures overwrite each other.
func TestAuth_LoginComplete_WritesUnderTheConfiguredStateRoot(t *testing.T) {
	envStateDir := oaitest.IsolateOpenAIAuth(t)
	configuredRoot := t.TempDir()
	store, err := credentials.LoadStore(filepath.Join(configuredRoot, "credentials.toml"))
	if err != nil {
		t.Fatalf("LoadStore: %v", err)
	}
	c := newHubAuthControllerWithStore(configuredRoot, store)
	attachTestRegistry(t, c)
	c.cfg = authopenai.Config{IssuerBaseURL: "https://auth.example.test"}
	c.client = &http.Client{}
	c.exchangeCode = func(context.Context, *http.Client, authopenai.Config, authopenai.TokenExchangeRequest) (authopenai.TokenSet, error) {
		return authopenai.TokenSet{
			AccessToken:  "access-token",
			RefreshToken: "refresh-token",
			IDToken:      hubAuthTestJWT(t, map[string]any{"email": "oauth@example.com"}),
			TokenType:    "Bearer",
			Scope:        "openid profile email",
			Expiry:       time.Now().Add(time.Hour),
		}, nil
	}

	start, err := c.LoginStart(appwire.AuthLoginStartParams{Provider: "openai-codex"})
	if err != nil {
		t.Fatalf("LoginStart: %v", err)
	}
	authorizeURL, err := url.Parse(start.URL)
	if err != nil {
		t.Fatalf("parse authorize URL: %v", err)
	}
	state := authorizeURL.Query().Get("state")
	if _, err := c.LoginComplete(context.Background(), appwire.AuthLoginCompleteParams{
		Provider:    "openai-codex",
		FlowID:      start.FlowID,
		RedirectURL: "http://localhost:1455/auth/callback?code=auth-code&state=" + url.QueryEscape(state),
	}); err != nil {
		t.Fatalf("LoginComplete: %v", err)
	}

	record, err := authopenai.LoadAuth(configuredRoot, "openai-codex")
	if err != nil {
		t.Fatalf("LoadAuth(%s): %v; the record must land under the configured hub state root", configuredRoot, err)
	}
	if record.AccessToken != "access-token" {
		t.Fatalf("record=%+v, want the saved access token", record)
	}
	if _, err := authopenai.LoadAuth(envStateDir, "openai-codex"); !errors.Is(err, authopenai.ErrAuthNotFound) {
		t.Fatalf("LoadAuth(%s) err=%v, want ErrAuthNotFound: nothing may land under the env state root", envStateDir, err)
	}
}

// TestHubRPCAuthStoresOAuthWhereTheRegistryReads pins how the hub wires the
// auth controller: its OAuth records live in the registry's state root, the
// directory registry credential resolution reads auth/<instance>.json from,
// not under HubStateRoot. The hub loads its registry at
// cmdutil.DefaultStateRoot() whatever hub_state_root says, so a record kept
// under HubStateRoot would be a login the registry, the credential probe and
// every spawned child never see.
func TestHubRPCAuthStoresOAuthWhereTheRegistryReads(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	registryRoot := t.TempDir()
	hubStateRoot := t.TempDir()
	store, err := credentials.LoadStore(filepath.Join(t.TempDir(), "credentials.toml"))
	if err != nil {
		t.Fatalf("LoadStore: %v", err)
	}
	if err := authopenai.SaveAuth(registryRoot, "openai-codex", authopenai.AuthRecord{
		Version:      1,
		Provider:     "openai",
		Source:       authopenai.AuthSourceOAuth,
		ObtainedAt:   time.Now().Add(-time.Hour),
		TokenType:    "Bearer",
		Scope:        "openid profile email",
		AccessToken:  "stored-access-token",
		RefreshToken: "stored-refresh-token",
		Expiry:       time.Now().Add(time.Hour),
		Email:        "stored@example.com",
	}); err != nil {
		t.Fatal(err)
	}

	hub := newHubRPCTestServer(t, hubcore.WebConfig{
		Past:         hubcore.NewPastIndex(""),
		HubStateRoot: hubStateRoot,
		Registry:     newTestRegistry(t, registryRoot, "", store, nil),
		CredsStore:   store,
	})
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	status, err := appwiretest.AuthStatus(context.Background(), client, appwire.AuthStatusParams{Provider: "openai-codex"})
	if err != nil {
		t.Fatalf("AuthStatus: %v", err)
	}
	if !status.SignedIn || status.ActiveSource != authopenai.AuthSourceOAuth {
		t.Fatalf("status=%+v, want the record under the registry state root %s to sign the instance in", status, registryRoot)
	}
	logout, err := appwiretest.AuthLogout(context.Background(), client, appwire.AuthLogoutParams{Provider: "openai-codex"})
	if err != nil {
		t.Fatalf("AuthLogout: %v", err)
	}
	if !logout.Removed {
		t.Fatalf("logout=%+v, want the record under the registry state root removed", logout)
	}
	if _, err := authopenai.LoadAuth(registryRoot, "openai-codex"); !errors.Is(err, authopenai.ErrAuthNotFound) {
		t.Fatalf("LoadAuth(%s) err=%v, want ErrAuthNotFound after logout", registryRoot, err)
	}
}

func hubAuthTestJWT(t *testing.T, payload map[string]any) string {
	t.Helper()
	headerBytes, err := json.Marshal(map[string]any{"alg": "none", "typ": "JWT"})
	if err != nil {
		t.Fatal(err)
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(headerBytes) + "." +
		base64.RawURLEncoding.EncodeToString(payloadBytes) + "."
}

func TestAuth_List_IncludesAllProviders(t *testing.T) {
	stateDir := t.TempDir()
	credsPath := filepath.Join(stateDir, "credentials.toml")
	store, _ := credentials.LoadStore(credsPath)
	c := newHubAuthControllerWithStore(stateDir, store)
	attachTestRegistry(t, c)
	got, err := c.List(appwire.EmptyParams{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	names := map[string]bool{}
	for _, p := range got.Providers {
		names[p.Provider] = true
	}
	for _, want := range []string{"openai", "anthropic", "ollama"} {
		if !names[want] {
			t.Errorf("List missing %q; got %v", want, names)
		}
	}
}

func TestAuth_ApiKeySet_WritesAndReports(t *testing.T) {
	stateDir := t.TempDir()
	credsPath := filepath.Join(stateDir, "credentials.toml")
	store, _ := credentials.LoadStore(credsPath)
	c := newHubAuthControllerWithStore(stateDir, store)
	attachTestRegistry(t, c)
	got, err := c.ApiKeySet(appwire.AuthApiKeySetParams{Provider: "anthropic", Value: "sk-ant-XXX"})
	if err != nil {
		t.Fatalf("ApiKeySet: %v", err)
	}
	if got.ActiveSource != "store" {
		t.Errorf("ActiveSource = %q, want store", got.ActiveSource)
	}
	// Reload from disk; value should persist.
	store2, _ := credentials.LoadStore(credsPath)
	v, ok := store2.Get("anthropic")
	if v != "sk-ant-XXX" || !ok {
		t.Errorf("after ApiKeySet: v=%q ok=%v", v, ok)
	}
}

func TestAuth_Status_AnthropicViaStore(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	stateDir := t.TempDir()
	store, _ := credentials.LoadStore(filepath.Join(stateDir, "credentials.toml"))
	_ = store.Set("anthropic", "key")
	c := newHubAuthControllerWithStore(stateDir, store)
	attachTestRegistry(t, c)
	got, err := c.Status(appwire.AuthStatusParams{Provider: "anthropic"})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !got.SignedIn || got.ActiveSource != "store" {
		t.Errorf("Status anthropic = %+v", got)
	}
	if len(got.AuthModes) == 0 {
		t.Errorf("AuthModes empty: %+v", got)
	}
}

// TestAuth_Codex_StoredKeyIsNotACredential is kata z1gm on the Codex
// transport: the registry resolves an oauth-openai-codex instance from its
// OAuth record and nothing else (spec §5.1, §10), so a credentials.toml entry
// under that name is not a credential. The pane must say so, because the spawn
// gate reading the same registry refuses the launch.
func TestAuth_Codex_StoredKeyIsNotACredential(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	store, _ := credentials.LoadStore(filepath.Join(dir, "credentials.toml"))
	c := newHubAuthControllerWithStore(dir, store)
	c.stateDir = t.TempDir()
	attachTestRegistry(t, c) // empty: no OAuth record
	if err := store.Set("openai-codex", "sk-test-123"); err != nil {
		t.Fatalf("store.Set: %v", err)
	}
	if err := c.reg.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	got, err := c.Status(appwire.AuthStatusParams{Provider: "openai-codex"})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if got.SignedIn || got.ActiveSource != "none" {
		t.Fatalf("status=%+v, want signed out with source none: a stored key is not a Codex credential", got)
	}
	if !got.HasStoredFile {
		t.Errorf("status=%+v, want HasStoredFile as a diagnostic", got)
	}
	if got.HasStoredOAuth {
		t.Fatalf("status=%+v, want no stored OAuth", got)
	}
	// And the gate in front of the launch agrees.
	if err := validateProviderCredentials("openai-codex", "", c.reg); err == nil {
		t.Fatal("the spawn gate accepted a Codex instance whose only key is in the store")
	}
}

func TestAuth_OpenAI_Status_OAuthShadowsStoredFileKey(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	store, _ := credentials.LoadStore(filepath.Join(dir, "credentials.toml"))
	c := newHubAuthControllerWithStore(dir, store)
	c.stateDir = t.TempDir()
	attachTestRegistry(t, c)
	if err := store.Set("openai-codex", "sk-test-123"); err != nil {
		t.Fatalf("store.Set: %v", err)
	}
	if err := authopenai.SaveAuth(c.stateDir, "openai-codex", authopenai.AuthRecord{
		Version: 1, Provider: "openai", Source: authopenai.AuthSourceOAuth,
		ObtainedAt: time.Now().Add(-time.Hour), TokenType: "Bearer",
		AccessToken: "acc", RefreshToken: "ref",
		Expiry: time.Now().Add(time.Hour), Email: "o@example.com",
	}); err != nil {
		t.Fatalf("SaveAuth: %v", err)
	}
	got, err := c.Status(appwire.AuthStatusParams{Provider: "openai-codex"})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if got.ActiveSource != authopenai.AuthSourceOAuth || !got.HasStoredFile || !got.HasStoredOAuth {
		t.Fatalf("status=%+v, want oauth active with file shadowed", got)
	}
}

func TestAuth_Codex_Status_CorruptOAuthIsNoCredential(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	store, _ := credentials.LoadStore(filepath.Join(dir, "credentials.toml"))
	c := newHubAuthControllerWithStore(dir, store)
	c.stateDir = t.TempDir()
	attachTestRegistry(t, c)
	if err := store.Set("openai-codex", "sk-test-123"); err != nil {
		t.Fatalf("store.Set: %v", err)
	}
	authPath := authopenai.AuthFilePath(c.stateDir, "openai-codex")
	if err := os.MkdirAll(filepath.Dir(authPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authPath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := c.Status(appwire.AuthStatusParams{Provider: "openai-codex"})
	if err != nil {
		t.Fatalf("Status returned error on corrupt record: %v", err)
	}
	if got.SignedIn || got.ActiveSource != "none" {
		t.Fatalf("status=%+v, want signed out with source none (a corrupt record is absent, and the store is not a Codex credential)", got)
	}
	if !got.HasStoredFile {
		t.Errorf("status=%+v, want HasStoredFile as a diagnostic", got)
	}
}

// TestAuth_Codex_Status_UnreadableOAuthRecordIsAnErrorRow pins that a Codex
// instance whose stored OAuth record cannot be read at all (neither absent nor
// corrupt) is reported as a status row carrying Error, rather than dropped from
// the answer. It is one source of AuthStatusResponse.Error, beside a
// credential the provider rejected (app_credential_rejection.go), and together
// they let a client show the redesign spec's "Error" provider status
// (section 12).
func TestAuth_Codex_Status_UnreadableOAuthRecordIsAnErrorRow(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	store, _ := credentials.LoadStore(filepath.Join(dir, "credentials.toml"))
	c := newHubAuthControllerWithStore(dir, store)
	c.stateDir = t.TempDir()
	attachTestRegistry(t, c)
	c.loadAuth = func(string, string) (authopenai.AuthRecord, error) {
		return authopenai.AuthRecord{}, errors.New("the auth record could not be read")
	}

	got, err := c.Status(appwire.AuthStatusParams{Provider: "openai-codex"})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if got.Provider != "openai-codex" {
		t.Fatalf("status=%+v, want the row named for the instance asked about", got)
	}
	if got.Error == "" {
		t.Fatalf("status=%+v, want Error set when the stored credential cannot be read", got)
	}
	if got.SignedIn || got.ActiveSource != "none" {
		t.Fatalf("status=%+v, want signed out with source none", got)
	}
	if got.RefreshRejected {
		t.Errorf("status=%+v, want RefreshRejected false: the record could not be read, so no refresh is known to have been refused", got)
	}

	// The listing marks the row in place rather than dropping it.
	list, err := c.List(appwire.EmptyParams{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if row := authRowOf(t, list, "openai-codex"); row.Error == "" {
		t.Errorf("List row %+v, want Error set", row)
	}
}

// TestAuth_Codex_ApiKeySetIsRefused: storing a key nothing can use and then
// reporting success is how the pane came to claim a sign-in the spawn gate
// refuses. The Codex transport authenticates with its OAuth record alone
// (spec §5.1), so the pane says so instead of writing the key.
func TestAuth_Codex_ApiKeySetIsRefused(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	credsPath := filepath.Join(dir, "credentials.toml")
	store, _ := credentials.LoadStore(credsPath)
	c := newHubAuthControllerWithStore(dir, store)
	c.stateDir = t.TempDir()
	attachTestRegistry(t, c) // no OAuth record

	_, err := c.ApiKeySet(appwire.AuthApiKeySetParams{Provider: "openai-codex", Value: "sk-openai-XXX"})
	if err == nil {
		t.Fatal("ApiKeySet(openai-codex) succeeded; a key the Codex transport never reads must be refused")
	}
	if !errors.Is(err, errAPIKeyForOAuthInstance) {
		t.Errorf("the refusal names the way in: %v", err)
	}
	store2, _ := credentials.LoadStore(credsPath)
	if v, _ := store2.Get("openai-codex"); v != "" {
		t.Errorf("the refused key reached credentials.toml: %q", v)
	}
}

func TestAuth_OpenAI_Logout_ClearsStoredFileKey(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	store, _ := credentials.LoadStore(filepath.Join(dir, "credentials.toml"))
	c := newHubAuthControllerWithStore(dir, store)
	c.stateDir = t.TempDir()
	attachTestRegistry(t, c) // no OAuth record
	if err := store.Set("openai-codex", "sk-test-123"); err != nil {
		t.Fatalf("store.Set: %v", err)
	}
	resp, err := c.Logout(appwire.AuthLogoutParams{Provider: "openai-codex"})
	if err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if !resp.Removed || resp.Status.ActiveSource != "none" {
		t.Fatalf("resp=%+v, want removed + source none", resp)
	}
	if v, _ := store.Get("openai-codex"); v != "" {
		t.Errorf("file key still present: %q", v)
	}
}

func TestAuth_Codex_Logout_OAuthRemovalLeavesNoCredential(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	store, _ := credentials.LoadStore(filepath.Join(dir, "credentials.toml"))
	c := newHubAuthControllerWithStore(dir, store)
	c.stateDir = t.TempDir()
	attachTestRegistry(t, c)
	if err := store.Set("openai-codex", "sk-test-123"); err != nil {
		t.Fatalf("store.Set: %v", err)
	}
	if err := authopenai.SaveAuth(c.stateDir, "openai-codex", authopenai.AuthRecord{
		Version: 1, Provider: "openai", Source: authopenai.AuthSourceOAuth,
		ObtainedAt: time.Now().Add(-time.Hour), TokenType: "Bearer",
		AccessToken: "acc", RefreshToken: "ref",
		Expiry: time.Now().Add(time.Hour), Email: "o@example.com",
	}); err != nil {
		t.Fatalf("SaveAuth: %v", err)
	}
	resp, err := c.Logout(appwire.AuthLogoutParams{Provider: "openai-codex"})
	if err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if !resp.Removed || resp.Status.ActiveSource != "none" {
		t.Fatalf("resp=%+v, want the OAuth record removed and no credential left (the store is not a Codex credential)", resp)
	}
	if resp.Status.HasStoredOAuth {
		t.Errorf("OAuth record still present after logout")
	}
}

func TestAuth_Codex_Logout_CorruptOAuthDeletedLeavesNoCredential(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	store, _ := credentials.LoadStore(filepath.Join(dir, "credentials.toml"))
	c := newHubAuthControllerWithStore(dir, store)
	c.stateDir = t.TempDir()
	attachTestRegistry(t, c)
	if err := store.Set("openai-codex", "sk-test-123"); err != nil {
		t.Fatalf("store.Set: %v", err)
	}
	authPath := authopenai.AuthFilePath(c.stateDir, "openai-codex")
	if err := os.MkdirAll(filepath.Dir(authPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authPath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	resp, err := c.Logout(appwire.AuthLogoutParams{Provider: "openai-codex"})
	if err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if !resp.Removed || resp.Status.ActiveSource != "none" {
		t.Fatalf("resp=%+v, want the corrupt record removed and no credential left", resp)
	}
	if _, statErr := os.Stat(authPath); !os.IsNotExist(statErr) {
		t.Errorf("corrupt openai.json still present after logout: %v", statErr)
	}
}

func TestAuth_Codex_Status_ExpiredOAuthStaysTheSource(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	store, _ := credentials.LoadStore(filepath.Join(dir, "credentials.toml"))
	c := newHubAuthControllerWithStore(dir, store)
	c.stateDir = t.TempDir()
	attachTestRegistry(t, c)
	if err := store.Set("openai-codex", "sk-test-123"); err != nil {
		t.Fatalf("store.Set: %v", err)
	}
	// Expired OAuth record (expiry in the past) alongside a stored file key.
	if err := authopenai.SaveAuth(c.stateDir, "openai-codex", authopenai.AuthRecord{
		Version: 1, Provider: "openai", Source: authopenai.AuthSourceOAuth,
		ObtainedAt: time.Now().Add(-2 * time.Hour), TokenType: "Bearer",
		AccessToken: "acc", RefreshToken: "ref",
		Expiry: time.Now().Add(-time.Hour), Email: "o@example.com",
	}); err != nil {
		t.Fatalf("SaveAuth: %v", err)
	}
	got, err := c.Status(appwire.AuthStatusParams{Provider: "openai-codex"})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	// Expired OAuth stays the source the registry resolves (the record
	// exists, so it does not fall back to the shadowed file key). The stored
	// record still carries its refresh token, so this is the routine
	// refreshable state, not a login prompt (issue #2468).
	if got.ActiveSource != authopenai.AuthSourceOAuth || got.NeedsLogin || !got.NeedsRefresh {
		t.Fatalf("status=%+v, want oauth active + refreshable, not needsLogin (expired record must not fall back to file)", got)
	}
	if !got.HasStoredFile {
		t.Errorf("status=%+v, want HasStoredFile true (file shadowed beneath expired oauth)", got)
	}
}

func TestAuth_NewControllerWithNilStore_PersistsWritesToDefaultPath(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	t.Setenv("ANTHROPIC_API_KEY", "")
	c := newHubAuthControllerWithStore("", nil)
	if _, err := c.ApiKeySet(appwire.AuthApiKeySetParams{Provider: "anthropic", Value: "sk-ant-PERSIST"}); err != nil {
		t.Fatalf("ApiKeySet: %v", err)
	}
	// A nil store must fall back to the on-disk default, not a path-less store
	// whose writes silently no-op. Verify the key actually reached disk.
	credsPath := filepath.Join(filepath.Dir(c.stateDir), "credentials.toml")
	reloaded, err := credentials.LoadStore(credsPath)
	if err != nil {
		t.Fatalf("LoadStore(%s): %v", credsPath, err)
	}
	if v, ok := reloaded.Get("anthropic"); v != "sk-ant-PERSIST" || !ok {
		t.Errorf("nil-store fallback did not persist to %s: v=%q ok=%v", credsPath, v, ok)
	}
}

func TestAuth_DeviceStart_ReturnsCodeAndStoresFlow(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	store, _ := credentials.LoadStore(filepath.Join(dir, "credentials.toml"))
	c := newHubAuthControllerWithStore(dir, store)
	attachTestRegistry(t, c)
	c.requestDeviceCode = func(context.Context, *http.Client, authopenai.Config) (authopenai.DeviceCode, error) {
		return authopenai.DeviceCode{UserCode: "USER-1", VerificationURL: "https://auth.openai.com/codex/device", DeviceAuthID: "dev-1", Interval: 5 * time.Second}, nil
	}
	got, err := c.DeviceStart(context.Background(), appwire.AuthDeviceStartParams{Provider: "openai-codex"})
	if err != nil {
		t.Fatalf("DeviceStart: %v", err)
	}
	if got.Fallback || got.UserCode != "USER-1" || got.VerificationURL == "" || got.IntervalSeconds != 5 || got.FlowID == "" {
		t.Fatalf("resp=%+v, want code fields + interval 5 + flowId", got)
	}
}

func TestAuth_DeviceStart_ReportsTheFlowTTL(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	store, _ := credentials.LoadStore(filepath.Join(dir, "credentials.toml"))
	c := newHubAuthControllerWithStore(dir, store)
	attachTestRegistry(t, c)
	c.requestDeviceCode = func(context.Context, *http.Client, authopenai.Config) (authopenai.DeviceCode, error) {
		return authopenai.DeviceCode{UserCode: "USER-1", VerificationURL: "https://auth.openai.com/codex/device", DeviceAuthID: "dev-1", Interval: 5 * time.Second}, nil
	}
	got, err := c.DeviceStart(context.Background(), appwire.AuthDeviceStartParams{Provider: "openai-codex"})
	if err != nil {
		t.Fatalf("DeviceStart: %v", err)
	}
	if want := int(hubAuthFlowTTL / time.Second); got.ExpiresInSeconds != want {
		t.Fatalf("ExpiresInSeconds = %d, want %d (the flow's TTL)", got.ExpiresInSeconds, want)
	}
}

func TestAuth_DeviceStart_FallbackWhenNotEnabled(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	store, _ := credentials.LoadStore(filepath.Join(dir, "credentials.toml"))
	c := newHubAuthControllerWithStore(dir, store)
	attachTestRegistry(t, c)
	c.requestDeviceCode = func(context.Context, *http.Client, authopenai.Config) (authopenai.DeviceCode, error) {
		return authopenai.DeviceCode{}, authopenai.ErrDeviceCodeNotEnabled
	}
	got, err := c.DeviceStart(context.Background(), appwire.AuthDeviceStartParams{Provider: "openai-codex"})
	if err != nil {
		t.Fatalf("DeviceStart: %v", err)
	}
	if !got.Fallback {
		t.Fatalf("resp=%+v, want Fallback=true", got)
	}
}

func TestAuth_DevicePoll_PendingThenAuthorized(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	store, _ := credentials.LoadStore(filepath.Join(dir, "credentials.toml"))
	c := newHubAuthControllerWithStore(dir, store)
	c.stateDir = t.TempDir()
	attachTestRegistry(t, c)
	c.requestDeviceCode = func(context.Context, *http.Client, authopenai.Config) (authopenai.DeviceCode, error) {
		return authopenai.DeviceCode{UserCode: "U", VerificationURL: "https://x", DeviceAuthID: "d", Interval: time.Second}, nil
	}
	pending := true
	c.pollDeviceOnce = func(context.Context, *http.Client, authopenai.Config, authopenai.DeviceCode) (authopenai.DeviceCodeSuccess, bool, error) {
		if pending {
			pending = false
			return authopenai.DeviceCodeSuccess{}, true, nil
		}
		return authopenai.DeviceCodeSuccess{AuthorizationCode: "ac", CodeVerifier: "cv"}, false, nil
	}
	c.exchangeDevice = func(context.Context, *http.Client, authopenai.Config, string, string) (authopenai.TokenSet, error) {
		return authopenai.TokenSet{AccessToken: "at", RefreshToken: "rt", TokenType: "Bearer", Expiry: time.Now().Add(time.Hour)}, nil
	}
	start, err := c.DeviceStart(context.Background(), appwire.AuthDeviceStartParams{Provider: "openai-codex"})
	if err != nil {
		t.Fatalf("DeviceStart: %v", err)
	}
	p1, err := c.DevicePoll(context.Background(), appwire.AuthDevicePollParams{Provider: "openai-codex", FlowID: start.FlowID})
	if err != nil || p1.State != "pending" {
		t.Fatalf("first poll = %+v err=%v, want pending", p1, err)
	}
	p2, err := c.DevicePoll(context.Background(), appwire.AuthDevicePollParams{Provider: "openai-codex", FlowID: start.FlowID})
	if err != nil {
		t.Fatalf("second poll: %v", err)
	}
	if p2.State != "authorized" || p2.Status.ActiveSource != authopenai.AuthSourceOAuth {
		t.Fatalf("second poll = %+v, want authorized + oauth", p2)
	}
}

func TestAuth_DevicePoll_UnknownFlowExpired(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	store, _ := credentials.LoadStore(filepath.Join(dir, "credentials.toml"))
	c := newHubAuthControllerWithStore(dir, store)
	attachTestRegistry(t, c)
	got, err := c.DevicePoll(context.Background(), appwire.AuthDevicePollParams{Provider: "openai-codex", FlowID: "nope"})
	if err != nil || got.State != "expired" {
		t.Fatalf("got=%+v err=%v, want expired", got, err)
	}
}

func TestAuth_DevicePoll_ExistingFlowExpiresAfter15Min(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	store, _ := credentials.LoadStore(filepath.Join(dir, "credentials.toml"))
	c := newHubAuthControllerWithStore(dir, store)
	attachTestRegistry(t, c)
	now := time.Now()
	c.now = func() time.Time { return now }
	c.requestDeviceCode = func(context.Context, *http.Client, authopenai.Config) (authopenai.DeviceCode, error) {
		return authopenai.DeviceCode{UserCode: "U", VerificationURL: "https://x", DeviceAuthID: "d", Interval: time.Second}, nil
	}
	pollCalls := 0
	c.pollDeviceOnce = func(context.Context, *http.Client, authopenai.Config, authopenai.DeviceCode) (authopenai.DeviceCodeSuccess, bool, error) {
		pollCalls++
		return authopenai.DeviceCodeSuccess{}, true, nil
	}
	start, err := c.DeviceStart(context.Background(), appwire.AuthDeviceStartParams{Provider: "openai-codex"})
	if err != nil {
		t.Fatalf("DeviceStart: %v", err)
	}
	now = now.Add(16 * time.Minute) // advance the clock past the 15-minute window
	got, err := c.DevicePoll(context.Background(), appwire.AuthDevicePollParams{Provider: "openai-codex", FlowID: start.FlowID})
	if err != nil || got.State != "expired" {
		t.Fatalf("got=%+v err=%v, want expired", got, err)
	}
	if pollCalls != 0 {
		t.Errorf("pollDeviceOnce called %d times, want 0 (expiry checked before polling)", pollCalls)
	}
	// the expired flow should be dropped — a second poll returns expired (unknown flow)
	got2, _ := c.DevicePoll(context.Background(), appwire.AuthDevicePollParams{Provider: "openai-codex", FlowID: start.FlowID})
	if got2.State != "expired" {
		t.Errorf("after expiry the flow should be dropped; got %+v", got2)
	}
}

// TestAuth_InstanceStatus_EnvVarReportedFromRegistrySource ensures the pane
// names the variable that actually resolved: the registry reports the
// credential source as env:<VAR>, and instanceStatus reads the variable name
// straight out of it rather than guessing from the instance name.
func TestAuth_InstanceStatus_EnvVarReportedFromRegistrySource(t *testing.T) {
	dir := t.TempDir()
	store, err := credentials.LoadStore(filepath.Join(dir, "credentials.toml"))
	if err != nil {
		t.Fatalf("LoadStore: %v", err)
	}
	c := newHubAuthControllerWithStore(dir, store)
	c.stateDir = t.TempDir()
	c.reg = newTestRegistry(t, c.stateDir, "", store, map[string]string{"ANTHROPIC_API_KEY": "sk-ant-test"})

	inst, ok := c.reg.Get().Instance("anthropic")
	if !ok {
		t.Fatal("ANTHROPIC_API_KEY makes anthropic an implicit instance")
	}
	status := c.instanceStatus(inst)
	if status.ActiveSource != "env:ANTHROPIC_API_KEY" {
		t.Errorf("ActiveSource=%q, want env:ANTHROPIC_API_KEY", status.ActiveSource)
	}
	if status.EnvVar != "ANTHROPIC_API_KEY" {
		t.Errorf("EnvVar=%q, want ANTHROPIC_API_KEY", status.EnvVar)
	}
	if !status.SignedIn {
		t.Errorf("SignedIn=false, want true")
	}
}

// The three tests below pin one rule: the instance a credential write was
// checked against is the instance it lands on. A rename holds credMu
// exclusively while it re-keys providers.toml and reloads the registry, so a
// check made outside that lock describes an instance the write no longer
// reaches.

// TestAuth_ApiKeySetRechecksTheInstanceUnderTheCredentialLock: the fixture's
// entry shadows the curated Codex provider with a bearer instance, so a key
// is exactly what it reads. Once a rename moves that entry away, the name
// resolves to the curated provider again, which authenticates with an OAuth
// record alone — and a key stored under it is enough to make it reappear as
// an implicit instance.
func TestAuth_ApiKeySetRechecksTheInstanceUnderTheCredentialLock(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	tomlPath := writeProvidersToml(t, dir, `[providers.openai-codex]
base = "openai"
`)
	ctrl := newTestAuthController(t, dir, t.TempDir(), tomlPath)
	if ctrl.instanceIsCodex("openai-codex") {
		t.Fatal("the fixture's entry must be the bearer shadow a key belongs under")
	}

	ctrl.credMu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := ctrl.ApiKeySet(appwire.AuthApiKeySetParams{Provider: "openai-codex", Value: "sk-x"})
		done <- err
	}()
	// Only so a check made outside the lock has run by the time the rename
	// lands: what the test asserts does not depend on the wait.
	time.Sleep(100 * time.Millisecond)
	renameProvidersEntry(t, ctrl, tomlPath, `[providers.work]
base = "openai"
`)
	ctrl.credMu.Unlock()

	select {
	case err := <-done:
		if !errors.Is(err, errAPIKeyForOAuthInstance) {
			t.Fatalf("ApiKeySet = %v, want the Codex refusal for the name the rename left behind", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ApiKeySet never returned after the rename released the lock")
	}
	if v, ok := ctrl.creds.Get("openai-codex"); ok {
		t.Fatalf("the key landed under openai-codex (%q), which reads OAuth records alone", v)
	}
}

// TestAuth_LoginCompleteRechecksTheInstanceBeforeItSavesTheRecord: the token
// exchange is where a browser round trip's worth of time passes, so the
// rename happens inside it. The record must not land under a name that no
// longer authenticates through OAuth.
func TestAuth_LoginCompleteRechecksTheInstanceBeforeItSavesTheRecord(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	stateDir := t.TempDir()
	tomlPath := writeProvidersToml(t, dir, codexInstanceToml)
	ctrl := newTestAuthController(t, dir, stateDir, tomlPath)
	ctrl.cfg = authopenai.Config{IssuerBaseURL: "https://auth.example.test"}
	ctrl.client = &http.Client{}
	ctrl.exchangeCode = func(context.Context, *http.Client, authopenai.Config, authopenai.TokenExchangeRequest) (authopenai.TokenSet, error) {
		renameProvidersEntry(t, ctrl, tomlPath, `[providers.work2]
base = "openai-codex"
`)
		return authopenai.TokenSet{
			AccessToken:  "access-token",
			RefreshToken: "refresh-token",
			TokenType:    "Bearer",
			Scope:        "openid profile email",
			Expiry:       time.Now().Add(time.Hour),
		}, nil
	}

	start, err := ctrl.LoginStart(appwire.AuthLoginStartParams{Provider: "work"})
	if err != nil {
		t.Fatalf("LoginStart: %v", err)
	}
	authorizeURL, err := url.Parse(start.URL)
	if err != nil {
		t.Fatalf("parse authorize URL: %v", err)
	}
	state := authorizeURL.Query().Get("state")

	_, err = ctrl.LoginComplete(context.Background(), appwire.AuthLoginCompleteParams{
		Provider:    "work",
		FlowID:      start.FlowID,
		RedirectURL: "http://localhost:1455/auth/callback?code=auth-code&state=" + url.QueryEscape(state),
	})
	if !errors.Is(err, errOAuthUnsupported) {
		t.Fatalf("LoginComplete = %v, want the refusal for the name the rename left behind", err)
	}
	if _, err := authopenai.LoadAuth(stateDir, "work"); !errors.Is(err, authopenai.ErrAuthNotFound) {
		t.Fatalf("LoadAuth(work) err = %v, want ErrAuthNotFound: the record must not land under the stale name", err)
	}
}

// TestAuth_DevicePollRechecksTheInstanceBeforeItSavesTheRecord is the same
// property on the device flow, whose own exchange is the long step.
func TestAuth_DevicePollRechecksTheInstanceBeforeItSavesTheRecord(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	stateDir := t.TempDir()
	tomlPath := writeProvidersToml(t, dir, codexInstanceToml)
	ctrl := newTestAuthController(t, dir, stateDir, tomlPath)
	ctrl.requestDeviceCode = func(context.Context, *http.Client, authopenai.Config) (authopenai.DeviceCode, error) {
		return authopenai.DeviceCode{UserCode: "U", VerificationURL: "https://x", DeviceAuthID: "d", Interval: time.Second}, nil
	}
	ctrl.pollDeviceOnce = func(context.Context, *http.Client, authopenai.Config, authopenai.DeviceCode) (authopenai.DeviceCodeSuccess, bool, error) {
		return authopenai.DeviceCodeSuccess{AuthorizationCode: "ac", CodeVerifier: "cv"}, false, nil
	}
	ctrl.exchangeDevice = func(context.Context, *http.Client, authopenai.Config, string, string) (authopenai.TokenSet, error) {
		renameProvidersEntry(t, ctrl, tomlPath, `[providers.work2]
base = "openai-codex"
`)
		return authopenai.TokenSet{AccessToken: "at", RefreshToken: "rt", TokenType: "Bearer", Expiry: time.Now().Add(time.Hour)}, nil
	}

	start, err := ctrl.DeviceStart(context.Background(), appwire.AuthDeviceStartParams{Provider: "work"})
	if err != nil {
		t.Fatalf("DeviceStart: %v", err)
	}
	_, err = ctrl.DevicePoll(context.Background(), appwire.AuthDevicePollParams{Provider: "work", FlowID: start.FlowID})
	if !errors.Is(err, errOAuthUnsupported) {
		t.Fatalf("DevicePoll = %v, want the refusal for the name the rename left behind", err)
	}
	if _, err := authopenai.LoadAuth(stateDir, "work"); !errors.Is(err, authopenai.ErrAuthNotFound) {
		t.Fatalf("LoadAuth(work) err = %v, want ErrAuthNotFound: the record must not land under the stale name", err)
	}
}

// TestAuth_LogoutClearsTheStoreTheSchemeUnderTheLockNames: which layer a
// logout clears is decided by the instance's auth scheme, so that decision
// belongs in the same locked write as the removal. The fixture's bearer
// shadow says "clear the stored key"; once the rename moves it away the name
// is the curated Codex provider, whose logout clears the OAuth record and
// leaves the stored key alone.
func TestAuth_LogoutClearsTheStoreTheSchemeUnderTheLockNames(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	stateDir := t.TempDir()
	if err := authopenai.SaveAuth(stateDir, "openai-codex", makeOAuthRecord("openai-codex", "codex@example.com")); err != nil {
		t.Fatalf("SaveAuth(openai-codex): %v", err)
	}
	tomlPath := writeProvidersToml(t, dir, `[providers.openai-codex]
base = "openai"
`)
	ctrl := newTestAuthController(t, dir, stateDir, tomlPath)
	if err := ctrl.creds.Set("openai-codex", "sk-x"); err != nil {
		t.Fatalf("seed the stored key: %v", err)
	}
	if ctrl.instanceIsCodex("openai-codex") {
		t.Fatal("the fixture's entry must be the bearer shadow whose logout clears the stored key")
	}

	ctrl.credMu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := ctrl.Logout(appwire.AuthLogoutParams{Provider: "openai-codex"})
		done <- err
	}()
	// Only so a decision made outside the lock has run by the time the rename
	// lands: what the test asserts does not depend on the wait.
	time.Sleep(100 * time.Millisecond)
	renameProvidersEntry(t, ctrl, tomlPath, `[providers.work]
base = "openai"
`)
	ctrl.credMu.Unlock()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Logout: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Logout never returned after the rename released the lock")
	}
	if _, err := authopenai.LoadAuth(stateDir, "openai-codex"); !errors.Is(err, authopenai.ErrAuthNotFound) {
		t.Fatalf("LoadAuth(openai-codex) err = %v, want ErrAuthNotFound: the OAuth record is the layer the name's scheme clears", err)
	}
	if v, ok := ctrl.creds.Get("openai-codex"); !ok || v != "sk-x" {
		t.Fatalf("stored key = %q/%v, want sk-x/true: a Codex logout clears the record alone", v, ok)
	}
}

// Logout carries the same endpoint assertion the credential writes do: a
// sign-out confirmed for the row the pane listed must not clear the layer of an
// instance another client has re-pointed since, so a stale assertion is refused
// while the key survives and the current one clears it.
func TestAuth_LogoutRefusesAConfirmationForADifferentEndpoint(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	stateDir := t.TempDir()
	tomlPath := writeProvidersToml(t, dir, `[providers.work]
base = "openai"
base_url = "https://a.example.test/v1"
`)
	ctrl := newTestAuthController(t, dir, stateDir, tomlPath)
	if err := ctrl.creds.Set("work", "sk-keep"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	stale := ctrl.endpointFingerprintFor("work")
	if stale == "" {
		t.Fatal("fixture drift: the endpoint must be fingerprintable here")
	}
	// What another client does while the confirmation is open.
	renameProvidersEntry(t, ctrl, tomlPath, `[providers.work]
base = "openai"
base_url = "https://b.example.test/v1"
`)
	current := ctrl.endpointFingerprintFor("work")
	if current == "" || current == stale {
		t.Fatalf("fixture drift: the rewrite must move the endpoint (stale=%q current=%q)", stale, current)
	}

	if _, err := ctrl.Logout(appwire.AuthLogoutParams{Provider: "work", ExpectedEndpointFingerprint: stale}); err == nil {
		t.Fatal("Logout landed for a confirmation given against a different endpoint")
	}
	if v, ok := ctrl.creds.Get("work"); !ok || v != "sk-keep" {
		t.Fatalf("stored key = %q/%v, want it untouched by the refused logout", v, ok)
	}

	if _, err := ctrl.Logout(appwire.AuthLogoutParams{Provider: "work", ExpectedEndpointFingerprint: current}); err != nil {
		t.Fatalf("Logout for the endpoint the name resolves to now: %v", err)
	}
	if v, ok := ctrl.creds.Get("work"); ok || v != "" {
		t.Fatalf("stored key = %q/%v, want the matching logout to clear it", v, ok)
	}
}

// TestAuth_CredentialWriteHoldsListingsUntilItsReloadLands pins the credential
// write and the registry reload that re-derives the instance set from it as one
// step. The seam holds the section open between the credential landing and that
// reload - the state in which the instances List still serves the instance set
// of the generation before the write - and both listings have to wait for the
// section to end.
func TestAuth_CredentialWriteHoldsListingsUntilItsReloadLands(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	f := newInstancesFixture(t, nil)
	// The curated openai provider is implicit with no credential yet: the write
	// below is what makes it an instance, and the reload is what the listings
	// read that membership from.
	if row, ok := findInstanceRow(f.ctl.List(), "openai"); ok {
		t.Fatalf("fixture drift: openai is already listed: %+v", row)
	}
	settled := authListRow(t, f.ctl.auth, "openai")
	if settled.ActiveSource != "none" || settled.HasStoredFile || settled.SignedIn {
		t.Fatalf("fixture drift: settled openai row = %+v, want no credential yet", settled)
	}

	// Paused inside the write's critical section, after the credential has
	// landed and before the reload that derives the instance set from it.
	entered := make(chan struct{})
	releaseSeam := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSeam) }) }
	original := credentialWriteBetween
	credentialWriteBetween = func() {
		close(entered)
		<-releaseSeam
	}
	t.Cleanup(func() {
		credentialWriteBetween = original
		release()
	})

	writeDone := make(chan error, 1)
	go func() {
		_, err := f.ctl.auth.ApiKeySet(appwire.AuthApiKeySetParams{Provider: "openai", Value: "sk-written"})
		writeDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("ApiKeySet never reached the credential write's reload seam, so its section was not held")
	}

	// Both listings are asked while the section is held. Neither may return: one
	// that does reads an instance set the credential write has already changed,
	// so the two listings can disagree about what exists.
	instancesDone := make(chan appwire.InstanceListResponse, 1)
	go func() { instancesDone <- f.ctl.List() }()
	authDone := make(chan authListResult, 1)
	go func() {
		resp, err := f.ctl.auth.List(appwire.EmptyParams{})
		authDone <- authListResult{resp: resp, err: err}
	}()
	leaked := 0
	select {
	case got := <-instancesDone:
		leaked++
		if row, ok := findInstanceRow(got, "openai"); ok {
			t.Errorf("instances List returned while the credential write's section was held: row activeSource=%q hasStoredFile=%v", row.ActiveSource, row.HasStoredFile)
		} else {
			t.Errorf("instances List returned while the credential write's section was held: openai is missing, though the stored credential derives it")
		}
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case got := <-authDone:
		leaked++
		if got.err != nil {
			t.Fatalf("auth List: %v", got.err)
		}
		row := authRowOf(t, got.resp, "openai")
		t.Errorf("auth List returned while the credential write's section was held: signedIn=%v activeSource=%q hasStoredFile=%v", row.SignedIn, row.ActiveSource, row.HasStoredFile)
	case <-time.After(100 * time.Millisecond):
	}
	if leaked > 0 {
		t.Fatalf("%d listing(s) read through the credential write's section; want both to wait for the reload", leaked)
	}

	release()
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("ApiKeySet: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ApiKeySet never finished after its section was released")
	}
	// Both listings were waiting on the section; join them so neither is still
	// running when the test's temp dirs are removed.
	select {
	case <-instancesDone:
	case <-time.After(10 * time.Second):
		t.Fatal("instances List never finished after the section was released")
	}
	select {
	case got := <-authDone:
		if got.err != nil {
			t.Fatalf("auth List: %v", got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("auth List never finished after the section was released")
	}
	if v, ok := f.store.Get("openai"); !ok || v != "sk-written" {
		t.Fatalf("stored key = %q/%v, want sk-written/true", v, ok)
	}

	// The listings afterwards agree: the same instance set, derived from the
	// credential the write landed and the reload that followed it in the same
	// section.
	after, ok := findInstanceRow(f.ctl.List(), "openai")
	if !ok {
		t.Fatalf("post-write instances List has no openai row, want the instance the stored credential derives")
	}
	if after.ActiveSource != "store" || !after.HasStoredFile {
		t.Fatalf("post-write instances row = activeSource %q hasStoredFile %v, want the written generation", after.ActiveSource, after.HasStoredFile)
	}
	authAfter := authListRow(t, f.ctl.auth, "openai")
	if !authAfter.SignedIn || authAfter.ActiveSource != "store" || !authAfter.HasStoredFile {
		t.Fatalf("post-write auth row = signedIn %v activeSource %q hasStoredFile %v, want the written generation", authAfter.SignedIn, authAfter.ActiveSource, authAfter.HasStoredFile)
	}
}

// Status is answered under the credential lock too: a direct
// evener/auth/status answer generated inside a credential write's exclusive
// section would pair the credential the write has already landed with a
// registry snapshot that predates the reload, which is exactly the incoherence
// the section exists to prevent. The seam holds the section open between the
// credential landing and that reload; the status must not return while it is
// held, and afterwards it must agree with the reloaded generation.
func TestAuth_StatusWaitsForACredentialWritesReload(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	f := newInstancesFixture(t, nil)
	// The curated openai provider is implicit with no credential yet: the write
	// below is what makes it an instance, and the reload is what the status
	// reads that membership from.
	if row, ok := findInstanceRow(f.ctl.List(), "openai"); ok {
		t.Fatalf("fixture drift: openai is already listed: %+v", row)
	}
	settled, err := f.ctl.auth.Status(appwire.AuthStatusParams{Provider: "openai"})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if settled.ActiveSource != "none" || settled.HasStoredFile || settled.SignedIn {
		t.Fatalf("fixture drift: settled openai status = %+v, want no credential yet", settled)
	}
	// The write carries the endpoint the hub serves, the way a client does: the
	// credential-write guard refuses an assertion the hub cannot place, and this
	// test is about the status lock, not about that guard.
	fresh := f.ctl.auth.endpointFingerprintFor("openai")
	if fresh == "" {
		t.Fatal("fixture drift: the hub must be able to key openai's endpoint fingerprint")
	}

	// Paused inside the write's critical section, after the credential has
	// landed and before the reload that derives the instance set from it.
	entered := make(chan struct{})
	releaseSeam := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSeam) }) }
	original := credentialWriteBetween
	credentialWriteBetween = func() {
		close(entered)
		<-releaseSeam
	}
	t.Cleanup(func() {
		credentialWriteBetween = original
		release()
	})

	writeDone := make(chan error, 1)
	go func() {
		_, err := f.ctl.auth.ApiKeySet(appwire.AuthApiKeySetParams{
			Provider:                    "openai",
			Value:                       "sk-written",
			ExpectedEndpointFingerprint: fresh,
		})
		writeDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("ApiKeySet never reached the credential write's reload seam, so its section was not held")
	}

	// The status is asked while the section is held. It must not return: one
	// that does reads an instance set the credential write has already changed,
	// so it reports a credential state the reload has not committed.
	statusDone := make(chan authStatusResult, 1)
	go func() {
		resp, err := f.ctl.auth.Status(appwire.AuthStatusParams{Provider: "openai"})
		statusDone <- authStatusResult{resp: resp, err: err}
	}()
	select {
	case got := <-statusDone:
		if got.err != nil {
			t.Fatalf("Status: %v", got.err)
		}
		t.Fatalf("Status returned while the credential write's section was held: signedIn=%v activeSource=%q hasStoredFile=%v; want it to wait for the reload", got.resp.SignedIn, got.resp.ActiveSource, got.resp.HasStoredFile)
	case <-time.After(100 * time.Millisecond):
	}

	release()
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("ApiKeySet: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ApiKeySet never finished after its section was released")
	}
	select {
	case got := <-statusDone:
		if got.err != nil {
			t.Fatalf("Status: %v", got.err)
		}
		if !got.resp.SignedIn || got.resp.ActiveSource != "store" || !got.resp.HasStoredFile {
			t.Fatalf("Status after the reload = signedIn %v activeSource %q hasStoredFile %v, want the written generation", got.resp.SignedIn, got.resp.ActiveSource, got.resp.HasStoredFile)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Status never finished after the section was released")
	}
}

// authStatusResult is one evener/auth/status answer read on a goroutine, so the
// test goroutine can tell an answer read inside the credential write's section
// from one that waited for the reload.
type authStatusResult struct {
	resp appwire.AuthStatusResponse
	err  error
}

// findInstanceRow finds one instance in a list response; unlike entry, a
// missing row is an answer rather than a test failure.
func findInstanceRow(resp appwire.InstanceListResponse, name string) (appwire.InstanceEntry, bool) {
	for _, e := range resp.Instances {
		if e.Name == name {
			return e, true
		}
	}
	return appwire.InstanceEntry{}, false
}

// authListResult is one evener/auth/list answer read on a goroutine, so the
// test goroutine can tell a listing that returned inside the section from one
// that waited for it.
type authListResult struct {
	resp appwire.AuthListResponse
	err  error
}

// authRowOf returns one provider's row from an evener/auth/list response the
// caller already holds.
func authRowOf(t *testing.T, resp appwire.AuthListResponse, provider string) appwire.AuthStatusResponse {
	t.Helper()
	for _, p := range resp.Providers {
		if p.Provider == provider {
			return p
		}
	}
	t.Fatalf("evener/auth/list has no %q entry: %+v", provider, resp.Providers)
	return appwire.AuthStatusResponse{}
}

// renameProvidersEntry is what an instance rename leaves behind for a
// credential write already in flight: providers.toml re-keyed and the
// registry reloaded onto it.
func renameProvidersEntry(t *testing.T, c *hubAuthController, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("rewrite providers.toml: %v", err)
	}
	if err := c.reg.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
}

// attachTestRegistry gives a controller a hermetic registry rooted at its own
// state dir and credentials store, so instance resolution sees exactly the
// credential state the test set up and nothing from the machine.
func attachTestRegistry(t *testing.T, c *hubAuthController) {
	t.Helper()
	c.reg = newTestRegistry(t, c.stateDir, "", c.creds, nil)
}

// mustStateRoot is the Evener state root of the test's isolated environment.
func mustStateRoot(t *testing.T) string {
	t.Helper()
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// A hub with no state home finds no OAuth records and refuses to save one,
// rather than resolving auth/<instance>.json against its working directory, and
// answers credential writes with the same reason. A controller built once a
// home exists works again.
func TestHubAuthControllerWithoutStateHomeRefusesRecords(t *testing.T) {
	t.Setenv(envvars.XDGStateHome.Name, "")
	t.Setenv(envvars.Home.Name, "home") // relative: names no home
	t.Chdir(t.TempDir())

	ctrl := newHubAuthControllerWithStore("", nil)
	if _, err := ctrl.loadAuth(ctrl.stateDir, "openai"); !errors.Is(err, authopenai.ErrAuthNotFound) {
		t.Fatalf("loadAuth error = %v, want ErrAuthNotFound", err)
	}
	if err := ctrl.saveAuth(ctrl.stateDir, "openai", authopenai.AuthRecord{}); !errors.Is(err, userdirs.ErrNoStateHome) {
		t.Fatalf("saveAuth error = %v, want ErrNoStateHome", err)
	}
	if deleted, err := ctrl.deleteAuth(ctrl.stateDir, "openai"); deleted || err != nil {
		t.Fatalf("deleteAuth = %v, %v, want nothing deleted and no error", deleted, err)
	}
	if _, credsErr := ctrl.credentialStore(); !errors.Is(credsErr, userdirs.ErrNoStateHome) {
		t.Fatalf("credentialStore error = %v, want ErrNoStateHome", credsErr)
	}
	if _, err := os.Stat("auth"); !os.IsNotExist(err) {
		t.Fatalf("an auth directory appeared in the working directory: %v", err)
	}

	// The launch-env constructor refuses the same way, and does not resolve a
	// credentials store from the ambient environment instead.
	launched := newHubAuthController(map[string]string{})
	if err := launched.saveAuth(launched.stateDir, "openai", authopenai.AuthRecord{}); !errors.Is(err, userdirs.ErrNoStateHome) {
		t.Fatalf("launch-env saveAuth error = %v, want ErrNoStateHome", err)
	}
	if store, credsErr := launched.credentialStore(); store != nil || !errors.Is(credsErr, userdirs.ErrNoStateHome) {
		t.Fatalf("launch-env credentialStore = %v, %v, want no store and ErrNoStateHome", store, credsErr)
	}

	t.Setenv(envvars.Home.Name, t.TempDir())
	recovered := newHubAuthControllerWithStore("", nil)
	if _, err := recovered.loadAuth(recovered.stateDir, "openai"); !errors.Is(err, authopenai.ErrAuthNotFound) {
		t.Fatalf("loadAuth after the home returned error = %v, want ErrAuthNotFound", err)
	}
}

// A hub with explicit paths and a healthy credentials store but no default
// state home can still rename and remove API-key instances: with no state
// directory there is no OAuth record to collide with or clean up.
func TestHubInstancesWithoutStateHomeSeeNoOAuthRecords(t *testing.T) {
	t.Setenv(envvars.XDGStateHome.Name, "")
	t.Setenv(envvars.Home.Name, "home") // relative: names no home
	store, err := credentials.LoadStore(filepath.Join(t.TempDir(), "credentials.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Set("gateway", "sk-test"); err != nil {
		t.Fatal(err)
	}
	instances := &hubInstancesController{auth: newHubAuthControllerWithStore("", store)}

	if held := instances.credentialsUnder("unused"); len(held) != 0 {
		t.Fatalf("credentialsUnder(unused) = %v, want none", held)
	}
	if held := instances.credentialsUnder("gateway"); len(held) != 1 {
		t.Fatalf("credentialsUnder(gateway) = %v, want only the credentials.toml entry", held)
	}
	if err := instances.moveCredentials("gateway", "renamed"); err != nil {
		t.Fatalf("moveCredentials: %v", err)
	}
	if _, ok := store.Get("renamed"); !ok {
		t.Fatal("the renamed instance lost its stored key")
	}
}

// A Codex record is signed in until it can no longer be used, and due for a
// refresh once it expires inside the five-minute window. An expired record is
// only a refresh when a refresh token is on file to redeem; without one the
// session cannot be recovered and the user has to sign in again.
func TestOpenAIStatusFromRecord(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	oauth := func(expiry time.Time, refreshToken string) authopenai.AuthRecord {
		return authopenai.AuthRecord{Source: authopenai.AuthSourceOAuth, Expiry: expiry, RefreshToken: refreshToken}
	}
	for _, tc := range []struct {
		name            string
		record          authopenai.AuthRecord
		refreshRejected bool
		want            authopenai.AuthStatus
		wantNeedsRef    bool
	}{
		{
			name:   "no expiry is signed in and never due",
			record: oauth(time.Time{}, ""),
			want:   authopenai.AuthStatus{SignedIn: true, Source: authopenai.AuthSourceOAuth},
		},
		{
			name:   "no expiry with a refresh token is still never due",
			record: oauth(time.Time{}, "refresh"),
			want:   authopenai.AuthStatus{SignedIn: true, Source: authopenai.AuthSourceOAuth},
		},
		{
			name:         "expired without a refresh token needs a new sign-in",
			record:       oauth(now.Add(-time.Second), ""),
			want:         authopenai.AuthStatus{Source: authopenai.AuthSourceOAuth, Expiry: now.Add(-time.Second), NeedsLogin: true},
			wantNeedsRef: true,
		},
		{
			name:         "expired with a refresh token is signed in and due for refresh",
			record:       oauth(now.Add(-time.Second), "refresh"),
			want:         authopenai.AuthStatus{SignedIn: true, Source: authopenai.AuthSourceOAuth, Expiry: now.Add(-time.Second), NeedsRefresh: true},
			wantNeedsRef: true,
		},
		{
			name:         "expiring in one minute is due for refresh",
			record:       oauth(now.Add(time.Minute), ""),
			want:         authopenai.AuthStatus{SignedIn: true, Source: authopenai.AuthSourceOAuth, Expiry: now.Add(time.Minute), NeedsRefresh: true},
			wantNeedsRef: true,
		},
		{
			name:         "expiring in three minutes is still inside the refresh window",
			record:       oauth(now.Add(3*time.Minute), ""),
			want:         authopenai.AuthStatus{SignedIn: true, Source: authopenai.AuthSourceOAuth, Expiry: now.Add(3 * time.Minute), NeedsRefresh: true},
			wantNeedsRef: true,
		},
		{
			name:         "expiring exactly at the window edge is due for refresh",
			record:       oauth(now.Add(5*time.Minute), ""),
			want:         authopenai.AuthStatus{SignedIn: true, Source: authopenai.AuthSourceOAuth, Expiry: now.Add(5 * time.Minute), NeedsRefresh: true},
			wantNeedsRef: true,
		},
		{
			name:   "expiring just past the window is not due",
			record: oauth(now.Add(5*time.Minute+time.Second), ""),
			want:   authopenai.AuthStatus{SignedIn: true, Source: authopenai.AuthSourceOAuth, Expiry: now.Add(5*time.Minute + time.Second)},
		},
		{
			name:   "an hour left is signed in and not due",
			record: oauth(now.Add(time.Hour), ""),
			want:   authopenai.AuthStatus{SignedIn: true, Source: authopenai.AuthSourceOAuth, Expiry: now.Add(time.Hour)},
		},
		{
			name:            "a refused refresh token needs a new sign-in even with time left",
			record:          oauth(now.Add(time.Hour), "refresh"),
			refreshRejected: true,
			want:            authopenai.AuthStatus{Source: authopenai.AuthSourceOAuth, Expiry: now.Add(time.Hour), NeedsLogin: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := openAIStatusFromRecord(now, tc.record, tc.refreshRejected); got != tc.want {
				t.Fatalf("openAIStatusFromRecord = %+v, want %+v", got, tc.want)
			}
			if got := openAIRecordNeedsRefresh(now, tc.record); got != tc.wantNeedsRef {
				t.Fatalf("openAIRecordNeedsRefresh = %v, want %v", got, tc.wantNeedsRef)
			}
		})
	}
}

// A sign-in's tokens become the record the hub stores: the refresh token and
// scope survive, the token type defaults to Bearer, and the record is stamped
// with the controller's clock.
func TestAuthRecordFromTokens(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	expiry := now.Add(time.Hour)
	c := &hubAuthController{now: func() time.Time { return now }}

	got := c.authRecordFromTokens(authopenai.TokenSet{AccessToken: "a", RefreshToken: "r", IDToken: "i", Scope: "s", Expiry: expiry})
	want := authopenai.AuthRecord{
		Version: 1, Provider: "openai", Source: authopenai.AuthSourceOAuth, ObtainedAt: now,
		TokenType: "Bearer", Scope: "s", AccessToken: "a", RefreshToken: "r", IDToken: "i", Expiry: expiry,
	}
	if got != want {
		t.Fatalf("authRecordFromTokens = %+v, want %+v", got, want)
	}

	got = c.authRecordFromTokens(authopenai.TokenSet{AccessToken: "a", TokenType: "Custom"})
	if got.TokenType != "Custom" {
		t.Fatalf("TokenType = %q, want the issuer's explicit type kept", got.TokenType)
	}
}

// An unset issuer means the compiled-in defaults; a configured one is used
// exactly as given.
func TestHubAuthControllerConfig(t *testing.T) {
	c := &hubAuthController{}
	defaults := authopenai.DefaultConfig()
	if got := c.config(); got.IssuerBaseURL != defaults.IssuerBaseURL || got.ClientID != defaults.ClientID {
		t.Fatalf("config() with no configuration = %+v, want the defaults %+v", got, defaults)
	}
	c.cfg = authopenai.DefaultConfig()
	c.cfg.ClientID = "configured-client"
	if got := c.config(); got.ClientID != "configured-client" || got.IssuerBaseURL != defaults.IssuerBaseURL {
		t.Fatalf("config() = %+v, want the configured value unchanged", got)
	}
}

// A launch environment is the hub's own environment plus what the caller
// passes; the caller's value wins.
func TestEffectiveHubAuthEnvLaunchValueOverridesAmbient(t *testing.T) {
	t.Setenv("EVENER_TEST_AUTH_OVERRIDE", "ambient")
	t.Setenv("EVENER_TEST_AUTH_AMBIENT_ONLY", "kept")

	got := effectiveHubAuthEnv(map[string]string{"EVENER_TEST_AUTH_OVERRIDE": "launch"})

	if got["EVENER_TEST_AUTH_OVERRIDE"] != "launch" {
		t.Fatalf("override = %q, want the launch value", got["EVENER_TEST_AUTH_OVERRIDE"])
	}
	if got["EVENER_TEST_AUTH_AMBIENT_ONLY"] != "kept" {
		t.Fatalf("ambient-only = %q, want the ambient value kept", got["EVENER_TEST_AUTH_AMBIENT_ONLY"])
	}
	if got := effectiveHubAuthEnv(nil)["EVENER_TEST_AUTH_OVERRIDE"]; got != "ambient" {
		t.Fatalf("without a launch environment = %q, want the ambient value", got)
	}
}

// Only an instance on the Codex transport can start the Codex sign-in; the
// curated openai-codex provider counts, an instance on another base does not,
// and the refusal is the typed unsupported-OAuth error.
func TestHubAuthControllerCodexGate(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	tomlPath := writeProvidersToml(t, dir, `
[providers.work]
base = "openai-codex"
[providers.ant]
base = "anthropic"
api_key = "placeholder-key"
`)
	c := newTestAuthController(t, dir, t.TempDir(), tomlPath)

	for name, want := range map[string]bool{"work": true, "openai-codex": true, "ant": false, "missing": false} {
		if got := c.instanceIsCodex(name); got != want {
			t.Errorf("instanceIsCodex(%q) = %v, want %v", name, got, want)
		}
		err := c.requiresCodex(name)
		if want && err != nil {
			t.Errorf("requiresCodex(%q) = %v, want nil", name, err)
		}
		if !want {
			if !errors.Is(err, errOAuthUnsupported) {
				t.Errorf("requiresCodex(%q) = %v, want errOAuthUnsupported", name, err)
			}
			assertWireCode(t, err, appwire.CodeInvalidParams)
		}
	}
}

// A Codex sign-in that fails at any step stores nothing: whether the hub could
// not mint the flow's secrets, the browser handed back the wrong redirect, or
// the issuer refused the exchange, the caller gets the failure and the
// instance still has no OAuth record.
func TestAuth_FailedSignInStoresNoRecord(t *testing.T) {
	boom := errors.New("injected failure")
	redirect := func(state string) string { return "http://localhost/?code=c&state=" + url.QueryEscape(state) }
	ctx := context.Background()

	// newCtrl is a Codex controller whose token exchanges fail the test if a
	// refused step reaches them, and which signs a started flow's redirect
	// state with the one the start minted.
	newCtrl := func(t *testing.T) *hubAuthController {
		t.Helper()
		oaitest.IsolateOpenAIAuth(t)
		dir := t.TempDir()
		ctrl := newTestAuthController(t, dir, t.TempDir(), writeProvidersToml(t, dir, codexInstanceToml))
		ctrl.exchangeCode = func(context.Context, *http.Client, authopenai.Config, authopenai.TokenExchangeRequest) (authopenai.TokenSet, error) {
			return authopenai.TokenSet{}, boom
		}
		ctrl.requestDeviceCode = func(context.Context, *http.Client, authopenai.Config) (authopenai.DeviceCode, error) {
			return authopenai.DeviceCode{DeviceAuthID: "d", UserCode: "u", VerificationURL: "https://verify.example.test", Interval: time.Second}, nil
		}
		return ctrl
	}
	assertNoRecord := func(t *testing.T, ctrl *hubAuthController) {
		t.Helper()
		if _, err := authopenai.LoadAuth(ctrl.stateDir, "work"); !errors.Is(err, authopenai.ErrAuthNotFound) {
			t.Fatalf("LoadAuth(work) err = %v, want ErrAuthNotFound after a failed sign-in", err)
		}
	}
	startFlow := func(t *testing.T, ctrl *hubAuthController) (flowID, state string) {
		t.Helper()
		start, err := ctrl.LoginStart(appwire.AuthLoginStartParams{Provider: "work"})
		if err != nil {
			t.Fatalf("LoginStart: %v", err)
		}
		authorizeURL, err := url.Parse(start.URL)
		if err != nil {
			t.Fatal(err)
		}
		return start.FlowID, authorizeURL.Query().Get("state")
	}

	t.Run("start cannot generate the state", func(t *testing.T) {
		ctrl := newCtrl(t)
		ctrl.generateState = func() (string, error) { return "", boom }
		if _, err := ctrl.LoginStart(appwire.AuthLoginStartParams{Provider: "work"}); !errors.Is(err, boom) {
			t.Fatalf("LoginStart = %v, want the generator's failure", err)
		}
		if len(ctrl.flows) != 0 {
			t.Fatalf("flows = %v, want none recorded for a start that failed", ctrl.flows)
		}
	})
	t.Run("start cannot generate the PKCE pair", func(t *testing.T) {
		ctrl := newCtrl(t)
		ctrl.generatePKCE = func() (string, string, error) { return "", "", boom }
		if _, err := ctrl.LoginStart(appwire.AuthLoginStartParams{Provider: "work"}); !errors.Is(err, boom) {
			t.Fatalf("LoginStart = %v, want the generator's failure", err)
		}
		if len(ctrl.flows) != 0 {
			t.Fatalf("flows = %v, want none recorded for a start that failed", ctrl.flows)
		}
	})
	t.Run("start cannot build the authorize URL", func(t *testing.T) {
		ctrl := newCtrl(t)
		ctrl.cfg = authopenai.DefaultConfig()
		ctrl.cfg.IssuerBaseURL = ":bad"
		if _, err := ctrl.LoginStart(appwire.AuthLoginStartParams{Provider: "work"}); err == nil {
			t.Fatal("LoginStart = nil, want the unusable issuer refused")
		}
		if len(ctrl.flows) != 0 {
			t.Fatalf("flows = %v, want none recorded for a start that failed", ctrl.flows)
		}
	})
	t.Run("completion without a flow", func(t *testing.T) {
		ctrl := newCtrl(t)
		_, err := ctrl.LoginComplete(ctx, appwire.AuthLoginCompleteParams{Provider: "work"})
		assertWireCode(t, err, appwire.CodeInvalidParams)
		assertNoRecord(t, ctrl)
	})
	t.Run("completion for an unknown flow", func(t *testing.T) {
		ctrl := newCtrl(t)
		_, err := ctrl.LoginComplete(ctx, appwire.AuthLoginCompleteParams{Provider: "work", FlowID: "missing"})
		assertWireCode(t, err, appwire.CodeInvalidParams)
		assertNoRecord(t, ctrl)
	})
	t.Run("completion for another instance's flow", func(t *testing.T) {
		ctrl := newCtrl(t)
		flowID, state := startFlow(t, ctrl)
		other := ctrl.flows[flowID]
		other.Provider = "other"
		ctrl.flows["other"] = other
		_, err := ctrl.LoginComplete(ctx, appwire.AuthLoginCompleteParams{Provider: "work", FlowID: "other", RedirectURL: redirect(state)})
		assertWireCode(t, err, appwire.CodeInvalidParams)
		assertNoRecord(t, ctrl)
	})
	t.Run("completion with an unparseable redirect", func(t *testing.T) {
		ctrl := newCtrl(t)
		flowID, _ := startFlow(t, ctrl)
		_, err := ctrl.LoginComplete(ctx, appwire.AuthLoginCompleteParams{Provider: "work", FlowID: flowID, RedirectURL: ":bad"})
		assertWireCode(t, err, appwire.CodeInvalidParams)
		assertNoRecord(t, ctrl)
	})
	t.Run("completion with another sign-in's state", func(t *testing.T) {
		ctrl := newCtrl(t)
		flowID, _ := startFlow(t, ctrl)
		_, err := ctrl.LoginComplete(ctx, appwire.AuthLoginCompleteParams{Provider: "work", FlowID: flowID, RedirectURL: redirect("not-this-flows-state")})
		assertWireCode(t, err, appwire.CodeInvalidParams)
		assertNoRecord(t, ctrl)
	})
	t.Run("the issuer refuses the code", func(t *testing.T) {
		ctrl := newCtrl(t)
		flowID, state := startFlow(t, ctrl)
		if _, err := ctrl.LoginComplete(ctx, appwire.AuthLoginCompleteParams{Provider: "work", FlowID: flowID, RedirectURL: redirect(state)}); !errors.Is(err, boom) {
			t.Fatalf("LoginComplete = %v, want the exchange failure", err)
		}
		assertNoRecord(t, ctrl)
	})
	t.Run("device start cannot generate the flow id", func(t *testing.T) {
		ctrl := newCtrl(t)
		ctrl.generateState = func() (string, error) { return "", boom }
		if _, err := ctrl.DeviceStart(ctx, appwire.AuthDeviceStartParams{Provider: "work"}); !errors.Is(err, boom) {
			t.Fatalf("DeviceStart = %v, want the generator's failure", err)
		}
		if len(ctrl.deviceFlows) != 0 {
			t.Fatalf("deviceFlows = %v, want none recorded for a start that failed", ctrl.deviceFlows)
		}
	})
	t.Run("device code request fails", func(t *testing.T) {
		ctrl := newCtrl(t)
		ctrl.requestDeviceCode = func(context.Context, *http.Client, authopenai.Config) (authopenai.DeviceCode, error) {
			return authopenai.DeviceCode{}, boom
		}
		if _, err := ctrl.DeviceStart(ctx, appwire.AuthDeviceStartParams{Provider: "work"}); !errors.Is(err, boom) {
			t.Fatalf("DeviceStart = %v, want the request failure", err)
		}
	})
	t.Run("device poll fails", func(t *testing.T) {
		ctrl := newCtrl(t)
		ctrl.pollDeviceOnce = func(context.Context, *http.Client, authopenai.Config, authopenai.DeviceCode) (authopenai.DeviceCodeSuccess, bool, error) {
			return authopenai.DeviceCodeSuccess{}, false, boom
		}
		ds, err := ctrl.DeviceStart(ctx, appwire.AuthDeviceStartParams{Provider: "work"})
		if err != nil {
			t.Fatalf("DeviceStart: %v", err)
		}
		if _, err := ctrl.DevicePoll(ctx, appwire.AuthDevicePollParams{Provider: "work", FlowID: ds.FlowID}); !errors.Is(err, boom) {
			t.Fatalf("DevicePoll = %v, want the poll failure", err)
		}
		assertNoRecord(t, ctrl)
	})
	t.Run("device exchange fails", func(t *testing.T) {
		ctrl := newCtrl(t)
		ctrl.pollDeviceOnce = func(context.Context, *http.Client, authopenai.Config, authopenai.DeviceCode) (authopenai.DeviceCodeSuccess, bool, error) {
			return authopenai.DeviceCodeSuccess{AuthorizationCode: "a", CodeVerifier: "v"}, false, nil
		}
		ctrl.exchangeDevice = func(context.Context, *http.Client, authopenai.Config, string, string) (authopenai.TokenSet, error) {
			return authopenai.TokenSet{}, boom
		}
		ds, err := ctrl.DeviceStart(ctx, appwire.AuthDeviceStartParams{Provider: "work"})
		if err != nil {
			t.Fatalf("DeviceStart: %v", err)
		}
		if _, err := ctrl.DevicePoll(ctx, appwire.AuthDevicePollParams{Provider: "work", FlowID: ds.FlowID}); !errors.Is(err, boom) {
			t.Fatalf("DevicePoll = %v, want the exchange failure", err)
		}
		assertNoRecord(t, ctrl)
	})
}

// A logout whose record cannot be deleted reports the failure and leaves the
// stored sign-in in place; a blank API key is refused and stores nothing.
func TestAuth_FailedLogoutKeepsRecordAndBlankKeyStoresNothing(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	ctrl := newTestAuthController(t, dir, t.TempDir(), writeProvidersToml(t, dir, codexInstanceToml+"\n[providers.ant]\nbase = \"anthropic\"\n"))
	if err := authopenai.SaveAuth(ctrl.stateDir, "work", makeOAuthRecord("work", "")); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("injected failure")
	ctrl.deleteAuth = func(string, string) (bool, error) { return false, boom }

	if _, err := ctrl.Logout(appwire.AuthLogoutParams{Provider: "work"}); !errors.Is(err, boom) {
		t.Fatalf("Logout = %v, want the delete failure", err)
	}
	if _, err := authopenai.LoadAuth(ctrl.stateDir, "work"); err != nil {
		t.Fatalf("the failed logout lost the stored sign-in: %v", err)
	}

	_, err := ctrl.ApiKeySet(appwire.AuthApiKeySetParams{Provider: "ant", Value: "  "})
	assertWireCode(t, err, appwire.CodeInvalidParams)
	if _, ok := ctrl.creds.Get("ant"); ok {
		t.Fatal("a blank key was stored")
	}
}
