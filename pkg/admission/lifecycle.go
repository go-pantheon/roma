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
	"google.golang.org/grpc"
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
		wrapped = append(wrapped, &appServer{Server: s, life: l})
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
	life    *lifecycle
	stopped atomic.Bool
}

func (s *appServer) Start(ctx context.Context) error {
	if err := s.Server.Start(ctx); err != nil {
		if !s.ignoreStartErr(ctx, err) {
			s.life.gate.fail(err)
		}
		s.life.cancel()
	}
	return nil
}

func (s *appServer) ignoreStartErr(ctx context.Context, err error) bool {
	if onlyError(err, context.Canceled) {
		return s.life.stopping.Load() || ctx.Err() != nil
	}
	// Kratos signals wg.Done before invoking server.Start, so a fast shutdown can
	// run gRPC GracefulStop before Serve enters and make Serve return
	// grpc.ErrServerStopped. Ignore only that confirmed shutdown race.
	return s.life.stopping.Load() && s.stopped.Load() && onlyError(err, grpc.ErrServerStopped)
}

func (s *appServer) Stop(ctx context.Context) error {
	s.stopped.Store(true)
	if err := s.Server.Stop(ctx); err != nil && !onlyError(err, context.Canceled) {
		s.life.gate.fail(err)
	}
	if ctx.Err() != nil {
		s.life.gate.fail(ctx.Err())
	}
	return nil
}

// Unwrap each branch separately. errors.Is alone would also match a joined
// expected stop error and a real transport failure.
func onlyError(err, target error) bool {
	if group, ok := err.(interface{ Unwrap() []error }); ok {
		causes := group.Unwrap()
		for _, cause := range causes {
			if !onlyError(cause, target) {
				return false
			}
		}
		return len(causes) > 0
	}
	if cause := errors.Unwrap(err); cause != nil {
		return onlyError(cause, target)
	}
	return errors.Is(err, target)
}
