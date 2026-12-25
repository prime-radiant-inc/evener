package hub

import (
	"context"
	"strings"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
)

var (
	loadSessionMetaForRename = schema.LoadSessionMeta
	saveSessionMetaForRename = schema.SaveSessionMeta
)

type threadNameMutation struct {
	projectKey string
	// announce is the title change the hub owes the thread's subscribers. A
	// live daemon announces its own rename; a stopped session has nobody else.
	announce *appwire.ThreadNameChangedParams
}

func registerThreadNameSetHandler(server *appserver.Server, cfg hubcore.WebConfig, sources *appsource.Registry, navigation *NavigationService) {
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerThreadNameSet, func(ctx context.Context, params appwire.ThreadNameSetParams) (appwire.EmptyResponse, error) {
		return setThreadName(ctx, server, cfg, sources, navigation, params)
	})
}

func setThreadName(ctx context.Context, server *appserver.Server, cfg hubcore.WebConfig, sources *appsource.Registry, navigation *NavigationService, params appwire.ThreadNameSetParams) (appwire.EmptyResponse, error) {
	ref, err := appwire.ParseRef(params.Ref)
	if err != nil {
		return appwire.EmptyResponse{}, appwire.InvalidParams(err.Error())
	}
	params.Ref = ref.String()
	params.Name = strings.TrimSpace(params.Name)
	if params.Name == "" {
		return appwire.EmptyResponse{}, appwire.InvalidParams("name is required")
	}

	epoch := sessionRequestRecoveryEpoch(ctx, cfg, params.Ref, "")
	mutation, err := withDeletionTargetOwnership(ctx, cfg, params.Ref, "", "", func() (threadNameMutation, error) {
		if err := refreshDaemonRestartRequiredError(ctx, cfg, params.Ref, "", ""); err != nil {
			return threadNameMutation{}, err
		}
		mutation, err := mutateThreadName(ctx, cfg, sources, ref, params, epoch)
		if err == nil && mutation.announce != nil {
			// Still under target ownership, so subscribers get the frames in
			// the order the saves committed.
			broadcastLocalThread(server, mutation.announce.Ref, mutation.announce.ThreadID, appwire.NotifyThreadNameChanged, *mutation.announce)
		}
		return mutation, err
	})
	if err != nil {
		return appwire.EmptyResponse{}, err
	}
	completeThreadNameMutation(cfg, navigation, mutation)
	return appwire.EmptyResponse{}, nil
}

func mutateThreadName(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, ref appwire.Ref, params appwire.ThreadNameSetParams, epoch uint64) (threadNameMutation, error) {
	if ref.SourceID != appwire.LocalSourceID || threadNameIsLive(cfg, ref.ThreadID) || cfg.Past == nil {
		return renameLiveThread(ctx, cfg, sources, ref, params, epoch)
	}
	entry, ok := cfg.Past.FindConversation(ref.ThreadID)
	if !ok {
		return renameLiveThread(ctx, cfg, sources, ref, params, epoch)
	}
	if err := refuseACPArchiveMutation(entry); err != nil {
		return threadNameMutation{}, err
	}
	meta, err := loadSessionMetaForRename(entry.StateDir, entry.Row().ID)
	if err != nil {
		return threadNameMutation{}, appwire.InternalError("load meta: " + err.Error())
	}
	if threadNameIsLive(cfg, ref.ThreadID) {
		return renameLiveThread(ctx, cfg, sources, ref, params, epoch)
	}
	meta.Name = params.Name
	meta.NameSource = "user"
	meta.NameUpdatedAt = time.Now().UTC()
	if err := saveSessionMetaForRename(entry.StateDir, meta); err != nil {
		return threadNameMutation{}, appwire.InternalError("save meta: " + err.Error())
	}
	// The save assigns a new Revision to the on-disk copy; the in-memory meta
	// still carries the pre-save one. Reload the committed meta so the index gets
	// the revision the save wrote, rather than letting a concurrent index advance
	// make UpdateMeta's staleness guard reject this rename. Surface a reload
	// failure instead of falling through with the stale in-memory revision, which
	// would leave the index serving the old name with no error reported.
	persisted, err := loadSessionMetaForRename(entry.StateDir, entry.Row().ID)
	if err != nil {
		return threadNameMutation{}, appwire.InternalError("reload meta: " + err.Error())
	}
	meta = persisted
	// UpdateMeta keeps the past index entry coherent with the saved meta; the
	// OnChange notification it fires is consumed by the main wiring (see
	// main.go), not by the rename completion below.
	cfg.Past.UpdateMeta(entry.Row().ID, meta)
	row := entry.Row()
	return threadNameMutation{
		projectKey: projectKeyForStateDir(entry.StateDir),
		announce: &appwire.ThreadNameChangedParams{
			ThreadID: row.ID, Ref: pastRowRef(cfg, row), Name: meta.Name, Source: meta.NameSource,
		},
	}, nil
}

func renameLiveThread(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, ref appwire.Ref, params appwire.ThreadNameSetParams, epoch uint64) (threadNameMutation, error) {
	if err := sessionActionRecoveryError(ctx, cfg, params.Ref, "", epoch); err != nil {
		return threadNameMutation{}, err
	}
	source, err := sourceForThread(sources, params.Ref, "")
	if err != nil {
		return threadNameMutation{}, appwire.Unavailable(err.Error())
	}
	if err := ensureThreadActionAvailable(ctx, source, params.Ref, "", "rename"); err != nil {
		return threadNameMutation{}, err
	}
	if err := source.SetThreadName(ctx, params); err != nil {
		return threadNameMutation{}, err
	}
	return refreshThreadNameMeta(cfg, ref, params.Name), nil
}

func refreshThreadNameMeta(cfg hubcore.WebConfig, ref appwire.Ref, name string) threadNameMutation {
	mutation := threadNameMutation{}
	if ref.SourceID != appwire.LocalSourceID || cfg.Past == nil {
		return mutation
	}
	entry, ok := cfg.Past.FindConversation(ref.ThreadID)
	if !ok {
		return mutation
	}
	mutation.projectKey = projectKeyForStateDir(entry.StateDir)
	meta, err := loadSessionMetaForRename(entry.StateDir, entry.Row().ID)
	if err != nil {
		// The rename is already durable in the daemon's own save. The index
		// stores rows, not detail, so it cannot rebuild the row from the entry;
		// leaving the old row for the next RefreshOne/Rebuild to fold is safer
		// than writing a meta whose detail fields were never loaded.
		return mutation
	}
	cfg.Past.UpdateMeta(entry.Row().ID, meta)
	return mutation
}

func completeThreadNameMutation(cfg hubcore.WebConfig, navigation *NavigationService, mutation threadNameMutation) {
	pokeMutationAttention(cfg)
	if navigation == nil {
		return
	}
	hint := navigationChangeHint{AllLoadedProjects: true}
	if mutation.projectKey != "" {
		hint = navigationChangeHint{Projects: []string{mutation.projectKey}}
	}
	// The rename is durably committed above; Invalidate queues the rebuild off
	// the RPC path (see Invalidate/refreshPending for the retry contract).
	navigation.Invalidate(hint)
}

func threadNameIsLive(cfg hubcore.WebConfig, threadID string) bool {
	if cfg.Roster == nil {
		return false
	}
	_, live := liveDaemonForThread(cfg.Roster, threadID)
	return live
}
