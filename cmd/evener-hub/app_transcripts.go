package hub

import (
	"context"
	"strings"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars"
)

var hubTranscriptRootForList = hubTranscriptRoot

func hubThreadTranscriptList(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadTranscriptListParams) (appwire.ThreadTranscriptListResponse, error) {
	root, err := hubTranscriptRootForList(ctx, cfg, sources, params.Ref)
	if err != nil {
		return appwire.ThreadTranscriptListResponse{}, err
	}
	rootRef := threadRef(root)
	if rootRef == "" {
		rootRef = strings.TrimSpace(params.Ref)
	}
	if rootRef == "" {
		return appwire.ThreadTranscriptListResponse{}, appwire.InvalidParams("thread ref is required")
	}

	targets := []appwire.ThreadTranscriptTarget{{
		Ref:      rootRef,
		ThreadID: envvars.FirstNonEmpty(root.ID, root.SessionID),
		Title:    "main session (live)",
		Kind:     "main",
		Status:   root.Status.Type,
		Source:   transcriptTargetSource(rootRef, root.Source),
	}}
	seen := map[string]struct{}{rootRef: {}}
	addTarget := func(thread appwire.Thread, turnsUsed int) {
		if thread.Evener.Kind != "subagent" || thread.Evener.ParentRef != rootRef {
			return
		}
		ref := threadRef(thread)
		if ref == "" {
			return
		}
		if _, ok := seen[ref]; ok {
			return
		}
		seen[ref] = struct{}{}
		title := envvars.FirstNonEmpty(thread.Name, thread.Preview, thread.AgentNickname, "subagent "+envvars.FirstNonEmpty(thread.ID, thread.SessionID, ref))
		targets = append(targets, appwire.ThreadTranscriptTarget{
			Ref:       ref,
			ThreadID:  envvars.FirstNonEmpty(thread.ID, thread.SessionID),
			Title:     title,
			Kind:      "subagent",
			Status:    thread.Status.Type,
			Source:    transcriptTargetSource(ref, thread.Source),
			TurnsUsed: turnsUsed,
		})
	}

	if sources != nil {
		for _, source := range sources.All() {
			resp, err := source.ListThreads(ctx, appwire.ThreadListParams{IncludeSubagents: true})
			if err != nil {
				continue
			}
			for _, thread := range resp.Data {
				if thread.Source == "" {
					thread.Source = source.ID()
				}
				if thread.Evener.Ref == "" {
					threadID := envvars.FirstNonEmpty(thread.ID, thread.SessionID)
					if threadID != "" {
						thread.Evener.Ref = appwire.Ref{SourceID: source.ID(), ThreadID: threadID}.String()
					}
				}
				addTarget(thread, len(thread.Turns))
			}
		}
	}
	if cfg.Past != nil {
		_, _ = cfg.Past.Rebuild()
		for _, row := range cfg.Past.Rows() {
			// A saved target is a subagent of the requested root; everything it
			// carries (ref, title, status, turn count) is a row fact, so the row
			// answers it without projecting the thread.
			if !row.IsSubagent || localAppRef(row.ParentSessionID) != rootRef {
				continue
			}
			ref := localAppRef(row.ID)
			if _, ok := seen[ref]; ok {
				continue
			}
			status, _, err := pastRowThreadStatus(ctx, cfg, row)
			if err != nil && !isDaemonDiscoveryError(err) {
				return appwire.ThreadTranscriptListResponse{}, err
			}
			_, name := pastRowThreadTitle(row)
			seen[ref] = struct{}{}
			targets = append(targets, appwire.ThreadTranscriptTarget{
				Ref:       ref,
				ThreadID:  row.ID,
				Title:     name,
				Kind:      "subagent",
				Status:    status,
				Source:    appwire.LocalSourceID,
				TurnsUsed: row.TurnCount,
			})
		}
	}

	return appwire.ThreadTranscriptListResponse{Data: targets}, nil
}

func hubTranscriptRoot(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, ref string) (appwire.Thread, error) {
	source, err := sourceForThreadWithDeletionFence(ctx, cfg, sources, ref, "")
	if err == nil {
		resp, readErr := source.ReadThread(ctx, appwire.ThreadReadParams{Ref: ref, IncludeTurns: false})
		if readErr == nil {
			return resp.Thread, nil
		}
		err = readErr
	}
	entry, ok := pastEntryForRead(cfg, appwire.ThreadReadParams{Ref: ref})
	if !ok {
		return appwire.Thread{}, err
	}
	meta, metaErr := entry.MetaFor()
	if metaErr != nil {
		// The picker's root is a resident row fact, so an unreadable metadata
		// file must not drop the session's targets; only the metadata-derived
		// fields the skeleton lacks are omitted.
		return pastEntryThreadSkeleton(ctx, cfg, entry)
	}
	thread, pastErr := projectPastEntryThread(ctx, cfg, entry, meta, pastEntryThreadProjection{tasks: true, diagnostics: true, projects: true})
	if pastErr != nil {
		return appwire.Thread{}, pastErr
	}
	return thread, nil
}

func threadRef(thread appwire.Thread) string {
	if strings.TrimSpace(thread.Evener.Ref) != "" {
		return thread.Evener.Ref
	}
	sourceID := strings.TrimSpace(thread.Source)
	threadID := envvars.FirstNonEmpty(thread.ID, thread.SessionID)
	if sourceID == "" || threadID == "" {
		return ""
	}
	return appwire.Ref{SourceID: sourceID, ThreadID: threadID}.String()
}

func transcriptTargetSource(refText, fallback string) string {
	if ref, err := appwire.ParseRef(refText); err == nil && ref.SourceID != "" {
		return ref.SourceID
	}
	return fallback
}
