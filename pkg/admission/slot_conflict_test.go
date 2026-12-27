package admission

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

const (
	priorSlotLease = 40
	newSlotLease   = priorSlotLease + 1
	slotRevision   = 7
	activeRoom     = "/pantheon-local/slots/room"
	pendingRoom    = "/pantheon-local/pending/room"
)

// Keep clientv3 encoding and registryStore evaluation intact. Corrupt only
// the selected grant or transaction reply at the RPC boundary.
type slotConflictRPC struct {
	*registryStore
	create        *pb.TxnRequest
	responses     int
	calls         []string
	prior         map[string]*mvccpb.KeyValue
	bootCollision bool
	grantRevision int64
	reply         func(*pb.TxnResponse)
	txnErr        error
	txnDelay      time.Duration
	revokeDelay   time.Duration
}

func newSlotConflictRPC(t *testing.T) *slotConflictRPC {
	t.Helper()
	r := &slotConflictRPC{registryStore: newRegistryStore(t), grantRevision: slotRevision, prior: make(map[string]*mvccpb.KeyValue)}
	r.next, r.writes = priorSlotLease, slotRevision
	r.leases[priorSlotLease] = true
	r.client.KV = clientv3.NewKVFromKVClient(r, r.client)
	r.client.Lease = r
	return r
}

func (r *slotConflictRPC) occupy(key string) {
	r.rows[key] = &mvccpb.KeyValue{Key: []byte(key), Value: []byte("prior"), Version: 1, Lease: priorSlotLease}
	r.prior[key] = proto.CloneOf(r.rows[key])
}

func (r *slotConflictRPC) Txn(ctx context.Context, req *pb.TxnRequest, _ ...grpc.CallOption) (*pb.TxnResponse, error) {
	r.calls = append(r.calls, "txn")
	if r.create != nil {
		return r.registryStore.Txn(ctx, req)
	}
	r.create = req
	if r.bootCollision {
		r.occupy(string(req.Success[0].GetRequestPut().Key))
	}
	if errors.Is(r.txnErr, rpctypes.ErrGRPCPermissionDenied) {
		return nil, r.txnErr
	}
	res, err := r.registryStore.Txn(ctx, req)
	time.Sleep(r.txnDelay) // A completed transaction can arrive after the caller's deadline.
	if r.txnErr != nil {
		return nil, r.txnErr
	}
	r.responses = len(res.GetResponses())
	if err == nil && r.reply != nil && r.responses == 3 {
		r.reply(res)
	}
	return res, err
}

func (r *slotConflictRPC) Grant(ctx context.Context, ttl int64) (*clientv3.LeaseGrantResponse, error) {
	g, err := r.registryStore.Grant(ctx, ttl)
	if err == nil {
		g.Revision, g.TTL = r.grantRevision, r.ttl
	}
	return g, err
}

func (r *slotConflictRPC) Range(ctx context.Context, req *pb.RangeRequest, opts ...grpc.CallOption) (*pb.RangeResponse, error) {
	r.calls = append(r.calls, "range")
	return r.registryStore.Range(ctx, req, opts...)
}

func (r *slotConflictRPC) TimeToLive(ctx context.Context, id clientv3.LeaseID, opts ...clientv3.LeaseOption) (*clientv3.LeaseTimeToLiveResponse, error) {
	r.calls = append(r.calls, "ttl")
	if id != newSlotLease || len(opts) != 1 {
		return nil, ownership.ErrFenced
	}
	return r.registryStore.TimeToLive(ctx, id, opts...)
}

func (r *slotConflictRPC) LeaseRevoke(ctx context.Context, req *pb.LeaseRevokeRequest, opts ...grpc.CallOption) (*pb.LeaseRevokeResponse, error) {
	r.calls = append(r.calls, "revoke")
	time.Sleep(r.revokeDelay)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return r.registryStore.LeaseRevoke(ctx, req, opts...)
}

func checkSlotCreate(t *testing.T, tx *pb.TxnRequest, role string, slotted bool) {
	t.Helper()
	require.NotNil(t, tx)
	require.Len(t, tx.Success, 1)
	put := tx.Success[0].GetRequestPut()
	require.NotNil(t, put)
	require.NotEmpty(t, put.Value)
	boot := "/pantheon/boots/DEV/roma." + role + ".service/local/" + string(put.Value)
	require.True(t, proto.Equal(put, &pb.PutRequest{Key: []byte(boot), Value: put.Value, Lease: newSlotLease}))
	keys := []string{boot}
	if slotted {
		keys = append(keys, "/pantheon-local/slots/"+role, "/pantheon-local/pending/"+role)
		require.Len(t, tx.Failure, 3)
	} else {
		require.Empty(t, tx.Failure)
	}
	require.Len(t, tx.Compare, len(keys))
	for i, key := range keys {
		cmp := &pb.Compare{Key: []byte(key), Target: pb.Compare_VERSION, Result: pb.Compare_EQUAL, TargetUnion: &pb.Compare_Version{Version: 0}}
		require.True(t, proto.Equal(tx.Compare[i], cmp), "comparison %d", i)
		if slotted {
			// Count-only replies do not echo keys. Verify ordering on the wire request.
			want := &pb.RangeRequest{Key: []byte(key), CountOnly: true}
			require.True(t, proto.Equal(tx.Failure[i].GetRequestRange(), want), "failure operation %d", i)
		}
	}
}

