package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/llm/registry"
)

// modelsRefreshFetcher fetches models.dev for `evener models refresh`; tests
// replace it so the command never touches the network.
var modelsRefreshFetcher = registry.HTTPFetcher(&http.Client{Timeout: 60 * time.Second})

func printModelsUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, "Usage: evener models <list|inspect|refresh> [flags]\n\n")
	_, _ = fmt.Fprintf(w, "Inspect the provider registry (docs/superpowers/specs/2026-08-28-provider-registry-design.md §11.1).\n\n")
	_, _ = fmt.Fprintf(w, "Commands:\n")
	_, _ = fmt.Fprintf(w, "  list [--provider X] [--all]   Resolved rows: protocol, surface, context, output cap, cost, effort ladder, warnings\n")
	_, _ = fmt.Fprintf(w, "  inspect <instance/model>      The full Resolved record as JSON, with provenance, pruned fields, and the request skeleton\n")
	_, _ = fmt.Fprintf(w, "  refresh [--force]             Fetch models.dev into the runtime cache now\n")
}

// runModels dispatches `evener models` (spec §11.1).
func runModels(args []string, _ io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printModelsUsage(stderr)
		return nil
	}
	switch args[0] {
	case "list":
		return runModelsList(args[1:], stdout, stderr)
	case "inspect":
		return runModelsInspect(args[1:], stdout, stderr)
	case "refresh":
		return runModelsRefresh(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		printModelsUsage(stderr)
		return nil
	default:
		printModelsUsage(stderr)
		return &unknownSubcommandError{group: "models", name: args[0]}
	}
}

func runModelsList(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("models list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	provider := fs.String("provider", "", "list one instance or registry provider")
	all := fs.Bool("all", false, "include hidden providers, hidden rows, and rows without tool calling")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return unexpectedArguments(fs)
	}
	r, _, err := loadCLIRegistryWithNotices(stderr)
	if err != nil {
		return err
	}
	ranked := r.Instances()
	instances := make(map[string]registry.Instance, len(ranked))
	for _, inst := range ranked {
		instances[inst.Name] = inst
	}
	var names []string
	switch {
	case *provider != "":
		names = []string{*provider}
	case *all:
		names = r.ProviderIDs()
		seen := map[string]bool{}
		for _, id := range names {
			seen[id] = true
		}
		for _, inst := range ranked {
			if !seen[inst.Name] {
				names = append(names, inst.Name)
			}
		}
		slices.Sort(names)
	default:
		for _, inst := range ranked {
			names = append(names, inst.Name)
		}
	}
	if *provider != "" {
		// One named instance is one request; listing every instance would be
		// a request each, so the unscoped list stays registry-only and says
		// so per row.
		applyLiveListing(r, *provider)
	}
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "REF\tPROTOCOL\tSURFACE\tCONTEXT\tCONTEXT SRC\tVERIFIED\tOUTPUT\tCOST $/M\tEFFORT\tNOTES")
	for _, name := range names {
		// An instance carries its own hidden flag: its vars may resolve a base
		// URL the curated record of the same name cannot. Names that are not
		// instances list off the curated record instead, which needs no
		// credential and no [providers.<id>] entry (spec §11.1).
		inst, isInstance := instances[name]
		hidden, protocol := inst.Hidden, inst.Protocol
		listIDs, resolve := r.ModelIDs, func(id string) (registry.Resolved, error) { return r.Resolve(name + "/" + id) }
		if *all {
			listIDs = r.AllModelIDs
		}
		if !isInstance {
			p, ok := r.Provider(name)
			hidden, protocol = ok && p.Hidden, p.Protocol
			listIDs, resolve = r.CatalogModelIDs, func(id string) (registry.Resolved, error) { return r.ResolveCatalog(name, id) }
		}
		if hidden {
			if *all {
				_, _ = fmt.Fprintf(tw, "%s/\t%s\t\t\t\t\t\t\t\tneeds base_url (hidden)\n", name, protocol)
			}
			continue
		}
		ids, err := listIDs(name)
		if err != nil {
			_ = tw.Flush() // keep the rows already buffered
			return err
		}
		for _, id := range ids {
			res, err := resolve(id)
			if err != nil {
				if errors.Is(err, registry.ErrModelDisabled) {
					if *all {
						_, _ = fmt.Fprintf(tw, "%s/%s\t\t\t\t\t\t\t\t\tdisabled\n", name, id)
					}
					continue
				}
				_, _ = fmt.Fprintf(tw, "%s/%s\t\t\t\t\t\t\t\t\terror: %v\n", name, id, err)
				continue
			}
			if !*all && (res.Model.Hidden || (res.Caps.Tools != nil && !*res.Caps.Tools)) {
				continue
			}
			cost := ""
			if res.Caps.Cost != nil {
				cost = fmt.Sprintf("%g/%g", res.Caps.Cost.Input, res.Caps.Cost.Output)
			}
			var notes []string
			if res.Caps.CompactionThreshold != nil {
				notes = append(notes, fmt.Sprintf("compact=%d", *res.Caps.CompactionThreshold))
			}
			notes = append(notes, res.Warnings...)
			_, _ = fmt.Fprintf(tw, "%s/%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", name, id, res.Protocol, res.Surface,
				intOrDash(res.Caps.ContextWindow), orDash(windowSource(res)), yesNo(windowVerified(res)), intOrDash(res.Caps.MaxOutputTokens), cost,
				strings.Join(res.Caps.EffortValues, ","), strings.Join(notes, "; "))
		}
	}
	return tw.Flush()
}

