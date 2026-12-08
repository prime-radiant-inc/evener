package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"primeradiant.com/evener/agent/schema"
)

// mcpMemoryAuditName is the per-session journal beside the session state. It
// records every memory mutation the MCP surface authors, distinct from the
// native session's own-write baseline.
const mcpMemoryAuditName = "mcp-memory-audit.jsonl"

// mcpMemoryAuditAttempt durably appends the fail-closed attempt record for one
// mutation and returns the journal path its result record goes to. A failed
// append returns the error the caller answers as a tool-level refusal, so a
// mutation never runs without its attempt on record.
func (s *acpMCPService) mcpMemoryAuditAttempt(operation, scope, page string) (string, error) {
	dir, err := schema.SessionDir(s.stateDir, s.sessionID)
	if err != nil {
		return "", fmt.Errorf("memory %s: resolve session directory: %w", operation, err)
	}
	journal := filepath.Join(dir, mcpMemoryAuditName)
	record := map[string]any{
		"phase":      "attempt",
		"operation":  operation,
		"scope":      scope,
		"path":       page,
		"session_id": s.sessionID,
		"time":       time.Now().UTC().Format(time.RFC3339Nano),
	}
	if err := appendMCPMemoryAuditRecord(journal, record); err != nil {
		return "", fmt.Errorf("memory %s: append audit attempt: %w", operation, err)
	}
	return journal, nil
}

// mcpMemoryAuditResult appends the result record after a committed mutation.
// The append is best-effort: the mutation already happened, so a failed append
// neither undoes it nor changes the tool's answer.
func mcpMemoryAuditResult(journal, operation, page, outcome string) {
	record := map[string]any{
		"phase":     "result",
		"operation": operation,
		"path":      page,
		"outcome":   outcome,
	}
	_ = appendMCPMemoryAuditRecord(journal, record)
}

// appendMCPMemoryAuditRecord appends one JSON record and syncs it before
// returning. The journal is opened per call, never held: a path that stops
// being appendable fails this call instead of writing through a cached handle.
func appendMCPMemoryAuditRecord(path string, record map[string]any) error {
	line, err := json.Marshal(record)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	if _, err := file.Write(append(line, '\n')); err != nil {
		return err
	}
	return file.Sync()
}
