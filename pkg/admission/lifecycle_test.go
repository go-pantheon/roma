package admission

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	kratosgrpc "github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/stretchr/testify/require"
	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"
)

type lifecycleRegistry struct {
	registered chan *registry.ServiceInstance
	deregister func(context.Context, *registry.ServiceInstance) error
}

func (r *lifecycleRegistry) Register(_ context.Context, s *registry.ServiceInstance) error {
	if r.registered != nil {
		r.registered <- s
	}
	return nil
}

func (r *lifecycleRegistry) Deregister(ctx context.Context, s *registry.ServiceInstance) error {
	if r.deregister != nil {
		return r.deregister(ctx, s)
	}
	return nil
}

type stopBeforeStartServer struct {
	Server
	stopDone chan struct{}
	stopOnce sync.Once
	startErr chan error
}

func (s *stopBeforeStartServer) Start(ctx context.Context) error {
	<-s.stopDone
	err := s.Server.Start(ctx)
	s.startErr <- err
	return err
}

func (s *stopBeforeStartServer) Stop(ctx context.Context) error {
	err := s.Server.Stop(ctx)
	s.stopOnce.Do(func() { close(s.stopDone) })
	return err
}

type stubServer struct {
	endpoint *url.URL
	start    func(context.Context) error
	stop     func(context.Context) error
}

func (s *stubServer) Endpoint() (*url.URL, error) { return s.endpoint, nil }
func (s *stubServer) Start(ctx context.Context) error {
	if s.start != nil {
		return s.start(ctx)
	}
	<-ctx.Done()
	return nil
}

func (s *stubServer) Stop(ctx context.Context) error {
	if s.stop != nil {
		return s.stop(ctx)
	}
	return nil
}

func newBufconnGRPCServer() *kratosgrpc.Server {
	return kratosgrpc.NewServer(
		kratosgrpc.Listener(bufconn.Listen(1024)),
		kratosgrpc.Endpoint(&url.URL{Scheme: "grpc", Host: "127.0.0.1:9100"}),
	)
}

func TestLifecycleFastStopBeforeGRPCServe(t *testing.T) {
	t.Parallel()

	gate := New(new(testNode))
	reg := &lifecycleRegistry{registered: make(chan *registry.ServiceInstance, 1)}
	srv := &stopBeforeStartServer{
		Server:   newBufconnGRPCServer(),
		stopDone: make(chan struct{}),
		startErr: make(chan error, 1),
	}

	app := NewApp(gate, reg, func() error { return nil }, []Server{srv})
	done := make(chan error, 1)
	go func() { done <- app.Run() }()

	select {
	case <-reg.registered:
	case err := <-done:
		t.Fatalf("app exited before registration: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("registration timed out")
	}

	require.NoError(t, app.Stop())

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown timed out")
	}

	require.ErrorIs(t, <-srv.startErr, googlegrpc.ErrServerStopped)
	require.NoError(t, gate.Err())
	require.Equal(t, "drained", gate.Status().State)
}

