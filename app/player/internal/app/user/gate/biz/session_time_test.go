package biz

import (
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	storagedo "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/core"
	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
)

func TestReconnectWithinGraceExcludesOfflineDuration(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		node := new(loginNode)
		row := &loginRow{
			token:   ownership.Token{Epoch: 1, BootID: node.BootID(), ActivationID: "active"},
			ip:      "192.0.2.1",
			version: 7,
		}
		users := domain.NewUserDomain(row)
		mgr, stop := core.NewManagerWithSID(slog.Default(), node, users, startup.ServerID(5))
		defer stop()

		uc := NewUserUseCase(mgr, users, storagedo.NewStorageDomain(slog.Default()), slog.Default())
		ctx := xcontext.AppendToServerContext(
			t.Context(),
			xcontext.CtxStatus, "1",
			xcontext.CtxUID, "17",
			xcontext.CtxOID, "17",
			xcontext.CtxSID, "5",
			xcontext.CtxClientIP, row.ip,
		)

		readDurations := func(s *life.Session) (daily, total time.Duration) {
			t.Helper()
			err := s.Call(func(c life.Context, _ *ownership.Window) error {
				st := c.(core.Context).User().Status()
				daily, total = st.DailyOnlineDuration, st.TotalOnlineDuration
				return nil
			})
			require.NoError(t, err)
			return daily, total
		}

		session1, err := mgr.Connect(ctx, 17, nil)
		require.NoError(t, err)
		var firstLogin *climsg.SCLogin
		require.NoError(t, session1.Call(func(c life.Context, _ *ownership.Window) error {
			wctx := c.(core.Context)
			st := wctx.User().Status()
			now := wctx.Now()
			st.LoginAt = now
			st.LatestOnlineAt = now
			st.DailyOnlineDuration = 0
			st.TotalOnlineDuration = 0
			var loginErr error
			firstLogin, loginErr = uc.Login(wctx, &climsg.CSLogin{})
			return loginErr
		}))
		require.NotNil(t, firstLogin)
		require.Equal(t, climsg.SCLogin_Succeeded, firstLogin.Code)

		// First online segment: 2 seconds.
		time.Sleep(2 * time.Second)
		synctest.Wait()
		daily, total := readDurations(session1)
		require.Equal(t, 2*time.Second, daily)
		require.Equal(t, 2*time.Second, total)

		// Disconnect for 4 seconds (within the 15s reconnect grace window).
		session1.Close()
		time.Sleep(4 * time.Second)
		synctest.Wait()

		// Reconnect and check the first Login immediately after reconnect.
		session2, err := mgr.Connect(ctx, 17, nil)
		require.NoError(t, err)
		require.Equal(t, session1.Token(), session2.Token())
		var reconnectLogin *climsg.SCLogin
		require.NoError(t, session2.Call(func(c life.Context, _ *ownership.Window) error {
			wctx := c.(core.Context)
			var loginErr error
			reconnectLogin, loginErr = uc.Login(wctx, &climsg.CSLogin{})
			if loginErr != nil {
				return loginErr
			}
			st := wctx.User().Status()
			daily, total = st.DailyOnlineDuration, st.TotalOnlineDuration
			return nil
		}))
		require.NotNil(t, reconnectLogin)
		require.Equal(t, climsg.SCLogin_Succeeded, reconnectLogin.Code)
		require.Equal(t, 2*time.Second, daily)
		require.Equal(t, 2*time.Second, total)

		// Second online segment: 2 seconds; offline 4 seconds must not be counted.
		time.Sleep(2 * time.Second)
		synctest.Wait()
		daily, total = readDurations(session2)
		require.Equal(t, 4*time.Second, daily)
		require.Equal(t, 4*time.Second, total)

		session2.Close()
		require.NoError(t, mgr.Stop(t.Context()))
		require.True(t, row.released)
	})
}
