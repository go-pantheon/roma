package admission

import (
	"context"
	"errors"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// Count writes on the server side of the etcd client interceptor.
type retirementRPC struct {
	pb.UnimplementedLeaseServer
	pb.UnimplementedKVServer
	store        *registryStore
	stage, fault string
	mu           sync.Mutex
	calls        []string
}

func (p *retirementRPC) receive(ctx context.Context, stage string) error {
	p.mu.Lock()
	p.calls = append(p.calls, stage)
	p.mu.Unlock()
	if p.stage == stage {
		switch p.fault {
		case "disconnect":
			return status.Error(codes.Unavailable, "disconnected")
		case "timeout":
			<-ctx.Done()
			return ctx.Err()
		}
	}
	return nil
}

func (p *retirementRPC) reply(stage string, h *pb.ResponseHeader) error {
	if p.stage == stage {
		switch p.fault {
		case "lost":
			return status.Error(codes.Unavailable, "reply lost")
		case "deadline":
			return status.Error(codes.DeadlineExceeded, "reply lost")
		case "cluster":
			h.ClusterId++
		case "zero":
			h.ClusterId = 0
		}
	}
	return nil
}

func (p *retirementRPC) Txn(ctx context.Context, req *pb.TxnRequest) (*pb.TxnResponse, error) {
	if len(req.Success) > 0 && req.Success[0].GetRequestPut() != nil {
		return p.publish(ctx, req)
	}
	if err := p.receive(ctx, "remove"); err != nil {
		return nil, err
	}
	res, err := p.store.Txn(ctx, req)
	if err != nil {
		return nil, err
	}
	if p.stage == "remove" {
		switch p.fault {
		case "valid":
			res.Responses[0].GetResponseDeleteRange().Header = &pb.ResponseHeader{ClusterId: res.Header.ClusterId}
			res.Responses[1].GetResponseDeleteRange().Header = &pb.ResponseHeader{Revision: res.Header.Revision}
		case "inner cluster":
			res.Responses[0].GetResponseDeleteRange().Header = &pb.ResponseHeader{ClusterId: res.Header.ClusterId + 1}
		case "inner revision":
			res.Responses[1].GetResponseDeleteRange().Header = &pb.ResponseHeader{Revision: res.Header.Revision + 1}
		case "wrong type":
			res.Responses[0] = &pb.ResponseOp{Response: &pb.ResponseOp_ResponsePut{ResponsePut: &pb.PutResponse{}}}
		case "short":
			res.Responses[1].GetResponseDeleteRange().Deleted = 0
		case "extra":
			res.Responses = append(res.Responses, &pb.ResponseOp{})
		case "stale":
			res.Header.Revision = 1
		}
	}
	return res, p.reply("remove", res.Header)
}

func (p *retirementRPC) LeaseRevoke(ctx context.Context, req *pb.LeaseRevokeRequest) (*pb.LeaseRevokeResponse, error) {
	stage := "registration"
	if req.ID == 1 {
		stage = "boot"
	}
	if err := p.receive(ctx, stage); err != nil {
		return nil, err
	}
	res, err := p.store.LeaseRevoke(ctx, req)
	if err != nil {
		return nil, err
	}
	return res, p.reply(stage, res.Header)
}

func newRetirementRPC(t *testing.T, stage, fault string) *retirementRPC {
	t.Helper()
	store := newRegistryStore(t)
	p := &retirementRPC{store: store, stage: stage, fault: fault}
	listener := bufconn.Listen(1 << 16)
	server := grpc.NewServer()
	pb.RegisterLeaseServer(server, p)
	pb.RegisterKVServer(server, p)
	go func() {
		if err := server.Serve(listener); err != nil {
			t.Errorf("serve cleanup RPC: %v", err)
		}
	}()
	t.Cleanup(server.Stop)
	c, err := clientv3.New(clientv3.Config{
		Endpoints: []string{"127.0.0.1:1"}, MaxUnaryRetries: 3, Logger: zap.NewNop(),
		DialOptions: []grpc.DialOption{grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) })},
	})
	require.NoError(t, err)
	old := c.Lease
	c.KV, c.Lease = store.client.KV, rpcTTL{store, old}
	store.client = c
	t.Cleanup(func() { c.Lease = old; require.NoError(t, c.Close()) })
	return p
}

