package hosts

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/credentials"
)

// remoteHostAdminMutationMethods is the non-idempotent subset of the AppWire
// host-request catalog: the forwarded methods that change the remote host's
// durable state. The proxy forwards these on the outcome-unknown error mapping
// instead of the read methods' SessionUnavailable mapping.
var remoteHostAdminMutationMethods = map[string]struct{}{
	appwire.MethodEvenerHarnessAction:  {},
	appwire.MethodEvenerHarnessSetMode: {},

	appwire.MethodEvenerInstanceCreate:     {},
	appwire.MethodEvenerInstanceEdit:       {},
	appwire.MethodEvenerInstanceRemove:     {},
	appwire.MethodEvenerInstanceSetDefault: {},

	appwire.MethodEvenerLaunchSetLayer:  {},
	appwire.MethodEvenerLaunchTrustRepo: {},

	appwire.MethodEvenerMarketplaceAdd:       {},
	appwire.MethodEvenerMarketplaceRemove:    {},
	appwire.MethodEvenerMarketplaceEdit:      {},
	appwire.MethodEvenerPluginInstall:        {},
	appwire.MethodEvenerPluginUpgrade:        {},
	appwire.MethodEvenerPluginRemove:         {},
	appwire.MethodEvenerPluginEnable:         {},
	appwire.MethodEvenerPluginDisable:        {},
	appwire.MethodEvenerPluginSetAutoUpgrade: {},
	appwire.MethodEvenerPluginCheckNow:       {},

	appwire.MethodEvenerAuthLoginStart:           {},
	appwire.MethodEvenerAuthLoginComplete:        {},
	appwire.MethodEvenerAuthLogout:               {},
	appwire.MethodEvenerAuthApiKeySet:            {},
	appwire.MethodEvenerAuthApiKeyClear:          {},
	appwire.MethodEvenerAuthApiKeyConditionalSet: {},
	appwire.MethodEvenerAuthCredentialJsonSet:    {},
	appwire.MethodEvenerAuthDeviceStart:          {},
	appwire.MethodEvenerAuthDevicePoll:           {},

	appwire.MethodMCPServerOAuthLogin:    {},
	appwire.MethodMCPServerOAuthComplete: {},
	appwire.MethodMCPServerOAuthLogout:   {},

	appwire.MethodEvenerSettingsAgentsDocSet: {},
	appwire.MethodEvenerDirsCreate:           {},
}

// IsRemoteHostAdminMutation reports whether a forwarded method changes the
// remote host.
func IsRemoteHostAdminMutation(method string) bool {
	_, mutating := remoteHostAdminMutationMethods[method]
	return mutating
}

// remoteHostConfigNotifications is the exact set of host-owned config
// notifications the fan-out re-emits to the controller's browser clients,
// wrapped in evener/host/notification.
var remoteHostConfigNotifications = map[string]struct{}{
	appwire.NotifyEvenerAuthUpdated:              {},
	appwire.NotifyEvenerLaunchUpdated:            {},
	appwire.NotifyEvenerMarketplaceUpdated:       {},
	appwire.NotifyEvenerPluginUpdated:            {},
	appwire.NotifyEvenerSettingsAgentsDocChanged: {},
	appwire.NotifyMCPServerOAuthLoginCompleted:   {},
}

const (
	hostNotificationRetryBase = time.Second
	hostNotificationRetryMax  = 30 * time.Second
)

// IsRemoteHostConfigNotification reports whether method is one of the
// host-owned config notifications the fan-out re-emits.
func IsRemoteHostConfigNotification(method string) bool {
	_, ok := remoteHostConfigNotifications[method]
	return ok
}

// NotificationBroadcaster is the slice of *appserver.Server the fan-out needs.
type NotificationBroadcaster interface {
	BroadcastAll(method string, params any)
}

// AdminController serves evener/host/request: it forwards one allow-listed
// hub-scoped admin RPC to a named remote host's hub, and re-emits that host's
// config notifications to the controller's browser clients tagged with the
// host.
type AdminController struct {
	broadcaster  NotificationBroadcaster
	hosts        *hostreg.Registry
	sources      *appsource.Registry
	attachWakeMu sync.Mutex
	attachWake   map[string]chan struct{}
	fanOutMu     sync.Mutex
	fanOuts      map[string]context.CancelFunc
}

// NewAdminController constructs an AdminController.
func NewAdminController(broadcaster NotificationBroadcaster, hosts *hostreg.Registry, sources *appsource.Registry) *AdminController {
	return &AdminController{
		broadcaster: broadcaster,
		hosts:       hosts,
		sources:     sources,
		attachWake:  map[string]chan struct{}{},
		fanOuts:     map[string]context.CancelFunc{},
	}
}

