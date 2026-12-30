package filter_test

import (
	"context"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/app/player/internal/crossprofile"
	"github.com/go-pantheon/roma/app/player/internal/intra/filter"
	intraregistry "github.com/go-pantheon/roma/app/player/internal/intra/registry"
	intraservice "github.com/go-pantheon/roma/app/player/internal/intra/service"
	"github.com/go-pantheon/roma/app/player/internal/server"
	"github.com/go-pantheon/roma/app/player/internal/server/registry"
	intrav1 "github.com/go-pantheon/roma/gen/api/server/player/intra/v1"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

type profileReaderStub struct {
	reads atomic.Int32
	fn    func(context.Context, int64) (string, error)
}

func (r *profileReaderStub) ReadCommittedName(ctx context.Context, uid int64) (string, error) {
	r.reads.Add(1)
	return r.fn(ctx, uid)
}

type rawBytesCodec struct{}

func (rawBytesCodec) Marshal(v any) ([]byte, error) {
	if b, ok := v.([]byte); ok {
		return b, nil
	}
	return proto.Marshal(v.(proto.Message))
}

func (rawBytesCodec) Unmarshal(data []byte, v any) error {
	return proto.Unmarshal(data, v.(proto.Message))
}

func (rawBytesCodec) Name() string { return "proto" }

//nolint:paralleltest // mutates global profile.Color().
func TestCrossServerProfileGRPCRoutingNoActivationAndDrain(t *testing.T) {
	prevService, prevProfile, prevColor, prevZone, prevVer, prevNode :=
		profile.ServiceName(), profile.Profile(), profile.Color(), profile.Zone(), profile.Version(), profile.NodeName()
	t.Cleanup(func() {
		profile.Init(prevService, prevProfile, prevColor, prevZone, prevVer, prevNode)
	})
	profile.Init("roma.player.service", "dev", "blue", 1, "v0.0.1", "player-7")

	var activations atomic.Int32
	m, stop := life.NewManager(slog.Default(), localNode{}, life.NewContext, func(context.Context, int64, bool) (life.Persistent, bool, error) {
		activations.Add(1)
		return nil, false, &ownership.OwnedError{BootID: "must-never-activate"}
	})
	defer func() { require.NoError(t, stop()) }()
	mgr := &core.Manager{Manager: m}

	reader := &profileReaderStub{fn: func(_ context.Context, uid int64) (string, error) {
		if uid == 17 {
			return "七服已提交昵称", nil
		}
		return "", crossprofile.ErrNotFound
	}}
	sources, err := crossprofile.NewProfileSources(startup.ServerID(7), true, []int64{1})
	require.NoError(t, err)
	svc, err := intraservice.NewCrossServerProfileService(reader, sources)
	require.NoError(t, err)

	svcReg := &registry.ServiceRegistrars{
		Rgs: []registry.Registrar{intraregistry.NewCrossServerProfileRegistrar(svc)},
	}
	gate := admission.New(localNode{})
	gate.Refresh(t.Context(), func(context.Context) error { return nil })

	gs := server.NewGRPCServer(
		&conf.Server{Grpc: &conf.Server_GRPC{}},
		slog.Default(),
		filter.NewGrpcFilter(mgr),
		svcReg,
		&registry.AdminRegistrars{},
		localNode{},
		gate,
	)
	lis := bufconn.Listen(1 << 20)
	go func() {
		if serveErr := gs.Serve(lis); serveErr != nil {
			t.Error(serveErr)
		}
	}()
	defer func() { require.NoError(t, gs.Stop(context.Background())) }()

	cc, err := grpc.NewClient(
		"passthrough:///player-cross-profile",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	client := intrav1.NewCrossServerProfileServiceClient(cc)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	gateMD := func(uid, oid, sid, statusVal, color, referer string) context.Context {
		return metadata.NewOutgoingContext(ctx, metadata.Pairs(
			xcontext.CtxStatus, statusVal,
			xcontext.CtxUID, uid,
			xcontext.CtxOID, oid,
			xcontext.CtxSID, sid,
			xcontext.CtxColor, color,
			xcontext.CtxReferer, referer,
		))
	}

	// 1. Valid Gate 1 -> 7 succeeds with zero player activation (with optional referer and with five required headers only).
	resp, err := client.ReadCrossServerSelfProfile(
		gateMD("17", "17", "1", "1", "blue", "janus.gate.interface"),
		&intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 7},
	)
	require.NoError(t, err)
	require.Equal(t, int64(7), resp.GetSid())
	require.Equal(t, "七服已提交昵称", resp.GetName())
	require.EqualValues(t, 1, reader.reads.Load())
	require.Zero(t, activations.Load())

	fiveOnlyCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs(
		xcontext.CtxStatus, "1",
		xcontext.CtxUID, "17",
		xcontext.CtxOID, "17",
		xcontext.CtxSID, "1",
		xcontext.CtxColor, "blue",
	))
	resp, err = client.ReadCrossServerSelfProfile(
		fiveOnlyCtx,
		&intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 7},
	)
	require.NoError(t, err)
	require.Equal(t, int64(7), resp.GetSid())
	require.Equal(t, "七服已提交昵称", resp.GetName())
	require.EqualValues(t, 2, reader.reads.Load())
	require.Zero(t, activations.Load())

	// 2. Missing player returns NotFound with zero player activation.
	_, err = client.ReadCrossServerSelfProfile(
		gateMD("99", "99", "1", "1", "blue", "janus.gate.interface"),
		&intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 7},
	)
	require.Equal(t, codes.NotFound, status.Code(err))
	require.EqualValues(t, 3, reader.reads.Load())
	require.Zero(t, activations.Load())

	// 3. Inner callers (SVC=3, ADMIN=4, DEV=2) must be rejected BEFORE ExecuteEvent with zero activation.
	for _, st := range []string{"", "0", "2", "3", "4"} {
		_, err = client.ReadCrossServerSelfProfile(
			gateMD("17", "17", "1", st, "blue", "janus.gate.interface"),
			&intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 7},
		)
		require.Equal(t, codes.PermissionDenied, status.Code(err), "status=%q", st)
	}
	require.EqualValues(t, 3, reader.reads.Load())
	require.Zero(t, activations.Load())

	// 4. Spoofed UID!=OID, wrong color, malformed referer, unlisted source, same-server rejected with zero reads/activations.
	_, err = client.ReadCrossServerSelfProfile(
		gateMD("17", "18", "1", "1", "blue", "janus.gate.interface"),
		&intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 7},
	)
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	_, err = client.ReadCrossServerSelfProfile(
		gateMD("17", "17", "1", "1", "red", "janus.gate.interface"),
		&intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 7},
	)
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	_, err = client.ReadCrossServerSelfProfile(
		gateMD("17", "17", "1", "1", "blue", ""),
		&intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 7},
	)
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	_, err = client.ReadCrossServerSelfProfile(
		gateMD("17", "17", "2", "1", "blue", "janus.gate.interface"),
		&intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 7},
	)
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	_, err = client.ReadCrossServerSelfProfile(
		gateMD("17", "17", "7", "1", "blue", "janus.gate.interface"),
		&intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 7},
	)
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	require.EqualValues(t, 3, reader.reads.Load())
	require.Zero(t, activations.Load())

	// 5. Unknown protobuf wire fields sent over real gRPC rejected with InvalidArgument and zero reads/activations.
	wirePayload, err := proto.Marshal(&intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 7})
	require.NoError(t, err)
	wirePayload = protowire.AppendTag(wirePayload, 99, protowire.VarintType)
	wirePayload = protowire.AppendVarint(wirePayload, 12345)
	out := new(intrav1.ReadCrossServerSelfProfileResponse)
	err = cc.Invoke(
		gateMD("17", "17", "1", "1", "blue", "janus.gate.interface"),
		intrav1.CrossServerProfileService_ReadCrossServerSelfProfile_FullMethodName,
		wirePayload,
		out,
		grpc.ForceCodec(rawBytesCodec{}),
	)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.EqualValues(t, 3, reader.reads.Load())
	require.Zero(t, activations.Load())

	// 6. Admission drain rejects immediately with Unavailable and zero reads/activations.
	gate.BeginDrain()
	_, err = client.ReadCrossServerSelfProfile(
		gateMD("17", "17", "1", "1", "blue", "janus.gate.interface"),
		&intrav1.ReadCrossServerSelfProfileRequest{TargetSid: 7},
	)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.EqualValues(t, 3, reader.reads.Load())
	require.Zero(t, activations.Load())
}
