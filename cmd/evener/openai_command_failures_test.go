package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	authopenai "primeradiant.com/evener/auth/openai"
	"primeradiant.com/evener/auth/openai/oaitest"
	"primeradiant.com/evener/envvars/userdirs"
)

// hasField reports whether the key=value output line carries the exact field.
func hasField(line, field string) bool {
	for _, f := range strings.Fields(line) {
		if f == field {
			return true
		}
	}
	return false
}

// plantUnreadableRecord writes bytes the auth store cannot parse where
// instanceName's record belongs.
func plantUnreadableRecord(t *testing.T, stateDir, instanceName string) string {
	t.Helper()
	path := authopenai.AuthFilePath(stateDir, instanceName)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestOpenAIStatusWithoutACredentialIsSignedOut(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	clearOpenAIKey(t)
	var stdout, stderr bytes.Buffer
	if err := runOpenAIStatus([]string{"--state-dir", t.TempDir()}, &stdout, &stderr); err != nil {
		t.Fatalf("status: %v (%s)", err, stderr.String())
	}
	if !hasField(stdout.String(), "state=signed-out") || hasField(stdout.String(), "state=signed-in") {
		t.Fatalf("status of an empty state dir = %q, want signed-out", stdout.String())
	}
}

func TestOpenAIStatusReportsAnUnreadableRecordInsteadOfSigningOut(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	clearOpenAIKey(t)
	stateDir := t.TempDir()
	plantUnreadableRecord(t, stateDir, codexInstance)

	var stdout, stderr bytes.Buffer
	err := runOpenAIStatus([]string{"--state-dir", stateDir}, &stdout, &stderr)
	if !errors.Is(err, authopenai.ErrAuthCorrupt) {
		t.Fatalf("status error = %v, want ErrAuthCorrupt", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("status printed %q for a record it could not read", stdout.String())
	}
}

// Logout is how a user recovers from a record the store cannot read, so it
// removes the file rather than failing on it.
func TestOpenAILogoutRemovesAnUnreadableRecord(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	clearOpenAIKey(t)
	stateDir := t.TempDir()
	path := plantUnreadableRecord(t, stateDir, codexInstance)

	var stdout, stderr bytes.Buffer
	if err := runOpenAILogout([]string{"--state-dir", stateDir}, &stdout, &stderr); err != nil {
		t.Fatalf("logout: %v (%s)", err, stderr.String())
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unreadable record survived logout: stat err = %v", err)
	}
	if !hasField(stdout.String(), "deleted=true") || !hasField(stdout.String(), "state=signed-out") {
		t.Fatalf("logout output = %q, want deleted=true and signed-out", stdout.String())
	}
}

func TestOpenAILogoutOfNothingReportsNothingDeleted(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	clearOpenAIKey(t)
	var stdout, stderr bytes.Buffer
	if err := runOpenAILogout([]string{"--state-dir", t.TempDir()}, &stdout, &stderr); err != nil {
		t.Fatalf("logout: %v (%s)", err, stderr.String())
	}
	if !hasField(stdout.String(), "deleted=false") {
		t.Fatalf("logout output = %q, want deleted=false", stdout.String())
	}
}

// A record that cannot be removed is not signed out: logout fails, says so on
// the error path, and prints no success line.
func TestOpenAILogoutFailsWhenTheRecordCannotBeRemoved(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	clearOpenAIKey(t)
	stateDir := t.TempDir()
	path := authopenai.AuthFilePath(stateDir, codexInstance)
	// A non-empty directory where the file belongs cannot be removed.
	if err := os.MkdirAll(filepath.Join(path, "child"), 0o700); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	err := runOpenAILogout([]string{"--state-dir", stateDir}, &stdout, &stderr)
	var pathErr *fs.PathError
	if !errors.As(err, &pathErr) || pathErr.Path != path {
		t.Fatalf("logout error = %v, want the failed removal of %s", err, path)
	}
	if stdout.Len() != 0 {
		t.Fatalf("logout printed %q although the record is still there", stdout.String())
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the record the logout could not remove is gone: %v", err)
	}
}

// Logout deletes first and reads the status afterwards. When that read fails the
// deletion stands, and the command reports the failure instead of a
// signed-out line it could not confirm.
func TestOpenAILogoutReportsAFailedStatusReadAfterDeleting(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	clearOpenAIKey(t)
	stateDir := t.TempDir()
	path := codexRecord(t, stateDir, codexInstance)

	errStatus := errors.New("status read failed")
	old := openAIStatusAction
	t.Cleanup(func() { openAIStatusAction = old })
	openAIStatusAction = func(string, string) (authopenai.AuthStatus, error) { return authopenai.AuthStatus{}, errStatus }

	var stdout, stderr bytes.Buffer
	err := runOpenAILogout([]string{"--state-dir", stateDir}, &stdout, &stderr)
	if !errors.Is(err, errStatus) {
		t.Fatalf("logout error = %v, want the status failure", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("logout printed %q for a status it could not read", stdout.String())
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("logout did not delete the record before the status read: stat err = %v", err)
	}
}

// With no state home and no --state-dir there is nowhere to read or write
// credentials, so each command stops before it touches anything.
func TestOpenAICommandsStopWhenNoStateDirectoryResolves(t *testing.T) {
	t.Setenv("HOME", "home") // relative, so it names no home
	t.Setenv("XDG_STATE_HOME", "")
	clearOpenAIKey(t)

	loginRuns := 0
	oldLogin, oldDevice := openAILoginAction, openAIDeviceLoginAction
	t.Cleanup(func() { openAILoginAction, openAIDeviceLoginAction = oldLogin, oldDevice })
	openAILoginAction = func(context.Context, string, string, func(string) error, func(context.Context) (string, error)) (authopenai.AuthStatus, error) {
		loginRuns++
		return authopenai.AuthStatus{}, nil
	}
	openAIDeviceLoginAction = func(context.Context, string, string, func(authopenai.DeviceCode), func()) (authopenai.AuthStatus, error) {
		loginRuns++
		return authopenai.AuthStatus{}, nil
	}

	for _, args := range [][]string{
		{"login", "--no-device"},
		{"login", "--device"},
		{"logout"},
		{"status"},
	} {
		var stdout, stderr bytes.Buffer
		err := runOpenAI(args, strings.NewReader(""), &stdout, &stderr)
		if !errors.Is(err, userdirs.ErrNoStateHome) {
			t.Errorf("runOpenAI(%v) error = %v, want ErrNoStateHome", args, err)
		}
		if stdout.Len() != 0 {
			t.Errorf("runOpenAI(%v) printed %q before it had a state directory", args, stdout.String())
		}
	}
	if loginRuns != 0 {
		t.Fatalf("login ran %d times without a state directory", loginRuns)
	}
}

// A blank --instance is the default instance, and a padded name is trimmed to
// the instance it names.
func TestOpenAICommandsNormalizeTheInstanceName(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	clearOpenAIKey(t)

	t.Run("status", func(t *testing.T) {
		stateDir := t.TempDir()
		// Only the named instance has a record, so each answer says which
		// instance the command read.
		codexRecord(t, stateDir, "named")
		for instance, want := range map[string]string{" ": "state=signed-out", " named ": "state=signed-in"} {
			var stdout, stderr bytes.Buffer
			if err := runOpenAIStatus([]string{"--state-dir", stateDir, "--instance", instance}, &stdout, &stderr); err != nil {
				t.Fatalf("status --instance %q: %v", instance, err)
			}
			if !hasField(stdout.String(), want) {
				t.Errorf("status --instance %q = %q, want %s", instance, stdout.String(), want)
			}
		}
	})

	t.Run("status of a blank instance reads the default instance", func(t *testing.T) {
		stateDir := t.TempDir()
		codexRecord(t, stateDir, codexInstance)
		var stdout, stderr bytes.Buffer
		if err := runOpenAIStatus([]string{"--state-dir", stateDir, "--instance", " "}, &stdout, &stderr); err != nil {
			t.Fatal(err)
		}
		if !hasField(stdout.String(), "state=signed-in") {
			t.Errorf("status of a blank instance = %q, want the default instance's record", stdout.String())
		}
	})

	t.Run("logout", func(t *testing.T) {
		stateDir := t.TempDir()
		codex := codexRecord(t, stateDir, codexInstance)
		named := codexRecord(t, stateDir, "named")
		if err := runOpenAILogout([]string{"--state-dir", stateDir, "--instance", " named "}, io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(named); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("--instance \" named \" left the named record: stat err = %v", err)
		}
		if _, err := os.Stat(codex); err != nil {
			t.Errorf("--instance \" named \" removed the default instance's record: %v", err)
		}
		if err := runOpenAILogout([]string{"--state-dir", stateDir, "--instance", " "}, io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(codex); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("--instance \" \" did not remove the default instance's record: stat err = %v", err)
		}
	})

	t.Run("login", func(t *testing.T) {
		var browserInstance, deviceInstance string
		oldLogin, oldDevice := openAILoginAction, openAIDeviceLoginAction
		t.Cleanup(func() { openAILoginAction, openAIDeviceLoginAction = oldLogin, oldDevice })
		openAILoginAction = func(_ context.Context, _, instance string, _ func(string) error, _ func(context.Context) (string, error)) (authopenai.AuthStatus, error) {
			browserInstance = instance
			return authopenai.AuthStatus{}, nil
		}
		openAIDeviceLoginAction = func(_ context.Context, _, instance string, _ func(authopenai.DeviceCode), _ func()) (authopenai.AuthStatus, error) {
			deviceInstance = instance
			return authopenai.AuthStatus{}, nil
		}
		for _, tc := range []struct {
			flags    []string
			instance string
			want     string
		}{
			{[]string{"--no-device", "--instance", " "}, "browser", codexInstance},
			{[]string{"--no-device", "--instance", " named "}, "browser", "named"},
			{[]string{"--device", "--instance", " "}, "device", codexInstance},
			{[]string{"--device", "--instance", " named "}, "device", "named"},
		} {
			browserInstance, deviceInstance = "", ""
			args := append([]string{"--state-dir", t.TempDir()}, tc.flags...)
			if err := runOpenAILogin(args, strings.NewReader(""), io.Discard, io.Discard); err != nil {
				t.Fatalf("login %v: %v", tc.flags, err)
			}
			got := browserInstance
			if tc.instance == "device" {
				got = deviceInstance
			}
			if got != tc.want {
				t.Errorf("login %v named instance %q, want %q", tc.flags, got, tc.want)
			}
		}
	})
}

func TestOpenAIStatusRejectsPositionalArguments(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := runOpenAIStatus([]string{"extra"}, &stdout, &stderr)
	if !errors.Is(err, errUnexpectedArguments) {
		t.Fatalf("status error = %v, want errUnexpectedArguments", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("status printed %q for rejected arguments", stdout.String())
	}
}

// A login that fails reports the failure and prints no signed-in status.
func TestOpenAILoginFailureReturnsTheErrorWithoutAStatusLine(t *testing.T) {
	errLogin := errors.New("login failed")
	oldLogin, oldDevice := openAILoginAction, openAIDeviceLoginAction
	t.Cleanup(func() { openAILoginAction, openAIDeviceLoginAction = oldLogin, oldDevice })
	openAILoginAction = func(context.Context, string, string, func(string) error, func(context.Context) (string, error)) (authopenai.AuthStatus, error) {
		return authopenai.AuthStatus{SignedIn: true}, errLogin
	}
	openAIDeviceLoginAction = func(context.Context, string, string, func(authopenai.DeviceCode), func()) (authopenai.AuthStatus, error) {
		return authopenai.AuthStatus{SignedIn: true}, errLogin
	}
	for _, flag := range []string{"--no-device", "--device"} {
		var stdout, stderr bytes.Buffer
		err := runOpenAILogin([]string{flag, "--state-dir", t.TempDir()}, strings.NewReader(""), &stdout, &stderr)
		if !errors.Is(err, errLogin) {
			t.Errorf("login %s error = %v, want the login failure", flag, err)
		}
		for _, f := range strings.Fields(stdout.String()) {
			if strings.HasPrefix(f, "state=") {
				t.Errorf("login %s printed a status line %q after failing", flag, stdout.String())
			}
		}
	}
}

// The device flow announces a login another process finished first as a
// key=value line a script can branch on.
func TestOpenAIDeviceLoginAnnouncesAConcurrentLogin(t *testing.T) {
	old := openAIDeviceLoginAction
	t.Cleanup(func() { openAIDeviceLoginAction = old })
	openAIDeviceLoginAction = func(_ context.Context, _, _ string, _ func(authopenai.DeviceCode), concurrent func()) (authopenai.AuthStatus, error) {
		concurrent()
		return authopenai.AuthStatus{SignedIn: true, Source: authopenai.AuthSourceOAuth}, nil
	}
	var stdout, stderr bytes.Buffer
	if err := runOpenAILogin([]string{"--device", "--state-dir", t.TempDir()}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if !hasField(stdout.String(), "concurrent_login=detected") || !hasField(stdout.String(), "state=signed-in") {
		t.Fatalf("stdout = %q, want the concurrent_login field and the status", stdout.String())
	}
}

// A browser that cannot be opened is reported and the login goes on: the URL is
// on stdout and the redirect can still be pasted.
func TestOpenAIBrowserLoginContinuesWhenTheBrowserCannotOpen(t *testing.T) {
	t.Setenv("EVENER_LOGIN_HEADLESS", "0")
	// No directory on PATH holds a browser launcher, so the real opener fails
	// without starting anything.
	t.Setenv("PATH", t.TempDir())

	const authorizeURL = "https://auth.example.test/authorize"
	const redirect = "http://127.0.0.1:1455/auth/callback?code=c&state=s"
	old := openAILoginAction
	t.Cleanup(func() { openAILoginAction = old })
	var pasted string
	openAILoginAction = func(ctx context.Context, _, _ string, open func(string) error, read func(context.Context) (string, error)) (authopenai.AuthStatus, error) {
		if err := open(authorizeURL); err != nil {
			t.Errorf("a failed browser launch must not fail the login: %v", err)
		}
		var err error
		pasted, err = read(ctx)
		return authopenai.AuthStatus{SignedIn: true, Source: authopenai.AuthSourceOAuth}, err
	}

	var stdout, stderr bytes.Buffer
	if err := runOpenAILogin([]string{"--no-device", "--state-dir", t.TempDir()}, strings.NewReader(" "+redirect+" \n"), &stdout, &stderr); err != nil {
		t.Fatalf("login: %v", err)
	}
	if !hasField(stdout.String(), "url="+authorizeURL) {
		t.Fatalf("stdout = %q, want the authorize URL", stdout.String())
	}
	if !strings.Contains(stderr.String(), "browser_open_error=") {
		t.Fatalf("stderr = %q, want the browser_open_error field", stderr.String())
	}
	if pasted != redirect {
		t.Fatalf("redirect read = %q, want %q", pasted, redirect)
	}
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

func TestMakeRedirectURLReaderReturnsWhatWasPasted(t *testing.T) {
	errRead := errors.New("read failed")
	if _, err := makeRedirectURLReader(failingReader{errRead}, io.Discard)(context.Background()); !errors.Is(err, errRead) {
		t.Fatalf("read failure = %v, want the reader's error", err)
	}
	// A paste that ends without a newline is still the answer.
	got, err := makeRedirectURLReader(strings.NewReader("  http://127.0.0.1:1455/cb?code=c  "), io.Discard)(context.Background())
	if err != nil || got != "http://127.0.0.1:1455/cb?code=c" {
		t.Fatalf("unterminated paste = %q, %v", got, err)
	}
	// Whitespace alone is no redirect.
	if _, err := makeRedirectURLReader(strings.NewReader("  \n"), io.Discard)(context.Background()); !errors.Is(err, errRedirectURLRequired) {
		t.Fatalf("blank paste error = %v, want errRedirectURLRequired", err)
	}
}

func TestChooseLoginModeMatrix(t *testing.T) {
	tests := []struct {
		device, browser bool
		headless        string
		wantMode        string
		wantReason      string
	}{
		{true, false, "0", "device", "forced"},
		{true, false, "1", "device", "forced"},
		{false, true, "0", "browser", "forced"},
		{false, true, "1", "browser", "forced"},
		{false, false, "1", "device", "auto_no_display"},
		{false, false, "0", "browser", "auto"},
	}
	for _, tc := range tests {
		t.Setenv("EVENER_LOGIN_HEADLESS", tc.headless)
		mode, reason := chooseLoginMode(tc.device, tc.browser)
		if mode != tc.wantMode || reason != tc.wantReason {
			t.Errorf("chooseLoginMode(device=%v, browser=%v) with headless=%s = (%q, %q), want (%q, %q)",
				tc.device, tc.browser, tc.headless, mode, reason, tc.wantMode, tc.wantReason)
		}
	}
}

func TestBrowserOpenCommandPerOperatingSystem(t *testing.T) {
	const url = "https://auth.example.test/authorize?a=1&b=2"
	tests := []struct {
		goos     string
		wantName string
		wantArgs []string
	}{
		{"darwin", "open", []string{url}},
		{"windows", "rundll32", []string{"url.dll,FileProtocolHandler", url}},
		{"linux", "xdg-open", []string{url}},
		{"freebsd", "xdg-open", []string{url}},
	}
	for _, tc := range tests {
		name, args := browserOpenCommand(tc.goos, url)
		if name != tc.wantName || !slices.Equal(args, tc.wantArgs) {
			t.Errorf("browserOpenCommand(%q) = %q %q, want %q %q", tc.goos, name, args, tc.wantName, tc.wantArgs)
		}
	}
}
