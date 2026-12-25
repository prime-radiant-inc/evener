package launchcheck

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/internal/hubendpoint"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// launchCheckLoadClient is the injectable hook for tests. Production code
// calls cmdutil.LoadClient; tests may replace this to inject a stub client.
var launchCheckLoadClient = cmdutil.LoadClient

// supportedLaunchFlags advertises the serve/run flags this binary accepts
// that a launcher (the hub) passes on the command line. Keep in sync with
// the flag definitions in cmd/evener's run/serve commands: a launcher gates
// on this list before passing a flag, so a flag listed here must parse.
var supportedLaunchFlags = []string{"api-log", appwire.ProviderAvailabilityLaunchFlag, appwire.PeerMessagingLaunchFlag, appwire.SessionIDLaunchFlag}

type launchCheckResponse struct {
	HubEndpointSchema int `json:"hub_endpoint_schema"`
	// LaunchFlags is the CLI-capability half of the launch contract: a
	// binary predating a flag omits it, which is itself the signal a
	// launcher needs to reject the pairing up front instead of dying on an
	// unknown flag at spawn time.
	LaunchFlags []string `json:"launch_flags,omitempty"`
	Version     string   `json:"version"`
	Protocol    string   `json:"protocol"`
	Provider    string   `json:"provider,omitempty"`
	Model       string   `json:"model,omitempty"`
	// The model rows are appwire.ModelDescriptor wholesale: a capability the
	// resolved row states reaches the composer with no synchronized edit here,
	// and the hub decodes the contract into the same type (the fields are
	// additive, omitempty and skew-safe across hub/child versions).
	Models      []appwire.ModelDescriptor     `json:"models,omitempty"`
	Diagnostics []appwire.ModelListDiagnostic `json:"diagnostics,omitempty"`
}

// RunLaunchCheck executes the launch-check command, writing the launch contract
// to stdout and diagnostics to stderr. It validates the requested appwire
// protocol and, when requested, the provider/model ref and launchable models.
func RunLaunchCheck(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("launch-check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	model := fs.String("model", "", "provider/model to validate")
	protocol := fs.String("protocol", appwire.ProtocolVersion, "required appwire protocol")
	jsonOut := fs.Bool("json", false, "write machine-readable launch contract")
	modelsOut := fs.Bool("models", false, "include launchable models in the contract")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*protocol) != appwire.ProtocolVersion {
		return fmt.Errorf("unsupported appwire protocol %q (supported %q)", *protocol, appwire.ProtocolVersion)
	}

	resp := launchCheckResponse{
		HubEndpointSchema: hubendpoint.SchemaVersion,
		LaunchFlags:       supportedLaunchFlags,
		Version:           buildinfo.Version(),
		Protocol:          appwire.ProtocolVersion,
	}
	loadClient := sync.OnceValues(func() (*llm.Client, error) {
		return launchCheckLoadClient("")
	})
	if *modelsOut {
		client, err := loadClient()
		if err != nil {
			return err
		}
		resp.Models, resp.Diagnostics = launchCheckModelsWithClient(client)
	}
	if strings.TrimSpace(*model) != "" {
		ref, err := cmdutil.ParseModelRef(*model)
		if err != nil {
			return err
		}
		client, err := loadClient()
		if err != nil {
			return err
		}
		if err := validateLaunchCheckProfileWithClient(client, ref); err != nil {
			return err
		}
		if err := validateLaunchCheckModelWithClient(client, ref); err != nil {
			return err
		}
		resp.Provider = ref.Provider
		resp.Model = ref.Model
	}

	if *jsonOut {
		enc := json.NewEncoder(stdout)
		return enc.Encode(resp)
	}
	if resp.Provider != "" {
		_, _ = fmt.Fprintf(stdout, "ok protocol=%s provider=%s model=%s\n", resp.Protocol, resp.Provider, resp.Model)
	} else {
		_, _ = fmt.Fprintf(stdout, "ok protocol=%s\n", resp.Protocol)
	}
	return nil
}

// validateLaunchCheckProfileWithClient checks that the model ref resolves on
// the registry — MINT-FREE: it resolves the row's facts, never the credential
// (spec §10.1), because the check is a read the hub triggers and the child's
// first request owns the mint. It stays network-free the same way: no live
// /models lookup happens here.
func validateLaunchCheckProfileWithClient(client *llm.Client, ref cmdutil.ModelRef) error {
	pr := registry.ParseRef(ref.Qualified())
	if pr.Model == "" {
		return fmt.Errorf("%q: empty model reference", ref.Qualified())
	}
	if _, err := client.Registry().ResolveInstanceModelFacts(pr.Instance, pr.Model); err != nil {
		if !errors.Is(err, registry.ErrCodexModelNotListed) {
			return err
		}
		// The bundled Codex roster lags the backend. The model check below
		// owns the live-roster judgment (and the child repeats it with the
		// real credential), so this network-free facts read defers instead of
		// refusing a model the provider may serve.
	}
	return nil
}

