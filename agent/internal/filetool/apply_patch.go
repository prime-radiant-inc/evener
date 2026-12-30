package filetool

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
)

// ApplyPatch applies an OpenAI-style patch through the environment's file
// mutator. A mismatch is annotated with the target's patch file state, which
// the owner derives from its recorded stamps, and reports the file as
// changed when this same patch already touched it. Every effect the patch
// produced is recorded as a change.
func ApplyPatch(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any, tracker Tracker) (any, error) {
	patch := fmt.Sprint(args["patch"])
	fm, ok := env.(execenv.FileMutator)
	if !ok {
		return "", errors.New("apply_patch: execution environment does not support file mutation")
	}
	out, effects, err := tool.ApplyPatch(ctx, fm, patch)
	if mismatch, ok := errors.AsType[*tool.PatchMismatchError](err); ok && mismatch.Path != "" {
		mismatch.FileState = tracker.FileState(mismatch.Path)
		target := ResolvePathIn(env, mismatch.Path)
		if slices.ContainsFunc(effects, func(e tool.PatchEffect) bool { return ResolvePathIn(env, e.Path) == target }) {
			mismatch.FileState = tool.PatchFileStateChanged
		}
	}
	for _, e := range effects {
		tracker.RecordChange(e.Path, e.Deleted)
	}
	return out, err
}
