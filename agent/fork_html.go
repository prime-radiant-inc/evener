package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// The fork's transcript cut, not its parent's working files, selects the
// retained displays; the newest compatible draft wins each relative path.
func inheritHTMLDisplays(stateDir, parent, child string, entries []transcript.Entry) error {
	var env *execenv.LocalExecutionEnvironment
	defer func() {
		if env != nil {
			env.Cleanup()
		}
	}()
	files, dirs := map[string]bool{}, map[string]bool{} // materialized drafts; directories holding them
	for _, e := range slices.Backward(entries) {        // newest first: the last publish wins a path
		if e.Turn.Kind != schema.TurnToolResults || e.Turn.Message.Role != llm.RoleTool {
			continue
		}
		content := e.Turn.Message.Content
		for _, p := range slices.Backward(content) {
			r := p.ToolResult
			if p.Kind != llm.ContentToolResult || r == nil || r.IsError || r.Name != "display_html" || len(r.ToolState) == 0 {
				continue
			}
			var d htmlapps.Display
			if err := json.Unmarshal(r.ToolState, &d); err != nil || d.Version != 1 {
				continue
			}
			b, err := htmlapps.Inherit(context.Background(), stateDir, parent, child, d)
			if err != nil {
				return err
			}
			occupied := files[d.Path] || dirs[d.Path]
			for dir := filepath.Dir(d.Path); dir != "." && !occupied; dir = filepath.Dir(dir) {
				occupied = files[dir]
			}
			if occupied { // a newer draft already holds this file or one of its ancestors
				continue
			}
			if env == nil {
				bucket, err := schema.SessionDir(stateDir, child)
				if err != nil {
					return err
				}
				rel, err := filepath.Rel(stateDir, filepath.Join(bucket, "apps"))
				if err != nil {
					return err
				}
				env, err = execenv.NewPrivateConfinedFileEnvironment(stateDir, rel)
				if err != nil {
					return err
				}
			}
			if err := env.WriteFileRaw(d.Path, b, 0600); err != nil {
				return err
			}
			files[d.Path] = true
			for dir := filepath.Dir(d.Path); dir != "." && !dirs[dir]; dir = filepath.Dir(dir) {
				dirs[dir] = true
			}
		}
	}
	return nil
}