// RegisterAdminHandlers installs the proxy and credential-push handlers and
// starts one notification fan-out per remote host bounded by ctx.
func RegisterAdminHandlers(ctx context.Context, server *appserver.Server, hosts *hostreg.Registry, sources *appsource.Registry, creds *credentials.Store, credsErr error) *AdminController {
	controller := NewAdminController(server, hosts, sources)
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHostRequest, controller.Request)
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHostPushCredentials, NewCredentialsPusher(controller, creds, credsErr).Push)
	controller.Start(ctx)
	return controller
}

// Request forwards one allow-listed admin RPC to the named host's hub.
func (c *AdminController) Request(ctx context.Context, params appwire.HostRequestParams) (json.RawMessage, error) {
	host := strings.TrimSpace(params.Host)
	if _, ok := c.hosts.Get(host); !ok {
		return nil, appwire.InvalidParams(fmt.Sprintf("unknown host %q", host))
	}
	if !appwire.IsHostRequestMethod(params.Method) {
		return nil, appwire.InvalidParams(fmt.Sprintf("method %q is not a permitted remote admin method", params.Method))
	}
	if params.Method == appwire.MethodEvenerFilesSearch {
		if raw := bytes.TrimSpace(params.Params); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
			var searchParams appwire.FilesSearchParams
			if err := json.Unmarshal(raw, &searchParams); err != nil {
				return nil, appwire.InvalidParams(fmt.Sprintf("invalid %s params: %v", params.Method, err))
			}
			if strings.TrimSpace(searchParams.Ref) != "" {
				return nil, appwire.InvalidParams(fmt.Sprintf("%s via %s does not permit ref", params.Method, appwire.MethodEvenerHostRequest))
			}
		}
	}
	remote, err := c.RemoteSourceFor(host)
	if err != nil {
		return nil, err
	}
	var out json.RawMessage
	var callErr error
	if IsRemoteHostAdminMutation(params.Method) {
		callErr = remote.AdminMutationCall(ctx, params.Method, params.Params, &out)
	} else {
		callErr = remote.AdminCall(ctx, params.Method, params.Params, &out)
	}
	if callErr != nil {
		return nil, callErr
	}
	return out, nil
}

// ForwardedHostRead reports an evener/host/request that forwards a read, which
// the RPC server runs off the connection's serial worker. The pool is the
// trimmed target host name.
func ForwardedHostRead(method string, params json.RawMessage) (pool string, ok bool) {
	if method != appwire.MethodEvenerHostRequest {
		return "", false
	}
	var forwarded appwire.HostRequestParams
	if json.Unmarshal(params, &forwarded) != nil || !appwire.IsHostRequestMethod(forwarded.Method) {
		return "", false
	}
	if IsRemoteHostAdminMutation(forwarded.Method) || forwarded.Method == appwire.MethodEvenerMarketplaceRefresh {
		return "", false
	}
	return strings.TrimSpace(forwarded.Host), true
}

// RemoteSourceFor returns the attached source for host, or typed Unavailable
// when the host cannot serve a proxied call.
func (c *AdminController) RemoteSourceFor(host string) (*appsource.RemoteHubSource, error) {
	return AttachedRemoteHostSource(c.sources, host)
}

// AttachedRemoteHostSource returns host's attached source, or typed
// Unavailable when the host cannot serve a remote call.
func AttachedRemoteHostSource(sources *appsource.Registry, host string) (*appsource.RemoteHubSource, error) {
	if sources == nil {
		return nil, appwire.Unavailable(fmt.Sprintf("host %q is not attached", host))
	}
	source, ok := sources.Source(host)
	if !ok {
		return nil, appwire.Unavailable(fmt.Sprintf("host %q is not attached", host))
	}
	remote, ok := source.(*appsource.RemoteHubSource)
	if !ok || !remote.Online() {
		return nil, appwire.Unavailable(fmt.Sprintf("host %q is not attached", host))
	}
	return remote, nil
}

// Start launches one fan-out goroutine per remote host source, and keeps
// launching for sources registered later.
func (c *AdminController) Start(ctx context.Context) {
	if c.sources == nil {
		return
	}
	c.sources.SetOnRemove(func(source appsource.Source) { c.stopFanOut(source.ID()) })
	c.sources.SetOnAdd(func(source appsource.Source) { c.launchFanOut(ctx, source) })
	for _, source := range c.sources.All() {
		c.launchFanOut(ctx, source)
	}
}

