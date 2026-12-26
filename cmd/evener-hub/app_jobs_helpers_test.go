package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
)

// persistedJobFixture describes one durable job for seedPastSessionWithJobs:
// a completed shell job in jobs.jsonl, plus — when output is non-empty — the
// job's output log at the default <jobs>/<id>.log path with output_bytes
// recorded to match (validatedOutputStatsForRecord rejects a terminal record
// whose output_bytes disagrees with the output file's size).
type persistedJobFixture struct {
	id          string
	description string
	command     string
	output      string
	background  bool
}

// seedPastSessionWithJobs builds a past-indexed session (project state dir +
// meta.json, mirroring seedPastSessionWithTasks in app_tasks_test.go). When
// jobs is non-nil, it also writes the session's durable jobs.jsonl as raw
// JSONL event lines in jobstore.Event's wire shape — the same hand-written
// fixture convention writeHistoricalJobLog (app_threadread_test.go) already
// uses, since cmd/evener-hub cannot import agent/internal/jobstore.
func seedPastSessionWithJobs(t *testing.T, jobs []persistedJobFixture) (hubcore.WebConfig, string, string) {
	t.Helper()
	now := time.Unix(1700000000, 0).UTC()
	idx, sessionID, stateDir := seedPastProjectState(t, "project-jobs", "", schema.SessionMeta{
		ProfileID: "openai", Model: "gpt-5",
		EnvInfo: schema.EnvironmentInfo{WorkingDir: "/tmp/project"}, CreatedAt: now, UpdatedAt: now,
	}, func(stateDir, sessionID string) {
		if jobs != nil {
			writePersistedJobsLog(t, stateDir, sessionID, now, jobs)
		}
	})
	return hubcore.WebConfig{Past: idx}, sessionID, stateDir
}

// writePersistedJobsLog writes one session's jobs.jsonl (job_started +
// job_finished per fixture entry, in order) and each fixture entry's output
// log. Seq is assigned in append order exactly as jobstore.Store.Append
// would, so the fold order the readers reconstruct matches a real store's.
func writePersistedJobsLog(t *testing.T, stateDir, sessionID string, now time.Time, jobs []persistedJobFixture) {
	t.Helper()
	dir := filepath.Join(stateDir, "sessions", sessionID)
	if err := os.MkdirAll(filepath.Join(dir, "jobs"), 0o755); err != nil {
		t.Fatal(err)
	}
	var lines []string
	seq := 0
	appendLine := func(v map[string]any) {
		seq++
		v["seq"] = seq
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(b))
	}
	for i, job := range jobs {
		started := now.Add(time.Duration(i) * time.Second).UTC().Format(time.RFC3339Nano)
		ended := now.Add(time.Duration(i)*time.Second + time.Millisecond*500).UTC().Format(time.RFC3339Nano)
		appendLine(map[string]any{
			"kind":                  "job_started",
			"ts":                    started,
			"job_id":                job.id,
			"type":                  "shell",
			"status":                "running",
			"description":           job.description,
			"command":               job.command,
			"owner_session_id":      sessionID,
			"visible_to_session_id": sessionID,
			"started_at":            started,
			"background":            job.background,
		})
		finished := map[string]any{
			"kind":     "job_finished",
			"ts":       ended,
			"job_id":   job.id,
			"status":   "completed",
			"reason":   "exit_zero",
			"ended_at": ended,
		}
		if job.output != "" {
			outPath := filepath.Join(dir, "jobs", job.id+".log")
			if err := os.WriteFile(outPath, []byte(job.output), 0o644); err != nil {
				t.Fatal(err)
			}
			finished["output_bytes"] = int64(len(job.output))
		}
		appendLine(finished)
	}
	if err := os.WriteFile(filepath.Join(dir, "jobs.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func seedPastSessionWithActivity(t *testing.T, childJobs int) (hubcore.WebConfig, string, string, string) {
	t.Helper()
	childID, err := identifier.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0).UTC()
	meta := schema.SessionMeta{
		ProfileID: "openai",
		Model:     "gpt-5",
		Name:      "Root",
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/tmp/project"},
		CreatedAt: now,
		UpdatedAt: now,
	}
	idx, rootID, stateDir := seedPastProjectState(t, "project-jobs", "", meta, func(stateDir, sessionID string) {
		childMeta := meta
		childMeta.ID, childMeta.Name = childID, "Child"
		if err := schema.SaveSessionMeta(stateDir, childMeta); err != nil {
			t.Fatal(err)
		}
		writePersistedDelegateCreated(t, stateDir, sessionID, childID, now)
		writePersistedActivityLog(t, stateDir, sessionID, now, []map[string]any{
			{
				"kind":                  "job_started",
				"ts":                    now.Add(3 * time.Second).Format(time.RFC3339Nano),
				"job_id":                "job_root_shell",
				"type":                  "shell",
				"background":            true,
				"status":                "running",
				"description":           "root shell",
				"command":               "make root",
				"owner_session_id":      sessionID,
				"visible_to_session_id": sessionID,
				"started_at":            now.Add(3 * time.Second).Format(time.RFC3339Nano),
			},
			{
				"kind":     "job_finished",
				"ts":       now.Add(4 * time.Second).Format(time.RFC3339Nano),
				"job_id":   "job_root_shell",
				"status":   "completed",
				"reason":   "exit_zero",
				"ended_at": now.Add(4 * time.Second).Format(time.RFC3339Nano),
			},
		})
		childEvents := make([]map[string]any, 0, childJobs*2)
		for i := range childJobs {
			started := now.Add(time.Duration(i+10) * time.Second)
			ended := started.Add(500 * time.Millisecond)
			jobID := fmt.Sprintf("job_child_%04d", i)
			startedText := started.Format(time.RFC3339Nano)
			endedText := ended.Format(time.RFC3339Nano)
			childEvents = append(childEvents,
				map[string]any{
					"kind":                  "job_started",
					"ts":                    startedText,
					"job_id":                jobID,
					"type":                  "shell",
					"background":            true,
					"status":                "running",
					"description":           fmt.Sprintf("child shell %d", i),
					"command":               fmt.Sprintf("echo child-%d", i),
					"owner_session_id":      childID,
					"visible_to_session_id": childID,
					"started_at":            startedText,
				},
				map[string]any{
					"kind":     "job_finished",
					"ts":       endedText,
					"job_id":   jobID,
					"status":   "completed",
					"reason":   "exit_zero",
					"ended_at": endedText,
				},
			)
		}
		writePersistedActivityLog(t, stateDir, childID, now, childEvents)
	})
	return hubcore.WebConfig{Past: idx}, rootID, childID, stateDir
}

// dispatchHubJobsRPC drives one request through the hub app server's real RPC
// router (app_rpc.go registerMiscHandlers) instead of calling hubJobsList/
// hubJobsOutput directly: registration, HandleTyped's params decode, the
// registered closure's forwarding, and the router's error surface. Params
// arrive as a raw JSON literal on purpose — marshaling a params struct would
// rename its keys in lockstep with the wire tags and prove nothing about the
// contract a webui client actually sends. HubStateRoot is pinned to a temp
// dir so the constructed server's controllers never reach for real hub state.
func dispatchHubJobsRPC(t *testing.T, cfg hubcore.WebConfig, sources *appsource.Registry, method, params string) (any, error) {
	t.Helper()
	cfg.HubStateRoot = t.TempDir()
	server := newHubAppServer(cfg, sources)
	return server.Router().Dispatch(context.Background(), appwire.Request{
		ID:     appwire.NewIntID(1),
		Method: method,
		Params: json.RawMessage(params),
	})
}
