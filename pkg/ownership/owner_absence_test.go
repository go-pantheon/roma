package ownership

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

const absencePrefix = "/pantheon/boots/DEV/roma.room.service/local/"

type ownerAbsenceKV struct {
	pb.KVClient
	t      *testing.T
	old    *pb.RangeResponse
	delay  time.Duration
	rpcErr error
	calls  []string
}

func (kv *ownerAbsenceKV) Range(ctx context.Context, req *pb.RangeRequest, _ ...grpc.CallOption) (*pb.RangeResponse, error) {
	require.True(kv.t, proto.Equal(req, &pb.RangeRequest{Key: req.Key}), "expected exact linearizable Get")
	if string(req.Key) == absencePrefix+"old" {
		kv.calls = append(kv.calls, "old")
		if kv.delay > 0 {
			time.Sleep(kv.delay)
			require.ErrorIs(kv.t, ctx.Err(), context.DeadlineExceeded)
		}
		return kv.old, kv.rpcErr
	}
	require.Equal(kv.t, absencePrefix+"local", string(req.Key))
	kv.calls = append(kv.calls, "self")
	return &pb.RangeResponse{
		Header: &pb.ResponseHeader{ClusterId: 23, Revision: 10}, Count: 1,
		Kvs: []*mvccpb.KeyValue{{Key: req.Key, Value: []byte("local"), Lease: 5, Version: 1, CreateRevision: 8, ModRevision: 8}},
	}, nil
}

func TestOwnerAbsence(t *testing.T) {
	t.Parallel()
	const late = 2500 * time.Millisecond
	for _, tc := range []struct {
		name                             string
		revision, count                  int64
		more, drift, present, standalone bool
		delay                            time.Duration
		rpcErr, want                     error
	}{
		{name: "at_creation", revision: 8},
		{name: "newer", revision: 9},
		{name: "present", revision: 9, count: 1, present: true, want: &OwnedError{BootID: "old"}},
		{name: "count", revision: 9, count: 1, want: ErrFenced},
		{name: "negative_count", revision: 9, count: -1, want: ErrFenced},
		{name: "more", revision: 9, more: true, want: ErrFenced},
		{name: "zero_revision", want: ErrFenced},
		{name: "stale", revision: 7, want: ErrFenced},
		{name: "target_changed", revision: 9, drift: true, want: ErrFenced},
		{name: "late", revision: 9, delay: late, want: context.DeadlineExceeded},
		{name: "late_rpc_error", revision: 9, delay: late, rpcErr: rpctypes.ErrGRPCNoLeader, want: rpctypes.ErrNoLeader},
		{name: "standalone", standalone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				n := testBoot(t)
				n.prefix, n.slot, n.cluster, n.lease, n.revision = absencePrefix, "room", 23, 5, 8
				if tc.standalone {
					n.slot = ""
				}
				if tc.drift {
					n.endpoints = []string{"original"}
				}
				reply := &pb.RangeResponse{Header: &pb.ResponseHeader{ClusterId: 23, Revision: tc.revision}, Count: tc.count, More: tc.more}
				if tc.present {
					reply.Kvs = []*mvccpb.KeyValue{{Key: []byte(absencePrefix + "old"), Value: []byte("old"), Lease: 4}}
				}
				kv := &ownerAbsenceKV{t: t, old: reply, delay: tc.delay, rpcErr: tc.rpcErr}
				n.client = clientv3.NewCtxClient(t.Context())
				n.client.KV = clientv3.NewKVFromKVClient(kv, n.client)

				old := Token{Epoch: 3, BootID: "old", ActivationID: "prior"}
				s := fixture(script{
					load: func(id int64) (bson.Raw, error) {
						return document(t, id, record{token: old, change: "prior"}), nil
					},
					apply: func(o *operation) (bson.Raw, error) {
						kv.calls = append(kv.calls, "write")
						require.Equal(t, old, o.before)
						return document(t, o.id, record{token: o.after, change: o.receipt}), nil
					},
				})
				s.node = n
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				got, _, err := s.Acquire(ctx, 17, nil)
				require.NoError(t, ctx.Err())
				require.True(t, n.Valid())
				if tc.want != nil {
					require.Equal(t, []string{"old"}, kv.calls)
					require.Zero(t, got)
					if tc.present {
						require.Equal(t, tc.want, err)
					} else {
						require.ErrorIs(t, err, tc.want)
					}
					return
				}
				require.NoError(t, err)
				require.Equal(t, []string{"old", "self", "write", "self"}, kv.calls)
				require.Equal(t, old.Epoch+1, got.Epoch)
				require.Equal(t, n.BootID(), got.BootID)
				require.NotEmpty(t, got.ActivationID)
				require.True(t, s.Valid(got))
			})
		})
	}
}
