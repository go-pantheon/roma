package service

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	storage "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/biz"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	usersvc "github.com/go-pantheon/roma/app/player/internal/app/user/gate/service"
	"github.com/go-pantheon/roma/app/player/internal/core"
	intra "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	services "github.com/go-pantheon/roma/gen/app/player/service"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type sidUserStore struct {
	g        *gateStore
	sid      int64
	doc      bson.M
	releases int
}

func (u *sidUserStore) Valid(token ownership.Token) bool {
	return u.g.Valid() && token.BootID == u.g.BootID()
}

func (u *sidUserStore) Acquire(_ context.Context, id int64, create bson.M) (ownership.Token, bson.Raw, error) {
	u.g.acquired.Add(1)
	if u.g.redirect {
		return ownership.Token{}, nil, &ownership.OwnedError{BootID: "other"}
	}
	if u.doc != nil {
		raw, err := bson.Marshal(u.doc)
		return ownership.Token{Epoch: 1, BootID: u.g.BootID(), ActivationID: "one"}, raw, err
	}
	create["id"] = id
	raw, err := bson.Marshal(create)
	return ownership.Token{Epoch: 1, BootID: u.g.BootID(), ActivationID: "one"}, raw, err
}

func (u *sidUserStore) Save(_ context.Context, id int64, t ownership.Token, v int64, set bson.M) error {
	if id != 17 || !u.Valid(t) || set["sid"] != u.sid || !u.g.saved.CompareAndSwap(v, v+1) {
		return ownership.ErrFenced
	}
	return nil
}

func (u *sidUserStore) Release(_ context.Context, id int64, t ownership.Token, _ int64) error {
	if id != 17 || !u.Valid(t) {
		return ownership.ErrFenced
	}
	u.releases++
	return nil
}

func playerClientWithSID(t *testing.T, g *gateStore, store domain.UserRepo, sid startup.ServerID, opts ...grpc.ServerOption) intra.TunnelServiceClient {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	do := domain.NewUserDomain(store)
	m, stop := core.NewManagerWithSID(log, g, do, sid)
	t.Cleanup(stop)
	login := &loginServer{UserServiceServer: usersvc.NewUserService(log, biz.NewUserUseCase(m, do, storage.NewStorageDomain(log), log))}
	return servePlayer(t, m, login, opts...)
}

