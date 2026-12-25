package sandbox

import (
	"slices"
	"testing"
)

func TestIsSecretEnvName(t *testing.T) {
	secret := []string{
		"OPENAI_API_KEY", "openai_api_key", "ANTHROPIC_API_KEY", "OPENAI_API_KEYS", "API_KEY2",
		"AWS_SECRET_ACCESS_KEY", "MY_SECRET", "CLIENT_SECRET", "DB_PASSWORD", "PGPASSWORD",
		"AWS_CREDENTIAL_FILE", "GOOGLE_APPLICATION_CREDENTIALS",
		"GITHUB_TOKEN", "GH_TOKEN2", "NGROK_AUTHTOKEN", "npm_config_//registry.npmjs.org/:_authToken",
		"TOKENIZER_TOKEN",
	}
	for _, name := range secret {
		if !IsSecretEnvName(name) {
			t.Errorf("IsSecretEnvName(%q) = false, want true", name)
		}
	}
	safe := []string{"PATH", "HOME", "TERM", "LANG", "GOCACHE", "TMPDIR", "EDITOR"}
	for _, name := range safe {
		if IsSecretEnvName(name) {
			t.Errorf("IsSecretEnvName(%q) = true, want false", name)
		}
	}
}

// TestScrubSecretEnvKeepsWhatRealToolsNeed: a developer's ordinary shell
// environment survives the scrub whole, including variables a project's own
// commands read (DB_PASS, AZURE_STORAGE_KEY), TOKENIZERS_PARALLELISM, git's
// GIT_CONFIG_COUNT/KEY_n/VALUE_n config triple (git refuses to run when a key is
// missing), and the ssh-agent handle and askpass helpers that git needs outside
// the sandbox.
func TestScrubSecretEnvKeepsWhatRealToolsNeed(t *testing.T) {
	env := []string{
		"PATH=/opt/homebrew/bin:/usr/bin:/bin", "MANPATH=/usr/share/man", "INFOPATH=/usr/share/info",
		"PKG_CONFIG_PATH=/usr/lib/pkgconfig", "LD_LIBRARY_PATH=/opt/lib", "DYLD_FALLBACK_LIBRARY_PATH=/opt/lib",
		"HOME=/Users/dev", "USER=dev", "LOGNAME=dev", "SHELL=/bin/zsh", "PWD=/Users/dev/src", "OLDPWD=/Users/dev",
		"TERM=xterm-256color", "COLORTERM=truecolor", "TERM_PROGRAM=iTerm.app", "LANG=en_US.UTF-8", "LC_ALL=en_US.UTF-8",
		"TMPDIR=/var/folders/xy/T/", "EDITOR=vim", "PAGER=less", "DISPLAY=:0", "XDG_CONFIG_HOME=/Users/dev/.config",
		"GOPATH=/Users/dev/go", "GOROOT=/usr/local/go", "GOPRIVATE=example.com/*", "GOFLAGS=-mod=mod",
		"GOMODCACHE=/Users/dev/go/pkg/mod", "CARGO_HOME=/Users/dev/.cargo", "RUSTUP_HOME=/Users/dev/.rustup",
		"NVM_DIR=/Users/dev/.nvm", "PYENV_ROOT=/Users/dev/.pyenv", "VIRTUAL_ENV=/Users/dev/src/.venv",
		"JAVA_HOME=/opt/jdk", "HOMEBREW_PREFIX=/opt/homebrew", "SSH_AUTH_SOCK=/tmp/agent.sock", "SSH_AGENT_PID=42",
		"GPG_TTY=/dev/ttys001", "GIT_ASKPASS=/usr/libexec/git-askpass", "SSH_ASKPASS=/usr/bin/ssh-askpass",
		"TOKENIZERS_PARALLELISM=false", "KEYCHAIN_PATH=/Users/dev/Library/Keychains", "KEYTIMEOUT=1",
		"MONKEY=banana", "XKB_DEFAULT_KEYMAP=us",
		"DB_PASS=dev", "DB_PASSWD=dev", "AZURE_STORAGE_KEY=dev", "SSH_PRIVATE_KEY=dev", "GITHUB_PAT=dev",
		"AWS_ACCESS_KEY_ID=dev", "SIGNING_KEYS=dev", "WATSONX_AI_APIKEY=dev",
		"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=safe.directory", "GIT_CONFIG_VALUE_0=*",
		"GIT_CONFIG_KEY_1=core.quotepath", "GIT_CONFIG_VALUE_1=false", "SECURITYSESSIONID=186a6", "__CF_USER_TEXT_ENCODING=0x1F5:0x0:0x0",
	}
	if got := ScrubSecretEnv(env); !slices.Equal(got, env) {
		t.Errorf("ScrubSecretEnv dropped %v from an ordinary developer environment", droppedEntries(env, got))
	}
}

// droppedEntries lists the entries of in that out no longer carries.
func droppedEntries(in, out []string) []string {
	var dropped []string
	for _, kv := range in {
		if !slices.Contains(out, kv) {
			dropped = append(dropped, kv)
		}
	}
	return dropped
}

func TestScrubSecretEnv(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"OPENAI_API_KEY=sk-leak",
		"HOME=/fixture-home/u",
		"MY_SECRET=nope",
		"MALFORMED_NO_EQUALS",
	}
	got := ScrubSecretEnv(in)
	want := []string{"PATH=/usr/bin", "HOME=/fixture-home/u", "MALFORMED_NO_EQUALS"}
	if !slices.Equal(got, want) {
		t.Errorf("ScrubSecretEnv(%v) = %v, want %v", in, got, want)
	}
	// The input slice must not be mutated.
	if len(in) != 5 || in[1] != "OPENAI_API_KEY=sk-leak" {
		t.Errorf("ScrubSecretEnv mutated its input: %v", in)
	}
}
