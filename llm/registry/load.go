package registry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/execsupport/componentlog"
)

// CredentialSource is the credentials-store view the registry needs: the
// file-layer entry stored under an instance name (spec §10). Environment
// lookups are the registry's own job.
type CredentialSource interface {
	Lookup(instance string) (value string, ok bool)
}

// Fetcher fetches models.dev for the runtime cache (spec §6.4). notModified
// is true when the server answered 304 for etag.
type Fetcher func(ctx context.Context, etag string) (body []byte, newEtag string, notModified bool, err error)

// Option configures Load.
type Option func(*options)

type options struct {
	configPath  string
	configSet   bool
	noUserLayer bool
	stateRoot   string
	env         func(string) (string, bool)
	creds       CredentialSource
	fetcher     Fetcher
	offline     *bool
	instances   map[string]Provider
	snapshot    []byte
	overlay     []byte
	log         *slog.Logger
	noCache     bool
}

var loadEmbeddedOverlay = sync.OnceValues(func() (*Layer, error) {
	return ParseOverlay(EmbeddedOverlay())
})

const maxRuntimeCatalogCacheEntries = 8

type runtimeCatalogEntry struct {
	info      os.FileInfo
	providers []Provider
	curated   *Registry
	lastUsed  uint64
}

var runtimeCatalogMemo = struct {
	mu      sync.Mutex
	seq     uint64
	entries map[string]*runtimeCatalogEntry
}{
	entries: map[string]*runtimeCatalogEntry{},
}

var (
	parseRuntimeCatalog = FromModelsDev
	mergeRuntimeCatalog = mergeCurated
)

func runtimeCatalogKey(jsonPath string) string {
	if abs, err := filepath.Abs(jsonPath); err == nil {
		return abs
	}
	return filepath.Clean(jsonPath)
}

func fileChangeTimeStamp(info os.FileInfo) (sec, nsec int64, ok bool) {
	if info == nil || info.Sys() == nil {
		return 0, 0, false
	}
	value := reflect.Indirect(reflect.ValueOf(info.Sys()))
	if !value.IsValid() || value.Kind() != reflect.Struct {
		return 0, 0, false
	}
	for _, name := range []string{"Ctim", "Ctimespec"} {
		field := value.FieldByName(name)
		if !field.IsValid() || field.Kind() != reflect.Struct {
			continue
		}
		secField := field.FieldByName("Sec")
		nsecField := field.FieldByName("Nsec")
		if secField.IsValid() && nsecField.IsValid() {
			return secField.Int(), nsecField.Int(), true
		}
	}
	return 0, 0, false
}

func sameRuntimeCatalogFile(cached, current os.FileInfo) bool {
	if cached == nil ||
		current == nil ||
		cached.Size() != current.Size() ||
		cached.Mode() != current.Mode() ||
		!cached.ModTime().Equal(current.ModTime()) ||
		!os.SameFile(cached, current) {
		return false
	}
	cSec, cNsec, cOK := fileChangeTimeStamp(cached)
	curSec, curNsec, curOK := fileChangeTimeStamp(current)
	return cOK == curOK && cSec == curSec && cNsec == curNsec
}

func (e *runtimeCatalogEntry) matches(info os.FileInfo) bool {
	return e != nil && sameRuntimeCatalogFile(e.info, info)
}

func lookupRuntimeCatalog(key string, info os.FileInfo) ([]Provider, *Registry, bool) {
	runtimeCatalogMemo.mu.Lock()
	defer runtimeCatalogMemo.mu.Unlock()
	entry, ok := runtimeCatalogMemo.entries[key]
	if !ok || !entry.matches(info) {
		return nil, nil, false
	}
	runtimeCatalogMemo.seq++
	entry.lastUsed = runtimeCatalogMemo.seq
	return entry.providers, entry.curated, true
}

func storeRuntimeCatalog(key string, info os.FileInfo, providers []Provider, curated *Registry) {
	runtimeCatalogMemo.mu.Lock()
	defer runtimeCatalogMemo.mu.Unlock()
	runtimeCatalogMemo.seq++
	if existing, ok := runtimeCatalogMemo.entries[key]; ok && existing.matches(info) {
		existing.lastUsed = runtimeCatalogMemo.seq
		if existing.curated == nil && curated != nil {
			existing.curated = curated
		}
		return
	}
	if len(runtimeCatalogMemo.entries) >= maxRuntimeCatalogCacheEntries {
		var evictKey string
		var evictSeq uint64
		for k, e := range runtimeCatalogMemo.entries {
			if k == key {
				evictKey = k
				break
			}
			if evictKey == "" || e.lastUsed < evictSeq {
				evictKey = k
				evictSeq = e.lastUsed
			}
		}
		if evictKey != "" {
			delete(runtimeCatalogMemo.entries, evictKey)
		}
	}
	runtimeCatalogMemo.entries[key] = &runtimeCatalogEntry{
		info:      info,
		providers: providers,
		curated:   curated,
		lastUsed:  runtimeCatalogMemo.seq,
	}
}

func evictRuntimeCatalog(key string) {
	runtimeCatalogMemo.mu.Lock()
	delete(runtimeCatalogMemo.entries, key)
	runtimeCatalogMemo.mu.Unlock()
}

func readCacheMeta(stateRoot string) (string, Meta, bool) {
	if stateRoot == "" {
		return "", Meta{}, false
	}
	jsonPath, metaPath := cachePaths(stateRoot)
	metaRaw, err := os.ReadFile(metaPath)
	if err != nil {
		return "", Meta{}, false
	}
	meta, err := ParseMeta(metaRaw)
	if err != nil {
		return "", Meta{}, false
	}
	return jsonPath, meta, true
}

func readRuntimeCatalogFile(jsonPath string) ([]byte, os.FileInfo, error) {
	f, err := os.Open(jsonPath)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, nil, err
	}
	return raw, info, nil
}

// loadEmbeddedCurated builds the shared curated registry from embedded provider
// heads and the embedded overlay; each provider's models are parsed and merged
// lazily on first access through its shared *lazyModels. Every load in the
// process shares its records, so nothing may write to one.
var loadEmbeddedCurated = sync.OnceValues(func() (*Registry, error) {
	snap, err := getEmbeddedRaw()
	if err != nil {
		return nil, err
	}
	heads, err := scanModelsDevHeads(snap.data)
	if err != nil {
		return nil, err
	}
	ov, err := loadEmbeddedOverlay()
	if err != nil {
		return nil, err
	}
	return mergeCuratedLazy(heads, ov)
})

// WithConfigPath reads providers.toml from path instead of
// EVENER_PROVIDERS_CONFIG / the default config root.
func WithConfigPath(path string) Option {
	return func(o *options) { o.configPath, o.configSet = path, true }
}

// WithNoUserLayer loads no providers.toml at all (spec §10's "present and
// empty" state, forced).
func WithNoUserLayer() Option { return func(o *options) { o.noUserLayer = true } }

// WithStateRoot sets the state root that holds catalog/ (spec §6.4).
func WithStateRoot(dir string) Option { return func(o *options) { o.stateRoot = dir } }

// WithEnv replaces os.LookupEnv for every environment read.
func WithEnv(lookup func(string) (string, bool)) Option { return func(o *options) { o.env = lookup } }

// WithCredentials supplies the credentials store's file layer.
func WithCredentials(c CredentialSource) Option { return func(o *options) { o.creds = c } }

// WithFetcher injects the models.dev fetcher and, on its own, opts a test
// back into the refresh path (spec §6.4).
func WithFetcher(f Fetcher) Option { return func(o *options) { o.fetcher = f } }

// WithOffline sets whether Load may start the background refresh.
func WithOffline(offline bool) Option { return func(o *options) { o.offline = &offline } }

// WithInstances injects named instances before layering (spec §5.2); they
// behave like [providers.X] entries and shadow file entries of the same name.
// Load reads but does not recursively snapshot the supplied reference-valued
// fields, so callers must not mutate them while the loaded Registry is in use.
func WithInstances(instances map[string]Provider) Option {
	return func(o *options) { o.instances = instances }
}

// WithSnapshot replaces the embedded models.dev JSON (tests).
func WithSnapshot(raw []byte) Option { return func(o *options) { o.snapshot = raw } }

// WithoutCache ignores the runtime catalog cache so the load reflects the
// snapshot alone: the refresh validation checks the candidate body, and the
// snapshot report reads what ships in the binary.
func WithoutCache() Option { return func(o *options) { o.noCache = true } }

// WithOverlay replaces the embedded curated overlay (tests).
func WithOverlay(data []byte) Option { return func(o *options) { o.overlay = data } }

// WithLogger receives the messages a failed background refresh produces
// (default: the "[registry] " component logger on stderr).
func WithLogger(log *slog.Logger) Option { return func(o *options) { o.log = log } }

// ProviderLoadError reports a user-layer [providers.<name>] entry that failed
// to load or validate. Load isolates the broken entry so unrelated providers
// remain usable; lookups targeting Provider surface this error directly.
type ProviderLoadError struct {
	Provider string
	Err      error
}

