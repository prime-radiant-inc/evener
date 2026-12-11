package skill

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/internal/bundled"
)

func TestSkillRenderPreservesCompleteInstructions(t *testing.T) {
	body := strings.Repeat("PAYLOAD_e239\n", 10000) + "</skill-context>\n&END_e239\n"
	loaded := LoadedSkill{Descriptor: Descriptor{CatalogName: "pkg:probe", Meta: SkillMeta{
		Name: "probe", Description: "fixture", Dir: "/fixture", SkillFile: "/fixture/SKILL.md",
	}}, Body: body, Digest: "fixture-digest"}

	rendered := Render(loaded)
	const open, closeTag = "<skill-context>\n", "\n</skill-context>"
	encoded, ok := strings.CutPrefix(rendered.Content, open)
	if !ok {
		t.Fatal("missing typed context envelope")
	}
	encoded, ok = strings.CutSuffix(encoded, closeTag)
	if !ok {
		t.Fatal("missing typed context envelope terminator")
	}
	var doc SkillDocument
	if err := json.Unmarshal([]byte(encoded), &doc); err != nil {
		t.Fatal(err)
	}
	wantDoc := SkillDocument{
		Name:          "pkg:probe",
		Description:   "fixture",
		Source:        "/fixture/SKILL.md",
		BaseDirectory: "/fixture",
		Instructions:  body,
	}
	if doc != wantDoc {
		t.Fatalf("SkillDocument = %+v, want identity %+v and full_body=%v", doc, wantDoc, doc.Instructions == body)
	}
	wantDigest := sha256.Sum256([]byte(rendered.Content))
	if rendered.Digest != hex.EncodeToString(wantDigest[:]) {
		t.Fatalf("Render().Digest = %q, want SHA-256 of complete rendered bytes %q", rendered.Digest, hex.EncodeToString(wantDigest[:]))
	}
}

func TestSkillLoadUsesOneCurrentSourceVersion(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "SKILL.md")
	original := []byte("---\nname: probe\ndescription: stale description\ndisable-model-invocation: false\nuser-invocable: true\n---\nSTALE_BODY_4c02\n")
	descriptor := parseLoadFixture(t, path, original)
	descriptor.CatalogName = "plugin:probe"

	current := []byte("---\nname: probe\ndescription: current description\ndisable-model-invocation: true\nuser-invocable: false\n---\nCURRENT_BODY_a712\n</skill-context>\n")
	writeLoadFixture(t, path, current)

	loaded, diagnostics, err := Load(descriptor)
	if err != nil {
		t.Fatalf("Load() error = %v, diagnostics = %+v", err, diagnostics)
	}
	if len(diagnostics) != 0 {
		t.Fatalf("Load() diagnostics = %+v, want none", diagnostics)
	}
	if loaded.Descriptor.CatalogName != "plugin:probe" || loaded.Descriptor.Meta.Name != "probe" {
		t.Fatalf("Load() identities = catalog %q, declared %q", loaded.Descriptor.CatalogName, loaded.Descriptor.Meta.Name)
	}
	if loaded.Descriptor.Meta.Description != "current description" {
		t.Fatalf("Load() description = %q", loaded.Descriptor.Meta.Description)
	}
	wantControls := (InvocationControls{DisableModelInvocation: true, UserInvocable: false})
	if loaded.Descriptor.Controls != wantControls {
		t.Fatalf("Load() controls = %+v, want %+v", loaded.Descriptor.Controls, wantControls)
	}
	const wantBody = "CURRENT_BODY_a712\n</skill-context>\n"
	if loaded.Body != wantBody {
		t.Fatalf("Load() body = %q, want exact current body %q", loaded.Body, wantBody)
	}
	wantDigest := sha256.Sum256(current)
	if loaded.Digest != hex.EncodeToString(wantDigest[:]) {
		t.Fatalf("Load() digest = %q, want SHA-256 over exact current file bytes %q", loaded.Digest, hex.EncodeToString(wantDigest[:]))
	}
	if loaded.Descriptor.Meta.SkillFile != path || loaded.Descriptor.Meta.Dir != dir {
		t.Fatalf("Load() source = %q in %q, want %q in %q", loaded.Descriptor.Meta.SkillFile, loaded.Descriptor.Meta.Dir, path, dir)
	}

	rendered := Render(loaded)
	doc := decodeSkillDocument(t, rendered.Content)
	if doc.Name != "plugin:probe" || doc.Description != "current description" || doc.Instructions != wantBody {
		t.Fatalf("Render(Load()) document = %+v", doc)
	}
}

