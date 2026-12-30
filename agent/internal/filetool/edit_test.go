package filetool

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent/execenv"
)

// minimalNoBatchEnv is an environment without a batch editor whose
// single-edit entry records what it was asked.
type minimalNoBatchEnv struct {
	execenv.ExecutionEnvironment
	editCalls int
	lastPath  string
	lastOld   string
	lastNew   string
	lastAll   bool
}

func (e *minimalNoBatchEnv) EditFile(path, oldString, newString string, replaceAll bool) (string, error) {
	e.editCalls++
	e.lastPath = path
	e.lastOld = oldString
	e.lastNew = newString
	e.lastAll = replaceAll
	return "single-edit-ok", nil
}

// minimalCtxNoBatchEnv is an environment without a batch editor whose
// ctx-carrying single-edit entry records the call; its ctx-less entry must
// never be reached.
type minimalCtxNoBatchEnv struct {
	execenv.ExecutionEnvironment
	ctxCalls int
}

func (e *minimalCtxNoBatchEnv) ReadFileCtx(context.Context, string, *int, *int) (string, error) {
	return "", nil
}

func (e *minimalCtxNoBatchEnv) EditFileCtx(_ context.Context, path, oldString, newString string, replaceAll bool) (string, error) {
	e.ctxCalls++
	return "ctx-single-edit-ok:" + path + ":" + oldString + "->" + newString, nil
}

func (e *minimalCtxNoBatchEnv) EditFile(string, string, string, bool) (string, error) {
	panic("EditFile must not be called when EditFileCtx is available")
}

func TestEditFile_FallbackWithoutBatchFileEditor(t *testing.T) {
	t.Parallel()

	t.Run("1-edit falls back to EditFile", func(t *testing.T) {
		env := &minimalNoBatchEnv{}
		args := map[string]any{
			"file_path": "a.txt",
			"edits":     []any{map[string]any{"old_string": "old", "new_string": "new", "replace_all": true}},
		}
		out, err := Edit(context.Background(), env, args, nopTracker())
		if err != nil {
			t.Fatalf("Edit: %v", err)
		}
		if out != "single-edit-ok" || env.editCalls != 1 || env.lastPath != "a.txt" || env.lastOld != "old" || env.lastNew != "new" || !env.lastAll {
			t.Fatalf("unexpected fallback result out=%v env=%+v", out, env)
		}
	})

	t.Run("1-edit falls back to EditFileCtx when ContextualFileReader", func(t *testing.T) {
		env := &minimalCtxNoBatchEnv{}
		args := map[string]any{
			"file_path": "b.txt",
			"edits":     []any{map[string]any{"old_string": "x", "new_string": "y"}},
		}
		out, err := Edit(context.Background(), env, args, nopTracker())
		if err != nil {
			t.Fatalf("Edit: %v", err)
		}
		if env.ctxCalls != 1 || out != "ctx-single-edit-ok:b.txt:x->y" {
			t.Fatalf("unexpected ctx fallback out=%v calls=%d", out, env.ctxCalls)
		}
	})

	t.Run("multi-edit errors without calling EditFile", func(t *testing.T) {
		env := &minimalNoBatchEnv{}
		args := map[string]any{
			"file_path": "a.txt",
			"edits": []any{
				map[string]any{"old_string": "a", "new_string": "b"},
				map[string]any{"old_string": "c", "new_string": "d"},
			},
		}
		_, err := Edit(context.Background(), env, args, nopTracker())
		if err == nil {
			t.Fatal("expected error for multi-edit without BatchFileEditor")
		}
		if env.editCalls != 0 {
			t.Fatalf("EditFile was called %d times on unsupported multi-edit", env.editCalls)
		}
	})
}