type launchCheckInstanceResult struct {
	models     []appwire.ModelDescriptor
	diagnostic *appwire.ModelListDiagnostic
}

// launchCheckModelsWithClient lists what every visible instance can launch.
// Each instance is listed concurrently under its own timeout so one slow or
// unreachable endpoint cannot serialize or starve the rest, and results are
// assembled in registry instance order.
func launchCheckModelsWithClient(client *llm.Client) ([]appwire.ModelDescriptor, []appwire.ModelListDiagnostic) {
	instances := client.Registry().Instances()
	results := make([]launchCheckInstanceResult, len(instances))
	var wg sync.WaitGroup
	for i, inst := range instances {
		if inst.Hidden {
			continue
		}
		defaultModel := strings.TrimSpace(inst.DefaultModel)
		if client.Registry().LaunchMintsCredentialCommand(inst.Name) {
			// The hub never executes a credential command (spec
			// §10.1): a command-credentialed instance's live listing
			// is the child's to make; the contract serves its
			// registry rows, resolved at facts depth — every
			// advertised fact, no credential materialized — under the
			// same §5 visibility filter the child's own listing
			// applies.
			rows, err := client.Registry().InstanceModels(inst.Name)
			if err != nil {
				continue
			}
			results[i].models = make([]appwire.ModelDescriptor, 0, len(rows))
			for _, row := range rows {
				if row.Disabled {
					continue
				}
				res, err := client.Registry().ResolveInstanceModelFacts(inst.Name, row.ID)
				if err != nil || !registry.ModelVisible(res) {
					continue
				}
				results[i].models = append(results[i].models, launchCheckModelRow(inst.Name, row.ID, res, false))
			}
			continue
		}
		wg.Go(func() {
			listCtx, cancel := context.WithTimeout(context.Background(), llm.LiveModelListTimeout)
			listing, err := client.Models(listCtx, inst.Name)
			cancel()
			if err != nil {
				diag := launchCheckModelDiagnostic(inst.Name, err)
				results[i].diagnostic = &diag
				return
			}
			results[i].models = make([]appwire.ModelDescriptor, 0, len(listing.Models))
			for _, m := range listing.Models {
				results[i].models = append(results[i].models, launchCheckModelRow(inst.Name, m.ModelID, m,
					listing.Usable && defaultModel != "" && strings.TrimSpace(m.ModelID) == defaultModel))
			}
		})
	}
	wg.Wait()
	totalModels, totalDiags := 0, 0
	for _, res := range results {
		totalModels += len(res.models)
		if res.diagnostic != nil {
			totalDiags++
		}
	}
	out := make([]appwire.ModelDescriptor, 0, totalModels)
	diagnostics := make([]appwire.ModelListDiagnostic, 0, totalDiags)
	for i, res := range results {
		for _, model := range res.models {
			model.InstanceDisabled = instances[i].Disabled
			out = append(out, model)
		}
		if res.diagnostic != nil {
			diagnostics = append(diagnostics, *res.diagnostic)
		}
	}
	return out, diagnostics
}

// launchCheckModelRow builds one contract row from a resolved record through
// cmdutil's wire view of the same caps, so this contract and the hub's
// live-descriptor path cannot state different facts about the same model. The
// reasoning capability rides only when the row states one; an unstated
// capability stays absent so the composer's fallback ladder still applies.
func launchCheckModelRow(provider, modelID string, res registry.Resolved, instanceDefault bool) appwire.ModelDescriptor {
	d := cmdutil.ModelDescriptorFromResolved(res)
	// The identity fields name the instance and row exactly as the caller
	// listed them; the rest of the descriptor is the resolved row's own wire
	// view, carried wholesale.
	d.Provider = provider
	d.Model = modelID
	d.InstanceDefault = instanceDefault
	return d
}

func launchCheckModelDiagnostic(provider string, err error) appwire.ModelListDiagnostic {
	message := launchCheckDiagnosticMessage(err)
	info := diagnostic.FromFields(string(diagnostic.SourceProvider), "", "", message)
	return appwire.ModelListDiagnostic{
		Provider: provider,
		Source:   string(info.Source),
		Title:    info.Title,
		Message:  message,
		Hint:     info.Hint,
	}
}

// launchCheckDiagnosticMessage renders the one-line reason a provider's model
// listing failed. The picker prints it inline under the model list
// ("provider — reason"), so it must stop at the failure's class rather than
// quote the failure: an endpoint that answers 404 with an HTML page puts that
// page in the message otherwise, and a missing credential quotes the
// registry's whole remediation warning. The classes carry machine-readable
// facts (the spent-allowance category, the status code, the sentinel), so
// the line stays one short reason; every other failure keeps its own —
// redacted — text.
func launchCheckDiagnosticMessage(err error) string {
	// An exhausted allowance keeps its class ahead of the bare status: it
	// arrives as 429 (or a provider's 403 billing-cycle exhaustion), and the
	// category on the typed error is the specific fact; the status alone
	// would read as a transient throttle.
	if llm.Kind(err) == llm.KindQuotaExceeded {
		return "usage limit reached"
	}
	if status := launchCheckHTTPStatus(err); status != 0 {
		return "HTTP " + strconv.Itoa(status)
	}
	if errors.Is(err, llm.ErrNoCredential) {
		return "no credential"
	}
	return redactLaunchCheckDiagnostic(err.Error())
}