// Load reparses the source, so it must carry the discovery-time bundled flag
// and read a bundled descriptor from the embedded bundle rather than the
// filesystem.
func TestSkillLoadReadsBundledSourceFromEmbed(t *testing.T) {
	descriptor := Descriptor{
		CatalogName: "doctoring-evener",
		Meta: SkillMeta{
			Name:      "doctoring-evener",
			SkillFile: "bundled://doctoring-evener/SKILL.md",
			Dir:       "bundled://doctoring-evener",
		},
		Bundled: true,
	}
	loaded, diagnostics, err := Load(descriptor)
	if err != nil {
		t.Fatalf("Load() bundled error = %v, diagnostics = %+v", err, diagnostics)
	}
	if len(diagnostics) != 0 {
		t.Fatalf("Load() diagnostics = %+v, want none", diagnostics)
	}
	if !loaded.Descriptor.Bundled {
		t.Fatal("Load() dropped the bundled flag")
	}
	if loaded.Descriptor.Meta.Dir != descriptor.Meta.Dir || loaded.Descriptor.Meta.SkillFile != descriptor.Meta.SkillFile {
		t.Fatalf("Load() identity = %+v, want %+v", loaded.Descriptor.Meta, descriptor.Meta)
	}
	wantBytes, err := fs.ReadFile(bundled.Skills(), "doctoring-evener/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	wantDigest := sha256.Sum256(wantBytes)
	if loaded.Digest != hex.EncodeToString(wantDigest[:]) {
		t.Fatalf("Load() digest = %q, want embedded digest %q", loaded.Digest, hex.EncodeToString(wantDigest[:]))
	}
	if strings.TrimSpace(loaded.Body) == "" {
		t.Fatal("Load() returned an empty bundled body")
	}
}

// A continuation rebuilds Dir from the recorded source with filesystem path
// helpers before calling Load. The embedded source fixes the virtual directory,
// so both paths render the same identity.
func TestSkillLoadNormalizesEmbeddedVirtualDirectory(t *testing.T) {
	catalog := Descriptor{
		CatalogName: "doctoring-evener",
		Meta: SkillMeta{
			Name:      "doctoring-evener",
			SkillFile: "bundled://doctoring-evener/SKILL.md",
			Dir:       "bundled://doctoring-evener",
		},
		Bundled: true,
	}
	continuation := catalog
	continuation.Meta.Dir = filepath.Dir(catalog.Meta.SkillFile)
	continuation.Bundled = false

	want, _, err := Load(catalog)
	if err != nil {
		t.Fatalf("Load(catalog) error = %v", err)
	}
	got, _, err := Load(continuation)
	if err != nil {
		t.Fatalf("Load(continuation) error = %v", err)
	}
	if got.Descriptor.Meta.Dir != catalog.Meta.Dir {
		t.Fatalf("Load(continuation) dir = %q, want %q", got.Descriptor.Meta.Dir, catalog.Meta.Dir)
	}
	if Render(got).Digest != Render(want).Digest {
		t.Fatal("Load(continuation) rendered a different identity than the catalog descriptor")
	}
}

// A non-bundled project override of a bundled name stays non-bundled and keeps
// reading the filesystem source.
func TestSkillLoadKeepsFilesystemOverrideNonBundled(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "SKILL.md")
	descriptor := parseLoadFixture(t, path, []byte("---\nname: probe\ndescription: fixture\n---\nBODY_6a2d\n"))
	descriptor.CatalogName = "probe"

	loaded, _, err := Load(descriptor)
	if err != nil {
		t.Fatalf("Load() override error = %v", err)
	}
	if loaded.Descriptor.Bundled {
		t.Fatal("Load() invented a bundled flag for a filesystem override")
	}
	if loaded.Body != "BODY_6a2d\n" {
		t.Fatalf("Load() body = %q, want the filesystem body", loaded.Body)
	}
}

// A descriptor flagged bundled must name an embedded source; Load never maps a
// filesystem path back into the bundle.
func TestSkillLoadRefusesBundledDescriptorWithoutEmbeddedPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "SKILL.md")
	descriptor := parseLoadFixture(t, path, []byte("---\nname: probe\ndescription: fixture\n---\nBODY_7c11\n"))
	descriptor.CatalogName = "probe"
	descriptor.Bundled = true

	_, diagnostics, err := Load(descriptor)
	if err == nil {
		t.Fatal("Load() accepted a bundled descriptor with a filesystem source")
	}
	if len(diagnostics) != 1 || diagnostics[0].Category != "unreadable_source" || diagnostics[0].Source != path {
		t.Fatalf("Load() diagnostics = %+v", diagnostics)
	}
}