func (p *retirementRPC) assertCalls(t *testing.T, want ...string) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	require.Equal(t, want, p.calls)
}

func TestRegistrationRevokeRPC(t *testing.T) {
	t.Parallel()
	stages := []string{"remove", "registration", "boot"}
	for i, stage := range stages {
		faults := []string{"disconnect", "lost", "deadline", "timeout", "cluster", "zero"}
		if stage == "remove" {
			faults = append(faults, "short", "extra", "stale", "mismatch", "inner cluster", "inner revision", "wrong type")
		}
		for _, fault := range faults {
			t.Run(stage+"/"+fault, func(t *testing.T) {
				t.Parallel()
				checkRetirementRPC(t, stage, fault, stages[:i+1])
			})
		}
	}
}

func checkRetirementRPC(t *testing.T, stage, fault string, want []string) {
	t.Helper()
	p := newRetirementRPC(t, stage, fault)
	r, s := p.store.start(t, "player")
	require.NoError(t, r.Register(t.Context(), s))
	require.Eventually(t, r.gate.Ready, time.Second, time.Millisecond)
	if fault == "mismatch" {
		p.store.locked(func() { delete(p.store.rows, r.boot.SlotKey) })
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result := make(chan error, 2)
	for range 2 {
		go func() { result <- r.Deregister(ctx, s) }()
	}
	var first error
	for range 2 {
		select {
		case err := <-result:
			require.Error(t, err)
			require.NotErrorIs(t, err, context.Canceled)
			if first == nil {
				first = err
			}
			require.ErrorIs(t, err, first)
		case <-time.After(5 * time.Second):
			t.Fatal("deregistration did not finish")
		}
	}
	switch fault {
	case "disconnect", "lost":
		require.Equal(t, codes.Unavailable, status.Code(first))
	case "deadline", "timeout":
		require.Equal(t, codes.DeadlineExceeded, status.Code(first))
	default:
		require.ErrorIs(t, first, ownership.ErrFenced)
	}
	require.ErrorIs(t, r.gate.Err(), first)
	require.ErrorIs(t, r.close(""), first)
	p.assertCalls(t, want...)
	p.store.locked(func() {
		require.Equal(t, s.ID, string(p.store.rows[r.boot.PendingKey].Value))
		if stage == "remove" && (fault == "mismatch" || fault == "disconnect" || fault == "timeout") {
			require.Contains(t, p.store.rows, r.key)
		} else {
			require.NotContains(t, p.store.rows, r.key)
		}
	})
}

type retiringTransport struct {
	stopped, failed   chan struct{}
	startErr, stopErr error
}

func (*retiringTransport) Endpoint() (*url.URL, error) { return &url.URL{}, nil }
func (s *retiringTransport) Start(context.Context) error {
	select {
	case <-s.stopped:
	case <-s.failed:
	}
	return s.startErr
}
func (s *retiringTransport) Stop(context.Context) error { close(s.stopped); return s.stopErr }

func TestDeregisterKratosExit(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"success", "checkpoint", "boot", "registration", "remove", "mixed", "publish", "cancel", "monitor", "transport"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			checkKratosExit(t, fault)
		})
	}
}

