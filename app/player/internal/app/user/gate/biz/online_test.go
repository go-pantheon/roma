package biz

import (
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	statusobj "github.com/go-pantheon/roma/app/player/internal/app/status/gate/domain/object"
	storagedo "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	userobj "github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain/object"
	"github.com/go-pantheon/roma/app/player/internal/core"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
)

type onlineClock struct {
	core.Context
	user          *userobj.User
	now           time.Time
	reads, writes int
}

func (c *onlineClock) User() *userobj.User { return c.user }
func (c *onlineClock) ClientIP() string    { return "192.0.2.1" }
func (c *onlineClock) Now() time.Time {
	c.reads++
	return c.now
}
func (c *onlineClock) Value(key any) any {
	if c.Context == nil {
		return nil
	}
	return c.Context.Value(key)
}
func (c *onlineClock) Changed(...life.ModuleKey) { c.writes++ }

func newOnlineClock(latest time.Time) *onlineClock {
	c := &onlineClock{user: userobj.NewUser(17), now: latest}
	*c.user.Status() = statusobj.Status{
		ClientIP: c.ClientIP(), LatestOnlineAt: latest,
		DailyOnlineDuration: 100 * time.Second, TotalOnlineDuration: 200 * time.Second,
	}
	return c
}

func TestOnlineAcrossMidnight(t *testing.T) {
	t.Parallel()
	midnight := time.Date(2026, 12, 30, 0, 0, 0, 0, time.Local)
	for _, entry := range []string{"ticks", "single", "login"} {
		t.Run(entry, func(t *testing.T) {
			t.Parallel()
			uc := &UserUseCase{storageDo: storagedo.NewStorageDomain(slog.Default())}
			c := newOnlineClock(midnight.Add(-time.Second))
			s := c.user.Status()
			s.NextDailyResetAt = midnight
			if entry == "ticks" {
				for i := range 3 {
					c.now = midnight.Add(time.Duration(i) * time.Second)
					require.NoError(t, uc.SecondTick(c))
					require.Equal(t, time.Duration(i)*time.Second, s.DailyOnlineDuration)
				}
			}
			c.now = midnight.Add(3 * time.Second)
			if entry == "login" {
				_, err := uc.Login(c, &climsg.CSLogin{})
				require.NoError(t, err)
			} else {
				require.NoError(t, uc.SecondTick(c))
			}
			require.Equal(t, 3*time.Second, s.DailyOnlineDuration)
			require.Equal(t, 204*time.Second, s.TotalOnlineDuration)
			require.Equal(t, c.now, s.LatestOnlineAt)
			require.Equal(t, midnight.AddDate(0, 0, 1), s.NextDailyResetAt)
			want := 1
			if entry == "ticks" {
				want = 4
			}
			wantReads := want
			if entry == "login" {
				wantReads++ // Recovery also reads the event time.
			}
			require.Equal(t, wantReads, c.reads)
			require.Equal(t, want, c.writes)
			before := *s
			writes := c.writes
			login, err := uc.Login(c, &climsg.CSLogin{})
			require.NoError(t, err)
			require.Equal(t, c.now.Unix(), login.ServerTime)
			require.NoError(t, uc.SecondTick(c))
			require.Equal(t, before, *s)
			require.Equal(t, writes, c.writes)
			require.Equal(t, wantReads+3, c.reads)
			saved := s.EncodeServer()
			c.user = userobj.NewUser(17)
			require.NoError(t, c.user.Status().DecodeServer(saved))
			_, err = uc.Login(c, &climsg.CSLogin{})
			require.NoError(t, err)
			require.Equal(t, writes, c.writes)
			require.Equal(t, 3*time.Second, c.user.Status().DailyOnlineDuration)
			require.Equal(t, 204*time.Second, c.user.Status().TotalOnlineDuration)
		})
	}
}

