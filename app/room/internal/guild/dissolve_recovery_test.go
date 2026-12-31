package guild

import (
	"testing"
	"testing/synctest"
	"time"

	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
)

func TestGuildDissolveTombstoneMultiGuildAndGenerationIsolation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		node1 := newFakeNode("boot-r85-1")
		store := newMemoryStore(node1)
		dir := NewMemoryDirectory()
		rt1 := New(store, node1)
		rt1.SetDirectory(dir)

		// Leader 1 creates Guild A (901) and Guild B (902) — multi-guild preserved.
		gA, err := rt1.Bind(t.Context(), 901, 1, 1, true)
		require.NoError(t, err)
		require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, gA, SeqV2Create, mustMarshalProto(t, &climsg.CSGuildCreate{Name: "Alpha"})).Code)

		m2A, err := rt1.Bind(t.Context(), 901, 2, 2, false)
		require.NoError(t, err)
		require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, m2A, SeqV2Apply, mustMarshalProto(t, &climsg.CSGuildApply{})).Code)
		require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, gA, SeqV2Approve, mustMarshalProto(t, &climsg.CSGuildApprove{TargetUid: 2})).Code)

		gB, err := rt1.Bind(t.Context(), 902, 1, 1, true)
		require.NoError(t, err)
		require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, gB, SeqV2Create, mustMarshalProto(t, &climsg.CSGuildCreate{Name: "Beta"})).Code)
		_, err = gB.Execute(t.Context(), SeqV2PostMessage, mustMarshalProto(t, &climsg.CSGuildPostMessage{Content: "keep-me"}))
		require.NoError(t, err)

		// Non-leader cannot dissolve Guild A.
		require.Equal(t, climsg.GuildCode_GUILD_CODE_FORBIDDEN, execV2(t, m2A, SeqV2Dissolve, mustMarshalProto(t, &climsg.CSGuildDissolve{})).Code)

		// Leader dissolves Guild A -> tombstone persisted, directory cleared, binding retired.
		oldTokenA := gA.Token()
		dissSC := execV2(t, gA, SeqV2Dissolve, mustMarshalProto(t, &climsg.CSGuildDissolve{}))
		require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, dissSC.Code)
		require.True(t, dissSC.Closed)
		require.False(t, gA.Valid())

		hits, err := dir.Search(t.Context(), "alpha", 10)
		require.NoError(t, err)
		require.Empty(t, hits)

		// Guild A ID cannot be reused by create=true OR create=false.
		_, err = rt1.Bind(t.Context(), 901, 1, 1, true)
		require.ErrorIs(t, err, ownership.ErrClosed)
		_, err = rt1.Bind(t.Context(), 901, 1, 1, false)
		require.ErrorIs(t, err, ownership.ErrClosed)

		// Late stale write using oldTokenA is rejected with ErrClosed/ErrFenced.
		require.Error(t, store.Save(t.Context(), 901, oldTokenA, dissSC.Version, toSaveSet(State{ID: 901, Leader: 1, SchemaVersion: SchemaVersionV2})))

		// Guild B survives completely unaffected, idle-unloads after 30s, and cold-recovers cleanly.
		oldTokenB := gB.Token()
		gA.Close()
		m2A.Close()
		gB.Close()
		time.Sleep(31 * time.Second)
		synctest.Wait()

		node2 := newFakeNode("boot-r85-2")
		store.node = node2
		rt2 := New(store, node2)
		rt2.SetDirectory(dir)
		defer func() { require.NoError(t, rt2.Stop(t.Context())) }()

		gB2, err := rt2.Bind(t.Context(), 902, 1, 1, false)
		require.NoError(t, err)
		defer gB2.Close()
		require.Greater(t, gB2.Token().Epoch, oldTokenB.Epoch)

		dB := execV2(t, gB2, SeqV2Detail, mustMarshalProto(t, &climsg.CSGuildDetail{}))
		require.Equal(t, "Beta", dB.Name)
		require.Equal(t, int64(1), dB.LeaderUid)
		require.Equal(t, climsg.GuildRole_GUILD_ROLE_LEADER, dB.Role)

		// Stale Epoch=1 write to Guild B is rejected with ErrFenced after Epoch=2 cold recovery.
		err = store.Save(t.Context(), 902, oldTokenB, dB.Version, toSaveSet(State{ID: 902, Name: "StaleOverwrite", Leader: 99, SchemaVersion: SchemaVersionV2}))
		require.ErrorIs(t, err, ownership.ErrFenced)

		// Guild A remains permanently closed on rt2 too.
		_, err = rt2.Bind(t.Context(), 901, 1, 1, true)
		require.ErrorIs(t, err, ownership.ErrClosed)
		require.NoError(t, rt1.Stop(t.Context()))
	})
}
