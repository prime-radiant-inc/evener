package memorypages

import (
	"errors"
	"strings"

	"primeradiant.com/evener/agent/internal/frontmatter"
)

var (
	errMemoryWriteNeedsWhen  = errors.New("memory_write needs a when: one line saying when a future session needs the page")
	errMemoryBodyFrontmatter = errors.New("page Markdown starts with a frontmatter block; remove it and supply the when line separately")
)

// PageFromFields assembles a page from memory_write's arguments: a
// frontmatter block holding when, a blank line, then content. It refuses a missing when and a content that
// opens with its own complete frontmatter block.
func PageFromFields(when, body string) (string, error) {
	when = strings.TrimSpace(when)
	if when == "" {
		return "", errMemoryWriteNeedsWhen
	}
	if _, _, hasBlock := frontmatter.Split(strings.TrimLeft(body, " \t\r\n")); hasBlock {
		return "", errMemoryBodyFrontmatter
	}
	return "---\n" + frontmatter.YAMLField("when", when) + "---\n\n" + body, nil
}
