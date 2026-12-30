package registry

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func writerFixtureLayer() *Layer {
	return &Layer{
		Tag:     LayerConfig,
		Default: "work",
		TopGlobs: map[string]Model{
			"*gemini-3*": {ID: "*gemini-3*", Caps: Caps{MultimodalToolResults: new(true)}},
		},
		Providers: map[string]Provider{
			"work": {
				ID: "work", Base: "openai", Protocol: ProtocolOpenAIChat, Surface: SurfaceGeneric,
				InheritModelsMatching: []string{"alpha-*"},
				Headers:               map[string]string{"X-Portkey-Provider": "openai"},
				CredentialHeaders:     map[string]string{"Authorization": "Bearer $PORTKEY_KEY"},
				APIKeyEnv:             []string{},
				DefaultModel:          "glm-5.2-nvfp4",
				Transport:             Transport{BaseURL: "https://gw.example.com/v1", CodexClientVersion: "0.166.0"},
				Caps: Caps{
					Fields: map[string]bool{"stream_options": false}, ContextWindow: new(131072),
					ChatTemplateKwargs: map[string]any{"enable_thinking": true, "options": map[string]any{"mode": "fast"}},
				},
				Models: map[string]Model{
					"glm-5.2-nvfp4": {ID: "glm-5.2-nvfp4", Caps: Caps{
						ContextWindow: new(1048576), MaxOutputTokens: new(131072),
						EffortValues: []string{"high", "max"}, ThinkingFormat: new("zai"),
						Fields: map[string]bool{"store": false},
						Cost:   &Cost{Input: 0.5, Output: 1.5, Tiers: []CostTier{{InputTokensAbove: 200000, Input: 1, Output: 3}}},
					}},
				},
			},
			"bedrock": {ID: "bedrock", Base: "amazon-bedrock", Transport: Transport{Vars: map[string]string{"AWS_REGION": "us-east-1"}}, Models: map[string]Model{}},
			"local":   {ID: "local", Base: "openai-compatible", Transport: Transport{BaseURL: "http://localhost:8080/v1", Auth: AuthNone}, Models: map[string]Model{}},
		},
	}
}

func TestMarshalConfigRoundTrips(t *testing.T) {
	t.Parallel()
	want := writerFixtureLayer()
	data, err := MarshalConfig(want)
	if err != nil {
		t.Fatalf("MarshalConfig: %v", err)
	}
	got, err := ParseConfig(data)
	if err != nil {
		t.Fatalf("ParseConfig of marshaled output: %v\n%s", err, data)
	}
	if got.Default != want.Default {
		t.Fatalf("default: %q vs %q", got.Default, want.Default)
	}
	if !reflect.DeepEqual(got.TopGlobs, want.TopGlobs) {
		t.Fatalf("top globs differ:\n got %+v\nwant %+v", got.TopGlobs, want.TopGlobs)
	}
	for name, wp := range want.Providers {
		gp, ok := got.Providers[name]
		if !ok {
			t.Fatalf("provider %s missing after round trip:\n%s", name, data)
		}
		if !reflect.DeepEqual(gp, wp) {
			t.Fatalf("provider %s differs:\n got %+v\nwant %+v\n%s", name, gp, wp, data)
		}
	}
	if strings.Contains(string(data), `surface = ""`) || strings.Contains(string(data), `protocol = ""`) {
		t.Fatalf("unset scalars must not be written:\n%s", data)
	}
}

