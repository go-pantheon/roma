package service

import (
	"context"
	"testing"
	"time"

	"github.com/go-pantheon/roma/app/room/internal/guild"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	bindingv1 "github.com/go-pantheon/roma/gen/api/server/binding/v1"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type capturePushStream struct {
	intrav1.TunnelService_TunnelServer
	ctx  context.Context
	sent chan *intrav1.TunnelResponse
}

func (c *capturePushStream) Context() context.Context { return c.ctx }
func (c *capturePushStream) Send(resp *intrav1.TunnelResponse) error {
	c.sent <- resp
	return nil
}

func TestGuildDownlinkHubFencingAndMonotonicIndex(t *testing.T) {
	t.Parallel()

	node := new(fencableNode)
	node.valid.Store(true)
	store := newMemGuildStore(node)
	rt := guild.New(store, node)
	defer func() { require.NoError(t, rt.Stop(t.Context())) }()

	svc := &TunnelService{guildStreams: make(map[int64]map[*guildStream]struct{})}
	pub := svc.guildDownlinkPublisher()

	bind1, err := rt.Bind(t.Context(), 950, 1, 1, true)
	require.NoError(t, err)
	defer bind1.Close()
	createRaw, err := proto.Marshal(&climsg.CSGuildCreate{Name: "DownlinkCo"})
	require.NoError(t, err)
	_, err = bind1.Execute(t.Context(), guild.SeqV2Create, createRaw)
	require.NoError(t, err)

	bind2, err := rt.Bind(t.Context(), 950, 2, 1, false)
	require.NoError(t, err)
	defer bind2.Close()

	s1 := &guildStream{
		TunnelService_TunnelServer: &capturePushStream{ctx: t.Context(), sent: make(chan *intrav1.TunnelResponse, 8)},
		binding:                    bind1,
		identity:                   &bindingv1.Envelope{Uid: 1, Session: "s1"},
		oid:                        950,
		uid:                        1,
		pushCh:                     make(chan *intrav1.TunnelResponse, 8),
		pushDone:                   make(chan struct{}),
	}
	s2 := &guildStream{
		TunnelService_TunnelServer: &capturePushStream{ctx: t.Context(), sent: make(chan *intrav1.TunnelResponse, 8)},
		binding:                    bind2,
		identity:                   &bindingv1.Envelope{Uid: 2, Session: "s2"},
		oid:                        950,
		uid:                        2,
		pushCh:                     make(chan *intrav1.TunnelResponse, 8),
		pushDone:                   make(chan struct{}),
	}
	svc.registerGuildStream(s1)
	svc.registerGuildStream(s2)
	go s1.pumpPush()
	go s2.pumpPush()
	defer func() {
		svc.unregisterGuildStream(s1)
		svc.unregisterGuildStream(s2)
		s1.closePush()
		s2.closePush()
		<-s1.pushDone
		<-s2.pushDone
	}()

	tok := bind1.Token()
	// Stale epoch is silently dropped.
	require.NoError(t, pub.Publish(t.Context(), guild.DownlinkEvent{
		GuildID: 950, Epoch: tok.Epoch - 1, BootID: tok.BootID, Version: 1,
		TargetUIDs: []int64{1, 2}, Seq: guild.SeqV2PostMessage, Payload: []byte{0x08, 0x00},
	}))

	// Valid event reaches only target UID 2 with monotonic Index=1 and matching ownership envelope.
	require.NoError(t, pub.Publish(t.Context(), guild.DownlinkEvent{
		GuildID: 950, Epoch: tok.Epoch, BootID: tok.BootID, Version: 2,
		TargetUIDs: []int64{2}, Seq: guild.SeqV2PostMessage, Payload: []byte{0x08, 0x00},
	}))
	require.NoError(t, pub.Publish(t.Context(), guild.DownlinkEvent{
		GuildID: 950, Epoch: tok.Epoch, BootID: tok.BootID, Version: 3,
		TargetUIDs: []int64{2}, Seq: guild.SeqV2PostMessage, Payload: []byte{0x08, 0x00},
	}))

	c2 := s2.TunnelService_TunnelServer.(*capturePushStream)
	c1 := s1.TunnelService_TunnelServer.(*capturePushStream)

	select {
	case r1 := <-c2.sent:
		require.Equal(t, int32(1), r1.Index)
		require.Equal(t, guildMod, r1.Mod)
		require.Equal(t, guild.SeqV2PostMessage, r1.Seq)
		require.False(t, r1.Envelope.Bind)
		require.Equal(t, tok.Epoch, r1.Envelope.Epoch)
		require.Equal(t, tok.BootID, r1.Envelope.BootId)
	case <-time.After(2 * time.Second):
		t.Fatal("expected first push on member 2")
	}
	select {
	case r2 := <-c2.sent:
		require.Equal(t, int32(2), r2.Index)
	case <-time.After(2 * time.Second):
		t.Fatal("expected second push on member 2")
	}
	require.Empty(t, c1.sent)

	// Verify ownership fence type compiles cleanly.
	_ = ownership.Token{}
}