func TestOnlineOfflineThreshold(t *testing.T) {
	t.Parallel()
	midnight := time.Date(2026, 12, 30, 0, 0, 0, 0, time.Local)
	for _, tc := range []struct {
		gap, daily, total time.Duration
	}{
		{299 * time.Second, 3 * time.Second, 499 * time.Second},
		{300 * time.Second, 0, 200 * time.Second},
	} {
		t.Run(tc.gap.String(), func(t *testing.T) {
			t.Parallel()
			uc := new(UserUseCase)
			now := midnight.Add(3 * time.Second)
			c := newOnlineClock(now.Add(-tc.gap))
			c.now = now
			require.NoError(t, uc.SecondTick(c))
			s := c.user.Status()
			require.Equal(t, now, s.LatestOnlineAt)
			require.Equal(t, tc.total, s.TotalOnlineDuration)
			require.Equal(t, tc.daily, s.DailyOnlineDuration)
			require.Equal(t, midnight.AddDate(0, 0, 1), s.NextDailyResetAt)
			c.now = now.Add(time.Second)
			require.NoError(t, uc.SecondTick(c))
			require.Equal(t, tc.total+time.Second, s.TotalOnlineDuration)
			require.Equal(t, tc.daily+time.Second, s.DailyOnlineDuration)
		})
	}
}

func TestOnlineRollbackAndCatchUp(t *testing.T) {
	t.Parallel()
	uc := &UserUseCase{storageDo: storagedo.NewStorageDomain(slog.Default())}
	midnight := time.Date(2026, 12, 30, 0, 0, 0, 0, time.Local)
	c := newOnlineClock(midnight.Add(3 * time.Second))
	s := c.user.Status()
	s.NextDailyResetAt = midnight
	before := *s
	c.now = midnight
	require.NoError(t, uc.SecondTick(c))
	require.Equal(t, before, *s)
	require.Zero(t, c.writes)
	c.now = before.LatestOnlineAt
	_, err := uc.Login(c, &climsg.CSLogin{})
	require.NoError(t, err)
	require.Zero(t, s.DailyOnlineDuration)
	require.Equal(t, before.TotalOnlineDuration, s.TotalOnlineDuration)
	require.Equal(t, 1, c.writes)
	c.now = c.now.Add(time.Second)
	require.NoError(t, uc.SecondTick(c))
	require.Equal(t, time.Second, s.DailyOnlineDuration)
	require.Equal(t, 201*time.Second, s.TotalOnlineDuration)
}

func TestOnlineReconnectOnlyCountsBoundSeconds(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		midnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location())
		time.Sleep(midnight.Sub(now) + time.Second)
		node := new(loginNode)
		row := &loginRow{version: 7, token: ownership.Token{Epoch: 1, BootID: node.BootID(), ActivationID: "online"}}
		users := domain.NewUserDomain(row)
		mgr, stop := core.NewManagerWithSID(slog.Default(), node, users, startup.ServerID(5))
		defer stop()
		uc := NewUserUseCase(mgr, users, storagedo.NewStorageDomain(slog.Default()), slog.Default())
		ctx := xcontext.AppendToServerContext(t.Context(), xcontext.CtxStatus, "1", xcontext.CtxUID, "17", xcontext.CtxOID, "17", xcontext.CtxSID, "5")
		session, err := mgr.Connect(ctx, 17, nil)
		require.NoError(t, err)
		defer session.Close()
		for _, gap := range []time.Duration{10 * time.Second, time.Hour} {
			c := newOnlineClock(time.Now().Add(-gap))
			c.now = time.Now()
			err := session.Call(func(bound life.Context, _ *ownership.Window) error {
				c.Context = bound.(core.Context)
				_, err := uc.Login(c, &climsg.CSLogin{})
				return err
			})
			require.NoError(t, err)
			s := c.user.Status()
			require.Zero(t, s.DailyOnlineDuration)
			require.Equal(t, 200*time.Second, s.TotalOnlineDuration)
			if gap >= minOfflineDuration {
				require.Equal(t, c.now, s.LoginAt)
				require.Equal(t, c.now.Add(-gap), s.LogoutAt)
			}
			c.now = c.now.Add(4 * time.Second)
			require.NoError(t, uc.SecondTick(c))
			require.Equal(t, 4*time.Second, s.DailyOnlineDuration)
			require.Equal(t, 204*time.Second, s.TotalOnlineDuration)
		}
	})
}