func TestMarshalConfigWritesExplicitEmptyAPIKeyEnvOnly(t *testing.T) {
	t.Parallel()
	data, err := MarshalConfig(&Layer{Providers: map[string]Provider{
		"a": {ID: "a", Base: "openai", APIKeyEnv: []string{}},
		"b": {ID: "b", Base: "openai"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	if !strings.Contains(s, "api_key_env = []") {
		t.Fatalf("an explicit empty list is meaningful (spec §6.2) and must be written:\n%s", s)
	}
	if strings.Count(s, "api_key_env") != 1 {
		t.Fatalf("a nil list must not be written:\n%s", s)
	}
}

func TestReadWriteConfigFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "nested", "providers.toml")
	l, exists, err := ReadConfigFile(path)
	if err != nil || exists || l == nil || l.Providers == nil {
		t.Fatalf("absent file must read as an empty layer: %v %v %+v", err, exists, l)
	}
	l.Default = "local"
	l.Providers["local"] = Provider{ID: "local", Base: "openai-compatible", Transport: Transport{BaseURL: "http://localhost:8080/v1", Auth: AuthNone}}
	if err := WriteConfigFile(path, l); err != nil {
		t.Fatalf("WriteConfigFile: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("mode: %v %v", err, info)
	}
	if left, _ := filepath.Glob(path + ".tmp-*"); len(left) != 0 {
		t.Fatalf("temp files survived the rename: %v", left)
	}
	back, exists, err := ReadConfigFile(path)
	if err != nil || !exists || back.Default != "local" || back.Providers["local"].Base != "openai-compatible" {
		t.Fatalf("read back: %v %v %+v", err, exists, back)
	}
}

func symlinkWriterLayer() *Layer {
	return &Layer{
		Tag:     LayerConfig,
		Default: "local",
		Providers: map[string]Provider{
			"local": {ID: "local", Base: "openai-compatible", Transport: Transport{BaseURL: "http://localhost:8080/v1", Auth: AuthNone}},
		},
	}
}

// A dotfiles-managed providers.toml is a symlink into a managed directory.
// The atomic rename has to land on the link's target: renaming over the link
// path would replace the link with a regular file and the managed copy would
// stop being the source of truth (issue #1040). This is the same
// follow-the-symlink rule writeAgentsDoc already applies to AGENTS.md.
func TestWriteConfigFileFollowsSymlink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(dir, "managed", "providers.toml")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("schema = 2\ndefault = \"old\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "providers.toml")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	if err := WriteConfigFile(link, symlinkWriterLayer()); err != nil {
		t.Fatalf("WriteConfigFile: %v", err)
	}

	info, err := os.Lstat(link)
	if err != nil {
		t.Fatalf("lstat link: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the symlink was replaced with a %v file", info.Mode().Type())
	}
	back, exists, err := ReadConfigFile(target)
	if err != nil || !exists || back.Default != "local" || back.Providers["local"].Base != "openai-compatible" {
		t.Fatalf("target not updated through the link: %v %v %+v", err, exists, back)
	}
}

// A regular providers.toml is written in place: the resolved path is the path
// itself, so the atomic temp-and-rename behavior is unchanged.
func TestWriteConfigFileRegularFileUnchanged(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "providers.toml")
	if err := os.WriteFile(path, []byte("schema = 2\ndefault = \"old\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := WriteConfigFile(path, symlinkWriterLayer()); err != nil {
		t.Fatalf("WriteConfigFile: %v", err)
	}

	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatal("a regular file must stay a regular file")
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("mode = %v, want 0644", info.Mode().Perm())
	}
	back, exists, err := ReadConfigFile(path)
	if err != nil || !exists || back.Default != "local" {
		t.Fatalf("read back: %v %v %+v", err, exists, back)
	}
}

// An existing providers.toml keeps the mode its author gave it. A file that
// holds a literal api_key is 0o600, and a successful merge must not widen it to
// the 0o644 a newly created file gets.
func TestWriteConfigFilePreservesExistingMode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		viaLink bool
	}{
		{name: "direct"},
		{name: "symlink", viaLink: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			target := filepath.Join(dir, "managed", "providers.toml")
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, []byte("schema = 2\ndefault = \"old\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(target, 0o600); err != nil {
				t.Fatal(err)
			}
			path := target
			if tc.viaLink {
				path = filepath.Join(dir, "providers.toml")
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			}

			if err := WriteConfigFile(path, symlinkWriterLayer()); err != nil {
				t.Fatalf("WriteConfigFile: %v", err)
			}

			info, err := os.Stat(target)
			if err != nil {
				t.Fatalf("stat target: %v", err)
			}
			if perm := info.Mode().Perm(); perm != 0o600 {
				t.Fatalf("mode after a successful write = %v, want 0600 preserved", perm)
			}
		})
	}
}

