package hub

import (
	"context"
	"fmt"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

func validateAppWireInputItems(items []appwire.InputItem) error {
	return validateAppWireInputItemsWithExisting(items, 0)
}

func validateAppWireInputItemsWithExisting(items []appwire.InputItem, imageCount int) error {
	// Images the caller already holds count against the shared attachment cap;
	// only their bytes are absent from this item list.
	attachments, fileBytes, totalBytes := imageCount, 0, 0
	for i, it := range items {
		switch {
		case isImageInputItem(it):
			attachments++
			imageCount++
			totalBytes += len(it.Data)
			if imageCount > hubcore.SendMaxImageItems {
				return fmt.Errorf("items exceeds %d-image limit", hubcore.SendMaxImageItems)
			}
			if len(it.Data) > hubcore.SendMaxImageBytes {
				return fmt.Errorf("items[%d] %q exceeds %d-byte limit", i, it.Name, hubcore.SendMaxImageBytes)
			}
		case it.Type == "file":
			attachments++
			fileBytes += len(it.Data)
			totalBytes += len(it.Data)
			if len(it.Data) > hubcore.SendMaxFileBytes {
				return fmt.Errorf("items[%d] %q exceeds %d-byte file limit", i, it.Name, hubcore.SendMaxFileBytes)
			}
			if fileBytes > hubcore.SendMaxTotalFileBytes {
				return fmt.Errorf("items exceed %d cumulative file bytes", hubcore.SendMaxTotalFileBytes)
			}
		default:
			continue
		}
		if attachments > hubcore.SendMaxAttachments {
			return fmt.Errorf("items exceeds %d-attachment limit", hubcore.SendMaxAttachments)
		}
	}
	if totalBytes > hubcore.SendMaxTotalAttachmentBytes {
		return fmt.Errorf("items exceed %d total attachment bytes", hubcore.SendMaxTotalAttachmentBytes)
	}
	return nil
}

func isImageInputItem(it appwire.InputItem) bool {
	return it.Type == "image" || it.Type == "input_image"
}

// containsFileInputItem reports whether an input carries a file attachment, the
// condition under which the hub must prove the target's FileInput capability
// before forwarding or spawning.
func containsFileInputItem(items []appwire.InputItem) bool {
	for _, item := range items {
		if item.Type == "file" {
			return true
		}
	}
	return false
}

// containsSkillInputItem reports whether an input carries a canonical skill
// selection, the condition under which the hub must prove the target's
// SkillInput capability before forwarding.
func containsSkillInputItem(items []appwire.InputItem) bool {
	for _, item := range items {
		if item.Type == "skill" || item.Type == "command" {
			return true
		}
	}
	return false
}

// ensureSkillInputSupported gates a skill-bearing input on the capability the
// target itself advertises, mirroring ensureThreadActionAvailable: the read
// carries no subscription and no turns, only the capability verdict. Fail
// closed — a target whose capability cannot be read, or that advertises none
// (an older daemon), cannot authorize a skill selection. The selection is
// rejected verbatim rather than degraded into slash prose or a text-only
// mutation, so the client keeps what it composed for an explicit retry.
func ensureSkillInputSupported(ctx context.Context, source appsource.Source, ref, threadID string, input []appwire.InputItem) error {
	return prepareInputMode(ctx, source, ref, threadID, input, nil, "", nil)
}

// prepareInputMode checks the live daemon's capabilities before forwarding any
// input mode. Start supplies the row its relay already prepared. Queue and steer
// read only when a selection or an ask fence needs a capability verdict.
func prepareInputMode(ctx context.Context, source appsource.Source, ref, threadID string, input []appwire.InputItem, revision *uint64, bootGeneration string, prepared *appwire.Thread) error {
	if err := appwire.ValidateAskFence(revision, bootGeneration); err != nil {
		return err
	}
	if revision == nil && !containsSkillInputItem(input) && !containsFileInputItem(input) {
		return nil
	}
	if prepared == nil {
		resp, err := source.ReadThread(ctx, appwire.ThreadReadParams{Ref: ref, ThreadID: threadID, IncludeTurns: false})
		if err != nil {
			return uncheckedError{err}
		}
		prepared = &resp.Thread
	}
	if revision != nil {
		if err := requireAskFenceSupport(prepared.Evener.Capabilities.AskFence); err != nil {
			return err
		}
	}
	if err := appwire.ValidateSkillInputSupport(input, prepared.Evener.Capabilities.SkillInput); err != nil {
		return appwire.InvalidParams(err.Error())
	}
	if err := appwire.ValidateCommandInputSupport(input, prepared.Evener.Capabilities.CommandInput); err != nil {
		return appwire.InvalidParams(err.Error())
	}
	if err := appwire.ValidateFileInputSupport(input, prepared.Evener.Capabilities.FileInput); err != nil {
		return appwire.InvalidParams(err.Error())
	}
	return nil
}

func requireAskFenceSupport(supported bool) error {
	if !supported {
		return appwire.WireError{Code: appwire.CodeInvalidParams, Message: "the target daemon does not support ask fencing", Data: appwire.ErrorData{EvenerErrorInfo: appwire.ErrorAskFenceUnsupportedOnDaemon}}
	}
	return nil
}
