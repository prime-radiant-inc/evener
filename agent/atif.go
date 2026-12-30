package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/internal/atif"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/execsupport/fsatomic"
)

// exportATIF reads a transcript JSONL file, converts it to an ATIF v1.7
// trajectory, and writes the result to outPath.
func exportATIF(transcriptPath, outPath, providerHandleMode string) error {
	mode, err := atif.NormalizeProviderHandleMode(providerHandleMode)
	if err != nil {
		return err
	}
	transcriptData, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath, filepath.Dir(filepath.Dir(transcriptPath)))
	if err != nil {
		return fmt.Errorf("read transcript: %w", err)
	}
	opts := atif.Options{ProviderHandles: mode}
	if transcriptData.Header.SystemPrompt == "" {
		opts.LaunchSystemPrompt = schema.LaunchSystemPromptBesideTranscript(transcriptPath)
	}
	traj := atif.Convert(transcriptData.Header, transcriptData.Entries, opts)
	data, err := json.MarshalIndent(traj, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal ATIF: %w", err)
	}
	if strings.HasSuffix(strings.ToLower(filepath.Base(outPath)), schema.SessionTranscriptSuffix) {
		return fmt.Errorf("cannot export ATIF over a transcript: %s", outPath)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return fmt.Errorf("create output dir: %w", err)
	}
	perm := os.FileMode(0o644)
	if dst, err := os.Lstat(outPath); err == nil {
		if !dst.Mode().IsRegular() {
			return fmt.Errorf("ATIF output must be a regular file: %s", outPath)
		}
		// Rename checks the directory's permissions, not the saved trajectory's.
		probe, err := os.OpenFile(outPath, os.O_WRONLY|atifProbeFlags, 0)
		if err != nil {
			return fmt.Errorf("open ATIF output: %w", err)
		}
		opened, err := probe.Stat()
		if closeErr := probe.Close(); closeErr != nil {
			return closeErr
		}
		if err != nil {
			return err
		}
		if !os.SameFile(dst, opened) {
			return fmt.Errorf("ATIF output changed: %s", outPath)
		}
		perm = opened.Mode().Perm()
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect ATIF output: %w", err)
	}
	// Replace only the output name. Truncating its inode could destroy a
	// different session's history through a hard link or a swapped symlink.
	if err := fsatomic.WriteFS(afero.NewOsFs(), outPath, data, perm); err != nil {
		return fmt.Errorf("write ATIF: %w", err)
	}
	return nil
}
