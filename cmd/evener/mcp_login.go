package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"strings"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/cmdutil"
)

const mcpLoginMaxAttempts = 5

type mcpClientPrompt struct {
	Name         string
	Continuation string
	Issuer       string
	Resource     string
	RedirectURI  string
	Scopes       []string
}

func runMCPLogin(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("mcp login", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts mcpCommonOptions
	registerMCPCommonFlags(fs, &opts)
	clientID := fs.String("client-id", "", "OAuth client ID for manual client registration")
	noBrowser := fs.Bool("no-browser", false, "do not open the authorize URL in a browser")
	var scopes stringSliceFlag
	fs.Var(&scopes, "scope", "OAuth scope to request (repeatable)")
	fs.Usage = func() {
		printMCPFlagUsage(stderr, fs,
			"evener mcp login [flags] <server>",
			"Sign in to an OAuth-eligible MCP server and store the resulting token.")
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := cmdutil.CheckLegacyDataDirs(); err != nil {
		return err
	}
	name, err := requireSingleArg(fs, "evener mcp login [flags] <server>", "server name",
		"evener mcp login --state-dir <dir> <server>")
	if err != nil {
		return err
	}
	if strings.TrimSpace(name) == "" {
		return errors.New("MCP server name is required")
	}
	opts.stateDirSet = flagSetHas(fs, "state-dir")

	ctx := context.Background()
	dir, err := opts.workingDir()
	if err != nil {
		return sanitizeMCPError(err)
	}
	if err := opts.validateExplicitDir(); err != nil {
		return sanitizeMCPError(err)
	}
	runtimeState, err := openMCPCLIRuntime(&opts)
	if err != nil {
		return sanitizeMCPError(err)
	}
	resolver := func(ctx context.Context, serverName, cwd string) (mcpauth.ResolvedServer, error) {
		if strings.TrimSpace(cwd) == "" {
			cwd = dir
		}
		return opts.resolveServer(ctx, cwd, serverName)
	}
	service := mcpauth.NewService(runtimeState.store, runtimeState.httpClient, resolver)
	service.Manager = runtimeState.tokens
	service.FlowTTL = mcpOAuthRecordTTL

	input := newMCPStdin(stdin)
	clientIDSet := flagSetHas(fs, "client-id")
	explicitClientID := strings.TrimSpace(*clientID)
	requestedScopes := []string(scopes)

	manualClientID := ""
	manualClientSecret := ""
	manualClientIssuer := ""
	manualClientResource := ""
	pendingRestartReuse := false
	if clientIDSet {
		if explicitClientID == "" {
			return &mcpauth.AuthError{
				Kind:    mcpauth.ErrKindConfiguration,
				Message: "client id must not be blank",
			}
		}
		if err := opts.ensureManualClientAllowed(ctx, dir, name); err != nil {
			return sanitizeMCPError(err)
		}
		manualClientID = explicitClientID
		manualClientSecret, err = input.readSecret("Client secret: ", stderr)
		if err != nil {
			return mcpInputError(err, "client secret input ended")
		}
	}
	req := mcpauth.BeginLoginRequest{
		Name:         name,
		CWD:          dir,
		Scopes:       requestedScopes,
		ClientID:     manualClientID,
		ClientSecret: manualClientSecret,
	}
	var lastPrompt mcpClientPrompt

	for range mcpLoginMaxAttempts {
		resp, err := service.BeginLogin(ctx, req)
		if err != nil {
			return sanitizeMCPError(err)
		}
		reuseManual := pendingRestartReuse
		pendingRestartReuse = false
		if resp.ClientRequired {
			if reuseManual && manualClientID != "" &&
				resp.Issuer != "" && resp.Issuer == manualClientIssuer &&
				resp.Resource != "" && resp.Resource == manualClientResource {
				req = mcpauth.BeginLoginRequest{
					Name:         name,
					CWD:          dir,
					Continuation: resp.Continuation,
					ClientID:     manualClientID,
					ClientSecret: manualClientSecret,
					Scopes:       requestedScopes,
				}
				continue
			}

			lastPrompt = mcpClientPrompt{
				Name:        resp.Name,
				Issuer:      resp.Issuer,
				Resource:    resp.Resource,
				RedirectURI: resp.RedirectURI,
				Scopes:      resp.Scopes,
			}
			prompt := lastPrompt
			prompt.Continuation = resp.Continuation
			if err := printMCPClientPrompt(stdout, prompt); err != nil {
				return err
			}
			enteredID, enteredSecret, err := promptMCPManualClient(input, stderr)
			if err != nil {
				return err
			}
			manualClientID, manualClientSecret = enteredID, enteredSecret
			manualClientIssuer, manualClientResource = resp.Issuer, resp.Resource
			req = mcpauth.BeginLoginRequest{
				Name:         name,
				CWD:          dir,
				Continuation: resp.Continuation,
				ClientID:     enteredID,
				ClientSecret: enteredSecret,
				Scopes:       requestedScopes,
			}
			continue
		}
		if req.ClientID != "" {
			manualClientIssuer, manualClientResource = resp.Issuer, resp.Resource
		} else {
			manualClientID, manualClientSecret = "", ""
			manualClientIssuer, manualClientResource = "", ""
		}
		lastPrompt = mcpClientPrompt{
			Name:        resp.Name,
			Issuer:      resp.Issuer,
			Resource:    resp.Resource,
			RedirectURI: resp.RedirectURI,
			Scopes:      resp.Scopes,
		}

		if err := printMCPAuthorizeFields(stdout, resp.AuthURL, resp.FlowID, resp.RedirectURI); err != nil {
			return err
		}
		if !*noBrowser {
			_ = openMCPAuthorizeURL(ctx, resp.AuthURL)
		}
		var complete mcpauth.CompleteResponse
		for {
			redirectURL, inputErr := input.readSecret("Redirect URL: ", stderr)
			if inputErr != nil {
				return mcpInputError(inputErr, "redirect URL input ended")
			}
			redirectURL = strings.TrimSpace(redirectURL)
			if redirectURL == "" {
				err = &mcpauth.AuthError{
					Kind:    mcpauth.ErrKindConfiguration,
					Message: "redirect URL is required",
				}
			} else {
				complete, err = service.CompleteLogin(ctx, mcpauth.CompleteLoginRequest{
					Name:        name,
					FlowID:      resp.FlowID,
					RedirectURL: redirectURL,
				})
			}
			if err == nil {
				break
			}
			sanitized := sanitizeMCPError(err)
			correctable := redirectURL == "" || mcpauth.IsCorrectableLoginRedirectError(err)
			if !input.isTerminal() || !correctable {
				return sanitized
			}
			if _, writeErr := fmt.Fprintln(stderr, sanitized.Error()); writeErr != nil {
				return writeErr
			}
			flushMCPWriter(stderr)
		}
		switch {
		case complete.ClientRequired:
			prompt := lastPrompt
			if complete.Name != "" {
				prompt.Name = complete.Name
			}
			prompt.Continuation = complete.Continuation
			if err := printMCPClientPrompt(stdout, prompt); err != nil {
				return err
			}
			enteredID, enteredSecret, err := promptMCPManualClient(input, stderr)
			if err != nil {
				return err
			}
			manualClientID, manualClientSecret = enteredID, enteredSecret
			manualClientIssuer, manualClientResource = prompt.Issuer, prompt.Resource
			req = mcpauth.BeginLoginRequest{
				Name:         name,
				CWD:          dir,
				Continuation: complete.Continuation,
				ClientID:     enteredID,
				ClientSecret: enteredSecret,
				Scopes:       requestedScopes,
			}
			continue
		case complete.Restart:
			pendingRestartReuse = manualClientID != "" && manualClientIssuer != ""
			req = mcpauth.BeginLoginRequest{
				Name:   name,
				CWD:    dir,
				Scopes: requestedScopes,
			}
			continue
		default:
			return nil
		}
	}
	return &mcpauth.AuthError{
		Kind:    mcpauth.ErrKindConfiguration,
		Message: "MCP sign-in did not complete; start sign-in again",
	}
}

// ensureManualClientAllowed rejects --client-id when the resolved server
// already configures oauth.clientId.
func (o *mcpCommonOptions) ensureManualClientAllowed(ctx context.Context, dir, name string) error {
	server, err := o.resolveServer(ctx, dir, name)
	if err != nil {
		return err
	}
	if strings.TrimSpace(server.OAuth.ClientID) != "" {
		return &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "manual client credentials cannot be used when server OAuth client is configured",
		}
	}
	return nil
}

func promptMCPManualClient(input *mcpStdin, stderr io.Writer) (string, string, error) {
	line, err := input.readVisibleLine("Client ID: ", stderr)
	if err != nil {
		return "", "", mcpInputError(err, "client ID input ended")
	}
	clientID := strings.TrimSpace(line)
	if clientID == "" {
		return "", "", &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "client id is required",
		}
	}
	secret, err := input.readSecret("Client secret: ", stderr)
	if err != nil {
		return "", "", mcpInputError(err, "client secret input ended")
	}
	return clientID, secret, nil
}

