package skill

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/internal/bundled"
)

// LoadedSkill is one validated source version of a discovered skill.
type LoadedSkill struct {
	Descriptor Descriptor
	Body       string
	Digest     string
}

// RenderedSkill is a complete model-facing skill document and its digest.
type RenderedSkill struct {
	Content string
	Digest  string
}

// SkillDocument is the data-safe representation rendered inside skill-context.
type SkillDocument struct {
	Name          string `json:"name"`
	Description   string `json:"description"`
	Source        string `json:"source"`
	BaseDirectory string `json:"base_directory"`
	Instructions  string `json:"instructions"`
}

// SkillDocDocument is the data-safe representation rendered inside skill-doc.
type SkillDocDocument struct {
	Skill   string `json:"skill"`
	Doc     string `json:"doc"`
	Source  string `json:"source"`
	Content string `json:"content"`
	Notice  string `json:"notice,omitempty"`
}

// Load reads and validates the exact source recorded by d.
func Load(d Descriptor) (LoadedSkill, []Diagnostic, error) {
	embeddedPath, embedded := strings.CutPrefix(d.Meta.SkillFile, bundledSourcePrefix)
	if !embedded || !fs.ValidPath(embeddedPath) {
		embeddedPath, embedded = "", false
	}
	var data []byte
	var err error
	switch {
	case embedded:
		data, err = fs.ReadFile(bundled.Skills(), embeddedPath)
	case d.Bundled:
		err = fmt.Errorf("bundled descriptor has no embedded path: %w", fs.ErrInvalid)
	default:
		data, err = execenv.ReadFileCapped(d.Meta.SkillFile)
	}
	if err != nil {
		diagnostic := Diagnostic{
			Category: "unreadable_source",
			Name:     d.CatalogName,
			Source:   d.Meta.SkillFile,
			Message:  fmt.Sprintf("reading skill source: %v", err),
		}
		return LoadedSkill{}, []Diagnostic{diagnostic}, fmt.Errorf("reading skill source: %w", err)
	}

	var current Descriptor
	var diagnostics []Diagnostic
	if embedded {
		// The embedded source fixes the virtual directory. A continuation
		// descriptor rebuilds Dir from the recorded source with filesystem path
		// helpers, which would turn "bundled://x/SKILL.md" into "bundled:/x" and
		// change the rendered identity.
		current, diagnostics, err = parseWithPaths(data, d.Meta.SkillFile, bundledSourcePrefix+path.Dir(embeddedPath))
	} else {
		current, diagnostics, err = Parse(data, d.Meta.SkillFile)
	}
	if err != nil {
		return LoadedSkill{}, diagnostics, err
	}
	if current.Meta.Name != d.Meta.Name {
		diagnostic := Diagnostic{
			Category: "source_identity_changed",
			Name:     d.CatalogName,
			Source:   d.Meta.SkillFile,
			Field:    "name",
			Message:  fmt.Sprintf("declared skill name changed from %q to %q", d.Meta.Name, current.Meta.Name),
		}
		return LoadedSkill{}, append(diagnostics, diagnostic), fmt.Errorf("skill source identity changed from %q to %q", d.Meta.Name, current.Meta.Name)
	}

	// The helper returns the source unchanged when it is already well formed,
	// and with the restored delimiter when it recovered one, so the body never
	// repeats the frontmatter as instructions.
	bodySource, _ := recoverMissingOpeningDelimiter(data)
	document, _, err := parseSkillDocument(bodySource)
	if err != nil {
		return LoadedSkill{}, diagnostics, fmt.Errorf("parsing skill frontmatter: %w", err)
	}
	current.CatalogName = d.CatalogName
	current.Bundled = d.Bundled || embedded
	digest := sha256.Sum256(data)
	return LoadedSkill{
		Descriptor: current,
		Body:       document.Body,
		Digest:     hex.EncodeToString(digest[:]),
	}, diagnostics, nil
}

// Render encodes a loaded skill without interpreting its instruction body.
func Render(s LoadedSkill) RenderedSkill {
	document := SkillDocument{
		Name:          s.Descriptor.CatalogName,
		Description:   s.Descriptor.Meta.Description,
		Source:        s.Descriptor.Meta.SkillFile,
		BaseDirectory: s.Descriptor.Meta.Dir,
		Instructions:  s.Body,
	}
	encoded, _ := json.Marshal(document)
	content := "<skill-context>\n" + string(encoded) + "\n</skill-context>"
	digest := sha256.Sum256([]byte(content))
	return RenderedSkill{Content: content, Digest: hex.EncodeToString(digest[:])}
}

// RenderDoc encodes one companion document inside its typed envelope.
func RenderDoc(doc SkillDocDocument) string {
	encoded, _ := json.Marshal(doc)
	return "<skill-doc>\n" + string(encoded) + "\n</skill-doc>"
}

// ReadBundledDoc reads one companion document from a bundled skill's embedded
// tree. On a miss it lists the skill's other companion files.
func ReadBundledDoc(d Descriptor, doc string) (content, source string, err error) {
	dirName := strings.TrimPrefix(d.Meta.Dir, bundledSourcePrefix)
	if !fs.ValidPath(dirName) {
		return "", "", fmt.Errorf("use_skill: bundled skill %q has no embedded companion directory", d.CatalogName)
	}
	if !fs.ValidPath(doc) || doc == "." || strings.EqualFold(doc, "SKILL.md") {
		return "", "", fmt.Errorf("use_skill: invalid companion doc path %q", doc)
	}
	embeddedPath := path.Join(dirName, doc)
	info, err := fs.Stat(bundled.Skills(), embeddedPath)
	if err != nil || info.IsDir() {
		var available []string
		_ = fs.WalkDir(bundled.Skills(), dirName, func(p string, e fs.DirEntry, err error) error {
			if err == nil && !e.IsDir() && path.Base(p) != "SKILL.md" {
				available = append(available, strings.TrimPrefix(p, dirName+"/"))
			}
			return nil
		})
		if len(available) == 0 {
			return "", "", fmt.Errorf("use_skill: companion doc not found in bundled skill %q", d.CatalogName)
		}
		return "", "", fmt.Errorf("use_skill: companion doc not found in bundled skill %q; available: %s", d.CatalogName, strings.Join(available, ", "))
	}
	data, err := fs.ReadFile(bundled.Skills(), embeddedPath)
	if err != nil {
		return "", "", fmt.Errorf("use_skill: reading bundled companion doc %q: %w", doc, err)
	}
	return string(data), "bundled://" + embeddedPath, nil
}
