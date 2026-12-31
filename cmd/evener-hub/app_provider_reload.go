package hub

import (
	"crypto/sha256"
	"fmt"
	"os"
	"runtime"
	"slices"
	"sync"
	"time"
	"weak"
)

const (
	providerReloadBackoffInitial = 30 * time.Second
	providerReloadBackoffMax     = 5 * time.Minute
)

// providerReloadNow is a clock seam for deterministic backoff tests.
var providerReloadNow = time.Now

type providerReloadRetry struct {
	unchangedFailures int
	nextRetry         time.Time
}

var (
	providerReloadRetryMu sync.Mutex
	providerReloadRetries = map[weak.Pointer[hubInstancesController]]providerReloadRetry{}
)

func providerReloadDue(c *hubInstancesController, now time.Time) bool {
	providerReloadRetryMu.Lock()
	state, ok := providerReloadRetries[weak.Make(c)]
	providerReloadRetryMu.Unlock()
	return !ok || state.nextRetry.IsZero() || !now.Before(state.nextRetry)
}

func clearProviderReloadRetry(c *hubInstancesController) {
	providerReloadRetryMu.Lock()
	delete(providerReloadRetries, weak.Make(c))
	providerReloadRetryMu.Unlock()
}

func recordProviderReloadFailure(c *hubInstancesController, now time.Time) {
	key := weak.Make(c)
	providerReloadRetryMu.Lock()
	state, existed := providerReloadRetries[key]
	state.unchangedFailures++
	delay := providerReloadBackoffInitial
	for range state.unchangedFailures - 1 {
		if delay >= providerReloadBackoffMax/2 {
			delay = providerReloadBackoffMax
			break
		}
		delay *= 2
	}
	state.nextRetry = now.Add(delay)
	providerReloadRetries[key] = state
	providerReloadRetryMu.Unlock()
	if !existed {
		runtime.AddCleanup(c, func(k weak.Pointer[hubInstancesController]) {
			providerReloadRetryMu.Lock()
			delete(providerReloadRetries, k)
			providerReloadRetryMu.Unlock()
		}, key)
	}
}

// userLayerEnabled reports whether this hub has an editable providers.toml to
// read. A registry can be wired without one (EVENER_PROVIDERS_CONFIG present
// and empty), which is the shape a child gets; the record watcher still has to
// run there, so only the file read below is gated on this.
func (c *hubInstancesController) userLayerEnabled() bool {
	return c.providersConfigPath != "" && (c.auth == nil || !c.auth.noUserLayer)
}

// refreshProviderFile adopts external edits under the same locks as instance
// mutations. Failed loads retain a recovery owner: the notice watcher retries
// once per tick even when the edited bytes have not changed. Only a changed
// registry or diagnostic invalidates clients, so an unchanged error is quiet.
func (c *hubInstancesController) refreshProviderFile() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.auth != nil {
		c.auth.credMu.Lock()
		defer c.auth.credMu.Unlock()
	}
	// The provider file exists only with a user layer. The Copilot record
	// observation and the registry reload below run either way: a hub started
	// with EVENER_PROVIDERS_CONFIG empty still serves the account's roster and
	// must adopt an external login or logout.
	fileChanged := false
	if c.userLayerEnabled() {
		raw, err := os.ReadFile(c.providersConfigPath)
		signature := providerConfigSignature(raw)
		if err != nil {
			signature = err.Error()
		}
		fileChanged = c.providerFileSignature != signature
		c.providerFileSignature = signature
	}
	var copilot map[string]string
	reg := c.reg.Get()
	if reg != nil {
		copilot = reg.CopilotAuthSignature()
	}
	changedAccounts := changedCopilotAccounts(c.copilotAuthSignature, copilot)
	c.copilotAuthSignature = copilot
	if !fileChanged && len(changedAccounts) == 0 {
		if !c.reg.WritesRefused() {
			clearProviderReloadRetry(c)
			return false
		}
		if !providerReloadDue(c, providerReloadNow()) {
			return false
		}
	}
	generation := c.reg.Generation()
	diagnostics := c.reg.Diagnostics()
	if reg != nil {
		for _, name := range changedAccounts {
			reg.ForgetLive(name)
		}
	}
	_ = c.reg.Reload()
	// Reset backoff on recovery or on any new file/account observation so the
	// first unchanged tick still gets one immediate retry; back off only when
	// unchanged bytes fail repeatedly.
	if !c.reg.WritesRefused() || fileChanged || len(changedAccounts) > 0 {
		clearProviderReloadRetry(c)
	} else {
		recordProviderReloadFailure(c, providerReloadNow())
	}
	return generation != c.reg.Generation() || !slices.Equal(diagnostics, c.reg.Diagnostics())
}

// changedCopilotAccounts names the instances whose mint-free record state
// differs between two observations, including a record that appeared or went
// away.
func changedCopilotAccounts(before, after map[string]string) []string {
	var names []string
	for name, state := range after {
		if old, ok := before[name]; !ok || old != state {
			names = append(names, name)
		}
	}
	for name := range before {
		if _, ok := after[name]; !ok {
			names = append(names, name)
		}
	}
	return names
}

func providerConfigSignature(raw []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}
