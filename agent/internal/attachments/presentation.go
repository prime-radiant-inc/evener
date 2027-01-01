package attachments

import (
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/schema"
)

// ManifestLine renders one attachment for the model: its marker label when the
// client paired it with the prose, its recorded name, media type and exact
// byte size, and its path only when the session may promise a read of that
// path.
func ManifestLine(kind string, marker int, name, mediaType string, size int64, path string) string {
	prefix := ""
	if marker > 0 {
		prefix = fmt.Sprintf("attached %s %d: ", kind, marker)
	}
	details := fmt.Sprintf("(%d bytes)", size)
	if mediaType != "" {
		details = fmt.Sprintf("(%s, %d bytes)", mediaType, size)
	}
	if path != "" {
		return fmt.Sprintf("%s%s %s at %s", prefix, name, details, path)
	}
	return fmt.Sprintf("%s%s %s", prefix, name, details)
}

// AttachedFileSummary names a turn's attachments for a surface that needs a
// one-line identity (a title, a search string, an activity label) when the
// turn carries no prose of its own.
func AttachedFileSummary(files []schema.AttachedFile) string {
	names := make([]string, 0, len(files))
	for _, file := range files {
		if name := strings.TrimSpace(file.Name); name != "" {
			names = append(names, name)
		}
	}
	return strings.Join(names, ", ")
}