func printMCPAuthorizeFields(w io.Writer, authURL, flowID, redirectURI string) error {
	if redirectURI == "" {
		redirectURI = mcpauth.DefaultRedirectURI
	}
	for _, line := range []string{
		"authorize_url=" + authURL,
		"flow_id=" + flowID,
		"redirect_uri=" + redirectURI,
	} {
		if _, err := fmt.Fprintln(w, line); err != nil {
			return err
		}
	}
	flushMCPWriter(w)
	return nil
}

func printMCPClientPrompt(w io.Writer, prompt mcpClientPrompt) error {
	lines := []string{"name=" + prompt.Name, "client_required=true"}
	add := func(key, value string) {
		if value != "" {
			lines = append(lines, key+"="+value)
		}
	}
	add("continuation", prompt.Continuation)
	add("issuer", mcpauth.SanitizeURLForDisplay(prompt.Issuer))
	add("resource", mcpauth.SanitizeURLForDisplay(prompt.Resource))
	add("redirect_uri", prompt.RedirectURI)
	if len(prompt.Scopes) > 0 {
		add("scopes", strings.Join(prompt.Scopes, ","))
	}
	for _, line := range lines {
		if _, err := fmt.Fprintln(w, line); err != nil {
			return err
		}
	}
	flushMCPWriter(w)
	return nil
}

// openMCPAuthorizeURL launches the platform browser for authURL. Failure is
// non-fatal because the URL was already printed for manual use.
func openMCPAuthorizeURL(ctx context.Context, authURL string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "open", authURL)
	case "linux":
		cmd = exec.CommandContext(ctx, "xdg-open", authURL)
	default:
		return errors.New("opening a browser is unsupported on this platform")
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}
