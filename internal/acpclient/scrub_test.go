package acpclient

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"
)

// openScrubbed opens cmd expecting a failed launch, with secrets handed to Open.
func openScrubbed(t *testing.T, mode string, env []string, secrets map[string]string, servers []acp.McpServer) *LaunchError {
	t.Helper()
	cmd := command(t, mode)
	cmd.Env = append(cmd.Env, env...)
	s, err := Open(deadline(t), cmd, cmd.Dir, "", servers, nil, secrets)
	if err == nil {
		_ = s.Close()
		t.Fatal("opened a session that should have failed")
	}
	return asLaunchError(t, err)
}

func asLaunchError(t *testing.T, err error) *LaunchError {
	t.Helper()
	var le *LaunchError
	if !errors.As(err, &le) {
		t.Fatalf("failure is not a *LaunchError: %v", err)
	}
	return le
}

func TestScrubReplacesHandedSecrets(t *testing.T) {
	const envSecret, argSecret, grantSecret = "env-secret-0123", "arg-secret-0123", "grant-canary-0123"
	cmd := command(t, "echo-secrets")
	cmd.Args = append(cmd.Args, "first", argSecret)
	cmd.Env = append(cmd.Env, "EVENER_TEST_SECRET="+envSecret)
	servers := []acp.McpServer{{Stdio: &acp.McpServerStdio{Name: "grants", Command: "grants", Args: []string{}, Env: []acp.EnvVariable{{Name: "GRANT", Value: grantSecret}}}}}
	secrets := map[string]string{envSecret: "$EVENER_TEST_SECRET", argSecret: "<arg 1>"}
	_, err := Open(deadline(t), cmd, cmd.Dir, "", servers, nil, secrets)
	le := asLaunchError(t, err)
	for _, raw := range []string{envSecret, argSecret, grantSecret} {
		if strings.Contains(le.Stderr, raw) {
			t.Fatalf("stderr holds %q: %q", raw, le.Stderr)
		}
	}
	for _, placeholder := range []string{"$EVENER_TEST_SECRET", "<arg 1>", "$GRANT"} {
		if !strings.Contains(le.Stderr, placeholder) {
			t.Fatalf("stderr lacks %q: %q", placeholder, le.Stderr)
		}
	}
	if secrets[grantSecret] != "" {
		t.Fatal("Open changed the caller's secrets map")
	}
}

func TestScrubLeavesShortValues(t *testing.T) {
	le := openScrubbed(t, "stderr-env", []string{"EVENER_ACP_TEST_STDERR=short-5 12345\n"}, map[string]string{"12345": "$SHORT"}, nil)
	if !strings.Contains(le.Stderr, "12345") || strings.Contains(le.Stderr, "$SHORT") {
		t.Fatalf("stderr %q", le.Stderr)
	}
}

func TestScrubLongestValueFirst(t *testing.T) {
	le := openScrubbed(t, "stderr-env", []string{"EVENER_ACP_TEST_STDERR=abcdefghij\n"}, map[string]string{"abcdefgh": "$A", "abcdefghij": "$B"}, nil)
	if !strings.Contains(le.Stderr, "$B") || strings.Contains(le.Stderr, "$A") {
		t.Fatalf("stderr %q", le.Stderr)
	}
}

func TestScrubStripsEscapesAndForcesUTF8(t *testing.T) {
	le := openScrubbed(t, "stderr-env", []string{"EVENER_ACP_TEST_STDERR=\x1b[31mred\x1b[0m\xff\x1b]0;title\x07\x01\n"}, nil, nil)
	if strings.ContainsAny(le.Stderr, "\x1b\x07\x01") || !utf8.ValidString(le.Stderr) || !strings.Contains(le.Stderr, "red") || strings.Contains(le.Stderr, "title") {
		t.Fatalf("stderr %q", le.Stderr)
	}
}

