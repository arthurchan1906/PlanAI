package sync

import (
	"errors"
	"fmt"
)

// NormalizeEpoch maps the pre-rebaseline implicit epoch (0) to 1.
func NormalizeEpoch(e int64) int64 {
	if e == 0 {
		return 1
	}
	return e
}

// ErrRebindRequired is returned when the server baseline generation changed
// and this device must re-bind (aipmc sync bind).
var ErrRebindRequired = errors.New("rebind required")

// RebindRequiredError carries the epoch/seq details of a stale device.
type RebindRequiredError struct {
	ProjectID         string
	LocalEpoch        int64
	RemoteEpoch       int64
	RemoteBaselineSeq int64
}

func (e *RebindRequiredError) Error() string {
	return fmt.Sprintf("server baseline changed (epoch %d -> %d, baseline_seq=%d): local device is stale; stop AIPMC and run: aipmc sync bind --project-id %s --yes",
		e.LocalEpoch, e.RemoteEpoch, e.RemoteBaselineSeq, e.ProjectID)
}

func (e *RebindRequiredError) Unwrap() error { return ErrRebindRequired }

func rebindErr(projectID string, localEpoch, remoteEpoch, remoteSeq int64) *RebindRequiredError {
	return &RebindRequiredError{
		ProjectID:         projectID,
		LocalEpoch:        localEpoch,
		RemoteEpoch:       remoteEpoch,
		RemoteBaselineSeq: remoteSeq,
	}
}

// epochMismatchFromErr reports whether err is the server's 409
// baseline_epoch_mismatch response, returning the remote seq/epoch.
func epochMismatchFromErr(err error) (remoteSeq, remoteEpoch int64, ok bool) {
	var ae *APIError
	if errors.As(err, &ae) && ae.Message == "baseline_epoch_mismatch" {
		return ae.BaselineSeq, ae.BaselineEpoch, true
	}
	return 0, 0, false
}
