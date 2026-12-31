//go:build !linux && !darwin

package hub

import "context"

func runTranscriptCatchup(context.Context, *WebServer) {}
