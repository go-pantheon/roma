package service

import (
	"io"
	"log/slog"
	"testing"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/room/internal/app/room/gate/biz"
	"github.com/go-pantheon/roma/app/room/internal/guild"
	intra "github.com/go-pantheon/roma/gen/api/server/room/intra/v1"
	services "github.com/go-pantheon/roma/gen/app/room/service"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestRoomAndGuildSIDBoundary(t *testing.T) {
	t.Parallel()

	newSvc := func(t *testing.T, serverSID startup.ServerID, withGuild bool) (*TunnelService, *memGuildStore) {
		t.Helper()
		uc, drainRooms := biz.NewRoomUseCase(frameRepo{}, frameNode{})
		t.Cleanup(drainRooms)
		var (
			store *memGuildStore
			gr    *guild.Runtime
		)
		if withGuild {
			store = newMemGuildStore(frameNode{})
			gr = guild.New(store, frameNode{})
			t.Cleanup(func() { _ = gr.DrainResult() })
		}
		return NewGuildTunnelServiceWithSID(
			slog.New(slog.NewTextHandler(io.Discard, nil)),
			services.NewRoomServices(detailServer{}),
			uc,
			gr,
			serverSID,
		).(*TunnelService), store
	}

	t.Run("probe_without_sid_still_reaches_probe_handler", func(t *testing.T) {
		t.Parallel()
		svc, _ := newSvc(t, startup.ServerID(7), true)
		pctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs(
			xcontext.CtxColor, "green",
			xcontext.CtxStatus, "1",
			"pantheon-probe", "invalid-probe",
		))
		err := svc.Tunnel(&probeStream{ctx: pctx})
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
	})

	for name, sidVals := range map[string][]string{
		"missing":         nil,
		"empty":           {""},
		"zero":            {"0"},
		"negative":        {"-7"},
		"plus_sign":       {"+7"},
		"leading_zero":    {"07"},
		"whitespace":      {" 7"},
		"duplicate_same":  {"7", "7"},
		"duplicate_other": {"7", "1"},
	} {
		t.Run("malformed_sid_"+name, func(t *testing.T) {
			t.Parallel()
			svc, store := newSvc(t, startup.ServerID(7), true)
			md := metadata.Pairs(
				xcontext.CtxUID, "17",
				xcontext.CtxOID, "72",
				xcontext.CtxStatus, "1",
				xcontext.CtxColor, "green",
			)
			if sidVals != nil {
				md[xcontext.CtxSID] = sidVals
			}
			stream := &guildMockStream{md: md, parts: []*intra.TunnelRequest{hello(72)}}
			err := svc.Tunnel(stream)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			require.Nil(t, stream.ack)
			require.Zero(t, store.acquires.Load())
		})
	}

	t.Run("ordinary_room_rejects_wrong_sid_with_permission_denied_no_redirect", func(t *testing.T) {
		t.Parallel()
		svc, _ := newSvc(t, startup.ServerID(7), true)
		md := guildMetadata("2", "72", "1")
		stream := &guildMockStream{md: md, parts: []*intra.TunnelRequest{hello(72)}}
		err := svc.Tunnel(stream)
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		require.Nil(t, stream.ack)
	})

	t.Run("ordinary_room_accepts_local_sid", func(t *testing.T) {
		t.Parallel()
		svc, _ := newSvc(t, startup.ServerID(7), true)
		md := guildMetadata("2", "72", "7")
		stream := &guildMockStream{md: md, parts: []*intra.TunnelRequest{hello(72)}}
		err := svc.Tunnel(stream)
		require.NoError(t, err)
		require.NotNil(t, stream.ack)
		require.Equal(t, int64(2), stream.ack.Uid)
		require.Empty(t, stream.ack.RedirectBoot)
	})

	t.Run("shared_guild_accepts_any_positive_sid_in_same_color", func(t *testing.T) {
		t.Parallel()
		svc, store := newSvc(t, startup.ServerID(7), true)
		for _, sid := range []string{"1", "2", "7"} {
			md := guildMetadata("17", "72", sid)
			stream := &guildMockStream{md: md, parts: []*intra.TunnelRequest{guildHello(17, 72, guildSeqCreate)}}
			err := svc.Tunnel(stream)
			require.NoError(t, err)
			require.NotNil(t, stream.ack)
			require.Equal(t, int64(17), stream.ack.Uid)
			require.Empty(t, stream.ack.RedirectBoot)
		}
		require.Positive(t, store.acquires.Load())
	})

	t.Run("shared_guild_still_rejects_cross_color", func(t *testing.T) {
		t.Parallel()
		svc, store := newSvc(t, startup.ServerID(7), true)
		md := guildMetadata("17", "72", "7")
		md.Set(xcontext.CtxColor, "blue")
		stream := &guildMockStream{md: md, parts: []*intra.TunnelRequest{guildHello(17, 72, guildSeqCreate)}}
		err := svc.Tunnel(stream)
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		require.Zero(t, store.acquires.Load())
	})

	t.Run("guild_disabled_keeps_failed_precondition_across_positive_sid", func(t *testing.T) {
		t.Parallel()
		svc, _ := newSvc(t, startup.ServerID(7), false)
		md := guildMetadata("17", "72", "2")
		stream := &guildMockStream{md: md, parts: []*intra.TunnelRequest{guildHello(17, 72, guildSeqCreate)}}
		err := svc.Tunnel(stream)
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
		require.Contains(t, err.Error(), "guild disabled")
	})

	t.Run("invalid_server_id_constructor_panics", func(t *testing.T) {
		t.Parallel()
		uc, drain := biz.NewRoomUseCase(frameRepo{}, frameNode{})
		t.Cleanup(drain)
		require.Panics(t, func() {
			NewGuildTunnelServiceWithSID(slog.Default(), services.NewRoomServices(detailServer{}), uc, nil, startup.ServerID(0))
		})
	})

	// Ensure ownership.ErrWrongServer is distinct from redirectable OwnedError.
	require.NotErrorIs(t, ownership.ErrWrongServer, ownership.ErrFenced)
}