// A link whose target is gone is not a managed file to write through: there is
// nothing at the end of it, so the save falls back to the link path and the
// dangling link is replaced by the file itself. A first save with no file yet
// takes the same path.
func TestWriteConfigFileDanglingSymlinkFallsBackToLinkPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	link := filepath.Join(dir, "providers.toml")
	if err := os.Symlink(filepath.Join(dir, "gone", "providers.toml"), link); err != nil {
		t.Fatal(err)
	}

	if err := WriteConfigFile(link, symlinkWriterLayer()); err != nil {
		t.Fatalf("WriteConfigFile: %v", err)
	}

	info, err := os.Lstat(link)
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatal("a dangling link must be replaced by the file itself")
	}
	back, exists, err := ReadConfigFile(link)
	if err != nil || !exists || back.Default != "local" {
		t.Fatalf("read back: %v %v %+v", err, exists, back)
	}
}

// The temp file must be created under a name nothing else holds. A fixed
// <path>.tmp opened without O_EXCL lets a planted symlink at that name redirect
// the save into a file of the attacker's choosing (the class #1040 fixed for
// the target itself). The temp name is exclusive and random, so the planted
// link is left alone and the config lands on the real path.
func TestWriteConfigFileDoesNotFollowAPlantedTempSymlink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "providers.toml")
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, path+".tmp"); err != nil {
		t.Fatal(err)
	}

	if err := WriteConfigFile(path, symlinkWriterLayer()); err != nil {
		t.Fatalf("WriteConfigFile: %v", err)
	}

	if b, err := os.ReadFile(victim); err != nil || string(b) != "keep me" {
		t.Fatalf("the planted temp symlink redirected the write: %q %v", b, err)
	}
	back, exists, err := ReadConfigFile(path)
	if err != nil || !exists || back.Default != "local" {
		t.Fatalf("the config did not land on the path: %v %v %+v", err, exists, back)
	}
}

// WriteConfigFile holds the invariant every writer needs: a providers.toml
// it accepts is one the reader can read back. A layer the parser would refuse
// never lands on disk, so the write cannot lock its own author out of the
// corrective edit (spec §10, §11.3).
func TestWriteConfigFileRefusesALayerTheReaderWouldRefuse(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		p    Provider
		want string
	}{
		{"protocol outside the vocabulary", Provider{ID: "work", Base: "openai", Protocol: "chat-completions"}, "unknown protocol"},
		{"surface outside the vocabulary", Provider{ID: "work", Base: "openai", Surface: "compat"}, "unknown surface"},
		{"unterminated variable reference", Provider{ID: "work", Base: "openai", CredentialHeaders: map[string]string{"Authorization": "Bearer ${TOKEN"}}, "credential_headers"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "providers.toml")
			err := WriteConfigFile(path, &Layer{Tag: LayerConfig, Providers: map[string]Provider{"work": tt.p}})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("WriteConfigFile = %v, want an error mentioning %q", err, tt.want)
			}
			// The refusal is about the candidate config, which is what lets a
			// caller answer "your entry is invalid" rather than "the disk
			// failed" (spec §11.3).
			if !errors.Is(err, ErrConfigUnloadable) {
				t.Fatalf("WriteConfigFile = %v, want it to wrap ErrConfigUnloadable", err)
			}
			if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("a refused write reached disk (stat err = %v)", statErr)
			}
		})
	}
}

// A filesystem failure is not a refusal of the caller's entry: it must not
// wrap ErrConfigUnloadable, or every caller reports a full disk as bad input.
func TestWriteConfigFileDiskFailureIsNotAConfigRefusal(t *testing.T) {
	t.Parallel()
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &Layer{Tag: LayerConfig, Providers: map[string]Provider{"work": {ID: "work", Base: "openai"}}}
	err := WriteConfigFile(filepath.Join(blocker, "providers.toml"), l)
	if err == nil {
		t.Fatal("writing under a regular file must fail")
	}
	if errors.Is(err, ErrConfigUnloadable) {
		t.Fatalf("a disk failure must not read as a config refusal: %v", err)
	}
}

func TestValidInstanceName(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]bool{"work": true, "kimi-for-coding": true, "a.b_c": true, "Work": false, "a/b": false, "": false, "-x": false} {
		if got := ValidInstanceName(name); got != want {
			t.Fatalf("%q: got %v want %v", name, got, want)
		}
	}
}

