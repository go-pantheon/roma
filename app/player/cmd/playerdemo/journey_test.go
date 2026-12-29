package main

import (
	"testing"
	"time"

	"github.com/go-pantheon/roma/app/player/internal/core"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/go-pantheon/roma/pkg/universe/life"
	"github.com/stretchr/testify/require"
)

func TestJourneyRequiresSavedStateAndNewActivation(t *testing.T) {
	t.Parallel()
	require.NoError(t, loadTestCatalog())
	repo := newMemoryUserRepo(newLocalNode("journey"), false)
	server := &journeyServer{repo: repo}
	for visit := 1; visit <= 2; visit++ {
		before := repo.Snapshot()
		mgr, _ := journeyRuntime(repo)
		session, err := connectDemo(mgr, t.Context(), "journey")
		require.NoError(t, err)
		require.Error(t, checkJourneyDrain(mgr, true, before, repo.Snapshot()))
		var count uint64
		var name string
		var offset time.Duration
		require.NoError(t, session.Call(func(c life.Context, _ *ownership.Window) error {
			u := c.(core.Context).User()
			count = u.Storage().EncodeClient().Items[3]
			name, offset = u.Basic().Name, u.Dev().TimeOffset()
			if visit == 1 {
				u.Basic().Name = "Nova17"
				u.Dev().SetTimeOffset(30 * time.Minute)
			} else {
				u.Dev().ResetTimeOffset()
			}
			c.Changed()
			return nil
		}))
		session.Close()
		require.NoError(t, mgr.Stop(t.Context()))
		after := repo.Snapshot()
		require.NoError(t, checkJourneyDrain(mgr, true, before, after))
		require.NoError(t, server.checkSaved(after))
		require.Equal(t, uint64(10), count)
		if visit == 2 {
			require.Equal(t, "Nova17", name)
			require.Equal(t, 30*time.Minute, offset)
			require.Error(t, server.checkSaved(before))
		}
		after.held = true
		require.Error(t, checkJourneyDrain(mgr, true, before, after))
	}
}
