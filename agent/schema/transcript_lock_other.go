//go:build !linux && !darwin

package schema

import "errors"

func tryHistoryLock(string, int64, bool) (func(), error) { return nil, errors.ErrUnsupported }
