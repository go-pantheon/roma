package guild

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	climsg "github.com/go-pantheon/roma/gen/api/client/message"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type captureDownlink struct {
	mu     sync.Mutex
	events []DownlinkEvent
}

func (c *captureDownlink) Publish(_ context.Context, evt DownlinkEvent) error {
	c.mu.Lock()
	c.events = append(c.events, evt)
	c.mu.Unlock()
	return nil
}

func (c *captureDownlink) snapshot() []DownlinkEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]DownlinkEvent, len(c.events))
	copy(out, c.events)
	return out
}

func TestGuildMessagesBoundedAndDownlinkFenced(t *testing.T) {
	t.Parallel()

	node := newFakeNode("boot-r84")
	store := newMemoryStore(node)
	pub := &captureDownlink{}
	rt := New(store, node)
	rt.SetDownlinkPublisher(pub)
	defer func() { require.NoError(t, rt.Stop(t.Context())) }()

	leader, err := rt.Bind(t.Context(), 801, 1, 1, true)
	require.NoError(t, err)
	defer leader.Close()
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, leader, SeqV2Create, mustMarshalProto(t, &climsg.CSGuildCreate{Name: "Heralds"})).Code)

	// Non-member cannot post or list messages.
	vis, err := rt.Bind(t.Context(), 801, 99, 1, false)
	require.NoError(t, err)
	defer vis.Close()
	rawErr, err := vis.Execute(t.Context(), SeqV2PostMessage, mustMarshalProto(t, &climsg.CSGuildPostMessage{Content: "nope"}))
	require.NoError(t, err)
	var msgResp climsg.SCGuildMessagesReply
	require.NoError(t, proto.Unmarshal(rawErr, &msgResp))
	require.Equal(t, climsg.GuildCode_GUILD_CODE_FORBIDDEN, msgResp.Code)

	rawErr, err = vis.Execute(t.Context(), SeqV2ListMessages, mustMarshalProto(t, &climsg.CSGuildListMessages{}))
	require.NoError(t, err)
	require.NoError(t, proto.Unmarshal(rawErr, &msgResp))
	require.Equal(t, climsg.GuildCode_GUILD_CODE_FORBIDDEN, msgResp.Code)

	// Empty or oversized message rejected.
	rawErr, err = leader.Execute(t.Context(), SeqV2PostMessage, mustMarshalProto(t, &climsg.CSGuildPostMessage{Content: "   "}))
	require.NoError(t, err)
	require.NoError(t, proto.Unmarshal(rawErr, &msgResp))
	require.Equal(t, climsg.GuildCode_GUILD_CODE_INVALID, msgResp.Code)

	rawErr, err = leader.Execute(t.Context(), SeqV2PostMessage, mustMarshalProto(t, &climsg.CSGuildPostMessage{Content: strings.Repeat("x", MaxMessageBytes+1)}))
	require.NoError(t, err)
	require.NoError(t, proto.Unmarshal(rawErr, &msgResp))
	require.Equal(t, climsg.GuildCode_GUILD_CODE_INVALID, msgResp.Code)

	// Post 105 messages -> ring keeps newest 100 (IDs 6..105).
	for i := 1; i <= 105; i++ {
		raw, err := leader.Execute(t.Context(), SeqV2PostMessage, mustMarshalProto(t, &climsg.CSGuildPostMessage{Content: fmt.Sprintf("msg-%d", i)}))
		require.NoError(t, err)
		require.NoError(t, proto.Unmarshal(raw, &msgResp))
		require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, msgResp.Code)
	}
	rawList, err := leader.Execute(t.Context(), SeqV2ListMessages, mustMarshalProto(t, &climsg.CSGuildListMessages{Limit: 100}))
	require.NoError(t, err)
	require.NoError(t, proto.Unmarshal(rawList, &msgResp))
	require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, msgResp.Code)
	require.Len(t, msgResp.Messages, 100)
	require.Equal(t, int64(6), msgResp.Messages[0].Id)
	require.Equal(t, int64(105), msgResp.Messages[99].Id)

	// Downlink events carry Epoch/Version/TargetUIDs; DownlinkFence rejects stale owners.
	evts := pub.snapshot()
	require.Len(t, evts, 105)
	fence := NewDownlinkFence()
	last := evts[len(evts)-1]
	require.Equal(t, []int64{1}, last.TargetUIDs)
	require.True(t, fence.Accept(last))
	// Duplicate or older version in same epoch rejected.
	require.False(t, fence.Accept(last))
	require.False(t, fence.Accept(evts[0]))
	// Lower epoch rejected even with higher version.
	staleEpoch := last
	staleEpoch.Epoch = last.Epoch - 1
	staleEpoch.Version = last.Version + 99
	require.False(t, fence.Accept(staleEpoch))
	// Higher epoch accepted.
	nextEpoch := last
	nextEpoch.Epoch = last.Epoch + 1
	nextEpoch.Version = 1
	require.True(t, fence.Accept(nextEpoch))
}

func TestGuildOfflineApplicantExpiryAcrossColdReload(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		node := newFakeNode("boot-r84-exp")
		store := newMemoryStore(node)
		rt := New(store, node)
		rt.SetApplicantTTL(5 * time.Second)
		defer func() { require.NoError(t, rt.Stop(t.Context())) }()

		leader, err := rt.Bind(t.Context(), 802, 1, 1, true)
		require.NoError(t, err)
		require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, leader, SeqV2Create, mustMarshalProto(t, &climsg.CSGuildCreate{Name: "Ephemeral"})).Code)

		app, err := rt.Bind(t.Context(), 802, 42, 1, false)
		require.NoError(t, err)
		require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, app, SeqV2Apply, mustMarshalProto(t, &climsg.CSGuildApply{})).Code)

		// Both disconnect -> idle unload after 30s (past the 5s applicant TTL!).
		app.Close()
		leader.Close()
		time.Sleep(31 * time.Second)
		synctest.Wait()

		// Cold reload: approving expired applicant 42 MUST return NotFound!
		leader2, err := rt.Bind(t.Context(), 802, 1, 1, false)
		require.NoError(t, err)
		defer leader2.Close()
		d := execV2(t, leader2, SeqV2Detail, mustMarshalProto(t, &climsg.CSGuildDetail{}))
		require.Empty(t, d.Applicants)
		require.Equal(t, climsg.GuildCode_GUILD_CODE_NOT_FOUND, execV2(t, leader2, SeqV2Approve, mustMarshalProto(t, &climsg.CSGuildApprove{TargetUid: 42})).Code)

		// SweepExpiredApplicants also cleans up persisted expired entries.
		app2, err := rt.Bind(t.Context(), 802, 43, 1, false)
		require.NoError(t, err)
		require.Equal(t, climsg.GuildCode_GUILD_CODE_OK, execV2(t, app2, SeqV2Apply, mustMarshalProto(t, &climsg.CSGuildApply{})).Code)
		app2.Close()

		removed, err := rt.SweepExpiredApplicants(t.Context(), 802, time.Now().Add(10*time.Second).Unix())
		require.NoError(t, err)
		require.Equal(t, 1, removed)
	})
}
