package filecheck

import (
	"context"
	"os"
)

type key struct{}

// With attaches a per-open file validator to ctx. Consumers that open a file
// directly call Check immediately after opening and before reading any bytes.
func With(ctx context.Context, check func(path string, f *os.File) error) context.Context {
	if check == nil {
		return ctx
	}
	return context.WithValue(ctx, key{}, check)
}

// Check invokes the file validator attached to ctx, if any.
func Check(ctx context.Context, path string, f *os.File) error {
	if ctx == nil {
		return nil
	}
	check, _ := ctx.Value(key{}).(func(path string, f *os.File) error)
	if check == nil {
		return nil
	}
	return check(path, f)
}