// applyLiveListing asks the instance for its live model listing and applies it
// to r, so a resolve afterwards sees the windows and rows a session on the
// instance would see. It reports whether a usable listing was applied; an
// instance that is not configured, lacks a required credential, or does not
// answer leaves r unchanged.
func applyLiveListing(r *registry.Registry, instance string) bool {
	if !r.HasInstance(instance) {
		return false
	}
	if probe, err := r.ResolveInstanceListing(instance); err != nil || probe.Credential.MissingReason != "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), providerNetworkTimeout)
	defer cancel()
	listing, err := cmdutil.NewRegistryClient(r, "").Models(ctx, instance)
	return err == nil && listing.Live && listing.Usable
}

// windowSource is the registry layer that supplied a resolved window, or ""
// when no layer did.
func windowSource(res registry.Resolved) string {
	if res.Caps.ContextWindow == nil {
		return ""
	}
	return registry.ContextWindowSource(res.Provenance["ContextWindow"])
}

// windowVerified reports whether something the user or the instance stated
// supplies the window: a live listing, or a window declared in providers.toml.
// A catalog figure is a guess about a gateway's model and an absent window is
// unknown.
func windowVerified(res registry.Resolved) bool {
	source := windowSource(res)
	return source == registry.LayerLive || source == registry.LayerConfig
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func yesNo(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

func intOrDash(v *int) string {
	if v == nil {
		return "-"
	}
	return strconv.Itoa(*v)
}

// inspectView is what `evener models inspect` prints: the Resolved record
// plus the credential source, the pruned-field list, and the request
// skeleton (spec §11.1). Secrets never appear. LiveListing is "applied" when
// the instance's live listing was applied to the record and "unavailable"
// otherwise; ContextWindowVerified is true only when that listing or
// providers.toml supplied the window, so a catalog figure or an absent window
// reads as unverified.
type inspectView struct {
	registry.Resolved
	CredentialSource      string         `json:"credential_source"`
	LiveListing           string         `json:"live_listing"`
	ContextWindowVerified bool           `json:"context_window_verified"`
	PrunedFields          []string       `json:"pruned_fields"`
	Request               inspectRequest `json:"request"`
	// CompactionThresholdNote is set when the row declares
	// compaction_threshold: a session-level compact_at_percent below it
	// takes precedence, so the row is not always the effective trigger.
	CompactionThresholdNote string `json:"compaction_threshold_note,omitempty"`
}

// maskedHeaders are the plain `headers` entries inspect masks: a literal
// credential is a credential wherever providers.toml wrote it.
var maskedHeaders = map[string]bool{"Authorization": true, "X-Api-Key": true, "Api-Key": true}

type inspectRequest struct {
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Auth    string            `json:"auth"`
	Headers map[string]string `json:"headers"`
}

func runModelsInspect(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("models inspect", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: evener models inspect <instance/model>")
	}
	r, _, err := loadCLIRegistryWithNotices(stderr)
	if err != nil {
		return err
	}
	// A bare model id resolves on the default instance, so that is the
	// instance whose listing applies.
	instance := registry.ParseRef(fs.Arg(0)).Instance
	if instance == "" {
		if def, _, err := r.DefaultInstance(); err == nil {
			instance = def
		}
	}
	liveListing := "unavailable"
	if applyLiveListing(r, instance) {
		liveListing = "applied"
	}
	res, err := r.Resolve(fs.Arg(0))
	if err != nil {
		return err
	}
	var pruned []string
	for k, v := range res.Caps.Fields {
		if !v {
			pruned = append(pruned, k)
		}
	}
	slices.Sort(pruned)
	// A literal Authorization or x-api-key in `headers` is a credential
	// wherever providers.toml wrote it, so the record and the request
	// skeleton both carry it masked. So is the userinfo an endpoint URL may
	// carry: this output is what gets pasted into a bug report.
	res.Transport.BaseURL = registry.RedactURL(res.Transport.BaseURL)
	headers := map[string]string{}
	for k, v := range res.Headers {
		if maskedHeaders[http.CanonicalHeaderKey(k)] {
			v = "***"
		}
		headers[k] = v
	}
	res.Headers = headers
	reqHeaders := map[string]string{}
	maps.Copy(reqHeaders, headers)
	for k := range res.CredentialHeaders {
		reqHeaders[k] = "***"
	}
	view := inspectView{
		Resolved: res, CredentialSource: res.Credential.Source, PrunedFields: pruned,
		LiveListing: liveListing, ContextWindowVerified: windowVerified(res),
		Request: inspectRequest{
			Method:  "POST",
			URL:     res.Transport.BaseURL + strings.ReplaceAll(res.Transport.Endpoint, "{model}", res.WireID),
			Auth:    res.Transport.Auth,
			Headers: reqHeaders,
		},
	}
	if res.Caps.CompactionThreshold != nil && *res.Caps.CompactionThreshold > 0 {
		view.CompactionThresholdNote = "a session-level compact_at_percent below this threshold overrides it"
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(view)
}

func runModelsRefresh(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("models refresh", flag.ContinueOnError)
	fs.SetOutput(stderr)
	force := fs.Bool("force", false, "fetch even when the cache is under 24h old")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return unexpectedArguments(fs)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	stateRoot, err := userdirs.DefaultStateRoot()
	if err != nil {
		return err
	}
	res, err := registry.Refresh(ctx, registry.RefreshOptions{StateRoot: stateRoot, Fetcher: modelsRefreshFetcher, Force: *force})
	if err != nil {
		return err
	}
	switch {
	case res.Skipped:
		_, _ = fmt.Fprintf(stdout, "cache is fresh (under 24h); pass --force to fetch anyway: %s\n", res.Path)
	case res.NotModified:
		_, _ = fmt.Fprintf(stdout, "not modified upstream (etag %s); cache kept: %s\n", res.Etag, res.Path)
	default:
		_, _ = fmt.Fprintf(stdout, "updated %s: providers %d -> %d, models %d -> %d (etag %s)\n", res.Path, res.ProvidersBefore, res.ProvidersAfter, res.ModelsBefore, res.ModelsAfter, res.Etag)
	}
	return nil
}