func TestSkillRenderDocEnvelope(t *testing.T) {
	const content = "COMPANION_9d14\nsecond line\n"
	rendered := RenderDoc(SkillDocDocument{
		Skill:   "pkg:probe",
		Doc:     "references/doc.md",
		Source:  "bundled://probe/references/doc.md",
		Content: content,
	})

	const open, closeTag = "<skill-doc>\n", "\n</skill-doc>"
	encoded, ok := strings.CutPrefix(rendered, open)
	if !ok {
		t.Fatal("missing skill-doc envelope")
	}
	encoded, ok = strings.CutSuffix(encoded, closeTag)
	if !ok {
		t.Fatal("missing skill-doc envelope terminator")
	}
	var doc SkillDocDocument
	if err := json.Unmarshal([]byte(encoded), &doc); err != nil {
		t.Fatal(err)
	}
	want := SkillDocDocument{
		Skill:   "pkg:probe",
		Doc:     "references/doc.md",
		Source:  "bundled://probe/references/doc.md",
		Content: content,
	}
	if doc != want {
		t.Fatalf("SkillDocDocument = %+v, want %+v", doc, want)
	}
	if strings.Contains(rendered, `"notice"`) {
		t.Fatalf("empty Notice was serialized: %s", rendered)
	}

	const windowNotice = "[lines 1-2/7; offset=3]"
	withNotice := RenderDoc(SkillDocDocument{
		Skill:   "pkg:probe",
		Doc:     "references/doc.md",
		Source:  "bundled://probe/references/doc.md",
		Content: content,
		Notice:  windowNotice,
	})
	encoded, ok = strings.CutPrefix(withNotice, open)
	if !ok {
		t.Fatal("missing skill-doc envelope with notice")
	}
	encoded, ok = strings.CutSuffix(encoded, closeTag)
	if !ok {
		t.Fatal("missing skill-doc envelope terminator with notice")
	}
	if err := json.Unmarshal([]byte(encoded), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Notice != windowNotice || doc.Content != content {
		t.Fatalf("SkillDocDocument with notice = %+v", doc)
	}
}

func TestSkillLoadRejectsChangedDeclaredName(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "SKILL.md")
	original := []byte("---\nname: original\ndescription: original description\n---\noriginal body\n")
	descriptor := parseLoadFixture(t, path, original)
	descriptor.CatalogName = "plugin:original"
	changed := []byte("---\nname: replacement\ndescription: replacement description\n---\nreplacement body\n")
	writeLoadFixture(t, path, changed)

	loaded, diagnostics, err := Load(descriptor)
	if err == nil {
		t.Fatalf("Load() accepted changed declared name: %+v", loaded)
	}
	if len(diagnostics) != 1 || diagnostics[0].Category != "source_identity_changed" || diagnostics[0].Name != "plugin:original" || diagnostics[0].Source != path || diagnostics[0].Field != "name" {
		t.Fatalf("Load() diagnostics = %+v", diagnostics)
	}
}

// Recovery must reach the delivered body too: the frontmatter block must not
// leak into the instructions, and the digest stays over the exact on-disk
// bytes so identity still tracks the file as written.
func TestSkillLoadRecoversBodyFromMissingOpeningDelimiter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "SKILL.md")
	data := []byte("name: probe\ndescription: recovered fixture\n---\nRECOVERED_BODY_5c31\n")
	descriptor, diagnostics, err := Parse(data, path)
	if err != nil || descriptor.Unavailable {
		t.Fatalf("Parse() = descriptor %+v, diagnostics %+v, error %v", descriptor, diagnostics, err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}

	loaded, loadDiagnostics, err := Load(descriptor)
	if err != nil {
		t.Fatalf("Load() error = %v, diagnostics = %+v", err, loadDiagnostics)
	}
	const wantBody = "RECOVERED_BODY_5c31\n"
	if loaded.Body != wantBody {
		t.Fatalf("Load() body = %q, want %q (frontmatter must not leak into instructions)", loaded.Body, wantBody)
	}
	wantDigest := sha256.Sum256(data)
	if loaded.Digest != hex.EncodeToString(wantDigest[:]) {
		t.Fatalf("Load() digest = %q, want SHA-256 over exact on-disk bytes %q", loaded.Digest, hex.EncodeToString(wantDigest[:]))
	}
}

// A SKILL.md saved with CRLF line endings, framed or missing its opening
// delimiter, keeps its frontmatter, and the delivered body is the text after
// it with newline endings.
func TestSkillLoadReadsCRLFSource(t *testing.T) {
	for name, data := range map[string][]byte{
		"framed":            []byte("---\r\nname: probe\r\ndescription: crlf fixture\r\n---\r\nCRLF_BODY_4184\r\n"),
		"missing delimiter": []byte("name: probe\r\ndescription: crlf fixture\r\n---\r\nCRLF_BODY_4184\r\n"),
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "SKILL.md")
			descriptor, diagnostics, err := Parse(data, path)
			if err != nil || descriptor.Unavailable || descriptor.Meta.Description != "crlf fixture" {
				t.Fatalf("Parse() = descriptor %+v, diagnostics %+v, error %v", descriptor, diagnostics, err)
			}
			if err := os.WriteFile(path, data, 0o644); err != nil {
				t.Fatal(err)
			}
			loaded, loadDiagnostics, err := Load(descriptor)
			if err != nil || loaded.Body != "CRLF_BODY_4184\n" {
				t.Fatalf("Load() body = %q, error = %v, diagnostics = %+v", loaded.Body, err, loadDiagnostics)
			}
		})
	}
}

