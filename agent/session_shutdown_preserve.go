package agent

import "context"

type signalShutdownContextKey struct{}

// WithSignalShutdown marks ctx as belonging to a daemon lifetime whose
// supervisor signal is signalCtx. A turn cancelled by that signal preserves
// its in-flight durable client-mutation execution for restore recovery instead
// of settling it as interrupted; cancellations that arrive while signalCtx is
// live (an explicit Stop, thread/shutdown, idle retirement) keep the ordinary
// settlement.
func WithSignalShutdown(ctx, signalCtx context.Context) context.Context {
	if signalCtx == nil {
		return ctx
	}
	return context.WithValue(ctx, signalShutdownContextKey{}, signalCtx)
}

func signalShutdownCancelled(ctx context.Context) bool {
	signalCtx, ok := ctx.Value(signalShutdownContextKey{}).(context.Context)
	return ok && signalCtx.Err() != nil
}
