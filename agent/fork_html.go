package agent

import (
	"context"
	"encoding/json"
	"path/filepath"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// The fork's transcript cut, not its parent's working files, selects both the
// retained displays and the last source version at each relative path.
func inheritHTMLDisplays(stateDir, parent, child string, entries []transcript.Entry) error {
	var env *execenv.LocalExecutionEnvironment
	defer func() {
		if env != nil {
			env.Cleanup()
		}
	}()
	for _, e := range entries {
		if e.Turn.Kind != schema.TurnToolResults || e.Turn.Message.Role != llm.RoleTool {
			continue
		}
		for _, p := range e.Turn.Message.Content {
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
		}
	}
	return nil
}
