package agent

// Durable materialization of user-input attachments into the session scratch.
// Pasted images reach the model as inline ContentImage parts, but a file that
// will not fit in context — a PDF, a CSV, a log, an oversized image — is only
// useful if its bytes exist somewhere the model can read again. Every accepted
// attachment is written under <scratchDir>/uploads/ so the model's file tools
// and shell commands reach it in every sandbox mode, and the recorded user
// message names a stable, re-readable path.

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/attachments"
)

// persistInputImages materializes each image's bytes under the session
// scratch's uploads directory and returns copies of the attachments carrying
// their on-disk Path. Sessions without a state directory (library/test shape)
// get their input back untouched, and a write failure degrades the same way:
// the image still rides the turn inline and its Path stays empty, so nothing
// is announced that a reader could not fetch. Each failure is reported as a
// warning on the general channel — firing the Notification hook like every
// other session file I/O failure — instead of failing the turn. A stored path
// the session's own file tools cannot read also stays unannounced: the file is
// still written for unrestricted readers, but the note promising a read_file
// must only name a path the model can actually fetch.
func (s *Session) persistInputImages(images []ImageAttachment) []ImageAttachment {
	if s == nil || len(images) == 0 || s.stateDir == "" {
		return images
	}
	out := slices.Clone(images)
	// The note promises read_file; a session whose registry does not carry the
	// tool (role toolsets are plugin-configurable) must not hear that promise.
	// The stored bytes are for later readers regardless.
	announceStoredPath := s.reg.Get("read_file") != nil
	uploadsDir, createdScratch, err := s.ensureUploadsDir()
	if err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("persist input attachments: %v", err)})
		return out
	}
	if createdScratch {
		// The session metadata that names the scratch must land before a turn
		// references a path inside it. A failed save degrades like a failed
		// write: the image still rides the turn inline, with a warning.
		if saveErr := s.saveMeta(); saveErr != nil {
			s.emit(events.WarningData{Message: fmt.Sprintf("persist session scratch: %v", saveErr)})
			return out
		}
	}
	for i := range out {
		if out[i].Path != "" {
			continue // already persisted by an earlier build of the same input
		}
		path, name, err := attachments.StoreImage(uploadsDir, out[i].Data, out[i].Name, out[i].MediaType)
		if err != nil {
			s.emit(events.WarningData{Message: fmt.Sprintf("persist input attachment %q: %v", name, err)})
			continue
		}
		if !announceStoredPath || !s.fileToolsCanRead(path) {
			continue
		}
		out[i].Path = path
	}
	return out
}

// ensureUploadsDir returns the session's uploads directory, provisioning the
// session scratch first when needed, and reports whether this call provisioned
// the scratch. It creates uploads/ 0700 and verifies the leaf is a real
// directory: MkdirAll's Stat follows a symlink planted there, so without the
// check a link would succeed and be written through.
//
// The directory's first use in this session sweeps leftover staging files: the
// tree can have been reopened after a crash. The sweep runs under
// uploadsInitMu and completes before any caller receives the directory, so a
// file another caller staged in that window is never mistaken for a leftover.
func (s *Session) ensureUploadsDir() (uploadsDir string, createdScratch bool, err error) {
	le, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		return "", false, errors.New("attachment materialization requires a local execution environment")
	}
	scratch, created, err := le.EnsureSessionScratch()
	if err != nil {
		return "", false, err
	}
	if scratch == "" {
		return "", false, errors.New("attachment materialization requires a session scratch directory")
	}
	s.uploadsInitMu.Lock()
	defer s.uploadsInitMu.Unlock()
	uploadsRoot, err := attachments.Open(scratch)
	if err != nil {
		return "", created, err
	}
	defer func() { _ = uploadsRoot.Close() }()
	if !s.uploadsSweepDone {
		s.uploadsSweepDone = true
		if s.uploadsSweepHook != nil {
			s.uploadsSweepHook()
		}
		attachments.Sweep(uploadsRoot)
	}
	return filepath.Clean(uploadsRoot.Name()), created, nil
}

// fileToolsCanRead reports whether the session's in-process file tools — the
// layer read_file runs under — may read path, so the attachment note only
// promises what a tool call can fetch. An unconfined session (no sandbox
// policy, or an environment other than the local one) reads with plain os.
//
// The resolved policy alone does not know the session scratch, which is
// provisioned after resolution; folding it in with WithSessionScratch is what
// makes a path under $EVENER_SCRATCH_DIR/uploads/ readable in restricted and
// read-only sandboxes, as LocalExecutionEnvironment.sandbox() does for the live
// file-tool layer. That layer also grants the session temp directory, which
// holds no uploads and is left out here. persistInputImages always runs without s.mu held,
// so taking the lock here via currentEnv is safe.
func (s *Session) fileToolsCanRead(path string) bool {
	le, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok || le.Sandbox == nil {
		return true
	}
	policy := *le.Sandbox
	if scratch := le.SessionScratchDir(); scratch != "" {
		policy = policy.WithSessionScratch(scratch)
	}
	return policy.FileToolCanRead(path)
}
