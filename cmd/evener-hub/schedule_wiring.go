package hub

import (
	"context"
	"path/filepath"
	"strings"
	_ "time/tzdata" // Embed IANA timezone database in the hub binary (spec §5).

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/schedule"
)

// hubSchedules owns the hub's scheduled-jobs directory and its state, adapter, loop, and service.
type hubSchedules struct {
	dir        string
	store      *schedule.Store
	adapter    *hubScheduleAdapter
	loop       *schedule.Loop
	service    *schedule.Service
	operations *sessionOperations
}

// newHubSchedules builds the scheduled-jobs stack under <cfg.HubStateRoot>/schedules;
// an empty HubStateRoot leaves service/loop nil while RPC routes stay registered.
func newHubSchedules(
	cfg hubcore.WebConfig,
	sources *appsource.Registry,
	relays *hubRelay,
	operations *sessionOperations,
	server *appserver.Server,
) *hubSchedules {
	root := strings.TrimSpace(cfg.HubStateRoot)
	if root == "" {
		return &hubSchedules{operations: operations}
	}
	dir := filepath.Join(root, "schedules")
	store := schedule.NewStore(filepath.Join(dir, "state.json"))
	adapter := newHubScheduleAdapter(cfg, sources, relays, operations, nil)
	loop := schedule.NewLoop(dir, store, adapter)
	loop.SetLogger(hubLogFor(cfg))
	service := schedule.NewService(dir, store, loop)
	if server != nil {
		broadcast := func() { server.BroadcastAll(appwire.NotifyEvenerHubScheduleUpdated, appwire.EmptyParams{}) }
		loop.SetOnChange(broadcast)
		service.SetOnChange(broadcast)
	}
	return &hubSchedules{
		dir:        dir,
		store:      store,
		adapter:    adapter,
		loop:       loop,
		service:    service,
		operations: operations,
	}
}

// startScheduleLoop runs the hub's single scheduled-jobs loop on startBackground.
func startScheduleLoop(ctx context.Context, web *WebServer, startBackground func(func())) {
	if web == nil || web.schedules == nil || web.schedules.loop == nil {
		return
	}
	loop := web.schedules.loop
	startBackground(func() {
		loop.Start(ctx)
		<-ctx.Done()
		loop.Stop()
	})
}
