package guild

import (
	"testing"
	"time"

	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/stretchr/testify/require"
)

func TestSweepActiveExpiredApplicants(t *testing.T) {
	t.Parallel()
	node := newFakeNode("boot-sweep-active")
	store := newMemoryStore(node)
	rt := New(store, node)
	rt.SetApplicantTTL(5 * time.Second)
	defer func() { require.NoError(t, rt.Stop(t.Context())) }()

	leader, err := rt.Bind(t.Context(), 981, 1, 1, true)
	require.NoError(t, err)
	defer leader.Close()
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, leader, SeqV2Create, mustMarshalProto(t, &climsg.CSGuildCreate{Name: "SweepCo"})).Code)

	app, err := rt.Bind(t.Context(), 981, 2, 1, false)
	require.NoError(t, err)
	defer app.Close()
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, app, SeqV2Apply, mustMarshalProto(t, &climsg.CSGuildApply{})).Code)

	removed, err := rt.SweepActiveExpiredApplicants(t.Context(), time.Now().Add(10*time.Second).Unix())
	require.NoError(t, err)
	require.Equal(t, 1, removed)

	detail := execV2(t, leader, SeqV2Detail, mustMarshalProto(t, &climsg.CSGuildDetail{}))
	require.Empty(t, detail.Applicants)
}
