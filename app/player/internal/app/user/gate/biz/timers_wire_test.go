package biz

import (
	"log/slog"
	"os"
	"testing"

	storagedo "github.com/go-pantheon/roma/app/player/internal/app/storage/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/app/user/gate/domain"
	"github.com/go-pantheon/roma/app/player/internal/conf"
	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/pkg/startup"
	"github.com/go-pantheon/roma/pkg/timers"
	"github.com/stretchr/testify/require"
)

func unsetEnvWire(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	require.NoError(t, os.Unsetenv(key))
}

//nolint:paralleltest // modifies process environment via t.Setenv.
func TestProvideTimerStoreEnvAndValidation(t *testing.T) {
	label := &conf.Label{Profile: "DEV", Color: "local"}
	data := &conf.Data{Mongo: &conf.Data_Mongo{Database: "pantheon"}}

	t.Run("invalid PANTHEON_MULTI_SID rejected", func(t *testing.T) {
		t.Setenv(startup.EnvMultiSID, "0")
		t.Setenv(startup.EnvPaymentDelivery, "0")
		t.Setenv(startup.EnvTimers, "0")
		_, err := ProvideTimerStore(label, data, nil, startup.ServerID(1))
		require.Error(t, err)
	})

	t.Run("invalid PANTHEON_TIMERS rejected", func(t *testing.T) {
		unsetEnvWire(t, startup.EnvMultiSID)
		t.Setenv(startup.EnvTimers, "yes")
		_, err := ProvideTimerStore(label, data, nil, startup.ServerID(1))
		require.Error(t, err)
	})

	t.Run("both disabled returns nil cleanly", func(t *testing.T) {
		unsetEnvWire(t, startup.EnvMultiSID)
		t.Setenv(startup.EnvTimers, "0")
		t.Setenv(startup.EnvPaymentDelivery, "0")
		store, err := ProvideTimerStore(label, data, nil, startup.ServerID(1))
		require.NoError(t, err)
		require.Nil(t, store)
	})
}

func TestProvideUserUseCaseWithTimersCleanup(t *testing.T) {
	t.Parallel()
	node := new(loginNode)
	repo := newMemoryUserRepo(t, 17, nil)
	users := domain.NewUserDomain(repo)
	mgr, stopMgr := core.NewManagerWithSID(slog.New(slog.DiscardHandler), node, users, startup.ServerID(1))
	defer stopMgr()

	memStore := timers.NewMemoryStore("dev/local/pantheon", 1)
	uc, cleanup := ProvideUserUseCaseWithTimers(
		mgr,
		users,
		storagedo.NewStorageDomain(slog.New(slog.DiscardHandler)),
		slog.New(slog.DiscardHandler),
		nil,
		memStore,
		node,
	)
	require.NotNil(t, uc)
	require.Same(t, memStore, uc.timerStore)
	cleanup()
}
