package shell

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// transientRetryAttempts bounds how often a read-only volume server RPC is
// tried. The wait between attempts starts at transientRetryBackoff and
// doubles, so a check gives one server at most 1+2+4 s to come back.
var transientRetryAttempts int32 = 4

var transientRetryBackoff = time.Second

// isTransientRPCError reports a failure to reach a volume server rather than
// an answer from it: a dial that failed (a DNS timeout on the server's name
// arrives as Unavailable) or a call that ran out of time.
func isTransientRPCError(err error) bool {
	var se interface{ GRPCStatus() *status.Status }
	if !errors.As(err, &se) {
		return false
	}
	switch se.GRPCStatus().Code() {
	case codes.Unavailable, codes.DeadlineExceeded:
		return true
	}
	return false
}

// retryTransient runs a read-only call until it succeeds, fails for a reason
// other than reaching the server, or uses up its attempts.
func (vcd *volumeCheckDisk) retryTransient(what string, call func() error) error {
	backoff := transientRetryBackoff
	for attempt := int32(1); ; attempt++ {
		err := call()
		if err == nil || !isTransientRPCError(err) || attempt >= transientRetryAttempts {
			return err
		}
		vcd.write("retrying %s in %v (attempt %d of %d): %v", what, backoff, attempt+1, transientRetryAttempts, err)
		time.Sleep(backoff)
		backoff *= 2
	}
}

// volumeCheckError is one volume's failed check. It fails that volume's
// result, not the run: the other volumes are still checked.
type volumeCheckError struct {
	vid uint32
	err error
}

func (e *volumeCheckError) Error() string { return e.err.Error() }

func (e *volumeCheckError) Unwrap() error { return e.err }

func failedVolume(vid uint32, err error) error {
	return &volumeCheckError{vid: vid, err: err}
}

// volumeFailureSummary returns, when every failure in err is one volume's
// check, a single line naming those volumes, so a caller can publish them and
// keep the rest of the run's result. Any other failure is returned unchanged.
func volumeFailureSummary(err error) error {
	var vids []uint32
	var walk func(error) bool
	walk = func(e error) bool {
		if e == nil {
			return true
		}
		if v, ok := e.(*volumeCheckError); ok {
			vids = append(vids, v.vid)
			return true
		}
		if joined, ok := e.(interface{ Unwrap() []error }); ok {
			for _, inner := range joined.Unwrap() {
				if !walk(inner) {
					return false
				}
			}
			return true
		}
		return false
	}
	if !walk(err) {
		return err
	}
	if len(vids) == 0 {
		return nil
	}
	slices.Sort(vids)
	return fmt.Errorf("check incomplete on volumes %v", slices.Compact(vids))
}

// failedVolumeIds lists the volumes whose check failed in err.
func failedVolumeIds(err error) map[uint32]bool {
	failed := map[uint32]bool{}
	var walk func(error)
	walk = func(e error) {
		if v, ok := e.(*volumeCheckError); ok {
			failed[v.vid] = true
			return
		}
		if joined, ok := e.(interface{ Unwrap() []error }); ok {
			for _, inner := range joined.Unwrap() {
				walk(inner)
			}
		}
	}
	walk(err)
	return failed
}
