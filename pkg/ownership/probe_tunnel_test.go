package ownership

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	playerpb "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	roompb "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

type incomingProbe struct {
	grpc.ServerStream
	ctx    context.Context
	frames []proto.Message
}

func (s *incomingProbe) Context() context.Context { return s.ctx }

func (s *incomingProbe) RecvMsg(dst any) error {
	if len(s.frames) == 0 {
		return io.EOF
	}
	proto.Merge(dst.(proto.Message), s.frames[0])
	s.frames = s.frames[1:]
	return nil
}

func TestTunnelProbeRejectsMixedFrames(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		identity string
		extra    []string
		frames   []proto.Message
	}{
		{"uid", "dev/roma.player.service/red/g1/42", []string{xcontext.CtxUID, "0"}, nil},
		{"oid", "dev/roma.player.service/red/g1/42", []string{xcontext.CtxOID, "17"}, nil},
		{"sid", "dev/roma.player.service/red/g1/42", []string{xcontext.CtxSID, "17"}, nil},
		{"duplicate", "dev/roma.player.service/red/g1/42", []string{probeHeader, "second"}, nil},
		{"other color", "dev/roma.player.service/blue/g1/42", nil, nil},
		{"other profile", "prod/roma.player.service/red/g1/42", nil, nil},
		{"other service", "dev/roma.room.service/red/g1/42", nil, nil},
		{"no lease", "dev/roma.player.service/red/g1/0", nil, nil},
		{"bind", "dev/roma.player.service/red/g1/42", nil, []proto.Message{&playerpb.TunnelRequest{Data: []byte("probe"), Envelope: Binding(17, "session", Token{})}}},
		{"extra frame", "dev/roma.player.service/red/g1/42", nil, []proto.Message{&playerpb.TunnelRequest{Data: []byte("probe")}, &playerpb.TunnelRequest{Obj: 17}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			n := testBoot(t)
			n.prefix = "/pantheon/boots/dev/roma.player.service/red/"
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			md := metadata.Pairs(probeHeader, tc.identity, xcontext.CtxStatus, "1", xcontext.CtxColor, "red")
			ctx = metadata.NewIncomingContext(ctx, metadata.Join(md, metadata.Pairs(tc.extra...)))
			frames := tc.frames
			if frames == nil {
				frames = []proto.Message{&playerpb.TunnelRequest{Data: []byte("probe")}}
			}
			ss := &incomingProbe{ctx: context.WithValue(ctx, probeKey{}, n), frames: frames}
			stream := &grpc.GenericServerStream[playerpb.TunnelRequest, playerpb.TunnelResponse]{ServerStream: ss}
			if handled, err := TunnelProbe(stream); !handled || err == nil || !n.Valid() || len(n.probes) > 0 {
				t.Fatal("invalid probe fell through, succeeded or affected ownership")
			}
		})
	}
}

func TestTunnelProbeRoomAndNormalTraffic(t *testing.T) {
	t.Parallel()
	n := testBoot(t)
	n.prefix = "/pantheon/boots/dev/roma.room.service/red/"
	in := &roompb.TunnelRequest{Data: []byte("probe"), FragId: 1}
	ss := &incomingProbe{ctx: t.Context(), frames: []proto.Message{in}}
	stream := &grpc.GenericServerStream[roompb.TunnelRequest, roompb.TunnelResponse]{ServerStream: ss}
	if handled, err := TunnelProbe(stream); handled || err != nil || len(ss.frames) != 1 {
		t.Fatal("ordinary stream consumed")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	ctx = metadata.NewIncomingContext(ctx, metadata.Pairs(probeHeader, "dev/roma.room.service/red/g1/42", xcontext.CtxStatus, "1", xcontext.CtxColor, "red"))
	ss.ctx = context.WithValue(ctx, probeKey{}, n)
	if handled, err := TunnelProbe(stream); !handled || err == nil || len(ss.frames) != 0 {
		t.Fatal("fragment accepted as probe")
	}
	n.Retire()
	ss.frames = []proto.Message{&roompb.TunnelRequest{Data: []byte("probe")}}
	if handled, err := TunnelProbe(stream); !handled || err == nil || len(ss.frames) != 1 {
		t.Fatal("retired node handled challenge")
	}
}

func BenchmarkOrdinaryTunnelProbeBranch(b *testing.B) {
	ctx := metadata.NewIncomingContext(b.Context(), metadata.Pairs(xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxColor, "red", xcontext.CtxStatus, "1"))
	ss := &incomingProbe{ctx: ctx}
	b.ReportAllocs()
	for b.Loop() {
		if handled, err := TunnelProbe(ss); handled || err != nil {
			b.Fatal("ordinary stream intercepted")
		}
	}
}
