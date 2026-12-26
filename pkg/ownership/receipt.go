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
