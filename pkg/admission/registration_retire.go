package admission

import (
	"context"
	"errors"
	"time"

	"github.com/go-pantheon/roma/pkg/ownership"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
)

func (r *registrar) retire() error {
	if err := r.remove(); err != nil {
		if errors.Is(err, rpctypes.ErrLeaseNotFound) {
			return errors.Join(ownership.ErrFenced, err)
		}
		return err
	}
	if !r.boot.BoundTo(r.client) || r.gate.Status().State != "drained" {
		return ownership.ErrFenced
	}
	if err := r.boot.RevokeRegistration(r.lease); err != nil {
		return err
	}
	return r.gate.releaseBoot()
}

func (r *registrar) remove() error {
	ctx, cancel := context.WithTimeout(context.Background(), probeLimit)
	defer cancel()
	if !r.boot.BoundTo(r.client) || r.boot.Cluster == 0 {
		return ownership.ErrFenced
	}
	for _, id := range []clientv3.LeaseID{r.lease, r.boot.Lease} {
		if err := r.checkLease(ctx, id); err != nil {
			return err
		}
	}
	if r.gate.Status().State != "drained" || !r.boot.BoundTo(r.client) || !time.Now().Before(r.deadline) {
		return ownership.ErrFenced
	}
	// Reuse the exact publication proof. Pending is compared but belongs to the controller.
	req := &pb.TxnRequest{}
	for i := range r.proof {
		req.Compare = append(req.Compare, r.proof[i].GetCompare())
	}
	for _, key := range []string{r.key, r.boot.SlotKey} {
		req.Success = append(req.Success, &pb.RequestOp{Request: &pb.RequestOp_RequestDeleteRange{RequestDeleteRange: &pb.DeleteRangeRequest{Key: []byte(key)}}})
	}
	res, err := r.kv.Txn(ctx, req, grpc.OnFinish(func(err error) {
		if err != nil {
			cancel()
		}
	}))
	if !r.boot.BoundTo(r.client) {
		return ownership.ErrFenced
	}
	if err != nil {
		return rpctypes.Error(err)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if res == nil || !res.Succeeded || res.Header.GetClusterId() != r.boot.Cluster ||
		res.Header.GetRevision() <= r.revision || len(res.Responses) != 2 {
		return ownership.ErrFenced
	}
	for _, op := range res.Responses {
		deleted := op.GetResponseDeleteRange()
		if deleted.GetDeleted() != 1 || !ownership.MatchesTxn(res.Header, deleted.Header) {
			return ownership.ErrFenced
		}
	}
	return nil
}