func (e *ProviderLoadError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *ProviderLoadError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Registry is the loaded, layered provider registry (spec §5). It is
// immutable after Load except for the live listings Resolve consults.
type Registry struct {
	presets        map[string]Transport
	defaultOrder   []string
	topGlobs       map[string]map[string]Model // layer tag → glob rows
	curated        map[string]*record          // registry ids (layers 1–3)
	explicit       map[string]*record          // user-layer and injected instances
	broken         map[string]error            // isolated user-layer entries that failed load/validation
	userDefault    string
	userNote       string
	userConfigPath string
	userConfig     []byte
	userLayer      *Layer
	env            func(string) (string, bool)
	creds          CredentialSource
	stateRoot      string
	catalogTag     string
	catalogMeta    Meta
	warnings       []string
	instances      map[string]*instance
	liveMu         sync.RWMutex
	live           map[string]liveListing
	refreshStarted bool
	refreshDone    chan struct{}
}

// record is one merged provider: its head (scalar fields folded across the
// base chain and the layers) plus the per-layer capability contributions
// that Resolve replays in order (spec §4.1, §4.2).
type record struct {
	name       string
	providerID string
	curated    bool
	injected   bool
	head       Provider             // its Models stay nil: rows holds them
	lazy       *lazyModels          // non-nil on shared embedded curated records; rows/layers stay nil
	rows       map[string]mergedRow // exact and glob rows folded across layers
	userVars   map[string]string
	layers     []capLayer
	notes      []string
	// implicitShadow is a control-only override of a curated implicit provider.
	implicitShadow bool

	ownBaseURL   string   // a literal base_url set by the config layer (endpoint stop, spec §10)
	ownAPIKeyEnv []string // api_key_env set by the config layer (survives the endpoint stop)
}

// lazyModels holds the per-provider model materialization state shared across
// every Registry produced by Load on the embedded catalog. Stored behind a
// pointer so shallow-copying record in Load stays race-free.
type tplVarsCache struct {
	referenced []string
	mapped     map[string]string
}

type lazyModels struct {
	registry     *Registry
	id           string
	headProtocol string
	headLayers   []capLayer // provider-level layers (rows nil) for ResolveInstance without model parsing
	base         *record
	hasUp        bool
	upSpans      []jsonSpan
	upHead       Provider
	hasOv        bool
	ovHead       Provider
	inheritMatch []string

	// tplVarsOnce caches URL template placeholders and vars_env mappings from
	// row transports without materializing parsedRows or layers.
	tplVarsOnce sync.Once
	tplVars     tplVarsCache
	tplVarsOK   bool

	// parseOnce builds parsedRows and layers without inspecting cross-provider
	// aliases. Because base chains are validated acyclic at merge time,
	// parseOnce cannot deadlock.
	parseOnce  sync.Once
	parsedRows map[string]mergedRow
	layers     []capLayer
	parseErr   error

	// validateOnce checks field tables and alias targets against other
	// records' parsed (not validated) rows, so mutual cross-provider aliases
	// cannot deadlock. validated is stored true after rows, warnings, and
	// validateErr are finalized so Registry.Warnings reads them lock-free
	// without forcing unmaterialized providers to load.
	validateOnce sync.Once
	validated    atomic.Bool
	rows         map[string]mergedRow
	warnings     []string
	validateErr  error
}

// buildParsed folds lm's base chain, upstream models, and overlay models into
// a fresh record without calling parseOnce or publishing to lm. When ephemeral
// is non-nil, unmaterialized lazy bases are resolved into ephemeral as well so
// callers can inspect a provider's default row without pinning any catalog.
func (lm *lazyModels) buildParsed(ephemeral map[string]*record) (*record, error) {
	tmp := &record{
		name:       lm.id,
		providerID: lm.id,
		curated:    true,
		head:       Provider{ID: lm.id},
		rows:       map[string]mergedRow{},
	}
	if lm.base != nil {
		var (
			baseRows   map[string]mergedRow
			baseLayers []capLayer
		)
		if ephemeral != nil && lm.base.lazy != nil && !lm.base.lazy.validated.Load() {
			baseTmp, ok := ephemeral[lm.base.name]
			if !ok {
				var err error
				baseTmp, err = lm.base.lazy.buildParsed(ephemeral)
				if err != nil {
					return nil, fmt.Errorf("providers.%s: base %s: %w", lm.id, lm.base.name, err)
				}
				baseTmp.head = lm.base.head
				ephemeral[lm.base.name] = baseTmp
			}
			baseRows, baseLayers = baseTmp.rows, baseTmp.layers
		} else {
			baseRows, baseLayers = lm.base.parsedState()
			if lm.base.lazy != nil && lm.base.lazy.parseErr != nil {
				return nil, fmt.Errorf("providers.%s: base %s: %w", lm.id, lm.base.name, lm.base.lazy.parseErr)
			}
		}
		tmp.inheritHead(lm.base)
		tmp.inheritRows(baseRows, baseLayers)
		tmp.keepInheritedRows(lm.inheritMatch)
	}
	if lm.hasUp {
		up := lm.upHead
		if len(lm.upSpans) > 0 {
			snap, err := getEmbeddedRaw()
			if err != nil {
				return nil, err
			}
			models, err := parseProviderModels(snap.data, lm.upSpans, lm.id)
			if err != nil {
				return nil, err
			}
			up.Models = models
		} else {
			up.Models = map[string]Model{}
		}
		if err := tmp.fold(up, lm.registry.catalogTag, lm.registry.presets); err != nil {
			return nil, err
		}
	}
	if lm.hasOv {
		if err := tmp.fold(lm.ovHead, LayerOverlay, lm.registry.presets); err != nil {
			return nil, err
		}
	}
	return tmp, nil
}

func (lm *lazyModels) parse() {
	tmp, err := lm.buildParsed(nil)
	if err != nil {
		lm.parseErr = err
		return
	}
	lm.parsedRows = tmp.rows
	lm.layers = tmp.layers
}

func (lm *lazyModels) validate() {
	lm.parseOnce.Do(lm.parse)
	if lm.parseErr != nil {
		lm.validateErr = lm.parseErr
		componentlog.New("registry").Warn("lazy curated catalog parse failed", "provider", lm.id, "err", lm.parseErr)
		lm.validated.Store(true)
		return
	}
	rows := lm.parsedRows
	var copied bool
	warnings, err := validateRecordWith(
		"providers."+lm.id,
		lm.headProtocol,
		rows,
		lm.layers,
		func(id string) (map[string]mergedRow, error) {
			prov, ok := lm.registry.curated[id]
			if !ok {
				return nil, nil
			}
			pr, _ := prov.parsedState()
			if prov.lazy != nil && prov.lazy.parseErr != nil {
				return nil, prov.lazy.parseErr
			}
			return pr, nil
		},
		func(string) bool { return false },
		func(id string, row mergedRow) {
			if !copied {
				rows = maps.Clone(rows)
				copied = true
			}
			rows[id] = row
		},
	)
	if err != nil {
		// Do not publish partially mutated rows from a failed validation pass.
		lm.rows = lm.parsedRows
		componentlog.New("registry").Warn("lazy curated catalog validation failed", "provider", lm.id, "err", err)
	} else {
		lm.rows = rows
	}
	lm.warnings = warnings
	lm.validateErr = err
	lm.validated.Store(true)
}

func (rec *record) parsedState() (map[string]mergedRow, []capLayer) {
	if rec.lazy == nil {
		return rec.rows, rec.layers
	}
	rec.lazy.parseOnce.Do(rec.lazy.parse)
	return rec.lazy.parsedRows, rec.lazy.layers
}

func (rec *record) modelState() (map[string]mergedRow, []capLayer) {
	if rec.lazy == nil {
		return rec.rows, rec.layers
	}
	rec.lazy.validateOnce.Do(rec.lazy.validate)
	return rec.lazy.rows, rec.lazy.layers
}

func (rec *record) getRows() map[string]mergedRow {
	rows, _ := rec.modelState()
	return rows
}

func (rec *record) providerLayers() []capLayer {
	if rec.lazy != nil {
		return rec.lazy.headLayers
	}
	return rec.layers
}

func (rec *record) getLayers() []capLayer {
	_, layers := rec.modelState()
	return layers
}

// mergedRow is a model row folded across a record's layers. It is Model without
// Caps: a row's capabilities stay in the layers, which Resolve replays. A
// registry holds thousands of these for as long as the process lives, and an
// empty Caps would be most of each one.
type mergedRow struct {
	ID        string
	WireID    string
	AliasOf   string
	Family    string
	Protocol  string
	Transport *Transport
	Headers   map[string]string
	Surface   string
	Status    string
	Hidden    bool
	Disabled  *bool
}

// model returns the row as a Model that shares its transport and headers. A
// caller that edits those takes it from cloneRow's copy.
func (row mergedRow) model() Model {
	return Model{
		ID: row.ID, WireID: row.WireID, AliasOf: row.AliasOf, Family: row.Family,
		Protocol: row.Protocol, Transport: row.Transport, Headers: row.Headers,
		Surface: row.Surface, Status: row.Status, Hidden: row.Hidden, Disabled: row.Disabled,
	}
}

// capLayer is one layer's contribution to a record. own is true for the
// layers the record itself contributed (false for layers copied from its
// base chain), which is what "own layers" means in spec §10.
//
// rows borrows the layer's Provider.Models map read-only: the folded record
// never edits it, and keepInheritedRows rebuilds a narrowed map instead of
// deleting entries from this one. Any future writer must replace the map
// rather than mutate it, because the same map may belong to a cached
// provider or the injected source.
type capLayer struct {
	tag         string
	owner       string
	own         bool
	protocol    string
	provider    Caps
	rows        map[string]Model
	resetFields bool
}

func defaultOptions() *options {
	return &options{env: os.LookupEnv, log: componentlog.New("registry")}
}

// defaultConfigRoot resolves the registry's config root from its injected
// environment function so tests do not depend on the process environment.
// It is absolute or empty (userdirs.ConfigRoot): an unset or relative HOME
// leaves the root unavailable rather than resolving it against the process
// working directory.
func defaultConfigRoot(env func(string) (string, bool)) string {
	xdg, _ := env("XDG_CONFIG_HOME")
	return userdirs.ConfigRoot(xdg, func() (string, error) {
		home, _ := env("HOME")
		return home, nil
	})
}

// defaultStateRoot resolves the registry's state root from its injected
// environment function (userdirs.StateRoot), so tests do not depend on the
// process environment. It is empty when neither XDG_STATE_HOME nor HOME is
// there: a registry with no state root runs from the embedded catalog and has
// no runtime cache or OAuth records. Callers that need the state root
// (cmdutil.LoadRegistry) resolve it themselves and report the error.
func defaultStateRoot(env func(string) (string, bool)) string {
	xdg, _ := env("XDG_STATE_HOME")
	root, err := userdirs.StateRoot(xdg, func() (string, error) {
		home, _ := env("HOME")
		return home, nil
	})
	if err != nil {
		return ""
	}
	return root
}

// Load assembles the registry from the embedded snapshot, the curated
// overlay, and the user layer (spec §5). A newer runtime cache replaces the
// embedded snapshot, and a stale cache starts the background refresh unless
// the load is offline (spec §6.4).
func Load(opts ...Option) (*Registry, error) {
	o := defaultOptions()
	for _, opt := range opts {
		opt(o)
	}
	if o.stateRoot == "" {
		o.stateRoot = defaultStateRoot(o.env)
	}
	r := &Registry{
		presets: map[string]Transport{}, topGlobs: map[string]map[string]Model{},
		curated: map[string]*record{}, explicit: map[string]*record{},
		broken: map[string]error{},
		env:    o.env, creds: o.creds, stateRoot: o.stateRoot,
	}
	var upstream []Provider
	meta := Meta{}
	if o.snapshot == nil {
		var err error
		meta, err = embeddedMeta()
		if err != nil {
			return nil, err
		}
	}
	r.catalogTag, r.catalogMeta = LayerSnapshot, meta
	var cachedCurated *Registry
	var cachedKey string
	var cachedInfo os.FileInfo
	if !o.noCache {
		if jsonPath, cachedMeta, ok := readCacheMeta(o.stateRoot); ok && cachedMeta.FetchedAt.After(meta.FetchedAt) {
			if info, statErr := os.Stat(jsonPath); statErr == nil {
				key := runtimeCatalogKey(jsonPath)
				if providers, curated, hit := lookupRuntimeCatalog(key, info); hit {
					upstream = providers
					cachedCurated = curated
					cachedKey, cachedInfo = key, info
					r.catalogTag, r.catalogMeta = LayerCache, cachedMeta
				} else if cachedRaw, readInfo, readErr := readRuntimeCatalogFile(jsonPath); readErr == nil {
					if providers, curated, hit := lookupRuntimeCatalog(key, readInfo); hit {
						upstream = providers
						cachedCurated = curated
						cachedKey, cachedInfo = key, readInfo
						r.catalogTag, r.catalogMeta = LayerCache, cachedMeta
					} else if candidate, parseErr := parseRuntimeCatalog(cachedRaw); parseErr != nil {
						evictRuntimeCatalog(key)
						r.warnings = append(r.warnings, fmt.Sprintf("ignoring corrupt catalog cache %s: %v", jsonPath, parseErr))
					} else {
						upstream = candidate
						cachedKey, cachedInfo = key, readInfo
						r.catalogTag, r.catalogMeta = LayerCache, cachedMeta
						storeRuntimeCatalog(key, readInfo, candidate, nil)
					}
				}
			}
		}
	}
	merge := loadEmbeddedCurated
	if cachedCurated != nil && o.overlay == nil {
		merge = func() (*Registry, error) { return cachedCurated, nil }
	} else if upstream != nil || o.snapshot != nil || o.overlay != nil {
		switch {
		case upstream != nil:
		case o.snapshot != nil:
			var err error
			upstream, err = FromModelsDev(o.snapshot)
			if err != nil {
				return nil, err
			}
		default:
			raw, _, err := EmbeddedSnapshot()
			if err != nil {
				return nil, err
			}
			upstream, err = FromModelsDev(raw)
			if err != nil {
				return nil, err
			}
		}
		ov, err := loadEmbeddedOverlay()
		if o.overlay != nil {
			ov, err = ParseOverlay(o.overlay)
		}
		if err != nil {
			return nil, err
		}
		merge = func() (*Registry, error) {
			merged, err := mergeRuntimeCatalog(upstream, r.catalogTag, ov)
			if err == nil && r.catalogTag == LayerCache && o.overlay == nil && cachedKey != "" && cachedInfo != nil {
				storeRuntimeCatalog(cachedKey, cachedInfo, upstream, merged)
			}
			return merged, err
		}
	}

	user, note, err := r.loadUserLayer(o)
	if err != nil {
		return nil, err
	}
	r.userNote = note
	if len(o.instances) > 0 {
		if user == nil {
			user = &Layer{Tag: LayerConfig, Providers: map[string]Provider{}}
		}
		for name, p := range o.instances {
			p.ID = name
			user.Providers[name] = p
		}
	}
	if user != nil {
		r.userDefault = user.Default
		r.topGlobs[LayerConfig] = user.TopGlobs
	}

	merged, err := merge()
	if err != nil {
		return nil, err
	}
	r.presets, r.defaultOrder, r.topGlobs[LayerOverlay] = merged.presets, merged.defaultOrder, merged.topGlobs[LayerOverlay]
	r.warnings = append(r.warnings, merged.warnings...)
	for id, rec := range merged.curated {
		// The head's Hidden follows this load's environment; the rest of the
		// record stays shared.
		own := *rec
		r.curated[id] = &own
	}
	if user != nil {
		names := make([]string, 0, len(user.Providers))
		for name := range user.Providers {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			rec, err := r.instanceRecord(user.Providers[name])
			if err == nil {
				err = r.validateRecord(rec)
			}
			if err != nil {
				loadErr := &ProviderLoadError{Provider: name, Err: err}
				r.broken[name] = loadErr
				r.warnings = append(r.warnings, loadErr.Error())
				continue
			}
			if o.instances != nil {
				_, rec.injected = o.instances[name]
			}
			rec.implicitShadow = r.retainsImplicitShadow(user.Providers[name])
			r.explicit[name] = rec
		}
	}
	for _, rec := range r.allRecords() {
		r.computeHidden(rec)
	}
	r.computeInstances()
	if err := r.validateDefault(); err != nil {
		return nil, err
	}
	r.maybeStartRefresh(o)
	return r, nil
}

// mergeCurated merges and validates layers 1–3: the registry ids of an upstream
// catalog and an overlay. The result holds no environment, credential or user
// layer, so equal inputs give equal records.
func mergeCurated(upstream []Provider, tag string, ov *Layer) (*Registry, error) {
	upstreamByID := make(map[string]Provider, len(upstream))
	for _, p := range upstream {
		upstreamByID[p.ID] = p
	}
	r, err := mergeCuratedSource(curatedSource{upstream: upstreamByID}, tag, ov)
	if err != nil {
		return nil, err
	}
	for _, id := range sortedKeys(r.curated) {
		if err := r.validateRecord(r.curated[id]); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// mergeCuratedLazy merges and validates provider heads for layers 1–3
// without parsing or folding upstream models. Each record's models are parsed,
// folded, and validated lazily on first access through its shared *lazyModels.
func mergeCuratedLazy(heads []providerHeadEntry, ov *Layer) (*Registry, error) {
	headsByID := make(map[string]providerHeadEntry, len(heads))
	for _, h := range heads {
		headsByID[h.id] = h
	}
	return mergeCuratedSource(curatedSource{heads: headsByID, lazy: true}, LayerSnapshot, ov)
}

type curatedSource struct {
	upstream map[string]Provider
	heads    map[string]providerHeadEntry
	lazy     bool
}

func mergeCuratedSource(src curatedSource, tag string, ov *Layer) (*Registry, error) {
	r := &Registry{
		presets: ov.Transports, defaultOrder: ov.DefaultOrder,
		topGlobs: map[string]map[string]Model{LayerOverlay: ov.TopGlobs},
		curated:  map[string]*record{}, catalogTag: tag,
	}
	ids := make([]string, 0, len(src.upstream)+len(src.heads)+len(ov.Providers))
	seen := make(map[string]bool, len(src.upstream)+len(src.heads)+len(ov.Providers))
	addID := func(id string) {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for id := range src.upstream {
		addID(id)
	}
	for id := range src.heads {
		addID(id)
	}
	for id := range ov.Providers {
		addID(id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if _, err := r.curatedRecord(id, src, ov, map[string]bool{}); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// retainsImplicitShadow is deliberately narrower than "has a user entry":
// only availability and model disabled flags preserve the curated implicit
// lifecycle. Endpoint, credential, and model-fact overrides remain explicit.
func (r *Registry) retainsImplicitShadow(p Provider) bool {
	curated, ok := r.curated[p.ID]
	if !ok || curated.head.Implicit == nil || !*curated.head.Implicit {
		return false
	}
	if p.Base != "" || p.InheritModels != nil || len(p.InheritModelsMatching) > 0 ||
		p.Implicit != nil || p.Name != "" || p.Doc != "" || p.Protocol != "" || p.Surface != "" || p.Family != "" ||
		p.APIKey != "" || p.APIKeyEnv != nil || len(p.Headers) > 0 || len(p.CredentialHeaders) > 0 ||
		p.DefaultModel != "" || p.CheapModel != "" || !reflect.DeepEqual(p.Transport, Transport{}) || !reflect.DeepEqual(p.Caps, Caps{}) {
		return false
	}
	for _, row := range p.Models {
		if !reflect.DeepEqual(row, Model{ID: row.ID, Disabled: row.Disabled}) {
			return false
		}
	}
	return true
}

func (r *Registry) loadUserLayer(o *options) (*Layer, string, error) {
	path := ""
	switch {
	case o.noUserLayer:
		return nil, "user layer: none (disabled)", nil
	case o.configSet:
		path = o.configPath
	default:
		v, ok := o.env("EVENER_PROVIDERS_CONFIG")
		switch {
		case ok && v == "":
			return nil, "user layer: none (EVENER_PROVIDERS_CONFIG is empty)", nil
		case ok:
			path = v
		default:
			root := defaultConfigRoot(o.env)
			if root == "" {
				return nil, "user layer: none (no config root)", nil
			}
			path = filepath.Join(root, "providers.toml")
		}
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Sprintf("user layer: none (%s does not exist)", path), nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("read %s: %w", path, err)
	}
	l, err := ParseConfig(data)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", path, err)
	}
	r.userConfigPath, r.userConfig, r.userLayer = path, data, cloneLayerView(l)
	return l, "user layer: " + path, nil
}

func (r *Registry) allRecords() []*record {
	out := make([]*record, 0, len(r.curated)+len(r.explicit))
	for _, id := range sortedKeys(r.curated) {
		out = append(out, r.curated[id])
	}
	for _, name := range sortedKeys(r.explicit) {
		out = append(out, r.explicit[name])
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// curatedRecord builds (memoized) the merged record of a registry id:
// its base chain first, then its upstream entry, then its overlay entry.
// When src.lazy is true, upstream models stay unparsed and rows/layers are
// deferred to rec.lazy.
func (r *Registry) curatedRecord(id string, src curatedSource, ov *Layer, visiting map[string]bool) (*record, error) {
	if rec, ok := r.curated[id]; ok {
		return rec, nil
	}
	if visiting[id] {
		return nil, fmt.Errorf("providers.%s: base cycle", id)
	}
	visiting[id] = true
	ovp, hasOv := ov.Providers[id]
	var (
		upHead  Provider
		upSpans []jsonSpan
		hasUp   bool
	)
	if src.lazy {
		entry, ok := src.heads[id]
		upHead, upSpans, hasUp = entry.head, entry.modelsSpans, ok
	} else {
		upHead, hasUp = src.upstream[id]
	}
	if !hasUp && !hasOv {
		return nil, fmt.Errorf("unknown provider %q", id)
	}
	rec := &record{name: id, providerID: id, curated: true, head: Provider{ID: id}}
	var base *record
	if hasOv && ovp.Base != "" {
		var err error
		base, err = r.curatedRecord(ovp.Base, src, ov, visiting)
		if err != nil {
			return nil, fmt.Errorf("providers.%s: base: %w", id, err)
		}
	}
	if src.lazy {
		if base != nil {
			rec.inheritHead(base)
			rec.layers = append([]capLayer(nil), base.lazy.headLayers...)
			for i := range rec.layers {
				rec.layers[i].own = false
			}
		}
		lm := &lazyModels{
			registry:     r,
			id:           id,
			base:         base,
			hasUp:        hasUp,
			upSpans:      upSpans,
			hasOv:        hasOv,
			inheritMatch: ovp.InheritModelsMatching,
		}
		if hasUp {
			lm.upHead = upHead
			if err := rec.fold(upHead, r.catalogTag, r.presets); err != nil {
				return nil, err
			}
		}
		if hasOv {
			ovHead := ovp
			ovHead.Models = nil
			lm.ovHead = ovp
			if err := rec.fold(ovHead, LayerOverlay, r.presets); err != nil {
				return nil, err
			}
		}
		if rec.head.Protocol != "" {
			for _, layer := range rec.layers {
				if !layer.own {
					continue
				}
				if err := ValidateFields(layer.provider.Fields, rec.head.Protocol, layer.tag+" providers."+rec.name); err != nil {
					return nil, err
				}
			}
		}
		lm.headLayers = rec.layers
		lm.headProtocol = rec.head.Protocol
		// Keep model-less head layers on lm.headLayers so ResolveInstance can
		// fold provider caps without materializing lazy model catalogs.
		rec.layers = nil
		rec.lazy = lm
		r.curated[id] = rec
		return rec, nil
	}
	rec.rows = map[string]mergedRow{}
	if base != nil {
		rec.inherit(base)
		rec.keepInheritedRows(ovp.InheritModelsMatching)
	}
	if hasUp {
		if err := rec.fold(upHead, r.catalogTag, r.presets); err != nil {
			return nil, err
		}
	}
	if hasOv {
		if err := rec.fold(ovp, LayerOverlay, r.presets); err != nil {
			return nil, err
		}
	}
	r.curated[id] = rec
	return rec, nil
}

// instanceRecord builds a user-layer instance: an explicit base wins over a
// name match; base names resolve against the curated registry only (spec §4.2).
func (r *Registry) instanceRecord(p Provider) (*record, error) {
	rec := &record{name: p.ID, head: Provider{ID: p.ID}, rows: map[string]mergedRow{}}
	baseID := p.Base
	if baseID == "" {
		if _, ok := r.curated[p.ID]; ok {
			baseID = p.ID
		}
	}
	if baseID != "" {
		base, ok := r.curated[baseID]
		if !ok {
			return nil, fmt.Errorf("providers.%s: base %q is not a registry id", p.ID, baseID)
		}
		if base.lazy != nil {
			base.parsedState()
			if base.lazy.parseErr != nil {
				return nil, fmt.Errorf("providers.%s: base %q: %w", p.ID, baseID, base.lazy.parseErr)
			}
		}
		rec.inherit(base)
		rec.keepInheritedRows(p.InheritModelsMatching)
		rec.providerID = baseID
	}
	if err := rec.fold(p, LayerConfig, r.presets); err != nil {
		return nil, err
	}
	if rec.head.Protocol == "" {
		return nil, fmt.Errorf("providers.%s: no protocol: set protocol = … or base = <registry id>", p.ID)
	}
	if rec.head.Transport.BaseURL == "" {
		return nil, fmt.Errorf("providers.%s: no base URL: set base_url = … or base = <registry id>", p.ID)
	}
	return rec, nil
}

// inheritHead copies the base record's merged head metadata without its rows
// or layers. Implicit, Hidden, and the instance-local availability choice are
// never inherited; ID stays the record's own.
func (rec *record) inheritHead(base *record) {
	h := base.head
	h.ID = rec.name
	h.Implicit = nil
	h.Disabled = nil
	h.Hidden = false
	h.Transport = cloneTransport(base.head.Transport)
	h.Headers = mergeStringMap(nil, base.head.Headers)
	h.CredentialHeaders = mergeStringMap(nil, base.head.CredentialHeaders)
	h.APIKeyEnv = append([]string(nil), base.head.APIKeyEnv...)
	rec.head = h
	rec.userVars = mergeStringMap(nil, base.userVars)
	rec.notes = append([]string(nil), base.notes...)
}

// inheritRows copies base's merged rows and capability layers onto rec,
// marking inherited layers non-own.
func (rec *record) inheritRows(baseRows map[string]mergedRow, baseLayers []capLayer) {
	rec.rows = make(map[string]mergedRow, len(baseRows))
	for id, row := range baseRows {
		rec.rows[id] = cloneRow(row)
	}
	rec.layers = append([]capLayer(nil), baseLayers...)
	for i := range rec.layers {
		rec.layers[i].own = false
	}
}

// inherit copies the base record's merged form (spec §4.2). Implicit,
// Hidden, and the instance-local availability choice are never inherited;
// ID stays the record's own.
func (rec *record) inherit(base *record) {
	rec.inheritHead(base)
	baseRows, baseLayers := base.modelState()
	rec.inheritRows(baseRows, baseLayers)
}

// keepInheritedRows narrows the rows just copied by inherit to those whose
// id matches a pattern (inherit_models_matching). It runs before any of the
// record's own layers fold in, so a provider's own rows — its upstream entry
// or its overlay/user rows — are never subject to the glob. The inherited
// layers' row maps are shared with the base record, so they are rebuilt,
// never edited in place.
func (rec *record) keepInheritedRows(patterns []string) {
	if len(patterns) == 0 {
		return
	}
	for id := range rec.rows {
		if !matchesAnyGlob(patterns, id) {
			delete(rec.rows, id)
		}
	}
	for i := range rec.layers {
		rec.layers[i].rows = keepMatchingRows(rec.layers[i].rows, patterns, rec.rows)
	}
}

func cloneTransport(t Transport) Transport {
	out := t
	out.Vars = mergeStringMap(nil, t.Vars)
	out.VarsEnv = mergeStringMap(nil, t.VarsEnv)
	out.Body = cloneAnyMap(t.Body)
	return out
}

func cloneRow(row mergedRow) mergedRow {
	out := row
	out.Headers = mergeStringMap(nil, row.Headers)
	out.Disabled = clonePointer(row.Disabled)
	if row.Transport != nil {
		t := cloneTransport(*row.Transport)
		out.Transport = &t
	}
	return out
}

func cloneProviderView(p Provider) Provider {
	out := p
	out.InheritModels = clonePointer(p.InheritModels)
	out.InheritModelsMatching = slices.Clone(p.InheritModelsMatching)
	out.Implicit = clonePointer(p.Implicit)
	out.Disabled = clonePointer(p.Disabled)
	out.Transport = cloneTransport(p.Transport)
	out.APIKeyEnv = slices.Clone(p.APIKeyEnv)
	out.Headers = maps.Clone(p.Headers)
	out.CredentialHeaders = maps.Clone(p.CredentialHeaders)
	out.Caps = cloneCaps(p.Caps)
	out.Models = make(map[string]Model, len(p.Models))
	for id, model := range p.Models {
		out.Models[id] = cloneModelView(model)
	}
	out.notes = slices.Clone(p.notes)
	return out
}

func cloneModelView(m Model) Model {
	out := m
	out.Headers = maps.Clone(m.Headers)
	out.Caps = cloneCaps(m.Caps)
	out.Disabled = clonePointer(m.Disabled)
	if m.Transport != nil {
		transport := cloneTransport(*m.Transport)
		out.Transport = &transport
	}
	return out
}

func cloneLayerView(l *Layer) *Layer {
	if l == nil {
		return nil
	}
	out := &Layer{
		Tag:          l.Tag,
		Default:      l.Default,
		DefaultOrder: slices.Clone(l.DefaultOrder),
		Transports:   make(map[string]Transport, len(l.Transports)),
		TopGlobs:     make(map[string]Model, len(l.TopGlobs)),
		Providers:    make(map[string]Provider, len(l.Providers)),
	}
	for k, t := range l.Transports {
		out.Transports[k] = cloneTransport(t)
	}
	for k, m := range l.TopGlobs {
		out.TopGlobs[k] = cloneModelView(m)
	}
	for k, p := range l.Providers {
		out.Providers[k] = cloneProviderView(p)
	}
	return out
}

// CloneLayer returns an independently owned deep copy of l, or nil when l is
// nil. A caller that merges into the result cannot mutate the layer it passed.
func CloneLayer(l *Layer) *Layer { return cloneLayerView(l) }

// AuthoredProvider returns an independently owned copy of the [providers.<name>]
// entry authored in providers.toml, if present.
func (r *Registry) AuthoredProvider(name string) (Provider, bool) {
	if r == nil || r.userLayer == nil {
		return Provider{}, false
	}
	p, ok := r.userLayer.Providers[name]
	if !ok {
		return Provider{}, false
	}
	return cloneProviderView(p), true
}

// AuthoredModel returns an independently owned copy of the exact
// [providers.<name>.models.<model>] row authored in providers.toml, if present.
func (r *Registry) AuthoredModel(name, model string) (Model, bool) {
	if r == nil || r.userLayer == nil || isGlob(model) {
		return Model{}, false
	}
	p, ok := r.userLayer.Providers[name]
	if !ok {
		return Model{}, false
	}
	m, ok := p.Models[model]
	if !ok {
		return Model{}, false
	}
	return cloneModelView(m), true
}

func cloneCaps(c Caps) Caps {
	out := c
	out.ContextWindow = clonePointer(c.ContextWindow)
	out.MaxInputTokens = clonePointer(c.MaxInputTokens)
	out.CompactionThreshold = clonePointer(c.CompactionThreshold)
	out.MaxOutputTokens = clonePointer(c.MaxOutputTokens)
	out.Tools = clonePointer(c.Tools)
	out.StructuredOutput = clonePointer(c.StructuredOutput)
	out.Sampling = clonePointer(c.Sampling)
	out.Reasoning = clonePointer(c.Reasoning)
	out.ReasoningControls = slices.Clone(c.ReasoningControls)
	out.EffortValues = slices.Clone(c.EffortValues)
	out.EffortParameterUnsupported = clonePointer(c.EffortParameterUnsupported)
	out.DefaultEffort = clonePointer(c.DefaultEffort)
	out.InputModalities = slices.Clone(c.InputModalities)
	out.KnowledgeCutoff = clonePointer(c.KnowledgeCutoff)
	if c.Cost != nil {
		cost := *c.Cost
		cost.Tiers = slices.Clone(c.Cost.Tiers)
		out.Cost = &cost
	}
	out.Fields = maps.Clone(c.Fields)
	out.MaxTokensField = clonePointer(c.MaxTokensField)
	out.ThinkingFormat = clonePointer(c.ThinkingFormat)
	out.ThinkingShape = clonePointer(c.ThinkingShape)
	out.ThinkingDisplay = clonePointer(c.ThinkingDisplay)
	out.ThinkingAlwaysOn = clonePointer(c.ThinkingAlwaysOn)
	out.ReasoningField = clonePointer(c.ReasoningField)
	out.ReasoningSummary = clonePointer(c.ReasoningSummary)
	out.ChatTemplateKwargs = cloneAnyMap(c.ChatTemplateKwargs)
	out.FinishReasonMap = maps.Clone(c.FinishReasonMap)
	out.CacheControl = clonePointer(c.CacheControl)
	out.CacheTTL = clonePointer(c.CacheTTL)
	out.StrictTools = clonePointer(c.StrictTools)
	out.ToolChoiceForcing = clonePointer(c.ToolChoiceForcing)
	out.ToolSchemaAnyOfAsOneOf = clonePointer(c.ToolSchemaAnyOfAsOneOf)
	out.MaxStopSequences = clonePointer(c.MaxStopSequences)
	out.ImageDetail = clonePointer(c.ImageDetail)
	out.ResponsesLite = clonePointer(c.ResponsesLite)
	out.AssistantAfterToolResult = clonePointer(c.AssistantAfterToolResult)
	out.ThinkingAsText = clonePointer(c.ThinkingAsText)
	out.EmptyReasoningContent = clonePointer(c.EmptyReasoningContent)
	out.StripEmptyContent = clonePointer(c.StripEmptyContent)
	out.ToolResultName = clonePointer(c.ToolResultName)
	out.ToolStream = clonePointer(c.ToolStream)
	out.SessionAffinityHeaders = clonePointer(c.SessionAffinityHeaders)
	out.MultimodalToolResults = clonePointer(c.MultimodalToolResults)
	out.WebSearch = clonePointer(c.WebSearch)
	out.CombinedSearchAndFunctions = clonePointer(c.CombinedSearchAndFunctions)
	return out
}

func clonePointer[T any](value *T) *T {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func cloneAnyMap(values map[string]any) map[string]any {
	if values == nil {
		return nil
	}
	out := make(map[string]any, len(values))
	for key, value := range values {
		out[key] = cloneAnyValue(value)
	}
	return out
}

func cloneAnyValue(value any) any {
	switch value := value.(type) {
	case map[string]any:
		return cloneAnyMap(value)
	case []any:
		out := make([]any, len(value))
		for i, item := range value {
			out[i] = cloneAnyValue(item)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(value))
		for i, item := range value {
			out[i] = cloneAnyMap(item)
		}
		return out
	case []string:
		return slices.Clone(value)
	case map[string]string:
		return maps.Clone(value)
	default:
		return value
	}
}

// clearProtocolTransport drops the protocol-specific transport fields a
// cross-protocol record does not inherit (spec §4.2).
func clearProtocolTransport(t *Transport) {
	t.Endpoint, t.StreamEndpoint, t.ModelsEndpoint, t.CountTokensEndpoint, t.Body = "", "", "", "", nil
}

// expandPreset starts from the named preset and overlays t's own fields.
func expandPreset(t Transport, presets map[string]Transport, where string) (Transport, error) {
	if t.Preset == "" {
		return t, nil
	}
	base, ok := presets[t.Preset]
	if !ok {
		return Transport{}, fmt.Errorf("%s: unknown transport preset %q", where, t.Preset)
	}
	out := cloneTransport(base)
	own := t
	own.Preset = ""
	mergeTransport(&out, own)
	out.Preset = t.Preset
	return out, nil
}

func setIfNonEmpty(dst *string, src string) {
	if src != "" {
		*dst = src
	}
}

// fold overlays one layer's record onto rec (spec §4.1, §4.2): scalars set
// if non-empty, maps key-wise, transports field-wise after preset expansion,
// the cross-protocol rule, and inherit_models = false. inherit_models_matching
// is only recorded here; keepInheritedRows applies it at inherit time, before
// any of the record's own layers fold in.
func (rec *record) fold(src Provider, tag string, presets map[string]Transport) error {
	h := &rec.head
	where := "providers." + src.ID
	layer := capLayer{tag: tag, owner: src.ID, own: true, protocol: src.Protocol, provider: src.Caps, rows: src.Models}
	if src.Protocol != "" && h.Protocol != "" && src.Protocol != h.Protocol {
		clearProtocolTransport(&h.Transport)
		layer.resetFields = true
	}
	if src.InheritModels != nil && !*src.InheritModels {
		rec.rows = map[string]mergedRow{}
		for i := range rec.layers {
			rec.layers[i].rows = nil
		}
	}
	t, err := expandPreset(src.Transport, presets, where)
	if err != nil {
		return err
	}
	if tag == LayerConfig {
		rec.userVars = mergeStringMap(rec.userVars, t.Vars)
		t.Vars = nil
		rec.ownBaseURL = t.BaseURL
		if src.APIKeyEnv != nil {
			rec.ownAPIKeyEnv = append([]string{}, src.APIKeyEnv...)
		}
	}
	mergeTransport(&h.Transport, t)
	setIfNonEmpty(&h.Name, src.Name)
	setIfNonEmpty(&h.Doc, src.Doc)
	setIfNonEmpty(&h.Protocol, src.Protocol)
	setIfNonEmpty(&h.Surface, src.Surface)
	setIfNonEmpty(&h.Family, src.Family)
	setIfNonEmpty(&h.APIKey, src.APIKey)
	setIfNonEmpty(&h.DefaultModel, src.DefaultModel)
	setIfNonEmpty(&h.CheapModel, src.CheapModel)
	if src.Implicit != nil {
		h.Implicit = src.Implicit
	}
	if src.Disabled != nil {
		h.Disabled = clonePointer(src.Disabled)
	}
	if src.InheritModels != nil {
		h.InheritModels = src.InheritModels
	}
	if src.InheritModelsMatching != nil {
		h.InheritModelsMatching = slices.Clone(src.InheritModelsMatching)
	}
	if src.APIKeyEnv != nil {
		h.APIKeyEnv = append([]string{}, src.APIKeyEnv...)
	}
	h.Headers = mergeStringMap(h.Headers, src.Headers)
	h.CredentialHeaders = mergeStringMap(h.CredentialHeaders, src.CredentialHeaders)
	// The per-layer validation cannot see across the fold: a base layer's
	// "Authorization" and this layer's "authorization" are individually
	// clean and collide only once merged, which is when the wire would
	// carry both while resolution picks one.
	if err := checkCredentialHeaderNames(h.CredentialHeaders, where); err != nil {
		return err
	}
	rec.notes = append(rec.notes, src.notes...)
	for _, id := range sortedKeys(src.Models) {
		m := src.Models[id]
		merged, err := foldRow(rec.rows[id], m, presets, fmt.Sprintf("%s.models.%q", where, id))
		if err != nil {
			return err
		}
		rec.rows[id] = merged
	}
	rec.layers = append(rec.layers, layer)
	return nil
}

// keepMatchingRows returns a fresh map holding only rows's entries whose id
// matches at least one pattern (nil in, nil out), plus the glob rows that
// shape a kept row (a kept id matches the glob), so a narrowed instance keeps
// the shaping its rows resolve with. The caller's map may be shared with a
// base record, so this never mutates rows in place.
func keepMatchingRows(rows map[string]Model, patterns []string, kept map[string]mergedRow) map[string]Model {
	if rows == nil {
		return nil
	}
	out := make(map[string]Model, len(rows))
	for id, m := range rows {
		if matchesAnyGlob(patterns, id) || (isGlob(id) && globShapesAnyKept(id, kept)) {
			out[id] = m
		}
	}
	return out
}

func globShapesAnyKept(glob string, kept map[string]mergedRow) bool {
	for id := range kept {
		if matchGlob(glob, id) {
			return true
		}
	}
	return false
}

// foldRow overlays one layer's row onto the merged row head. Hidden comes
// from the layer that introduces the row and clears when any layer supplies
// a protocol or transport (spec §6.1).
func foldRow(prev mergedRow, src Model, presets map[string]Transport, where string) (mergedRow, error) {
	if prev.ID == "" {
		prev = mergedRow{ID: src.ID, Hidden: src.Hidden}
	}
	setIfNonEmpty(&prev.WireID, src.WireID)
	setIfNonEmpty(&prev.AliasOf, src.AliasOf)
	setIfNonEmpty(&prev.Family, src.Family)
	setIfNonEmpty(&prev.Protocol, src.Protocol)
	setIfNonEmpty(&prev.Surface, src.Surface)
	setIfNonEmpty(&prev.Status, src.Status)
	prev.Headers = mergeStringMap(prev.Headers, src.Headers)
	if src.Transport != nil {
		t, err := expandPreset(*src.Transport, presets, where)
		if err != nil {
			return mergedRow{}, err
		}
		if prev.Transport == nil {
			prev.Transport = &Transport{}
		} else {
			c := cloneTransport(*prev.Transport)
			prev.Transport = &c
		}
		mergeTransport(prev.Transport, t)
	}
	if src.Protocol != "" || src.Transport != nil {
		prev.Hidden = false
	}
	if src.Disabled != nil {
		prev.Disabled = clonePointer(src.Disabled)
	}
	return prev, nil
}

// validateRecord applies the load-time rules that need the merged record:
// fields keys against the resolved protocol (own layers only; keys inherited
// from a base on another protocol are ignored) and alias targets (spec §4.2,
// §10).
func (r *Registry) validateRecord(rec *record) error {
	rows, layers := rec.modelState()
	warnings, err := validateRecordWith(
		"providers."+rec.name,
		rec.head.Protocol,
		rows,
		layers,
		func(id string) (map[string]mergedRow, error) {
			prov, ok := r.curated[id]
			if !ok {
				return nil, nil
			}
			pr, _ := prov.modelState()
			if prov.lazy != nil && prov.lazy.parseErr != nil {
				return nil, prov.lazy.parseErr
			}
			return pr, nil
		},
		func(id string) bool { return rec.aliasFromConfig(id) },
		func(id string, row mergedRow) { rec.rows[id] = row },
	)
	r.warnings = append(r.warnings, warnings...)
	return err
}

func validateRecordWith(
	where, headProtocol string,
	rows map[string]mergedRow,
	layers []capLayer,
	curatedRows func(string) (map[string]mergedRow, error),
	isConfigAlias func(string) bool,
	hideRow func(string, mergedRow),
) ([]string, error) {
	for _, layer := range layers {
		if !layer.own {
			continue
		}
		// A record with no protocol (the upstream entry vanished, or an npm
		// the converter hides) is Hidden and has no prunable set to check
		// provider-level fields against; rows that declare their own
		// protocol are still checked.
		if headProtocol != "" {
			if err := ValidateFields(layer.provider.Fields, headProtocol, layer.tag+" "+where); err != nil {
				return nil, err
			}
		}
		for _, id := range sortedKeys(layer.rows) {
			row := layer.rows[id]
			if isGlob(id) {
				continue
			}
			proto := rows[id].Protocol
			if proto == "" {
				proto = headProtocol
			}
			if proto == "" {
				continue
			}
			if err := ValidateFields(row.Caps.Fields, proto, fmt.Sprintf("%s %s.models.%q", layer.tag, where, id)); err != nil {
				return nil, err
			}
		}
	}
	var warnings []string
	for _, id := range sortedKeys(rows) {
		row := rows[id]
		if row.AliasOf == "" || isGlob(id) {
			continue
		}
		target, targetErr, err := aliasTargetWith(rows, curatedRows, row.AliasOf)
		switch {
		case targetErr != nil:
			// Target provider failed to parse; do not misclassify this row as
			// a dangling curated alias and hide it.
			return warnings, fmt.Errorf("%s.models.%q: alias_of %q: %w", where, id, row.AliasOf, targetErr)
		case err == nil && target.AliasOf != "":
			return warnings, fmt.Errorf("%s.models.%q: alias_of %q is itself an alias (aliases are one hop)", where, id, row.AliasOf)
		case err != nil && isConfigAlias(id):
			return warnings, fmt.Errorf("%s.models.%q: %w", where, id, err)
		case err != nil:
			// A dangling alias contributed by a curated layer (upstream dropped
			// the target) degrades to a hidden row, on the curated record and
			// on every instance that inherits it (spec §4.2).
			row.Hidden = true
			hideRow(id, row)
			warnings = append(warnings, fmt.Sprintf("%s.models.%q: dangling alias %q (row hidden)", where, id, row.AliasOf))
		}
	}
	return warnings, nil
}

// aliasFromConfig reports whether the user layer set this row's alias_of.
func (rec *record) aliasFromConfig(id string) bool {
	for _, l := range rec.getLayers() {
		if l.tag != LayerConfig {
			continue
		}
		if m, ok := l.rows[id]; ok && m.AliasOf != "" {
			return true
		}
	}
	return false
}

func (r *Registry) aliasTarget(rec *record, ref string) (mergedRow, error) {
	row, targetErr, err := aliasTargetWith(rec.getRows(), func(id string) (map[string]mergedRow, error) {
		prov, ok := r.curated[id]
		if !ok {
			return nil, nil
		}
		pr, _ := prov.modelState()
		if prov.lazy != nil && prov.lazy.parseErr != nil {
			return nil, prov.lazy.parseErr
		}
		return pr, nil
	}, ref)
	if targetErr != nil {
		return mergedRow{}, fmt.Errorf("alias_of %q: %w", ref, targetErr)
	}
	return row, err
}

// aliasTargetWith resolves an alias_of reference: an exact row of the same
// record first, else "provider-id/id" against the curated registry. A glob
// pattern never names a target, on either side of the slash. targetErr is
// non-nil when the referenced curated provider itself failed to parse.
func aliasTargetWith(rows map[string]mergedRow, curatedRows func(string) (map[string]mergedRow, error), ref string) (row mergedRow, targetErr, err error) {
	if m, ok := rows[ref]; ok && !isGlob(ref) {
		return m, nil, nil
	}
	if i := strings.Index(ref, "/"); i > 0 {
		provRows, perr := curatedRows(ref[:i])
		if perr != nil {
			return mergedRow{}, perr, nil
		}
		if provRows != nil {
			if m, ok := provRows[ref[i+1:]]; ok && !isGlob(ref[i+1:]) {
				return m, nil, nil
			}
			return mergedRow{}, nil, fmt.Errorf("alias_of %q: no row %q on %s", ref, ref[i+1:], ref[:i])
		}
	}
	return mergedRow{}, nil, fmt.Errorf("alias_of %q does not name an existing row", ref)
}

var placeholderRe = regexp.MustCompile(`\{([A-Z][A-Z0-9_]*)\}`)

// expandTemplate substitutes {VAR} placeholders (uppercase names only;
// {model} is left for request time) and returns the names it could not resolve.
func expandTemplate(tpl string, lookup func(string) (string, bool)) (string, []string) {
	var missing []string
	out := placeholderRe.ReplaceAllStringFunc(tpl, func(m string) string {
		name := m[1 : len(m)-1]
		if v, ok := lookup(name); ok {
			return v
		}
		missing = append(missing, name)
		return m
	})
	return out, missing
}

// varLookupWith is the spec §9.1 variable order with a warnings sink: the
// user layer's vars, then the environment through vars_env, then the curated
// and upstream defaults. A vars_env mapping or a default is the provider's
// own, or, for a name the provider does not map at all, that of t, the
// transport shape being resolved: a row's own mapping, merged in by
// transportShape, is where models.dev keeps a per-model api template's
// placeholders (GOOGLE_VERTEX_ENDPOINT on google-vertex's OpenAI-compatible
// rows), and a caller resolving the provider's own transport passes it as t,
// which adds nothing. A provider mapping whose variable is unset does not
// fall back to the row's: a user who redirected the name (a user-layer
// vars_env merges into the provider's) meant to replace that value, so the
// URL stays unresolved and warned rather than silently reading the stock
// variable — the same rule spec §10 states for a user `vars` entry whose
// $ENV reference is unset, which warns and resolves to nothing instead of
// falling through to vars_env or the curated default.
func (r *Registry) varLookupWith(rec *record, t Transport, warn func(string)) func(string) (string, bool) {
	return func(name string) (string, bool) {
		if v, ok := rec.userVars[name]; ok {
			expanded, unresolved := expandEnv(v, r.env)
			for _, u := range unresolved {
				if u.Command != "" {
					warn(commandFailurePhrase(u))
				} else {
					warn("unresolved variable " + u.Name)
				}
			}
			switch {
			case len(unresolved) > 0:
				return "", false
			case expanded != "":
				return expanded, true
			}
		}
		envName, mapped := rec.head.Transport.VarsEnv[name]
		if !mapped {
			envName, mapped = t.VarsEnv[name]
		}
		if mapped {
			if v, ok := r.env(envName); ok && v != "" {
				return v, true
			}
		}
		def, has := rec.head.Transport.Vars[name]
		if !has {
			def, has = t.Vars[name]
		}
		if has && def != "" {
			return def, true
		}
		return "", false
	}
}

// varLookup is varLookupWith for the callers that have no warnings channel
// (the hidden computation and the endpoint stop).
func (r *Registry) varLookup(rec *record, t Transport) func(string) (string, bool) {
	return r.varLookupWith(rec, t, func(string) {})
}

// resolveBaseURLWith substitutes t.BaseURL for rec using lookup, applying
// the transport's host rule (spec §9.1). missing lists unresolved
// variables; warnings carry host-rule failures.
func (r *Registry) resolveBaseURLWith(rec *record, t Transport, lookup func(string) (string, bool)) (string, []string, []string) {
	return r.resolveBaseURLVia(t, lookup, r.env)
}

// resolveBaseURLVia is resolveBaseURLWith with the environment injectable:
// the ollama-host rule reads OLLAMA_BASE_URL from the environment directly
// rather than through the variable lookup, so the canonical first-party
// resolution (firstPartyEndpoint, instances.go) passes an empty env to keep
// a live override out of the canonical URL.
func (r *Registry) resolveBaseURLVia(t Transport, lookup, env func(string) (string, bool)) (string, []string, []string) {
	var warnings []string
	switch t.HostRule {
	case HostRuleOllamaHost:
		inner := lookup
		lookup = func(name string) (string, bool) {
			if name != "OLLAMA_HOST" {
				return inner(name)
			}
			baseURL, _ := env("OLLAMA_BASE_URL")
			host, _ := inner("OLLAMA_HOST")
			u, err := resolveOllamaHost(baseURL, host)
			if err != nil {
				warnings = append(warnings, err.Error())
				return "", false
			}
			return u, true
		}
	case HostRuleVertexLocation:
		inner := lookup
		lookup = func(name string) (string, bool) {
			if name != "GOOGLE_VERTEX_HOST" {
				return inner(name)
			}
			if v, ok := inner("GOOGLE_VERTEX_HOST"); ok {
				return v, true
			}
			loc, ok := inner("GOOGLE_VERTEX_LOCATION")
			if !ok {
				return "", false
			}
			if !validVertexLocation(loc) {
				warnings = append(warnings, fmt.Sprintf("invalid GOOGLE_VERTEX_LOCATION %q: a Vertex location is a single hostname label (letters, digits, and interior hyphens, like us-central1)", loc))
				return "", false
			}
			return vertexHost(loc), true
		}
	}
	url, missing := expandTemplate(t.BaseURL, lookup)
	return url, missing, warnings
}

// resolveBaseURL substitutes t.BaseURL for rec with the spec §9.1 variable
// order (user vars, environment, curated defaults). Its warnings carry the
// host-rule failures and the unresolved $ENV references of user `vars`.
func (r *Registry) resolveBaseURL(rec *record, t Transport) (string, []string, []string) {
	var varWarnings []string
	url, missing, warnings := r.resolveBaseURLWith(rec, t, r.varLookupWith(rec, t, func(w string) { varWarnings = append(varWarnings, w) }))
	return url, missing, append(warnings, varWarnings...)
}

// defaultVarLookup consults only the curated and upstream defaults — no user
// vars, no environment (spec §10's "after substituting the curated defaults").
func (r *Registry) defaultVarLookup(rec *record, t Transport) func(string) (string, bool) {
	return func(name string) (string, bool) {
		// The provider's own default, or, for a name it does not set, the
		// default of t, the transport shape being resolved — a row's own
		// curated `vars` merged in by transportShape — mirroring varLookupWith.
		v, ok := rec.head.Transport.Vars[name]
		if !ok {
			v, ok = t.Vars[name]
		}
		return v, ok && v != ""
	}
}

// computeHidden applies spec §4's rule after the merge, against the
// environment: no registered protocol or no resolvable base URL hides a
// provider; rows keep the flag foldRow computed.
func (r *Registry) computeHidden(rec *record) {
	hidden := rec.head.Protocol == "" || !protocols[rec.head.Protocol]
	if !hidden {
		url, missing, _ := r.resolveBaseURL(rec, rec.head.Transport)
		hidden = url == "" || len(missing) > 0
	}
	rec.head.Hidden = hidden
}

// UnresolvedBaseURL explains why a curated provider's base URL does not
// resolve in this environment: unset names the environment variables still
// missing (VarsEnv's env name, or the placeholder itself when there is
// none; a placeholder the host rule derives is reported as its input, so an
// unset GOOGLE_VERTEX_LOCATION is named once), and problems carries the
// resolver's warnings for values that are set but unusable (an invalid
// Vertex location). Both nil when the URL resolves or the id is unknown.
func (r *Registry) UnresolvedBaseURL(id string) (unset, problems []string) {
	rec, ok := r.curated[id]
	if !ok {
		return nil, nil
	}
	url, missing, warnings := r.resolveBaseURL(rec, rec.head.Transport)
	if url != "" && len(missing) == 0 {
		return nil, nil
	}
	for _, name := range missing {
		if rec.head.Transport.HostRule == HostRuleVertexLocation && name == "GOOGLE_VERTEX_HOST" {
			// The rule derives the host from the location, so it is the
			// location's name to report — and only when the location is
			// itself unset: a location that is set but refused is a warning.
			if !slices.Contains(missing, "GOOGLE_VERTEX_LOCATION") {
				continue
			}
			name = "GOOGLE_VERTEX_LOCATION"
		}
		if env, ok := rec.head.Transport.VarsEnv[name]; ok {
			name = env
		}
		unset = append(unset, name)
	}
	slices.Sort(unset)
	slices.Sort(warnings)
	return slices.Compact(unset), slices.Compact(warnings)
}

// TemplateVarsEnv lists the variables a curated provider's URL templates
// read, as a vars_env map restricted to them: a placeholder in the base URL
// or an endpoint template — the provider's own transport, one of its rows',
// or a top-level glob row's when the glob matches one of its rows
// (applyGlobs merges that transport into the row before substitution) — or
// an input of any of those transports' host rules. The mappings come from
// the same transports,
// with the provider's own entry winning a name both carry: a models.dev
// per-model api template maps its placeholders on the row alone
// (convertModel), which is where google-vertex's OpenAI-compatible rows keep
// GOOGLE_VERTEX_ENDPOINT. A vars_env entry no template reads is left out —
// models.dev lists GOOGLE_APPLICATION_CREDENTIALS beside the Vertex project
// and location, but the credential is read from the environment or the
// store, never substituted — so a form built on the result offers no input
// the registry would ignore. A provider with no curated base URL at all
// (cloudflare-ai-gateway, watsonx: models.dev publishes no api for them)
// keeps every provider-level mapping: the user supplies the URL, and a
// placeholder they type still resolves from instance vars. Nil for an
// unknown id.
func (r *Registry) TemplateVarsEnv(id string) map[string]string {
	rec, ok := r.curated[id]
	if !ok {
		return nil
	}
	referenced := map[string]bool{}
	var mapped map[string]string
	note := func(t Transport) {
		for _, tpl := range []string{t.BaseURL, t.Endpoint, t.StreamEndpoint, t.ModelsEndpoint, t.CountTokensEndpoint} {
			for _, m := range placeholderRe.FindAllStringSubmatch(tpl, -1) {
				referenced[m[1]] = true
			}
		}
		for _, name := range hostRuleAuthorityVars(t.HostRule) {
			referenced[name] = true
		}
		mapped = mergeStringMap(mapped, t.VarsEnv)
	}
	if rec.lazy != nil && !rec.lazy.validated.Load() {
		var transportGlobs []struct {
			glob string
			t    Transport
		}
		for _, rows := range r.topGlobs {
			for glob, row := range rows {
				if row.Transport == nil {
					continue
				}
				t := *row.Transport
				if expanded, err := expandPreset(t, r.presets, "models."+glob); err == nil {
					t = expanded
				}
				if !transportHasTemplateVars(t) {
					continue
				}
				transportGlobs = append(transportGlobs, struct {
					glob string
					t    Transport
				}{glob: glob, t: t})
			}
		}
		if len(transportGlobs) == 0 {
			// Fast path: reuse the cached row-transport template summary
			// without decoding full model catalogs or re-scanning JSON.
			if cached, ok := r.lazyTemplateVars(rec.lazy); ok {
				for _, name := range cached.referenced {
					referenced[name] = true
				}
				mapped = mergeStringMap(mapped, cached.mapped)
			} else {
				for _, row := range rec.getRows() {
					if row.Transport != nil {
						note(*row.Transport)
					}
				}
			}
		} else {
			// Only top-level globs that contribute template vars reach here.
			// Collect matches and row transports in one compact 3-field pass,
			// then merge in the exact materialized precedence order:
			// matched topGlobs first, row transports second, head third.
			matchedGlobs := make([]bool, len(transportGlobs))
			var rowTransports []Transport
			if !r.visitLazyRowTransports(rec.lazy, nil, true, func(rowID string, t *Transport) {
				if t != nil {
					rowTransports = append(rowTransports, *t)
				}
				for i, tg := range transportGlobs {
					if !matchedGlobs[i] && matchGlob(tg.glob, rowID) {
						matchedGlobs[i] = true
					}
				}
			}) {
				rows := rec.getRows()
				for _, row := range rows {
					if row.Transport != nil {
						rowTransports = append(rowTransports, *row.Transport)
					}
				}
				for i, tg := range transportGlobs {
					for rowID := range rows {
						if matchGlob(tg.glob, rowID) {
							matchedGlobs[i] = true
							break
						}
					}
				}
			}
			for i, tg := range transportGlobs {
				if matchedGlobs[i] {
					note(tg.t)
				}
			}
			for _, t := range rowTransports {
				note(t)
			}
		}
	} else {
		rows := rec.getRows()
		matchesRow := func(glob string) bool {
			for rowID := range rows {
				if matchGlob(glob, rowID) {
					return true
				}
			}
			return false
		}
		for _, rows := range r.topGlobs {
			for glob, row := range rows {
				if row.Transport != nil && matchesRow(glob) {
					note(*row.Transport)
				}
			}
		}
		for _, row := range rows {
			if row.Transport != nil {
				note(*row.Transport)
			}
		}
	}
	note(rec.head.Transport)
	if rec.head.Transport.BaseURL == "" {
		for name := range rec.head.Transport.VarsEnv {
			referenced[name] = true
		}
	}
	out := map[string]string{}
	for name, env := range mapped {
		if referenced[name] {
			out[name] = env
		}
	}
	return out
}

func transportHasTemplateVars(t Transport) bool {
	if len(hostRuleAuthorityVars(t.HostRule)) > 0 || len(t.VarsEnv) > 0 {
		return true
	}
	return slices.ContainsFunc([]string{t.BaseURL, t.Endpoint, t.StreamEndpoint, t.ModelsEndpoint, t.CountTokensEndpoint}, placeholderRe.MatchString)
}

// ProviderIDs lists the curated registry ids, sorted.
func (r *Registry) ProviderIDs() []string { return sortedKeys(r.curated) }

func (r *Registry) lazyTemplateVars(lm *lazyModels) (tplVarsCache, bool) {
	lm.tplVarsOnce.Do(func() {
		referenced := map[string]bool{}
		var mapped map[string]string
		note := func(t Transport) {
			for _, tpl := range []string{t.BaseURL, t.Endpoint, t.StreamEndpoint, t.ModelsEndpoint, t.CountTokensEndpoint} {
				for _, m := range placeholderRe.FindAllStringSubmatch(tpl, -1) {
					referenced[m[1]] = true
				}
			}
			for _, name := range hostRuleAuthorityVars(t.HostRule) {
				referenced[name] = true
			}
			mapped = mergeStringMap(mapped, t.VarsEnv)
		}
		if r.visitLazyRowTransports(lm, nil, false, func(_ string, t *Transport) {
			if t != nil {
				note(*t)
			}
		}) {
			lm.tplVars = tplVarsCache{
				referenced: sortedKeys(referenced),
				mapped:     mapped,
			}
			lm.tplVarsOK = true
		}
	})
	return lm.tplVars, lm.tplVarsOK
}

// visitLazyRowTransports visits a lazy curated record's inherited, upstream,
// and overlay row transports via the compact 3-field mdModelTransport decoder
// without populating or pinning rec.lazy. When includeAllIDs is false, spans
// with no per-model API/NPM override skip JSON decoding altogether.
func (r *Registry) visitLazyRowTransports(lm *lazyModels, match []string, includeAllIDs bool, visit func(id string, t *Transport)) bool {
	keep := func(id string) bool {
		return len(match) == 0 || matchesAnyGlob(match, id)
	}
	if lm.base != nil && (lm.ovHead.InheritModels == nil || *lm.ovHead.InheritModels) {
		if blm := lm.base.lazy; blm != nil {
			baseMatch := lm.inheritMatch
			if len(match) > 0 && len(baseMatch) > 0 {
				if !r.visitLazyRowTransports(blm, baseMatch, includeAllIDs, func(id string, t *Transport) {
					if keep(id) {
						visit(id, t)
					}
				}) {
					return false
				}
			} else {
				if len(baseMatch) == 0 {
					baseMatch = match
				}
				if !r.visitLazyRowTransports(blm, baseMatch, includeAllIDs, visit) {
					return false
				}
			}
		}
	}
	emit := func(id string, t *Transport) {
		if !keep(id) {
			return
		}
		if t != nil {
			if expanded, err := expandPreset(*t, r.presets, "providers."+lm.id+".models."+id); err == nil {
				visit(id, &expanded)
				return
			}
		}
		if t != nil || includeAllIDs {
			visit(id, t)
		}
	}
	if lm.hasUp && len(lm.upSpans) > 0 {
		snap, err := getEmbeddedRaw()
		if err != nil {
			return false
		}
		models, err := parseProviderModelTransports(snap.data, lm.upSpans, lm.id, includeAllIDs)
		if err != nil {
			return false
		}
		for _, m := range models {
			emit(m.ID, m.Transport)
		}
	}
	if lm.hasOv {
		for _, id := range sortedKeys(lm.ovHead.Models) {
			emit(id, lm.ovHead.Models[id].Transport)
		}
	}
	return true
}

// ProviderHead returns an independently owned copy of a curated provider's
// merged head metadata (with Hidden computed against the environment and
// Models left nil) without materializing lazy model catalogs.
func (r *Registry) ProviderHead(id string) (Provider, bool) {
	rec, ok := r.curated[id]
	if !ok {
		return Provider{}, false
	}
	head := cloneProviderView(rec.head)
	head.Models = nil
	return head, true
}

// Provider returns an independently owned merged curated record for a registry
// id, with Hidden computed against the environment. The head carries no
// capabilities: those live in the record's layers, which only Resolve replays.
func (r *Registry) Provider(id string) (Provider, bool) {
	rec, ok := r.curated[id]
	if !ok {
		return Provider{}, false
	}
	provider := cloneProviderView(rec.head)
	rows := rec.getRows()
	provider.Models = make(map[string]Model, len(rows))
	for id, row := range rows {
		provider.Models[id] = cloneModelView(row.model())
	}
	return provider, true
}

// ProviderIsImplicit reports whether a curated id is an implicit provider,
// without the deep copy Provider makes. Callers that only need this one fact
// (the credentials listing asks it of every curated id, hundreds of times a
// tick) must not clone each record's models, transports and headers to read a
// bool.
func (r *Registry) ProviderIsImplicit(id string) (bool, bool) {
	rec, ok := r.curated[id]
	if !ok {
		return false, false
	}
	return BoolValue(rec.head.Implicit), true
}

// UserLayerNote describes where the user layer came from ("user layer:
// none (EVENER_PROVIDERS_CONFIG is empty)", spec §14.1).
func (r *Registry) UserLayerNote() string { return r.userNote }

// UserConfigSnapshot returns the source path and a copy of the exact bytes
// loaded as the user layer. Nil bytes mean no file was loaded; non-nil empty
// bytes mean a successful empty file. The bytes may contain authored credentials.
func (r *Registry) UserConfigSnapshot() (string, []byte) {
	return r.userConfigPath, bytes.Clone(r.userConfig)
}

// Warnings returns load-level warnings (curated dangling aliases, isolated
// broken user providers, and any warnings or errors recorded by materialized
// lazy curated records).
func (r *Registry) Warnings() []string {
	out := append([]string(nil), r.warnings...)
	var seen map[string]bool
	for _, id := range sortedKeys(r.curated) {
		lm := r.curated[id].lazy
		if lm == nil || !lm.validated.Load() {
			continue
		}
		if len(lm.warnings) == 0 && lm.validateErr == nil {
			continue
		}
		if seen == nil {
			seen = make(map[string]bool, len(out))
			for _, w := range out {
				seen[w] = true
			}
		}
		add := func(w string) {
			if !seen[w] {
				seen[w] = true
				out = append(out, w)
			}
		}
		for _, w := range lm.warnings {
			add(w)
		}
		if lm.validateErr != nil {
			add(lm.validateErr.Error())
		}
	}
	return out
}

// ProviderError returns the load error recorded for an isolated broken
// user-layer provider entry, or nil when name loaded cleanly or is not broken.
func (r *Registry) ProviderError(name string) error {
	if r == nil {
		return nil
	}
	return r.broken[name]
}

// BrokenProviders returns a copy of the isolated user-layer provider entries
// that failed load or validation, keyed by instance name.
func (r *Registry) BrokenProviders() map[string]error {
	if r == nil || len(r.broken) == 0 {
		return nil
	}
	return maps.Clone(r.broken)
}

// Catalog reports which upstream layer is in use and its fetch metadata.
func (r *Registry) Catalog() (string, Meta) { return r.catalogTag, r.catalogMeta }

// RefreshStarted reports whether Load started a background refresh.
func (r *Registry) RefreshStarted() bool { return r.refreshStarted }

// WaitRefresh blocks until the background refresh (if any) has finished.
func (r *Registry) WaitRefresh() {
	if r.refreshDone != nil {
		<-r.refreshDone
	}
}

// maybeStartRefresh starts the background models.dev refresh (spec §6.4)
// unless offline: EVENER_OFFLINE=1, an explicit WithOffline(true), or —
// under go test — no injected fetcher.
func (r *Registry) maybeStartRefresh(o *options) {
	offline := false
	switch {
	case o.offline != nil:
		offline = *o.offline
	case testing.Testing():
		offline = o.fetcher == nil
	}
	if v, _ := o.env("EVENER_OFFLINE"); v == "1" {
		offline = true
	}
	if offline || o.stateRoot == "" {
		return
	}
	if _, meta, ok := readCache(o.stateRoot); ok && time.Since(meta.FetchedAt) < cacheMaxAge {
		return
	}
	fetcher := o.fetcher
	if fetcher == nil {
		fetcher = HTTPFetcher(&http.Client{Timeout: 60 * time.Second})
	}
	r.refreshStarted = true
	r.refreshDone = make(chan struct{})
	// The sanity floors compare against the embedded snapshot (spec §6.4);
	// o.snapshot is nil in production and the injected snapshot in tests.
	stateRoot, log, baseline := o.stateRoot, o.log, o.snapshot
	go func() {
		defer close(r.refreshDone)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if _, err := Refresh(ctx, RefreshOptions{StateRoot: stateRoot, Fetcher: fetcher, Baseline: baseline}); err != nil {
			log.Warn("models.dev refresh failed; keeping the previous catalog", "err", err)
		}
	}()
}