func checkKratosExit(t *testing.T, fault string) {
	t.Helper()
	p := newRetirementRPC(t, fault, "deadline")
	if fault == "publish" {
		p.store.loseCommit = true
	}
	r, s := p.store.start(t, "room")
	endpoints := make([]*url.URL, 0, len(s.Endpoints))
	for _, ep := range s.Endpoints {
		u, err := url.Parse(ep)
		require.NoError(t, err)
		endpoints = append(endpoints, u)
	}
	saved := errors.New("checkpoint failed")
	framework := errors.New("transport failed")
	server := &retiringTransport{stopped: make(chan struct{}), startErr: context.Canceled}
	if fault == "mixed" {
		server.stopErr = errors.Join(context.Canceled, framework)
	}
	if fault == "transport" {
		server.startErr = errors.Join(context.Canceled, framework)
		server.failed = make(chan struct{})
	}
	if fault == "cancel" {
		server.stopErr = errors.Join(context.Canceled, context.Canceled)
	}
	var saves atomic.Int32
	checkpoint := func() error {
		saves.Add(1)
		if fault == "checkpoint" || fault == "mixed" || fault == "transport" || fault == "monitor" {
			return saved
		}
		return nil
	}
	app := NewApp(r.gate, r, checkpoint, []Server{server}, kratos.ID(s.ID), kratos.Name(s.Name), kratos.Version(s.Version), kratos.Metadata(s.Metadata), kratos.Endpoint(endpoints...), kratos.StopTimeout(time.Second))
	result := make(chan error, 1)
	go func() { result <- app.Run() }()
	if fault != "publish" {
		stopKratos(t, app, server, r, p.store, fault)
	}
	var runErr error
	select {
	case runErr = <-result:
	case <-time.After(5 * time.Second):
		t.Fatal("Kratos Run timed out")
	}
	require.EqualValues(t, 1, saves.Load())
	require.False(t, r.gate.node.Valid())
	require.ErrorIs(t, runErr, r.gate.Err())
	switch fault {
	case "publish":
		require.ErrorIs(t, runErr, context.DeadlineExceeded)
		p.assertCalls(t)
	case "monitor":
		require.ErrorIs(t, runErr, saved)
		require.ErrorIs(t, runErr, ownership.ErrFenced)
		require.ErrorIs(t, runErr, rpctypes.ErrLeaseNotFound)
		p.assertCalls(t)
	case "checkpoint", "mixed", "transport":
		require.ErrorIs(t, runErr, saved)
		if fault != "checkpoint" {
			require.ErrorIs(t, runErr, framework)
		}
		p.assertCalls(t)
	case "success", "cancel":
		require.NoError(t, runErr)
		p.assertCalls(t, "remove", "registration", "boot")
		p.store.locked(func() { require.Empty(t, p.store.leases); require.Len(t, p.store.rows, 1) })
	default:
		require.Equal(t, codes.DeadlineExceeded, status.Code(runErr))
		switch fault {
		case "remove":
			p.assertCalls(t, "remove")
		case "registration":
			p.assertCalls(t, "remove", "registration")
		default:
			p.assertCalls(t, "remove", "registration", "boot")
		}
	}
	p.store.locked(func() { require.Equal(t, s.ID, string(p.store.rows["/pantheon-local/pending/room"].Value)) })
}

func TestRegistrationRollbackRPC(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"none", "registration", "boot"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			p := newRetirementRPC(t, fault, "deadline")
			r, s := p.store.start(t, "player")
			p.store.locked(func() {
				p.store.beforePublish = func() { p.store.rows[r.boot.PendingKey] = &mvccpb.KeyValue{Version: 1, Value: []byte("prior")} }
			})
			err := r.Register(t.Context(), s)
			require.ErrorIs(t, err, ownership.ErrFenced)
			require.ErrorIs(t, r.close(""), err)
			if fault != "none" {
				require.Equal(t, codes.DeadlineExceeded, status.Code(err))
			}
			if fault == "registration" {
				p.assertCalls(t, "registration")
			} else {
				p.assertCalls(t, "registration", "boot")
			}
			require.Equal(t, "prior", string(p.store.rows[r.boot.PendingKey].Value))
		})
	}
}

func TestRegistrationEndpointChange(t *testing.T) {
	t.Parallel()
	p := newRetirementRPC(t, "", "")
	r, s := p.store.start(t, "room")
	require.NoError(t, r.Register(t.Context(), s))
	require.Eventually(t, r.gate.Ready, time.Second, time.Millisecond)
	p.store.client.SetEndpoints("127.0.0.1:2")
	require.ErrorIs(t, r.Deregister(t.Context(), s), ownership.ErrFenced)
	p.assertCalls(t)
	require.Contains(t, p.store.rows, r.boot.PendingKey)
}

func stopKratos(t *testing.T, app *kratos.App, server *retiringTransport, r *registrar, store *registryStore, fault string) {
	t.Helper()
	require.Eventually(t, r.gate.Ready, 2*time.Second, time.Millisecond)
	if fault == "transport" {
		close(server.failed)
		return
	}
	if fault == "monitor" {
		store.locked(func() { delete(store.leases, int64(r.lease)) })
		require.Eventually(t, func() bool { return errors.Is(r.gate.Err(), rpctypes.ErrLeaseNotFound) }, 3*time.Second, time.Millisecond)
	}
	stops := make(chan error, 2)
	for range 2 {
		go func() { stops <- app.Stop() }()
	}
	for range 2 {
		select {
		case err := <-stops:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("Kratos Stop timed out")
		}
	}
}
