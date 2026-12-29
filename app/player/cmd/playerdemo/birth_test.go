package main

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/gamedata"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/go-pantheon/roma/pkg/zerrors"
	"github.com/stretchr/testify/require"
)

func TestBirthRecovery(t *testing.T) {
	t.Parallel()
	const runBirth = "-test.run=^TestBirthRecovery$"
	if fault := os.Getenv("ROMA_TEST_BIRTH"); fault != "" && len(os.Args) == 2 && os.Args[1] == runBirth {
		testBirthRecovery(t, fault)
		return
	}
	exe, err := os.Executable()
	require.NoError(t, err)
	for _, fault := range []string{"hero", "storage"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, runBirth)
			cmd.Env = append(os.Environ(), "ROMA_TEST_BIRTH="+fault)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
		})
	}
}

func testBirthRecovery(t *testing.T, fault string) {
	require.NoError(t, loadTestCatalog())
	repo := newMemoryUserRepo(newLocalNode("birth"), false)
	heroes := gamedata.GetHeroConstantData()
	resources := gamedata.GetResourceConstantData()
	list, prizes := heroes.HeroDataList, resources.OnCreatedItemsItemPrizes
	var want error
	switch fault {
	case "hero":
		heroes.HeroDataList = append(heroes.HeroDataList, nil)
		want = zerrors.ErrGameDataNotFound
	case "storage":
		resources.OnCreatedItemsItemPrizes = gamedata.NewItemPrizes(gamedata.NewItemPrize(gamedata.GetResourceItemData(3), 0))
		want = zerrors.ErrEmptyPrize
	default:
		t.Fatalf("unknown birth fault %q", fault)
	}

	mgr, _ := journeyRuntime(repo)
	s, err := mgr.Connect(demoGateContext(t.Context(), "birth"), demoUID, core.NewResponser(discardSend))
	if s != nil {
		s.Close()
	}
	require.NoError(t, finishPlayer(t.Context(), mgr, nil))
	require.ErrorIs(t, err, want)
	require.Nil(t, s)
	snap := repo.Snapshot()
	require.Zero(t, snap.saves)
	require.Zero(t, snap.version)
	require.Equal(t, 1, snap.acquires)
	require.Equal(t, 1, snap.releases)
	require.False(t, snap.held)
	require.Equal(t, snap.lastToken, snap.releaseToken)
	doc, err := repo.Doc()
	require.NoError(t, err)
	require.Equal(t, true, doc["initializing"])
	require.Empty(t, doc["modules"])

	heroes.HeroDataList, resources.OnCreatedItemsItemPrizes = list, prizes
	for i, session := range []string{"retry", "reload"} {
		mgr, _ := journeyRuntime(repo)
		s, err := mgr.Connect(demoGateContext(t.Context(), session), demoUID, core.NewResponser(discardSend))
		var balance uint64
		if err == nil {
			err = s.Call(func(c life.Context, _ *ownership.Window) error {
				return checkHeroes(c.(core.Context).User(), map[int64]int64{1: 1})
			})
			if err == nil {
				balance, err = itemBalance(s, 3)
			}
			s.Close()
		}
		require.NoError(t, finishPlayer(t.Context(), mgr, err))
		require.Equal(t, uint64(10), balance)
		snap = repo.Snapshot()
		require.Equal(t, i+2, snap.acquires)
		require.Equal(t, snap.acquires, snap.releases)
		require.Equal(t, 1, snap.saves)
		require.Equal(t, int64(1), snap.version)
		require.False(t, snap.held)
		require.Equal(t, snap.lastToken, snap.releaseToken)
	}
}