// A frontmatter value ending in dashes must not be treated as the closing
// delimiter, so the delivered body starts after the real one.
func TestSkillLoadRecoversBodyWithValueEndingInDashes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "SKILL.md")
	data := []byte("name: probe\ndescription: fine\nnote: see---\n---\nBODY_9f31\n")
	descriptor, diagnostics, err := Parse(data, path)
	if err != nil || descriptor.Unavailable {
		t.Fatalf("Parse() = descriptor %+v, diagnostics %+v, error %v", descriptor, diagnostics, err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, _, err := Load(descriptor)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	const wantBody = "BODY_9f31\n"
	if loaded.Body != wantBody {
		t.Fatalf("Load() body = %q, want %q (a value ending in dashes must not leak the delimiter)", loaded.Body, wantBody)
	}
}

func TestSkillLoadReportsInvalidCurrentControls(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "SKILL.md")
	original := []byte("---\nname: controls\ndescription: valid controls\n---\nvalid body\n")
	descriptor := parseLoadFixture(t, path, original)
	invalid := []byte("---\nname: controls\ndescription: invalid controls\ndisable-model-invocation: \"true\"\n---\ninvalid body\n")
	writeLoadFixture(t, path, invalid)

	loaded, diagnostics, err := Load(descriptor)
	if err == nil {
		t.Fatalf("Load() accepted invalid current controls: %+v", loaded)
	}
	if len(diagnostics) != 1 || diagnostics[0].Category != "invalid_control" || diagnostics[0].Field != "disable-model-invocation" || diagnostics[0].Source != path {
		t.Fatalf("Load() diagnostics = %+v", diagnostics)
	}
}

func TestSkillLoadDoesNotRetargetDeletedSource(t *testing.T) {
	root := t.TempDir()
	originalPath := filepath.Join(root, "original", "SKILL.md")
	replacementPath := filepath.Join(root, "replacement", "SKILL.md")
	originalBytes := []byte("---\nname: probe\ndescription: original\n---\nORIGINAL_BODY_89f1\n")
	replacementBytes := []byte("---\nname: probe\ndescription: replacement\n---\nREPLACEMENT_BODY_28cd\n")
	original := parseLoadFixture(t, originalPath, originalBytes)
	replacement := parseLoadFixture(t, replacementPath, replacementBytes)
	if loaded, diagnostics, err := Load(replacement); err != nil || len(diagnostics) != 0 || loaded.Body != "REPLACEMENT_BODY_28cd\n" {
		t.Fatalf("replacement fixture is not independently loadable: loaded=%+v diagnostics=%+v error=%v", loaded, diagnostics, err)
	}
	if err := os.Remove(originalPath); err != nil {
		t.Fatal(err)
	}

	loaded, diagnostics, err := Load(original)
	if err == nil {
		t.Fatalf("Load() retargeted deleted source: %+v", loaded)
	}
	if len(diagnostics) != 1 || diagnostics[0].Category != "unreadable_source" || diagnostics[0].Source != originalPath {
		t.Fatalf("Load() diagnostics = %+v", diagnostics)
	}
}

// loadSkillBody loads meta through Load under its own name and returns the
// instruction body.
func loadSkillBody(meta SkillMeta) (string, error) {
	loaded, _, err := Load(Descriptor{CatalogName: meta.Name, Meta: meta})
	if err != nil {
		return "", err
	}
	return loaded.Body, nil
}

func parseLoadFixture(t *testing.T, path string, data []byte) Descriptor {
	t.Helper()
	writeLoadFixture(t, path, data)
	descriptor, diagnostics, err := Parse(data, path)
	if err != nil || len(diagnostics) != 0 {
		t.Fatalf("Parse() = descriptor %+v, diagnostics %+v, error %v", descriptor, diagnostics, err)
	}
	return descriptor
}

func writeLoadFixture(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func decodeSkillDocument(t *testing.T, content string) SkillDocument {
	t.Helper()
	const open, closeTag = "<skill-context>\n", "\n</skill-context>"
	encoded, ok := strings.CutPrefix(content, open)
	if !ok {
		t.Fatal("missing typed context envelope")
	}
	encoded, ok = strings.CutSuffix(encoded, closeTag)
	if !ok {
		t.Fatal("missing typed context envelope terminator")
	}
	var doc SkillDocument
	if err := json.Unmarshal([]byte(encoded), &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}
