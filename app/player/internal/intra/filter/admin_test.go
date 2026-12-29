package filter_test

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	gamedatabiz "github.com/go-pantheon/roma/app/player/internal/app/gamedata/admin/biz"
	gamedataregistry "github.com/go-pantheon/roma/app/player/internal/app/gamedata/admin/registry"
	gamedataservice "github.com/go-pantheon/roma/app/player/internal/app/gamedata/admin/service"
	storageregistry "github.com/go-pantheon/roma/app/player/internal/app/storage/admin/registry"
	storageservice "github.com/go-pantheon/roma/app/player/internal/app/storage/admin/service"
	"github.com/go-pantheon/roma/app/player/internal/app/user/admin/biz"
	"github.com/go-pantheon/roma/app/player/internal/app/user/admin/domain"
	userregistry "github.com/go-pantheon/roma/app/player/internal/app/user/admin/registry"
	"github.com/go-pantheon/roma/app/player/internal/app/user/admin/service"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/app/player/internal/intra/filter"
	"github.com/go-pantheon/roma/app/player/internal/server"
	"github.com/go-pantheon/roma/app/player/internal/server/registry"
	"github.com/go-pantheon/roma/gamedata"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	gamedatav1 "github.com/go-pantheon/roma/gen/api/server/player/admin/gamedata/v1"
	rechargev1 "github.com/go-pantheon/roma/gen/api/server/player/admin/recharge/v1"
	storagev1 "github.com/go-pantheon/roma/gen/api/server/player/admin/storage/v1"
	adminv1 "github.com/go-pantheon/roma/gen/api/server/player/admin/user/v1"
	"github.com/go-pantheon/roma/pkg/admission"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/zerrors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protojson"
)

type localNode struct{}

func (localNode) BootID() string                              { return "local" }
func (localNode) Valid() bool                                 { return true }
func (localNode) Alive(context.Context, string) (bool, error) { return true, nil }
func (localNode) Retire()                                     {}

type snapshots struct{ reads atomic.Int32 }

func (s *snapshots) GetByID(_ context.Context, p *dbv1.UserProto, _ []life.ModuleKey) error {
	s.reads.Add(1)
	p.Version = 42
	return nil
}

func (s *snapshots) GetList(_ context.Context, _, _ int64, conds map[life.ModuleKey]*dbv1.UserModuleProto, _ []life.ModuleKey) ([]*dbv1.UserProto, int64, error) {
	s.reads.Add(1)
	if conds["basic"].GetBasic().GetName() != "alice" {
		return nil, 0, nil
	}
	return []*dbv1.UserProto{{Id: 17, Version: 42}}, 1, nil
}

func TestUserAdminRouting(t *testing.T) {
	t.Parallel()
	defer profile.Init(profile.ServiceName(), profile.Profile(), profile.Color(), profile.Zone(), profile.Version(), profile.NodeName())
	profile.Init("player", "dev", "blue", 0, "", "")
	var loads atomic.Int32
	m, stop := life.NewManager(slog.Default(), localNode{}, life.NewContext, func(context.Context, int64, bool) (life.Persistent, bool, error) {
		loads.Add(1)
		return nil, false, &ownership.OwnedError{BootID: "remote"}
	})
	defer func() { require.NoError(t, stop()) }()
	mgr := &core.Manager{Manager: m}
	db := new(snapshots)
	uc := biz.NewUserUseCase(mgr, domain.NewUserDomain(db, slog.Default()), slog.Default())
	admin := userregistry.NewUserRegistrar(service.NewUserAdmin(slog.Default(), uc))
	gamedata.Load("../../../../../gen/gamedata/json")
	logger := slog.Default()
	catalog := gamedataservice.NewGamedataAdmin(logger, gamedatabiz.NewGamedataUseCase(mgr, logger))
	storage := storageservice.NewStorageAdmin()
	reg := &registry.AdminRegistrars{Rgs: []registry.Registrar{
		admin, gamedataregistry.NewGamedataRegistrar(catalog), storageregistry.NewStorageRegistrar(storage),
	}}
	gate := admission.New(localNode{})
	checkAdminHandlers(t, mgr)
	checkHTTP(t, reg, gate)
	checkGRPC(t, mgr, reg, gate)
	require.EqualValues(t, 4, db.reads.Load())
	require.Zero(t, loads.Load())

	ctx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxStatus, "3", xcontext.CtxOID, "17")
	grpcWrite := filter.NewGrpcFilter(mgr).Server()(func(context.Context, any) (any, error) {
		t.Error("gRPC write reached handler without ownership")
		return nil, nil
	})
	_, err := grpcWrite(ctx, &climsg.CSUsePack{Id: 1})
	var owned *ownership.OwnedError
	require.ErrorAs(t, err, &owned)
	require.Equal(t, "remote", owned.BootID)
	require.EqualValues(t, 1, loads.Load())

	httpUnknown := filter.NewHttpFilter().Server()(func(context.Context, any) (any, error) {
		t.Error("unknown HTTP request reached handler")
		return nil, nil
	})
	_, err = httpUnknown(ctx, &climsg.CSUsePack{Id: 1})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	require.EqualValues(t, 1, loads.Load())

	profile.Init("player", "prod", "blue", 0, "", "")
	read := filter.NewHttpFilter().Server()(func(context.Context, any) (any, error) {
		t.Error("admin HTTP enabled outside dev")
		return nil, nil
	})
	_, err = read(ctx, &adminv1.GetByIdRequest{Id: 17})
	require.ErrorIs(t, err, zerrors.ErrProfileIllegal)
	require.EqualValues(t, 1, loads.Load())
}

