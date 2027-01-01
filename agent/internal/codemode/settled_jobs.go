package codemode

import (
	"encoding/json"
	"strings"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/tool"
)

// ExtractSettledJob returns the terminal job observed by a successful nested
// job_status read or foreground shell reply, or nil when the reply does not
// establish a terminal job.
func ExtractSettledJob(canonical string, result tool.ExecResult) *BridgeSettledJob {
	if result.IsError || (canonical != "job_status" && canonical != "shell") {
		return nil
	}
	var reply struct {
		JobID  string `json:"job_id"`
		Status string `json:"status"`
		Mode   string `json:"mode"`
	}
	if err := json.Unmarshal(result.ToolState, &reply); err != nil || reply.JobID == "" || !jobstore.Status(reply.Status).IsTerminal() {
		return nil
	}
	if canonical == "shell" && reply.Mode != string(shelltool.Foreground) {
		return nil
	}
	return &BridgeSettledJob{JobID: reply.JobID, Status: reply.Status}
}

func normalizeSettledJobs(jobs []BridgeSettledJob) []BridgeSettledJob {
	if len(jobs) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(jobs))
	out := make([]BridgeSettledJob, 0, len(jobs))
	for _, j := range jobs {
		id := strings.TrimSpace(j.JobID)
		status := strings.TrimSpace(j.Status)
		if id == "" || seen[id] || !jobstore.Status(status).IsTerminal() {
			continue
		}
		seen[id] = true
		out = append(out, BridgeSettledJob{JobID: id, Status: status})
	}
	return out
}

// matchedStructuredSettledJobs returns the subset of host-observed terminal
// jobs whose complete structured result ({job_id, status}) appears in the
// cell's non-truncated JSON reply (excluding the trailing workspace manifest).
// Prose summaries, malformed/partial JSON, truncated text envelopes, and
// cross-job status mismatches return no match so normal notifications remain
// pending.
func matchedStructuredSettledJobs(output, workspaceManifest string, observed []BridgeSettledJob) []BridgeSettledJob {
	valid := normalizeSettledJobs(observed)
	if len(valid) == 0 {
		return nil
	}
	body := output
	if workspaceManifest != "" {
		body = strings.TrimSuffix(body, workspaceManifest)
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return nil
	}
	var parsed any
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		return nil
	}
	want := make(map[string]string, len(valid))
	for _, j := range valid {
		want[j.JobID] = j.Status
	}
	matched := make(map[string]bool, len(valid))
	var walk func(v any, depth int)
	walk = func(v any, depth int) {
		if depth > 32 || len(matched) == len(want) {
			return
		}
		switch x := v.(type) {
		case map[string]any:
			if id, ok1 := x["job_id"].(string); ok1 {
				if st, ok2 := x["status"].(string); ok2 {
					id = strings.TrimSpace(id)
					st = strings.TrimSpace(st)
					if want[id] == st {
						matched[id] = true
					}
				}
			}
			// Unwrap complete non-truncated text envelopes produced by tools
			// without a StructuredValue (for example return await tools.job_status(...)).
			if trunc, hasTrunc := x["truncated"].(bool); hasTrunc && !trunc {
				if txt, ok := x["text"].(string); ok {
					if hint, ok := x["breakerHint"].(string); ok && hint != "" {
						txt = strings.TrimSuffix(txt, "\n\n"+hint)
					}
					var inner any
					if json.Unmarshal([]byte(strings.TrimSpace(txt)), &inner) == nil {
						walk(inner, depth+1)
					}
				}
			}
			for _, child := range x {
				walk(child, depth+1)
			}
		case []any:
			for _, elem := range x {
				walk(elem, depth+1)
			}
		}
	}
	walk(parsed, 0)
	if len(matched) == 0 {
		return nil
	}
	out := make([]BridgeSettledJob, 0, len(matched))
	for _, j := range valid {
		if matched[j.JobID] {
			out = append(out, j)
		}
	}
	return out
}

// attachSettledJobs records host-trusted settled terminal jobs onto an outer
// run_code ToolState while preserving any existing tool state fields.
func attachSettledJobs(res *tool.ExecResult, jobs []BridgeSettledJob) {
	if res == nil {
		return
	}
	valid := normalizeSettledJobs(jobs)
	if len(valid) == 0 {
		return
	}
	state := map[string]any{}
	if len(res.ToolState) > 0 {
		_ = json.Unmarshal(res.ToolState, &state)
	}
	state["settled_jobs"] = valid
	if b, err := json.Marshal(state); err == nil {
		res.ToolState = b
	}
}

// RecordMatchedSettledJobs records the host-observed terminal jobs whose exact
// {job_id, status} structured result appears in output (excluding any trailing
// workspace manifest) onto res.ToolState as settled_jobs for durable
// outer-round settlement.
func RecordMatchedSettledJobs(res *tool.ExecResult, output, workspaceManifest string, observed []BridgeSettledJob) {
	if res == nil {
		return
	}
	matched := matchedStructuredSettledJobs(output, workspaceManifest, observed)
	if len(matched) == 0 {
		return
	}
	attachSettledJobs(res, matched)
}

// RunCodeSettledJobIDs returns the terminal job IDs that an outer run_code
// result may settle. Settlement is strictly conservative: the outer cell must
// have succeeded (!IsError), must not be truncated (!Truncated), and must carry
// host-trusted ToolState settled_jobs recorded from a matching structured reply.
func RunCodeSettledJobIDs(result tool.ExecResult) []string {
	if result.IsError || result.Truncated || len(result.ToolState) == 0 {
		return nil
	}
	var state struct {
		SettledJobs []BridgeSettledJob `json:"settled_jobs"`
	}
	if err := json.Unmarshal(result.ToolState, &state); err != nil {
		return nil
	}
	trusted := normalizeSettledJobs(state.SettledJobs)
	if len(trusted) == 0 {
		return nil
	}
	ids := make([]string, 0, len(trusted))
	for _, j := range trusted {
		ids = append(ids, j.JobID)
	}
	return ids
}
