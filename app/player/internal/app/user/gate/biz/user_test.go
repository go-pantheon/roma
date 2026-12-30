package biz

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	storagedo "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	userobj "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/zerrors"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type loginNode struct{ retired atomic.Bool }

func (*loginNode) BootID() string                                { return "login" }
func (n *loginNode) Valid() bool                                 { return !n.retired.Load() }
func (n *loginNode) Retire()                                     { n.retired.Store(true) }
func (n *loginNode) Alive(context.Context, string) (bool, error) { return n.Valid(), nil }

type loginRow struct {
	token    ownership.Token
	ip       string
	version  int64
	released bool
}

func (r *loginRow) Acquire(_ context.Context, id int64, _ bson.M) (ownership.Token, bson.Raw, error) {
	user := userobj.NewUser(id)
	user.SID = 5
	user.Status().ClientIP = r.ip
	user.Status().NextDailyResetAt = time.Now().Add(time.Hour)
	doc, err := core.EncodePlayerSnapshot(user, new(dbv1.UserProto))
	if err != nil {
		return ownership.Token{}, nil, err
	}
	doc["id"], doc["version"] = id, r.version
	raw, err := bson.Marshal(doc)
	return r.token, raw, err
}

func (r *loginRow) Valid(token ownership.Token) bool { return !r.released && r.token == token }
func (r *loginRow) Save(_ context.Context, _ int64, token ownership.Token, version int64, set bson.M) error {
	if !r.Valid(token) || version != r.version {
		return ownership.ErrFenced
	}
	raw, err := bson.Marshal(set)
	if err != nil {
		return err
	}
	r.ip = bson.Raw(raw).Lookup("modules", "status", "status", "online_ip").StringValue()
	r.version++
	return nil
}
func (r *loginRow) Release(_ context.Context, _ int64, token ownership.Token, version int64) error {
	if !r.Valid(token) || version != r.version {
		return ownership.ErrFenced
	}
	r.released = true
	return nil
}

func TestNewUserUseCaseRequiresStorage(t *testing.T) {
	t.Parallel()
	users := domain.NewUserDomain(new(loginRow))
	mgr, stop := core.NewManager(slog.Default(), new(loginNode), users)
	defer stop()

	require.PanicsWithValue(t, "user: storageDo is required", func() {
		NewUserUseCase(mgr, users, nil, slog.Default())
	})
	storage := storagedo.NewStorageDomain(slog.Default())
	uc := NewUserUseCase(mgr, users, storage, slog.Default())
	require.Same(t, storage, uc.storageDo)
}

func TestLoginRecoveryErrorPreservesStatusAndNewborn(t *testing.T) {
	t.Parallel()
	uc := &UserUseCase{storageDo: storagedo.NewStorageDomain(slog.Default())}
	c := newOnlineClock(time.Date(2026, 12, 29, 12, 0, 0, 0, time.Local))
	c.now = c.now.Add(time.Minute)
	c.user.Status().ClientIP = "192.0.2.2"
	c.user.SetNewborn(true)
	c.user.Storage().RecoveryInfos[1] = nil
	before := *c.user.Status()

	login, err := uc.Login(c, &climsg.CSLogin{})
	require.ErrorIs(t, err, zerrors.ErrGameDataNotFound)
	require.Nil(t, login)
	require.Equal(t, before, *c.user.Status())
	require.Zero(t, c.writes)
	require.True(t, c.user.GetAndResetNewborn())
}

func TestColdLoginBeforeFirstTick(t *testing.T) {
	t.Parallel()
	const stored = "192.0.2.1"
	for _, tc := range []struct {
		name, ip string
		version  int64
	}{
		{"changed", "192.0.2.2", 8}, {"unchanged", stored, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				node := new(loginNode)
				row := &loginRow{token: ownership.Token{Epoch: 1, BootID: node.BootID(), ActivationID: "active"}, ip: stored, version: 7}
				users := domain.NewUserDomain(row)
				mgr, stop := core.NewManagerWithSID(slog.Default(), node, users, startup.ServerID(5))
				defer stop()
				uc := NewUserUseCase(mgr, users, storagedo.NewStorageDomain(slog.Default()), slog.Default())
				ctx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "5", xcontext.CtxClientIP, tc.ip)
				start := time.Now()
				session, err := mgr.Connect(ctx, 17, nil)
				require.NoError(t, err)
				require.NoError(t, session.Call(func(c life.Context, _ *ownership.Window) error {
					_, err := uc.Login(c.(core.Context), &climsg.CSLogin{})
					return err
				}))
				session.Close()
				require.Less(t, time.Since(start), time.Second)
				require.NoError(t, mgr.Stop(t.Context()))
				require.True(t, row.released)
				require.Equal(t, tc.ip, row.ip)
				require.Equal(t, tc.version, row.version)
			})
		})
	}
}
