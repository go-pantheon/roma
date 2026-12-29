package biz

import (
	"log/slog"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	userobj "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
)

var initSystemTestProfileOnce sync.Once

func initSystemTestProfile() {
	initSystemTestProfileOnce.Do(func() {
		profile.Init("roma.player.service", profile.ProfileDev, "blue", 1, "test", "system-test")
	})
}

type heartbeatContext struct {
	life.Context
	user *userobj.User
	now  time.Time
}

func (c *heartbeatContext) User() *userobj.User { return c.user }
func (c *heartbeatContext) Now() time.Time      { return c.now }

var _ core.Context = (*heartbeatContext)(nil)

func newHeartbeatTestEnv(now time.Time) (*SystemUseCase, *heartbeatContext) {
	initSystemTestProfile()
	uc := NewSystemUseCase(nil, slog.Default())
	ctx := &heartbeatContext{
		user: userobj.NewUser(17),
		now:  now,
	}
	return uc, ctx
}

func TestHeartbeatIgnoresDevTimeOffset(t *testing.T) {
	t.Parallel()
	now := time.Now().Truncate(time.Second)
	uc, ctx := newHeartbeatTestEnv(now)
	ctx.user.Dev().SetTimeOffset(30 * time.Minute)
	require.GreaterOrEqual(t, ctx.user.Now().Unix()-now.Unix(), int64(29*60))

	sc, err := uc.Heartbeat(ctx, &climsg.CSHeartbeat{ClientTime: now.Unix()})
	require.NoError(t, err)
	require.Equal(t, climsg.SCHeartbeat_Succeeded, sc.Code)
	require.Equal(t, now.Unix(), sc.ServerTime)

	// Second heartbeat uses real communication time, unaffected by +30m dev offset.
	sc, err = uc.Heartbeat(ctx, &climsg.CSHeartbeat{ClientTime: now.Unix()})
	require.NoError(t, err)
	require.Equal(t, climsg.SCHeartbeat_Succeeded, sc.Code)
	require.Equal(t, now.Unix(), sc.ServerTime)
}

func TestHeartbeatFirstExemptBoundaryAndRecovery(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	uc, ctx := newHeartbeatTestEnv(now)

	// First heartbeat is exempt even with a large offset.
	sc, err := uc.Heartbeat(ctx, &climsg.CSHeartbeat{ClientTime: now.Unix() - 120})
	require.NoError(t, err)
	require.Equal(t, climsg.SCHeartbeat_Succeeded, sc.Code)
	require.Equal(t, now.Unix(), sc.ServerTime)
	require.True(t, ctx.user.System().FirstHeartBeatCompleted())

	// Exact ±30s boundaries succeed.
	for _, delta := range []int64{-MaxOffsetSec, 0, MaxOffsetSec} {
		sc, err = uc.Heartbeat(ctx, &climsg.CSHeartbeat{ClientTime: now.Unix() + delta})
		require.NoError(t, err)
		require.Equal(t, climsg.SCHeartbeat_Succeeded, sc.Code, "delta=%d", delta)
		require.Equal(t, now.Unix(), sc.ServerTime)
	}

	// Just beyond ±30s and ±120s are rejected.
	for _, delta := range []int64{-MaxOffsetSec - 1, MaxOffsetSec + 1, -120, 120} {
		sc, err = uc.Heartbeat(ctx, &climsg.CSHeartbeat{ClientTime: now.Unix() + delta})
		require.NoError(t, err)
		require.Equal(t, climsg.SCHeartbeat_ErrTime, sc.Code, "delta=%d", delta)
		require.Equal(t, now.Unix(), sc.ServerTime)
	}

	// Subsequent normal heartbeat recovers and succeeds.
	sc, err = uc.Heartbeat(ctx, &climsg.CSHeartbeat{ClientTime: now.Unix()})
	require.NoError(t, err)
	require.Equal(t, climsg.SCHeartbeat_Succeeded, sc.Code)
	require.Equal(t, now.Unix(), sc.ServerTime)
}

func TestHeartbeatExtremeValuesNoOverflow(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		serverTime int64
		clientTime int64
		wantCode   climsg.SCHeartbeat_Code
	}{
		{"normal_server_min_client", 1_700_000_000, math.MinInt64, climsg.SCHeartbeat_ErrTime},
		{"normal_server_max_client", 1_700_000_000, math.MaxInt64, climsg.SCHeartbeat_ErrTime},
		{"max_server_within_bound", math.MaxInt64, math.MaxInt64 - MaxOffsetSec, climsg.SCHeartbeat_Succeeded},
		{"max_server_out_of_bound", math.MaxInt64, math.MaxInt64 - MaxOffsetSec - 1, climsg.SCHeartbeat_ErrTime},
		{"max_server_min_client", math.MaxInt64, math.MinInt64, climsg.SCHeartbeat_ErrTime},
		{"min_server_within_bound", math.MinInt64, math.MinInt64 + MaxOffsetSec, climsg.SCHeartbeat_Succeeded},
		{"min_server_out_of_bound", math.MinInt64, math.MinInt64 + MaxOffsetSec + 1, climsg.SCHeartbeat_ErrTime},
		{"min_server_max_client", math.MinInt64, math.MaxInt64, climsg.SCHeartbeat_ErrTime},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			uc, ctx := newHeartbeatTestEnv(time.Unix(tc.serverTime, 0))
			ctx.user.System().SetFirstHeartBeatCompleted()

			sc, err := uc.Heartbeat(ctx, &climsg.CSHeartbeat{ClientTime: tc.clientTime})
			require.NoError(t, err)
			require.Equal(t, tc.wantCode, sc.Code)
			require.Equal(t, tc.serverTime, sc.ServerTime)
		})
	}
}
