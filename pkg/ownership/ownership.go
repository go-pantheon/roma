// Package ownership fences entity writes with a Mongo generation and a process lease.
package ownership

import (
	"context"
	"errors"
)

type Token struct {
	Epoch                int64
	BootID, ActivationID string
}

type Node interface {
	BootID() string
	Valid() bool
	Alive(context.Context, string) (bool, error)
	Retire()
}

var (
	ErrFenced  = errors.New("ownership fenced")
	ErrUnknown = errors.New("ownership outcome unknown")
	ErrMissing = errors.New("ownership document missing")
	ErrClosed  = errors.New("ownership document closed")
)

type OwnedError struct{ BootID string }

func (e *OwnedError) Error() string { return "owned by boot " + e.BootID }
