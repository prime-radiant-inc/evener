package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"primeradiant.com/evener/agent/internal/atif"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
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
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return fmt.Errorf("create output dir: %w", err)
	}
	if err := os.WriteFile(outPath, data, 0o644); err != nil {
		return fmt.Errorf("write ATIF: %w", err)
	}
	return nil
}
