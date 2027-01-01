package guild

import (
	"context"
	"sync"
	"testing"

	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/go-pantheon/roma/pkg/ownership"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestGuildDirectorySearchAndAuthoritativeVerify(t *testing.T) {
	t.Parallel()

	node := newFakeNode("boot-r83")
	store := newMemoryStore(node)
	dir := NewMemoryDirectory()
	rt := New(store, node)
	rt.SetDirectory(dir)
	defer func() { require.NoError(t, rt.Stop(t.Context())) }()

	// Create two guilds and update membership/leadership.
	g1, err := rt.Bind(t.Context(), 701, 10, 1, true)
	require.NoError(t, err)
	defer g1.Close()
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, g1, SeqV2Create, mustMarshalProto(t, &climsg.CSGuildCreate{Name: "Star Wolves"})).Code)

	m2, err := rt.Bind(t.Context(), 701, 20, 2, false)
	require.NoError(t, err)
	defer m2.Close()
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, m2, SeqV2Apply, mustMarshalProto(t, &climsg.CSGuildApply{})).Code)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, g1, SeqV2Approve, mustMarshalProto(t, &climsg.CSGuildApprove{TargetUid: 20})).Code)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, g1, SeqV2TransferLeader, mustMarshalProto(t, &climsg.CSGuildTransferLeader{TargetUid: 20})).Code)

	g2, err := rt.Bind(t.Context(), 702, 30, 1, true)
	require.NoError(t, err)
	defer g2.Close()
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, g2, SeqV2Create, mustMarshalProto(t, &climsg.CSGuildCreate{Name: "Moon Bears"})).Code)

	// Search by substring (case-insensitive).
	raw, err := rt.SearchEncoded(t.Context(), mustMarshalProto(t, &climsg.CSGuildSearch{Query: "wolf"}))
	require.NoError(t, err)
	var empty climsg.SCGuildSearchReply
	require.NoError(t, proto.Unmarshal(raw, &empty))
	require.Empty(t, empty.Guilds)

	raw, err = rt.SearchEncoded(t.Context(), mustMarshalProto(t, &climsg.CSGuildSearch{Query: "wolves"}))
	require.NoError(t, err)
	var hit climsg.SCGuildSearchReply
	require.NoError(t, proto.Unmarshal(raw, &hit))
	require.Len(t, hit.Guilds, 1)
	require.Equal(t, int64(701), hit.Guilds[0].Id)
	require.Equal(t, int64(20), hit.Guilds[0].LeaderUid)
	require.Equal(t, uint32(2), hit.Guilds[0].MemberCount)

	// Inject stale closed entry into directory; _id authoritative reader prunes it.
	require.NoError(t, dir.Upsert(t.Context(), DirectoryEntry{ID: 999, Name: "Ghost Wolves", LeaderUID: 1, MemberCount: 1, MaxMembers: 50, Version: 1}))
	rt.SetAuthoritativeReader(func(_ context.Context, id int64) (State, error) {
		if id == 999 {
			return State{}, ownership.ErrClosed
		}
		return State{}, ownership.ErrMissing
	})
	res, err := rt.Search(t.Context(), "wolves", 10)
	require.NoError(t, err)
	require.Len(t, res, 1)
	require.Equal(t, int64(701), res[0].ID)

	// Confirm Ghost Wolves was evicted from the directory projection.
	remaining, err := dir.Search(t.Context(), "ghost", 10)
	require.NoError(t, err)
	require.Empty(t, remaining)
}

func TestGuildDirectorySearchConcurrentMutations(t *testing.T) {
	t.Parallel()

	node := newFakeNode("boot-r89-race")
	store := newMemoryStore(node)
	dir := NewMemoryDirectory()
	rt := New(store, node)
	rt.SetDirectory(dir)
	defer func() { require.NoError(t, rt.Stop(t.Context())) }()

	leader, err := rt.Bind(t.Context(), 801, 10, 1, true)
	require.NoError(t, err)
	defer leader.Close()
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, leader, SeqV2Create, mustMarshalProto(t, &climsg.CSGuildCreate{Name: "RaceGuild"})).Code)

	member, err := rt.Bind(t.Context(), 801, 20, 1, false)
	require.NoError(t, err)
	defer member.Close()

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_, _ = rt.Search(t.Context(), "race", 10)
				}
			}
		}()
	}

	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, member, SeqV2Apply, mustMarshalProto(t, &climsg.CSGuildApply{})).Code)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, leader, SeqV2Approve, mustMarshalProto(t, &climsg.CSGuildApprove{TargetUid: 20})).Code)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, leader, SeqV2TransferLeader, mustMarshalProto(t, &climsg.CSGuildTransferLeader{TargetUid: 20})).Code)
	_, err = member.Execute(t.Context(), SeqV2PostMessage, mustMarshalProto(t, &climsg.CSGuildPostMessage{Content: "ping"}))
	require.NoError(t, err)
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, member, SeqV2Dissolve, mustMarshalProto(t, &climsg.CSGuildDissolve{})).Code)

	close(stop)
	wg.Wait()
}
