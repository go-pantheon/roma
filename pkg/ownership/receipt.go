package ownership

import (
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// MatchesTxn permits omitted fields on child responses, never conflicting ones.
// The caller verifies the outer header against the original grant.
func MatchesTxn(outer, child *pb.ResponseHeader) bool {
	return (child.GetClusterId() == 0 || child.GetClusterId() == outer.GetClusterId()) &&
		(child.GetRevision() == 0 || child.GetRevision() == outer.GetRevision())
}

func ValidPuts(tx *clientv3.TxnResponse, count int) bool {
	if tx == nil || !tx.Succeeded || len(tx.Responses) != count {
		return false
	}
	for _, op := range tx.Responses {
		put := op.GetResponsePut()
		if put == nil || !MatchesTxn(tx.Header, put.Header) {
			return false
		}
	}
	return true
}

func slotConflictReceipt(tx *clientv3.TxnResponse, grantRevision int64) (occupied, ok bool) {
	if tx == nil || tx.Succeeded || grantRevision < 0 {
		return false, false
	}
	rev := tx.Header.GetRevision()
	if rev <= 0 || rev < grantRevision || len(tx.Responses) != 3 {
		return false, false
	}
	var counts [3]int64
	for i, op := range tx.Responses {
		r := op.GetResponseRange()
		if r == nil || !MatchesTxn(tx.Header, r.Header) || len(r.Kvs) != 0 || r.More || (r.Count != 0 && r.Count != 1) {
			return false, false
		}
		counts[i] = r.Count
	}
	if counts[0] == 0 && counts[1] == 0 && counts[2] == 0 {
		return false, false
	}
	return counts[0] == 0 && (counts[1] == 1 || counts[2] == 1), true
}