func checkAdminHandlers(t *testing.T, mgr *core.Manager) {
	t.Helper()
	for transport, wrap := range map[string]middleware.Middleware{
		"gRPC": filter.NewGrpcFilter(mgr).Server(),
		"HTTP": filter.NewHttpFilter().Server(),
	} {
		for _, req := range []any{
			&adminv1.GetByIdRequest{}, &adminv1.UserListRequest{},
			&gamedatav1.GetItemListRequest{}, &storagev1.AddItemRequest{},
			&rechargev1.GetOrderListRequest{}, &rechargev1.GetOrderByIdRequest{},
			&rechargev1.UpdateOrderAckStateByIdRequest{},
		} {
			calls := 0
			handle := wrap(func(_ context.Context, got any) (any, error) {
				calls++
				return got, nil
			})
			for _, role := range []string{"", "1", "2"} {
				ctx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxStatus, role, xcontext.CtxOID, "17")
				_, err := handle(ctx, req)
				assert.Equalf(t, codes.PermissionDenied, status.Code(err), "%s %T role %q", transport, req, role)
			}
			assert.Zerof(t, calls, "%s %T", transport, req)
			for _, role := range []string{"3", "4"} {
				ctx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxStatus, role)
				reply, err := handle(ctx, req)
				assert.NoErrorf(t, err, "%s %T role %q", transport, req, role)
				assert.Same(t, req, reply)
			}
			assert.Equalf(t, 2, calls, "%s %T", transport, req)
		}
	}
}