// launchCheckHTTPStatus reports the first provider HTTP status along the
// error's unwrap spine, seeing through the configuration wrappers (the google
// protocol's regional-Vertex remap) that bury the classified HTTP error under
// a ConfigurationError whose own status is zero: errors.As alone would stop at
// that wrapper, whose cause holds the status whose prose the line must not
// quote. The spine can branch — an errors.Join node answers only
// Unwrap() []error, which errors.Unwrap cannot descend into, and errors.As
// stops at the first llm.Error in branch order — so every branch is visited,
// in chain order, until a nonzero status is found.
func launchCheckHTTPStatus(err error) int {
	var llmErr llm.Error
	if errors.As(err, &llmErr) && llmErr.StatusCode() != 0 {
		return llmErr.StatusCode()
	}
	if u, ok := err.(interface{ Unwrap() error }); ok {
		if status := launchCheckHTTPStatus(u.Unwrap()); status != 0 {
			return status
		}
	}
	if branches, ok := err.(interface{ Unwrap() []error }); ok {
		for _, branch := range branches.Unwrap() {
			if status := launchCheckHTTPStatus(branch); status != 0 {
				return status
			}
		}
	}
	return 0
}

func redactLaunchCheckDiagnostic(text string) string {
	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || !launchCheckSensitiveEnvKey(key) || len(value) < 8 {
			continue
		}
		text = strings.ReplaceAll(text, value, "[redacted]")
	}
	return text
}

func launchCheckSensitiveEnvKey(key string) bool {
	key = strings.ToUpper(key)
	return strings.Contains(key, "KEY") ||
		strings.Contains(key, "TOKEN") ||
		strings.Contains(key, "SECRET") ||
		strings.Contains(key, "PASSWORD") ||
		strings.Contains(key, "CREDENTIAL")
}

// validateLaunchCheckModelWithClient confirms the instance can serve the model:
// the registry's own verdict first, then — only when the instance actually
// answered with a live listing — membership in what it advertised. A
// registry-only listing proves nothing about availability, so it passes.
func validateLaunchCheckModelWithClient(client *llm.Client, ref cmdutil.ModelRef) error {
	ctx, cancel := context.WithTimeout(context.Background(), llm.LiveModelListTimeout)
	defer cancel()
	if client.Registry().LaunchMintsCredentialCommand(ref.Provider) {
		// The preflight never mints (spec §10.1): a command-credentialed
		// launch's liveness is the child's first request to answer, so
		// the check validates structurally — the row must resolve at
		// facts depth and must not be disabled — and no live listing is
		// fetched with a credential the hub cannot materialize here.
		res, ferr := client.Registry().ResolveInstanceModelFacts(ref.Provider, ref.Model)
		if ferr != nil {
			if errors.Is(ferr, registry.ErrCodexModelNotListed) {
				// The child mints the command credential and can read the
				// instance's live roster; this process cannot without
				// minting, so leave the verdict to the launch itself.
				return nil
			}
			return ferr
		}
		if registry.BoolValue(res.Model.Disabled) {
			return fmt.Errorf("model %s is disabled", ref.Qualified())
		}
		return nil
	}
	// The registry's verdict is not final for a Codex id: the bundled roster
	// lags the backend, and the instance's live listing is the authority the
	// child applies before launching. On that refusal, fetch the listing and
	// judge membership in what the instance actually advertises.
	var resolveErr error
	if !client.CanServe(ref.Provider, ref.Model) {
		if _, resolveErr = client.Resolve(ref.Qualified()); resolveErr == nil {
			return fmt.Errorf("model %s is not available from provider %s", ref.Qualified(), ref.Provider)
		}
		if !errors.Is(resolveErr, registry.ErrCodexModelNotListed) {
			return resolveErr
		}
	}
	listing, err := client.Models(ctx, ref.Provider)
	if client.ListingProvesUnavailable(ref.Provider, listing) {
		// The account answered and offers nothing Evener can dispatch: a
		// registry row the roster omits is not this subscription's model.
		return fmt.Errorf("model %s is not available from provider %s", ref.Qualified(), ref.Provider)
	}
	if err != nil || !listing.Usable {
		// No live evidence either way: a registry refusal stands, and an
		// accepted reference passes.
		return resolveErr
	}
	for _, m := range listing.Models {
		if m.ModelID == ref.Model {
			return nil
		}
	}
	if resolveErr != nil {
		// The listing has been applied, so resolving again describes what the
		// instance actually advertises in the refusal's valid-model list.
		if _, err := client.Resolve(ref.Qualified()); err != nil {
			return err
		}
		return resolveErr
	}
	return fmt.Errorf("model %s is not available from provider %s", ref.Qualified(), ref.Provider)
}
