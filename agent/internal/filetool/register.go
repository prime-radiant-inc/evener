package filetool

import (
	"context"
	"fmt"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
)

// Tracker records the file reads and changes a handler makes, so the owner
// can resolve paths and serialize access to its file history. PatchFileState
// compares a path's current on-disk stamp against the owner's last recorded
// read or write.
type Tracker struct {
	TrackRead              func(path string)
	TrackChange            func(path string, deleted bool)
	PatchFileState         func(path string) tool.PatchFileState
	ReadBeforeWriteWarning func(path string) string
}

// RecordChange records a change to path. A tracker with no change recorder
// but a read recorder records the change as a read, so a session's file
// history still learns the file was touched.
func (t Tracker) RecordChange(path string, deleted bool) {
	if t.TrackChange != nil {
		t.TrackChange(path, deleted)
	} else if !deleted && t.TrackRead != nil {
		t.TrackRead(path)
	}
}

// FileState reports path's change state against the owner's recorded
// stamps, or unknown when the owner records none.
func (t Tracker) FileState(path string) tool.PatchFileState {
	if t.PatchFileState != nil {
		return t.PatchFileState(path)
	}
	return tool.PatchFileStateUnknown
}

// Register is the tool registration seam: Registry.Register, or the owner's
// test seam that fails a registration to exercise first-error propagation.
type Register func(*tool.Registry, tool.RegisteredTool) error

// Core is what read_file, write_file and edit_file need from the owner.
type Core struct {
	// Tracker records the handler's reads and changes.
	Tracker Tracker
	// AdvertisedBundledFile returns one raw embedded file under a bundled
	// skill directory the launch prompt advertised to this session, so a
	// read_file-only delegate can follow the prompt's read_file pointer for a
	// bundled skill. Nil when the session advertises none.
	AdvertisedBundledFile func(source string) ([]byte, bool)
}

// RegisterCore registers read_file, write_file and edit_file and returns the
// first registration failure.
func RegisterCore(reg *tool.Registry, register Register, core Core) error {
	// read_file
	if err := register(reg, tool.RegisteredTool{
		Definition: tool.DefReadFile(), ReadOnly: true,
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			// The launch prompt may point a delegate at a bundled file by its
			// bundled:// source. That source is not a workspace path, so
			// resolve exactly the advertised skill file from the embedded tree.
			if core.AdvertisedBundledFile != nil {
				if data, ok := core.AdvertisedBundledFile(fmt.Sprint(args["file_path"])); ok {
					return ReadWith(ctx, args, core.Tracker, func(displayPath string, offset, limit *int) (string, execenv.ReadFileMeta, error) {
						return execenv.RenderTextReadRich(displayPath, data, offset, limit)
					})
				}
			}
			return Read(ctx, env, args, core.Tracker)
		},
	}); err != nil {
		return err
	}

	// write_file
	if err := register(reg, tool.RegisteredTool{
		Definition: tool.DefWriteFile(),
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return Write(ctx, env, args, core.Tracker)
		},
	}); err != nil {
		return err
	}

	// edit_file
	if err := register(reg, tool.RegisteredTool{
		Definition: tool.DefEditFile(),
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return Edit(ctx, env, args, core.Tracker)
		},
	}); err != nil {
		return err
	}

	return nil
}

// Listing is what list_dir, grep, glob and apply_patch need from the owner.
type Listing struct {
	// Tracker records apply_patch's effects and supplies the mismatch file
	// state.
	Tracker Tracker
	// ProviderVisibleToolName reports, at execution time, the name the model
	// knows list_dir by, so the pagination footer names the tool the model
	// can call. The owner resolves it under its own lock; an empty result
	// leaves the canonical name.
	ProviderVisibleToolName func() string
}

// providerVisibleListDirName is the name the model knows list_dir by, or ""
// when the owner supplied no lookup, which leaves the canonical name.
func (l Listing) providerVisibleListDirName() string {
	if l.ProviderVisibleToolName == nil {
		return ""
	}
	return l.ProviderVisibleToolName()
}

// RegisterListing registers list_dir, grep, glob and apply_patch and returns the
// first registration failure.
func RegisterListing(reg *tool.Registry, register Register, listing Listing) error {
	// list_dir (Gemini-aligned)
	if err := register(reg, tool.RegisteredTool{
		Definition: tool.DefListDir(), ReadOnly: true,
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return ListDir(ctx, env, args, listing.providerVisibleListDirName())
		},
	}); err != nil {
		return err
	}

	// grep
	if err := register(reg, tool.RegisteredTool{
		Definition: tool.DefGrep(), ReadOnly: true,
		Exec: Grep,
	}); err != nil {
		return err
	}

	// glob
	if err := register(reg, tool.RegisteredTool{
		Definition: tool.DefGlob(), ReadOnly: true,
		Exec: Glob,
	}); err != nil {
		return err
	}

	// apply_patch (OpenAI-specific; best-effort implementation lives in this repo)
	if err := register(reg, tool.RegisteredTool{
		Definition: tool.DefApplyPatch(),
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return ApplyPatch(ctx, env, args, listing.Tracker)
		},
	}); err != nil {
		return err
	}

	return nil
}
