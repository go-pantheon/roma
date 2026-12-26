package admission

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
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
		require.Len(t, store.leases, 2)
		require.Empty(t, store.revokes)
		require.Equal(t, s.ID, string(store.rows["/pantheon-local/pending/player"].Value))
	})
}

// Return a confirmed loss from the last boot renewal as release joins it.
type lastRenewal struct {
	*registryStore
	started chan struct{}
}

func (l lastRenewal) KeepAliveOnce(ctx context.Context, id clientv3.LeaseID) (*clientv3.LeaseKeepAliveResponse, error) {
	if id != 1 {
		return l.registryStore.KeepAliveOnce(ctx, id)
	}
	close(l.started)
	<-ctx.Done()
	return nil, rpctypes.ErrLeaseNotFound
}

func TestBootLostDuringRelease(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := newRegistryStore(t)
		last := lastRenewal{store, make(chan struct{})}
		store.client.Lease = last
		r, s := store.start(t, "room")
		require.NoError(t, r.Register(t.Context(), s))
		time.Sleep(3 * time.Second)
		synctest.Wait()
		select {
		case <-last.started:
		default:
			t.Fatal("boot renewal not started")
		}
		require.True(t, r.gate.Ready())
		require.ErrorIs(t, r.Deregister(t.Context(), s), ownership.ErrFenced)
		require.ErrorIs(t, r.gate.Err(), ownership.ErrFenced)
		require.Equal(t, 1, store.removals)
		require.Equal(t, map[int64]int{int64(r.lease): 1}, store.revokes)
		require.Contains(t, store.rows, r.boot.PendingKey)
	})
}

// A compare-only monitor transaction must never contain operation results.
type unexpectedOperation struct {
	pb.KVClient
	header       *pb.ResponseHeader
	waitForClose bool
	checks       int
}

func (c *unexpectedOperation) Txn(ctx context.Context, req *pb.TxnRequest, opts ...grpc.CallOption) (*pb.TxnResponse, error) {
	res, err := c.KVClient.Txn(ctx, req, opts...)
	if err != nil || len(req.Success) != 0 || !res.Succeeded {
		return res, err
	}
	c.checks++
	if c.checks == 2 {
		if c.waitForClose {
			<-ctx.Done()
		}
		res.Responses = []*pb.ResponseOp{{Response: &pb.ResponseOp_ResponsePut{
			ResponsePut: &pb.PutResponse{Header: c.header},
		}}}
	}
	return res, nil
}

func TestUnexpectedMonitorOperation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		header       *pb.ResponseHeader
		waitForClose bool
	}{
		{"extra", nil, false},
		{"cluster", &pb.ResponseHeader{ClusterId: 999}, false},
		{"revision", &pb.ResponseHeader{Revision: 999}, false},
		{"during-close", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				store := newRegistryStore(t)
				injected := &unexpectedOperation{KVClient: store, header: tc.header, waitForClose: tc.waitForClose}
				store.client.KV = clientv3.NewKVFromKVClient(injected, store.client)
				r, s := store.start(t, "player")
				require.NoError(t, r.Register(t.Context(), s))
				synctest.Wait()
				require.True(t, r.gate.Ready())
				if tc.waitForClose {
					require.Equal(t, "drained", r.gate.BeginDrain().State)
				}
				tickRegistration()
				require.Equal(t, 2, injected.checks)
				require.False(t, r.gate.Ready())
				require.ErrorIs(t, r.Deregister(t.Context(), s), ownership.ErrFenced)
				synctest.Wait()
				require.ErrorIs(t, r.gate.Err(), ownership.ErrFenced)
				require.Zero(t, store.removals)
				require.Empty(t, store.revokes)
				require.Equal(t, s.ID, string(store.rows["/pantheon-local/pending/player"].Value))
			})
		})
	}
}
