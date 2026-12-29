package admission

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type rpcTTL struct {
	*registryStore
	real clientv3.Lease
}

func (l rpcTTL) TimeToLive(ctx context.Context, id clientv3.LeaseID, opts ...clientv3.LeaseOption) (*clientv3.LeaseTimeToLiveResponse, error) {
	return l.real.TimeToLive(ctx, id, opts...)
}

func (p *retirementRPC) LeaseTimeToLive(ctx context.Context, in *pb.LeaseTimeToLiveRequest) (*pb.LeaseTimeToLiveResponse, error) {
	var opts []clientv3.LeaseOption
	if in.Keys {
		opts = append(opts, clientv3.WithAttachedKeys())
	}
	res, err := p.store.TimeToLive(ctx, clientv3.LeaseID(in.ID), opts...)
	if err != nil {
		return nil, err
	}
	if in.Keys && in.ID == 1 && p.stage == "keys" {
		var boot string
		for _, k := range res.Keys {
			if strings.HasPrefix(string(k), "/pantheon/boots/") {
				boot = string(k)
			}
		}
		challenge := strings.Replace(boot, "/boots/", "/challenges/", 1)
		res.Keys = [][]byte{[]byte(boot)}
		switch p.fault {
		case "both":
			res.Keys = [][]byte{[]byte(challenge), []byte(boot)}
		case "duplicate":
			res.Keys = append(res.Keys, []byte(boot))
		case "other challenge":
			res.Keys = append(res.Keys, []byte(challenge+"x"))
		case "missing":
			res.Keys = nil
		case "only challenge":
			res.Keys = [][]byte{[]byte(challenge)}
		}
	}
	return &pb.LeaseTimeToLiveResponse{Header: res.ResponseHeader, ID: in.ID, TTL: res.TTL, Keys: res.Keys}, nil
}

func (p *retirementRPC) Range(ctx context.Context, in *pb.RangeRequest) (*pb.RangeResponse, error) {
	return p.store.Range(ctx, in)
}

func (p *retirementRPC) publish(ctx context.Context, in *pb.TxnRequest) (*pb.TxnResponse, error) {
	stage := "publish"
	if len(in.Success) == 1 {
		if !strings.HasPrefix(string(in.Success[0].GetRequestPut().Key), "/pantheon/boots/") {
			return p.store.Txn(ctx, in)
		}
		stage = "create"
	}
	if err := p.receive(ctx, stage); err != nil {
		return nil, err
	}
	res, err := p.store.Txn(ctx, in)
	if err != nil || stage != p.stage || !res.Succeeded {
		return res, err
	}
	last := res.Responses[len(res.Responses)-1].GetResponsePut()
	switch p.fault {
	case "cluster":
		last.Header = &pb.ResponseHeader{ClusterId: res.Header.ClusterId + 1}
	case "revision":
		last.Header = &pb.ResponseHeader{Revision: res.Header.Revision + 1}
	case "wrong type":
		res.Responses[0] = &pb.ResponseOp{Response: &pb.ResponseOp_ResponseRange{ResponseRange: &pb.RangeResponse{}}}
	case "missing":
		res.Responses = nil
	case "contradiction":
		res.Succeeded = false
	case "lost":
		return nil, status.Error(codes.Unknown, "publication reply lost")
	case "valid":
		last.Header = &pb.ResponseHeader{Revision: res.Header.Revision}
	}
	return res, nil
}