func TestReadConfigFileReportsOldSchema(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "providers.toml")
	if err := os.WriteFile(path, []byte("default = \"openai\"\n[instances.openai]\ntype = \"openai\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := ReadConfigFile(path)
	if !errors.Is(err, ErrOldSchema) {
		t.Fatalf("want ErrOldSchema, got %v", err)
	}
}

func TestMarshalConfig_StampsSchemaTwo(t *testing.T) {
	t.Parallel()
	data, err := MarshalConfig(&Layer{Default: "openai"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "schema = 2") {
		t.Fatalf("marshalled config must declare schema = 2:\n%s", data)
	}
	if _, err := ParseConfig(data); err != nil {
		t.Fatalf("stamped config must round-trip: %v", err)
	}
}

// A directory that can be searched and written but not read lets the rename
// land and then fails the directory sync. The new file is what readers see, so
// the write is a success for callers that reload from it.
func TestWriteConfigFileDirectorySyncFailureAfterTheRenameIsNotAFailedWrite(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("needs a directory the process cannot open for reading")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "providers.toml")
	if err := os.WriteFile(path, []byte("schema = 2\ndefault = \"old\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	if err := WriteConfigFile(path, symlinkWriterLayer()); err != nil {
		t.Fatalf("WriteConfigFile: %v", err)
	}

	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	back, exists, err := ReadConfigFile(path)
	if err != nil || !exists || back.Default != "local" {
		t.Fatalf("read back: %v %v %+v", err, exists, back)
	}
}

// Every field the schema reads from providers.toml must come back out of
// MarshalConfig, so a writer that forgets a key cannot silently drop what the
// user configured. The expected values are the reflection-filled Provider and
// Model; the written bytes decode through the schema structs without the
// parser's vocabulary checks, which the placeholder values would fail.
func TestMarshalConfigWritesEveryProviderAndModelField(t *testing.T) {
	t.Parallel()
	var provider Provider
	fillEveryField(reflect.ValueOf(&provider).Elem())
	var model, glob Model
	fillEveryField(reflect.ValueOf(&model).Elem())
	fillEveryField(reflect.ValueOf(&glob).Elem())

	// Fields the config writer never emits: the overlay-only keys, the
	// provider id (the table name), a row's id (its key), and in-memory state.
	provider.ID, provider.Implicit, provider.Name, provider.Doc, provider.Hidden = "", nil, "", "", false
	provider.notes = nil
	for _, m := range []*Model{&model, &glob} {
		m.ID, m.Status, m.Hidden = "", "", false
	}
	provider.Models = map[string]Model{"row": model}

	data, err := MarshalConfig(&Layer{
		Default:   "p",
		TopGlobs:  map[string]Model{"glob-*": glob},
		Providers: map[string]Provider{"p": provider},
	})
	if err != nil {
		t.Fatalf("MarshalConfig: %v", err)
	}
	var doc fileSchema
	if _, err := toml.Decode(string(data), &doc); err != nil {
		t.Fatalf("decode written config: %v\n%s", err, data)
	}

	got := doc.Providers["p"]
	wantProvider, gotProvider := reflect.ValueOf(provider), reflect.ValueOf(got)
	for field := range gotProvider.Type().Fields() {
		if field.Anonymous || field.Name == "Models" { // compared below
			continue
		}
		if want := wantProvider.FieldByName(field.Name); !reflect.DeepEqual(want.Interface(), gotProvider.FieldByIndex(field.Index).Interface()) {
			t.Errorf("Provider.%s written as %#v, want %#v", field.Name, gotProvider.FieldByIndex(field.Index).Interface(), want.Interface())
		}
	}
	if gotTransport := got.transport(); !reflect.DeepEqual(gotTransport, provider.Transport) {
		t.Errorf("provider transport written as %+v, want %+v", gotTransport, provider.Transport)
	}
	if !reflect.DeepEqual(got.Caps, provider.Caps) {
		t.Errorf("provider caps written as %+v, want %+v", got.Caps, provider.Caps)
	}
	if gotRow := got.Models["row"].model(""); !reflect.DeepEqual(gotRow, model) {
		t.Errorf("provider model row written as %+v, want %+v", gotRow, model)
	}
	if gotGlob := doc.Models["glob-*"].model(""); !reflect.DeepEqual(gotGlob, glob) {
		t.Errorf("top-level glob row written as %+v, want %+v", gotGlob, glob)
	}
	if doc.Default != "p" {
		t.Errorf("default written as %q, want p", doc.Default)
	}
}
