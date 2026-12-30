package agent

import (
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/workspace"
)

// ProjectDoc holds a single loaded project instruction file: its identifier path and raw content.
type ProjectDoc struct {
	// Path is a stable, human-friendly identifier for the instruction file (relative to git root when available).
	// The personal doc is the exception: a display path outside the repo, with the home directory collapsed to "~".
	Path string
	// Content is the raw file content (may be truncated when total budget is exceeded).
	Content string
}

// UserDocFile is the personal instructions file evener loads from the user
// config root ahead of every repo's own project docs.
const UserDocFile = "AGENTS.md"

// LoadProjectDocs discovers and loads project instruction files from git root (or working directory when not
// in a git repo) down to the current working directory. Files are loaded in depth order (root first; deeper
// files have higher precedence) and filtered by the active provider profile (caller-provided list).
func LoadProjectDocs(env execenv.ExecutionEnvironment, filenames ...string) ([]ProjectDoc, bool) {
	docs, overflow := workspace.LoadProjectDocs(env, filenames...)
	return projectDocs(docs), overflow != nil
}

// LoadInstructionDocs is a session's whole instruction set: the personal doc
// at userDocPath first, then the repo's project docs. The two byte budgets are
// separate, each the size of projectDocByteBudget, so a long personal doc can
// never silence a repo's instructions and a long repo doc can never silence
// the user's own; each side truncates with its own marker.
func LoadInstructionDocs(env execenv.ExecutionEnvironment, userDocPath string, filenames ...string) ([]ProjectDoc, bool) {
	docs, overflow := workspace.LoadInstructionDocs(env, userDocPath, filenames...)
	return projectDocs(docs), overflow != nil
}

// LoadUserDoc reads the personal instructions file at path. ok is false when
// the path is empty or the file is missing or blank. Path is the display path
// the prompt labels the block with: the home directory collapsed to "~", so
// the model sees "~/.config/evener/AGENTS.md" rather than a machine-specific
// absolute path.
func LoadUserDoc(path string) (ProjectDoc, bool) {
	doc, ok := workspace.LoadUserDoc(path)
	return ProjectDoc(doc), ok
}

func projectDocs(docs []workspace.InstructionDoc) []ProjectDoc {
	if docs == nil {
		return nil
	}
	out := make([]ProjectDoc, len(docs))
	for i, doc := range docs {
		out[i] = ProjectDoc(doc)
	}
	return out
}
