package room

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	gate "github.com/go-pantheon/janus/gen/api/server/gate/intra/v1"
	intra "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/protobuf/proto"
)

const firstVisitor = 1000

type visitorCounts []atomic.Int64

type countedStream struct {
	grpc.ClientStream
	counts visitorCounts
}

func (counts visitorCounts) intercept(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, open grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	s, err := open(ctx, desc, cc, method, opts...)
	if err != nil {
		return nil, err
	}
	return &countedStream{ClientStream: s, counts: counts}, nil
}

// Count replies from Roma independently of the generator. Retain no per-command IDs.
func (s *countedStream) RecvMsg(m any) error {
	if err := s.ClientStream.RecvMsg(m); err != nil {
		return err
	}
	r, ok := m.(*intra.TunnelResponse)
	if !ok || r.GetEnvelope().GetBind() {
		return nil
	}
	e := r.GetEnvelope()
	if r.GetObj() != 72 || e.GetBootId() != "A" || e.GetEpoch() != 1 || e.GetActivationId() == "" {
		return errors.New("unexpected room binding")
	}
	if r.Seq == int32(seq.RoomSeq_CreateRoom) && e.Uid == 17 {
		return nil
	}
	i := e.Uid - firstVisitor
	if r.Seq != int32(seq.RoomSeq_RoomDetail) || int64(r.ConnId) != e.Uid || i < 0 || i >= int64(len(s.counts)) {
		return errors.New("unexpected visitor reply")
	}
	s.counts[i].Add(1)
	return nil
}

func capacityClient(t *testing.T, ep endpoint, counts visitorCounts) intra.TunnelServiceClient {
	t.Helper()
	d := roomDiscovery{instances: []*registry.ServiceInstance{ep.instance(t, 0)}}
	conn := dialGatewayConn(t, d, grpc.WithChainStreamInterceptor(counts.intercept))
	cc := conn.ClientConnInterface.(*grpc.ClientConn)
	cc.Connect()
	require.Eventually(t, func() bool { return cc.GetState() == connectivity.Ready }, 5*time.Second, 10*time.Millisecond)
	return NewClient(conn)
}

func TestCapacityJanus(t *testing.T) {
	t.Parallel()
	require.Equal(t, "memory", os.Getenv("PAIR_MODE"))
	n, err := strconv.Atoi(os.Getenv("CAPACITY_CLIENTS"))
	require.NoError(t, err)
	require.GreaterOrEqual(t, n, 2)
	require.LessOrEqual(t, n, 128)
	var ep endpoint
	raw, err := os.ReadFile("ready")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &ep))
	cipher := credentials(t)
	counts := make(visitorCounts, n)
	tcp := startGate(t, false, cipher, capacityClient(t, ep, counts))
	ws := startGate(t, true, cipher, capacityClient(t, ep, counts))
	created := new(msg.SCCreateRoom)
	require.True(t, t.Run("create", func(t *testing.T) {
		p := tcp.login(t, 17, 17)
		p.call(72, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: 4}, created)
	}))
	when := created.GetRoom().GetBasic().GetCreatedAt()
	require.Positive(t, when)
	tokens := make([]string, n)
	for i := range tokens {
		data, err := proto.Marshal(&gate.AuthToken{
			AccountId: firstVisitor + int64(i), Color: "blue", ServerId: 1, Status: 1,
			Rand: rand.Text(), Timeout: time.Now().Add(time.Minute).Unix(),
		})
		require.NoError(t, err)
		token, err := cipher.Encrypt(data)
		require.NoError(t, err)
		tokens[i] = base64.URLEncoding.EncodeToString(token)
	}
	cfg, err := json.Marshal(map[string]any{"tcp": tcp.addr, "ws": ws.addr, "created": when, "tokens": tokens})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile("clients.tmp", cfg, 0600))
	require.NoError(t, os.Rename("clients.tmp", "clients.json"))
	sampleUntilStop(t, "janus")
	var total int64
	for i := range counts {
		hits := counts[i].Load()
		require.Positive(t, hits, "missing visitor %d", i)
		total += hits
	}
	report, err := json.Marshal(map[string]int64{"details": total, "visitors": int64(n)})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile("counts.json", report, 0600))
}