// launchFanOut starts source's host notification fan-out, replacing any loop
// already running under the same name, only while source is still the
// registry's current entry for the name.
func (c *AdminController) launchFanOut(ctx context.Context, source appsource.Source) {
	remote, ok := source.(*appsource.RemoteHubSource)
	if !ok {
		return
	}
	remote.SetHostNotificationFilter(IsRemoteHostConfigNotification)
	c.fanOutMu.Lock()
	if current, ok := c.sources.Source(remote.ID()); !ok || current != source {
		c.fanOutMu.Unlock()
		return
	}
	fanCtx, cancel := context.WithCancel(ctx)
	if stop, ok := c.fanOuts[remote.ID()]; ok {
		stop()
	}
	wake := c.takeAttachWakeOwnership(remote.ID())
	c.fanOuts[remote.ID()] = cancel
	c.fanOutMu.Unlock()
	go c.fanOut(fanCtx, remote, wake)
}

// stopFanOut ends host's notification fan-out and drops its per-host state only
// while no entry is registered under the name.
func (c *AdminController) stopFanOut(host string) {
	c.fanOutMu.Lock()
	if _, registered := c.sources.Source(host); registered {
		c.fanOutMu.Unlock()
		return
	}
	stop, ok := c.fanOuts[host]
	delete(c.fanOuts, host)
	c.clearAttachWake(host)
	c.fanOutMu.Unlock()
	if ok {
		stop()
	}
}

func (c *AdminController) clearAttachWake(host string) {
	c.attachWakeMu.Lock()
	delete(c.attachWake, host)
	c.attachWakeMu.Unlock()
}

func (c *AdminController) takeAttachWakeOwnership(host string) chan struct{} {
	ch := make(chan struct{}, 1)
	c.attachWakeMu.Lock()
	c.attachWake[host] = ch
	c.attachWakeMu.Unlock()
	return ch
}

func (c *AdminController) clearAttachWakeIfOwned(host string, ch chan struct{}) {
	c.attachWakeMu.Lock()
	if c.attachWake[host] == ch {
		delete(c.attachWake, host)
	}
	c.attachWakeMu.Unlock()
}

func (c *AdminController) fanOut(ctx context.Context, remote *appsource.RemoteHubSource, wake chan struct{}) {
	host := remote.ID()
	defer c.clearAttachWakeIfOwned(host, wake)
	delay := hostNotificationRetryBase
	for ctx.Err() == nil {
		if !remote.Online() {
			next, ok := c.fanOutBackoff(ctx, wake, delay)
			if !ok {
				return
			}
			delay = next
			continue
		}
		subCtx, cancel := context.WithCancel(ctx)
		notifications, err := remote.SubscribeHostNotifications(subCtx)
		if err != nil {
			cancel()
			next, ok := c.fanOutBackoff(ctx, wake, delay)
			if !ok {
				return
			}
			delay = next
			continue
		}
		delay = hostNotificationRetryBase
		c.relayHostNotifications(ctx, host, notifications)
		cancel()
		next, ok := c.fanOutBackoff(ctx, wake, delay)
		if !ok {
			return
		}
		delay = next
	}
}

func (c *AdminController) fanOutBackoff(ctx context.Context, wake chan struct{}, delay time.Duration) (time.Duration, bool) {
	if !c.hostNotificationBackoffOrAttach(ctx, wake, delay) {
		return delay, false
	}
	return nextHostNotificationBackoff(delay), true
}

// HostAttached signals host's fan-out to cut its backoff short and re-check
// attachment immediately.
func (c *AdminController) HostAttached(host string) {
	host = strings.TrimSpace(host)
	if host == "" {
		return
	}
	c.attachWakeMu.Lock()
	ch, ok := c.attachWake[host]
	if !ok {
		ch = make(chan struct{}, 1)
		c.attachWake[host] = ch
	}
	c.attachWakeMu.Unlock()
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (c *AdminController) hostNotificationBackoffOrAttach(ctx context.Context, wake <-chan struct{}, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	case <-wake:
		return true
	}
}

func (c *AdminController) relayHostNotifications(ctx context.Context, host string, notifications <-chan appwire.Notification) {
	for {
		select {
		case <-ctx.Done():
			return
		case notification, ok := <-notifications:
			if !ok {
				return
			}
			if _, ok := remoteHostConfigNotifications[notification.Method]; !ok {
				continue
			}
			c.broadcaster.BroadcastAll(appwire.NotifyEvenerHostNotification, appwire.HostNotificationParams{
				Host:   host,
				Method: notification.Method,
				Params: notification.Params,
			})
		}
	}
}

func nextHostNotificationBackoff(delay time.Duration) time.Duration {
	next := delay * 2
	if next > hostNotificationRetryMax {
		return hostNotificationRetryMax
	}
	return next
}
