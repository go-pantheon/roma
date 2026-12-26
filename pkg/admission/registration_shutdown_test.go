package admission

import (
	"context"
	"errors"
	"net"
	"net/url"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func TestDeregisterBeforeNextCheck(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := newRegistryStore(t)
		r, s := store.start(t, "room")
		require.NoError(t, r.Register(t.Context(), s))
		synctest.Wait()
		require.True(t, r.gate.Ready())
		require.Equal(t, "drained", r.gate.BeginDrain().State)
		lease := store.rows["/pantheon-local/slots/room"].Lease
		_, err := store.Revoke(t.Context(), clientv3.LeaseID(lease))
		require.NoError(t, err)
		require.True(t, r.gate.node.Valid())

		err = r.Deregister(t.Context(), s)
		require.ErrorIs(t, err, rpctypes.ErrLeaseNotFound)
		require.ErrorIs(t, err, ownership.ErrFenced)
		require.ErrorIs(t, r.gate.Err(), ownership.ErrFenced)
		require.Equal(t, "failed", r.gate.Status().State)
		require.False(t, r.gate.node.Valid())
		synctest.Wait()
		require.Equal(t, s.ID, string(store.rows["/pantheon-local/pending/room"].Value))
	})
}

type lostRevokeReply struct {
	pb.UnimplementedLeaseServer
	code  codes.Code
	calls atomic.Int32
}

func (s *lostRevokeReply) LeaseRevoke(context.Context, *pb.LeaseRevokeRequest) (*pb.LeaseRevokeResponse, error) {
	if s.calls.Add(1) > 1 {
		return nil, rpctypes.ErrGRPCLeaseNotFound
	}
	if s.code == codes.OK {
		return &pb.LeaseRevokeResponse{Header: &pb.ResponseHeader{ClusterId: 23}}, nil
	}
	return nil, status.Error(s.code, "revoke reply lost")
}

func TestRegistrationRevokeRPC(t *testing.T) {
	t.Parallel()
	for _, code := range []codes.Code{codes.OK, codes.Unavailable, codes.DeadlineExceeded} {
		t.Run(code.String(), func(t *testing.T) {
			t.Parallel()
			listener := bufconn.Listen(1 << 16)
			service := &lostRevokeReply{code: code}
			server := grpc.NewServer()
			pb.RegisterLeaseServer(server, service)
			go func() {
				if err := server.Serve(listener); err != nil {
					t.Errorf("serve lease RPC: %v", err)
				}
			}()
			defer server.Stop()
			client, err := clientv3.New(clientv3.Config{
				Endpoints:       []string{"127.0.0.1:1"},
				MaxUnaryRetries: 2,
				DialOptions: []grpc.DialOption{grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
					return listener.DialContext(ctx)
				})},
			})
			require.NoError(t, err)
			defer func() { require.NoError(t, client.Close()) }()
			r := newRegistrar(client, New(new(testNode)), nil)
			defer r.cancel()
			r.lease, r.cluster = 17, 23
			err = r.revoke(t.Context())
			require.EqualValues(t, 1, service.calls.Load())
			require.Equal(t, code, status.Code(err))
			require.Equal(t, code, status.Code(r.revoke(t.Context())))
			require.EqualValues(t, 1, service.calls.Load())
		})
	}
}

func TestDeregisterKratosExit(t *testing.T) {
	t.Parallel()
	store := newRegistryStore(t)
	r, s := store.start(t, "player")
	endpoints := make([]*url.URL, 0, len(s.Endpoints))
	for _, ep := range s.Endpoints {
		u, err := url.Parse(ep)
		require.NoError(t, err)
		endpoints = append(endpoints, u)
	}
	first := errors.New("final save failed")
	drain := func(context.Context) error {
		r.gate.BeginDrain()
		r.gate.RecordStop(first)
		return r.gate.Err()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	app := kratos.New(kratos.Context(ctx), kratos.ID(s.ID), kratos.Name(s.Name),
		kratos.Version(s.Version), kratos.Metadata(s.Metadata), kratos.Endpoint(endpoints...),
		kratos.Registrar(r), kratos.BeforeStop(drain), kratos.AfterStop(drain),
		kratos.AfterStart(func(context.Context) error { close(started); return nil }))
	result := make(chan error, 1)
	go func() { result <- app.Run() }()
	select {
	case <-started:
	case err := <-result:
		t.Fatalf("Run ended before registration: %v", err)
	case <-ctx.Done():
		t.Fatal("registration timed out")
	}
	require.Eventually(t, r.gate.Ready, time.Second, time.Millisecond)
	require.Equal(t, "drained", r.gate.BeginDrain().State)
	var lease int64
	store.locked(func() { lease = store.rows["/pantheon-local/slots/player"].Lease })
	_, err := store.Revoke(ctx, clientv3.LeaseID(lease))
	require.NoError(t, err)
	stopErr := app.Stop()
	// The retirement loop repeats Stop so Kratos can cancel its transports.
	require.NoError(t, app.Stop())
	select {
	case runErr := <-result:
		for _, got := range []error{stopErr, runErr} {
			require.ErrorIs(t, got, first)
			require.ErrorIs(t, got, ownership.ErrFenced)
			require.ErrorIs(t, got, rpctypes.ErrLeaseNotFound)
		}
	case <-ctx.Done():
		t.Fatal("Kratos did not complete shutdown")
	}
	store.locked(func() { require.Equal(t, 2, store.revokes[lease]) })
}

// Deliver the failed comparison after Deregister has cancelled the monitor.
type lastComparison struct {
	pb.KVClient
	failed chan struct{}
}

func (c lastComparison) Txn(ctx context.Context, in *pb.TxnRequest, opts ...grpc.CallOption) (*pb.TxnResponse, error) {
	res, err := c.KVClient.Txn(ctx, in, opts...)
	if err == nil && len(in.Success) == 0 && !res.Succeeded {
		close(c.failed)
		<-ctx.Done()
	}
	return res, err
}

func TestDeregisterDuringLastCheck(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := newRegistryStore(t)
		last := lastComparison{store, make(chan struct{})}
		store.client.KV = clientv3.NewKVFromKVClient(last, store.client)
		r, s := store.start(t, "player")
		require.NoError(t, r.Register(t.Context(), s))
		synctest.Wait()
		require.True(t, r.gate.Ready())
		require.Equal(t, "drained", r.gate.BeginDrain().State)
		store.locked(func() { store.rows["/pantheon-local/slots/player"].ModRevision++ })
		tickRegistration()
		select {
		case <-last.failed:
		default:
			t.Fatal("monitor did not compare the changed slot")
		}
		first := errors.New("checkpoint failed")
		r.gate.RecordStop(first)
		err := r.Deregister(t.Context(), s)
		for _, result := range []error{err, r.gate.Err()} {
			require.ErrorIs(t, result, ownership.ErrFenced)
			require.ErrorIs(t, result, first)
			require.NotErrorIs(t, result, context.Canceled)
		}
		require.False(t, r.gate.node.Valid())
		synctest.Wait()
		require.Empty(t, store.leases)
		require.Equal(t, s.ID, string(store.rows["/pantheon-local/pending/player"].Value))
	})
}
