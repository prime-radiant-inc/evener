package hub

import (
	"context"
	"encoding/json"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
)

func speechSettings(cfg hubcore.WebConfig, selection hubcore.SpeechSelection) *appwire.SpeechSettings {
	if cfg.SpeechStore == nil || cfg.AuthToken == "" {
		return nil
	}
	target, ok := speechProvider(cfg, selection)
	return &appwire.SpeechSettings{
		Revision:  selection.Revision,
		Provider:  selection.Provider,
		Model:     selection.Model,
		Available: ok,
		WireModel: target.wireModel,
	}
}

func registerSpeechSettings(server *appserver.Server, cfg hubcore.WebConfig) {
	store := cfg.SpeechStore
	if store == nil || cfg.AuthToken == "" {
		return
	}
	store.Changed.OnCommitted(func(selection hubcore.SpeechSelection) {
		server.BroadcastAll(appwire.NotifyEvenerSettingsSpeechChanged, speechSettings(cfg, selection))
	})
	server.Router().Handle(appwire.MethodEvenerSettingsSpeechSet, func(_ context.Context, raw json.RawMessage) (any, error) {
		// Turning dictation off requires explicit empty strings. Missing or
		// null fields must never clear a destination or imply revision zero.
		var input struct {
			ExpectedRevision *uint64 `json:"expectedRevision"`
			Provider         *string `json:"provider"`
			Model            *string `json:"model"`
		}
		if json.Unmarshal(raw, &input) != nil || input.ExpectedRevision == nil || input.Provider == nil || input.Model == nil {
			return nil, appwire.InvalidParams("expectedRevision, provider and model are required")
		}
		params := appwire.SpeechSettingsSetParams{ExpectedRevision: *input.ExpectedRevision, Provider: *input.Provider, Model: *input.Model}
		if params.Provider != "" || params.Model != "" {
			candidate := hubcore.SpeechSelection{Provider: params.Provider, Model: params.Model}
			if _, ok := speechProvider(cfg, candidate); !ok {
				return nil, appwire.InvalidParams("Choose an enabled speech provider and model with a configured credential.")
			}
		}
		saved, err := store.Set(params)
		if err != nil {
			return nil, err
		}
		return speechSettings(cfg, saved), nil
	})
}