func TestSlotConflictRequest(t *testing.T) {
	t.Parallel()
	for _, role := range []string{"room", "player", "standalone"} {
		t.Run(role, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				r := newSlotConflictRPC(t)
				name := "roma." + role + ".service"
				var node ownership.Node
				var stop func()
				var err error
				if role == "standalone" {
					node, stop, err = ownership.Start(r.client, "DEV", name, "local")
				} else {
					node, stop, err = ownership.StartForSlot(r.client, "DEV", name, "local", role)
				}
				require.NoError(t, err)
				defer stop()
				synctest.Wait()
				checkSlotCreate(t, r.create, role, role != "standalone")
				require.Equal(t, node.BootID(), string(r.create.Success[0].GetRequestPut().Value))
			})
		})
	}
}

func (r *slotConflictRPC) rejected(t *testing.T, occupied bool, cause error, cleanup ...string) {
	t.Helper()
	node, stop, err := ownership.StartForSlot(r.client, "DEV", "roma.room.service", "local", "room")
	if stop != nil {
		defer stop()
	}
	require.Nil(t, node)
	require.Nil(t, stop)
	require.Error(t, err)
	if cause != nil {
		require.ErrorIs(t, err, cause)
	}
	if r.txnErr == nil {
		require.Equal(t, 3, r.responses, "missing store responses before fault injection")
		require.ErrorIs(t, err, ownership.ErrFenced)
	}
	if occupied {
		require.ErrorIs(t, err, ownership.ErrSlotOccupied)
		require.EqualError(t, err, ownership.ErrSlotOccupied.Error())
	} else {
		require.NotErrorIs(t, err, ownership.ErrSlotOccupied)
	}
	checkSlotCreate(t, r.create, "room", true)
	require.Equal(t, append([]string{"txn"}, cleanup...), r.calls)
	require.EqualValues(t, slotRevision, r.writes)
	require.EqualValues(t, newSlotLease, r.next)
	require.True(t, r.leases[priorSlotLease])
	require.Len(t, r.rows, len(r.prior))
	for key, old := range r.prior {
		require.True(t, proto.Equal(r.rows[key], old))
	}
	if slices.Contains(cleanup, "revoke") {
		require.Equal(t, map[int64]int{newSlotLease: 1}, r.revokes)
		require.Equal(t, r.revokeErr != nil, r.leases[newSlotLease])
	} else {
		require.Empty(t, r.revokes)
		require.True(t, r.leases[newSlotLease])
	}
}

func TestSlotConflictAttribution(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                            string
		boot, active, pending, occupied bool
	}{
		{"active", false, true, false, true},
		{"pending", false, false, true, true},
		{"both", false, true, true, true},
		{"boot", true, false, false, false},
		{"boot_active", true, true, false, false},
		{"boot_pending", true, false, true, false},
		{"all", true, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newSlotConflictRPC(t)
			r.bootCollision = tc.boot
			if tc.active {
				r.occupy(activeRoom)
			}
			if tc.pending {
				r.occupy(pendingRoom)
			}
			r.rejected(t, tc.occupied, nil, "ttl", "revoke")
		})
	}
}

func TestSlotConflictHeaders(t *testing.T) {
	t.Parallel()
	r := newSlotConflictRPC(t)
	r.occupy(pendingRoom)
	r.grantRevision = 0
	r.reply = func(tx *pb.TxnResponse) {
		tx.Responses[0].GetResponseRange().Header = nil
		tx.Responses[1].GetResponseRange().Header = &pb.ResponseHeader{ClusterId: tx.Header.ClusterId}
		tx.Responses[2].GetResponseRange().Header = &pb.ResponseHeader{Revision: tx.Header.Revision}
	}
	r.rejected(t, true, nil, "ttl", "revoke")
}

