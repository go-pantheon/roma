package life

import (
	"context"

	"github.com/go-pantheon/roma/pkg/ownership"
)

// Only the activation's event loop may access the object or advance its version.
type Persistent interface {
	ID() int64
	Token() ownership.Token
	Valid() bool
	UnsafeObject() any
	Save(context.Context) error
	Release(context.Context) error
}
