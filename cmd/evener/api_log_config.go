package main

import (
	"errors"
	"fmt"
	"strings"
)

// errInvalidAPILog identifies an --api-log value that is neither on nor off.
var errInvalidAPILog = errors.New("invalid --api-log")

// parseAPILog maps the --api-log flag value to the durable API-request logging
// decision. An empty value selects the default, off. The session still
// holds its ownership file and keeps any complete records from earlier runs.
func parseAPILog(value string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "off":
		return false, nil
	case "on":
		return true, nil
	default:
		return false, fmt.Errorf("%w %q (want on or off)", errInvalidAPILog, value)
	}
}