func TestPlayerTunnelSIDValidationAndNoRedirectOnWrongServer(t *testing.T) {
	t.Parallel()

	t.Run("probe_without_sid_still_reaches_probe_handler", func(t *testing.T) {
		t.Parallel()
		g := new(gateStore)
		client := playerClientWithSID(t, g, &sidUserStore{g: g, sid: 7}, startup.ServerID(7), grpc.ChainStreamInterceptor(ownership.ProbeContext(g)))
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		stream, err := client.Tunnel(metadata.NewOutgoingContext(ctx, metadata.Pairs(
			xcontext.CtxStatus, "1",
			"pantheon-probe", "invalid-probe",
		)))
		require.NoError(t, err)
		_, err = stream.Recv()
		// Probe handler ran and returned FailedPrecondition (not PermissionDenied from SID check).
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
		require.Zero(t, g.acquired.Load())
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
		"wrong_server":    {"1"},
	} {
		t.Run("reject_"+name, func(t *testing.T) {
			t.Parallel()
			// Even when another boot owns the player, wrong/invalid SID must return PermissionDenied with NO redirect.
			g := &gateStore{redirect: true}
			client := playerClientWithSID(t, g, &sidUserStore{g: g, sid: 7}, startup.ServerID(7))
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			md := metadata.Pairs(xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxStatus, "1")
			if sidVals != nil {
				md[xcontext.CtxSID] = sidVals
			}
			stream, err := client.Tunnel(metadata.NewOutgoingContext(ctx, md))
			require.NoError(t, err)
			_, err = stream.Recv()
			require.Equal(t, codes.PermissionDenied, status.Code(err))
			require.Zero(t, g.acquired.Load())
			require.Zero(t, g.saved.Load())
		})
	}

	t.Run("same_server_still_redirects_on_owned_error", func(t *testing.T) {
		t.Parallel()
		g := &gateStore{redirect: true}
		client := playerClientWithSID(t, g, &sidUserStore{g: g, sid: 7}, startup.ServerID(7))
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		stream, err := client.Tunnel(metadata.AppendToOutgoingContext(ctx,
			xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxStatus, "1", xcontext.CtxSID, "7",
		))
		require.NoError(t, err)
		ack := bind(t, stream, "redir-7")
		require.Equal(t, "other", ack.RedirectBoot)
		_, err = stream.Recv()
		require.ErrorIs(t, err, io.EOF)
	})

	t.Run("wrong_sid_does_not_interrupt_active_stream", func(t *testing.T) {
		t.Parallel()
		g := new(gateStore)
		client := playerClientWithSID(t, g, &sidUserStore{g: g, sid: 7}, startup.ServerID(7))
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		good, err := client.Tunnel(metadata.AppendToOutgoingContext(ctx,
			xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxStatus, "1", xcontext.CtxSID, "7",
		))
		require.NoError(t, err)
		b := bind(t, good, "good-7")

		bad, err := client.Tunnel(metadata.AppendToOutgoingContext(ctx,
			xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxStatus, "1", xcontext.CtxSID, "1",
		))
		require.NoError(t, err)
		_, err = bad.Recv()
		require.Equal(t, codes.PermissionDenied, status.Code(err))

		// Original stream continues processing requests cleanly.
		req := command(t, b, "login-after-bad-sid")
		require.NoError(t, good.Send(req))
		_, err = good.Recv() // logout push from loginServer
		require.NoError(t, err)
		resp, err := good.Recv()
		require.NoError(t, err)
		require.Equal(t, req.Index, resp.Index)
		require.Equal(t, int32(1), g.acquired.Load())
	})

	t.Run("cold_persisted_doc_wrong_sid_returns_permission_denied_and_releases", func(t *testing.T) {
		t.Parallel()
		// Seed a committed doc belonging to server 1.
		seedG := new(gateStore)
		seedStore := &sidUserStore{g: seedG, sid: 1}
		seedClient := playerClientWithSID(t, seedG, seedStore, startup.ServerID(1))
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		st, err := seedClient.Tunnel(metadata.AppendToOutgoingContext(ctx,
			xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxStatus, "1", xcontext.CtxSID, "1",
		))
		require.NoError(t, err)
		_ = bind(t, st, "seed-1")
		require.NoError(t, st.CloseSend())
		_, _ = st.Recv()

		// Build a committed doc owned by server 1 and attempt to load it on server 7.
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		g7 := new(gateStore)
		docStore := &sidUserStore{
			g:   g7,
			sid: 7,
			doc: bson.M{
				"id":             int64(17),
				"version":        int64(1),
				"sid":            int64(1),
				"server_version": "",
				"initializing":   false,
				"modules":        bson.M{},
			},
		}
		do := domain.NewUserDomain(docStore)
		m7, stop := core.NewManagerWithSID(log, g7, do, startup.ServerID(7))
		t.Cleanup(stop)
		login := &loginServer{UserServiceServer: usersvc.NewUserService(log, biz.NewUserUseCase(m7, do, storage.NewStorageDomain(log), log))}
		cli7 := servePlayer(t, m7, login)

		stream7, err := cli7.Tunnel(metadata.AppendToOutgoingContext(ctx,
			xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxStatus, "1", xcontext.CtxSID, "7",
		))
		require.NoError(t, err)
		require.NoError(t, stream7.Send(&intra.TunnelRequest{Obj: 17, Envelope: ownership.Binding(17, "cross-doc", ownership.Token{})}))
		_, err = stream7.Recv()
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		require.Equal(t, int32(1), g7.acquired.Load())
		require.Equal(t, 1, docStore.releases)
		require.Zero(t, g7.saved.Load())
	})
}

func TestNewTunnelServiceWithSIDMismatchPanics(t *testing.T) {
	t.Parallel()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	g := new(gateStore)
	m, stop := core.NewManagerWithSID(log, g, domain.NewUserDomain(&sidUserStore{g: g, sid: 7}), startup.ServerID(7))
	defer stop()

	require.Panics(t, func() {
		NewTunnelServiceWithSID(log, m, services.NewPlayerServices(nil, nil, nil, nil, nil), startup.ServerID(1))
	})
	require.Panics(t, func() {
		NewTunnelServiceWithSID(log, nil, services.NewPlayerServices(nil, nil, nil, nil, nil), startup.ServerID(0))
	})
}
