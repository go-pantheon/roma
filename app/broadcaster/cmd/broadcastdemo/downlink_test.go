package main

import (
	"bytes"
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	gatev1 "github.com/go-pantheon/roma/gen/api/server/gate/service/push/v1"
	"github.com/go-pantheon/roma/pkg/downlink"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

type demoFakeJanus struct {
	gatev1.UnimplementedPushServiceServer
	t        *testing.T
	wantText string
	queued   string
	calls    atomic.Int32
}

func (f *demoFakeJanus) Push(ctx context.Context, req *gatev1.PushRequest) (*gatev1.PushResponse, error) {
	f.calls.Add(1)
	md, ok := metadata.FromIncomingContext(ctx)
	assert.True(f.t, ok)
	assert.Equal(f.t, []string{"blue"}, md.Get(downlink.HeaderColor))
	assert.Equal(f.t, []string{"1"}, md.Get(downlink.HeaderSID))

	body := req.GetBody()
	assert.Equal(f.t, downlink.AnnouncementMod, body.GetMod())
	assert.Equal(f.t, downlink.AnnouncementSeq, body.GetSeq())
	assert.Zero(f.t, body.GetObj())
	assert.Zero(f.t, body.GetDataVersion())
	assert.Equal(f.t, []byte(f.wantText), body.GetData())

	assert.NoError(f.t, grpc.SetTrailer(ctx, metadata.Pairs(
		downlink.TrailerQueued, f.queued,
		downlink.TrailerFailed, "0",
	)))
	return &gatev1.PushResponse{Pushed: f.queued != "0"}, nil
}

func startDemoFakeJanus(t *testing.T, wantText, queued string) (string, *atomic.Int32) {
	t.Helper()
	var lc net.ListenConfig
	lis, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)

	fake := &demoFakeJanus{t: t, wantText: wantText, queued: queued}
	srv := grpc.NewServer()
	gatev1.RegisterPushServiceServer(srv, fake)

	done := make(chan error, 1)
	go func() { done <- srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		require.NoError(t, <-done)
	})
	return lis.Addr().String(), &fake.calls
}

func TestBroadcastDemoDownlink(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	g1, c1 := startDemoFakeJanus(t, "公告一", "1")
	g2, c2 := startDemoFakeJanus(t, "公告一", "1")

	var out bytes.Buffer
	require.NoError(t, run(ctx, []string{"--downlink", g1 + "," + g2}, &out))
	require.Equal(t, "DOWNLINK_SENT\n", out.String())
	require.EqualValues(t, 1, c1.Load())
	require.EqualValues(t, 1, c2.Load())
}

func TestBroadcastDemoDownlinkPartial(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	g1, c1 := startDemoFakeJanus(t, "公告二", "1")
	var lc net.ListenConfig
	closedLis, err := lc.Listen(ctx, "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	closedAddr := closedLis.Addr().String()
	require.NoError(t, closedLis.Close())

	var out bytes.Buffer
	require.NoError(t, run(ctx, []string{"--downlink-partial", g1 + "," + closedAddr}, &out))
	require.Equal(t, "DOWNLINK_PARTIAL\n", out.String())
	require.EqualValues(t, 1, c1.Load())
}

func TestBroadcastDemoDownlinkCounterexamples(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	for _, args := range [][]string{
		{"--downlink"},
		{"--downlink", "127.0.0.1:1", "extra"},
		{"--downlink", "192.0.2.1:9100"},
		{"--downlink", "10.0.0.1:9001,10.0.0.2:9002"},
		{"--downlink", "127.0.0.1:9001"},
		{"--downlink", "127.0.0.1:9001,127.0.0.1:9001"},
		{"--downlink-partial"},
		{"--downlink-partial", "127.0.0.1:1", "extra"},
		{"--downlink-partial", "192.0.2.1:9100"},
	} {
		var out bytes.Buffer
		require.Error(t, run(ctx, args, &out))
		require.Empty(t, out.String())
	}

	g1, _ := startDemoFakeJanus(t, "公告一", "1")
	g2, _ := startDemoFakeJanus(t, "公告一", "0")
	var out bytes.Buffer
	require.Error(t, run(ctx, []string{"--downlink", g1 + "," + g2}, &out))
	require.Empty(t, out.String())
}
