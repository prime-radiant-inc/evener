package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/envvars"
)

func TestCliProbeArgsHermeticDisablesMemoryByDefault(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/custom/operator/state")

	hermeticCfg := runConfig{model: "openai/m", reasoningEffort: "low", maxRounds: 1}
	probe := probeFile{Prompt: "p"}
	res := probeResult{WorkDir: "/work", StateDir: "/state"}

	args, err := cliProbeArgs(hermeticCfg, probe, res)
	if err != nil {
		t.Fatalf("cliProbeArgs(hermetic): %v", err)
	}
	if !slices.Contains(args, "--disable-memory") {
		t.Fatalf("hermetic cliProbeArgs = %v, want --disable-memory", args)
	}

	// Preserving XDG_STATE_HOME keeps OAuth credentials under $XDG_STATE_HOME/evener/auth intact.
	cmd, err := cliProbeCommand(context.Background(), hermeticCfg, probe, res)
	if err != nil {
		t.Fatalf("cliProbeCommand(hermetic): %v", err)
	}
	if !slices.Contains(cmd.Env, "XDG_STATE_HOME=/custom/operator/state") {
		t.Fatalf("hermetic cliProbeCommand dropped or rewrote XDG_STATE_HOME: env=%v", cmd.Env)
	}

	inheritCfg := hermeticCfg
	inheritCfg.inheritOperatorEnv = true
	inheritArgs, err := cliProbeArgs(inheritCfg, probe, res)
	if err != nil {
		t.Fatalf("cliProbeArgs(inherit): %v", err)
	}
	if slices.Contains(inheritArgs, "--disable-memory") {
		t.Fatalf("inherit-operator-env cliProbeArgs = %v, want no --disable-memory", inheritArgs)
	}
}

func TestBuildLiveSessionConfigHermeticDisablesMemory(t *testing.T) {
	t.Parallel()
	hermetic := buildLiveSessionConfig(runConfig{maxRounds: 10}, "/state")
	if !hermetic.DisableMemory {
		t.Fatal("hermetic buildLiveSessionConfig must set DisableMemory=true")
	}
	inherit := buildLiveSessionConfig(runConfig{maxRounds: 10, inheritOperatorEnv: true}, "/state")
	if inherit.DisableMemory {
		t.Fatal("inherit-operator-env buildLiveSessionConfig must leave DisableMemory=false")
	}
}

func TestEvenerHelpListsDisableMemoryReadsHelp(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		help string
		want bool
	}{
		{"  --disable-memory   disable native memory for this session", true},
		{"  --enabled-plugins <value>   comma-separated plugin names", false},
		// A mention in another flag's description is not the flag itself.
		{"  --other <val>   see --disable-memory for details", false},
	} {
		got, err := evenerHelpFlags(fakeEvenerWithHelp(t, tc.help))
		if err != nil {
			t.Fatalf("help %q: %v", tc.help, err)
		}
		if got.disableMemory != tc.want {
			t.Errorf("help %q: disableMemory = %v, want %v", tc.help, got.disableMemory, tc.want)
		}
	}
}

func TestHermeticRunPassesDisableMemoryWhenSupportedAndOmitsForPreMemoryBinary(t *testing.T) {
	orig := evenerHermeticFlags
	t.Cleanup(func() { evenerHermeticFlags = orig })
	evenerHermeticFlags = evenerHelpFlags
	t.Setenv(envvars.EVENERNoUserSkills.Name, "1")

	makeRecordingEvener := func(help string, argsOut string) string {
		t.Helper()
		bin := filepath.Join(t.TempDir(), "rec-evener")
		script := "#!/bin/sh\n" +
			"if [ \"$1\" = \"--help\" ]; then\n" +
			"  printf '%s\\n' '" + help + "'\n" +
			"  exit 0\n" +
			"fi\n" +
			"printf '%s\\n' \"$@\" > '" + argsOut + "'\n" +
			"printf 'ok\\n'\n"
		mustWrite(t, bin, script)
		if err := os.Chmod(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		return bin
	}

	probes := filepath.Join(t.TempDir(), "probes")
	mustWrite(t, filepath.Join(probes, "probe.yaml"), "schema: 1\nid: local\nprompt: hello\nexpect:\n  final_contains: [ok]\n")

	for _, tc := range []struct {
		name              string
		help              string
		extraFlags        []string
		wantDisableMemory bool
	}{
		{
			name:              "modern_hermetic",
			help:              "  --enabled-plugins <value>\n  --disable-memory   disable native memory",
			wantDisableMemory: true,
		},
		{
			name:              "pre_memory_hermetic",
			help:              "  --enabled-plugins <value>",
			wantDisableMemory: false,
		},
		{
			name:              "modern_inherit_operator_env",
			help:              "  --enabled-plugins <value>\n  --disable-memory   disable native memory",
			extraFlags:        []string{"--inherit-operator-env"},
			wantDisableMemory: false,
		},
	} {
		argsFile := filepath.Join(t.TempDir(), tc.name+".args")
		bin := makeRecordingEvener(tc.help, argsFile)
		cliArgs := append([]string{
			"--model", "openai/gpt-5.4-mini",
			"--probes-dir", probes,
			"--out", filepath.Join(t.TempDir(), tc.name),
			"--evener-bin", bin,
		}, tc.extraFlags...)
		if err := runSuite(cliArgs); err != nil {
			t.Fatalf("%s runSuite: %v", tc.name, err)
		}
		data, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatalf("%s read args: %v", tc.name, err)
		}
		got := slices.Contains(strings.Split(strings.TrimSpace(string(data)), "\n"), "--disable-memory")
		if got != tc.wantDisableMemory {
			t.Errorf("%s: passed --disable-memory = %v, want %v; args:\n%s", tc.name, got, tc.wantDisableMemory, data)
		}
	}
}