func TestWrappedTailStartsAfterFirstNewline(t *testing.T) {
	const secret = "wrapped-secret-0123"
	// The 16 KiB tail begins 4096 bytes in, inside the secret.
	stream := strings.Repeat("a", 4091) + secret + "\n" +
		strings.Repeat(strings.Repeat("b", 99)+"\n", 163) + strings.Repeat("c", 68) + "\n"
	if len(stream) != 20<<10 {
		t.Fatalf("stream is %d bytes", len(stream))
	}
	le := openScrubbed(t, "stderr-env", []string{"EVENER_ACP_TEST_STDERR=" + stream}, map[string]string{secret: "$WRAPPED"}, nil)
	for n := 4; n <= len(secret); n++ {
		if strings.Contains(le.Stderr, secret[len(secret)-n:]) {
			t.Fatalf("stderr holds a %d byte suffix of the secret", n)
		}
	}
	if !strings.HasPrefix(le.Stderr, "b") {
		t.Fatalf("stderr starts %q", le.Stderr[:10])
	}
}

func TestPeerErrorIsScrubbed(t *testing.T) {
	const secret = "peer-secret-0123"
	cmd := command(t, "reject:session/new")
	rejectWith(cmd, "-32603")
	cmd.Env = append(cmd.Env, "EVENER_ACP_TEST_MESSAGE=leaked "+secret)
	_, err := Open(deadline(t), cmd, cmd.Dir, "", nil, nil, map[string]string{secret: "$PEER"})
	le := asLaunchError(t, err)
	if le.Peer == nil || strings.Contains(le.Peer.Message, secret) || !strings.Contains(le.Peer.Message, "$PEER") {
		t.Fatalf("peer %+v", le.Peer)
	}
}

func TestPeerErrorMessageIsCapped(t *testing.T) {
	// Each 3-byte rune straddles the cap.
	cmd := command(t, "reject:session/new")
	rejectWith(cmd, "-32603")
	cmd.Env = append(cmd.Env, "EVENER_ACP_TEST_MESSAGE="+strings.Repeat("€", maxPeerErrorData))
	_, err := Open(deadline(t), cmd, cmd.Dir, "", nil, nil, nil)
	le := asLaunchError(t, err)
	if le.Peer == nil || len(le.Peer.Message) == 0 || len(le.Peer.Message) > maxPeerErrorData || !utf8.ValidString(le.Peer.Message) {
		t.Fatalf("message is %d bytes", len(le.Peer.Message))
	}
}

func TestScrubJSONKeepsValidJSONAndScrubsEscapedValues(t *testing.T) {
	secrets := map[string]string{`quote"secret-0123`: "$Q"}
	got := scrubJSON([]byte(`{"a":["x quote\"secret-0123 y",1],"b":null}`), secrets)
	if got == nil || strings.Contains(string(got), "secret-0123") {
		t.Fatalf("data %s", got)
	}
	if scrubJSON([]byte(`{"a":`), secrets) != nil {
		t.Fatal("kept a document that does not parse")
	}
}

func TestInitializeIdentityIsScrubbedAndCapped(t *testing.T) {
	const secret = "agent-secret-0123"
	// Each 3-byte rune straddles the 256-byte cap.
	name := "\x1b[31m" + secret + "\x01" + strings.Repeat("\u20ac", 200)
	cmd := command(t, "reject:session/new")
	rejectWith(cmd, "-32603")
	cmd.Env = append(cmd.Env, "EVENER_ACP_TEST_AGENT_NAME="+name)
	_, err := Open(deadline(t), cmd, cmd.Dir, "", nil, nil, map[string]string{secret: "$AGENT"})
	le := asLaunchError(t, err)
	if strings.ContainsAny(le.InitializeName, "\x1b\x01") || strings.Contains(le.InitializeName, secret) || !strings.HasPrefix(le.InitializeName, "$AGENT") {
		t.Fatalf("name %q", le.InitializeName)
	}
	if len(le.InitializeName) > maxIdentityLen || !utf8.ValidString(le.InitializeName) {
		t.Fatalf("name is %d bytes, valid utf8 %v", len(le.InitializeName), utf8.ValidString(le.InitializeName))
	}
}
