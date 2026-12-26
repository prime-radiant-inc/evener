package server

import (
	"context"
	"strings"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/appwire"
)

// wireRetrySafeCapabilities installs the retry-safe steer, queue and interrupt
// seams the AppWire handlers actually dispatch through (handleAppTurnSteer,
// handleAppTurnQueue, handleAppTurnInterrupt). Capabilities follow those
// registrations.
func wireRetrySafeCapabilities(s *Server) {
	s.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
		Steer: func(appwire.TurnSteerParams) (appwire.TurnSteerResponse, error) {
			return appwire.TurnSteerResponse{}, nil
		},
		Queue: func(appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
			return appwire.TurnQueueResponse{}, nil
		},
		Interrupt: func(context.Context, appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
			return appwire.TurnInterruptResponse{}, nil
		},
	})
}

// retrySafeInputNoops wires the four input-bearing retry-safe seams with
// callbacks that accept and do nothing.
func retrySafeInputNoops() RetrySafeTurnFunctions {
	return RetrySafeTurnFunctions{
		Start: func(appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
			return appwire.TurnStartResponse{}, nil
		},
		Steer: func(appwire.TurnSteerParams) (appwire.TurnSteerResponse, error) {
			return appwire.TurnSteerResponse{}, nil
		},
		Queue: func(appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
			return appwire.TurnQueueResponse{}, nil
		},
		Drain: func(appwire.TurnDrainAsSteerParams) (appwire.TurnDrainAsSteerResponse, error) {
			return appwire.TurnDrainAsSteerResponse{}, nil
		},
	}
}

// inputFromItems splits input items into the text and the images a turn callback
// is handed.
func inputFromItems(prompt string, items []appwire.InputItem) (string, []agent.ImageAttachment) {
	parts := []string{}
	if strings.TrimSpace(prompt) != "" {
		parts = append(parts, prompt)
	}
	images := make([]agent.ImageAttachment, 0)
	for _, item := range items {
		switch item.Type {
		case "text", "input_text", "":
			if strings.TrimSpace(item.Text) != "" {
				parts = append(parts, item.Text)
			}
		case "image", "input_image":
			images = append(images, agent.ImageAttachment{
				MediaType: item.MediaType,
				Data:      item.Data,
				Name:      item.Name,
			})
		}
	}
	return strings.Join(parts, "\n"), images
}