func checkGRPC(t *testing.T, mgr *core.Manager, reg *registry.AdminRegistrars, gate *admission.Gate) {
	t.Helper()
	s := server.NewGRPCServer(&conf.Server{Grpc: &conf.Server_GRPC{}}, slog.Default(), filter.NewGrpcFilter(mgr), &registry.ServiceRegistrars{}, reg, localNode{}, gate)
	l := bufconn.Listen(1 << 20)
	go func() {
		if err := s.Serve(l); err != nil {
			t.Error(err)
		}
	}()
	defer func() { require.NoError(t, s.Stop(context.Background())) }()
	cc, err := grpc.NewClient("passthrough:///player", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		return l.DialContext(ctx)
	}))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	client := adminv1.NewUserAdminClient(cc)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	byID := &adminv1.GetByIdRequest{Id: 17}
	list := &adminv1.UserListRequest{Cond: &adminv1.GetUserListCond{Name: "alice"}}
	get, err := client.GetById(metadata.AppendToOutgoingContext(ctx, xcontext.CtxStatus, "3", xcontext.CtxOID, "17"), byID)
	require.NoError(t, err)
	require.EqualValues(t, 17, get.GetUser().GetId())
	require.Contains(t, get.User.Detail, `"version":42`)
	page, err := client.UserList(metadata.AppendToOutgoingContext(ctx, xcontext.CtxStatus, "4"), list)
	require.NoError(t, err)
	require.EqualValues(t, 1, page.Total)
	require.Len(t, page.Users, 1)
	require.EqualValues(t, 17, page.Users[0].Id)
	catalog := gamedatav1.NewGamedataAdminClient(cc)
	storage := storagev1.NewStorageAdminClient(cc)
	add := &storagev1.AddItemRequest{Id: 17, Items: map[int64]uint64{1: 5}}
	inner := metadata.AppendToOutgoingContext(ctx, xcontext.CtxStatus, "3")
	items, err := catalog.GetItemList(inner, &gamedatav1.GetItemListRequest{})
	assert.NoError(t, err)
	assert.NotEmpty(t, items.GetItems())
	_, err = storage.AddItem(inner, add)
	assert.Equal(t, codes.Unimplemented, status.Code(err))
	_, err = storage.AddItem(metadata.AppendToOutgoingContext(ctx, xcontext.CtxStatus, "4", xcontext.CtxOID, "17"), add)
	assert.Equal(t, codes.Unimplemented, status.Code(err))
	for _, role := range []string{"", "1", "2"} {
		caller := metadata.AppendToOutgoingContext(ctx, xcontext.CtxStatus, role, xcontext.CtxOID, "17")
		_, err = client.GetById(caller, byID)
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		_, err = client.UserList(caller, list)
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		_, err = storage.AddItem(caller, add)
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
	}
	gate.BeginDrain()
	_, err = client.GetById(metadata.AppendToOutgoingContext(ctx, xcontext.CtxStatus, "3", xcontext.CtxOID, "17"), byID)
	require.Equal(t, codes.Unavailable, status.Code(err))
}

func checkHTTP(t *testing.T, reg *registry.AdminRegistrars, gate *admission.Gate) {
	t.Helper()
	s := server.NewHTTPServer(&conf.Server{Http: &conf.Server_HTTP{}}, slog.Default(), filter.NewHttpFilter(), reg, gate)
	get := func(path, role string, want int) []byte {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		req.Header.Set(xcontext.CtxStatus, role)
		req.Header.Set(xcontext.CtxOID, "17")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		require.Equal(t, want, w.Code, w.Body.String())
		return w.Body.Bytes()
	}
	const detail, list = "/admin/users/17", "/admin/users/list?cond.name=alice"
	get(detail, "4", http.StatusServiceUnavailable)
	gate.Refresh(t.Context(), func(context.Context) error { return nil })
	user := new(adminv1.GetByIdResponse)
	require.NoError(t, protojson.Unmarshal(get(detail, "4", http.StatusOK), user))
	require.EqualValues(t, 17, user.GetUser().GetId())
	page := new(adminv1.UserListResponse)
	require.NoError(t, protojson.Unmarshal(get(list, "3", http.StatusOK), page))
	require.EqualValues(t, 1, page.Total)
	get(detail, "1", http.StatusForbidden)
	get(list, "2", http.StatusForbidden)
	for _, role := range []string{"", "1", "2", "3", "4"} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/admin/storage/items/add", strings.NewReader(`{"id":"17","items":{"1":"5"}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(xcontext.CtxStatus, role)
		if role == "4" {
			req.Header.Set(xcontext.CtxOID, "17")
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		want := http.StatusForbidden
		if role == "3" || role == "4" {
			want = http.StatusNotImplemented
		}
		assert.Equal(t, want, w.Code, w.Body.String())
	}
	items := new(gamedatav1.GetItemListResponse)
	require.NoError(t, protojson.Unmarshal(get("/admin/gamedata/items/list", "4", http.StatusOK), items))
	require.NotEmpty(t, items.Items)
}

func BenchmarkUserAdminReadFilter(b *testing.B) {
	ctx := xcontext.AppendToServerContext(b.Context(), xcontext.CtxStatus, "3", xcontext.CtxOID, "17")
	req := &adminv1.GetByIdRequest{Id: 17}
	reply := &adminv1.GetByIdResponse{User: &adminv1.UserProto{Id: 17}}
	read := filter.NewGrpcFilter(nil).Server()(func(context.Context, any) (any, error) { return reply, nil })
	b.ReportAllocs()
	for b.Loop() {
		if got, err := read(ctx, req); err != nil || got != reply {
			b.Fatal(got, err)
		}
	}
}