func TestLifecycleDeregisterFailureWithFastStop(t *testing.T) {
	t.Parallel()

	deregErr := errors.New("deregister failed")
	gate := New(new(testNode))
	reg := &lifecycleRegistry{
		registered: make(chan *registry.ServiceInstance, 1),
		deregister: func(context.Context, *registry.ServiceInstance) error { return deregErr },
	}
	srv := &stopBeforeStartServer{
		Server:   newBufconnGRPCServer(),
		stopDone: make(chan struct{}),
		startErr: make(chan error, 1),
	}

	app := NewApp(gate, reg, func() error { return nil }, []Server{srv})
	done := make(chan error, 1)
	go func() { done <- app.Run() }()

	select {
	case <-reg.registered:
	case err := <-done:
		t.Fatalf("app exited before registration: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("registration timed out")
	}

	require.NoError(t, app.Stop())

	select {
	case err := <-done:
		require.ErrorIs(t, err, deregErr)
		require.NotErrorIs(t, err, googlegrpc.ErrServerStopped)
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown timed out")
	}

	require.ErrorIs(t, <-srv.startErr, googlegrpc.ErrServerStopped)
}

func TestLifecycleStartupGRPCStoppedPreserved(t *testing.T) {
	t.Parallel()

	gate := New(new(testNode))
	reg := &lifecycleRegistry{registered: make(chan *registry.ServiceInstance, 1)}
	gs := newBufconnGRPCServer()
	gs.GracefulStop()

	app := NewApp(gate, reg, func() error { return nil }, []Server{gs})
	done := make(chan error, 1)
	go func() { done <- app.Run() }()

	select {
	case err := <-done:
		require.ErrorIs(t, err, googlegrpc.ErrServerStopped)
		require.Equal(t, "failed", gate.Status().State)
	case <-time.After(5 * time.Second):
		t.Fatal("startup failure timed out")
	}
}

func TestLifecycleStoppingBeforeServerStopPreservesGRPCStopped(t *testing.T) {
	t.Parallel()

	inDeregister := make(chan struct{})
	releaseDeregister := make(chan struct{})
	gate := New(new(testNode))
	reg := &lifecycleRegistry{
		registered: make(chan *registry.ServiceInstance, 1),
		deregister: func(context.Context, *registry.ServiceInstance) error {
			close(inDeregister)
			<-releaseDeregister
			return nil
		},
	}
	srv := &stubServer{
		endpoint: &url.URL{Scheme: "grpc", Host: "127.0.0.1:9100"},
		start: func(context.Context) error {
			<-inDeregister
			return googlegrpc.ErrServerStopped
		},
	}

	app := NewApp(gate, reg, func() error { return nil }, []Server{srv})
	done := make(chan error, 1)
	go func() { done <- app.Run() }()

	select {
	case <-reg.registered:
	case err := <-done:
		t.Fatalf("app exited before registration: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("registration timed out")
	}

	stopDone := make(chan error, 1)
	go func() { stopDone <- app.Stop() }()

	<-inDeregister
	// While Deregister is still blocked (stopping=true, srv.Stop not yet called),
	// srv.Start returns grpc.ErrServerStopped and must be recorded on the gate.
	require.Eventually(t, func() bool {
		return errors.Is(gate.Err(), googlegrpc.ErrServerStopped)
	}, 5*time.Second, time.Millisecond)
	close(releaseDeregister)

	require.NoError(t, <-stopDone)
	select {
	case err := <-done:
		require.ErrorIs(t, err, googlegrpc.ErrServerStopped)
		require.Equal(t, "failed", gate.Status().State)
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown timed out")
	}
}

func TestLifecycleFastStopErrorClassification(t *testing.T) {
	t.Parallel()

	realErr := errors.New("transport failed")
	cases := []struct {
		name      string
		err       error
		wantErr   bool
		wantMatch []error
	}{
		{
			name:    "real grpc ErrServerStopped",
			err:     googlegrpc.ErrServerStopped,
			wantErr: false,
		},
		{
			name:    "single wrapped grpc ErrServerStopped",
			err:     fmt.Errorf("serve stopped: %w", googlegrpc.ErrServerStopped),
			wantErr: false,
		},
		{
			name:      "joined grpc ErrServerStopped and real error",
			err:       errors.Join(googlegrpc.ErrServerStopped, realErr),
			wantErr:   true,
			wantMatch: []error{googlegrpc.ErrServerStopped, realErr},
		},
		{
			name:      "wrapped joined grpc ErrServerStopped and real error",
			err:       fmt.Errorf("outer: %w", errors.Join(googlegrpc.ErrServerStopped, realErr)),
			wantErr:   true,
			wantMatch: []error{googlegrpc.ErrServerStopped, realErr},
		},
		{
			name:      "joined grpc ErrServerStopped and context canceled",
			err:       errors.Join(googlegrpc.ErrServerStopped, context.Canceled),
			wantErr:   true,
			wantMatch: []error{googlegrpc.ErrServerStopped, context.Canceled},
		},
		{
			name:      "joined context canceled and real error",
			err:       errors.Join(context.Canceled, realErr),
			wantErr:   true,
			wantMatch: []error{context.Canceled, realErr},
		},
		{
			name:    "fake string matching grpc ErrServerStopped",
			err:     errors.New(googlegrpc.ErrServerStopped.Error()),
			wantErr: true,
		},
		{
			name:      "real transport error during stop",
			err:       realErr,
			wantErr:   true,
			wantMatch: []error{realErr},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			stopDone := make(chan struct{})
			var stopOnce sync.Once
			gate := New(new(testNode))
			reg := &lifecycleRegistry{registered: make(chan *registry.ServiceInstance, 1)}
			srv := &stubServer{
				endpoint: &url.URL{Scheme: "grpc", Host: "127.0.0.1:9100"},
				start: func(context.Context) error {
					<-stopDone
					return tc.err
				},
				stop: func(context.Context) error {
					stopOnce.Do(func() { close(stopDone) })
					return nil
				},
			}

			app := NewApp(gate, reg, func() error { return nil }, []Server{srv})
			done := make(chan error, 1)
			go func() { done <- app.Run() }()

			select {
			case <-reg.registered:
			case err := <-done:
				t.Fatalf("app exited before registration: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("registration timed out")
			}

			require.NoError(t, app.Stop())

			select {
			case err := <-done:
				if !tc.wantErr {
					require.NoError(t, err)
					require.Equal(t, "drained", gate.Status().State)
					return
				}
				require.Error(t, err)
				require.Equal(t, "failed", gate.Status().State)
				for _, target := range tc.wantMatch {
					require.ErrorIs(t, err, target)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("shutdown timed out")
			}
		})
	}
}