func TestPublicationReceipts(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"create", "publish"} {
		for _, fault := range []string{"cluster", "revision", "wrong type", "missing", "contradiction", "lost", "valid"} {
			t.Run(stage+"/"+fault, func(t *testing.T) {
				t.Parallel()
				p := newRetirementRPC(t, stage, fault)
				c := p.store.client
				c.KV = clientv3.NewKVFromKVClient(pb.NewKVClient(c.ActiveConnection()), c)
				if stage == "create" && fault != "valid" {
					_, stop, err := ownership.StartForSlot(c, "DEV", "roma.room.service", "local", "room")
					if stop != nil {
						defer stop()
					}
					checkRejectedReceipt(t, err, fault)
					p.assertCalls(t, "create")
					return
				}
				r, s := p.store.start(t, "room")
				err := r.Register(t.Context(), s)
				if fault == "valid" {
					require.NoError(t, err)
					require.NoError(t, r.Deregister(t.Context(), s))
					p.assertCalls(t, "create", "publish", "remove", "registration", "boot")
				} else {
					checkRejectedReceipt(t, err, fault)
					require.ErrorIs(t, r.close(""), err)
					p.assertCalls(t, "create", "publish")
				}
				p.store.locked(func() {
					require.Contains(t, p.store.rows, "/pantheon-local/pending/room")
				})
			})
		}
	}
}

func checkRejectedReceipt(t *testing.T, err error, fault string) {
	t.Helper()
	if fault == "lost" {
		require.Equal(t, codes.Unknown, status.Code(err))
		return
	}
	require.ErrorIs(t, err, ownership.ErrFenced)
}

func TestAttachedKeysRPC(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"boot", "both", "valid", "duplicate", "other challenge", "missing", "only challenge", "registration", "foreign boot"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			stage := "keys"
			if fault == "foreign boot" {
				stage = ""
			}
			if fault == "valid" {
				stage = "remove"
			}
			p := newRetirementRPC(t, stage, fault)
			r, s := p.store.start(t, "room")
			require.NoError(t, r.Register(t.Context(), s))
			require.Eventually(t, r.gate.Ready, time.Second, time.Millisecond)
			if fault == "registration" || fault == "foreign boot" {
				id := r.lease
				if fault == "foreign boot" {
					id = r.boot.Lease
				}
				p.store.locked(func() { p.store.rows["foreign"] = &mvccpb.KeyValue{Lease: int64(id)} })
			}
			err := r.Deregister(t.Context(), s)
			if fault == "boot" || fault == "both" || fault == "valid" {
				require.NoError(t, err)
				p.assertCalls(t, "remove", "registration", "boot")
				return
			}
			require.ErrorIs(t, err, ownership.ErrFenced)
			require.ErrorIs(t, r.Deregister(t.Context(), s), err)
			if fault == "registration" {
				p.assertCalls(t, "remove")
			} else {
				p.assertCalls(t, "remove", "registration")
			}
			require.Contains(t, p.store.rows, r.boot.PendingKey)
		})
	}
}

func TestUnpublishedLeaseRPC(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"create", "publish"} {
		for _, keys := range []string{"empty", "foreign"} {
			t.Run(stage+"/"+keys, func(t *testing.T) {
				t.Parallel()
				p := newRetirementRPC(t, "", "")
				store := p.store
				c := store.client
				c.KV = clientv3.NewKVFromKVClient(pb.NewKVClient(c.ActiveConnection()), c)
				occupy := func(lease int64) {
					store.rows["/pantheon-local/pending/room"] = &mvccpb.KeyValue{Version: 1, Value: []byte("prior")}
					if keys == "foreign" {
						store.rows["extra"] = &mvccpb.KeyValue{Lease: lease}
					}
				}
				calls := []string{"create"}
				if stage == "create" {
					occupy(store.next + 1)
					_, _, err := ownership.StartForSlot(c, "DEV", "roma.room.service", "local", "room")
					require.ErrorIs(t, err, ownership.ErrFenced)
				} else {
					r, s := store.start(t, "room")
					store.locked(func() { store.beforePublish = func() { occupy(int64(r.lease)) } })
					err := r.Register(t.Context(), s)
					require.ErrorIs(t, err, ownership.ErrFenced)
					require.ErrorIs(t, r.close(""), err)
					calls = append(calls, "publish")
					if keys == "empty" {
						calls = append(calls, "registration")
					}
				}
				if keys == "empty" {
					calls = append(calls, "boot")
					require.Empty(t, store.leases)
				} else {
					require.Contains(t, store.rows, "extra")
				}
				p.assertCalls(t, calls...)
				require.Equal(t, "prior", string(store.rows["/pantheon-local/pending/room"].Value))
			})
		}
	}
}
