package sync

import (
	"errors"
	"fmt"
)

// ErrUpgradeRequired means the remote stream contains a table/column shape
// this client does not understand. Retrying the same page cannot succeed until
// the client is upgraded; callers must surface the gap instead of spinning.
var ErrUpgradeRequired = errors.New("client upgrade required")

type UpgradeRequiredError struct {
	Detail string
}

func (e *UpgradeRequiredError) Error() string {
	if e.Detail == "" {
		return ErrUpgradeRequired.Error()
	}
	return "client upgrade required: " + e.Detail
}

func (e *UpgradeRequiredError) Unwrap() error { return ErrUpgradeRequired }

func upgradeRequired(format string, args ...any) error {
	return &UpgradeRequiredError{Detail: fmt.Sprintf(format, args...)}
}
