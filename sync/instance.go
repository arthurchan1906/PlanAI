package sync

import (
	"errors"
	"fmt"
)

// InstanceMismatchError reports that the server is not the instance this
// device is bound to: (server_id, instance_generation) differ from what was
// pinned at the last successful bind/enable. The local database must not be
// pushed into a different history, so callers treat it like a rebind
// condition.
type InstanceMismatchError struct {
	ExpectedServerID string
	ExpectedGen      int64
	ActualServerID   string
	ActualGen        int64
}

func (e *InstanceMismatchError) Error() string {
	return fmt.Sprintf("server instance changed: this device is bound to server_id=%s instance_generation=%d, but the server reports server_id=%s instance_generation=%d; verify you are talking to the same server and run `aipmc sync bind` to re-pin",
		e.ExpectedServerID, e.ExpectedGen, e.ActualServerID, e.ActualGen)
}

// Unwrap makes instance mismatches stop the sync worker like any other
// rebind-required condition (RunWorker checks errors.Is(err, ErrRebindRequired)).
func (e *InstanceMismatchError) Unwrap() error { return ErrRebindRequired }

// identityMismatch reports whether the remote identity contradicts the local
// pin. Servers that do not report an identity (empty values, legacy) are
// treated as unknown and never mismatch.
func identityMismatch(localServerID string, localGen int64, remoteServerID string, remoteGen int64) bool {
	if remoteServerID == "" && remoteGen == 0 {
		return false
	}
	if localServerID != "" && remoteServerID != "" && localServerID != remoteServerID {
		return true
	}
	if localGen > 0 && remoteGen > 0 && localGen != remoteGen {
		return true
	}
	return false
}

// verifyServerIdentity refuses to continue when the server identity differs
// from the pinned one. A zero local pin (fresh device) always passes.
func verifyServerIdentity(cfg Config, st RemoteStatus) error {
	if identityMismatch(cfg.ServerID, cfg.InstanceGeneration, st.ServerID, st.InstanceGeneration) {
		return &InstanceMismatchError{
			ExpectedServerID: cfg.ServerID, ExpectedGen: cfg.InstanceGeneration,
			ActualServerID: st.ServerID, ActualGen: st.InstanceGeneration,
		}
	}
	return nil
}

// applyServerIdentity pins the server identity reported by status. Servers
// that do not report one leave the existing pin untouched.
func applyServerIdentity(cfg *Config, st RemoteStatus) {
	if st.ServerID != "" {
		cfg.ServerID = st.ServerID
		cfg.InstanceGeneration = st.InstanceGeneration
	}
}

// wrapInstanceError converts the server's 409 instance_mismatch response into
// an InstanceMismatchError carrying the local expectation.
func wrapInstanceError(cfg Config, err error) error {
	var ae *APIError
	if errors.As(err, &ae) && ae.Message == "instance_mismatch" {
		return &InstanceMismatchError{
			ExpectedServerID: cfg.ServerID, ExpectedGen: cfg.InstanceGeneration,
			ActualServerID: ae.ServerID, ActualGen: ae.InstanceGeneration,
		}
	}
	return err
}

// wrapInstanceAPIError is wrapInstanceError for paths (engine push/pull) that
// only hold the Client with its pinned expectation.
func wrapInstanceAPIError(c *Client, err error) error {
	var ae *APIError
	if !errors.As(err, &ae) || ae.Message != "instance_mismatch" {
		return err
	}
	var sid string
	var gen int64
	if c != nil {
		sid, gen = c.expectedInstance()
	}
	return &InstanceMismatchError{
		ExpectedServerID: sid, ExpectedGen: gen,
		ActualServerID: ae.ServerID, ActualGen: ae.InstanceGeneration,
	}
}
