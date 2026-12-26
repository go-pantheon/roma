package admission

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/transport"
	"github.com/go-pantheon/roma/pkg/ownership"
)

type Server interface {
	transport.Server
	transport.Endpointer
}

// Kratos v3 stops before cancelling transports if Deregister returns an
// error. Keep the business result on the gate and report it from Run.
type lifecycle struct {
	gate     *Gate
	registry registry.Registrar
	instance *registry.ServiceInstance
	cancel   context.CancelFunc
	drain    func()
	finish   sync.Once
	stopping atomic.Bool
}

func NewApp(g *Gate, rr registry.Registrar, checkpoint func() error, servers []Server, opts ...kratos.Option) *kratos.App {
	ctx, cancel := context.WithCancel(context.Background())
	l := &lifecycle{gate: g, registry: rr, cancel: cancel}
	l.drain = sync.OnceFunc(func() {
		g.BeginDrain()
		ownership.BeginShutdown(g.node, drainLimit)
		g.RecordStop(checkpoint())
	})
	wrapped := make([]transport.Server, 0, len(servers))
	for _, s := range servers {
		wrapped = append(wrapped, appServer{s, l})
	}
	return kratos.New(append(opts,
		kratos.Context(ctx), kratos.Registrar(l), kratos.Server(wrapped...),
		kratos.BeforeStart(func(context.Context) error {
			if !g.node.Valid() {
				cancel()
				return ownership.ErrFenced
			}
			return nil
		}),
		kratos.BeforeStop(func(context.Context) error { l.drain(); return nil }),
		kratos.AfterStop(func(context.Context) error {
			defer cancel()
			l.shutdown(l.instance)
			return g.Err()
		}),
	)...)
}

func (l *lifecycle) Register(ctx context.Context, s *registry.ServiceInstance) error {
	if err := l.registry.Register(ctx, s); err != nil {
		// A direct return would leave Kratos's already started servers running.
		l.gate.fail(err)
		l.cancel()
	} else {
		l.instance = s
	}
	return nil
}

func (l *lifecycle) Deregister(_ context.Context, s *registry.ServiceInstance) error {
	l.shutdown(s)
	return nil
}

func (l *lifecycle) shutdown(s *registry.ServiceInstance) {
	l.finish.Do(func() {
		l.stopping.Store(true)
		l.drain()
		if s != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := l.registry.Deregister(ctx, s); err != nil {
				l.gate.fail(err)
			}
		}
	})
}

// An errgroup keeps only one error and Kratos discards any error matching
// context.Canceled. Capture transport failures before either decision.
type appServer struct {
	Server
	life *lifecycle
}

func (s appServer) Start(ctx context.Context) error {
	if err := s.Server.Start(ctx); err != nil {
		if !onlyCanceled(err) || (!s.life.stopping.Load() && ctx.Err() == nil) {
			s.life.gate.fail(err)
		}
		s.life.cancel()
	}
	return nil
}

func (s appServer) Stop(ctx context.Context) error {
	if err := s.Server.Stop(ctx); err != nil && !onlyCanceled(err) {
		s.life.gate.fail(err)
	}
	if ctx.Err() != nil {
		s.life.gate.fail(ctx.Err())
	}
	return nil
}

// Unwrap each branch separately. errors.Is alone would also match a joined
// cancellation and a real transport failure.
func onlyCanceled(err error) bool {
	if group, ok := err.(interface{ Unwrap() []error }); ok {
		for _, cause := range group.Unwrap() {
			if !onlyCanceled(cause) {
				return false
			}
		}
		return len(group.Unwrap()) > 0
	}
	if cause := errors.Unwrap(err); cause != nil {
		return onlyCanceled(cause)
	}
	return errors.Is(err, context.Canceled)
}
