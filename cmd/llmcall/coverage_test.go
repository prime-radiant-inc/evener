package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
)

func clientWith(resp llm.Response, err error) *llm.Client {
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "fake", resp: resp, err: err})
	return c
}

func TestLLMCallProfilesAndOptions(t *testing.T) {
	originalNewClient := newLLMClient
	t.Cleanup(func() { newLLMClient = originalNewClient })
	newLLMClient = func() (*llm.Client, error) { return llm.NewClient(), nil }
	var out, errOut bytes.Buffer
	cpu := filepath.Join(t.TempDir(), "cpu.pprof")
	trace := filepath.Join(t.TempDir(), "trace.out")
	// Provider lookup will fail after both profilers have started and deferred stops run.
	err := llmcallMain([]string{"--provider", "missing", "--model", "m", "--cpu-profile", cpu, "--trace", trace, "--timeout", "1s", "p"}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), `unknown instance "missing"`) {
		t.Fatalf("provider failure = %v, want missing-provider error", err)
	}
	for _, p := range []string{cpu, trace} {
		if info, e := os.Stat(p); e != nil || info.Size() == 0 {
			t.Errorf("profile %s info=%v err=%v", p, info, e)
		}
	}
	missing := filepath.Join(t.TempDir(), "missing", "profile")
	if err := llmcallMain([]string{"--cpu-profile", missing, "p"}, &out, &errOut); err == nil {
		t.Fatal("cpu profile start")
	}
	if err := llmcallMain([]string{"--trace", missing, "p"}, &out, &errOut); err == nil {
		t.Fatal("trace start")
	}
}

func TestLLMCallMainExit(t *testing.T) {
	oldEntry, oldExit, oldArgs := llmcallEntry, osExit, os.Args
	t.Cleanup(func() { llmcallEntry, osExit, os.Args = oldEntry, oldExit, oldArgs })
	llmcallEntry = func([]string, io.Writer, io.Writer) error { return errors.New("x") }
	got := -1
	osExit = func(c int) { got = c }
	os.Args = []string{"llmcall"}
	main()
	if got != 1 {
		t.Fatalf("exit=%d", got)
	}
}
