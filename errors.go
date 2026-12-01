package main

import (
	"errors"
	"fmt"
)

// Error kinds. They are part of the CLI contract: scripts and agents match on
// them (stderr JSON, batch output) and on the exit code each one maps to.
const (
	kindUsage       = "usage"        // the command line, the config or the input is wrong
	kindRefused     = "refused"      // TronGrid answered and said no (4xx or {"Error": ...})
	kindNoKeys      = "no_keys"      // no keys, or TronGrid rejected all of them
	kindRateLimited = "rate_limited" // every key stayed rate limited until the timeout
	kindNetwork     = "network"      // TronGrid is unreachable or answers 5xx
	kindPartial     = "partial"      // some requests of a batch failed
)

var exitCodes = map[string]int{
	kindUsage:       1,
	kindRefused:     2,
	kindNoKeys:      3,
	kindRateLimited: 4,
	kindNetwork:     5,
	kindPartial:     6,
}

// Error is the only error shape the tool reports.
type Error struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
	Status  int    `json:"status,omitzero"`
}

func (e *Error) Error() string { return e.Message }

func errorf(kind, format string, args ...any) *Error {
	return &Error{Kind: kind, Message: fmt.Sprintf(format, args...)}
}

// asError classifies any error; one that did not come from this tool is a
// usage error (flag parsing, unreadable files).
func asError(err error) *Error {
	if e, ok := errors.AsType[*Error](err); ok {
		return e
	}
	return errorf(kindUsage, "%s", err)
}
