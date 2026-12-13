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
// seedDrafts false pins the displays without seeding editable copies: a
// fork-context delegate inherits pins only, keeping drafts and authoring
// exclusive to eligible roots.
func inheritHTMLDisplays(stateDir, parent, child string, entries []transcript.Entry, seedDrafts bool) error {
	var env *execenv.LocalExecutionEnvironment
	defer func() {
		if env != nil {
			env.Cleanup()
		}
	}()
	for _, e := range slices.Backward(entries) { // newest first: the last publish wins a path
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
			if !seedDrafts {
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
			occupied := env.FileExists(d.Path)
			for dir := filepath.Dir(d.Path); dir != "." && !occupied; dir = filepath.Dir(dir) {
				entry, err := env.LstatPath(dir)
				if err == nil { // walk up through existing parents only
					occupied = entry.IsRegular
				}
			}
			if occupied {
				continue
			}
			if err := env.WriteFileRaw(d.Path, b, 0600); err != nil {
				return err
			}
		}
	}
	return nil
}
