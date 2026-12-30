package worker

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-util/xsync"
)

// ErrDesynced indicates that the Worker's underlying connection/dialog protocol
// stream may be out of sync and MUST NOT be reused. Callers must open a new
// connection and Client and query state by original ID instead of retrying.
var ErrDesynced = errors.New("mercury worker desynced: connection cannot be reused")

type desyncError struct {
	cause error
}

func (e *desyncError) Error() string {
	if e == nil || e.cause == nil {
		return ErrDesynced.Error()
	}
	return fmt.Sprintf("%s: %v", ErrDesynced.Error(), e.cause)
}

func (e *desyncError) Unwrap() []error {
	if e == nil || e.cause == nil {
		return []error{ErrDesynced}
	}
	return []error{ErrDesynced, e.cause}
}

func UnlogFilter(err error) bool {
	return errors.Is(err, xsync.ErrStopByTrigger) || IsConnectionError(err) || IsContextError(err) || xerrors.IsLogoutError(err) || errors.Is(err, io.EOF)
}

func IsConnectionError(err error) bool {
	return errors.Is(err, io.EOF)
}

func IsContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