func TestSlotConflictInvalidReceipt(t *testing.T) {
	t.Parallel()
	for name, corrupt := range map[string]func(*pb.TxnResponse){
		"empty":  func(tx *pb.TxnResponse) { tx.Responses = nil },
		"short":  func(tx *pb.TxnResponse) { tx.Responses = tx.Responses[:2] },
		"extra":  func(tx *pb.TxnResponse) { tx.Responses = append(tx.Responses, tx.Responses[0]) },
		"nil_op": func(tx *pb.TxnResponse) { tx.Responses[0] = nil },
		"wrong_type": func(tx *pb.TxnResponse) {
			tx.Responses[2] = &pb.ResponseOp{Response: &pb.ResponseOp_ResponsePut{ResponsePut: &pb.PutResponse{}}}
		},
		"success":       func(tx *pb.TxnResponse) { tx.Succeeded = true },
		"no_header":     func(tx *pb.TxnResponse) { tx.Header = nil },
		"cluster":       func(tx *pb.TxnResponse) { tx.Header.ClusterId++ },
		"revision_zero": func(tx *pb.TxnResponse) { tx.Header.Revision = 0 },
		"before_grant":  func(tx *pb.TxnResponse) { tx.Header.Revision = slotRevision - 1 },
		"child_cluster": func(tx *pb.TxnResponse) {
			tx.Responses[0].GetResponseRange().Header = &pb.ResponseHeader{ClusterId: tx.Header.ClusterId + 1}
		},
		"child_revision": func(tx *pb.TxnResponse) {
			tx.Responses[2].GetResponseRange().Header = &pb.ResponseHeader{Revision: tx.Header.Revision + 1}
		},
		"more": func(tx *pb.TxnResponse) { tx.Responses[1].GetResponseRange().More = true },
		"content": func(tx *pb.TxnResponse) {
			tx.Responses[1].GetResponseRange().Kvs = []*mvccpb.KeyValue{{Value: []byte("prior")}}
		},
		"negative": func(tx *pb.TxnResponse) { tx.Responses[0].GetResponseRange().Count = -1 },
		"multiple": func(tx *pb.TxnResponse) { tx.Responses[2].GetResponseRange().Count = 2 },
		"all_zero": func(tx *pb.TxnResponse) { tx.Responses[1].GetResponseRange().Count = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newSlotConflictRPC(t)
			r.occupy(activeRoom)
			if name == "revision_zero" {
				r.grantRevision = 0
			}
			r.reply = func(tx *pb.TxnResponse) {
				// An outer revision fault must stand alone, even if the store supplies child headers.
				for _, op := range tx.Responses {
					op.GetResponseRange().Header = nil
				}
				corrupt(tx)
			}
			r.rejected(t, false, nil)
		})
	}
}

func TestSlotConflictInvalidLease(t *testing.T) {
	t.Parallel()
	r := newSlotConflictRPC(t)
	r.occupy(activeRoom)
	r.grantRevision = -1
	r.rejected(t, false, nil)

	synctest.Test(t, func(t *testing.T) {
		slow := newSlotConflictRPC(t)
		slow.occupy(pendingRoom)
		slow.ttl = 4
		// Cross local expiry (TTL minus 3s) before the RPC deadline.
		slow.reply = func(*pb.TxnResponse) { time.Sleep(time.Second) }
		slow.rejected(t, false, nil)
	})
}

func TestSlotConflictRPCFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		send, want error
	}{
		{"denied", rpctypes.ErrGRPCPermissionDenied, rpctypes.ErrPermissionDenied},
		{"lost", rpctypes.ErrGRPCNoLeader, rpctypes.ErrNoLeader},
		{"timeout", context.DeadlineExceeded, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newSlotConflictRPC(t)
			r.occupy(activeRoom)
			r.txnErr = tc.send
			r.rejected(t, false, tc.want)
		})
	}
}

func TestSlotConflictDeadline(t *testing.T) {
	t.Parallel()
	const timely = 3500 * time.Millisecond
	cleanup := []string{"ttl", "revoke"}
	for _, tc := range []struct {
		name                  string
		txnDelay, revokeDelay time.Duration
		txnErr, revokeErr     error
		occupied              bool
		cause                 error
		calls                 []string
	}{
		{name: "late_reply", txnDelay: 5 * time.Second, cause: context.DeadlineExceeded},
		{name: "timely", txnDelay: timely, occupied: true, calls: cleanup},
		{name: "late_cleanup", txnDelay: timely, revokeDelay: time.Second, cause: context.DeadlineExceeded, calls: cleanup},
		{name: "late_revoke_denied", txnDelay: timely, revokeDelay: time.Second,
			revokeErr: rpctypes.ErrGRPCPermissionDenied, cause: rpctypes.ErrPermissionDenied, calls: cleanup},
		{name: "late_rpc_error", txnDelay: 5 * time.Second, txnErr: rpctypes.ErrGRPCNoLeader, cause: rpctypes.ErrNoLeader},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				r := newSlotConflictRPC(t)
				r.occupy(activeRoom)
				r.txnDelay, r.revokeDelay = tc.txnDelay, tc.revokeDelay
				r.txnErr, r.revokeErr = tc.txnErr, tc.revokeErr
				start := time.Now()
				r.rejected(t, tc.occupied, tc.cause, tc.calls...)
				require.Equal(t, tc.txnDelay+tc.revokeDelay, time.Since(start))
			})
		})
	}
}

func TestSlotConflictRevoke(t *testing.T) {
	t.Parallel()
	r := newSlotConflictRPC(t)
	r.occupy(activeRoom)
	r.revokeErr = rpctypes.ErrGRPCPermissionDenied
	r.rejected(t, false, rpctypes.ErrPermissionDenied, "ttl", "revoke")

	attached := newSlotConflictRPC(t)
	attached.occupy(pendingRoom)
	attached.rows["extra"] = &mvccpb.KeyValue{Lease: newSlotLease}
	attached.prior["extra"] = proto.CloneOf(attached.rows["extra"])
	attached.rejected(t, false, nil, "ttl")
}
