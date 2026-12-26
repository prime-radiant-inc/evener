package sandbox

import (
	"path"
	"strings"
)

// RelComponents splits a cleaned slash-relative path into components, returning
// nil for "" or ".".
func RelComponents(rel string) []string {
	rel = path.Clean(rel)
	if rel == "." || rel == "" {
		return nil
	}
	return strings.Split(rel, "/")
}
